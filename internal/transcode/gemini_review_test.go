package transcode

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// TestInteractionsClientSignaturesAreLosses proves a client-supplied signature
// on a function call, a function result or a content part is dropped
// observably: strict policy refuses it and a permissive one records the
// gemini_thought_signature loss.
func TestInteractionsClientSignaturesAreLosses(t *testing.T) {
	for name, input := range map[string]string{
		"function call":   `[{"type":"function_call","id":"c1","name":"f","arguments":{},"signature":"SIG"}]`,
		"function result": `[{"type":"function_result","call_id":"c1","name":"f","result":"ok","signature":"SIG"}]`,
		"content part":    `[{"type":"user_input","content":[{"type":"text","text":"hi","signature":"SIG"}]}]`,
	} {
		t.Run(name, func(t *testing.T) {
			body := []byte(`{"model":"m","input":` + input + `}`)
			if _, _, err := DecodeInteractionsRequest(body, StrictLossPolicy()); err == nil ||
				!strings.Contains(err.Error(), string(FeatureGeminiThoughtSignature)) {
				t.Fatalf("strict decode = %v, want a %s refusal", err, FeatureGeminiThoughtSignature)
			}
			decoded, _, err := DecodeInteractionsRequest(body, allLossesPolicy())
			if err != nil {
				t.Fatalf("permissive decode: %v", err)
			}
			if got := countReportFeature(decoded.Report, FeatureGeminiThoughtSignature); got != 1 {
				t.Fatalf("recorded %d gemini_thought_signature losses, want 1: %+v", got, decoded.Report.Losses)
			}
		})
	}
}

// TestInteractionsClientContinuationTokenCarried proves an Interactions client's
// continuation_token is decoded into the canonical request instead of refused.
func TestInteractionsClientContinuationTokenCarried(t *testing.T) {
	decoded, _, err := DecodeInteractionsRequest([]byte(`{"model":"m","input":"hi","continuation_token":"next-hop"}`), StrictLossPolicy())
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if decoded.Request.ContinuationToken != "next-hop" {
		t.Fatalf("continuation token = %q, want next-hop", decoded.Request.ContinuationToken)
	}
}

// TestInteractionsEmptyContinuationTokenIsNone proves an empty continuation
// token is absent on a completed interaction, and still refused when the status
// asks for a hop.
func TestInteractionsEmptyContinuationTokenIsNone(t *testing.T) {
	completed := `{"id":"int_1","model":"m","status":"completed","continuation_token":"",` +
		`"steps":[{"type":"model_output","content":[{"type":"text","text":"ok"}]}],"usage":{"total_tokens":0}}`
	response, _, err := decodeInteractionsResponse([]byte(completed), testExchangeContext())
	if err != nil {
		t.Fatalf("completed with empty token: %v", err)
	}
	if response.Status != CanonicalResponseCompleted || response.ContinuationToken != "" {
		t.Fatalf("response = %s %q, want completed with no token", response.Status, response.ContinuationToken)
	}
	requires := `{"id":"int_2","model":"m","status":"requires_continuation","continuation_token":"",` +
		`"steps":[{"type":"model_output","content":[{"type":"text","text":"partial"}]}],"usage":{"total_tokens":0}}`
	if _, _, err := decodeInteractionsResponse([]byte(requires), testExchangeContext()); err == nil {
		t.Fatal("requires_continuation with an empty token was accepted")
	}
}

// TestInteractionsStreamContentSignatureIsALoss proves a signature on a
// streamed model_output content part is a policy-gated loss, exactly as in the
// non-streaming decode.
func TestInteractionsStreamContentSignatureIsALoss(t *testing.T) {
	for _, d := range modelDirections() {
		if d.upstream.protocol != UpstreamInteractions {
			continue
		}
		t.Run(d.name(), func(t *testing.T) {
			r := modelReply{Blocks: modelBlocksOf(modelText), Stop: "end"}
			events := encodeInteractionsStream(r, splitWhole)
			body := events[0] +
				namedEvent("step.start", obj{"event_type": "step.start", "index": 0,
					"step": obj{"type": "model_output", "content": arr{obj{"type": "text", "text": "A", "signature": "SIG"}}}}) +
				namedEvent("step.stop", obj{"event_type": "step.stop", "index": 0}) +
				strings.Join(events[5:], "")
			for _, allow := range []bool{false, true} {
				t.Run(map[bool]string{false: "strict", true: "approved"}[allow], func(t *testing.T) {
					path, request := d.client.request(true)
					rec, _ := d.envelopeExchange(t, nil, true, path, request, body, func(m *Mapping) {
						if !allow {
							delete(m.LossPolicy.Allowed, FeatureGeminiResponseThoughtSignature)
						}
					})
					got := d.assemble(rec, true)
					if got.Done != allow || got.Failed == allow {
						t.Fatalf("reply = %+v, want success=%v\n%s", got, allow, rec.Body)
					}
					if !allow && !strings.Contains(rec.Body.String(), string(FeatureGeminiResponseThoughtSignature)) {
						t.Fatalf("refusal does not name %s: %s", FeatureGeminiResponseThoughtSignature, rec.Body)
					}
				})
			}
		})
	}
}

