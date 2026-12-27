// Principals and inbound TLS/mTLS suite: drives the production shaper with a
// real Dex-issued JWT, a trusted nginx proxy, a spoofing peer, and a verified
// client certificate. Assertions cover gate decisions, header stripping, and
// the principal metric families.
package integration

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"
)

var integrationTestEnabled = flag.Bool("integration", false, "Run integration tests.")

const (
	shaperURL    = "http://shaper:8080"
	metricsURL   = "http://shaper:9090"
	metricsTLS   = "http://shaper-tls:9091"
	nginxURL     = "http://nginx:8080"
	shaperTLSURL = "https://shaper-tls:8443"
	dexURL       = "http://dex:5556"
	upstreamAddr = ":18080"

	callbackURL = "http://main:18082/callback"
)

// scripted is the process-wide scripted upstream.
var scripted = newScriptedUpstream()

func TestMain(m *testing.M) {
	flag.Parse()
	if len(flag.Args()) != 0 {
		log.Fatalf("unexpected arguments: %v", flag.Args())
	}
	if !*integrationTestEnabled {
		log.Println("integration tests disabled; run via Docker Compose (see integration/README.md)")
		os.Exit(0)
	}
	listener, err := net.Listen("tcp", upstreamAddr)
	if err != nil {
		log.Fatalf("listen %s: %v", upstreamAddr, err)
	}
	server := &http.Server{Handler: scripted}
	go func() {
		if err := server.Serve(listener); err != nil && err != http.ErrServerClosed {
			log.Printf("scripted upstream: %v", err)
		}
	}()
	defer server.Close()
	if err := runHarnessctl("wait",
		"-metrics", metricsURL+"/metrics",
		"-metrics", metricsTLS+"/metrics",
		"-http", nginxURL+"/healthz",
		"-timeout", "180s",
	); err != nil {
		log.Fatalf("wait for dependencies: %v", err)
	}
	os.Exit(m.Run())
}

// runHarnessctl executes the driver helper.
func runHarnessctl(args ...string) error {
	cmd := exec.Command("harnessctl", args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("harnessctl %v: %w (stdout %q stderr %q)", args, err, stdout.String(), stderr.String())
	}
	return nil
}

// recordedRequest is one upstream request as the scripted server saw it.
type recordedRequest struct {
	body   []byte
	header http.Header
}

// scriptedUpstream serves one Responses endpoint per provider path and records
// every request.
type scriptedUpstream struct {
	mu       sync.Mutex
	requests map[string][]recordedRequest
}

func newScriptedUpstream() *scriptedUpstream {
	return &scriptedUpstream{requests: map[string][]recordedRequest{}}
}

func (u *scriptedUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	u.mu.Lock()
	u.requests[r.URL.Path] = append(u.requests[r.URL.Path], recordedRequest{body: body, header: r.Header.Clone()})
	u.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if bytes.Contains(body, []byte("suite-reasoning")) {
		_, _ = io.WriteString(w, `{
			"id":"resp_up_r","object":"response","created_at":1710000000,"status":"completed","model":"wire",
			"output":[
				{"id":"rs_up_1","type":"reasoning","status":"completed","summary":[],"encrypted_content":"upstream-opaque-reasoning"},
				{"id":"msg_up_1","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"answer","annotations":[]}]}
			],
			"usage":{"input_tokens":5,"output_tokens":3,"total_tokens":8}
		}`)
		return
	}
	_, _ = io.WriteString(w, `{
		"id":"resp_up_1","object":"response","created_at":1710000000,"status":"completed","model":"wire",
		"output":[{"id":"msg_up_1","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"answer","annotations":[]}]}],
		"usage":{"input_tokens":5,"output_tokens":3,"total_tokens":8}
	}`)
}

// last returns the most recent request recorded for path.
func (u *scriptedUpstream) last(path string) (recordedRequest, bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	requests := u.requests[path]
	if len(requests) == 0 {
		return recordedRequest{}, false
	}
	return requests[len(requests)-1], true
}

// count returns how many requests path received.
func (u *scriptedUpstream) count(path string) int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.requests[path])
}

