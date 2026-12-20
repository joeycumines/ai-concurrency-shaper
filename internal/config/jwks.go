// Copyright (C) 2026 Joseph Cumines
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU General Public License for more details.
//
// You should have received a copy of the GNU General Public License
// along with this program.  If not, see <https://www.gnu.org/licenses/>.

package config

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/joeycumines/ai-concurrency-shaper/internal/rcclient"
	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode"
	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode/wire"
)

// jwksMaxBodyBytes bounds one fetched key set.
const jwksMaxBodyBytes = 1 << 20

// jwksUnknownKidRefresh is the minimum spacing between on-demand refreshes,
// so unknown-kid spam cannot fork a fetch per request.
const jwksUnknownKidRefresh = 30 * time.Second

// jwksFetchTimeout bounds one remote fetch.
const jwksFetchTimeout = 10 * time.Second

// jwksSource loads the raw key-set document once.
type jwksSource interface {
	load(ctx context.Context) ([]byte, error)
}

// fileJWKSSource reads a key-set file.
type fileJWKSSource struct{ path string }

func (s fileJWKSSource) load(context.Context) ([]byte, error) {
	file, err := os.Open(s.path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	body, err := io.ReadAll(io.LimitReader(file, jwksMaxBodyBytes+1))
	if err != nil {
		return nil, err
	}
	if len(body) > jwksMaxBodyBytes {
		return nil, errors.New("key set exceeds size bound")
	}
	return body, nil
}

// envJWKSSource reads a key-set document from an environment variable.
type envJWKSSource struct{ name string }

func (s envJWKSSource) load(context.Context) ([]byte, error) {
	value, ok := os.LookupEnv(s.name)
	if !ok {
		return nil, fmt.Errorf("environment variable %s is not set", s.name)
	}
	if len(value) > jwksMaxBodyBytes {
		return nil, errors.New("key set exceeds size bound")
	}
	return []byte(value), nil
}

// execJWKSSource runs a command without a shell and reads its output.
type execJWKSSource struct{ argv []string }

func (s execJWKSSource) load(ctx context.Context) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, jwksFetchTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, s.argv[0], s.argv[1:]...)
	cmd.WaitDelay = time.Second
	output := &boundedHelperOutput{limit: jwksMaxBodyBytes}
	cmd.Stdout = output
	err := cmd.Run()
	if output.buffer.Len() > jwksMaxBodyBytes {
		return nil, errors.New("JWKS exec output exceeds size bound")
	}
	if err != nil {
		return nil, errors.New("JWKS exec helper failed")
	}
	return output.buffer.Bytes(), nil
}

// httpsJWKSSource fetches a key set over HTTPS.
type httpsJWKSSource struct {
	url    string
	client *http.Client
}

func (s httpsJWKSSource) load(ctx context.Context) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, jwksFetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, errors.New("JWKS HTTPS request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("JWKS HTTPS status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, jwksMaxBodyBytes+1))
	if err != nil {
		return nil, errors.New("JWKS HTTPS request failed")
	}
	if len(body) > jwksMaxBodyBytes {
		return nil, fmt.Errorf("JWKS key set exceeds %d bytes", jwksMaxBodyBytes)
	}
	return body, nil
}

// jwkSet holds the current key set and, for a remote source, its refresh
// lifecycle.
type jwkSet struct {
	source      jwksSource
	refreshable bool
	refresh     time.Duration
	onRefresh   func(result string)

	refreshMu    sync.Mutex
	closeOnce    sync.Once
	mu           sync.Mutex
	keys         []jwk
	lastLoad     time.Time
	lastAttempt  time.Time
	ctx          context.Context
	cancel       context.CancelFunc
	refreshDone  chan struct{}
	refreshFails int
}

