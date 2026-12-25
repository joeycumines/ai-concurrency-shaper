package transcode

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
)

// envelopeConversation drives one Responses client against a Messages upstream
// through the real handler, so a replayed envelope takes the path a client's
// own follow-up takes.
type envelopeConversation struct {
	direction modelDirection
	handler   *TranscodeHandler
	observer  *captureEnvelopeObserver
	reply     modelReply
	upstream  []byte
}

func newEnvelopeConversation(t *testing.T, codec *ReasoningCodec, cascade string, continuity *ContinuityStore, kinds ...modelKind) *envelopeConversation {
	t.Helper()
	index := slices.IndexFunc(envelopeDirections(), func(d modelDirection) bool {
		return d.client.protocol == ClientResponses && d.upstream.protocol == UpstreamMessages
	})
	if index < 0 {
		t.Fatal("no Responses to Messages direction")
	}
	c := &envelopeConversation{
		direction: envelopeDirections()[index],
		observer:  &captureEnvelopeObserver{},
		reply:     modelReply{Blocks: modelBlocksOf(kinds...), Stop: "end", Usage: modelUsage{Input: 11, Output: 7}},
	}
	mapping := c.direction.mapping()
	mapping.ReasoningCodec = codec
	mapping.AnthropicThinkingCascade = cascade
	c.handler = NewTranscodeHandler(HandlerConfig{
		Mapping:          mapping,
		Upstream:         &url.URL{Scheme: "https", Host: "upstream.example"},
		EnvelopeObserver: c.observer,
		Continuity:       continuity,
	}, func(r *http.Request) (*http.Response, error) {
		var err error
		if c.upstream, err = io.ReadAll(r.Body); err != nil {
			return nil, err
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(c.direction.upstream.batch(c.reply))),
		}, nil
	}, nil)
	return c
}

// request returns the client's opening request.
func (c *envelopeConversation) request(t *testing.T) obj {
	t.Helper()
	_, body := c.direction.client.request(false)
	var request obj
	if err := json.Unmarshal([]byte(body), &request); err != nil {
		t.Fatal(err)
	}
	delete(request, "instructions")
	return request
}

func (c *envelopeConversation) send(t *testing.T, request obj) *httptest.ResponseRecorder {
	t.Helper()
	path, _ := c.direction.client.request(false)
	c.observer.events, c.upstream = nil, nil
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(modelJSON(request)))
	r.Header.Set("Authorization", "Bearer envelope-test-credential")
	rec := httptest.NewRecorder()
	c.handler.ServeHTTP(rec, r)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body)
	}
	return rec
}

// answered is what the client replays after a reply: the reply's own output
// items, then a result for each call.
func (c *envelopeConversation) answered(t *testing.T, rec *httptest.ResponseRecorder) arr {
	t.Helper()
	items := c.direction.history(t, rec, false)
	for _, block := range c.reply.Blocks {
		if block.Kind == modelCall {
			items = append(items, obj{"type": "function_call_output", "call_id": block.ID, "output": "ok"})
		}
	}
	return items
}

