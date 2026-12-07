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

package transcode

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/joeycumines/ai-concurrency-shaper/internal/metrics"
)

func TestGeminiSignatureStorePutGet(t *testing.T) {
	store := NewGeminiSignatureStore(GeminiSignatureConfig{Capacity: 8, TTL: time.Minute})
	if _, ok := store.Get("prov", "call_1"); ok {
		t.Fatal("empty store returned a signature")
	}
	store.Put("prov", "call_1", "sig-1")
	got, ok := store.Get("prov", "call_1")
	if !ok || got != "sig-1" {
		t.Fatalf("Get = %q, %v; want sig-1, true", got, ok)
	}
	// Overwrite refreshes.
	store.Put("prov", "call_1", "sig-2")
	if got, _ := store.Get("prov", "call_1"); got != "sig-2" {
		t.Fatalf("after overwrite Get = %q, want sig-2", got)
	}
}

func TestGeminiSignatureStoreScopeIsolation(t *testing.T) {
	store := NewGeminiSignatureStore(GeminiSignatureConfig{})
	store.Put("prov-a", "call_1", "sig-a")
	store.Put("prov-b", "call_1", "sig-b")
	if got, ok := store.Get("prov-a", "call_1"); !ok || got != "sig-a" {
		t.Fatalf("prov-a = %q, %v; want sig-a, true", got, ok)
	}
	if got, ok := store.Get("prov-b", "call_1"); !ok || got != "sig-b" {
		t.Fatalf("prov-b = %q, %v; want sig-b, true", got, ok)
	}
	if _, ok := store.Get("prov-c", "call_1"); ok {
		t.Fatal("foreign scope returned a signature")
	}
}

func TestGeminiSignatureStoreTTLExpiry(t *testing.T) {
	store := NewGeminiSignatureStore(GeminiSignatureConfig{Capacity: 8, TTL: time.Minute})
	now := time.Now()
	store.now = func() time.Time { return now }
	store.Put("prov", "call_1", "sig")
	if _, ok := store.Get("prov", "call_1"); !ok {
		t.Fatal("fresh signature expired immediately")
	}
	now = now.Add(2 * time.Minute)
	if _, ok := store.Get("prov", "call_1"); ok {
		t.Fatal("expired signature was returned")
	}
	// An expired entry is also evicted on the next Put.
	store.Put("prov", "call_2", "sig2")
	if store.Len() != 1 {
		t.Fatalf("Len = %d, want 1 (expired entry evicted)", store.Len())
	}
}

func TestGeminiSignatureStoreCapacityEvictionOrder(t *testing.T) {
	store := NewGeminiSignatureStore(GeminiSignatureConfig{Capacity: 2, TTL: time.Hour})
	store.Put("prov", "a", "1")
	store.Put("prov", "b", "2")
	store.Put("prov", "c", "3") // evicts a (oldest)
	if _, ok := store.Get("prov", "a"); ok {
		t.Fatal("oldest entry a survived capacity eviction")
	}
	if _, ok := store.Get("prov", "b"); !ok {
		t.Fatal("entry b was evicted too early")
	}
	if _, ok := store.Get("prov", "c"); !ok {
		t.Fatal("newest entry c missing")
	}
	// Re-putting b does not refresh its insertion order (eviction is
	// oldest-inserted-first, exactly like the continuity store), so b is
	// still the oldest and d's insert evicts b, not c.
	store.Put("prov", "b", "2b")
	store.Put("prov", "d", "4") // evicts b
	if _, ok := store.Get("prov", "b"); ok {
		t.Fatal("oldest entry b survived capacity eviction after re-put")
	}
	if _, ok := store.Get("prov", "c"); !ok {
		t.Fatal("entry c was evicted instead of the oldest b")
	}
	if got, ok := store.Get("prov", "d"); !ok || got != "4" {
		t.Fatalf("newest entry d = %q, %v; want 4, true", got, ok)
	}
}

