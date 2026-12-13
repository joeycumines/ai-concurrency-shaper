package transcode

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
)

// ToolResultContentDroppedError reports that a natively served Chat
// request carries non-empty tool-result content and the route's loss
// policy does not approve omitting it under
// FeatureToolResultContentDropped. The caller refuses the exchange
// locally with a dialect-shaped error; the body is never mutated on
// this path.
type ToolResultContentDroppedError struct {
	Path string
}

func (e *ToolResultContentDroppedError) Error() string {
	return fmt.Sprintf(
		"transcode field %s uses unsupported feature %q",
		e.Path, string(FeatureToolResultContentDropped),
	)
}

// IsToolResultContentDropped reports whether err is a
// ToolResultContentDroppedError.
func IsToolResultContentDropped(err error) (*ToolResultContentDroppedError, bool) {
	if dropped, ok := errors.AsType[*ToolResultContentDroppedError](err); ok {
		return dropped, true
	}
	return nil, false
}

// DropNativeToolResultContent removes the content member from every
// Chat tool-role message in a natively served request body, splicing
// only that member's span so every other byte — message order, tool-call
// identity, the rest of each tool message — is preserved exactly.
// Enable it only for an upstream that rejects non-empty tool output
// after an assistant tool_calls item in replayed history while
// accepting content-less tool messages.
//
// A tool message whose content is absent, null, an empty string, or an
// empty array already has the shape such upstreams accept and is left
// byte-identical with no loss recorded. Any other content (a non-empty
// string or a non-empty block array) is dropped and recorded once in
// report under FeatureToolResultContentDropped at the first dropped
// message's path, mirroring the transcoded renderer's single aggregated
// loss. When the policy denies the feature and any content would be
// dropped, the original body is returned unchanged with a
// *ToolResultContentDroppedError naming the first offending path.
//
// Precondition: body is a validated document (the native caller runs
// the whole-document tolerant decode, which rejects duplicate keys at
// any depth, before this splice). With duplicate keys the last-wins
// member resolution could read an empty shadowed tail as
// nothing-to-drop; that posture is unreachable through the proxy and
// matches every other native splice helper.
func DropNativeToolResultContent(body []byte, policy LossPolicy, report *ConversionReport) ([]byte, error) {
	if len(body) == 0 {
		return body, nil
	}
	// Fast path: a tool result needs a tool message, and the document
	// must mention both the role spelling and a content member before
	// any scan pays. The \\u arm catches escaped member-name spellings
	// (\u0074ool_call_id and friends decode to the same names), so an
	// escaped spelling can never silently bypass the gate.
	if !bytes.Contains(body, []byte(`"tool"`)) && !bytes.Contains(body, []byte(`\u`)) {
		return body, nil
	}
	if !bytes.Contains(body, []byte(`"content"`)) && !bytes.Contains(body, []byte(`\u`)) {
		return body, nil
	}
	// Probe first (read-only): under a denying policy the refusal must
	// name the denial before any splice runs, and an all-empty history
	// needs no approval at all.
	firstPath, droppable := nativeToolResultDropPath(body)
	if !droppable {
		return body, nil
	}
	if !policy.Allows(FeatureToolResultContentDropped) {
		return body, &ToolResultContentDroppedError{Path: firstPath}
	}
	if report != nil {
		if err := report.Lose(policy, FeatureToolResultContentDropped, firstPath, toolResultContentDropDetail); err != nil {
			return body, err
		}
	}
	out := editMember(body, "messages", func(message []byte) ([]byte, bool) {
		if stringMember(message, "role") != "tool" {
			return message, true
		}
		if !nativeToolResultDroppable(message) {
			return message, true
		}
		return dropMember(message, "content"), true
	})
	return out, nil
}

// toolResultContentDropDetail is the shared loss detail for an omitted
// tool result, transcoded and native alike.
const toolResultContentDropDetail = "the tool result content is omitted for an upstream that rejects non-empty tool output after an assistant tool call; the model does not see the result"

// nativeToolResultDropPath reports the loss path of the first tool
// message (in document order) whose content would be dropped, mirroring
// DropNativeToolResultContent's scan. The second result is false when
// no tool message carries droppable content.
func nativeToolResultDropPath(body []byte) (string, bool) {
	found := ""
	_ = editMember(body, "messages", func(message []byte) ([]byte, bool) {
		if found == "" && stringMember(message, "role") == "tool" && nativeToolResultDroppable(message) {
			found = "messages[].content"
		}
		return message, true
	})
	return found, found != ""
}

// nativeToolResultDroppable reports whether a tool message's content
// carries bytes an omission would lose: anything other than an absent
// member, null, an empty string, or an empty array. A member whose
// value does not decode as one of those shapes counts as content —
// the splice only ever removes it under an approved loss, and an
// unparseable span stays untouched when nothing is approved.
func nativeToolResultDroppable(message []byte) bool {
	member, ok := jsonMember(message, "content")
	if !ok {
		return false
	}
	raw := bytes.TrimSpace(message[member.start:member.end])
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return false
	}
	if raw[0] == '"' {
		var text string
		if err := json.Unmarshal(raw, &text); err != nil {
			return true
		}
		return text != ""
	}
	if raw[0] == '[' {
		var blocks []json.RawMessage
		if err := json.Unmarshal(raw, &blocks); err != nil {
			return true
		}
		return len(blocks) > 0
	}
	return true
}
