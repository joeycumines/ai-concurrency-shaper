package transcode

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"reflect"
	"strings"
	"testing"
)

func TestInteractionsThoughtSummaryMembersSurviveReplay(t *testing.T) {
	summary := arr{
		obj{"type": "text", "text": ""},
		obj{"type": "text", "text": "first"},
		obj{"type": "text", "text": "second"},
		obj{"type": "text", "text": ""},
	}
	for _, d := range modelDirections() {
		if d.upstream.protocol != UpstreamInteractions {
			continue
		}
		for _, initial := range []int{0, 2, len(summary)} {
			t.Run(fmt.Sprintf("%s/initial=%d", d.name(), initial), func(t *testing.T) {
				r := modelReply{Blocks: modelBlocksOf(modelText), Stop: "end"}
				events := encodeInteractionsStream(r, splitWhole)
				var body strings.Builder
				body.WriteString(events[0])
				body.WriteString(namedEvent("step.start", obj{"event_type": "step.start", "index": 0,
					"step": obj{"type": "thought", "summary": summary[:initial], "signature": "c2ln"}}))
				for _, content := range summary[initial:] {
					body.WriteString(namedEvent("step.delta", obj{"event_type": "step.delta", "index": 0,
						"delta": obj{"type": "thought_summary", "content": content}}))
				}
				body.WriteString(namedEvent("step.stop", obj{"event_type": "step.stop", "index": 0}))
				body.WriteString(strings.ReplaceAll(strings.Join(events[2:], ""), `"index":0`, `"index":1`))
				codec := testReasoningCodec(t, "key")
				path, request := d.client.request(true)
				rec, _ := d.envelopeExchange(t, codec, true, path, request, body.String(), nil)
				path, request = d.continuation(d.history(t, rec, true), r)
				rec, received := d.envelopeExchange(t, codec, false, path, request, encodeInteractionsBatch(r), nil)
				if rec.Code != 200 {
					t.Fatalf("continuation failed: %s", rec.Body)
				}
				var sent obj
				if err := json.Unmarshal(received, &sent); err != nil {
					t.Fatal(err)
				}
				var thoughts arr
				for _, step := range list(sent["input"]) {
					if str(sub(step, "type")) == "thought" {
						thoughts = append(thoughts, step)
					}
				}
				want := arr{obj{"type": "thought", "signature": "c2ln", "summary": summary}}
				if !reflect.DeepEqual(thoughts, want) {
					t.Fatalf("replayed thoughts = %s, want %s", modelJSON(thoughts), modelJSON(want))
				}
			})
		}
	}
}

