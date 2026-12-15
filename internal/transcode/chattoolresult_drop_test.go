package transcode

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

// TestChatToolResultContentDropGated proves the content-drop rendering:
// with the capability on and the loss approved, a tool result renders
// as a content-less tool message (tool_call_id only); without the
// capability the content forwards byte-exact; with the capability on
// but the loss denied the render refuses; and an already-empty result
// needs neither the capability nor the approval.
func TestChatToolResultContentDropGated(t *testing.T) {
	result := CanonicalFunctionResult{CallID: "call_1", Parts: []CanonicalPart{CanonicalText{Text: "result bytes"}}}
	approved := LossPolicy{Allowed: map[Feature]struct{}{FeatureToolResultContentDropped: {}}}
	drop := ChatCapabilities{ToolResultContentDrop: true}

	t.Run("capability and approval omit the content", func(t *testing.T) {
		var report ConversionReport
		msg, err := renderChatToolResult(result, "turns[0].parts[0]", drop, approved, &report)
		if err != nil {
			t.Fatal(err)
		}
		if msg.Role != ChatMessageRoleTool || msg.Content != nil {
			t.Fatalf("message = %+v, want content-less tool message", msg)
		}
		if msg.ChatToolMessage == nil || msg.ChatToolMessage.ToolCallID == nil || *msg.ChatToolMessage.ToolCallID != "call_1" {
			t.Fatalf("tool identity lost: %+v", msg.ChatToolMessage)
		}
		if !reportHasFeature(report, FeatureToolResultContentDropped) {
			t.Fatalf("omission produced no loss: %+v", report.Losses)
		}
		raw, err := json.Marshal(msg)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), "result bytes") || strings.Contains(string(raw), `"content"`) {
			t.Fatalf("content reached the wire: %s", raw)
		}
	})

	t.Run("capability off forwards content even when approved", func(t *testing.T) {
		var report ConversionReport
		msg, err := renderChatToolResult(result, "turns[0].parts[0]", ChatCapabilities{}, approved, &report)
		if err != nil {
			t.Fatal(err)
		}
		if msg.Content == nil || msg.Content.ContentStr == nil || *msg.Content.ContentStr != "result bytes" {
			t.Fatalf("content = %+v, want exact string arm", msg.Content)
		}
		if reportHasFeature(report, FeatureToolResultContentDropped) {
			t.Fatalf("default render recorded a drop: %+v", report.Losses)
		}
	})

	t.Run("capability on and loss denied refuses", func(t *testing.T) {
		var report ConversionReport
		if _, err := renderChatToolResult(result, "turns[0].parts[0]", drop, StrictLossPolicy(), &report); err == nil {
			t.Fatal("denied omission must refuse")
		}
	})

	t.Run("empty result needs neither gate", func(t *testing.T) {
		var report ConversionReport
		empty := CanonicalFunctionResult{CallID: "call_1", Parts: []CanonicalPart{CanonicalText{Text: ""}}}
		msg, err := renderChatToolResult(empty, "turns[0].parts[0]", drop, StrictLossPolicy(), &report)
		if err != nil {
			t.Fatal(err)
		}
		if msg.Content == nil || msg.Content.ContentStr == nil || *msg.Content.ContentStr != "" {
			t.Fatalf("empty result = %+v, want empty string arm", msg.Content)
		}
		if reportHasFeature(report, FeatureToolResultContentDropped) {
			t.Fatalf("empty result recorded a drop: %+v", report.Losses)
		}
	})
}

// TestDropNativeToolResultContent proves the native splice: content
// members are removed from tool messages only, every other byte
// (including a user message's content and the tool_call_id) survives,
// an already-empty tool result is untouched, approval gates the drop,
// and a denied policy returns the original body with the refusal
// naming the feature.
func TestDropNativeToolResultContent(t *testing.T) {
	body := []byte(`{"model":"chat-model","messages":[{"role":"user","content":"hi"},{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"echo","arguments":"{}"}}]},{"role":"tool","tool_call_id":"call_1","content":"result bytes"},{"role":"tool","tool_call_id":"call_2","content":""}]}`)
	approved := LossPolicy{Allowed: map[Feature]struct{}{FeatureToolResultContentDropped: {}}}

	var report ConversionReport
	out, err := DropNativeToolResultContent(body, approved, &report)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"model":"chat-model","messages":[{"role":"user","content":"hi"},{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"echo","arguments":"{}"}}]},{"role":"tool","tool_call_id":"call_1"},{"role":"tool","tool_call_id":"call_2","content":""}]}`
	if string(out) != want {
		t.Fatalf("spliced body = %s\nwant %s", out, want)
	}
	if !reportHasFeature(report, FeatureToolResultContentDropped) {
		t.Fatalf("drop produced no loss: %+v", report.Losses)
	}

	// Denied: original bytes back, refusal names the feature.
	out, err = DropNativeToolResultContent(body, StrictLossPolicy(), nil)
	if string(out) != string(body) {
		t.Fatal("denied drop mutated the body")
	}
	var dropped *ToolResultContentDroppedError
	if !errors.As(err, &dropped) {
		t.Fatalf("err = %T %v, want ToolResultContentDroppedError", err, err)
	}

	// Nothing to drop: identical bytes, no loss, no approval needed.
	empty := []byte(`{"model":"m","messages":[{"role":"tool","tool_call_id":"c1","content":""}]}`)
	var emptyReport ConversionReport
	out, err = DropNativeToolResultContent(empty, StrictLossPolicy(), &emptyReport)
	if err != nil || string(out) != string(empty) || len(emptyReport.Losses) != 0 {
		t.Fatalf("empty history = %s err=%v losses=%+v, want untouched", out, err, emptyReport.Losses)
	}
}
