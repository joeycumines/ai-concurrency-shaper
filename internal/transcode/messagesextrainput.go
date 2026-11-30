package transcode

import (
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode/wire"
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

// fieldPath returns the dotted path of the shallowest object that holds the
// field. Free-form objects are the model's or the tool author's vocabulary, so
// a key in them is not a request field.
func fieldPath(value any, field string) string {
	type node struct {
		path  string
		value any
	}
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
					return join(field)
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
	return ""
}
