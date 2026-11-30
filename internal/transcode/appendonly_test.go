package transcode

import (
	"encoding/json"
	"reflect"
	"testing"
)

func mustJSONMap(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("unmarshal: %v\n%s", err, raw)
	}
	return m
}

func assertSlicePrefix(t *testing.T, label string, r1, r2 []any) {
	t.Helper()
	if len(r2) < len(r1) {
		t.Fatalf("%s shrank from %d to %d", label, len(r1), len(r2))
	}
	for i := range r1 {
		if !reflect.DeepEqual(r1[i], r2[i]) {
			t.Fatalf("%s prefix diverged at index %d:\nR1: %#v\nR2: %#v", label, i, r1[i], r2[i])
		}
	}
}

func TestAppendOnlyRenderingResponsesWithPositionalSystem(t *testing.T) {
	allAllowed := LossPolicy{Allowed: map[Feature]struct{}{}}
	for _, e := range lossRegistry {
		allAllowed.Allowed[e.Key] = struct{}{}
	}

	turn1 := []byte(`{
		"model": "claude-sonnet-4-5",
		"max_tokens": 128,
		"system": "You are a helpful assistant.",
		"messages": [
			{"role": "user", "content": "Hello"},
			{"role": "assistant", "content": "Hi there"}
		]
	}`)
	turn2 := []byte(`{
		"model": "claude-sonnet-4-5",
		"max_tokens": 128,
		"system": "You are a helpful assistant.",
		"messages": [
			{"role": "user", "content": "Hello"},
			{"role": "assistant", "content": "Hi there"},
			{"role": "system", "content": "Mid-session reminder: keep answers short."},
			{"role": "user", "content": "Summarize."}
		]
	}`)

	dec1, err := DecodeMessagesRequest(turn1, allAllowed)
	if err != nil {
		t.Fatal(err)
	}
	dec2, err := DecodeMessagesRequest(turn2, allAllowed)
	if err != nil {
		t.Fatal(err)
	}

	ctxPos := func() *ExchangeContext {
		return &ExchangeContext{
			UpstreamModel: "upstream",
			LossPolicy:    StrictLossPolicy(),
			Capabilities:  ChatCapabilities{SystemAnywhere: true},
		}
	}
	r1Bytes, rep1, err := RenderResponsesRequest(dec1.Request, ctxPos())
	if err != nil {
		t.Fatalf("turn1 positional render: %v", err)
	}
	r2Bytes, rep2, err := RenderResponsesRequest(dec2.Request, ctxPos())
	if err != nil {
		t.Fatalf("turn2 positional render: %v", err)
	}
	if len(rep1.Losses) != 0 || len(rep2.Losses) != 0 {
		t.Fatalf("expected lossless positional render, got rep1=%v rep2=%v", rep1.Losses, rep2.Losses)
	}
	m1, m2 := mustJSONMap(t, r1Bytes), mustJSONMap(t, r2Bytes)
	assertSlicePrefix(t, "responses.input", m1["input"].([]any), m2["input"].([]any))
	for _, m := range []map[string]any{m1, m2} {
		if m["instructions"] != "You are a helpful assistant." {
			t.Fatalf("instructions = %v", m["instructions"])
		}
	}
	if item := m2["input"].([]any)[2].(map[string]any); item["role"] != "system" {
		t.Fatalf("mid-conversation item = %v", item)
	}

	// Without SystemAnywhere, the mid-session system turn hoists into instructions and MUST report mid_conversation_system.
	ctxJoin := func() *ExchangeContext {
		return &ExchangeContext{
			UpstreamModel: "upstream",
			LossPolicy:    allAllowed,
		}
	}
	_, repJoin, err := RenderResponsesRequest(dec2.Request, ctxJoin())
	if err != nil {
		t.Fatalf("turn2 join render: %v", err)
	}
	if !reportHasFeature(repJoin, FeatureMidConversationSystem) {
		t.Fatalf("expected %s loss when SystemAnywhere is off, got %v", FeatureMidConversationSystem, repJoin.Losses)
	}
}

func TestAppendOnlyRenderingPlainTurnsAllDirections(t *testing.T) {
	allAllowed := LossPolicy{Allowed: map[Feature]struct{}{}}
	for _, e := range lossRegistry {
		allAllowed.Allowed[e.Key] = struct{}{}
	}
	caps := ChatCapabilities{SystemAnywhere: true, ParallelToolCalls: true}
	ctx := func() *ExchangeContext {
		return &ExchangeContext{UpstreamModel: "m", LossPolicy: allAllowed, Capabilities: caps}
	}

	t1 := []byte(`{"model":"m","max_tokens":64,"system":"sys","messages":[{"role":"user","content":"u1"},{"role":"assistant","content":"a1"}]}`)
	t2 := []byte(`{"model":"m","max_tokens":64,"system":"sys","messages":[{"role":"user","content":"u1"},{"role":"assistant","content":"a1"},{"role":"user","content":"u2"}]}`)
	d1, err := DecodeMessagesRequest(t1, allAllowed)
	if err != nil {
		t.Fatal(err)
	}
	d2, err := DecodeMessagesRequest(t2, allAllowed)
	if err != nil {
		t.Fatal(err)
	}

	for name, check := range map[string]struct {
		key    string
		render func(CanonicalRequest) ([]byte, ConversionReport, error)
	}{
		"messages->chat":      {"messages", func(r CanonicalRequest) ([]byte, ConversionReport, error) { return RenderChatRequest(r, ctx(), caps) }},
		"messages->responses": {"input", func(r CanonicalRequest) ([]byte, ConversionReport, error) { return RenderResponsesRequest(r, ctx()) }},
		"messages->gemini":    {"contents", func(r CanonicalRequest) ([]byte, ConversionReport, error) { return RenderGeminiRequest(r, ctx()) }},
	} {
		t.Run(name, func(t *testing.T) {
			b1, _, err := check.render(d1.Request)
			if err != nil {
				t.Fatal(err)
			}
			b2, _, err := check.render(d2.Request)
			if err != nil {
				t.Fatal(err)
			}
			m1, m2 := mustJSONMap(t, b1), mustJSONMap(t, b2)
			assertSlicePrefix(t, name+"."+check.key, m1[check.key].([]any), m2[check.key].([]any))
		})
	}
}

func TestRenderResponsesRequestPositionalSystemEmptyRefused(t *testing.T) {
	ctx := &ExchangeContext{
		UpstreamModel: "upstream",
		LossPolicy:    permissiveLossPolicy(),
		Capabilities:  ChatCapabilities{SystemAnywhere: true},
	}
	req := CanonicalRequest{
		ClientModel: "m",
		Turns: []CanonicalTurn{
			{Role: CanonicalSystem, Parts: []CanonicalPart{CanonicalText{Text: ""}}},
		},
	}
	if _, _, err := RenderResponsesRequest(req, ctx); err == nil {
		t.Fatal("expected error when positional system produces empty input[], got nil")
	}
}
