package transcode

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/joeycumines/ai-concurrency-shaper/internal/metrics"
)

func decodeMessagesBody(t *testing.T, body string, policy LossPolicy) (CanonicalResponse, ConversionReport, error) {
	t.Helper()
	return DecodeMessagesResponse([]byte(body), policy)
}

func TestDecodeMessagesResponseKeepsBlockOrder(t *testing.T) {
	body := `{"id":"msg_1","type":"message","role":"assistant","model":"claude-x",` +
		`"content":[` +
		`{"type":"text","text":"a"},` +
		`{"type":"tool_use","id":"toolu_1","name":"lookup","input":{"q":"x"}},` +
		`{"type":"text","text":"b"}],` +
		`"stop_reason":"tool_use","stop_sequence":null,` +
		`"usage":{"input_tokens":3,"output_tokens":2},` +
		`"cost":0.01}`
	resp, _, err := decodeMessagesBody(t, body, LossPolicy{})
	if err != nil {
		t.Fatalf("DecodeMessagesResponse: %v", err)
	}
	if resp.Status != CanonicalResponseCompleted || resp.Stop.Reason != CanonicalStopToolUse {
		t.Fatalf("status %q stop %+v", resp.Status, resp.Stop)
	}
	if len(resp.Items) != 3 {
		t.Fatalf("items = %d, want 3 in block order", len(resp.Items))
	}
	if first, ok := resp.Items[0].(*CanonicalMessageItem); !ok || len(first.Parts) != 1 {
		t.Fatalf("item 0 = %#v, want a text message", resp.Items[0])
	}
	if _, ok := resp.Items[1].(*CanonicalFunctionCallItem); !ok {
		t.Fatalf("item 1 = %#v, want a function call", resp.Items[1])
	}
	if last, ok := resp.Items[2].(*CanonicalMessageItem); !ok || len(last.Parts) != 1 {
		t.Fatalf("item 2 = %#v, want a text message", resp.Items[2])
	}
}

// TestDecodeMessagesResponseListingKeepsTurnBoundary proves a dropped MCP
// tool listing does not split adjacent text blocks into separate messages.
func TestDecodeMessagesResponseListingKeepsTurnBoundary(t *testing.T) {
	body := `{"id":"msg_1","type":"message","role":"assistant","model":"claude-x",` +
		`"content":[` +
		`{"type":"text","text":"Hello"},` +
		`{"type":"mcp_tool_listing","mcp_server_name":"calendar","tools":[]},` +
		`{"type":"text","text":" world"}],` +
		`"stop_reason":"end_turn","stop_sequence":null,` +
		`"usage":{"input_tokens":3,"output_tokens":2}}`
	resp, report, err := decodeMessagesBody(t, body, LossPolicy{})
	if err != nil {
		t.Fatalf("DecodeMessagesResponse: %v", err)
	}
	if len(resp.Items) != 1 {
		t.Fatalf("items = %d, want one message item containing both text parts", len(resp.Items))
	}
	item, ok := resp.Items[0].(*CanonicalMessageItem)
	if !ok || len(item.Parts) != 2 {
		t.Fatalf("item 0 = %#v, want one message with two text parts", resp.Items[0])
	}
	if !reportHasFeature(report, FeatureAnthropicToolChanges) {
		t.Fatalf("dropped listing produced no note: %+v", report.Losses)
	}
}

// TestDecodeMessagesResponseListingToleratesProviderExtensions proves an
// unmodeled field in a dropped MCP tool listing does not fail the exchange.
// The listing carries no client-visible content, so a provider extension on
// this subject-to-change response surface must be skipped, not fatal.
func TestDecodeMessagesResponseListingToleratesProviderExtensions(t *testing.T) {
	body := `{"id":"msg_1","type":"message","role":"assistant","model":"claude-x",` +
		`"content":[` +
		`{"type":"text","text":"Hello"},` +
		`{"type":"mcp_tool_listing","mcp_server_name":"calendar","tools":` +
		`[{"name":"echo","input_schema":{"type":"object"},"provider_extension":42}]},` +
		`{"type":"text","text":" world"}],` +
		`"stop_reason":"end_turn","stop_sequence":null,` +
		`"usage":{"input_tokens":3,"output_tokens":2}}`
	resp, report, err := decodeMessagesBody(t, body, LossPolicy{})
	if err != nil {
		t.Fatalf("DecodeMessagesResponse rejected a provider extension on a dropped listing: %v", err)
	}
	item, ok := resp.Items[0].(*CanonicalMessageItem)
	if !ok || len(item.Parts) != 2 {
		t.Fatalf("item 0 = %#v, want one message with two text parts", resp.Items[0])
	}
	if !reportHasFeature(report, FeatureAnthropicToolChanges) {
		t.Fatalf("dropped listing produced no note: %+v", report.Losses)
	}
}