func TestInteractionsTerminalStepsReconcileDeliveredOutput(t *testing.T) {
	text := modelBlock{Kind: modelText, Text: "A"}
	call := modelBlock{Kind: modelCall, ID: "call_1", Name: "f", Text: `{"x":{"a":1,"b":2}}`}
	thought := modelBlock{Kind: modelReasoning, Text: "reason", Opaque: "c2ln"}
	for _, d := range modelDirections() {
		if d.upstream.protocol != UpstreamInteractions {
			continue
		}
		for _, tc := range []struct {
			name     string
			streamed []modelBlock
			steps    arr
			want     []modelBlock
			failed   bool
		}{
			{"omitted", []modelBlock{text}, nil, []modelBlock{text}, false},
			{"matching", []modelBlock{text, call}, arr{interactionsModelStep(text), interactionsModelStep(call)}, []modelBlock{text, call}, false},
			{"empty after output", []modelBlock{text}, arr{}, nil, true},
			{"changed text", []modelBlock{text}, arr{interactionsModelStep(modelBlock{Text: "B"})}, nil, true},
			{"changed call identity", []modelBlock{call}, arr{interactionsModelStep(modelBlock{Kind: modelCall, ID: "call_2", Name: "f", Text: call.Text})}, nil, true},
			{"changed call name", []modelBlock{call}, arr{interactionsModelStep(modelBlock{Kind: modelCall, ID: call.ID, Name: "g", Text: call.Text})}, nil, true},
			{"changed call arguments", []modelBlock{call}, arr{interactionsModelStep(modelBlock{Kind: modelCall, ID: call.ID, Name: "f", Text: `{"x":{"a":1,"b":3}}`})}, nil, true},
			{"equivalent JSON arguments", []modelBlock{call}, arr{interactionsModelStep(modelBlock{Kind: modelCall, ID: call.ID, Name: "f", Text: `{"x": {"b":2.0, "a":1e0}}`})}, []modelBlock{call}, false},
			{"distinct large integers", []modelBlock{{Kind: modelCall, ID: call.ID, Name: "f", Text: `{"x":9007199254740992}`}}, arr{interactionsModelStep(modelBlock{Kind: modelCall, ID: call.ID, Name: "f", Text: `{"x":9007199254740993}`})}, nil, true},
			{"changed thought", []modelBlock{thought}, arr{interactionsModelStep(modelBlock{Kind: modelReasoning, Text: thought.Text, Opaque: "b3RoZXI="})}, nil, true},
			{"changed thought members", []modelBlock{thought}, arr{obj{"type": "thought", "signature": thought.Opaque, "summary": arr{obj{"type": "text", "text": "rea"}, obj{"type": "text", "text": "son"}}}}, nil, true},
			{"missing call tail", []modelBlock{text}, arr{interactionsModelStep(text), interactionsModelStep(call)}, []modelBlock{text, call}, false},
			{"terminal only", nil, arr{interactionsModelStep(text), interactionsModelStep(call)}, []modelBlock{text, call}, false},
			{"stored input", []modelBlock{text}, arr{obj{"type": "user_input", "content": interactionsModelText("question")}, interactionsModelStep(text)}, []modelBlock{text}, false},
			{"provider tool", []modelBlock{text}, arr{obj{"type": "google_search_call"}, interactionsModelStep(text), obj{"type": "google_search_result"}}, []modelBlock{text}, false},
		} {
			t.Run(d.name()+"/"+tc.name, func(t *testing.T) {
				r := modelReply{Blocks: tc.streamed, Stop: "end"}
				events := encodeInteractionsStream(r, splitWhole)
				terminal := encodeInteraction(r, interactionsStatusOf(modelReply{Blocks: tc.want, Stop: "end"}))
				terminal["usage"] = encodeInteractionsUsage(r.Usage)
				if tc.steps != nil {
					terminal["steps"] = tc.steps
				}
				events[len(events)-2] = namedEvent("interaction.completed", obj{"event_type": "interaction.completed", "interaction": terminal})
				rec, outcome := d.exchange(t, true, strings.Join(events, ""), 1<<20)
				got := d.assemble(rec, true)
				if tc.failed {
					if got.Done || !got.Failed || !outcome.UpstreamFailure || outcome.LocalFailure {
						t.Fatalf("contradiction did not fail: reply=%+v outcome=%+v\n%s", got, outcome, rec.Body)
					}
					return
				}
				if !got.Done || got.Failed || len(got.Problems) != 0 || outcome.UpstreamFailure || outcome.LocalFailure {
					t.Fatalf("valid terminal failed: reply=%+v outcome=%+v\n%s", got, outcome, rec.Body)
				}
				if !reflect.DeepEqual(got.Blocks, tc.want) {
					t.Fatalf("reply blocks = %+v, want %+v", got.Blocks, tc.want)
				}
			})
		}
	}
}

