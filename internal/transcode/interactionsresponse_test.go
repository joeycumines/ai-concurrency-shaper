package transcode

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestInteractionsMediaThoughtRequiresPreservationOrLoss(t *testing.T) {
	for _, d := range modelDirections() {
		if d.upstream.protocol != UpstreamInteractions {
			continue
		}
		t.Run(d.name(), func(t *testing.T) {
			r := modelReply{Blocks: modelBlocksOf(modelText), Stop: "end"}
			codec := testReasoningCodec(t, "key")
			for _, tc := range []struct {
				name      string
				codec     *ReasoningCodec
				signature string
				media     string
				preserved bool
			}{
				{"unsigned without envelopes", nil, "", "iVBORw0KGgo=", false},
				{"unsigned with envelopes", codec, "", "iVBORw0KGgo=", false},
				{"signed without envelopes", nil, "c2ln", "iVBORw0KGgo=", false},
				{"signed with envelopes", codec, "c2ln", "iVBORw0KGgo=", true},
				// The bound applies to decoded field payloads: an opaque base64 string
				// unpacks to three quarters of its length, so the source must be
				// comfortably larger for the artifact to exceed it.
				{"oversized signed artifact", codec, strings.Repeat("QUFB", DefaultMaxEnvelopeArtifactBytes/4), strings.Repeat("QUFB", DefaultMaxEnvelopeArtifactBytes/4), false},
			} {
				summary := arr{obj{"type": "image", "mime_type": "image/png", "data": tc.media}}
				doc := encodeInteraction(r, "completed")
				doc["steps"] = arr{obj{"type": "thought", "signature": tc.signature, "summary": summary}, interactionsModelStep(r.Blocks[0])}
				events := encodeInteractionsStream(r, splitWhole)
				stream := events[0] + namedEvent("step.start", obj{"event_type": "step.start", "index": 0, "step": obj{"type": "thought"}}) +
					namedEvent("step.delta", obj{"event_type": "step.delta", "index": 0, "delta": obj{"type": "thought_summary", "content": summary[0]}}) +
					namedEvent("step.delta", obj{"event_type": "step.delta", "index": 0, "delta": obj{"type": "thought_signature", "signature": tc.signature}}) +
					namedEvent("step.stop", obj{"event_type": "step.stop", "index": 0}) +
					strings.ReplaceAll(strings.Join(events[2:], ""), `"index":0`, `"index":1`)
				for _, allowLoss := range []bool{false, true} {
					for streamed, reply := range map[bool]string{false: modelJSON(doc), true: stream} {
						t.Run(fmt.Sprintf("%s/loss=%v/stream=%v", tc.name, allowLoss, streamed), func(t *testing.T) {
							path, body := d.client.request(streamed)
							rec, _ := d.envelopeExchange(t, tc.codec, streamed, path, body, reply, func(m *Mapping) {
								if !allowLoss {
									delete(m.LossPolicy.Allowed, FeatureProviderReasoningText)
								}
							}, BodyLimits{SSELineBytes: 2 << 20, SSEFrameBytes: 2 << 20})
							got := d.assemble(rec, streamed)
							wantSuccess := tc.preserved || allowLoss
							if got.Done != wantSuccess || got.Failed == wantSuccess || len(got.Problems) > 0 {
								t.Fatalf("want success=%v: reply=%+v\n%.1000s", wantSuccess, got, rec.Body)
							}
							if !wantSuccess && !strings.Contains(rec.Body.String(), string(FeatureProviderReasoningText)) {
								t.Fatalf("refusal does not name the media thought loss: %s", rec.Body)
							}
							if wantSuccess {
								var answer string
								for _, block := range got.Blocks {
									if block.Kind == modelText {
										answer += block.Text
									}
								}
								if answer != r.Blocks[0].Text {
									t.Fatalf("thought handling changed the answer: %+v", got.Blocks)
								}
							}
						})
					}
				}
			}
		})
	}
}