// post sends one JSON request and returns status, content type, and body.
func post(t *testing.T, client *http.Client, target, body string, header map[string]string) (int, string, string) {
	t.Helper()
	if client == nil {
		client = &http.Client{Timeout: 60 * time.Second}
	}
	req, err := http.NewRequest(http.MethodPost, target, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	for name, value := range header {
		req.Header.Set(name, value)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", target, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	return resp.StatusCode, resp.Header.Get("Content-Type"), string(data)
}

// messagesBody is a minimal Messages request.
func messagesBody() string {
	return `{"model":"m","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`
}

// responsesBody is a minimal Responses request.
func responsesBody() string {
	return `{"model":"m","input":"hi"}`
}

// dexToken obtains a real ID token from Dex through its authorization-code
// flow with the static password user.
func dexToken(t *testing.T) string {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{
		Jar:     jar,
		Timeout: 30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	authorize := dexURL + "/dex/auth?" + url.Values{
		"client_id":     {"shaper-client"},
		"redirect_uri":  {callbackURL},
		"response_type": {"code"},
		"scope":         {"openid email"},
		"state":         {"suite"},
	}.Encode()
	// Follow Dex's own redirects (authorize -> connector -> login form) and
	// stop on the login page.
	target := authorize
	loginPage := ""
	for range 5 {
		resp, err := client.Get(target)
		if err != nil {
			t.Fatalf("dex authorize: %v", err)
		}
		resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			loginPage = target
			break
		}
		location := resp.Header.Get("Location")
		if location == "" {
			t.Fatalf("dex authorize: status %d with no location", resp.StatusCode)
		}
		parsed, err := url.Parse(location)
		if err != nil {
			t.Fatalf("dex authorize location %q: %v", location, err)
		}
		if parsed.IsAbs() {
			target = location
		} else {
			target = dexURL + location
		}
	}
	if loginPage == "" {
		t.Fatal("dex never served a login page")
	}
	resp, err := client.PostForm(loginPage, url.Values{
		"login":    {"alice@example.com"},
		"password": {"password"},
	})
	if err != nil {
		t.Fatalf("dex login: %v", err)
	}
	loginBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	// A successful login bounces back through Dex's connector handler, which
	// finally redirects to the callback; follow the local hops by hand so the
	// code is read from the callback URL.
	location := resp.Header.Get("Location")
	for range 5 {
		if strings.HasPrefix(location, callbackURL) {
			break
		}
		parsed, err := url.Parse(location)
		if err != nil || location == "" {
			t.Fatalf("dex login location %q: %v (login status %d: %.600s)", location, err, resp.StatusCode, loginBody)
		}
		target := location
		if !parsed.IsAbs() {
			target = dexURL + location
		}
		resp, err = client.Get(target)
		if err != nil {
			t.Fatalf("dex follow %s: %v", target, err)
		}
		resp.Body.Close()
		location = resp.Header.Get("Location")
	}
	parsed, err := url.Parse(location)
	if err != nil {
		t.Fatalf("dex callback %q: %v", location, err)
	}
	code := parsed.Query().Get("code")
	if code == "" {
		t.Fatalf("dex callback carried no code: %q", location)
	}
	resp, err = client.PostForm(dexURL+"/dex/token", url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {callbackURL},
		"client_id":     {"shaper-client"},
		"client_secret": {"shaper-secret"},
	})
	if err != nil {
		t.Fatalf("dex token: %v", err)
	}
	defer resp.Body.Close()
	tokenBody, _ := io.ReadAll(resp.Body)
	var token struct {
		IDToken string `json:"id_token"`
	}
	if err := json.Unmarshal(tokenBody, &token); err != nil || token.IDToken == "" {
		t.Fatalf("dex token response carried no id_token: %v (status %d: %.600s)", err, resp.StatusCode, tokenBody)
	}
	return token.IDToken
}

// mtlsClient builds a client presenting the suite's client certificate.
func mtlsClient(t *testing.T, withCertificate bool) *http.Client {
	t.Helper()
	caPEM, err := os.ReadFile("/fixtures/ca.pem")
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		t.Fatal("client CA is not a certificate")
	}
	config := &tls.Config{RootCAs: pool, ServerName: "shaper-tls", MinVersion: tls.VersionTLS12}
	if withCertificate {
		certificate, err := tls.LoadX509KeyPair("/fixtures/client.pem", "/fixtures/client-key.pem")
		if err != nil {
			t.Fatal(err)
		}
		config.Certificates = []tls.Certificate{certificate}
	}
	return &http.Client{
		Timeout:   30 * time.Second,
		Transport: &http.Transport{TLSClientConfig: config},
	}
}