func TestDecodeMessagesResponseStopReasons(t *testing.T) {
	tests := []struct {
		name       string
		stop       string
		status     CanonicalResponseStatus
		reason     CanonicalStopReason
		incomplete string
	}{
		{name: "end_turn completes", stop: `"end_turn"`, status: CanonicalResponseCompleted, reason: CanonicalStopEndTurn},
		{name: "max_tokens is incomplete", stop: `"max_tokens"`, status: CanonicalResponseIncomplete, reason: CanonicalStopMaxTokens, incomplete: "max_output_tokens"},
		{name: "refusal is incomplete content_filter", stop: `"refusal"`, status: CanonicalResponseIncomplete, reason: CanonicalStopRefusal, incomplete: "content_filter"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := `{"id":"msg_1","type":"message","role":"assistant","model":"claude-x",` +
				`"content":[{"type":"text","text":"hi"}],"stop_reason":` + tt.stop + `,"usage":{"input_tokens":1,"output_tokens":1}}`
			resp, _, err := decodeMessagesBody(t, body, LossPolicy{})
			if err != nil {
				t.Fatalf("DecodeMessagesResponse: %v", err)
			}
			if resp.Status != tt.status || resp.Stop.Reason != tt.reason || resp.IncompleteReason != tt.incomplete {
				t.Fatalf("status %q stop %q incomplete %q", resp.Status, resp.Stop.Reason, resp.IncompleteReason)
			}
		})
	}

	t.Run("pause_turn has no single-response form", func(t *testing.T) {
		body := `{"id":"msg_1","type":"message","role":"assistant","model":"claude-x",` +
			`"content":[{"type":"text","text":"hi"}],"stop_reason":"pause_turn","usage":{"input_tokens":1,"output_tokens":1}}`
		_, _, err := decodeMessagesBody(t, body, LossPolicy{})
		if _, ok := errors.AsType[*UnrepresentableError](err); !ok {
			t.Fatalf("error = %v, want an unrepresentable refusal", err)
		}
	})

	t.Run("a missing stop_reason never succeeds", func(t *testing.T) {
		body := `{"id":"msg_1","type":"message","role":"assistant","model":"claude-x",` +
			`"content":[{"type":"text","text":"hi"}],"usage":{"input_tokens":1,"output_tokens":1}}`
		if _, _, err := decodeMessagesBody(t, body, LossPolicy{}); err == nil {
			t.Fatal("response without stop_reason was accepted")
		}
	})
}

func TestDecodeMessagesResponseThinkingNeedsApproval(t *testing.T) {
	body := `{"id":"msg_1","type":"message","role":"assistant","model":"claude-x",` +
		`"content":[{"type":"thinking","thinking":"hmm","signature":"sig"},{"type":"text","text":"answer"}],` +
		`"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`

	t.Run("refused when the loss is not approved", func(t *testing.T) {
		if _, _, err := decodeMessagesBody(t, body, LossPolicy{}); err == nil {
			t.Fatal("authenticated thinking passed without approval")
		}
	})

	t.Run("approved loss drops the block and records it", func(t *testing.T) {
		policy := LossPolicy{Allowed: map[Feature]struct{}{FeatureAuthenticatedThinking: {}}}
		resp, report, err := decodeMessagesBody(t, body, policy)
		if err != nil {
			t.Fatalf("DecodeMessagesResponse: %v", err)
		}
		if len(resp.Items) != 1 {
			t.Fatalf("items = %d, want only the answer", len(resp.Items))
		}
		if len(report.Losses) != 1 || report.Losses[0].Feature != FeatureAuthenticatedThinking {
			t.Fatalf("losses = %+v", report.Losses)
		}
	})
}

