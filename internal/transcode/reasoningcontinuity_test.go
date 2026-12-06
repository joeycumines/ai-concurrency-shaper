package transcode

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestContinuityPreservesOpaqueReasoning(t *testing.T) {
	for _, direction := range envelopeDirections() {
		if direction.client.protocol != ClientResponses && direction.client.protocol != ClientInteractions {
			continue
		}
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%v", direction.name(), stream), func(t *testing.T) {
				reply := opaqueReplies(direction.upstream.protocol)[0]
				mapping := direction.mapping()
				mapping.ReasoningCodec = testReasoningCodec(t, "key")
				mapping.ReasoningProvider, mapping.ReasoningAccount = "provider", "account"
				store := NewContinuityStore(ContinuityConfig{})
				var requests [][]byte
				handler := NewTranscodeHandler(HandlerConfig{
					Mapping: mapping, Upstream: &url.URL{Scheme: "https", Host: "upstream.example"},
					Continuity: store, ContinuityKey: "route",
				}, func(r *http.Request) (*http.Response, error) {
					body, err := io.ReadAll(r.Body)
					if err != nil {
						t.Fatal(err)
					}
					requests = append(requests, body)
					bodyText, contentType := direction.upstream.batch(reply), "application/json"
					if len(requests) == 1 && stream {
						bodyText = strings.Join(direction.upstream.stream(reply, splitHalves), "")
						contentType = "text/event-stream"
					}
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {contentType}}, Body: io.NopCloser(strings.NewReader(bodyText))}, nil
				}, nil)
				path, body := direction.client.request(stream)
				var firstRequest obj
				if err := json.Unmarshal([]byte(body), &firstRequest); err != nil {
					t.Fatal(err)
				}
				delete(firstRequest, "store")
				first := httptest.NewRecorder()
				handler.ServeHTTP(first, httptest.NewRequest(http.MethodPost, path, strings.NewReader(modelJSON(firstRequest))))
				if first.Code != http.StatusOK {
					t.Fatalf("first response rejected: %s", first.Body)
				}
				var response obj
				if stream {
					events, _ := parseClientSSE(first.Body.String())
					for _, event := range events {
						if event.name == "interaction.created" {
							response = event.doc["interaction"].(obj)
						} else if event.name == "response.created" {
							response = event.doc["response"].(obj)
						}
					}
				} else if err := json.Unmarshal(first.Body.Bytes(), &response); err != nil {
					t.Fatal(err)
				}
				if str(response["id"]) == "" || store.Len() != 1 {
					t.Fatalf("reply not retained: response %s, store entries %d", first.Body, store.Len())
				}
				call := reply.Blocks[1]
				secondRequest := firstRequest
				secondRequest["stream"] = false
				if direction.client.protocol == ClientInteractions {
					secondRequest["previous_interaction_id"] = response["id"]
					secondRequest["input"] = arr{obj{"type": "function_result", "call_id": call.ID, "name": call.Name, "result": "ok"}}
				} else {
					secondRequest["previous_response_id"] = response["id"]
					secondRequest["input"] = arr{obj{"type": "function_call_output", "call_id": call.ID, "output": "ok"}}
				}
				second := httptest.NewRecorder()
				handler.ServeHTTP(second, httptest.NewRequest(http.MethodPost, path, strings.NewReader(modelJSON(secondRequest))))
				if second.Code != http.StatusOK || len(requests) != 2 {
					t.Fatalf("continuation rejected: %s", second.Body)
				}
				want := reply.Blocks
				if direction.upstream.protocol == UpstreamGemini {
					body := direction.upstream.batch(reply)
					if stream {
						body = strings.Join(direction.upstream.stream(reply, splitHalves), "")
					}
					want = geminiReplayBlocks(t, body, stream, false)
				}
				if got := readRequest(t, direction.upstream.protocol, requests[1]); !sameOpaque(got, want) {
					t.Fatalf("stored continuation changed opaque reasoning:\ngot  %+v\nwant %+v\nrequest %s", got, want, requests[1])
				}
			})
		}
	}
}
