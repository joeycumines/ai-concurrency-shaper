package transcode

import (
	"bytes"
	"encoding/json"
)

// Native scrub kinds for the native_scrubbed metric.
const (
	NativeScrubV2                 = "v2"
	NativeScrubReference          = "reference"
	NativeScrubUnsupportedVersion = "unsupported_version"
	NativeScrubMalformed          = "malformed"
	NativeScrubSynthetic          = "synthetic"
)

// ScrubNativeReasoning removes the reasoning this proxy owns from a native
// request: thinking it synthesized and envelopes it sealed. A conversation that
// moves from a converted model to a natively served one replays them, and the
// upstream refuses a signature it did not issue. An item that is only reasoning
// is removed, with the message it leaves empty; a part that is the client's own
// content loses the signature alone. Every other byte is kept, and a document of
// another shape is returned unchanged for the upstream to judge. onScrub, when
// non-nil, is called once per removed value with its kind.
func ScrubNativeReasoning(protocol NativeProtocol, body []byte, onScrub func(kind string)) []byte {
	if !bytes.Contains(body, []byte(SyntheticThinkingSignature)) &&
		!bytes.Contains(body, []byte(EnvelopeEncodedFamily)) &&
		!bytes.Contains(body, []byte(`\u`)) {
		return body
	}
	report := func(kind string) {
		if onScrub != nil {
			onScrub(kind)
		}
	}
	switch protocol {
	case NativeMessages:
		scrubBlock := func(block []byte) ([]byte, bool) { return scrubMessagesReasoning(block, report) }
		return editMember(body, "messages", func(message []byte) ([]byte, bool) {
			return editNested(message, "content", func(block []byte) ([]byte, bool) {
				switch stringMember(block, "type") {
				case string(AnthropicContentBlockTypeToolResult), string(AnthropicContentBlockTypeMCPToolResult):
					// The result answers a call, so it stays even when nothing
					// is left in it: a result without content is an empty one.
					scrubbed, keep := editNested(block, "content", scrubBlock)
					if !keep {
						scrubbed, _ = dropMember(scrubbed, "content")
					}
					return scrubbed, true
				}
				return scrubBlock(block)
			})
		})
	case NativeResponses:
		return editMember(body, "input", func(item []byte) ([]byte, bool) {
			scrubKind, owned := ownedSignatureKind(stringMember(item, "encrypted_content"))
			if !owned {
				return item, true
			}
			report(scrubKind)
			// A message, call or call output is the client's own conversation and
			// loses the member alone; any other item is only the opaque state.
			_, message := jsonMember(item, "role")
			_, call := jsonMember(item, "call_id")
			if message || call {
				item, _ = dropMember(item, "encrypted_content")
				return item, true
			}
			return item, false
		})
	case NativeInteractions:
		// Both flat input[] steps and the steps nested in a multi-turn
		// entry's content[] are scrubbed. A thought step with an owned
		// signature is dropped whole; every other step keeps its identity and
		// loses only the signature member.
		var scrubStep func([]byte) ([]byte, bool)
		scrubStep = func(step []byte) ([]byte, bool) {
			if stringMember(step, "type") == "thought" {
				if scrubKind, owned := ownedSignatureKind(stringMember(step, "signature")); owned {
					report(scrubKind)
					return step, false
				}
			} else if scrubKind, owned := ownedSignatureKind(stringMember(step, "signature")); owned {
				report(scrubKind)
				step, _ = dropMember(step, "signature")
			}
			return editNested(step, "content", scrubStep)
		}
		return editMember(body, "input", scrubStep)
	case NativeGemini:
		return editMember(body, "contents", func(content []byte) ([]byte, bool) {
			return editNested(content, "parts", func(part []byte) ([]byte, bool) {
				rest := part
				for _, name := range []string{"thoughtSignature", "thought_signature"} { // the API reads both
					if scrubKind, owned := ownedSignatureKind(stringMember(rest, name)); owned {
						report(scrubKind)
						rest, _ = dropMember(rest, name)
					}
				}
				if len(rest) == len(part) {
					return part, true
				}
				var members map[string]json.RawMessage
				if json.Unmarshal(rest, &members) != nil {
					return rest, true
				}
				if len(members) == 0 || string(members["thought"]) == "true" {
					return rest, false
				}
				// A proxy-emitted empty-text carrier carries nothing the
				// client wrote: drop it rather than replay a hollow part.
				if text, ok := members["text"]; ok && string(text) == `""` {
					if len(members) == 1 ||
						(len(members) == 2 && string(members["thought"]) == "false") {
						return rest, false
					}
				}
				return rest, true
			})
		})
	}
	return body
}