// TestInteractionsStreamProviderStepIsSealed proves a streamed provider-tool
// step is sealed into a carrier like its non-streaming form, so a client that
// cannot carry it succeeds without the provider-tools loss, and a strict
// policy without a codec refuses both forms by name.
func TestInteractionsStreamProviderStepIsSealed(t *testing.T) {
	for _, d := range modelDirections() {
		if d.upstream.protocol != UpstreamInteractions || d.client.protocol == ClientInteractions {
			continue
		}
		t.Run(d.name(), func(t *testing.T) {
			r := modelReply{Blocks: []modelBlock{{Kind: modelText, Text: "answer"}}, Stop: "end"}
			providerStep := obj{"type": "google_search_call", "id": "gs1", "query": "x"}
			events := encodeInteractionsStream(r, splitWhole)
			stream := events[0] + events[1] + events[2] + events[3] + events[4] +
				namedEvent("step.start", obj{"event_type": "step.start", "index": 1, "step": providerStep}) +
				namedEvent("step.stop", obj{"event_type": "step.stop", "index": 1}) +
				strings.Join(events[5:], "")
			batch := encodeInteraction(r, "completed")
			batch["steps"] = arr{interactionsModelStep(r.Blocks[0]), providerStep}
			batch["usage"] = encodeInteractionsUsage(r.Usage)

			codec := testReasoningCodec(t, "key")
			for streamed, reply := range map[bool]string{false: modelJSON(batch), true: stream} {
				path, request := d.client.request(streamed)
				rec, _ := d.envelopeExchange(t, codec, streamed, path, request, reply, nil)
				got := d.assemble(rec, streamed)
				if !got.Done || got.Failed || len(got.Problems) > 0 {
					t.Fatalf("stream=%v: sealed provider step failed: %+v\n%s", streamed, got, rec.Body)
				}
			}
			for streamed, reply := range map[bool]string{false: modelJSON(batch), true: stream} {
				path, request := d.client.request(streamed)
				rec, _ := d.envelopeExchange(t, nil, streamed, path, request, reply, func(m *Mapping) {
					delete(m.LossPolicy.Allowed, FeatureGeminiProviderTools)
				})
				got := d.assemble(rec, streamed)
				if got.Done || !got.Failed || !strings.Contains(rec.Body.String(), string(FeatureGeminiProviderTools)) {
					t.Fatalf("stream=%v: unsealable provider step did not refuse by name: %+v\n%s", streamed, got, rec.Body)
				}
			}
		})
	}
}

// TestInteractionsProviderResultTextIsNotClientText proves a provider step's
// visible result string is not turned into assistant text; the step is sealed
// whole.
func TestInteractionsProviderResultTextIsNotClientText(t *testing.T) {
	body := `{"id":"int_1","model":"m","status":"completed","steps":[{"type":"code_execution_result","call_id":"x","result":"VISIBLE"}],"usage":{"total_tokens":0}}`
	codec := testReasoningCodec(t, "key")
	context := testExchangeContext()
	context.ReasoningCodec = codec
	context.LossPolicy = allLossesPolicy()
	response, _, err := decodeInteractionsResponse([]byte(body), context)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	sealed := false
	for _, item := range response.Items {
		switch value := item.(type) {
		case *CanonicalMessageItem:
			for _, part := range value.Parts {
				if text, ok := part.(CanonicalText); ok && strings.Contains(text.Text, "VISIBLE") {
					t.Fatalf("provider result text leaked into client text: %q", text.Text)
				}
			}
		case *CanonicalReasoningItem:
			sealed = true
		}
	}
	if !sealed {
		t.Fatalf("the provider step was not sealed: %+v", response.Items)
	}
}

