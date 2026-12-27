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
// the field, and where the field asked the server for a safety check (a
// classifier request) it falls back to its own. Accepting and dropping such a
// field would silently disable the check, and any other wording strands the
// session.
type messagesExtraInputError struct {
	path  string
	cause error
}

func (e *messagesExtraInputError) Error() string {
	return e.path + ": Extra inputs are not permitted"
}

func (e *messagesExtraInputError) Unwrap() error { return e.cause }

// messagesFieldRefusal refuses a request field the target cannot serve in the
// client's own recovery wording: Claude Code falls back to its local behaviour
// (and stops sending the field) only when the refusal message starts with the
// field's path - see messagesExtraInputError - while the generic
// unsupported-feature rendering is prefixed by the handler, which defeats that
// match and strands the session. The cause stays reachable through Unwrap for
// classification.
type messagesFieldRefusal struct {
	path    string
	message string
	cause   error
}

func (e *messagesFieldRefusal) Error() string {
	return e.path + ": " + e.message
}

func (e *messagesFieldRefusal) Unwrap() error { return e.cause }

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

type fieldCandidate struct {
	path string
	obj  map[string]any
}

// fieldPath returns the dotted path of an object where field is actually
// rejected by the strict Messages decoder. When the same key name also appears
// validly elsewhere in the request (for example cache_control on a system
// block vs. on a thinking block), each kind of occurrence is checked against
// wire.Decode so a valid field is never blamed.
func fieldPath(value any, field string) string {
	groups := groupFieldCandidates(field, collectFieldCandidates(value, field))
	switch {
	case len(groups) == 0 || len(groups) > maxFieldGroups:
		return ""
	case len(groups) == 1:
		return groups[0].path
	}
	// First pass: removing a genuinely unknown field clears the error without
	// introducing a validation error on a valid sibling.
	for _, g := range groups {
		g.remove()
		cleared := clearsErrorWithoutValidationFailure(value, field)
		g.restore()
		if cleared {
			return g.path
		}
	}
	// Second pass: several groups are unknown. Peel them off from the back
	// while the error persists, leaving valid required fields untouched.
	for _, g := range slices.Backward(groups) {
		g.remove()
		if isSameUnknownField(value, field) {
			continue
		}
		if clearsErrorWithoutValidationFailure(value, field) {
			return g.path
		}
		g.restore()
	}
	return ""
}

// maxFieldGroups bounds the decodes of one search.
const maxFieldGroups = 8

// fieldGroup is the occurrences of a field that the contract treats alike:
// objects of one type at one position, whatever their array indexes. A field
// repeated on every block or tool is therefore one group.
type fieldGroup struct {
	path    string // of the first occurrence
	field   string
	objects []map[string]any
	values  []any
}

func groupFieldCandidates(field string, candidates []fieldCandidate) []*fieldGroup {
	type key struct {
		shape string
		typ   any
	}
	var groups []*fieldGroup
	byKey := map[key]*fieldGroup{}
	for _, c := range candidates {
		segments := strings.Split(c.path, ".")
		for i, segment := range segments {
			if _, err := strconv.Atoi(segment); err == nil {
				segments[i] = "*"
			}
		}
		typ, _ := c.obj["type"].(string)
		k := key{strings.Join(segments, "."), typ}
		g := byKey[k]
		if g == nil {
			g = &fieldGroup{path: c.path, field: field}
			byKey[k] = g
			groups = append(groups, g)
		}
		g.objects = append(g.objects, c.obj)
	}
	return groups
}

func (g *fieldGroup) remove() {
	g.values = make([]any, len(g.objects))
	for i, object := range g.objects {
		g.values[i] = object[g.field]
		delete(object, g.field)
	}
}

func (g *fieldGroup) restore() {
	for i, object := range g.objects {
		object[g.field] = g.values[i]
	}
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