func TestGeminiSignatureStoreOversizeAndEmptyNotStored(t *testing.T) {
	store := NewGeminiSignatureStore(GeminiSignatureConfig{Capacity: 4, TTL: time.Hour})
	store.Put("prov", "big", string(make([]byte, maxGeminiSignatureBytes+1)))
	store.Put("prov", "empty", "")
	store.Put("prov", "", "sig")
	if store.Len() != 0 {
		t.Fatalf("Len = %d, want 0 (oversize/empty/empty-id not stored)", store.Len())
	}
	store.Put("prov", "edge", string(make([]byte, maxGeminiSignatureBytes)))
	if store.Len() != 1 {
		t.Fatalf("Len = %d, want 1 (exactly-at-bound signature stored)", store.Len())
	}
}

func TestGeminiSignatureStoreDefaults(t *testing.T) {
	store := NewGeminiSignatureStore(GeminiSignatureConfig{})
	if store.Capacity() != DefaultGeminiSignatureCapacity {
		t.Fatalf("Capacity = %d, want %d", store.Capacity(), DefaultGeminiSignatureCapacity)
	}
	if store.TTL() != DefaultGeminiSignatureTTL {
		t.Fatalf("TTL = %s, want %s", store.TTL(), DefaultGeminiSignatureTTL)
	}
}

func TestGeminiSignatureStoreNilSafe(t *testing.T) {
	var store *GeminiSignatureStore
	store.Put("prov", "call", "sig") // must not panic
	if _, ok := store.Get("prov", "call"); ok {
		t.Fatal("nil store returned a signature")
	}
	if store.Len() != 0 || store.Capacity() != 0 || store.TTL() != 0 {
		t.Fatal("nil store reported non-zero stats")
	}
}

func TestGeminiSignatureStoreConcurrent(t *testing.T) {
	store := NewGeminiSignatureStore(GeminiSignatureConfig{Capacity: 64, TTL: time.Hour})
	var wg sync.WaitGroup
	for i := range 16 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			id := string(rune('a'+i%26)) + "-call"
			for range 100 {
				store.Put("prov", id, "sig")
				_, _ = store.Get("prov", id)
			}
		}(i)
	}
	wg.Wait()
	if store.Len() > 64 {
		t.Fatalf("Len = %d exceeds capacity 64", store.Len())
	}
}