// TestInteractionsStreamDoubledThoughtSignature proves a signature repeated in
// the step's opening and a delta is kept once, not concatenated.
func TestInteractionsStreamDoubledThoughtSignature(t *testing.T) {
	for _, d := range modelDirections() {
		if d.upstream.protocol != UpstreamInteractions || d.client.protocol != ClientInteractions {
			continue
		}
		t.Run(d.name(), func(t *testing.T) {
			r := modelReply{Blocks: modelBlocksOf(modelText), Stop: "end"}
			events := encodeInteractionsStream(r, splitWhole)
			body := events[0] +
				namedEvent("step.start", obj{"event_type": "step.start", "index": 0,
					"step": obj{"type": "thought", "signature": "c2ln"}}) +
				namedEvent("step.delta", obj{"event_type": "step.delta", "index": 0,
					"delta": obj{"type": "thought_summary", "content": obj{"type": "text", "text": "why"}}}) +
				namedEvent("step.delta", obj{"event_type": "step.delta", "index": 0,
					"delta": obj{"type": "thought_signature", "signature": "c2ln"}}) +
				namedEvent("step.stop", obj{"event_type": "step.stop", "index": 0}) +
				namedEvent("interaction.completed", obj{"event_type": "interaction.completed",
					"interaction": func() obj {
						done := encodeInteraction(r, "completed")
						done["usage"] = encodeInteractionsUsage(r.Usage)
						return done
					}()}) +
				"event: done\ndata: [DONE]\n\n"
			codec := testReasoningCodec(t, "key")
			path, request := d.client.request(true)
			rec, _ := d.envelopeExchange(t, codec, true, path, request, body, nil)
			if rec.Code != http.StatusOK {
				t.Fatalf("stream failed: %d %s", rec.Code, rec.Body)
			}
			path, request = d.continuation(d.history(t, rec, true), r)
			rec, received := d.envelopeExchange(t, codec, false, path, request, encodeInteractionsBatch(r), nil)
			if rec.Code != http.StatusOK {
				t.Fatalf("continuation failed: %d %s", rec.Code, rec.Body)
			}
			var sent obj
			if err := json.Unmarshal(received, &sent); err != nil {
				t.Fatal(err)
			}
			for _, step := range list(sent["input"]) {
				if str(sub(step, "type")) == "thought" {
					if got := str(sub(step, "signature")); got != "c2ln" {
						t.Fatalf("replayed thought signature = %q, want c2ln", got)
					}
					return
				}
			}
			t.Fatalf("the thought was not replayed: %s", received)
		})
	}
}

// TestGeminiStreamSecondHopEmptyIsTruncated proves an empty second
// continuation hop is an upstream truncation failure for both Gemini and
// Interactions upstreams, never a completed answer.
func TestGeminiStreamSecondHopEmptyIsTruncated(t *testing.T) {
	cases := map[string]struct {
		upstream UpstreamProtocol
		path     string
		first    string
	}{
		"gemini": {
			upstream: UpstreamGemini,
			path:     "/v1beta",
			first:    "data: " + geminiHopReply("one ", "tok") + "\n\n",
		},
		"interactions": {
			upstream: UpstreamInteractions,
			path:     "/v1beta/interactions",
			first: "event: interaction.created\n" +
				`data: {"event_type":"interaction.created","interaction":{"id":"first","status":"in_progress"}}` + "\n\n" +
				"event: interaction.completed\n" +
				`data: {"event_type":"interaction.completed","interaction":{"id":"first","model":"m","status":"requires_continuation","continuation_token":"next-hop","steps":[{"type":"model_output","content":[{"type":"text","text":"one "}]}],"usage":{"total_input_tokens":8,"total_output_tokens":2,"total_tokens":10}}}` + "\n\n" +
				"data: [DONE]\n\n",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			hop := 0
			handler := NewTranscodeHandler(
				HandlerConfig{Mapping: continuationMapping(tc.upstream, tc.path), Upstream: &url.URL{Scheme: "https", Host: "upstream.example"}},
				func(*http.Request) (*http.Response, error) {
					hop++
					body := tc.first
					if hop > 1 {
						body = ""
					}
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"text/event-stream"}},
						Body:       io.NopCloser(strings.NewReader(body)),
					}, nil
				},
				nil,
			)
			request := httptest.NewRequest(http.MethodPost, "/v1/messages",
				strings.NewReader(`{"model":"m","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"hi"}]}`))
			request.Header.Set("Accept", "text/event-stream")
			ctx, sink := WithOutcomeSink(request.Context())
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, request.WithContext(ctx))
			outcome, ok := sink.Load()
			if !ok {
				t.Fatal("no outcome recorded")
			}
			if hop != 2 {
				t.Fatalf("hops = %d, want 2", hop)
			}
			if outcome.StreamOutcome == streamOutcomeSuccess || outcome.UpstreamFailure != true {
				t.Fatalf("empty second hop outcome = %+v, want an upstream truncation failure", outcome)
			}
			if body := rec.Body.String(); strings.Contains(body, "event: message_stop") || !strings.Contains(body, "event: error") {
				t.Fatalf("empty second hop did not end in an error event: %s", body)
			}
		})
	}
}

