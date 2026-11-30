package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/joeycumines/ai-concurrency-shaper/internal/auth"
	"github.com/joeycumines/ai-concurrency-shaper/internal/metrics"
	"github.com/joeycumines/ai-concurrency-shaper/internal/queue"
	"github.com/joeycumines/ai-concurrency-shaper/internal/route"
	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode"
)

// interactionsProxy serves one client path over an upstream that records what
// it receives and answers with reply.
func interactionsProxy(t *testing.T, contentType, reply string, opts ...Option) (*Proxy, *http.Request, *string) {
	t.Helper()
	received, body := new(http.Request), new(string)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		*received, *body = *r, string(raw)
		w.Header().Set("Content-Type", contentType)
		_, _ = io.WriteString(w, reply)
	}))
	t.Cleanup(upstream.Close)
	u, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	p, err := New(append([]Option{
		WithUpstream(u),
		WithMatcher(route.NewMatcher(route.DefaultPatterns())),
		WithLimiter(queue.NewLimiterWithCooldown(4, 0)),
		WithMetrics(metrics.NewCollector()),
	}, opts...)...)
	if err != nil {
		t.Fatal(err)
	}
	return p, received, body
}

func postInteractions(p *Proxy, target, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, target, strings.NewReader(body))
	req.Header.Set("X-Goog-Api-Key", "client")
	p.ServeHTTP(rec, req)
	return rec
}

func TestNativeInteractions(t *testing.T) {
	native := WithNativeRoutes(NativeRoute{
		RouteKey: transcode.RouteKey{Method: http.MethodPost, Path: "/v1beta/interactions"},
		Protocol: transcode.NativeInteractions,
		ModelMap: transcode.ModelMap{Exact: map[string]transcode.ModelMapping{
			"alias": {UpstreamModel: "real", ClientResponseModel: "alias", Via: transcode.NativeInteractions},
		}},
	})
	policy := WithAuthPolicy(&auth.AuthPolicy{Mode: auth.AuthAPIKey, Secret: auth.NewStaticSecretSource("target")})
	const stream = "event: interaction.created\ndata: {\"anything\":1}\n\n: comment\n\nevent: done\ndata: [DONE]\n\n"
	p, received, body := interactionsProxy(t, "text/event-stream", stream, native, policy)
	// Every member the conversion would refuse is the upstream's to judge.
	const request = `{"agent":"a" , "model": "alias","input":[{"type":"new_step","x":1.50}],"stream":true}`
	rec := postInteractions(p, "/v1beta/interactions", request)
	if rec.Code != http.StatusOK || rec.Body.String() != stream {
		t.Fatalf("%d %q", rec.Code, rec.Body)
	}
	if want := strings.Replace(request, `"alias"`, `"real"`, 1); *body != want {
		t.Fatalf("upstream received %s\nwant %s", *body, want)
	}
	if got := received.Header.Get("X-Goog-Api-Key"); got != "target" {
		t.Fatalf("upstream credential %q", got)
	}
	if rec := postInteractions(p, "/v1beta/interactions?key=secret", request); rec.Code != http.StatusBadRequest || strings.Contains(rec.Body.String(), "secret") {
		t.Fatalf("a query credential: %d %s", rec.Code, rec.Body)
	}
	if rec := postInteractions(p, "/v1beta/interactions", `{"model":"absent"}`); rec.Code == http.StatusOK || !strings.Contains(rec.Body.String(), `"code"`) {
		t.Fatalf("an unknown model: %d %s", rec.Code, rec.Body)
	}
	// Retrieval and cancellation are not create routes.
	if rec := postInteractions(p, "/v1beta/interactions/v1_x/cancel", `{}`); rec.Code != http.StatusOK || received.URL.Path != "/v1beta/interactions/v1_x/cancel" {
		t.Fatalf("cancel: %d %s", rec.Code, received.URL)
	}
}

func interactionsMapping(client transcode.ClientProtocol, path string, upstream transcode.UpstreamProtocol, upstreamPath string) Option {
	return WithTranscodeMapping(TranscodeMapping{Mapping: transcode.Mapping{
		ClientRoute:      transcode.RouteKey{Method: http.MethodPost, Path: path},
		ClientProtocol:   client,
		UpstreamProtocol: upstream,
		UpstreamPath:     upstreamPath,
		ModelMap:         transcode.ModelMap{AllowIdentity: true},
		Auth:             transcode.AuthPolicy{Mode: transcode.AuthGoogAPIKey, Secret: auth.NewStaticSecretSource("target")},
		LossPolicy: transcode.LossPolicy{Allowed: map[transcode.Feature]struct{}{
			transcode.FeatureUsageCacheReadUnknown: {}, transcode.FeatureUsageCacheWriteUnknown: {}, transcode.FeatureUsageReasoningUnknown: {},
		}},
	}})
}