// TestTrustedHeaderAcceptedAndStripped proves the trusted proxy's principal
// header is accepted on the transcoded and native routes and never reaches
// the upstream.
func TestTrustedHeaderAcceptedAndStripped(t *testing.T) {
	for name, tc := range map[string]struct {
		path     string
		body     string
		upstream string
	}{
		"transcoded": {"/trusted/v1/messages", messagesBody(), "/trusted/v1/responses"},
		"native":     {"/trusted/v1/responses", responsesBody(), "/trusted/v1/responses"},
	} {
		t.Run(name, func(t *testing.T) {
			status, _, body := post(t, nil, nginxURL+tc.path, tc.body, map[string]string{"X-Forwarded-User": "alice"})
			if status != http.StatusOK {
				t.Fatalf("trusted proxy: %d %s", status, body)
			}
			recorded, ok := scripted.last(tc.upstream)
			if !ok {
				t.Fatal("the upstream received no request")
			}
			if got := recorded.header.Get("X-Forwarded-User"); got != "" {
				t.Fatalf("the principal header reached the upstream: %q", got)
			}
		})
	}
}

// TestTrustedHeaderSpoofRefused proves a direct peer outside the trusted CIDRs
// is refused before admission, whatever header it sets.
func TestTrustedHeaderSpoofRefused(t *testing.T) {
	before := scripted.count("/trusted/v1/responses")
	status, _, body := post(t, nil, shaperURL+"/trusted/v1/messages", messagesBody(),
		map[string]string{"X-Forwarded-User": "mallory"})
	if status != http.StatusForbidden {
		t.Fatalf("spoofed principal status = %d, want 403: %s", status, body)
	}
	if scripted.count("/trusted/v1/responses") != before {
		t.Fatal("a refused principal reached the upstream")
	}
	var envelope struct {
		Error struct {
			Type string `json:"type"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(body), &envelope); err != nil {
		t.Fatalf("refusal is not the dialect error shape: %v: %s", err, body)
	}
	if envelope.Error.Type != "permission_error" {
		t.Fatalf("refusal type = %q, want permission_error", envelope.Error.Type)
	}
}

// TestTrustedHeaderMissing proves the trusted proxy's request without the
// principal header is a 401.
func TestTrustedHeaderMissing(t *testing.T) {
	status, _, body := post(t, nil, nginxURL+"/trusted/v1/messages", messagesBody(), nil)
	if status != http.StatusUnauthorized {
		t.Fatalf("missing header status = %d, want 401: %s", status, body)
	}
}

// TestJWTVerifiedAndHeaderStripped proves a real Dex token authenticates on
// the transcoded and native routes and the Authorization header is deleted
// before the upstream.
func TestJWTVerifiedAndHeaderStripped(t *testing.T) {
	token := dexToken(t)
	for name, tc := range map[string]struct {
		path string
		body string
	}{
		"transcoded": {"/jwt/v1/messages", messagesBody()},
		"native":     {"/jwt/v1/responses", responsesBody()},
	} {
		t.Run(name, func(t *testing.T) {
			status, _, body := post(t, nil, shaperURL+tc.path, tc.body, map[string]string{"Authorization": "Bearer " + token})
			if status != http.StatusOK {
				t.Fatalf("verified JWT: %d %s", status, body)
			}
			recorded, ok := scripted.last("/jwt/v1/responses")
			if !ok {
				t.Fatal("the upstream received no request")
			}
			if got := recorded.header.Get("Authorization"); got != "" {
				t.Fatalf("the JWT reached the upstream: %q", got)
			}
		})
	}
}

// suiteSigningKey loads the suite-owned EC signing key whose public half the
// jwks mirror publishes.
func suiteSigningKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	raw, err := os.ReadFile("/fixtures/jwks-key.pem")
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode(raw)
	if block == nil {
		t.Fatal("the suite signing key is not PEM")
	}
	key, err := x509.ParseECPrivateKey(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// suiteJWT signs a token with the suite key.
func suiteJWT(t *testing.T, header, claims map[string]any) string {
	t.Helper()
	head, err := json.Marshal(header)
	if err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	input := base64.RawURLEncoding.EncodeToString(head) + "." + base64.RawURLEncoding.EncodeToString(payload)
	digest := sha256.Sum256([]byte(input))
	r, s, err := ecdsa.Sign(rand.Reader, suiteSigningKey(t), digest[:])
	if err != nil {
		t.Fatal(err)
	}
	signature := append(r.FillBytes(make([]byte, 32)), s.FillBytes(make([]byte, 32))...)
	return input + "." + base64.RawURLEncoding.EncodeToString(signature)
}

// TestJWTRejections proves the RFC 8725 refusal set with correctly signed
// tokens: the control token authenticates, and each variation of one header or
// claim is refused, so a refusal cannot come from a bad signature.
func TestJWTRejections(t *testing.T) {
	now := time.Now()
	validClaims := func() map[string]any {
		return map[string]any{
			"iss": "http://dex:5556/dex", "aud": "shaper-client", "sub": "suite-user",
			"iat": now.Unix(), "exp": now.Add(time.Hour).Unix(),
		}
	}
	validHeader := func() map[string]any {
		return map[string]any{"alg": "ES256", "kid": "suite-jwks", "typ": "JWT"}
	}
	control := suiteJWT(t, validHeader(), validClaims())
	if status, _, body := post(t, nil, shaperURL+"/jwt/v1/messages", messagesBody(), map[string]string{"Authorization": "Bearer " + control}); status != http.StatusOK {
		t.Fatalf("control token status = %d, want 200: %s", status, body)
	}

	hmacHeader, _ := json.Marshal(map[string]any{"alg": "HS256", "kid": "suite-jwks"})
	hmacPayload, _ := json.Marshal(validClaims())
	hmacInput := base64.RawURLEncoding.EncodeToString(hmacHeader) + "." + base64.RawURLEncoding.EncodeToString(hmacPayload)
	mac := hmac.New(sha256.New, []byte("test-hmac-secret"))
	mac.Write([]byte(hmacInput))
	hs256 := hmacInput + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))

	expired := validClaims()
	expired["exp"] = now.Add(-time.Hour).Unix()
	wrongIssuer := validClaims()
	wrongIssuer["iss"] = "http://evil.example/dex"
	wrongAudience := validClaims()
	wrongAudience["aud"] = "another-client"
	missingExp := validClaims()
	delete(missingExp, "exp")

	for name, token := range map[string]string{
		"alg none":       base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none"}`)) + "." + base64.RawURLEncoding.EncodeToString([]byte(`{"iss":"http://dex:5556/dex","aud":"shaper-client","sub":"x","exp":9999999999}`)) + ".",
		"alg HS256":      hs256,
		"crit parameter": suiteJWT(t, map[string]any{"alg": "ES256", "kid": "suite-jwks", "crit": []string{"exp"}}, validClaims()),
		"jku parameter":  suiteJWT(t, map[string]any{"alg": "ES256", "kid": "suite-jwks", "jku": "https://evil.example/jwks"}, validClaims()),
		"jwk parameter":  suiteJWT(t, map[string]any{"alg": "ES256", "kid": "suite-jwks", "jwk": map[string]any{"kty": "EC"}}, validClaims()),
		"x5u parameter":  suiteJWT(t, map[string]any{"alg": "ES256", "kid": "suite-jwks", "x5u": "https://evil.example/cert"}, validClaims()),
		"x5c parameter":  suiteJWT(t, map[string]any{"alg": "ES256", "kid": "suite-jwks", "x5c": []string{"cert"}}, validClaims()),
		"wrong issuer":   suiteJWT(t, validHeader(), wrongIssuer),
		"wrong audience": suiteJWT(t, validHeader(), wrongAudience),
		"expired":        suiteJWT(t, validHeader(), expired),
		"missing exp":    suiteJWT(t, validHeader(), missingExp),
		"unknown kid":    suiteJWT(t, map[string]any{"alg": "ES256", "kid": "unknown"}, validClaims()),
	} {
		t.Run(name, func(t *testing.T) {
			status, _, body := post(t, nil, shaperURL+"/jwt/v1/messages", messagesBody(), map[string]string{"Authorization": "Bearer " + token})
			if status != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401: %s", status, body)
			}
			var envelope struct {
				Error struct {
					Type string `json:"type"`
				} `json:"error"`
			}
			if err := json.Unmarshal([]byte(body), &envelope); err != nil || envelope.Error.Type != "authentication_error" {
				t.Fatalf("refusal = %s, want authentication_error", body)
			}
			if strings.Contains(body, token) {
				t.Fatalf("the refusal echoed the rejected credential: %s", body)
			}
		})
	}
}

