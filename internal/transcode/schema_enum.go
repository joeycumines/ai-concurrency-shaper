package transcode

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
)

const (
	maxEnumValues        = 250
	maxEnumCombinedChars = 15000
)

// utf16CodeUnits counts s in UTF-16 code units — the length unit of the
// JavaScript-descended validators that enforce the enum size limits, and
// never less than the rune count. Counting in runes let astral-heavy
// enums (each emoji is one rune but two code units) slip under the
// combined limit while a code-unit-counting upstream rejected them;
// code units agree with runes everywhere below the astral plane, so the
// conservative unit changes nothing for BMP text.
func utf16CodeUnits(s string) int {
	n := 0
	for _, r := range s {
		n++
		if r > 0xFFFF {
			n++
		}
	}
	return n
}

// UnsafeEnumTruncationError means a requested enum rewrite cannot be shown to
// narrow the complete schema. Path is a JSON Pointer within the tool schema.
type UnsafeEnumTruncationError struct {
	Path   string
	Reason string
}

func (e *UnsafeEnumTruncationError) Error() string {
	return fmt.Sprintf("tool schema %s: %s cannot safely narrow this schema: %s", e.Path, FeatureToolSchemaEnumSize, e.Reason)
}

// truncateToolSchemaEnum applies the oversized-enum gate for one
// transcoded tool schema on an OpenAI-dialect target (the Chat and
// Responses renderers are its callers): with largeToolEnums granted the
// schema forwards unchanged; otherwise a denying policy refuses before
// any narrowing proof runs (naming the denial), an approved truncation
// is recorded once at path, and the rewritten schema plus a changed flag
// come back. The caller aggregates the loss across tools (first path
// wins), mirroring the Chat renderer's single-entry report.
func truncateToolSchemaEnum(parameters json.RawMessage, largeToolEnums bool, policy LossPolicy, report *ConversionReport, path string, noted *bool) (json.RawMessage, bool, error) {
	if largeToolEnums || len(parameters) == 0 {
		return parameters, false, nil
	}
	if !policy.Allows(FeatureToolSchemaEnumSize) && enumOversized(parameters) {
		if report != nil {
			if err := report.Lose(policy, FeatureToolSchemaEnumSize, path, toolSchemaEnumTruncateDetail); err != nil {
				return parameters, false, err
			}
		} else if err := policy.refusal(FeatureToolSchemaEnumSize, path); err != nil {
			return parameters, false, err
		}
		return parameters, false, nil
	}
	rewritten, changed, err := truncateOversizedEnums(parameters)
	if err != nil || !changed {
		return parameters, changed, err
	}
	if !*noted {
		*noted = true
		if report != nil {
			if err := report.Lose(policy, FeatureToolSchemaEnumSize, path, toolSchemaEnumTruncateDetail); err != nil {
				return parameters, false, err
			}
		}
	}
	return rewritten, true, nil
}

// truncateOversizedEnums preserves the longest enum prefix satisfying the
// conditional size rule: only a count over 250 AND string length over 15000
// is oversized. The complete schema must remain a narrowing; a refusal
// returns the original bytes, with no partial rewrite.
func truncateOversizedEnums(raw json.RawMessage) (json.RawMessage, bool, error) {
	if len(raw) == 0 || (!bytes.Contains(raw, []byte(`"enum"`)) && !bytes.Contains(raw, []byte(`\u`))) {
		return raw, false, nil
	}
	document, err := readSchemaDocument(raw)
	if err != nil {
		return raw, false, err
	}
	var edits []schemaEdit
	var changedNodes []*schemaNode
	for _, node := range document.nodes {
		if member := node.member("enum"); member != nil {
			value := raw[member.value.start:member.value.end]
			if prefix, changed := enumPrefix(value); changed {
				edits = append(edits, schemaEdit{span: member.value, value: prefix})
				changedNodes = append(changedNodes, node)
			}
		}
	}
	if len(edits) == 0 {
		return raw, false, nil
	}
	if err := document.requireNarrowing(changedNodes); err != nil {
		return raw, false, err
	}
	return document.apply(edits), true, nil
}

// enumPrefix reads raw elements so numeric overflow cannot disable counting
// and retained values preserve their original spelling and separators.
func enumPrefix(raw json.RawMessage) (json.RawMessage, bool) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	token, err := decoder.Token()
	if err != nil || token != json.Delim('[') {
		return raw, false
	}
	count, combined, cut := 0, 0, 0
	for decoder.More() {
		var element json.RawMessage
		if err := decoder.Decode(&element); err != nil {
			return raw, false
		}
		count++
		var value string
		if json.Unmarshal(element, &value) == nil {
			combined += utf16CodeUnits(value)
		}
		if count > maxEnumValues && combined > maxEnumCombinedChars {
			out := append([]byte{}, raw[:cut]...)
			return append(out, ']'), true
		}
		cut = int(decoder.InputOffset())
	}
	return raw, false
}