// TestGeminiChunkPerContentCarrierReplay proves a client that keeps each
// streamed chunk as its own model content still replays the carriers against
// the whole reply: the adjacent model contents become one assistant turn.
func TestGeminiChunkPerContentCarrierReplay(t *testing.T) {
	var report ConversionReport
	decoder := &geminiDecoder{report: &report}
	textTurn := func(text string) CanonicalTurn {
		return CanonicalTurn{Role: CanonicalAssistant, Parts: []CanonicalPart{CanonicalText{Text: text}}}
	}
	carrier := CanonicalReasoning{Kind: reasoningGeminiPart, Data: []byte(`{"signature":"sig","text":"world"}`)}
	baseTurns := func() []CanonicalTurn { return []CanonicalTurn{textTurn("hello "), textTurn("world")} }
	turns := baseTurns()
	got, err := decoder.appendContentTurns(turns, []CanonicalTurn{{Role: CanonicalAssistant, Parts: []CanonicalPart{carrier}}}, "contents[2]")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || len(got[0].Parts) != 3 {
		t.Fatalf("turns = %+v, want one assistant turn holding both text parts and the carrier", got)
	}
	if _, ok := got[0].Parts[2].(CanonicalReasoning); !ok {
		t.Fatalf("carrier is not last: %+v", got[0].Parts)
	}

	// An empty text part beside the carrier is dropped with a note.
	got, err = decoder.appendContentTurns(baseTurns(), []CanonicalTurn{{Role: CanonicalAssistant, Parts: []CanonicalPart{CanonicalText{Text: ""}, carrier}}}, "contents[2]")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || len(got[0].Parts) != 3 {
		t.Fatalf("empty-text carrier turns = %+v, want the merged turn without the empty text", got)
	}

	// A content carrying ordinary text is a turn of its own.
	got, err = decoder.appendContentTurns(baseTurns(), []CanonicalTurn{textTurn("more")}, "contents[2]")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("plain text content merged into the previous turn: %+v", got)
	}
}

// TestGeminiClientStreamChunksHaveParts proves every streamed Gemini client
// chunk carries a non-empty parts array, including a terminal chunk with no
// content of its own.
func TestGeminiClientStreamChunksHaveParts(t *testing.T) {
	for _, d := range modelDirections() {
		if d.client.protocol != ClientGemini || d.upstream.protocol == UpstreamGemini || d.upstream.protocol == UpstreamInteractions {
			continue
		}
		t.Run(d.name(), func(t *testing.T) {
			r := modelReply{Blocks: modelBlocksOf(modelText), Stop: "end"}
			reply := strings.Join(d.upstream.stream(r, splitWhole), "")
			rec, outcome := d.exchange(t, true, reply, 1<<20)
			if rec.Code != http.StatusOK || outcome.UpstreamFailure || outcome.LocalFailure {
				t.Fatalf("stream failed: %d %+v\n%s", rec.Code, outcome, rec.Body)
			}
			events, problems := parseClientSSE(rec.Body.String())
			if len(problems) > 0 {
				t.Fatalf("SSE problems: %v", problems)
			}
			chunks := 0
			for _, event := range events {
				var chunk struct {
					Candidates []struct {
						Content struct {
							Parts []json.RawMessage `json:"parts"`
						} `json:"content"`
					} `json:"candidates"`
				}
				if err := json.Unmarshal([]byte(event.data), &chunk); err != nil {
					t.Fatalf("chunk %s: %v", event.data, err)
				}
				for _, candidate := range chunk.Candidates {
					chunks++
					if len(candidate.Content.Parts) == 0 {
						t.Fatalf("chunk has no parts: %s", event.data)
					}
				}
			}
			if chunks == 0 {
				t.Fatalf("no candidate chunks delivered: %s", rec.Body)
			}
		})
	}
}