// TestPrincipalScopesEnvelopeReplay proves a reasoning envelope sealed for one
// caller is restored only for that caller: the trusted-header mount's
// transcoded Messages route opens alice's carrier for alice and drops it for
// bob.
func TestPrincipalScopesEnvelopeReplay(t *testing.T) {
	first := `{"model":"m","max_tokens":32,"messages":[{"role":"user","content":"suite-reasoning"}]}`
	status, _, body := post(t, nil, nginxURL+"/trusted/v1/messages", first, map[string]string{"X-Forwarded-User": "alice"})
	if status != http.StatusOK {
		t.Fatalf("alice turn 1: %d %s", status, body)
	}
	var reply struct {
		Content []struct {
			Type      string `json:"type"`
			Signature string `json:"signature"`
		} `json:"content"`
	}
	if err := json.Unmarshal([]byte(body), &reply); err != nil {
		t.Fatalf("decode alice reply: %v: %s", err, body)
	}
	carrier := ""
	for _, block := range reply.Content {
		if block.Type == "thinking" && block.Signature != "" {
			carrier = block.Signature
		}
	}
	if carrier == "" {
		t.Fatalf("alice's reply carried no envelope carrier: %s", body)
	}
	quoted, err := json.Marshal(carrier)
	if err != nil {
		t.Fatal(err)
	}
	replay := `{"model":"m","max_tokens":32,"messages":[` +
		`{"role":"user","content":"suite-reasoning"},` +
		`{"role":"assistant","content":[{"type":"thinking","thinking":"","signature":` + string(quoted) + `},{"type":"text","text":"answer"}]},` +
		`{"role":"user","content":"continue"}]}`
	for _, tc := range []struct {
		name, user string
		want       bool
	}{
		{"same principal", "alice", true},
		{"other principal", "bob", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := scripted.count("/trusted/v1/responses")
			status, _, body := post(t, nil, nginxURL+"/trusted/v1/messages", replay, map[string]string{"X-Forwarded-User": tc.user})
			if status != http.StatusOK {
				t.Fatalf("replay: %d %s", status, body)
			}
			if scripted.count("/trusted/v1/responses") != before+1 {
				t.Fatal("the replay did not reach the upstream once")
			}
			recorded, _ := scripted.last("/trusted/v1/responses")
			if restored := strings.Contains(string(recorded.body), "upstream-opaque-reasoning"); restored != tc.want {
				t.Errorf("restored = %v, want %v (body %s)", restored, tc.want, recorded.body)
			}
		})
	}
}