func TestInteractionsStreamPinsLifecycleIdentity(t *testing.T) {
	for _, d := range modelDirections() {
		if d.upstream.protocol != UpstreamInteractions {
			continue
		}
		t.Run(d.name(), func(t *testing.T) {
			for _, event := range []string{"interaction.status_update", "interaction.completed"} {
				t.Run(event, func(t *testing.T) {
					r := modelReply{Blocks: modelBlocksOf(modelText), Stop: "end"}
					events := d.upstream.stream(r, splitWhole)
					for i, s := range events {
						if strings.Contains(s, "event: "+event) {
							events[i] = strings.ReplaceAll(s, "v1_up", "v1_unrelated")
						}
					}
					rec, outcome := d.exchange(t, true, strings.Join(events, ""), 1<<20)
					got := d.assemble(rec, true)
					if got.Done || !got.Failed || !outcome.UpstreamFailure || outcome.LocalFailure {
						t.Fatalf("a different interaction was accepted: reply=%+v outcome=%+v\n%s", got, outcome, rec.Body)
					}
				})
			}
		})
	}
}

func TestGoogleClientsRenderObjectToolArguments(t *testing.T) {
	for _, d := range modelDirections() {
		if (d.client.protocol != ClientInteractions && d.client.protocol != ClientGemini) ||
			(d.upstream.protocol != UpstreamChatCompletions && d.upstream.protocol != UpstreamResponses) {
			continue
		}
		t.Run(d.name(), func(t *testing.T) {
			for _, arguments := range []string{"", " \t\n", "{}", `{"x":1}`} {
				r := modelReply{Blocks: []modelBlock{{Kind: modelCall, ID: "call_empty", Name: "f", Text: arguments}}, Stop: "end"}
				for _, stream := range []bool{false, true} {
					t.Run(fmt.Sprintf("args=%q/stream=%v", arguments, stream), func(t *testing.T) {
						reply := d.upstream.batch(r)
						if stream {
							reply = strings.Join(d.upstream.stream(r, splitWhole), "")
						}
						rec, outcome := d.exchange(t, stream, reply, 1<<20)
						got := d.assemble(rec, stream)
						if !got.Done || got.Failed || len(got.Problems) != 0 || outcome.LocalFailure || outcome.UpstreamFailure {
							t.Fatalf("empty arguments were not delivered: reply=%+v outcome=%+v\n%s", got, outcome, rec.Body)
						}
						want := arguments
						if strings.TrimSpace(want) == "" {
							want = "{}"
						}
						if len(got.Blocks) != 1 || got.Blocks[0] != (modelBlock{Kind: modelCall, ID: "call_empty", Name: "f", Text: want}) {
							t.Fatalf("call = %+v, want original identity and %s", got.Blocks, want)
						}
					})
				}
			}
		})
	}
}

func TestGoogleClientsRejectNonObjectToolArgumentsLocally(t *testing.T) {
	for _, d := range modelDirections() {
		if (d.client.protocol != ClientInteractions && d.client.protocol != ClientGemini) ||
			(d.upstream.protocol != UpstreamChatCompletions && d.upstream.protocol != UpstreamResponses) {
			continue
		}
		t.Run(d.name(), func(t *testing.T) {
			for _, arguments := range []string{"[]", "null", "broken"} {
				r := modelReply{Blocks: []modelBlock{{Kind: modelCall, ID: "call_invalid", Name: "f", Text: arguments}}, Stop: "end"}
				for _, stream := range []bool{false, true} {
					t.Run(fmt.Sprintf("args=%q/stream=%v", arguments, stream), func(t *testing.T) {
						reply := d.upstream.batch(r)
						if stream {
							reply = strings.Join(d.upstream.stream(r, splitWhole), "")
						}
						rec, outcome := d.exchange(t, stream, reply, 1<<20)
						got := d.assemble(rec, stream)
						if got.Done || !got.Failed || !outcome.LocalFailure || outcome.UpstreamFailure {
							t.Fatalf("non-object arguments were not a local conversion failure: reply=%+v outcome=%+v\n%s", got, outcome, rec.Body)
						}
					})
				}
			}
		})
	}
}

