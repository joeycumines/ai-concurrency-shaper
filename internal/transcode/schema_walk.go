package transcode

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
)

type schemaContext uint8

const (
	schemaData schemaContext = iota
	schemaValue
	schemaNames
	schemaList
	schemaValueOrList
)

type schemaMember struct {
	name     string
	start    int
	value    jsonSpan
	children []*schemaNode
}

type schemaNode struct {
	location       *schemaLocation
	parent         *schemaNode
	members        []schemaMember
	nestedResource bool
}

func (n *schemaNode) member(name string) *schemaMember {
	for i := range n.members {
		if n.members[i].name == name {
			return &n.members[i]
		}
	}
	return nil
}

type schemaDocument struct {
	raw   json.RawMessage
	nodes []*schemaNode
	root  *schemaLocation
}

// Locations share their ancestors rather than copying a complete JSON Pointer
// into every node. The index and its construction therefore grow with the
// document's size, including deeply nested schemas. A diagnostic pointer is
// assembled only if a rewrite must be refused.
type schemaLocation struct {
	parent   *schemaLocation
	segment  string
	children map[string]*schemaLocation
	node     *schemaNode
}

func (l *schemaLocation) child(segment string) *schemaLocation {
	if l.children == nil {
		l.children = make(map[string]*schemaLocation)
	}
	if child := l.children[segment]; child != nil {
		return child
	}
	child := &schemaLocation{parent: l, segment: segment}
	l.children[segment] = child
	return child
}

func (l *schemaLocation) pointer() string {
	var segments []string
	for l.parent != nil {
		segments = append(segments, schemaPointerSegment(l.segment))
		l = l.parent
	}
	slices.Reverse(segments)
	if len(segments) == 0 {
		return "#"
	}
	return "#/" + strings.Join(segments, "/")
}

// Schema-bearing locations are explicit. An unknown extension is annotation
// data, not a new place to interpret or rewrite JSON Schema keywords.
func schemaMemberContext(name string) schemaContext {
	switch name {
	case "properties", "patternProperties", "$defs", "definitions", "dependentSchemas", "dependencies":
		return schemaNames
	case "allOf", "anyOf", "oneOf", "prefixItems":
		return schemaList
	case "items":
		return schemaValueOrList
	case "additionalProperties", "additionalItems", "unevaluatedProperties", "unevaluatedItems", "propertyNames", "contains", "not", "if", "then", "else", "contentSchema":
		return schemaValue
	default:
		return schemaData
	}
}

func readSchemaDocument(raw json.RawMessage) (*schemaDocument, error) {
	document := &schemaDocument{raw: raw, root: &schemaLocation{}}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if _, err := document.readValue(decoder, schemaValue, document.root); err != nil {
		return nil, err
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, fmt.Errorf("tool schema has trailing data")
	}
	// Nodes are registered before their children. Parent links are complete
	// after the parse, so one pass propagates resource scopes without walking
	// every reference's complete chain of ancestors.
	for _, node := range document.nodes {
		if node.parent != nil {
			node.nestedResource = node.parent.nestedResource || node.member("$id") != nil || node.member("id") != nil
		}
	}
	return document, nil
}

func (d *schemaDocument) valueStart(offset int64) int {
	i := int(offset)
	for i < len(d.raw) {
		switch d.raw[i] {
		case ' ', '\t', '\r', '\n', ':', ',':
			i++
		default:
			return i
		}
	}
	return i
}

func schemaPointerSegment(name string) string {
	return strings.ReplaceAll(strings.ReplaceAll(name, "~", "~0"), "/", "~1")
}

func (d *schemaDocument) readValue(decoder *json.Decoder, context schemaContext, location *schemaLocation) ([]*schemaNode, error) {
	if context == schemaData {
		var raw json.RawMessage
		return nil, decoder.Decode(&raw)
	}
	token, err := decoder.Token()
	if err != nil {
		return nil, err
	}
	isSchema := context == schemaValue || context == schemaValueOrList
	var node *schemaNode
	if isSchema && (token == json.Delim('{') || token == true || token == false) {
		node = &schemaNode{location: location}
		d.nodes = append(d.nodes, node)
		location.node = node
	}
	var children []*schemaNode
	switch token {
	case json.Delim('{'):
		for decoder.More() {
			start := d.valueStart(decoder.InputOffset())
			key, err := decoder.Token()
			if err != nil {
				return nil, err
			}
			name, ok := key.(string)
			if !ok {
				return nil, fmt.Errorf("tool schema object key is not a string")
			}
			value := jsonSpan{start: d.valueStart(decoder.InputOffset())}
			childContext := schemaData
			if node != nil {
				childContext = schemaMemberContext(name)
			} else if context == schemaNames {
				childContext = schemaValue
			}
			var childLocation *schemaLocation
			if childContext != schemaData {
				childLocation = location.child(name)
			}
			nested, err := d.readValue(decoder, childContext, childLocation)
			if err != nil {
				return nil, err
			}
			value.end = int(decoder.InputOffset())
			if node != nil {
				for _, child := range nested {
					child.parent = node
				}
				node.members = append(node.members, schemaMember{name: name, start: start, value: value, children: nested})
			} else {
				children = append(children, nested...)
			}
		}
		if _, err := decoder.Token(); err != nil {
			return nil, err
		}
	case json.Delim('['):
		childContext := schemaData
		if context == schemaList || context == schemaValueOrList {
			childContext = schemaValue
		}
		for i := 0; decoder.More(); i++ {
			var childLocation *schemaLocation
			if childContext != schemaData {
				childLocation = location.child(strconv.Itoa(i))
			}
			nested, err := d.readValue(decoder, childContext, childLocation)
			if err != nil {
				return nil, err
			}
			children = append(children, nested...)
		}
		if _, err := decoder.Token(); err != nil {
			return nil, err
		}
	}
	if node != nil {
		return []*schemaNode{node}, nil
	}
	return children, nil
}

type schemaEdit struct {
	span  jsonSpan
	value []byte
}

func (d *schemaDocument) apply(edits []schemaEdit) json.RawMessage {
	if len(edits) == 0 {
		return d.raw
	}
	slices.SortFunc(edits, func(a, b schemaEdit) int { return a.span.start - b.span.start })
	var out bytes.Buffer
	previous := 0
	for _, edit := range edits {
		out.Write(d.raw[previous:edit.span.start])
		out.Write(edit.value)
		previous = edit.span.end
	}
	out.Write(d.raw[previous:])
	return out.Bytes()
}

func (n *schemaNode) removeMembers(remove func(schemaMember) bool) []schemaEdit {
	var edits []schemaEdit
	for i := 0; i < len(n.members); {
		if !remove(n.members[i]) {
			i++
			continue
		}
		first := i
		for i < len(n.members) && remove(n.members[i]) {
			i++
		}
		span := jsonSpan{start: n.members[first].start, end: n.members[i-1].value.end}
		if i < len(n.members) {
			span.end = n.members[i].start
		} else if first > 0 {
			span.start = n.members[first-1].value.end
		}
		edits = append(edits, schemaEdit{span: span})
	}
	return edits
}