func TestInteractionsTerminalStepsApplyContentLosses(t *testing.T) {
	for _, d := range modelDirections() {
		if d.upstream.protocol != UpstreamInteractions {
			continue
		}
		for _, tc := range []struct {
			name    string
			steps   arr
			feature Feature
		}{
			{"provider tool", arr{obj{"type": "model_output", "content": interactionsModelText("A")}, obj{"type": "google_search_call"}}, FeatureGeminiProviderTools},
			{"text annotations", arr{obj{"type": "model_output", "content": arr{obj{"type": "text", "text": "A", "annotations": arr{obj{"type": "url_citation", "url": "https://example.com"}}}}}}, FeatureGeminiGroundingMetadata},
		} {
			for _, allow := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/allow=%v", d.name(), tc.name, allow), func(t *testing.T) {
					r := modelReply{Blocks: []modelBlock{{Kind: modelText, Text: "A"}}, Stop: "end"}
					events := encodeInteractionsStream(r, splitWhole)
					terminal := encodeInteraction(r, "completed")
					terminal["steps"], terminal["usage"] = tc.steps, encodeInteractionsUsage(r.Usage)
					events[len(events)-2] = namedEvent("interaction.completed", obj{"event_type": "interaction.completed", "interaction": terminal})
					path, request := d.client.request(true)
					rec, _ := d.envelopeExchange(t, nil, true, path, request, strings.Join(events, ""), func(m *Mapping) {
						if !allow {
							delete(m.LossPolicy.Allowed, tc.feature)
						}
					})
					got := d.assemble(rec, true)
					if got.Done != allow || got.Failed == allow {
						t.Fatalf("reply=%+v, want success=%v\n%s", got, allow, rec.Body)
					}
					if !allow && !strings.Contains(rec.Body.String(), string(tc.feature)) {
						t.Fatalf("rejection does not name %s: %s", tc.feature, rec.Body)
					}
				})
			}
		}
	}
}

func TestInteractionsInitialArgumentsRespectStreamBudget(t *testing.T) {
	for _, d := range modelDirections() {
		if d.client.protocol != ClientResponses || d.upstream.protocol != UpstreamInteractions {
			continue
		}
		for _, deltas := range []bool{false, true} {
			for _, calls := range []int{1, 6} {
				t.Run(fmt.Sprintf("deltas=%v/calls=%d", deltas, calls), func(t *testing.T) {
					r := modelReply{Stop: "end"}
					events := encodeInteractionsStream(r, splitWhole)
					var body strings.Builder
					body.WriteString(events[0])
					args := json.RawMessage(`{"x":"` + strings.Repeat("x", 800<<10) + `"}`)
					for i := range calls {
						initial := args
						if deltas {
							initial = json.RawMessage(`{}`)
						}
						body.WriteString(namedEvent("step.start", obj{"event_type": "step.start", "index": i,
							"step": obj{"type": "function_call", "id": fmt.Sprintf("call_%d", i), "name": "f", "arguments": initial}}))
						if deltas {
							body.WriteString(namedEvent("step.delta", obj{"event_type": "step.delta", "index": i,
								"delta": obj{"type": "arguments_delta", "arguments": string(args)}}))
						}
						body.WriteString(namedEvent("step.stop", obj{"event_type": "step.stop", "index": i}))
					}
					terminal := encodeInteraction(r, "requires_action")
					terminal["usage"] = encodeInteractionsUsage(r.Usage)
					body.WriteString(namedEvent("interaction.completed", obj{"event_type": "interaction.completed", "interaction": terminal}))
					rec, outcome := d.exchange(t, true, body.String(), 1<<20)
					got := d.assemble(rec, true)
					if calls*len(args) > maxStreamTotalAccumulatedBytes {
						if got.Done || !got.Failed || !outcome.UpstreamFailure || !strings.Contains(rec.Body.String(), "exchange total") {
							t.Fatalf("accepted %d argument bytes above the budget: done=%v failed=%v outcome=%+v", calls*len(args), got.Done, got.Failed, outcome)
						}
						return
					}
					if !got.Done || got.Failed || len(got.Blocks) != 1 || got.Blocks[0].Text != string(args) {
						t.Fatalf("bounded arguments changed: done=%v failed=%v blocks=%d", got.Done, got.Failed, len(got.Blocks))
					}
				})
			}
		}
	}
}