type schemaUse uint8

const (
	schemaPositive schemaUse = 1 << iota
	schemaNegative
	schemaUncertain
)

type schemaUseEdge struct {
	target *schemaNode
	use    schemaUse
}

func (d *schemaDocument) requireNarrowing(changed []*schemaNode) error {
	return d.requirePositiveNodes(changed, "enum", func(path, reason string) error {
		return &UnsafeEnumTruncationError{Path: path, Reason: reason}
	})
}

func (d *schemaDocument) requirePositiveNodes(changed []*schemaNode, keyword string, makeErr func(path, reason string) error) error {
	edges := make(map[*schemaNode][]schemaUseEdge, len(d.nodes))
	boundaries := make(map[*schemaNode]string)
	anchors := make(map[string][]*schemaNode)
	// Plain-name fragments declared by a legacy-dialect resource's own
	// id/$id ("#E") resolve to that resource under its dialect. They are
	// registered only when the resource's dialect is legacy, so an
	// undeclared or modern schema keeps the conservative unresolved
	// boundary instead of binding through an ignored modern anchor.
	legacyFragments := make(map[string][]*schemaNode)
	// plainFragmentIDs records every plain-name fragment some node in
	// the main resource declares via id/$id, regardless of dialect; a
	// same-named modern anchor collides with it (see below).
	plainFragmentIDs := make(map[string]struct{})
	collisions := make(map[string][]*schemaNode)
	type proofScope struct {
		dialect        enumSchemaDialect
		nestedResource bool
	}
	scopes := make(map[*schemaNode]proofScope, len(d.nodes))
	// Nodes precede their children, so one pass establishes the dialect and
	// resource scope even for a reference that jumps straight to a descendant.
	for _, node := range d.nodes {
		resourceRoot := node.parent == nil || node.member("$id") != nil || node.member("id") != nil
		scope := proofScope{dialect: enumDialect2020}
		if node.parent != nil {
			scope = scopes[node.parent]
			scope.nestedResource = scope.nestedResource || resourceRoot
		}
		if declaration := node.member("$schema"); declaration != nil {
			dialect := parseEnumSchemaDialect(d.raw[declaration.value.start:declaration.value.end])
			if resourceRoot {
				scope.dialect = dialect
			} else if dialect != scope.dialect {
				// A declaration outside a resource root cannot switch the
				// anchor vocabulary of its containing resource.
				scope.dialect = enumDialectUnsupported
			}
		}
		scopes[node] = scope
		if scope.dialect == enumDialectUnsupported {
			boundaries[node] = "the declared JSON Schema dialect is outside the supported narrowing proof"
		}
		for _, keyword := range []string{"$id", "id"} {
			if ident := node.member(keyword); ident != nil {
				var name string
				if json.Unmarshal(d.raw[ident.value.start:ident.value.end], &name) == nil &&
					strings.HasPrefix(name, "#") && name != "#" {
					plainFragmentIDs[name[1:]] = struct{}{}
					if scope.dialect == enumDialectLegacy {
						legacyFragments[name[1:]] = append(legacyFragments[name[1:]], node)
					}
				}
			}
		}
		if scope.nestedResource {
			continue
		}
		var keywords []string
		switch scope.dialect {
		case enumDialect2019:
			keywords = []string{"$anchor"}
		case enumDialect2020:
			keywords = []string{"$anchor", "$dynamicAnchor"}
		}
		for _, keyword := range keywords {
			if anchor := node.member(keyword); anchor != nil {
				var name string
				if json.Unmarshal(d.raw[anchor.value.start:anchor.value.end], &name) == nil {
					anchors[name] = append(anchors[name], node)
				}
			}
		}
	}
	// A plain-name fragment declared by some node's id/$id in this
	// resource scope collides with any modern anchor of the same name:
	// a consumer reading the legacy fragment sees the id node, a modern
	// consumer sees the anchor node, and the proof cannot know which use
	// the schema carries. Refuse the rewrite rather than let the anchor
	// lend its positive use to the id node.
	for name, targets := range anchors {
		if _, declared := plainFragmentIDs[name]; declared && len(targets) > 0 {
			collisions[name] = targets
		}
	}
	for _, node := range d.nodes {
		for _, member := range node.members {
			use := schemaPositive
			switch member.name {
			case "$defs", "definitions":
				continue
			case "not":
				use = schemaNegative
			case "oneOf", "if":
				use = schemaUncertain
			case "contains":
				if node.member("maxContains") != nil {
					use = schemaUncertain
				}
			case "$dynamicRef", "$recursiveRef":
				boundaries[node] = member.name + " has dynamic reference semantics"
			case "$ref":
				var reference string
				if json.Unmarshal(d.raw[member.value.start:member.value.end], &reference) != nil {
					boundaries[node] = "$ref is not a string"
					continue
				}
				target := d.localReference(reference, anchors, legacyFragments, collisions)
				if target == nil || scopes[node].nestedResource {
					boundaries[node] = "$ref cannot be resolved within the schema's resource scope"
				} else {
					edges[node] = append(edges[node], schemaUseEdge{target: target, use: schemaPositive})
				}
			}
			for _, child := range member.children {
				edges[node] = append(edges[node], schemaUseEdge{target: child, use: use})
			}
		}
	}
	uses := make(map[*schemaNode]schemaUse, len(d.nodes))
	root := d.root.node
	uses[root] = schemaPositive
	queue := []*schemaNode{root}
	for len(queue) > 0 {
		node := queue[0]
		queue = queue[1:]
		if reason := boundaries[node]; reason != "" {
			return makeErr(node.location.pointer(), reason)
		}
		for _, edge := range edges[node] {
			use := uses[node]
			switch edge.use {
			case schemaNegative:
				use = (use&schemaPositive)<<1 | (use&schemaNegative)>>1 | use&schemaUncertain
			case schemaUncertain:
				use = schemaUncertain
			}
			if next := uses[edge.target] | use; next != uses[edge.target] {
				uses[edge.target] = next
				queue = append(queue, edge.target)
			}
		}
	}
	for _, node := range changed {
		if uses[node]&(schemaNegative|schemaUncertain) != 0 {
			return makeErr(node.location.pointer()+"/"+keyword, "the "+keyword+" is used by a negating or non-monotone constraint")
		}
	}
	return nil
}

