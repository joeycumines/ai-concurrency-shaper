package auth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// ChatGPTProfile specifies the OAuth and inference surface independently of host or model names.
type ChatGPTProfile string

const (
	ChatGPTCodex ChatGPTProfile = "codex"
	ChatGPTSIWC  ChatGPTProfile = "siwc"
)

// ChatGPTConfig describes one explicitly configured subscription credential owner.
type ChatGPTConfig struct {
	Profile                      ChatGPTProfile
	CredentialFile               string
	SharedCodex                  bool
	AccountID, UserID            string
	Issuer, ClientID, HostIDFile string
	// GatewayInferenceHeader names the inbound header an enterprise gateway
	// uses to deliver the caller's inference credential. When set, every
	// request authenticates with that caller credential instead of a stored
	// one, and the header is consumed before forwarding.
	GatewayInferenceHeader string
	// ExpectedFedRAMP, when non-nil, requires every credential this source
	// resolves (stored or gateway-delivered) to carry this FedRAMP identity, so
	// a profile such as codex-fedramp cannot accept a different caller token.
	ExpectedFedRAMP             *bool
	HTTPClient                  *http.Client
	RefreshTimeout, RefreshSkew time.Duration
}

// ChatGPTCredential is an immutable exchange snapshot. Revision changes upon token rotation.
// The access token must never be included in regular diagnostics.
type ChatGPTCredential struct {
	AccessToken, AccountID, UserID, Plan, Revision string
	FedRAMP                                        bool
	ExpiresAt                                      time.Time
}

type chatGPTTokens struct {
	AccessToken     string    `json:"access_token"`
	RefreshToken    string    `json:"refresh_token"`
	IDToken         string    `json:"id_token"`
	AccountID       string    `json:"account_id"`
	ClientID        string    `json:"client_id"`
	ExpiresAt       time.Time `json:"expires_at"`
	EarliestRefresh time.Time `json:"earliest_refresh_at"`
	Scope           string    `json:"scope"`
}

// The subscription transport keeps this source live instead of freezing a
// static token, which depends on the full dynamic-source interface.
var _ DynamicSecretSource = (*ChatGPTSource)(nil)

type ChatGPTSource struct {
	cfg             ChatGPTConfig
	grant           chan struct{}
	invalidMu       sync.Mutex
	owner           *ChatGPTCredential
	invalid         string
	failedRevision  string
	refreshAfter    time.Time
	refreshErr      error
	refreshTerminal bool
	// pending is a rotated grant the token endpoint already issued but that is
	// not committed yet. The refresh token it replaced is spent, so a failed
	// verification or save resumes from here instead of replaying that token.
	pending *chatGPTPendingGrant
}

// chatGPTPendingGrant pairs an issued grant with the stored one it replaces.
type chatGPTPendingGrant struct {
	previous, next chatGPTTokens
}