// TestGeminiSignatureStoreHonorsExchangeScopeIsolation proves the automatic
// Gemini function-call signature store cannot bypass reasoning scope isolation:
// signatures are scoped by provider, upstream model, credential source, and
// forwarded inbound credential across both streaming and non-streaming turns,
// and raw credentials never appear in cache keys.
func TestGeminiSignatureStoreHonorsExchangeScopeIsolation(t *testing.T) {
	const aliceSig = "YWxpY2UtcHJpdmF0ZS1zaWduYXR1cmU="
	const callID = "call_alice"

	nonStreamReply := `{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"` + callID + `","name":"f","args":{}},"thoughtSignature":"` + aliceSig + `"}]},"finishReason":"STOP","index":0}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":3,"totalTokenCount":8},"modelVersion":"gemini-2.5-flash"}`
	streamReply := "data: " + nonStreamReply + "\n\n"

	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%v", stream), func(t *testing.T) {
			store := NewGeminiSignatureStore(GeminiSignatureConfig{})
			codec := mustEphemeralCodec(t)
			met := metrics.NewCollector()

			newHandler := func(account string, reply string, streamUpstream bool, received *string, gotKey *string) *TranscodeHandler {
				mapping := Mapping{
					ClientRoute:      mustRouteKeyForTest(t, http.MethodPost, "/v1/responses"),
					ClientProtocol:   ClientResponses,
					UpstreamProtocol: UpstreamGemini,
					UpstreamPath:     "/v1beta",
					ModelMap:         ModelMap{AllowIdentity: true},
					LossPolicy: LossPolicy{Allowed: map[Feature]struct{}{
						FeatureAuthenticatedThinking:             {},
						FeatureGeminiThoughtSignaturePlaceholder: {},
						FeatureGeminiUsageBreakdown:              {},
						FeatureGeminiModelStatus:                 {},
						FeatureGeminiToolStrictness:              {},
						FeatureResponsesControls:                 {},
					}},
					Auth:              AuthPolicy{Mode: AuthGoogAPIKey, Inbound: true},
					ReasoningCodec:    codec,
					ReasoningProvider: "gemini-prov",
					ReasoningAccount:  account,
				}
				ct := "application/json"
				if streamUpstream {
					ct = "text/event-stream"
				}
				return NewTranscodeHandler(HandlerConfig{
					Mapping:              mapping,
					Upstream:             &url.URL{Scheme: "https", Host: "upstream.example"},
					GeminiSignatures:     store,
					GeminiSignatureScope: "gemini-prov",
					EnvelopeMiss:         met.IncReasoningEnvelopeMiss,
				}, func(req *http.Request) (*http.Response, error) {
					raw, _ := io.ReadAll(req.Body)
					*received = string(raw)
					*gotKey = req.Header.Get("X-Goog-Api-Key")
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {ct}},
						Body:       io.NopCloser(strings.NewReader(reply)),
					}, nil
				}, nil)
			}

			// Turn 1: Alice receives a signed function call (and an envelope).
			var received, gotKey string
			firstReply := nonStreamReply
			if stream {
				firstReply = streamReply
			}
			h1 := newHandler("|inbound", firstReply, stream, &received, &gotKey)
			firstBody := fmt.Sprintf(`{"model":"gemini-2.5-flash","stream":%v,"input":"hi","tools":[{"type":"function","name":"f","strict":false,"parameters":{"type":"object"}}]}`, stream)
			req1 := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(firstBody))
			req1.Header.Set("Authorization", "Bearer alice-secret-cred")
			rec1 := httptest.NewRecorder()
			h1.ServeHTTP(rec1, req1)
			if rec1.Code != http.StatusOK {
				t.Fatalf("alice turn 1: %d %s", rec1.Code, rec1.Body)
			}
			if store.Len() != 1 {
				t.Fatalf("signature store len = %d, want 1", store.Len())
			}
			for key := range store.entries {
				if strings.Contains(key, "alice-secret-cred") {
					t.Fatalf("signature store key contains raw inbound credential: %q", key)
				}
			}

			// Extract Alice's envelope from Turn 1 output.
			var envelopeToken string
			if m := envelopeValue.FindString(rec1.Body.String()); m != "" {
				envelopeToken = m
			}
			if envelopeToken == "" {
				t.Fatalf("turn 1 returned no envelope: %s", rec1.Body)
			}

			okReply := `{"candidates":[{"content":{"role":"model","parts":[{"text":"done"}]},"finishReason":"STOP","index":0}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":2,"totalTokenCount":7},"modelVersion":"gemini-2.5-flash"}`
			replayBody := func(model, envelope string) string {
				var items []string
				items = append(items, `{"type":"message","role":"user","content":"hi"}`)
				if envelope != "" {
					items = append(items, `{"type":"reasoning","summary":[],"encrypted_content":`+strconv.Quote(envelope)+`}`)
				}
				items = append(items,
					`{"type":"function_call","call_id":"`+callID+`","name":"f","arguments":"{}"}`,
					`{"type":"function_call_output","call_id":"`+callID+`","output":"ok"}`,
				)
				return fmt.Sprintf(`{"model":%q,"input":[%s],"tools":[{"type":"function","name":"f","strict":false,"parameters":{"type":"object"}}]}`, model, strings.Join(items, ","))
			}

			// Turn 2a: Alice replaying same model without envelope restores from cache.
			h2 := newHandler("|inbound", okReply, false, &received, &gotKey)
			req2a := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(replayBody("gemini-2.5-flash", "")))
			req2a.Header.Set("Authorization", "Bearer alice-secret-cred")
			rec2a := httptest.NewRecorder()
			h2.ServeHTTP(rec2a, req2a)
			if rec2a.Code != http.StatusOK || gotKey != "alice-secret-cred" || !strings.Contains(received, aliceSig) {
				t.Fatalf("alice same-scope replay failed: code=%d key=%q body=%s", rec2a.Code, gotKey, received)
			}

			// Turn 2b: Bob replaying Alice's envelope AND call_id must NOT get Alice's signature.
			req2b := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(replayBody("gemini-2.5-flash", envelopeToken)))
			req2b.Header.Set("Authorization", "Bearer bob-secret-cred")
			rec2b := httptest.NewRecorder()
			h2.ServeHTTP(rec2b, req2b)
			if rec2b.Code != http.StatusOK || gotKey != "bob-secret-cred" {
				t.Fatalf("bob with envelope: code=%d key=%q body=%s", rec2b.Code, gotKey, rec2b.Body)
			}
			if strings.Contains(received, aliceSig) {
				t.Fatalf("bob with Alice's envelope received Alice's cached signature: %s", received)
			}
			if !strings.Contains(received, skipThoughtSignatureValidator) {
				t.Fatalf("bob with Alice's envelope did not receive placeholder: %s", received)
			}
			if met.Snapshot().EnvelopeMisses[ReasoningEnvelopeMissForeignScope] != 1 {
				t.Fatalf("expected 1 foreign_scope miss, got %+v", met.Snapshot().EnvelopeMisses)
			}

			// Turn 2c: Bob omitting the envelope and sending only Alice's call_id must NOT get Alice's signature.
			req2c := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(replayBody("gemini-2.5-flash", "")))
			req2c.Header.Set("Authorization", "Bearer bob-secret-cred")
			rec2c := httptest.NewRecorder()
			h2.ServeHTTP(rec2c, req2c)
			if rec2c.Code != http.StatusOK || strings.Contains(received, aliceSig) || !strings.Contains(received, skipThoughtSignatureValidator) {
				t.Fatalf("bob without envelope leaked Alice's signature: code=%d body=%s", rec2c.Code, received)
			}

			// Turn 2d: Alice switching upstream models must NOT get the previous model's cached signature.
			req2d := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(replayBody("gemini-2.5-pro", "")))
			req2d.Header.Set("Authorization", "Bearer alice-secret-cred")
			rec2d := httptest.NewRecorder()
			h2.ServeHTTP(rec2d, req2d)
			if rec2d.Code != http.StatusOK || strings.Contains(received, aliceSig) || !strings.Contains(received, skipThoughtSignatureValidator) {
				t.Fatalf("cross-model replay leaked cached signature: code=%d body=%s", rec2d.Code, received)
			}

			// Turn 2e: Different credential account must NOT get the previous account's cached signature.
			hOtherAccount := newHandler("other|inbound", okReply, false, &received, &gotKey)
			req2e := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(replayBody("gemini-2.5-flash", "")))
			req2e.Header.Set("Authorization", "Bearer alice-secret-cred")
			rec2e := httptest.NewRecorder()
			hOtherAccount.ServeHTTP(rec2e, req2e)
			if rec2e.Code != http.StatusOK || strings.Contains(received, aliceSig) || !strings.Contains(received, skipThoughtSignatureValidator) {
				t.Fatalf("cross-account replay leaked cached signature: code=%d body=%s", rec2e.Code, received)
			}
		})
	}
}

func mustRouteKeyForTest(t *testing.T, method, path string) RouteKey {
	t.Helper()
	key, err := NewRouteKey(method, path)
	if err != nil {
		t.Fatal(err)
	}
	return key
}