func (d *schemaDocument) localReference(reference string, anchors map[string][]*schemaNode, legacyFragments map[string][]*schemaNode, collisions map[string][]*schemaNode) *schemaNode {
	if reference == "" {
		return d.root.node
	}
	if !strings.HasPrefix(reference, "#") {
		return nil
	}
	fragment, err := url.PathUnescape(reference[1:])
	if err != nil {
		return nil
	}
	if fragment == "" {
		return d.root.node
	}
	if fragment[0] != '/' {
		if targets := legacyFragments[fragment]; len(targets) == 1 {
			return targets[0]
		}
		if _, collided := collisions[fragment]; collided {
			return nil
		}
		if targets := anchors[fragment]; len(targets) == 1 {
			return targets[0]
		}
		return nil
	}
	for i := 0; i < len(fragment); i++ {
		if fragment[i] == '~' {
			if i+1 == len(fragment) || (fragment[i+1] != '0' && fragment[i+1] != '1') {
				return nil
			}
			i++
		}
	}
	location := d.root
	for segment := range strings.SplitSeq(fragment[1:], "/") {
		segment = strings.ReplaceAll(strings.ReplaceAll(segment, "~1", "/"), "~0", "~")
		location = location.children[segment]
		if location == nil {
			return nil
		}
	}
	return location.node
}

type enumSchemaDialect uint8

const (
	enumDialectUnsupported enumSchemaDialect = iota
	enumDialectLegacy
	enumDialect2019
	enumDialect2020
)

// Without a declaration the proof uses the standard schema applicators from
// draft 2020-12, plus the known monotone legacy tuple/dependency locations.
// Earlier supported drafts only ignore some of these locations, which cannot
// introduce an untracked negative use. Identifier keywords differ: legacy
// id/$id named fragments are not resolved by this proof and must never bind to
// an ignored modern anchor. Draft 3 and custom dialects require refusal.
func parseEnumSchemaDialect(raw json.RawMessage) enumSchemaDialect {
	var dialect string
	if json.Unmarshal(raw, &dialect) != nil {
		return enumDialectUnsupported
	}
	dialect = strings.TrimSuffix(dialect, "#")
	switch {
	case strings.HasPrefix(dialect, "https://"):
		dialect = strings.TrimPrefix(dialect, "https://")
	case strings.HasPrefix(dialect, "http://"):
		dialect = strings.TrimPrefix(dialect, "http://")
	default:
		return enumDialectUnsupported
	}
	switch dialect {
	case "json-schema.org/draft-04/schema", "json-schema.org/draft-06/schema", "json-schema.org/draft-07/schema":
		return enumDialectLegacy
	case "json-schema.org/draft/2019-09/schema":
		return enumDialect2019
	case "json-schema.org/draft/2020-12/schema":
		return enumDialect2020
	default:
		return enumDialectUnsupported
	}
}