// scrubMessagesReasoning scrubs one Messages content block that is not a
// container; keep is false when the block was only the proxy's reasoning.
func scrubMessagesReasoning(block []byte, report func(kind string)) (out []byte, keep bool) {
	switch stringMember(block, "type") {
	case string(AnthropicContentBlockTypeThinking), string(AnthropicContentBlockTypeRedactedThinking):
		for _, name := range []string{"signature", "data"} {
			if scrubKind, owned := ownedSignatureKind(stringMember(block, name)); owned {
				report(scrubKind)
				return block, false
			}
		}
	case string(AnthropicContentBlockTypeCompaction):
		// The summary stands in for the history it replaced, so the block keeps
		// it, along with any state of the provider's own, and loses the
		// proxy-owned values alone.
		if scrubKind, owned := ownedSignatureKind(stringMember(block, "signature")); owned {
			report(scrubKind)
			block, _ = dropMember(block, "signature")
		}
		if scrubKind, owned := ownedSignatureKind(stringMember(block, "encrypted_content")); owned {
			report(scrubKind)
			block, _ = dropMember(block, "encrypted_content")
			return block, stringMember(block, "content") != ""
		}
	}
	return block, true
}

// ownedSignatureKind classifies a value this proxy owns for the scrub metric.
func ownedSignatureKind(s string) (string, bool) {
	switch {
	case s == SyntheticThinkingSignature:
		return NativeScrubSynthetic, true
	case isReasoningEnvelope(s):
		switch ClassifyEnvelope(s, 0) {
		case EnvelopeCurrent:
			return NativeScrubV2, true
		case EnvelopeReference:
			return NativeScrubReference, true
		case EnvelopeUnsupportedVersion:
			return NativeScrubUnsupportedVersion, true
		default:
			return NativeScrubMalformed, true
		}
	default:
		return "", false
	}
}

// editMember maps the elements of an array member of a document.
func editMember(body []byte, key string, each func([]byte) ([]byte, bool)) []byte {
	member, ok := jsonMember(body, key)
	if !ok {
		return body
	}
	out, changed, _ := filterJSONArray(body[member.start:member.end], each)
	if !changed {
		return body
	}
	return member.splice(body, out)
}

// editNested maps the elements of an array member of one element, which is
// dropped when the edit leaves nothing in it.
func editNested(element []byte, key string, each func([]byte) ([]byte, bool)) ([]byte, bool) {
	member, ok := jsonMember(element, key)
	if !ok {
		return element, true
	}
	out, changed, empty := filterJSONArray(element[member.start:member.end], each)
	if !changed {
		return element, true
	}
	return member.splice(element, out), !empty
}

// DropNativeMembers removes every top-level member with one of the names,
// preserving all other bytes, and returns the names that were actually
// present so the caller reports only real drops. It is the documented
// subscription-request scrub applied to native paths the upstream serves
// directly.
func DropNativeMembers(body []byte, names ...string) ([]byte, []string) {
	var dropped []string
	for _, name := range names {
		var removed bool
		body, removed = dropMember(body, name)
		if removed {
			dropped = append(dropped, name)
		}
	}
	return body, dropped
}

// dropMember removes EVERY member of an object with the given name,
// with one separator each. Every occurrence goes: jsonMember resolves
// last-wins, so dropping only the first duplicate would leave the
// effective (last) member spliced in under a loss line claiming it was
// removed. Dropping all occurrences keeps the splice honest under both
// the first-wins and last-wins readings.
func dropMember(object []byte, key string) ([]byte, bool) {
	removed := false
	for {
		next, ok := dropMemberOnce(object, key)
		if !ok {
			return object, removed
		}
		removed = true
		object = next
	}
}

// dropMemberOnce removes the first member named key, reporting whether
// one was present.
func dropMemberOnce(object []byte, key string) ([]byte, bool) {
	dec := json.NewDecoder(bytes.NewReader(object))
	if _, err := dec.Token(); err != nil {
		return object, false
	}
	previous := int(dec.InputOffset())
	first := true
	for dec.More() {
		name, err := dec.Token()
		if err != nil {
			return object, false
		}
		nameEnd := int(dec.InputOffset())
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return object, false
		}
		end := int(dec.InputOffset())
		if name != key {
			previous, first = end, false
			continue
		}
		if !first {
			return bytes.Join([][]byte{object[:previous], object[end:]}, nil), true
		}
		// The first member's separator is the one that follows it.
		if dec.More() {
			start := bytes.IndexByte(object[end:], ',') + end + 1
			for start < len(object) && object[start] <= ' ' {
				start++
			}
			name := bytes.IndexByte(object[previous:nameEnd], '"') + previous
			return bytes.Join([][]byte{object[:name], object[start:]}, nil), true
		}
		return bytes.Join([][]byte{object[:previous], object[end:]}, nil), true
	}
	return object, false
}

// jsonSpan is the byte range of one value in a JSON document.
type jsonSpan struct{ start, end int }

func (s jsonSpan) splice(raw, value []byte) []byte {
	return bytes.Join([][]byte{raw[:s.start], value, raw[s.end:]}, nil)
}

// stringMember is the value of a string member with exactly this name, or "".
func stringMember(object []byte, key string) (value string) {
	if member, ok := jsonMember(object, key); ok {
		_ = json.Unmarshal(object[member.start:member.end], &value)
	}
	return value
}

// jsonMember locates the value of an object's member: the LAST
// occurrence wins, matching the map-decode semantics downstream
// consumers see — a shadowed earlier duplicate is never spliced.
func jsonMember(raw []byte, key string) (jsonSpan, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return jsonSpan{}, false
	}
	var span jsonSpan
	found := false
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
			span = jsonSpan{end - len(value), end}
			found = true
		}
	}
	return span, found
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