func NewChatGPTSource(cfg ChatGPTConfig) (*ChatGPTSource, error) {
	if cfg.Profile != ChatGPTCodex && cfg.Profile != ChatGPTSIWC {
		return nil, errors.New("ChatGPT requires codex or siwc profile")
	}
	if cfg.GatewayInferenceHeader != "" {
		if cfg.Profile != ChatGPTCodex {
			return nil, errors.New("ChatGPT gateway inference credentials require the codex profile")
		}
		if !ValidHeaderName(cfg.GatewayInferenceHeader) {
			return nil, fmt.Errorf("ChatGPT gateway inference header %q is not a valid HTTP header name", cfg.GatewayInferenceHeader)
		}
		if cfg.CredentialFile != "" || cfg.SharedCodex {
			return nil, errors.New("ChatGPT gateway inference credentials cannot be combined with a stored credential")
		}
	} else if cfg.CredentialFile == "" {
		return nil, errors.New("ChatGPT requires explicit credential file")
	}
	if cfg.SharedCodex && (cfg.Profile != ChatGPTCodex || filepath.Base(cfg.CredentialFile) != "auth.json") {
		return nil, errors.New("shared Codex credentials require codex profile and explicit auth.json")
	}
	if cfg.Profile == ChatGPTSIWC {
		if cfg.HostIDFile == "" {
			return nil, errors.New("SIWC requires explicit host ID file")
		}
		credentialPath, cerr := filepath.Abs(cfg.CredentialFile)
		hostPath, herr := filepath.Abs(cfg.HostIDFile)
		if cerr != nil || herr != nil || credentialPath == hostPath {
			return nil, errors.New("SIWC credential and host ID files must be distinct")
		}
	}
	if cfg.Issuer == "" {
		cfg.Issuer = "https://auth.openai.com"
	}
	u, err := url.Parse(cfg.Issuer)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("ChatGPT issuer must be HTTPS without credentials/query/fragment")
	}
	cfg.Issuer = strings.TrimRight(cfg.Issuer, "/")
	if cfg.Profile == ChatGPTCodex && cfg.ClientID == "" {
		cfg.ClientID = "app_EMoamEEZ73f0CkXaXp7hrann"
	}
	if cfg.Profile == ChatGPTSIWC && cfg.ClientID != "" {
		return nil, errors.New("SIWC client ID is issued during registration")
	}
	if cfg.RefreshTimeout == 0 {
		cfg.RefreshTimeout = 30 * time.Second
	}
	if cfg.RefreshSkew == 0 {
		cfg.RefreshSkew = 5 * time.Minute
	}
	if cfg.RefreshTimeout < 0 || cfg.RefreshSkew < 0 {
		return nil, errors.New("invalid ChatGPT refresh timeout/skew")
	}
	client := cfg.HTTPClient
	if client == nil {
		// The ambient proxy environment is not configuration.
		transport := http.DefaultTransport.(*http.Transport).Clone()
		transport.Proxy = nil
		client = &http.Client{Transport: transport}
	}
	clone := *client
	clone.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	cfg.HTTPClient = &clone
	return &ChatGPTSource{cfg: cfg, grant: make(chan struct{}, 1)}, nil
}

// Snapshot reloads disk and refreshes an expiring credential before the exchange.
func (s *ChatGPTSource) Snapshot(ctx context.Context) (ChatGPTCredential, error) {
	return s.credential(ctx, "")
}

// Refresh rotates only the expected (refused) access token. A concurrent or external rotation is adopted.
func (s *ChatGPTSource) Refresh(ctx context.Context, expected ChatGPTCredential) (ChatGPTCredential, error) {
	got, err := s.credential(ctx, expected.AccessToken)
	if err == nil && (got.AccountID != expected.AccountID || got.UserID != expected.UserID) {
		return ChatGPTCredential{}, errors.New("ChatGPT auth owner changed")
	}
	return got, err
}
func (s *ChatGPTSource) Secret(ctx context.Context) (string, error) {
	c, e := s.Snapshot(ctx)
	return c.AccessToken, e
}
func (s *ChatGPTSource) Invalidate(expected string) {
	s.invalidMu.Lock()
	defer s.invalidMu.Unlock()
	s.invalid = expected
}
func (s *ChatGPTSource) Reacquire(ctx context.Context, expected string) (string, error) {
	c, e := s.credential(ctx, expected)
	return c.AccessToken, e
}

