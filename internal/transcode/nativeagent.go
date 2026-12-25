package transcode

import (
	"bytes"
	"encoding/json"
	"fmt"

	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode/wire"
	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode/wire/openairesponses"
)

// NormalizeNativeResponsesAgentContext rewrites call_id-less named
// function_call_output items in a native Responses request into standard user
// messages carrying the <external_NAME>...</external_NAME> markup. Codex uses
// this shape for untrusted agent context (such as a /goal objective); strict
// Responses implementations require call_id on every function_call_output.
//
// The rewrite preserves every byte outside the rewritten input items. An item
// this function cannot classify or carry safely is left for the upstream to
// judge; a successful rewrite is recorded as the lossless
// FeatureAgentContextOutput Note.
func NormalizeNativeResponsesAgentContext(body []byte, report *ConversionReport) []byte {
	index := 0
	return editMember(body, "input", func(item []byte) ([]byte, bool) {
		current := index
		index++
		out, ok := normalizeNativeResponsesAgentContextItem(item, current, report)
		if !ok {
			return item, true
		}
		return out, true
	})
}

// nativeResponsesAgentContextFields is the complete field set of a
// function_call_output item this rewrite understands. Any other field means
// the item carries data the message representation cannot preserve, so it is
// left untouched.
var nativeResponsesAgentContextFields = map[string]struct{}{
	"type":      {},
	"id":        {},
	"status":    {},
	"call_id":   {},
	"name":      {},
	"namespace": {},
	"output":    {},
}

func normalizeNativeResponsesAgentContextItem(item []byte, index int, report *ConversionReport) ([]byte, bool) {
	if stringMember(item, "type") != "function_call_output" {
		return nil, false
	}
	fields := make(map[string]json.RawMessage)
	if err := wire.DecodeTolerant(item, &fields); err != nil || len(fields) == 0 {
		return nil, false
	}
	for key := range fields {
		if _, ok := nativeResponsesAgentContextFields[key]; !ok {
			return nil, false
		}
	}
	itemType, ok := decodeJSONString(fields["type"])
	if !ok || itemType != "function_call_output" {
		return nil, false
	}
	if raw, present := fields["status"]; present {
		status, ok := decodeJSONString(raw)
		if !ok || (status != "" && !openairesponses.ValidStatus(openairesponses.ItemStatus(status))) {
			return nil, false
		}
	}
	if raw, present := fields["namespace"]; present {
		if _, ok := decodeJSONString(raw); !ok {
			return nil, false
		}
	}
	if raw, present := fields["call_id"]; present {
		callID, ok := decodeJSONString(raw)
		if !ok || callID != "" {
			return nil, false
		}
	}
	name, ok := decodeJSONString(fields["name"])
	if !ok || name == "" {
		return nil, false
	}
	output, ok := fields["output"]
	if !ok {
		return nil, false
	}
	content, ok := nativeAgentContextMessageContent(name, output)
	if !ok {
		return nil, false
	}
	if raw, present := fields["id"]; present {
		value, ok := decodeJSONString(raw)
		if !ok {
			return nil, false
		}
		if value != "" && report != nil {
			_ = report.Note(
				FeaturePreviousResponseID,
				"input[].id",
				"rewritten agent-context output item ids are not carried on the user message",
			)
		}
	}
	var message bytes.Buffer
	message.WriteString(`{"type":"message","role":"user","content":`)
	message.Write(content)
	message.WriteByte('}')
	if report != nil {
		_ = report.Note(
			FeatureAgentContextOutput,
			fmt.Sprintf("input[%d]", index),
			"a tool output that answers no call is carried as user content naming its source",
		)
	}
	return message.Bytes(), true
}

func nativeAgentContextMessageContent(name string, output json.RawMessage) ([]byte, bool) {
	trimmed := bytes.TrimSpace(output)
	if len(trimmed) == 0 {
		return nil, false
	}
	switch trimmed[0] {
	case '"':
		text, ok := decodeJSONString(trimmed)
		if !ok {
			return nil, false
		}
		return nativeAgentContextSingleText(name, text)
	case '[':
		var parts []json.RawMessage
		if err := json.Unmarshal(trimmed, &parts); err != nil {
			return nil, false
		}
		singleText := false
		var onlyText string
		for _, part := range parts {
			decoded, err := openairesponses.DecodeInputContentPart(part)
			if err != nil {
				return nil, false
			}
			switch value := decoded.(type) {
			case *openairesponses.InputText:
				if len(parts) == 1 {
					singleText = true
					onlyText = value.Text
				}
			case *openairesponses.InputImage, *openairesponses.InputFile:
			default:
				// function_call_output accepts input parts only.
				return nil, false
			}
		}
		if singleText {
			return nativeAgentContextSingleText(name, onlyText)
		}
		var content bytes.Buffer
		open, close := externalContextTags(name)
		openPart, ok := nativeInputTextPart(open)
		if !ok {
			return nil, false
		}
		closePart, ok := nativeInputTextPart(close)
		if !ok {
			return nil, false
		}
		content.WriteByte('[')
		content.Write(openPart)
		for _, part := range parts {
			content.WriteByte(',')
			content.Write(bytes.TrimSpace(part))
		}
		content.WriteByte(',')
		content.Write(closePart)
		content.WriteByte(']')
		return content.Bytes(), true
	default:
		return nil, false
	}
}

func nativeAgentContextSingleText(name, text string) ([]byte, bool) {
	open, close := externalContextTags(name)
	part, ok := nativeInputTextPart(open + text + close)
	if !ok {
		return nil, false
	}
	var content bytes.Buffer
	content.WriteByte('[')
	content.Write(part)
	content.WriteByte(']')
	return content.Bytes(), true
}

func nativeInputTextPart(text string) ([]byte, bool) {
	quoted, err := json.Marshal(text)
	if err != nil {
		return nil, false
	}
	part := make([]byte, 0, len(quoted)+len(`{"type":"input_text","text":}`))
	part = append(part, `{"type":"input_text","text":`...)
	part = append(part, quoted...)
	part = append(part, '}')
	return part, true
}

func decodeJSONString(raw json.RawMessage) (string, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", false
	}
	var value string
	if err := json.Unmarshal(trimmed, &value); err != nil {
		return "", false
	}
	return value, true
}
