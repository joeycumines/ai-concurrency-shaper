package transcode

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
)

func TestGoogleClientQueryCredentialsPrecedeParameterMapping(t *testing.T) {
	for _, client := range []ClientProtocol{ClientGemini, ClientInteractions} {
		for _, query := range []string{"key=private", "access_token=private", "beta=1;key=private%zz", "KEY%3Dprivate%zz"} {
			t.Run(string(client)+"/"+query, func(t *testing.T) {
				r := httptest.NewRequest(http.MethodPost, "/", nil)
				r.URL.RawQuery = query
				if _, err := upstreamClientQuery(r, client); !errors.Is(err, errGeminiQueryCredential) {
					t.Fatalf("credential query returned %v, want the credential refusal", err)
				}
			})
		}
	}
}

func TestMappedClientQueryMatchesOutboundRequest(t *testing.T) {
	for _, upstream := range []UpstreamProtocol{UpstreamChatCompletions, UpstreamMessages, UpstreamGemini, UpstreamInteractions} {
		t.Run(string(upstream), func(t *testing.T) {
			drop := upstream == UpstreamGemini || upstream == UpstreamInteractions
			h := NewTranscodeHandler(HandlerConfig{
				Mapping: Mapping{
					ClientRoute: RouteKey{Method: http.MethodPost, Path: "/v1/responses"}, ClientProtocol: ClientResponses,
					UpstreamProtocol: upstream, UpstreamPath: "/v1beta", ModelMap: ModelMap{AllowIdentity: true}, Auth: AuthPolicy{Mode: AuthNone},
					AllowedClientQuery: map[string]struct{}{"beta": {}}, LossPolicy: allLossesPolicy(),
				},
				Upstream: mustParseURL(t, "https://upstream.example/api?beta=operator&api-version=pinned"),
			}, func(*http.Request) (*http.Response, error) { t.Fatal("unexpected round trip"); return nil, nil }, nil)
			r := httptest.NewRequest(http.MethodPost, "/v1/responses?beta=client&beta=second", nil)
			_, report, err := h.mappedClientQuery(r)
			if err != nil {
				t.Fatal(err)
			}
			out, err := h.buildUpstreamRequest(r, []byte(`{}`), &ExchangeContext{UpstreamModel: "m", StreamIntent: true})
			if err != nil {
				t.Fatal(err)
			}
			want := []string{"operator", "client", "second"}
			if drop {
				want = []string{"operator"}
			}
			if got := out.URL.Query()["beta"]; !reflect.DeepEqual(got, want) || out.URL.Query().Get("api-version") != "pinned" {
				t.Fatalf("outbound query = %s, want beta=%v and configured api-version", out.URL.RawQuery, want)
			}
			if has := reportHasFeature(report, FeatureClientQuery); has != drop {
				t.Fatalf("query loss = %v, want %v: %+v", has, drop, report)
			}
			if upstream == UpstreamGemini && out.URL.Query().Get("alt") != "sse" {
				t.Fatalf("generated stream selector lost: %s", out.URL)
			}
			if r.URL.RawQuery != "beta=client&beta=second" {
				t.Fatal("query selection mutated the inbound request")
			}
			r.URL.RawQuery = "unallowed=value"
			if _, _, err := h.mappedClientQuery(r); !errors.Is(err, errClientQueryParameter) {
				t.Fatalf("unallowed query: %v", err)
			}
			if _, err := h.buildUpstreamRequest(r, nil, &ExchangeContext{UpstreamModel: "m"}); !errors.Is(err, errClientQueryParameter) {
				t.Fatalf("URL construction accepted an unallowed query: %v", err)
			}
			if drop {
				r.URL.RawQuery = "beta=client"
				h.cfg.Mapping.LossPolicy = StrictLossPolicy()
				if _, _, err := h.mappedClientQuery(r); err == nil {
					t.Fatal("unapproved query loss accepted")
				}
				if _, err := h.buildUpstreamRequest(r, nil, &ExchangeContext{UpstreamModel: "m"}); err == nil {
					t.Fatal("URL construction accepted an unapproved query loss")
				}
			}
		})
	}
}

