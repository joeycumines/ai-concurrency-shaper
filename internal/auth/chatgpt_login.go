package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

func randomChatGPTToken() (string, error) {
	var data [32]byte
	if _, err := rand.Read(data[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(data[:]), nil
}

// LoginPKCE starts a loopback callback listener then supplies the URL to the operator's prompt.
// Only one matching state callback can redeem the authorization code.
func (s *ChatGPTSource) LoginPKCE(ctx context.Context, callbackAddress string, prompt func(string) error) error {
	if prompt == nil {
		return errors.New("ChatGPT login requires prompt")
	}
	defaultCallback := callbackAddress == ""
	if defaultCallback {
		callbackAddress = "127.0.0.1:1455"
	}
	host, _, err := net.SplitHostPort(callbackAddress)
	if err != nil || host != "127.0.0.1" {
		return errors.New("ChatGPT callback must bind 127.0.0.1")
	}
	listener, err := net.Listen("tcp", callbackAddress)
	if err != nil && defaultCallback {
		listener, err = net.Listen("tcp", "127.0.0.1:1457")
	}
	if err != nil {
		return err
	}
	defer listener.Close()
	callback := "http://" + listener.Addr().String() + "/auth/callback"
	state, err := randomChatGPTToken()
	if err != nil {
		return err
	}
	verifier, err := randomChatGPTToken()
	if err != nil {
		return err
	}
	nonce, err := randomChatGPTToken()
	if err != nil {
		return err
	}
	hash := sha256.Sum256([]byte(verifier))
	params := url.Values{"response_type": {"code"}, "redirect_uri": {callback}, "state": {state}, "code_challenge_method": {"S256"}, "code_challenge": {base64.RawURLEncoding.EncodeToString(hash[:])}, "client_id": {s.cfg.ClientID}, "scope": {"openid profile email offline_access"}}
	endpoint := "/oauth/authorize"
	if s.cfg.Profile == ChatGPTSIWC {
		endpoint = "/api/accounts/authorize"
		hostID, err := s.hostID(ctx)
		if err != nil {
			return err
		}
		params.Set("client_id", "dynamic_agent_client")
		params.Set("agent_name_hint", "ai-concurrency-shaper")
		params.Set("ext_agent_host_id", hostID)
		params.Set("nonce", nonce)
		params.Set("scope", "openid profile email offline_access resource.invoke chatgpt.tokens.use.direct")
		params.Set("resource", "https://api.openai.com/v1")
		if _, old, err := s.read(s.cfg.CredentialFile); err == nil {
			params.Set("client_id", old.ClientID)
			params.Del("agent_name_hint")
			// The URL is printed to the terminal. Omit the optional ID token
			// hint and let the browser present the account selector.
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	} else {
		params.Set("id_token_add_organizations", "true")
		params.Set("codex_cli_simplified_flow", "true")
		params.Set("originator", "codex_cli_rs")
		if s.cfg.AccountID != "" {
			params.Set("allowed_workspace_id", s.cfg.AccountID)
		}
	}
	type result struct {
		code, clientID string
		err            error
	}
	results := make(chan result, 1)
	server := &http.Server{ReadHeaderTimeout: 5 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/auth/callback" || r.URL.Query().Get("state") != state {
			http.Error(w, "Invalid callback", http.StatusBadRequest)
			return
		}
		q := r.URL.Query()
		out := result{code: q.Get("code"), clientID: q.Get("client_id")}
		if out.code == "" || q.Get("error") != "" {
			out.err = errors.New("ChatGPT authorization denied")
		}
		select {
		case results <- out:
			_, _ = w.Write([]byte("Authorization received. Return to your terminal."))
		default:
			http.Error(w, "Already received", http.StatusConflict)
		}
	})}
	serveErr := make(chan error, 1)
	go func() { serveErr <- server.Serve(listener) }()
	defer server.Close()
	if err = prompt(s.cfg.Issuer + endpoint + "?" + params.Encode()); err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err = <-serveErr:
		return err
	case result := <-results:
		if result.err != nil {
			return result.err
		}
		clientID := s.cfg.ClientID
		if s.cfg.Profile == ChatGPTSIWC {
			if params.Get("client_id") != "dynamic_agent_client" && result.clientID != "" && result.clientID != params.Get("client_id") {
				return errors.New("SIWC returned a different registration")
			}
			clientID = firstNonempty(result.clientID, params.Get("client_id"))
			if clientID == "dynamic_agent_client" || clientID == "" {
				return errors.New("SIWC callback missing issued client ID")
			}
		}
		fields := url.Values{"grant_type": {"authorization_code"}, "code": {result.code}, "client_id": {clientID}, "redirect_uri": {callback}, "code_verifier": {verifier}}
		if s.cfg.Profile == ChatGPTSIWC {
			fields.Set("resource", "https://api.openai.com/v1")
		}
		return s.finishLogin(ctx, fields, nonce)
	}
}

