package proxy

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/joeycumines/ai-concurrency-shaper/internal/circuitbreaker"
	"github.com/joeycumines/ai-concurrency-shaper/internal/metrics"
	"github.com/joeycumines/ai-concurrency-shaper/internal/queue"
	"github.com/joeycumines/ai-concurrency-shaper/internal/route"
	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode"
)

// A denied loss and an unsafe rewrite are both local failures. Even after
// queue comments commit the SSE representation, they must not count as an
// upstream outcome or leave the breaker's half-open probe occupied.
func TestProxyNativeEnumRefusalCancelsProbe(t *testing.T) {
	schema := nativeEnumSchema(300)
	type schemaCase struct {
		name   string
		schema string
		allow  bool
	}
	cases := []schemaCase{
		{"denied", schema, false},
		{"unsafe", `{"type":"object","not":` + schema + `}`, true},
	}
	// Legacy drafts bind #E through id/$id; the $anchor on F is inert.
	// Resolving to F would hide the enum's negative reference use.
	for _, draft := range []string{"04", "06", "07"} {
		id := "$id"
		if draft == "04" {
			id = "id"
		}
		cases = append(cases, schemaCase{
			"unsafe_draft_" + draft,
			fmt.Sprintf(`{"$schema":"http://json-schema.org/draft-%s/schema#","type":"object","not":{"$ref":"#E"},"definitions":{"E":{%q:"#E",%s,"F":{"$anchor":"E","type":"number"}}}`, draft, id, schema[1:]),
			true,
		})
	}
	for _, test := range cases {
		for _, committed := range []bool{false, true} {
			name := test.name
			if committed {
				name += "/committed"
			} else {
				name += "/plain"
			}
			t.Run(name, func(t *testing.T) {
				b := halfOpenBreaker(t)
				before := b.Stats()
				var upstreamCalls atomic.Int64
				upstreamURL, _ := url.Parse("http://upstream.invalid")
				pat, err := route.Parse("POST /v1/messages")
				if err != nil {
					t.Fatal(err)
				}
				comments := time.Duration(0)
				if committed {
					comments = time.Hour
				}
				p, err := New(
					WithUpstream(upstreamURL),
					WithMatcher(route.NewMatcher([]route.Pattern{pat})),
					WithLimiter(queue.NewLimiterWithCooldown(1, 0)),
					WithMetrics(metrics.NewCollector()),
					WithBreaker(b),
					WithQueueComments(comments),
					WithMaxRetries(0),
					WithNativeRoutes(nativeEnumRoute(t, transcode.NativeMessages, "/v1/messages", test.allow)),
					WithTransport(roundTripperFunc(func(*http.Request) (*http.Response, error) {
						upstreamCalls.Add(1)
						return nil, errors.New("unexpected upstream request")
					})),
				)
				if err != nil {
					t.Fatal(err)
				}
				srv := httptest.NewServer(p)
				t.Cleanup(srv.Close)
				body := `{"model":"msg-model","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"hi"}],"tools":[{"name":"pick","input_schema":` + test.schema + `}]}`
				req, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/messages", strings.NewReader(body))
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Accept", "text/event-stream")
				client := &http.Client{Timeout: 5 * time.Second}
				resp, err := client.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				data, err := io.ReadAll(resp.Body)
				if err != nil {
					t.Fatal(err)
				}
				if committed {
					if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") || strings.Count(string(data), "event: error") != 1 {
						t.Fatalf("committed refusal = %d %q %s, want one SSE error", resp.StatusCode, resp.Header.Get("Content-Type"), data)
					}
				} else if resp.StatusCode != http.StatusBadRequest {
					t.Fatalf("plain refusal status = %d, want 400: %s", resp.StatusCode, data)
				}
				if !strings.Contains(string(data), string(transcode.FeatureToolSchemaEnumSize)) || strings.Contains(string(data), "queue-wait failed: upstream") {
					t.Fatalf("refusal lost the feature or blamed the upstream: %s", data)
				}
				if calls := upstreamCalls.Load(); calls != 0 {
					t.Fatalf("upstream calls = %d, want zero", calls)
				}
				after := b.Stats()
				if after.State != circuitbreaker.HalfOpen || after.TotalSuccesses != before.TotalSuccesses || after.TotalFailures != before.TotalFailures {
					t.Fatalf("local refusal changed breaker outcomes: before=%+v after=%+v", before, after)
				}
				epoch, err := b.Allow()
				if err != nil || epoch == 0 {
					t.Fatalf("next probe = (%d, %v), want released half-open admission", epoch, err)
				}
				b.CancelProbe(epoch)
			})
		}
	}
}