func (s *ChatGPTSource) credential(ctx context.Context, expected string) (ChatGPTCredential, error) {
	if s.cfg.CredentialFile == "" {
		return ChatGPTCredential{}, errors.New("ChatGPT gateway credentials are supplied per request")
	}
	path, unlock, err := s.acquireGrant(ctx)
	if err != nil {
		return ChatGPTCredential{}, err
	}
	defer unlock()
	doc, tokens, err := s.read(path)
	if err != nil {
		return ChatGPTCredential{}, err
	}
	c, err := s.identity(tokens)
	if err != nil {
		return ChatGPTCredential{}, err
	}
	if err = s.checkOwner(c); err != nil {
		return ChatGPTCredential{}, err
	}
	s.invalidMu.Lock()
	forced := c.AccessToken == expected || c.AccessToken == s.invalid
	s.invalidMu.Unlock()
	expiring := !c.ExpiresAt.IsZero() && time.Now().Add(s.cfg.RefreshSkew).After(c.ExpiresAt)
	if !forced && (!expiring || (!c.ExpiresAt.IsZero() && time.Now().Before(c.ExpiresAt) && time.Now().Before(tokens.EarliestRefresh))) {
		return c, nil
	}
	// Refreshing starts ahead of expiry, so a failed refresh does not take away
	// a token that still works and that nothing has rejected.
	unavailable := func(err error) (ChatGPTCredential, error) {
		if !forced && time.Now().Before(c.ExpiresAt) {
			return c, nil
		}
		return ChatGPTCredential{}, err
	}
	if s.failedRevision == c.Revision && (s.refreshTerminal || time.Now().Before(s.refreshAfter)) {
		return unavailable(s.refreshErr)
	}
	if err := ctx.Err(); err != nil {
		return ChatGPTCredential{}, err
	}
	// Once submitted, rotation and persistence must survive caller cancellation.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.cfg.RefreshTimeout)
	defer cancel()
	candidate, err := s.rotate(ctx, path, doc, tokens)
	if err != nil {
		s.failedRevision = c.Revision
		s.refreshAfter = time.Now().Add(5 * time.Second)
		s.refreshErr = err
		var endpointError *chatGPTTokenHTTPError
		s.refreshTerminal = errors.As(err, &endpointError) && (endpointError.status == 400 || endpointError.status == 401 || endpointError.status == 403)
		return unavailable(err)
	}
	s.failedRevision = ""
	s.refreshErr = nil
	s.refreshTerminal = false
	s.invalidMu.Lock()
	if s.invalid == c.AccessToken {
		s.invalid = ""
	}
	s.invalidMu.Unlock()
	return candidate, nil
}

// rotate obtains the grant that replaces previous, verifies it and commits it.
// The caller holds the grant.
func (s *ChatGPTSource) rotate(ctx context.Context, path string, doc map[string]json.RawMessage, previous chatGPTTokens) (ChatGPTCredential, error) {
	if s.pending == nil || s.pending.previous != previous {
		next, err := s.refresh(ctx, previous)
		if err != nil {
			return ChatGPTCredential{}, err
		}
		s.pending = &chatGPTPendingGrant{previous: previous, next: next}
	}
	next := s.pending.next
	if s.cfg.Profile == ChatGPTSIWC && previous.IDToken != "" && next.IDToken != previous.IDToken {
		if err := s.verifySIWCIdentity(ctx, next.IDToken, previous.ClientID, ""); err != nil {
			return ChatGPTCredential{}, err
		}
	}
	candidate, err := s.identity(next)
	if err != nil {
		return ChatGPTCredential{}, err
	}
	if err = s.checkOwner(candidate); err != nil {
		return ChatGPTCredential{}, err
	}
	if err = s.save(path, doc, previous, next); err != nil {
		return ChatGPTCredential{}, err
	}
	s.pending = nil
	return candidate, nil
}

func (s *ChatGPTSource) checkOwner(c ChatGPTCredential) error {
	if s.owner != nil && (s.owner.AccountID != c.AccountID || s.owner.UserID != c.UserID || s.owner.FedRAMP != c.FedRAMP) {
		return errors.New("ChatGPT auth owner changed; restart with deliberate mount configuration")
	}
	if s.owner == nil {
		owner := c
		owner.AccessToken = ""
		owner.Revision = ""
		s.owner = &owner
	}
	return nil
}

type chatGPTClaims struct {
	Subject  string          `json:"sub"`
	Issuer   string          `json:"iss"`
	Audience json.RawMessage `json:"aud"`
	ClientID string          `json:"client_id"`
	Scope    string          `json:"scope"`
	Expiry   int64           `json:"exp"`
	Auth     struct {
		Account      string `json:"chatgpt_account_id"`
		User         string `json:"chatgpt_user_id"`
		AccountUser  string `json:"chatgpt_account_user_id"`
		UserFallback string `json:"user_id"`
		Plan         string `json:"chatgpt_plan_type"`
		FedRAMP      bool   `json:"chatgpt_account_is_fedramp"`
	} `json:"https://api.openai.com/auth"`
	Organizations []struct {
		ID string `json:"id"`
	} `json:"organizations"`
}

