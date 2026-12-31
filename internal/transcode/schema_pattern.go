package transcode

import (
	"bytes"
	"encoding/json"
	"fmt"
)

// UnsafePatternRemovalError means a requested pattern rewrite cannot be shown
// to widen only positive schema positions. Path is a JSON Pointer within the
// tool schema.
type UnsafePatternRemovalError struct {
	Path   string
	Reason string
}

func (e *UnsafePatternRemovalError) Error() string {
	return fmt.Sprintf("tool schema %s: %s cannot safely remove this pattern: %s", e.Path, FeatureToolSchemaPattern, e.Reason)
}

// stripToolSchemaPatterns applies the schema_patterns capability gate for one
// transcoded Chat tool schema. When schemaPatterns is true the schema forwards
// byte-exact. When withdrawn, string-valued pattern keywords in positive
// schema positions are removed byte-exact under FeatureToolSchemaPattern; a
// denying policy refuses before the positivity proof runs, and a pattern used
// in a negative or uncertain position is refused rather than silently
// inverted. The caller aggregates the loss across tools (first path wins).
func stripToolSchemaPatterns(
	parameters json.RawMessage,
	schemaPatterns bool,
	policy LossPolicy,
	report *ConversionReport,
	path string,
	noted *bool,
) (json.RawMessage, bool, error) {
	if schemaPatterns || len(parameters) == 0 {
		return parameters, false, nil
	}
	if !bytes.Contains(parameters, []byte(`"pattern"`)) && !bytes.Contains(parameters, []byte(`\u`)) {
		return parameters, false, nil
	}
	document, err := readSchemaDocument(parameters)
	if err != nil {
		return parameters, false, err
	}
	var edits []schemaEdit
	var changedNodes []*schemaNode
	for _, node := range document.nodes {
		nodeChanged := false
		removed := node.removeMembers(func(member schemaMember) bool {
			if member.name != "pattern" {
				return false
			}
			value := parameters[member.value.start:member.value.end]
			// json.Unmarshal("null", &string) succeeds and yields "", so a
			// null-valued keyword would pass a plain string decode: reject
			// it explicitly like every other non-string value, keeping the
			// "string-valued pattern keywords are removed" contract exact.
			if bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
				return false
			}
			var s string
			if json.Unmarshal(value, &s) != nil {
				return false
			}
			nodeChanged = true
			return true
		})
		if nodeChanged {
			edits = append(edits, removed...)
			changedNodes = append(changedNodes, node)
		}
	}
	if len(edits) == 0 {
		return parameters, false, nil
	}
	const detail = toolSchemaPatternRemoveDetail
	if !policy.Allows(FeatureToolSchemaPattern) {
		if report != nil {
			if err := report.Lose(policy, FeatureToolSchemaPattern, path, detail); err != nil {
				return parameters, false, err
			}
		} else if err := policy.refusal(FeatureToolSchemaPattern, path); err != nil {
			return parameters, false, err
		}
		return parameters, false, nil
	}
	if err := document.requirePositiveNodes(changedNodes, "pattern", func(ptr, reason string) error {
		return &UnsafePatternRemovalError{Path: ptr, Reason: reason}
	}); err != nil {
		return parameters, false, err
	}
	if !*noted {
		*noted = true
		if report != nil {
			if err := report.Lose(policy, FeatureToolSchemaPattern, path, detail); err != nil {
				return parameters, false, err
			}
		}
	}
	return document.apply(edits), true, nil
}
