package transcode

import (
	"bytes"
	"encoding/json"
)

// ScrubNativeThinking removes the thinking blocks this proxy synthesized
// (SyntheticThinkingSignature) from a native Messages request: a conversation
// that moves from a converted model to a natively served one replays them, and
// the upstream refuses a signature it did not issue. A message left without
// content is removed. Every other byte is kept, and a document that does not
// have the Messages shape is returned unchanged for the upstream to judge.
func ScrubNativeThinking(body []byte) []byte {
	if !bytes.Contains(body, []byte(SyntheticThinkingSignature)) && !bytes.Contains(body, []byte(`\u`)) {
		return body
	}
	messages, ok := jsonMember(body, "messages")
	if !ok {
		return body
	}
	out, changed, _ := filterJSONArray(body[messages.start:messages.end], func(message []byte) ([]byte, bool) {
		content, ok := jsonMember(message, "content")
		if !ok {
			return message, true
		}
		blocks, changed, empty := filterJSONArray(message[content.start:content.end], func(block []byte) ([]byte, bool) {
			var thinking struct {
				Type      string `json:"type"`
				Signature string `json:"signature"`
			}
			synthetic := json.Unmarshal(block, &thinking) == nil &&
				thinking.Type == string(AnthropicContentBlockTypeThinking) &&
				thinking.Signature == SyntheticThinkingSignature
			return block, !synthetic
		})
		if !changed {
			return message, true
		}
		return content.splice(message, blocks), !empty
	})
	if !changed {
		return body
	}
	return messages.splice(body, out)
}

// jsonSpan is the byte range of one value in a JSON document.
type jsonSpan struct{ start, end int }

func (s jsonSpan) splice(raw, value []byte) []byte {
	return bytes.Join([][]byte{raw[:s.start], value, raw[s.end:]}, nil)
}

// jsonMember locates the value of an object's member.
func jsonMember(raw []byte, key string) (jsonSpan, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return jsonSpan{}, false
	}
	for dec.More() {
		name, err := dec.Token()
		if err != nil {
			return jsonSpan{}, false
		}
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return jsonSpan{}, false
		}
		if name == key {
			end := int(dec.InputOffset())
			return jsonSpan{end - len(value), end}, true
		}
	}
	return jsonSpan{}, false
}

// filterJSONArray maps the elements of an array, dropping those for which keep
// is false together with one separator each; empty reports that none is left.
// It reports changed false, and returns raw, when no element changed or raw is
// not an array.
func filterJSONArray(raw []byte, each func(element []byte) (out []byte, keep bool)) (out []byte, changed, empty bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('[') {
		return raw, false, false
	}
	empty = true
	copied, end := 0, 0 // raw[:copied] is in out or dropped; end of the last element
	for dec.More() {
		var element json.RawMessage
		if err := dec.Decode(&element); err != nil {
			return raw, false, false
		}
		previous := end
		end = int(dec.InputOffset())
		start := end - len(element)
		value, keep := each(element)
		switch {
		case !keep && empty:
			// Nothing precedes it yet: its separator is the one that follows.
			if previous == 0 {
				out = append(out, raw[:start]...)
			}
			copied, changed = end, true
		case !keep:
			out = append(out, raw[copied:previous]...)
			copied, changed = end, true
		default:
			if empty && previous != 0 {
				copied = start
			}
			out = append(out, raw[copied:start]...)
			out = append(out, value...)
			copied, empty = end, false
			changed = changed || !bytes.Equal(value, element)
		}
	}
	if !changed {
		return raw, false, false
	}
	return append(out, raw[copied:]...), true, empty
}