func parseChatGPTClaims(token string) (chatGPTClaims, error) {
	var c chatGPTClaims
	if token == "" {
		return c, nil
	}
	if len(token) > chatGPTDocumentLimit {
		return c, errors.New("ChatGPT JWT exceeds limit")
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return c, errors.New("invalid ChatGPT JWT")
	}
	data, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return c, errors.New("invalid ChatGPT JWT payload")
	}
	if err = jsonv2.Unmarshal(data, &c); err != nil {
		return c, errors.New("invalid ChatGPT JWT claims")
	}
	return c, nil
}
func firstNonempty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
func (s *ChatGPTSource) identity(t chatGPTTokens) (ChatGPTCredential, error) {
	if t.AccessToken == "" {
		return ChatGPTCredential{}, errors.New("missing ChatGPT access token")
	}
	id, err := parseChatGPTClaims(t.IDToken)
	if err != nil {
		return ChatGPTCredential{}, err
	}
	access, err := parseChatGPTClaims(t.AccessToken)
	if err != nil {
		return ChatGPTCredential{}, err
	}
	c := ChatGPTCredential{AccessToken: t.AccessToken, AccountID: firstNonempty(id.Auth.Account, access.Auth.Account, t.AccountID), UserID: firstNonempty(id.Auth.AccountUser, access.Auth.AccountUser, id.Auth.User, access.Auth.User, id.Auth.UserFallback, access.Auth.UserFallback, id.Subject, access.Subject), Plan: firstNonempty(id.Auth.Plan, access.Auth.Plan), FedRAMP: id.Auth.FedRAMP || access.Auth.FedRAMP, ExpiresAt: t.ExpiresAt}
	if s.cfg.ExpectedFedRAMP != nil && c.FedRAMP != *s.cfg.ExpectedFedRAMP {
		return ChatGPTCredential{}, errors.New("ChatGPT credential FedRAMP identity does not match the configured profile")
	}
	if id.Issuer != "" && id.Issuer != s.cfg.Issuer || access.Issuer != "" && access.Issuer != s.cfg.Issuer {
		return ChatGPTCredential{}, errors.New("ChatGPT token issuer differs from configured issuer")
	}
	if s.cfg.Profile == ChatGPTSIWC {
		var audience string
		if json.Unmarshal(access.Audience, &audience) != nil || audience != "https://api.openai.com/v1" || access.ClientID != t.ClientID || !hasChatGPTPlanScope(t.Scope) {
			return ChatGPTCredential{}, errors.New("SIWC token audience, client ID or scope mismatch")
		}
		c.AccountID = t.ClientID
		c.UserID = id.Subject
	}
	if s.cfg.Profile == ChatGPTCodex && id.Auth.Account != "" && access.Auth.Account != "" && id.Auth.Account != access.Auth.Account {
		return ChatGPTCredential{}, errors.New("ChatGPT token account claims disagree")
	}
	if s.cfg.Profile == ChatGPTCodex && id.Auth.User != "" && access.Auth.User != "" && id.Auth.User != access.Auth.User {
		return ChatGPTCredential{}, errors.New("ChatGPT token user claims disagree")
	}
	if c.AccountID == "" && len(id.Organizations) == 1 {
		c.AccountID = id.Organizations[0].ID
	}
	if c.AccountID == "" && len(access.Organizations) == 1 {
		c.AccountID = access.Organizations[0].ID
	}
	c.AccountID = firstNonempty(c.AccountID, s.cfg.AccountID)
	c.UserID = firstNonempty(c.UserID, s.cfg.UserID)
	if c.AccountID == "" || c.UserID == "" {
		return ChatGPTCredential{}, errors.New("ChatGPT account and user identity required (configure explicit fallback for absent claims)")
	}
	if s.cfg.AccountID != "" && c.AccountID != s.cfg.AccountID || s.cfg.UserID != "" && c.UserID != s.cfg.UserID {
		return ChatGPTCredential{}, errors.New("ChatGPT credential identity differs from configured owner")
	}
	if access.Expiry > 0 {
		c.ExpiresAt = time.Unix(access.Expiry, 0)
	}
	digest := sha256.Sum256([]byte(c.AccessToken))
	c.Revision = hex.EncodeToString(digest[:])
	return c, nil
}

