package transcode

import (
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode/wire"
	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode/wire/anthropicmessages"
)

// messagesExtraInputError refuses a request field outside the client contract
// in the words the Messages API itself uses. Claude Code recovers from such a
// refusal only when the message starts with the field's path: it stops sending
// the field, and where the field asked the server for a safety check
// (safeguards) it falls back to its own. Accepting and dropping such a field
// would silently disable the check, and any other wording strands the session.
type messagesExtraInputError struct {
	path  string
	cause error
}

func (e *messagesExtraInputError) Error() string {
	return e.path + ": Extra inputs are not permitted"
}

func (e *messagesExtraInputError) Unwrap() error { return e.cause }

// messagesDecodeError names the request field a strict decode refused.
func messagesDecodeError(body []byte, err error) error {
	decodeErr, ok := errors.AsType[*wire.DecodeError](err)
	if !ok || decodeErr.Kind != wire.DecodeUnknownField {
		return err
	}
	quoted, ok := strings.CutPrefix(decodeErr.Message, "json: unknown field ")
	if !ok {
		return err
	}
	field, unquoteErr := strconv.Unquote(quoted)
	if unquoteErr != nil {
		return err
	}
	var request any
	if json.Unmarshal(body, &request) != nil {
		return err
	}
	path := fieldPath(request, field)
	if path == "" {
		return err
	}
	return &messagesExtraInputError{path: path, cause: err}
}

const maxFieldCandidates = 16

type fieldCandidate struct {
	path string
	obj  map[string]any
}

// fieldPath returns the dotted path of an object where field is actually
// rejected by the strict Messages decoder. When the same key name also appears
// validly elsewhere in the request (for example cache_control on a system
// block vs. on a thinking block), each candidate is checked against
// wire.Decode so a valid field is never blamed.
func fieldPath(value any, field string) string {
	candidates := collectFieldCandidates(value, field)
	// Telling candidates apart decodes the request once for each, so a request
	// repeating the key many times keeps the decoder's own error.
	if len(candidates) == 0 || len(candidates) > maxFieldCandidates {
		return ""
	}
	if len(candidates) == 1 {
		return candidates[0].path
	}
	// First pass: test removing field from each candidate individually.
	// Deleting a genuinely unknown field clears that DecodeUnknownField error
	// without introducing a validation error on a valid sibling.
	for _, c := range candidates {
		if clearsUnknownField(value, c, field) {
			return c.path
		}
	}
	// Second pass: multiple invalid occurrences of the same unknown field in
	// one request. Peel off occurrences from the back while the same unknown
	// field error persists, leaving valid required fields untouched.
	var removed []struct {
		c   fieldCandidate
		val any
	}
	defer func() {
		for _, r := range removed {
			r.c.obj[field] = r.val
		}
	}()
	for i := len(candidates) - 1; i >= 0; i-- {
		c := candidates[i]
		orig := c.obj[field]
		delete(c.obj, field)
		if isSameUnknownField(value, field) {
			removed = append(removed, struct {
				c   fieldCandidate
				val any
			}{c, orig})
			continue
		}
		if clearsErrorWithoutValidationFailure(value, field) {
			return c.path
		}
		c.obj[field] = orig
	}
	return ""
}

func clearsUnknownField(root any, c fieldCandidate, field string) bool {
	orig := c.obj[field]
	delete(c.obj, field)
	defer func() { c.obj[field] = orig }()
	return clearsErrorWithoutValidationFailure(root, field)
}

func clearsErrorWithoutValidationFailure(root any, field string) bool {
	b, err := json.Marshal(root)
	if err != nil {
		return false
	}
	var probe anthropicmessages.Request
	err = wire.Decode(b, &probe)
	if err == nil {
		return true
	}
	decodeErr, ok := errors.AsType[*wire.DecodeError](err)
	if !ok || decodeErr.Kind != wire.DecodeUnknownField {
		return false
	}
	quoted, ok := strings.CutPrefix(decodeErr.Message, "json: unknown field ")
	if !ok {
		return false
	}
	other, unquoteErr := strconv.Unquote(quoted)
	return unquoteErr == nil && other != field
}

func isSameUnknownField(root any, field string) bool {
	b, err := json.Marshal(root)
	if err != nil {
		return false
	}
	var probe anthropicmessages.Request
	err = wire.Decode(b, &probe)
	decodeErr, ok := errors.AsType[*wire.DecodeError](err)
	if !ok || decodeErr.Kind != wire.DecodeUnknownField {
		return false
	}
	quoted, ok := strings.CutPrefix(decodeErr.Message, "json: unknown field ")
	if !ok {
		return false
	}
	other, unquoteErr := strconv.Unquote(quoted)
	return unquoteErr == nil && other == field
}

// collectFieldCandidates returns every object holding field in deterministic
// breadth-first order, skipping free-form objects that carry caller vocabulary.
func collectFieldCandidates(value any, field string) []fieldCandidate {
	type node struct {
		path  string
		value any
	}
	var out []fieldCandidate
	level := []node{{"", value}}
	for len(level) > 0 {
		var next []node
		for _, n := range level {
			join := func(key string) string {
				if n.path == "" {
					return key
				}
				return n.path + "." + key
			}
			switch v := n.value.(type) {
			case map[string]any:
				if _, ok := v[field]; ok {
					out = append(out, fieldCandidate{path: join(field), obj: v})
				}
				for _, key := range slices.Sorted(maps.Keys(v)) {
					switch key {
					case "input", "input_schema", "metadata":
					default:
						next = append(next, node{join(key), v[key]})
					}
				}
			case []any:
				for i, child := range v {
					next = append(next, node{join(strconv.Itoa(i)), child})
				}
			}
		}
		level = next
	}
	return out
}