// LoginDevice uses Codex's explicit headless device authorization flow.
func (s *ChatGPTSource) LoginDevice(ctx context.Context, prompt func(verificationURL, userCode string) error) error {
	if s.cfg.Profile != ChatGPTCodex {
		return errors.New("SIWC uses browser PKCE; device authorization is Codex-only")
	}
	if prompt == nil {
		return errors.New("ChatGPT device login requires prompt")
	}
	var challenge struct {
		ID       string          `json:"device_auth_id"`
		Code     string          `json:"user_code"`
		Interval json.RawMessage `json:"interval"`
	}
	status, err := s.deviceRequest(ctx, "/api/accounts/deviceauth/usercode", map[string]string{"client_id": s.cfg.ClientID}, &challenge)
	if err != nil {
		return err
	}
	if status != 200 || challenge.ID == "" || challenge.Code == "" {
		return fmt.Errorf("ChatGPT device initiation returned HTTP %d", status)
	}
	interval, err := strconv.Atoi(strings.Trim(string(challenge.Interval), "\""))
	if err != nil || interval < 1 || interval > 60 {
		return errors.New("invalid ChatGPT device polling interval")
	}
	if err = prompt(s.cfg.Issuer+"/codex/device", challenge.Code); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(interval) * time.Second):
		}
		var grant struct {
			Code     string `json:"authorization_code"`
			Verifier string `json:"code_verifier"`
		}
		status, err = s.deviceRequest(ctx, "/api/accounts/deviceauth/token", map[string]string{"device_auth_id": challenge.ID, "user_code": challenge.Code}, &grant)
		if err != nil {
			return err
		}
		if status == 403 || status == 404 {
			continue
		}
		if status != 200 || grant.Code == "" || grant.Verifier == "" {
			return fmt.Errorf("ChatGPT device polling returned HTTP %d", status)
		}
		return s.finishLogin(ctx, url.Values{"grant_type": {"authorization_code"}, "code": {grant.Code}, "client_id": {s.cfg.ClientID}, "redirect_uri": {s.cfg.Issuer + "/deviceauth/callback"}, "code_verifier": {grant.Verifier}}, "")
	}
}
func (s *ChatGPTSource) deviceRequest(ctx context.Context, path string, fields map[string]string, dst any) (int, error) {
	data, err := json.Marshal(fields)
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.cfg.Issuer+path, strings.NewReader(string(data)))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.cfg.HTTPClient.Do(req)
	if err != nil {
		return 0, errors.New("ChatGPT device endpoint unavailable")
	}
	defer resp.Body.Close()
	if resp.StatusCode == 200 {
		if err = decodeChatGPTJSON(resp.Body, dst); err != nil {
			return 0, errors.New("invalid device response")
		}
	}
	return resp.StatusCode, nil
}

func (s *ChatGPTSource) finishLogin(ctx context.Context, fields url.Values, nonce string) error {
	path, unlock, err := s.acquireGrant(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	doc, old, err := s.read(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.cfg.RefreshTimeout)
	defer cancel()
	next, err := s.exchange(ctx, chatGPTTokens{}, fields, false)
	if err != nil {
		return err
	}
	if s.cfg.Profile == ChatGPTSIWC {
		if err = s.verifySIWCIdentity(ctx, next.IDToken, next.ClientID, nonce); err != nil {
			return err
		}
	}
	candidate, err := s.identity(next)
	if err != nil {
		return err
	}
	if old.AccessToken != "" {
		prior, err := s.identity(old)
		if err != nil {
			return err
		}
		if prior.AccountID != candidate.AccountID || prior.UserID != candidate.UserID {
			return errors.New("ChatGPT login attempted to change credential owner")
		}
	}
	if err = s.checkOwner(candidate); err != nil {
		return err
	}
	return s.save(path, doc, old, next)
}
func (s *ChatGPTSource) hostID(ctx context.Context) (string, error) {
	path := s.cfg.HostIDFile
	release, err := chatGPTLockFile(ctx, path+".lock")
	if err != nil {
		return "", err
	}
	defer release()
	file, err := openChatGPTFile(path)
	if err == nil {
		defer file.Close()
		info, err := file.Stat()
		if err != nil || !info.Mode().IsRegular() {
			return "", errors.New("SIWC host ID must be a regular file")
		}
		data, err := io.ReadAll(io.LimitReader(file, 129))
		if err != nil {
			return "", err
		}
		value := strings.TrimSpace(string(data))
		uuid, ok := strings.CutPrefix(value, "urn:uuid:")
		raw, err := hex.DecodeString(strings.ReplaceAll(uuid, "-", ""))
		if len(data) > 128 || !ok || len(uuid) != 36 || uuid[8] != '-' || uuid[13] != '-' || uuid[18] != '-' || uuid[23] != '-' || err != nil || len(raw) != 16 {
			return "", errors.New("invalid SIWC host ID")
		}
		return value, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	var id [16]byte
	if _, err = rand.Read(id[:]); err != nil {
		return "", err
	}
	id[6] = (id[6] & 15) | 64
	id[8] = (id[8] & 63) | 128
	hexID := hex.EncodeToString(id[:])
	value := "urn:uuid:" + hexID[:8] + "-" + hexID[8:12] + "-" + hexID[12:16] + "-" + hexID[16:20] + "-" + hexID[20:]
	return value, atomicChatGPTWrite(path, []byte(value+"\n"))
}