// assistantShapes lists the block types of each assistant message the upstream
// received.
func (c *envelopeConversation) assistantShapes(t *testing.T) []string {
	t.Helper()
	var request struct {
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(c.upstream, &request); err != nil {
		t.Fatal(err)
	}
	var shapes []string
	for _, message := range request.Messages {
		if message.Role != "assistant" {
			continue
		}
		var blocks []struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(message.Content, &blocks); err != nil {
			t.Fatalf("assistant content %s: %v", message.Content, err)
		}
		types := make([]string, len(blocks))
		for i, block := range blocks {
			types[i] = block.Type
		}
		shapes = append(shapes, strings.Join(types, ","))
	}
	return shapes
}

// TestReplyStaysOneAssistantMessage proves a reply whose items a Responses
// client replays separately reaches a Messages upstream as the one message it
// was issued as, so the default cascade sees no gap and keeps every block.
func TestReplyStaysOneAssistantMessage(t *testing.T) {
	for _, tc := range []struct {
		name  string
		kinds []modelKind
		want  string
	}{
		{"text between thinking and call", []modelKind{modelReasoning, modelText, modelCall}, "thinking,text,tool_use"},
		{"interleaved thinking", []modelKind{modelReasoning, modelText, modelReasoning, modelCall}, "thinking,text,thinking,tool_use"},
	} {
		for _, cascade := range []string{"prune-prefix", "none"} {
			t.Run(tc.name+"/"+cascade, func(t *testing.T) {
				c := newEnvelopeConversation(t, testReasoningCodec(t, "key"), cascade, nil, tc.kinds...)
				request := c.request(t)
				for range 2 {
					request["input"] = append(list(request["input"]), c.answered(t, c.send(t, request))...)
				}
				c.send(t, request)
				if got, want := c.assistantShapes(t), []string{tc.want, tc.want}; !slices.Equal(got, want) {
					t.Errorf("assistant messages = %q, want %q", got, want)
				}
				if reasons := c.observer.missReasons(); len(reasons) != 0 {
					t.Errorf("miss reasons = %v, want none", reasons)
				}
			})
		}
	}
}

// TestThinkingCascadeKeepsRuns proves which thinking blocks survive prune-prefix
// for each position a gap can take.
func TestThinkingCascadeKeepsRuns(t *testing.T) {
	scope := testEnvelopeScope()
	codec := testEnvelopeCodec(t, strings.Repeat("k", 32))
	foreign := scope
	foreign.Principal = "user-b"
	lost, _ := sealArtifact(t, codec, foreign, reasoningAnthropicBlock, familyArtifact(reasoningAnthropicBlock))

	// Each step is one turn: u a user turn, p a plain assistant turn, x an
	// assistant turn whose envelope is lost, and a digit an assistant turn whose
	// thinking carries that digit.
	for _, tc := range []struct{ name, steps, want string }{
		{"plain turn before the first run", "u p u 1 u 2 u", "12"},
		{"plain turn after the last run", "u 1 u 2 u p u", "12"},
		{"plain turn between runs", "u 1 u p u 2 u 3 u", "1"},
		{"plain turn before and between runs", "u p u 1 u p u 2 u", "1"},
		{"lost envelope between runs", "u 1 u x u 2 u 3 u", "23"},
		{"plain turn older than a lost envelope", "u 1 u p u x u 2 u", "2"},
		{"lost envelope inside one reply", "u 1 x 2 p u", "2"},
		{"lost envelope leading a reply with text", "u x p u 1 u", "1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := &CanonicalRequest{}
			for step := range strings.FieldsSeq(tc.steps) {
				turn := CanonicalTurn{Role: CanonicalAssistant, Parts: []CanonicalPart{CanonicalText{Text: "answer"}}}
				switch step {
				case "u":
					turn.Role = CanonicalUser
				case "p":
				case "x":
					turn.Parts = []CanonicalPart{CanonicalReasoning{Token: lost}}
				default:
					token, _ := sealArtifact(t, codec, scope, reasoningAnthropicBlock,
						[]byte(`{"type":"thinking","thinking":"`+step+`","signature":"opaque"}`))
					turn.Parts = []CanonicalPart{CanonicalReasoning{Token: token}}
				}
				request.Turns = append(request.Turns, turn)
			}
			context := &ExchangeContext{
				IDs: NewExchangeIDs(), LossPolicy: allLossesPolicy(), ReasoningCodec: codec,
				ReasoningExchangeScope: scope, AnthropicThinkingCascade: "prune-prefix",
			}
			if err := resolveReasoning(request, context, &ConversionReport{}); err != nil {
				t.Fatal(err)
			}
			var kept string
			for _, turn := range request.Turns {
				for _, part := range turn.Parts {
					reasoning, ok := part.(CanonicalReasoning)
					if !ok {
						continue
					}
					var block struct{ Thinking string }
					if err := json.Unmarshal(reasoning.Data, &block); err != nil {
						t.Fatal(err)
					}
					kept += block.Thinking
				}
			}
			if kept != tc.want {
				t.Errorf("thinking kept = %q, want %q", kept, tc.want)
			}
		})
	}
}

// TestJoinedReplyRecordsSecondPhase proves joining a reply's turns does not hide
// a message phase the target cannot carry.
func TestJoinedReplyRecordsSecondPhase(t *testing.T) {
	scope := testEnvelopeScope()
	codec := testEnvelopeCodec(t, strings.Repeat("k", 32))
	token, _ := sealArtifact(t, codec, scope, reasoningAnthropicBlock, familyArtifact(reasoningAnthropicBlock))
	message := func(phase string) CanonicalTurn {
		return CanonicalTurn{
			Role: CanonicalAssistant, Phase: Optional[string]{Value: phase, Set: true},
			Parts: []CanonicalPart{CanonicalText{Text: phase}},
		}
	}
	limit := 64
	request := CanonicalRequest{MaxOutputTokens: &limit, Turns: []CanonicalTurn{
		{Role: CanonicalUser, Parts: []CanonicalPart{CanonicalText{Text: "question"}}},
		{Role: CanonicalAssistant, Parts: []CanonicalPart{CanonicalReasoning{Token: token}}},
		message("commentary"), message("final_answer"),
		{Role: CanonicalUser, Parts: []CanonicalPart{CanonicalText{Text: "next"}}},
	}}
	context := &ExchangeContext{
		IDs: NewExchangeIDs(), LossPolicy: allLossesPolicy(), ReasoningCodec: codec,
		ReasoningExchangeScope: scope, AnthropicThinkingCascade: "prune-prefix",
	}
	var report ConversionReport
	if err := resolveReasoning(&request, context, &report); err != nil {
		t.Fatal(err)
	}
	_, rendered, err := RenderMessagesRequest(request, context)
	if err != nil {
		t.Fatal(err)
	}
	phases := 0
	for _, loss := range append(report.Losses, rendered.Losses...) {
		if loss.Feature == FeatureOutputPhase {
			phases++
		}
	}
	if phases != 2 {
		t.Errorf("recorded phase losses = %d, want one per message", phases)
	}
}