func TestInteractionsInitialSignatureCountsTowardStreamBudget(t *testing.T) {
	for _, d := range modelDirections() {
		if d.client.protocol != ClientResponses || d.upstream.protocol != UpstreamInteractions {
			continue
		}
		r := modelReply{Stop: "end"}
		events := encodeInteractionsStream(r, splitWhole)
		var body strings.Builder
		body.WriteString(events[0])
		body.WriteString(namedEvent("step.start", obj{
			"event_type": "step.start", "index": 0,
			"step": obj{"type": "thought", "signature": strings.Repeat("a", 800<<10)},
		}))
		for range 7 {
			body.WriteString(namedEvent("step.delta", obj{
				"event_type": "step.delta", "index": 0,
				"delta": obj{"type": "thought_summary", "content": obj{"type": "text", "text": strings.Repeat("b", 500<<10)}},
			}))
		}
		body.WriteString(namedEvent("step.stop", obj{"event_type": "step.stop", "index": 0}))
		body.WriteString(strings.Join(events[2:], ""))
		path, request := d.client.request(true)
		rec, _ := d.envelopeExchange(t, nil, true, path, request, body.String(), func(m *Mapping) {
			m.ChatCapabilities.ProviderReasoningThinking = false
		})
		got := d.assemble(rec, true)
		if got.Done || !got.Failed || !strings.Contains(rec.Body.String(), "exchange total") {
			t.Fatalf("retained thought exceeded the default budget: %+v\n%.1000s", got, rec.Body)
		}
	}
}

// TestInteractionsContinuationCarried proves a continuation-shaped terminal
// keeps its opaque handle and maps to incomplete.
func TestInteractionsContinuationCarried(t *testing.T) {
	body := `{"id":"int_1","model":"m","status":"requires_continuation","continuation_token":"next-hop",` +
		`"steps":[{"type":"model_output","content":[{"type":"text","text":"partial"}]}],"usage":{"total_tokens":0}}`
	response, _, err := decodeInteractionsResponse([]byte(body), testExchangeContext())
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if response.Status != CanonicalResponseIncomplete {
		t.Fatalf("status = %q, want incomplete", response.Status)
	}
	if response.ContinuationToken != "next-hop" {
		t.Fatalf("continuation = %q, want next-hop", response.ContinuationToken)
	}

	tooMany := `{"id":"int_2","model":"m","status":"too_many_tool_calls",` +
		`"steps":[{"type":"model_output","content":[{"type":"text","text":"x"}]}],"usage":{"total_tokens":0}}`
	if response, _, err := decodeInteractionsResponse([]byte(tooMany), testExchangeContext()); err != nil || response.Status != CanonicalResponseIncomplete {
		t.Fatalf("too_many_tool_calls = %q, %v; want incomplete", response.Status, err)
	}
}

// TestInteractionsSignedResultStepIsSealedOnce proves a signed function_result
// step is sealed whole once rather than twice (a bare signature artifact plus
// the whole-step artifact), matching the streamed decode; a signed call step
// still carries its signature as its own artifact.
func TestInteractionsSignedResultStepIsSealedOnce(t *testing.T) {
	for name, tc := range map[string]struct {
		step      string
		reasoning int
		calls     int
	}{
		"result":   {`{"type":"function_result","call_id":"c1","name":"f","result":"ok","signature":"SIG"}`, 1, 0},
		"provider": {`{"type":"google_search_call","id":"gs1","query":"x","signature":"SIG"}`, 1, 0},
		"call":     {`{"type":"function_call","id":"c1","name":"f","arguments":{},"signature":"SIG"}`, 1, 1},
	} {
		t.Run(name, func(t *testing.T) {
			body := `{"id":"int_1","model":"m","status":"completed","steps":[` + tc.step + `],"usage":{"total_tokens":0}}`
			codec := testReasoningCodec(t, "key")
			context := testExchangeContext()
			context.ReasoningCodec = codec
			context.LossPolicy = allLossesPolicy()
			response, _, err := decodeInteractionsResponse([]byte(body), context)
			if err != nil {
				t.Fatalf("decode: %v", err)
			}
			reasoning, calls := 0, 0
			for _, item := range response.Items {
				switch value := item.(type) {
				case *CanonicalReasoningItem:
					reasoning++
					var sealed struct {
						EncryptedContent string `json:"encrypted_content"`
					}
					if err := json.Unmarshal(value.Raw, &sealed); err != nil {
						t.Fatalf("sealed reasoning item: %v", err)
					}
					_, data, err := openArtifact(t, codec, context.reasoningScope(), sealed.EncryptedContent)
					if err != nil {
						t.Fatalf("open sealed reasoning: %v", err)
					}
					if !strings.Contains(string(data), `"signature":"SIG"`) {
						t.Fatalf("sealed artifact lost the signature: %s", data)
					}
				case *CanonicalFunctionCallItem:
					calls++
				}
			}
			if reasoning != tc.reasoning || calls != tc.calls {
				t.Fatalf("got %d reasoning and %d call items, want %d and %d: %+v", reasoning, calls, tc.reasoning, tc.calls, response.Items)
			}
		})
	}
}
