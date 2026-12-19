package transcode

import (
	"bytes"
	"encoding/json"
	"testing"
)

func TestMessagesCaseDistinctSchemaPropertiesSurvive(t *testing.T) {
	const body = `{"model":"m","max_tokens":16,"tools":[{"name":"case_sensitive","input_schema":{"type":"object","properties":{"ID":{"type":"string"},"id":{"type":"number"}}}}],"messages":[{"role":"user","content":"hi"}]}`
	result, err := DecodeMessagesRequest([]byte(body), StrictLossPolicy())
	if err != nil {
		t.Fatal(err)
	}
	encoded, _, err := RenderChatRequest(result.Request, testExchangeContext(), ChatCapabilities{})
	if err != nil {
		t.Fatal(err)
	}
	for _, property := range []string{`"ID":{"type":"string"}`, `"id":{"type":"number"}`} {
		if !bytes.Contains(encoded, []byte(property)) {
			t.Fatalf("schema property lost: %s", encoded)
		}
	}
}

func TestMessagesResponseCaseDistinctToolArgumentsSurvive(t *testing.T) {
	const body = `{"id":"msg_1","type":"message","role":"assistant","model":"m","content":[{"type":"tool_use","id":"tool_1","name":"run","input":{"PATH":"/usr/bin","Path":"/tmp"}}],"stop_reason":"tool_use","stop_sequence":null,"usage":{"input_tokens":3,"output_tokens":2}}`
	response, _, err := DecodeMessagesResponse([]byte(body), StrictLossPolicy())
	if err != nil {
		t.Fatal(err)
	}
	context := testExchangeContext()
	context.LossPolicy = usageOnlyPolicy()
	encoded, _, err := RenderGeminiResponse(response, context)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(encoded, []byte(`"args":{"PATH":"/usr/bin","Path":"/tmp"}`)) {
		t.Fatalf("case-distinct tool arguments changed: %s", encoded)
	}
}

// TestRenderMessagesDeterministicPrefix proves equal canonical input renders
// byte-identical Messages JSON regardless of map insertion order, so a
// replayed prefix never drifts (prompt caching depends on it).
func TestRenderMessagesDeterministicPrefix(t *testing.T) {
	render := func(metadata map[string]string) string {
		request := baseUserRequest()
		limit := 64
		request.MaxOutputTokens = &limit
		request.Metadata = metadata
		context := testExchangeContext()
		context.LossPolicy = allLossesPolicy()
		body, _, err := RenderMessagesRequest(request, context)
		if err != nil {
			t.Fatal(err)
		}
		return string(body)
	}
	first := render(map[string]string{"b": "2", "a": "1"})
	second := render(map[string]string{"a": "1", "b": "2"})
	if first != second {
		t.Fatalf("rendering depends on map order:\n%s\n%s", first, second)
	}
	// Appending one turn keeps the earlier messages byte-identical.
	longer := baseUserRequest()
	limit := 64
	longer.MaxOutputTokens = &limit
	longer.Metadata = map[string]string{"a": "1", "b": "2"}
	longer.Turns = append(longer.Turns, CanonicalTurn{Role: CanonicalUser, Parts: []CanonicalPart{CanonicalText{Text: "second"}}})
	longContext := testExchangeContext()
	longContext.LossPolicy = allLossesPolicy()
	longBody, _, err := RenderMessagesRequest(longer, longContext)
	if err != nil {
		t.Fatal(err)
	}
	var shortDoc, longDoc struct {
		Messages []json.RawMessage `json:"messages"`
	}
	if err := json.Unmarshal([]byte(first), &shortDoc); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(longBody, &longDoc); err != nil {
		t.Fatal(err)
	}
	if len(shortDoc.Messages) == 0 || len(longDoc.Messages) <= len(shortDoc.Messages) {
		t.Fatalf("unexpected message counts: %d then %d", len(shortDoc.Messages), len(longDoc.Messages))
	}
	for i := range shortDoc.Messages {
		if string(shortDoc.Messages[i]) != string(longDoc.Messages[i]) {
			t.Fatalf("message %d differs between renders:\n%s\n%s", i, shortDoc.Messages[i], longDoc.Messages[i])
		}
	}
}