// parseJWKSSource parses the -transcode-principal-jwks grammar.
func parseJWKSSource(raw, caRaw string) (jwksSource, bool, error) {
	switch {
	case strings.HasPrefix(raw, "file:"):
		path := strings.TrimPrefix(raw, "file:")
		if path == "" {
			return nil, false, errors.New("-transcode-principal-jwks file: requires a path")
		}
		return fileJWKSSource{path: path}, false, nil
	case strings.HasPrefix(raw, "env:"):
		name := strings.TrimPrefix(raw, "env:")
		if !validEnvVarName(name) {
			return nil, false, fmt.Errorf("-transcode-principal-jwks env: invalid variable name %q", name)
		}
		return envJWKSSource{name: name}, false, nil
	case strings.HasPrefix(raw, "exec:"):
		var argv []string
		if err := json.Unmarshal([]byte(strings.TrimPrefix(raw, "exec:")), &argv); err != nil || len(argv) == 0 || argv[0] == "" {
			return nil, false, errors.New(`-transcode-principal-jwks exec: requires a JSON array of strings, e.g. exec:["/abs/cmd","arg"]`)
		}
		return execJWKSSource{argv: argv}, false, nil
	case strings.HasPrefix(raw, "https://"):
		parsed, err := url.Parse(raw)
		if err != nil || parsed.Host == "" {
			return nil, false, errors.New("-transcode-principal-jwks: invalid HTTPS URL")
		}
		if parsed.User != nil || parsed.Fragment != "" {
			return nil, false, errors.New("-transcode-principal-jwks: HTTPS URL must not carry credentials or fragments")
		}
		pool, err := jwksCAPool(caRaw)
		if err != nil {
			return nil, false, err
		}
		transport := http.DefaultTransport.(*http.Transport).Clone()
		transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: pool}
		client := &http.Client{
			Transport: transport,
			// The configured HTTPS origin is the trust anchor: a redirect
			// could silently downgrade or move the key set.
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
		return httpsJWKSSource{url: raw, client: client}, true, nil
	default:
		return nil, false, errors.New("-transcode-principal-jwks: want file:PATH, env:VAR, exec:[JSON argv], or an https URL")
	}
}

// jwksCAPool builds the CA pool for a remote key set, or the system pool.
func jwksCAPool(caRaw string) (*x509.CertPool, error) {
	if caRaw == "" {
		return nil, nil
	}
	pem, err := rcclient.DecodeMaterial(caRaw)
	if err != nil {
		return nil, fmt.Errorf("-transcode-principal-jwks-ca: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, errors.New("-transcode-principal-jwks-ca: no certificate found")
	}
	return pool, nil
}

// newJWKSet parses the source, loads it once, and starts the refresh loop for
// a remote source.
func newJWKSet(raw, caRaw string, refresh time.Duration, onRefresh func(string)) (*jwkSet, error) {
	source, refreshable, err := parseJWKSSource(raw, caRaw)
	if err != nil {
		return nil, err
	}
	set := &jwkSet{source: source, refreshable: refreshable, refresh: refresh, onRefresh: onRefresh}
	set.mu.Lock()
	if err := set.loadLocked(context.Background()); err != nil {
		set.mu.Unlock()
		return nil, fmt.Errorf("-transcode-principal-jwks: %w", err)
	}
	set.mu.Unlock()
	if refreshable {
		set.ctx, set.cancel = context.WithCancel(context.Background())
		set.refreshDone = make(chan struct{})
		go set.refreshLoop()
	}
	return set, nil
}

// loadLocked replaces the key set from the source. The caller holds mu.
func (s *jwkSet) loadLocked(ctx context.Context) error {
	s.lastAttempt = time.Now()
	body, err := s.source.load(ctx)
	if err != nil {
		return err
	}
	keys, err := parseJWKS(body)
	if err != nil {
		return err
	}
	s.keys = keys
	s.lastLoad = time.Now()
	return nil
}

// parseJWKS decodes a key-set document.
func parseJWKS(body []byte) ([]jwk, error) {
	var doc struct {
		Keys []jwk `json:"keys"`
	}
	if err := wire.DecodeTolerant(body, &doc); err != nil {
		return nil, fmt.Errorf("the key set is not a JWKS document: %w", err)
	}
	if len(doc.Keys) == 0 {
		return nil, errors.New("the key set contains no keys")
	}
	return doc.Keys, nil
}

// refreshLoop periodically reloads a remote key set until Close cancels it.
func (s *jwkSet) refreshLoop() {
	defer close(s.refreshDone)
	ticker := time.NewTicker(s.refresh)
	defer ticker.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
			if !s.refreshMu.TryLock() {
				continue
			}
			s.mu.Lock()
			s.lastAttempt = time.Now()
			s.mu.Unlock()
			body, err := s.source.load(s.ctx)
			var keys []jwk
			if err == nil {
				keys, err = parseJWKS(body)
			}
			s.mu.Lock()
			if err != nil {
				s.refreshFails++
			} else {
				s.refreshFails = 0
				s.keys = keys
				s.lastLoad = time.Now()
			}
			s.mu.Unlock()
			s.refreshMu.Unlock()
			if err != nil {
				s.reportRefresh("error")
			} else {
				s.reportRefresh("success")
			}
		}
	}
}

