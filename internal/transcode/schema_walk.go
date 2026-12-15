package transcode

import (
	"bytes"
	"encoding/json"
	"errors"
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
	location *schemaLocation
	parent   *schemaNode
	members  []schemaMember
}

// member resolves a member name to its LAST occurrence, matching the
// map-decode semantics every downstream consumer sees: with duplicate
// keys, the walkers reason about the member the upstream will read,
// never a shadowed earlier one.
func (n *schemaNode) member(name string) *schemaMember {
	for i := len(n.members) - 1; i >= 0; i-- {
		if n.members[i].name == name {
			return &n.members[i]
		}
	}
	return nil
}

// schemaDocument tracks every index allocation so the walk refuses an
// adversarial shape (a huge container of scalars) instead of amplifying a
// body-limit-sized document into unbounded memory.
type schemaDocument struct {
	raw    json.RawMessage
	nodes  []*schemaNode
	root   *schemaLocation
	allocs int
}

// alloc reports whether one more index allocation is within the bound.
func (d *schemaDocument) alloc() bool {
	if d.allocs >= maxSchemaIndexAllocs {
		return false
	}
	d.allocs++
	return true
}

// schemaLocation shares ancestors rather than copying a complete JSON
// Pointer into every node. The index and its construction therefore grow
// with the document's size, including deeply nested schemas. A diagnostic
// pointer is assembled only if a rewrite must be refused.
type schemaLocation struct {
	parent   *schemaLocation
	segment  string
	children map[string]*schemaLocation
	node     *schemaNode
}

// child returns the named child location, allocating it on first use. The
// allocation is charged to the document's index bound: a container whose
// members outnumber its schema nodes (e.g. "properties" over a huge object
// of scalars) must fail the walk with SchemaTooLargeError, not allocate
// without limit.
func (l *schemaLocation) child(d *schemaDocument, segment string) (*schemaLocation, error) {
	if l.children == nil {
		l.children = make(map[string]*schemaLocation)
	}
	if child := l.children[segment]; child != nil {
		return child, nil
	}
	if !d.alloc() {
		return nil, &SchemaTooLargeError{Limit: maxSchemaIndexAllocs}
	}
	child := &schemaLocation{parent: l, segment: segment}
	l.children[segment] = child
	return child, nil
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

// maxSchemaNodes bounds the index readSchemaDocument builds: the index
// grows with the document (a node per schema-shaped value, plus a location
// and a member entry per schema-bearing container member), so an
// unbounded walk would let a body-limit-sized schema amplify many-fold in
// RAM inside a limiter slot. The bound applies only to schemas that enter
// a walk at all (the enum/bounds rewrites fast-path on an "enum"/number
// substring): within a walk it refuses the rewrite (callers surface it as
// their local failure) instead of allocating without limit; legitimate
// tool schemas sit orders of magnitude below it, and a schema needing no
// rewrite never pays.
const maxSchemaNodes = 200000

// maxSchemaIndexAllocs bounds EVERY allocation the index performs —
// schemaLocation structs, their map entries, and schemaMember appends —
// not only schemaNode creation. A walk whose container members outnumber
// its nodes (e.g. a valid 32 MB object of empty members inside
// "properties", or an "allOf" array of scalars) would otherwise allocate
// gigabytes while len(d.nodes) stays at 1. The bound is generous relative
// to real schemas (each counts one) and proportional to the input size a
// body limit admits, so it only fires on adversarial shapes: each charged
// entry corresponds to at most a few bytes of input, so 800k entries
// implies roughly 3+ MB of schema text before the walk refuses.
const maxSchemaIndexAllocs = 4 * maxSchemaNodes

// SchemaTooLargeError means a schema walk exceeded its index bound. It
// is a client-shaped resource refusal (the document is simply too
// large to index), distinct from a proxy bug: native classification
// maps it to a local 400 naming the size limit, never a bare 500.
type SchemaTooLargeError struct {
	Limit int
}

func (e *SchemaTooLargeError) Error() string {
	return fmt.Sprintf("tool schema exceeds %d schema index entries", e.Limit)
}

// IsSchemaTooLarge reports whether err is a SchemaTooLargeError.
func IsSchemaTooLarge(err error) (*SchemaTooLargeError, bool) {
	if tooLarge, ok := errors.AsType[*SchemaTooLargeError](err); ok {
		return tooLarge, true
	}
	return nil, false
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
		if len(d.nodes) >= maxSchemaNodes {
			return nil, &SchemaTooLargeError{Limit: maxSchemaNodes}
		}
		if !d.alloc() {
			return nil, &SchemaTooLargeError{Limit: maxSchemaIndexAllocs}
		}
		node = &schemaNode{location: location}
		d.nodes = append(d.nodes, node)
		if location != nil {
			location.node = node
		}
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
				childLocation, err = location.child(d, name)
				if err != nil {
					return nil, err
				}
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
				if !d.alloc() {
					return nil, &SchemaTooLargeError{Limit: maxSchemaIndexAllocs}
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
				var err error
				childLocation, err = location.child(d, strconv.Itoa(i))
				if err != nil {
					return nil, err
				}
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

// apply splices edits into the raw document in span order. Producers
// emit disjoint spans by construction; an overlapping or out-of-bounds
// span is skipped rather than spliced, so a future producer change
// degrades to an unrewritten span instead of a slice panic.
func (d *schemaDocument) apply(edits []schemaEdit) json.RawMessage {
	if len(edits) == 0 {
		return d.raw
	}
	slices.SortFunc(edits, func(a, b schemaEdit) int {
		if a.span.start != b.span.start {
			return a.span.start - b.span.start
		}
		return a.span.end - b.span.end
	})
	var out bytes.Buffer
	previous := 0
	for _, edit := range edits {
		if edit.span.start < previous || edit.span.end < edit.span.start || edit.span.end > len(d.raw) {
			continue
		}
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