// TestMTLSAccepted proves a verified client certificate admits the request and
// its principal reaches the exchange.
func TestMTLSAccepted(t *testing.T) {
	status, _, body := post(t, mtlsClient(t, true), shaperTLSURL+"/mtls/v1/messages", messagesBody(), nil)
	if status != http.StatusOK {
		t.Fatalf("mTLS request: %d %s", status, body)
	}
	if _, ok := scripted.last("/mtls/v1/responses"); !ok {
		t.Fatal("the mTLS request never reached the upstream")
	}
}

// TestMTLSRequiresCertificate proves the listener verifies client certificates:
// without one the handshake fails.
func TestMTLSRequiresCertificate(t *testing.T) {
	resp, err := postErr(mtlsClient(t, false), shaperTLSURL+"/mtls/v1/messages", messagesBody())
	if err == nil {
		resp.Body.Close()
		t.Fatalf("a client without a certificate was served: %d", resp.StatusCode)
	}
	if !strings.Contains(err.Error(), "certificate") && !strings.Contains(err.Error(), "tls") {
		t.Fatalf("unexpected handshake error: %v", err)
	}
}

// postErr is post without the fatal-on-transport-error behavior.
func postErr(client *http.Client, target, body string) (*http.Response, error) {
	req, err := http.NewRequest(http.MethodPost, target, strings.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	return client.Do(req)
}

// TestPrincipalMetrics proves the principal families are exported with their
// closed labels after the refusals above.
func TestPrincipalMetrics(t *testing.T) {
	// Generate one refusal of each mode so the series exist regardless of
	// test order.
	_ = postStatus(t, shaperURL+"/trusted/v1/messages", map[string]string{"X-Forwarded-User": "x"})
	_ = postStatus(t, shaperURL+"/jwt/v1/messages", map[string]string{"Authorization": "Bearer a.b.c"})
	for _, want := range []string{
		`shaper_principal_auth_rejections_total{provider="trusted",mode="trusted_header",reason="untrusted_proxy"}`,
		`shaper_principal_auth_rejections_total{provider="jwt",mode="jwt"`,
		`shaper_principal_jwks_refresh_total{scope="jwt",result="success"}`,
	} {
		if !waitForMetric(t, metricsURL, want) {
			t.Errorf("metrics missing %q", want)
		}
	}
}

// waitForMetric scrapes until the wanted series appears (a refresh result is
// produced by a timer, so it may lag the request that preceded it).
func waitForMetric(t *testing.T, endpoint, want string) bool {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if strings.Contains(metricsBody(t, endpoint), want) {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// postStatus sends one request and returns only its status.
func postStatus(t *testing.T, target string, header map[string]string) int {
	t.Helper()
	status, _, _ := post(t, nil, target, messagesBody(), header)
	return status
}

// metricsBody scrapes one metrics endpoint.
func metricsBody(t *testing.T, endpoint string) string {
	t.Helper()
	resp, err := http.Get(endpoint + "/metrics")
	if err != nil {
		t.Fatalf("scrape metrics: %v", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