// geminiMessagesBody is the Gemini generateContent request used by the
// Gemini-client-over-Messages handler tests (messagesstreamupstream_test.go).
const geminiMessagesBody = `{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generationConfig":{"maxOutputTokens":64}}`

// TestDecodeMessagesResponseCompactionSeals proves a server-side compaction
// block is sealed into a reasoning carrier (JSON null content preserved) and
// restores bit-exactly for a Messages upstream.
func TestDecodeMessagesResponseCompactionSeals(t *testing.T) {
	body := `{"id":"msg_1","type":"message","role":"assistant","model":"claude-x",` +
		`"content":[{"type":"compaction","content":null,"encrypted_content":"opaque-encrypted","signature":"opaque-signature"}],` +
		`"stop_reason":"compaction","stop_sequence":null,"usage":{"input_tokens":3,"output_tokens":2}}`
	codec := mustEphemeralCodec(t)
	context := testExchangeContext()
	context.ReasoningCodec = codec
	response, report, err := decodeMessagesResponse([]byte(body), context)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if response.Status != CanonicalResponseCompleted || response.Stop.Reason != CanonicalStopEndTurn {
		t.Fatalf("status %q stop %+v, want a normal completed terminal", response.Status, response.Stop)
	}
	var token string
	for _, item := range response.Items {
		if reasoning, ok := item.(*CanonicalReasoningItem); ok {
			var carrier struct {
				EncryptedContent string `json:"encrypted_content"`
			}
			if err := json.Unmarshal(reasoning.Raw, &carrier); err == nil {
				token = carrier.EncryptedContent
			}
		}
	}
	if token == "" {
		t.Fatalf("no sealed carrier in %+v", response.Items)
	}
	family, data, err := openArtifact(t, codec, ExchangeScope{}, token)
	if err != nil {
		t.Fatal(err)
	}
	if family != reasoningAnthropicCompaction {
		t.Fatalf("family = %q, want the compaction family", family)
	}
	var block struct {
		Content          json.RawMessage `json:"content"`
		EncryptedContent *string         `json:"encrypted_content"`
		Signature        *string         `json:"signature"`
	}
	if err := json.Unmarshal(data, &block); err != nil {
		t.Fatal(err)
	}
	if string(block.Content) != "null" {
		t.Fatalf("content = %q, want JSON null preserved (never coerced to an empty string)", block.Content)
	}
	if block.EncryptedContent == nil || *block.EncryptedContent != "opaque-encrypted" ||
		block.Signature == nil || *block.Signature != "opaque-signature" {
		t.Fatalf("block = %+v", block)
	}
	noted := false
	for _, loss := range report.Losses {
		noted = noted || loss.Detail == "anthropic_compaction_stop"
	}
	if !noted {
		t.Fatalf("no compaction stop note: %+v", report.Losses)
	}
}

// TestDecodeMessagesResponseInputTransformations proves the upstream
// input_transformations extension becomes one metric increment and one
// structured Note per entry, with unknown reasons folded into "other".
func TestDecodeMessagesResponseInputTransformations(t *testing.T) {
	body := `{"id":"msg_1","type":"message","role":"assistant","model":"claude-x",` +
		`"content":[{"type":"text","text":"a"}],` +
		`"input_transformations":[{"reason":"prefix_binding_mismatch"},{"reason":"brand_new"},{"note":"no reason"}],` +
		`"stop_reason":"end_turn","stop_sequence":null,"usage":{"input_tokens":3,"output_tokens":2}}`
	context := testExchangeContext()
	collector := metrics.NewCollector()
	context.transformationObserved = collector.IncReasoningTransformation
	_, report, err := decodeMessagesResponse([]byte(body), context)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	counts := collector.Snapshot().ReasoningTransformations
	if counts["messages\x00prefix_binding_mismatch"] != 1 || counts["messages\x00other"] != 2 {
		t.Fatalf("transformations = %+v, want one known and two other", counts)
	}
	notes := 0
	for _, loss := range report.Losses {
		if strings.Contains(loss.Detail, "upstream_reasoning_transformation:") {
			notes++
		}
	}
	if notes != 3 {
		t.Fatalf("notes = %d, want 3: %+v", notes, report.Losses)
	}
}

