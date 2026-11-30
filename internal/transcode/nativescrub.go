package transcode

import (
	"bytes"
	"encoding/json"
)

// ScrubNativeThinking removes the thinking blocks this proxy synthesized
// (SyntheticThinkingSignature) from a native Messages request: a conversation
// that moves from a converted model to a natively served one replays them, and
// the upstream refuses a signature it did not issue. A message left without
// content is removed. Every other value keeps its
// bytes, and a document that does not
// have the Messages shape is returned unchanged for the upstream to judge.
func ScrubNativeThinking(body []byte) []byte {
	if !bytes.Contains(body, []byte(SyntheticThinkingSignature)) {
		return body
	}
	messages, ok := jsonMember(body, "messages")
	if !ok {
		return body
	}
	out, changed := filterJSONArray(body[messages.start:messages.end], func(message []byte) ([]byte, bool) {
		content, ok := jsonMember(message, "content")
		if !ok {
			return message, true
		}
		blocks, changed := filterJSONArray(message[content.start:content.end], func(block []byte) ([]byte, bool) {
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
		return content.splice(message, blocks), !bytes.Equal(blocks, []byte("[]"))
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
// is false. It reports false, and returns raw, when no element changed or raw
// is not an array.
func filterJSONArray(raw []byte, each func(element []byte) (out []byte, keep bool)) ([]byte, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('[') {
		return raw, false
	}
	var kept [][]byte
	changed := false
	for dec.More() {
		var element json.RawMessage
		if err := dec.Decode(&element); err != nil {
			return raw, false
		}
		out, keep := each(element)
		changed = changed || !keep || !bytes.Equal(out, element)
		if keep {
			kept = append(kept, out)
		}
	}
	if !changed {
		return raw, false
	}
	return bytes.Join([][]byte{[]byte("["), bytes.Join(kept, []byte(",")), []byte("]")}, nil), true
}