// Close stops the refresh loop.
func (s *jwkSet) Close() error {
	if s == nil || s.cancel == nil {
		return nil
	}
	s.closeOnce.Do(func() {
		s.cancel()
		<-s.refreshDone
		// Join an on-demand fetch as well. A new one refuses the closed context.
		s.refreshMu.Lock()
		defer s.refreshMu.Unlock()
		s.mu.Lock()
		s.keys = nil
		s.mu.Unlock()
	})
	return nil
}

// keysFor returns the candidate keys for kid and alg. An unknown kid triggers
// one rate-limited refresh of a remote set before giving up; a token without a
// kid may try at most eight matching-algorithm keys.
func (s *jwkSet) keysFor(ctx context.Context, kid, alg string) ([]jwk, error) {
	if keys := s.snapshot(kid, alg); len(keys) > 0 {
		return keys, nil
	}
	if !s.refreshable {
		return nil, invalidJWKSKeyError()
	}
	if !s.maybeRefresh(ctx) {
		return nil, invalidJWKSKeyError()
	}
	if keys := s.snapshot(kid, alg); len(keys) > 0 {
		return keys, nil
	}
	return nil, invalidJWKSKeyError()
}

// invalidJWKSKeyError is the caller-fault refusal for a token naming no
// configured key.
func invalidJWKSKeyError() error {
	return &transcode.PrincipalAuthError{
		Status:  http.StatusUnauthorized,
		Type:    "authentication_error",
		Code:    "invalid_principal_credentials",
		Message: "the JWT names no key in the configured key set",
	}
}

// snapshot returns the matching keys under the current set.
func (s *jwkSet) snapshot(kid, alg string) []jwk {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []jwk
	for _, key := range s.keys {
		if kid != "" && key.Kid != kid {
			continue
		}
		if !key.supports(alg) {
			continue
		}
		out = append(out, key)
		if kid == "" && len(out) >= 8 {
			break
		}
	}
	return out
}

// supports reports whether the key plausibly verifies alg.
func (k jwk) supports(alg string) bool {
	if k.Alg != "" {
		return k.Alg == alg
	}
	switch alg {
	case "RS256", "RS384", "RS512", "PS256", "PS384", "PS512":
		return k.Kty == "RSA"
	case "ES256", "ES384", "ES512":
		return k.Kty == "EC"
	case "EdDSA":
		return k.Kty == "OKP" && k.Crv == "Ed25519"
	}
	return false
}

// maybeRefresh reloads the set at most once per jwksUnknownKidRefresh,
// reporting the attempt's outcome for the refresh metric. The fetch runs
// outside the lock: a slow IdP must not stall every verification.
func (s *jwkSet) maybeRefresh(ctx context.Context) bool {
	if !s.refreshMu.TryLock() {
		s.reportRefresh("rate_limited")
		return false
	}
	defer s.refreshMu.Unlock()
	if s.ctx.Err() != nil || ctx.Err() != nil {
		return false
	}
	s.mu.Lock()
	if time.Since(s.lastAttempt) < jwksUnknownKidRefresh {
		s.mu.Unlock()
		s.reportRefresh("rate_limited")
		return false
	}
	// Claim the attempt so concurrent unknowns do not each fetch.
	s.lastAttempt = time.Now()
	s.mu.Unlock()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(s.ctx, cancel)
	defer stop()
	body, err := s.source.load(ctx)
	if err != nil {
		s.reportRefresh("error")
		return false
	}
	keys, err := parseJWKS(body)
	if err != nil {
		s.reportRefresh("error")
		return false
	}
	s.mu.Lock()
	s.keys = keys
	s.lastLoad = time.Now()
	s.mu.Unlock()
	s.reportRefresh("success")
	return true
}

// reportRefresh publishes one refresh outcome.
func (s *jwkSet) reportRefresh(result string) {
	if s.onRefresh != nil {
		s.onRefresh(result)
	}
}