func TestInteractionsUpstreamReceivesTargetAuth(t *testing.T) {
	p, received, body := interactionsProxy(t, "application/json",
		`{"id":"v1_x","status":"completed","steps":[{"type":"model_output","content":[{"type":"text","text":"ok"}]}],"usage":{"total_input_tokens":1,"total_output_tokens":1}}`,
		interactionsMapping(transcode.ClientResponses, "/v1/responses", transcode.UpstreamInteractions, "/v1beta/interactions"))
	rec := postInteractions(p, "/v1/responses", `{"model":"m","input":"hi"}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok"`) {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if received.URL.Path != "/v1beta/interactions" || received.URL.RawQuery != "" || received.Header.Get("X-Goog-Api-Key") != "target" {
		t.Fatalf("upstream received %s %v %s", received.URL, received.Header, *body)
	}
}

func TestInteractionsClientOverChat(t *testing.T) {
	p, received, _ := interactionsProxy(t, "text/event-stream",
		"data: {\"id\":\"c\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: {\"id\":\"c\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"m\",\"choices\":[],\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":1,\"total_tokens\":2}}\n\ndata: [DONE]\n\n",
		interactionsMapping(transcode.ClientInteractions, "/v1beta/interactions", transcode.UpstreamChatCompletions, "/v1/chat/completions"))
	rec := postInteractions(p, "/v1beta/interactions?alt=sse", `{"model":"m","input":"hi","stream":true}`)
	out := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(out, "event: interaction.completed") || !strings.HasSuffix(out, "event: done\ndata: [DONE]\n\n") {
		t.Fatalf("%d %s", rec.Code, out)
	}
	if received.URL.Path != "/v1/chat/completions" || received.URL.RawQuery != "" || received.Header.Get("X-Goog-Api-Key") != "target" {
		t.Fatalf("upstream received %s %v", received.URL, received.Header)
	}
	for _, target := range []string{"/v1beta/interactions?key=secret", "/v1beta/interactions?nope=1"} {
		if rec := postInteractions(p, target, `{"model":"m","input":"hi"}`); rec.Code != http.StatusBadRequest || strings.Contains(rec.Body.String(), "secret") {
			t.Errorf("%s: %d %s", target, rec.Code, rec.Body)
		}
	}
}

// The model's declared dialect picks the target, whatever the mapping order,
// and a natively served path falls through to a mapping for other models.
func TestInteractionsDispatchFollowsTheModel(t *testing.T) {
	models := transcode.ModelMap{Exact: map[string]transcode.ModelMapping{
		"ia":   {UpstreamModel: "ia-wire", ClientResponseModel: "ia", Via: transcode.NativeInteractions},
		"chat": {UpstreamModel: "chat-wire", ClientResponseModel: "chat", Via: transcode.NativeChat},
	}}
	mapping := func(client transcode.ClientProtocol, path string, upstream transcode.UpstreamProtocol, upstreamPath string) Option {
		return WithTranscodeMapping(TranscodeMapping{Mapping: transcode.Mapping{
			ClientRoute: transcode.RouteKey{Method: http.MethodPost, Path: path}, ClientProtocol: client,
			UpstreamProtocol: upstream, UpstreamPath: upstreamPath, ModelMap: models, Auth: transcode.AuthPolicy{Mode: transcode.AuthNone},
		}})
	}
	check := func(t *testing.T, path string, opts ...Option) {
		t.Helper()
		p, received, body := interactionsProxy(t, "application/json", `{}`, opts...)
		for model, want := range map[string]string{"ia": "/v1beta/interactions", "chat": "/v1/chat/completions"} {
			received.URL = &url.URL{}
			postInteractions(p, path, `{"model":"`+model+`","input":"hi"}`)
			if received.URL.Path != want || !strings.Contains(*body, model+"-wire") {
				t.Errorf("%s went to %q with %s, want %s", model, received.URL.Path, *body, want)
			}
		}
	}
	ia := mapping(transcode.ClientResponses, "/v1/responses", transcode.UpstreamInteractions, "/v1beta/interactions")
	chat := mapping(transcode.ClientResponses, "/v1/responses", transcode.UpstreamChatCompletions, "/v1/chat/completions")
	t.Run("interactions first", func(t *testing.T) { check(t, "/v1/responses", ia, chat) })
	t.Run("chat first", func(t *testing.T) { check(t, "/v1/responses", chat, ia) })
	t.Run("native with a mapping", func(t *testing.T) {
		check(t, "/v1beta/interactions",
			WithNativeRoutes(NativeRoute{
				RouteKey: transcode.RouteKey{Method: http.MethodPost, Path: "/v1beta/interactions"},
				Protocol: transcode.NativeInteractions, ModelMap: models,
			}),
			mapping(transcode.ClientInteractions, "/v1beta/interactions", transcode.UpstreamChatCompletions, "/v1/chat/completions"))
	})
}