func TestInteractionsCompletedCheckpointUsage(t *testing.T) {
	usage := modelUsage{Input: 11, Output: 7, Cached: 4, Reasoning: 2}
	for _, d := range modelDirections() {
		if d.upstream.protocol != UpstreamInteractions {
			continue
		}
		for _, tc := range []struct {
			name           string
			status         string
			terminalUsage  any
			beforeOutput   bool
			terminalStatus string
			want           modelUsage
			terminalTail   bool
		}{
			{"completed checkpoint", "completed", nil, false, "completed", usage, false},
			{"in progress checkpoint", "in_progress", nil, false, "completed", modelUsage{}, false},
			{"superseded checkpoint", "completed", encodeInteractionsUsage(modelUsage{Input: 12, Output: 9}), false, "completed", modelUsage{Input: 12, Output: 9}, false},
			{"explicit zero terminal", "completed", encodeInteractionsUsage(modelUsage{}), false, "completed", modelUsage{}, false},
			{"output after checkpoint", "completed", nil, true, "completed", modelUsage{}, false},
			{"different terminal status", "completed", nil, false, "incomplete", modelUsage{}, false},
			{"terminal tail after checkpoint", "completed", nil, false, "completed", usage, true},
		} {
			t.Run(d.name()+"/"+tc.name, func(t *testing.T) {
				r := modelReply{Blocks: modelBlocksOf(modelText), Stop: "end"}
				events := encodeInteractionsStream(r, splitWhole)
				checkpoint := namedEvent("interaction.status_update", obj{"event_type": "interaction.status_update",
					"interaction_id": "v1_up", "status": tc.status, "usage": encodeInteractionsUsage(usage)})
				terminal := encodeInteraction(r, tc.terminalStatus)
				if tc.terminalUsage != nil {
					terminal["usage"] = tc.terminalUsage
				}
				if tc.terminalTail {
					terminal["steps"] = arr{interactionsModelStep(r.Blocks[0]), interactionsModelStep(modelBlock{Kind: modelText, Text: "tail"})}
				}
				events[len(events)-2] = namedEvent("interaction.completed", obj{"event_type": "interaction.completed", "interaction": terminal})
				if tc.beforeOutput {
					events[1] = checkpoint
				} else {
					events[len(events)-2] = checkpoint + events[len(events)-2]
				}
				rec, outcome := d.exchange(t, true, strings.Join(events, ""), 1<<20)
				got := d.assemble(rec, true)
				if !got.Done || got.Failed || len(got.Problems) != 0 || outcome.UpstreamFailure || outcome.LocalFailure || got.Usage != tc.want {
					t.Fatalf("reply=%+v outcome=%+v, want usage=%+v\n%s", got, outcome, tc.want, rec.Body)
				}
				if tc.terminalTail && (len(got.Blocks) != 1 || got.Blocks[0].Text != r.Blocks[0].Text+"tail") {
					t.Fatalf("terminal tail was not delivered: %+v", got.Blocks)
				}
			})
		}
	}
}

// TestInteractionsTerminalMismatchKeepsContentPrivate proves a terminal that
// contradicts the stream fails without repeating either step: the failure is
// logged and sent to the client, and steps are conversation content.
func TestInteractionsTerminalMismatchKeepsContentPrivate(t *testing.T) {
	const streamed, final = "private-streamed-text", "private-terminal-text"
	for _, d := range modelDirections() {
		if d.upstream.protocol != UpstreamInteractions {
			continue
		}
		t.Run(d.name(), func(t *testing.T) {
			r := modelReply{Blocks: []modelBlock{{Kind: modelText, Text: streamed}}, Stop: "end"}
			events := encodeInteractionsStream(r, splitWhole)
			terminal := encodeInteraction(r, "completed")
			terminal["steps"] = arr{obj{"type": "model_output", "content": interactionsModelText(final)}}
			events[len(events)-2] = namedEvent("interaction.completed", obj{"event_type": "interaction.completed", "interaction": terminal})
			var logged bytes.Buffer
			previous := log.Writer()
			log.SetOutput(&logged)
			defer log.SetOutput(previous)
			path, request := d.client.request(true)
			rec, _ := d.envelopeExchange(t, nil, true, path, request, strings.Join(events, ""), nil)
			if got := d.assemble(rec, true); !got.Failed {
				t.Fatalf("a contradicting terminal was accepted: %+v", got)
			}
			if !strings.Contains(logged.String(), "terminal steps[0] does not match the streamed model_output step") {
				t.Fatalf("the mismatch was not logged: %s", logged.String())
			}
			if strings.Contains(logged.String(), streamed) || strings.Contains(logged.String(), final) {
				t.Errorf("the log repeats step content: %s", logged.String())
			}
			if strings.Contains(rec.Body.String(), final) {
				t.Errorf("the client error repeats the terminal step: %s", rec.Body)
			}
		})
	}
}