// TestConsumedClientQueryIsNotForwarded proves the opt-in consume rule: an
// allowed client query parameter is forwarded by default (the proxy is
// transparent to request content and the upstream owns its rules), and only a
// provider configured to consume it drops it - observably, under the
// policy-gated client_query loss - while the configured base query survives and
// with the allowlist still checked first.
func TestConsumedClientQueryIsNotForwarded(t *testing.T) {
	for _, upstream := range []UpstreamProtocol{UpstreamChatCompletions, UpstreamResponses} {
		t.Run(string(upstream), func(t *testing.T) {
			build := func(consumed map[string]struct{}) *TranscodeHandler {
				return NewTranscodeHandler(HandlerConfig{
					Mapping: Mapping{
						ClientRoute:         RouteKey{Method: http.MethodPost, Path: "/v1/messages"},
						ClientProtocol:      ClientMessages,
						UpstreamProtocol:    upstream,
						UpstreamPath:        "/v1/chat/completions",
						ModelMap:            ModelMap{AllowIdentity: true},
						Auth:                AuthPolicy{Mode: AuthNone},
						AllowedClientQuery:  map[string]struct{}{"beta": {}},
						ConsumedClientQuery: consumed,
						LossPolicy:          allLossesPolicy(),
					},
					Upstream: mustParseURL(t, "https://upstream.example/api?beta=operator&api-version=pinned"),
				}, func(*http.Request) (*http.Response, error) {
					t.Fatal("unexpected round trip")
					return nil, nil
				}, nil)
			}
			r := httptest.NewRequest(http.MethodPost, "/v1/messages?beta=true", nil)

			// Default: transparent forwarding, no loss.
			h := build(nil)
			_, report, err := h.mappedClientQuery(r)
			if err != nil {
				t.Fatal(err)
			}
			if reportHasFeature(report, FeatureClientQuery) {
				t.Fatalf("default forwarding recorded a loss: %+v", report)
			}
			out, err := h.buildUpstreamRequest(r, []byte(`{}`), &ExchangeContext{UpstreamModel: "m", StreamIntent: true})
			if err != nil {
				t.Fatal(err)
			}
			if got := out.URL.Query()["beta"]; !reflect.DeepEqual(got, []string{"operator", "true"}) || out.URL.Query().Get("api-version") != "pinned" {
				t.Fatalf("outbound query = %s, want beta forwarded plus the configured api-version", out.URL.RawQuery)
			}

			// Configured consume: dropped observably, base query kept.
			h = build(map[string]struct{}{"beta": {}})
			_, report, err = h.mappedClientQuery(r)
			if err != nil {
				t.Fatal(err)
			}
			if !reportHasFeature(report, FeatureClientQuery) {
				t.Fatalf("consume did not record the client_query loss: %+v", report)
			}
			out, err = h.buildUpstreamRequest(r, []byte(`{}`), &ExchangeContext{UpstreamModel: "m", StreamIntent: true})
			if err != nil {
				t.Fatal(err)
			}
			if got := out.URL.Query()["beta"]; !reflect.DeepEqual(got, []string{"operator"}) || out.URL.Query().Get("api-version") != "pinned" {
				t.Fatalf("outbound query = %s, want only the configured beta", out.URL.RawQuery)
			}

			// The consume drop is policy-gated like every loss.
			h.cfg.Mapping.LossPolicy = StrictLossPolicy()
			if _, _, err := h.mappedClientQuery(r); err == nil {
				t.Fatal("unapproved consume loss accepted")
			}
			h.cfg.Mapping.LossPolicy = allLossesPolicy()

			// Withdrawing the allowlist entry still rejects the request: !beta
			// is a strictness knob, never a forwarding switch.
			h.cfg.Mapping.AllowedClientQuery = nil
			if _, _, err := h.mappedClientQuery(r); !errors.Is(err, errClientQueryParameter) {
				t.Fatalf("unallowed beta: %v", err)
			}
		})
	}
}