// TestGeminiBatchCallCarrierPrecedesCall proves a signed Gemini function call
// yields its carrier before the call, as the stream does.
func TestGeminiBatchCallCarrierPrecedesCall(t *testing.T) {
	for _, d := range modelDirections() {
		if d.upstream.protocol != UpstreamGemini || d.client.protocol != ClientMessages {
			continue
		}
		t.Run(d.name(), func(t *testing.T) {
			r := modelReply{Blocks: []modelBlock{{Kind: modelCall, ID: "call_1", Name: "f", Text: `{}`, Opaque: "sig"}}, Stop: "end"}
			codec := testReasoningCodec(t, "key")
			path, request := d.client.request(false)
			rec, _ := d.envelopeExchange(t, codec, false, path, request, encodeGeminiBatch(r), nil)
			if rec.Code != http.StatusOK {
				t.Fatalf("status %d: %s", rec.Code, rec.Body)
			}
			var doc struct {
				Content []struct {
					Type string `json:"type"`
				} `json:"content"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
				t.Fatal(err)
			}
			if len(doc.Content) < 2 || doc.Content[0].Type != "thinking" || doc.Content[1].Type != "tool_use" {
				t.Fatalf("content blocks = %+v, want thinking before tool_use", doc.Content)
			}
		})
	}
}

// TestGeminiPlaceholderRejectsNonUTF8Base64 proves a base64 placeholder whose
// bytes are not UTF-8 is refused instead of becoming U+FFFD.
func TestGeminiPlaceholderRejectsNonUTF8Base64(t *testing.T) {
	if _, err := ResolveGeminiSignaturePlaceholder("base64:/w=="); err == nil {
		t.Fatal("a non-UTF-8 base64 placeholder was accepted")
	}
	if got, err := ResolveGeminiSignaturePlaceholder("base64:c2ln"); err != nil || got != "sig" {
		t.Fatalf("valid base64 placeholder = %q, %v; want sig", got, err)
	}
}

// TestGeminiResponsePartsDoesNotChargeOutputPhase proves the Gemini renderer
// leaves the output_phase loss to the sealing stage instead of charging it a
// second time (which refused a carriageable exchange under a denying policy).
func TestGeminiResponsePartsDoesNotChargeOutputPhase(t *testing.T) {
	response := CanonicalResponse{
		Status: CanonicalResponseCompleted,
		Stop:   CanonicalStop{Reason: CanonicalStopEndTurn},
		Items: []CanonicalResponseItem{
			&CanonicalMessageItem{
				Role:  CanonicalAssistant,
				Phase: Optional[string]{Value: "final_answer", Set: true},
				Parts: []CanonicalPart{CanonicalText{Text: "hi"}},
			},
		},
	}
	context := &ExchangeContext{LossPolicy: allLossesPolicy()}
	var report ConversionReport
	if _, _, err := geminiResponseParts(response, context, &report); err != nil {
		t.Fatal(err)
	}
	if got := countReportFeature(report, FeatureOutputPhase); got != 0 {
		t.Fatalf("renderer recorded %d output_phase losses, want 0", got)
	}
}

// TestGeminiStreamPromptBlockedSecondHopIsRefusal proves the prompt-blocked
// check is scoped to one hop: a second hop blocked by the provider renders a
// refusal instead of a corrupt-wire contradiction with the first hop's
// candidates.
func TestGeminiStreamPromptBlockedSecondHopIsRefusal(t *testing.T) {
	hop := 0
	handler := NewTranscodeHandler(
		HandlerConfig{Mapping: continuationMapping(UpstreamGemini, "/v1beta"), Upstream: &url.URL{Scheme: "https", Host: "upstream.example"}},
		func(*http.Request) (*http.Response, error) {
			hop++
			body := "data: " + geminiHopReply("one ", "tok") + "\n\n"
			if hop > 1 {
				body = `data: {"promptFeedback":{"blockReason":"SAFETY"}}` + "\n\n"
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(body)),
			}, nil
		},
		nil,
	)
	request := httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(`{"model":"m","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	request.Header.Set("Accept", "text/event-stream")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, request)
	body := rec.Body.String()
	if hop != 2 {
		t.Fatalf("hops = %d, want 2", hop)
	}
	if strings.Contains(body, "event: error") || !strings.Contains(body, "blockReason SAFETY") {
		t.Fatalf("a prompt-blocked second hop did not render a refusal: %s", body)
	}
}