// TestDecodeMessagesResponseMapsMCPToolUse proves an mcp_tool_use response
// block becomes the same function-call item as tool_use: client-side tools
// under a server spelling map 1:1 and touch no loss key.
func TestDecodeMessagesResponseMapsMCPToolUse(t *testing.T) {
	body := `{"id":"msg_1","type":"message","role":"assistant","model":"claude-x",` +
		`"content":[` +
		`{"type":"mcp_tool_use","id":"mcp_tool_1","server_name":"calendar","name":"create_event","input":{"title":"x"}}],` +
		`"stop_reason":"tool_use","stop_sequence":null,` +
		`"usage":{"input_tokens":3,"output_tokens":2}}`
	resp, report, err := decodeMessagesBody(t, body, LossPolicy{})
	if err != nil {
		t.Fatalf("DecodeMessagesResponse: %v", err)
	}
	if len(resp.Items) != 1 {
		t.Fatalf("items = %d, want one function call", len(resp.Items))
	}
	call, ok := resp.Items[0].(*CanonicalFunctionCallItem)
	if !ok {
		t.Fatalf("item = %#v, want a function call", resp.Items[0])
	}
	if call.CallID != "mcp_tool_1" || call.Name != "create_event" {
		t.Fatalf("call id/name = %q/%q, want mcp_tool_1/create_event", call.CallID, call.Name)
	}
	if reportHasFeature(report, FeatureAnthropicServerTools) || reportHasFeature(report, FeatureAnthropicServerToolOutput) {
		t.Fatalf("an MCP tool call touched a server-tools loss key: %+v", report.Losses)
	}
}

// TestDecodeMessagesResponseServerBlockKeysByDirection proves server-
// executed response content is gated by the response-side key alone:
// approving the request-side key (the CLI default) does not drop it.
func TestDecodeMessagesResponseServerBlockKeysByDirection(t *testing.T) {
	body := `{"id":"msg_1","type":"message","role":"assistant","model":"claude-x",` +
		`"content":[` +
		`{"type":"text","text":"hi"},` +
		`{"type":"web_search_tool_result","tool_use_id":"srv_1","content":[{"type":"web_search_result","url":"https://example.com","title":"T","encrypted_content":"e","page_age":null}]}],` +
		`"stop_reason":"end_turn","stop_sequence":null,` +
		`"usage":{"input_tokens":3,"output_tokens":2}}`
	if _, _, err := decodeMessagesBody(t, body, LossPolicy{Allowed: map[Feature]struct{}{FeatureAnthropicServerTools: {}}}); err == nil {
		t.Fatal("request-side approval alone must not drop response server content")
	}
	resp, report, err := decodeMessagesBody(t, body, LossPolicy{Allowed: map[Feature]struct{}{FeatureAnthropicServerToolOutput: {}}})
	if err != nil {
		t.Fatalf("DecodeMessagesResponse with response approval: %v", err)
	}
	if !reportHasFeature(report, FeatureAnthropicServerToolOutput) {
		t.Fatalf("dropped server block produced no response-side loss: %+v", report.Losses)
	}
	if len(resp.Items) != 1 {
		t.Fatalf("items = %d, want the surviving text message only", len(resp.Items))
	}
}

// TestDecodeMessagesResponseRejectsResultBlock proves an mcp_tool_result on
// the response surface is contradictory wire, not absorbable content.
func TestDecodeMessagesResponseRejectsResultBlock(t *testing.T) {
	body := `{"id":"msg_1","type":"message","role":"assistant","model":"claude-x",` +
		`"content":[` +
		`{"type":"mcp_tool_result","tool_use_id":"mcp_tool_1","content":"done"}],` +
		`"stop_reason":"end_turn","stop_sequence":null,` +
		`"usage":{"input_tokens":3,"output_tokens":2}}`
	if _, _, err := decodeMessagesBody(t, body, LossPolicy{Allowed: map[Feature]struct{}{FeatureAnthropicServerToolOutput: {}}}); err == nil {
		t.Fatal("a request-only result block on the response surface must fail")
	}
}