func (s *ChatGPTSource) refresh(ctx context.Context, previous chatGPTTokens) (chatGPTTokens, error) {
	if previous.RefreshToken == "" {
		return chatGPTTokens{}, errors.New("ChatGPT reauthorization required: refresh token missing")
	}
	if s.cfg.Profile == ChatGPTSIWC {
		return s.exchange(ctx, previous, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {previous.RefreshToken}, "client_id": {previous.ClientID}, "resource": {"https://api.openai.com/v1"}}, false)
	}
	return s.exchange(ctx, previous, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {previous.RefreshToken}, "client_id": {s.cfg.ClientID}}, true)
}

func (s *ChatGPTSource) exchange(ctx context.Context, previous chatGPTTokens, fields url.Values, codexJSON bool) (chatGPTTokens, error) {
	endpoint := "/oauth/token"
	if s.cfg.Profile == ChatGPTSIWC {
		endpoint = "/api/accounts/oauth/token"
	}
	var body string
	contentType := "application/x-www-form-urlencoded"
	if codexJSON {
		flat := map[string]string{}
		for k, v := range fields {
			flat[k] = v[0]
		}
		encoded, err := json.Marshal(flat)
		if err != nil {
			return chatGPTTokens{}, err
		}
		body = string(encoded)
		contentType = "application/json"
	} else {
		body = fields.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.cfg.Issuer+endpoint, strings.NewReader(body))
	if err != nil {
		return chatGPTTokens{}, errors.New("build ChatGPT token exchange")
	}
	req.Header.Set("Content-Type", contentType)
	resp, err := s.cfg.HTTPClient.Do(req)
	if err != nil {
		return chatGPTTokens{}, errors.New("ChatGPT token endpoint unavailable")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return chatGPTTokens{}, &chatGPTTokenHTTPError{status: resp.StatusCode}
	}
	var response struct {
		chatGPTTokens
		ExpiresIn int64           `json:"expires_in"`
		Earliest  json.RawMessage `json:"earliest_refresh_at"`
	}
	if err = decodeChatGPTJSON(resp.Body, &response); err != nil {
		return chatGPTTokens{}, errors.New("invalid ChatGPT token response")
	}
	next := response.chatGPTTokens
	if len(response.Earliest) > 0 && string(response.Earliest) != "null" {
		if err = json.Unmarshal(response.Earliest, &next.EarliestRefresh); err != nil {
			var epoch int64
			if json.Unmarshal(response.Earliest, &epoch) != nil || epoch < 0 {
				return chatGPTTokens{}, errors.New("invalid ChatGPT earliest refresh time")
			}
			next.EarliestRefresh = time.Unix(epoch, 0)
		}
	}
	// A refresh response may omit the refresh token (RFC 6749 section 6): the
	// presented one then stays valid. A login has no previous token to keep.
	next.RefreshToken = firstNonempty(next.RefreshToken, previous.RefreshToken)
	if next.AccessToken == "" || next.RefreshToken == "" {
		return chatGPTTokens{}, errors.New("ChatGPT token response missing access or refresh token")
	}
	if s.cfg.Profile == ChatGPTSIWC {
		if next.ClientID != "" && next.ClientID != fields.Get("client_id") {
			return chatGPTTokens{}, errors.New("SIWC token endpoint changed issued client ID")
		}
		if next.Scope == "" {
			next.Scope = previous.Scope
		}
		if !hasChatGPTPlanScope(next.Scope) {
			return chatGPTTokens{}, errors.New("SIWC plan usage permission missing")
		}
	}
	next.IDToken = firstNonempty(next.IDToken, previous.IDToken)
	next.AccountID = firstNonempty(next.AccountID, previous.AccountID)
	next.ClientID = firstNonempty(next.ClientID, previous.ClientID, fields.Get("client_id"))
	if response.ExpiresIn > 0 {
		next.ExpiresAt = time.Now().Add(time.Duration(response.ExpiresIn) * time.Second)
	}
	return next, nil
}

func hasChatGPTPlanScope(scopes string) bool {
	for _, scope := range strings.Fields(scopes) {
		if scope == "chatgpt.tokens.use.direct" {
			return true
		}
	}
	return false
}

type chatGPTTokenHTTPError struct{ status int }

func (e *chatGPTTokenHTTPError) Error() string {
	return fmt.Sprintf("ChatGPT token exchange returned HTTP %d", e.status)
}
