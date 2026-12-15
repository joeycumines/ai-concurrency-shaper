package transcode

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"math/big"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// OpenAI strict-mode scale limits (Structured Outputs documentation):
// at most 5000 object properties and 1000 enum values in a schema, at
// most 10 levels of nesting, at most 120000 characters across property
// names, definition names, enum values and const values, and — for a
// single string enum with more than 250 values — at most 15000 combined
// characters. Nesting depth is measured over the schema document's
// structure; a $ref is a leaf and its target is measured at its
// declaration site, because recursive schemas cannot be measured by
// reference expansion.
const (
	openAIStrictMaxProperties  = 5000
	openAIStrictMaxEnumValues  = 1000
	openAIStrictMaxDepth       = 10
	openAIStrictMaxChars       = 120000
	openAIStrictMaxEnumChars   = 15000
	openAIStrictEnumCountLimit = 250
)

// utf16CodeUnits counts s in UTF-16 code units — the length unit of the
// JavaScript-descended validators that enforce the strict-mode limits, and
// never less than the rune count. Counting in runes let astral-heavy
// strings (each emoji is one rune but two code units) slip under a
// code-unit-counting limit; code units agree with runes everywhere below
// the astral plane, so the conservative unit changes nothing for BMP text.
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

// longEnumVals builds n string enum literals of contentLen characters each
// (plus quotes), the shape that trips BOTH arms of the strict-mode enum
// limits.
func longEnumVals(n, contentLen int) []string {
	vals := make([]string, n)
	for i := range vals {
		s := strconv.Itoa(i)
		if len(s) < contentLen {
			s += strings.Repeat("x", contentLen-len(s))
		}
		vals[i] = `"` + s + `"`
	}
	return vals
}

// resolveOpenAIStructuredOutputStrict determines the wire strict boolean for an
// OpenAI structured-output target (Chat Completions response_format or
// Responses text.format).
//
//   - An upstream configured to support extended schemas receives the source
//     strictness unchanged. Its schema support is independent of permission to
//     lose enforcement, so OpenAI's subset does not cause a loss or refusal.
//   - An explicit OpenAI strictness (StrictExplicit, from a Responses client)
//     is forwarded verbatim (the client's declared intent); when its schema
//     is outside the strict subset that forwarding is noted observably so
//     the likely upstream rejection is attributable. A best-effort request
//     (!Strict) is forwarded verbatim.
//   - A dialect-enforced schema from a non-OpenAI client (Messages, Gemini,
//     Interactions: Strict && !StrictExplicit) emits strict:true when the
//     schema satisfies OpenAI's strict JSON Schema subset. Outside the
//     subset it forwards strict:true verbatim with the schema bytes
//     untouched — enforcement is the client's declared intent in its own
//     dialect, and neither silently weakening it to strict:false nor
//     refusing the exchange locally is the proxy's call: the upstream
//     owns the verdict on its own schema support. The likely-rejection
//     risk is noted observably (a Note, never a policy-gated loss), so
//     the decision stays attributable in the per-request log.
func resolveOpenAIStructuredOutputStrict(
	output *CanonicalStructuredOutput,
	extendedSchema bool,
	policy LossPolicy,
	report *ConversionReport,
) (bool, error) {
	if !output.Strict || extendedSchema {
		return output.Strict, nil
	}
	if output.StrictExplicit {
		if compatible, reason := openAIStrictSchemaCompatible(output.Schema); !compatible {
			if err := report.Note(
				FeatureStructuredOutputStrictness,
				"structured_output.strict",
				fmt.Sprintf("explicit strict:true forwarded verbatim; schema is outside OpenAI strict mode (%s) and the upstream may reject it", reason),
			); err != nil {
				return false, err
			}
		}
		return true, nil
	}
	compatible, reason := openAIStrictSchemaCompatible(output.Schema)
	if compatible {
		return true, nil
	}
	if err := report.Note(
		FeatureStructuredOutputStrictness,
		"structured_output.strict",
		fmt.Sprintf("dialect-enforced strict:true forwarded verbatim; schema is outside OpenAI strict mode (%s) and the upstream may reject it", reason),
	); err != nil {
		return false, err
	}
	return true, nil
}

// openAIStrictAllowedKeywords is the subset of JSON Schema keywords
// OpenAI's strict:true structured-output validator accepts on base
// models: the structural keywords plus the documented string
// (minLength, maxLength, pattern, a supported format), number (bounds,
// multipleOf) and array (minItems, maxItems) restrictions. Keywords outside
// this set (such as oneOf, allOf, not, patternProperties, default) cause
// strict-mode rejection upstream, so schemas carrying them forward
// verbatim with a Note (the resolver never downgrades or refuses).
var openAIStrictAllowedKeywords = map[string]struct{}{
	"type":                 {},
	"properties":           {},
	"required":             {},
	"additionalProperties": {},
	"items":                {},
	"anyOf":                {},
	"enum":                 {},
	"const":                {},
	"$defs":                {},
	"definitions":          {},
	"$ref":                 {},
	"title":                {},
	"description":          {},
	"$schema":              {},
	"$id":                  {},
	"$comment":             {},
	"minLength":            {},
	"maxLength":            {},
	"pattern":              {},
	"format":               {},
	"minimum":              {},
	"maximum":              {},
	"exclusiveMinimum":     {},
	"exclusiveMaximum":     {},
	"multipleOf":           {},
	"minItems":             {},
	"maxItems":             {},
}

// openAIStrictFormats is the set of string format values OpenAI accepts
// under strict:true.
var openAIStrictFormats = map[string]struct{}{
	"date-time": {},
	"time":      {},
	"date":      {},
	"duration":  {},
	"email":     {},
	"hostname":  {},
	"ipv4":      {},
	"ipv6":      {},
	"uuid":      {},
}

var openAIStrictValidTypes = map[string]struct{}{
	"object":  {},
	"array":   {},
	"string":  {},
	"number":  {},
	"integer": {},
	"boolean": {},
	"null":    {},
}

// openAIStrictState carries the schema-wide budgets and the root
// definition names $ref targets resolve against.
type openAIStrictState struct {
	defNames   map[string]map[string]struct{}
	properties int
	enumValues int
	chars      int
}

func (s *openAIStrictState) chargeChars(n int) bool {
	s.chars += n
	return s.chars <= openAIStrictMaxChars
}

// openAIStrictSchemaCompatible reports whether schema conforms to OpenAI's
// strict:true JSON Schema subset. When it returns false, reason describes the
// first incompatibility found. The checks mirror the documented subset and
// the server's structural invariants: a plain-object root that is not
// anyOf, a type (or $ref/anyOf) on every node, properties+required on
// every object, items on every array, resolvable root-level $refs, and
// the documented scale limits.
func openAIStrictSchemaCompatible(raw json.RawMessage) (bool, string) {
	if len(raw) == 0 {
		return false, "schema is empty"
	}
	// Numbers decode as json.Number lexemes, never float64: the checker
	// judges the schema the upstream parses, and a float64 decode rejects
	// any out-of-range lexeme (1e400) outright while silently rounding
	// near-integers (1.0000000000000001) into false integer matches.
	var root map[string]any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&root); err != nil || root == nil {
		return false, "schema is not a JSON object"
	}
	rootType, ok := root["type"].(string)
	if !ok || rootType != "object" {
		return false, "root schema must have type \"object\""
	}
	if _, hasAnyOf := root["anyOf"]; hasAnyOf {
		return false, "root schema must not be anyOf"
	}
	state := &openAIStrictState{defNames: map[string]map[string]struct{}{}}
	for _, defsKey := range []string{"$defs", "definitions"} {
		names := map[string]struct{}{}
		if defsObj, ok := root[defsKey].(map[string]any); ok {
			for name := range defsObj {
				names[name] = struct{}{}
			}
		}
		state.defNames[defsKey] = names
	}
	return checkOpenAIStrictNode(root, 1, true, state)
}

func checkOpenAIStrictNode(node map[string]any, depth int, isRoot bool, state *openAIStrictState) (bool, string) {
	if depth > openAIStrictMaxDepth {
		return false, fmt.Sprintf("schema nesting exceeds %d levels", openAIStrictMaxDepth)
	}
	if refVal, hasRef := node["$ref"]; hasRef {
		ref, ok := refVal.(string)
		if !ok || !openAIStrictRefResolves(ref, state) {
			return false, "$ref must resolve to a top-level definition"
		}
		if len(node) > 1 {
			return false, "$ref cannot have sibling keywords"
		}
		return true, ""
	}

	for _, key := range slices.Sorted(maps.Keys(node)) {
		if _, ok := openAIStrictAllowedKeywords[key]; !ok {
			return false, fmt.Sprintf("unsupported keyword %q", key)
		}
	}

	for _, defsKey := range []string{"$defs", "definitions"} {
		if _, hasDefs := node[defsKey]; hasDefs && !isRoot {
			return false, fmt.Sprintf("%s must be declared at the root schema", defsKey)
		}
	}

	typeVal, hasType := node["type"]
	if hasType {
		if ok, reason := checkOpenAIStrictType(typeVal); !ok {
			return false, reason
		}
	}
	_, hasAnyOf := node["anyOf"]
	if !hasType && !hasAnyOf {
		return false, "schema must have a 'type' key"
	}
	if hasType && hasAnyOf {
		return false, "anyOf cannot be combined with type"
	}
	if hasAnyOf {
		if _, hasEnum := node["enum"]; hasEnum {
			return false, "enum cannot be combined with anyOf"
		}
		if _, hasConst := node["const"]; hasConst {
			return false, "const cannot be combined with anyOf"
		}
	}
	types := strictTypeSet(typeVal)

	if ok, reason := checkOpenAIStrictKeywordShapes(node, types); !ok {
		return false, reason
	}

	if types["object"] {
		if ok, reason := checkOpenAIStrictObject(node, depth, state); !ok {
			return false, reason
		}
	}

	if types["array"] {
		itemsVal, hasItems := node["items"]
		if !hasItems {
			return false, "array schema missing items"
		}
		itemsObj, ok := itemsVal.(map[string]any)
		if !ok || itemsObj == nil {
			return false, "items must be a single schema object"
		}
		if ok, reason := checkOpenAIStrictNode(itemsObj, depth+1, false, state); !ok {
			return false, reason
		}
	}

	if anyOfVal, hasAnyOf := node["anyOf"]; hasAnyOf {
		branches, ok := anyOfVal.([]any)
		if !ok || len(branches) == 0 {
			return false, "anyOf must be a non-empty array of schema objects"
		}
		for _, branch := range branches {
			branchObj, ok := branch.(map[string]any)
			if !ok || branchObj == nil {
				return false, "anyOf branch must be a schema object"
			}
			if ok, reason := checkOpenAIStrictNode(branchObj, depth+1, false, state); !ok {
				return false, reason
			}
		}
	}

	if enumVal, hasEnum := node["enum"]; hasEnum {
		values, ok := enumVal.([]any)
		if !ok || len(values) == 0 {
			return false, "enum must be a non-empty array"
		}
		state.enumValues += len(values)
		if state.enumValues > openAIStrictMaxEnumValues {
			return false, fmt.Sprintf("schema exceeds %d enum values", openAIStrictMaxEnumValues)
		}
		for _, v := range values {
			switch v.(type) {
			case nil, bool, string, json.Number:
			default:
				return false, "enum values must be scalars under strict mode"
			}
			if s, ok := v.(string); ok && (strings.Contains(s, "\"") || strings.Contains(s, "\n")) {
				return false, "enum string values must not contain quotes or newlines under strict mode"
			}
		}
		if len(types) > 0 {
			for _, v := range values {
				if !strictValueMatchesType(v, types) {
					return false, "enum value does not match the declared type"
				}
			}
		}
		combined := 0
		for _, v := range values {
			if s, ok := v.(string); ok {
				combined += utf16CodeUnits(s)
				if !state.chargeChars(utf16CodeUnits(s)) {
					return false, fmt.Sprintf("schema string content exceeds %d characters", openAIStrictMaxChars)
				}
			}
		}
		if len(values) > openAIStrictEnumCountLimit && combined > openAIStrictMaxEnumChars {
			return false, "enum with more than 250 values exceeds the maximum combined enum string length of 15000 characters"
		}
	}

	if constVal, hasConst := node["const"]; hasConst {
		switch constVal.(type) {
		case nil, bool, string, json.Number:
		default:
			return false, "const value must be a scalar under strict mode"
		}
		if s, ok := constVal.(string); ok && (strings.Contains(s, "\"") || strings.Contains(s, "\n")) {
			return false, "const string value must not contain quotes or newlines under strict mode"
		}
		if len(types) > 0 && !strictValueMatchesType(constVal, types) {
			return false, "const value does not match the declared type"
		}
		if s, ok := constVal.(string); ok && !state.chargeChars(utf16CodeUnits(s)) {
			return false, fmt.Sprintf("schema string content exceeds %d characters", openAIStrictMaxChars)
		}
	}

	for _, defsKey := range []string{"$defs", "definitions"} {
		defsVal, hasDefs := node[defsKey]
		if !hasDefs {
			continue
		}
		defsObj, ok := defsVal.(map[string]any)
		if !ok || defsObj == nil {
			return false, fmt.Sprintf("%s must be an object", defsKey)
		}
		for _, name := range slices.Sorted(maps.Keys(defsObj)) {
			if strings.Contains(name, "\"") || strings.Contains(name, "\n") {
				return false, "definition names must not contain quotes or newlines under strict mode"
			}
			if !state.chargeChars(utf16CodeUnits(name)) {
				return false, fmt.Sprintf("schema string content exceeds %d characters", openAIStrictMaxChars)
			}
			defSchema, ok := defsObj[name].(map[string]any)
			if !ok || defSchema == nil {
				return false, fmt.Sprintf("%s.%s must be a schema object", defsKey, name)
			}
			if ok, reason := checkOpenAIStrictNode(defSchema, depth+1, false, state); !ok {
				return false, reason
			}
		}
	}

	return true, ""
}

// openAIStrictRefResolves reports whether ref is "#" (root recursion) or
// a single-segment pointer to a definition declared at the root.
func openAIStrictRefResolves(ref string, state *openAIStrictState) bool {
	if ref == "#" {
		return true
	}
	for _, defsKey := range []string{"$defs", "definitions"} {
		prefix := "#/" + defsKey + "/"
		if !strings.HasPrefix(ref, prefix) {
			continue
		}
		rest := ref[len(prefix):]
		// Percent-decode before the segment check (RFC 6901 §6): an
		// encoded slash is a separator after decoding, not part of one
		// name. The ~1 spelling still reaches a slash-bearing name below.
		unescaped, err := url.PathUnescape(rest)
		if err != nil {
			return false
		}
		if unescaped == "" || strings.Contains(unescaped, "/") {
			return false
		}
		name := strings.ReplaceAll(strings.ReplaceAll(unescaped, "~1", "/"), "~0", "~")
		_, ok := state.defNames[defsKey][name]
		return ok
	}
	return false
}

// strictTypeSet returns the declared type names of a node (empty when it
// has no type).
func strictTypeSet(typeVal any) map[string]bool {
	set := make(map[string]bool)
	switch t := typeVal.(type) {
	case string:
		set[t] = true
	case []any:
		for _, elem := range t {
			if s, ok := elem.(string); ok {
				set[s] = true
			}
		}
	}
	return set
}

// strictValueMatchesType reports whether a decoded JSON value belongs to
// one of the declared types (an integral number matches both integer and
// number; a fractional number matches only number).
func strictValueMatchesType(val any, types map[string]bool) bool {
	switch v := val.(type) {
	case nil:
		return types["null"]
	case bool:
		return types["boolean"]
	case string:
		return types["string"]
	case json.Number:
		if strictNumberIsIntegral(v) {
			return types["integer"] || types["number"]
		}
		return types["number"]
	case []any:
		return types["array"]
	case map[string]any:
		return types["object"]
	default:
		return false
	}
}

// strictNumberIsIntegral reports whether the JSON number lexeme denotes an
// integer exactly (no float64 rounding: 1.0000000000000001 is not one).
func strictNumberIsIntegral(n json.Number) bool {
	_, ok := strictNumberInt(n)
	return ok
}

// strictNumberInt returns the exact integer a lexeme denotes, or false when
// the lexeme is fractional. It never converts through float64, so values
// past int64 and past float64 range stay judgeable.
func strictNumberInt(n json.Number) (*big.Int, bool) {
	rat, ok := new(big.Rat).SetString(n.String())
	if !ok || !rat.IsInt() {
		return nil, false
	}
	return rat.Num(), true
}

// checkOpenAIStrictKeywordShapes enforces keyword/type pairing and value
// shapes for the type-specific restrictions: object keywords only on
// objects, items/minItems/maxItems only on arrays, minLength/maxLength and
// pattern/format only on strings (with a supported format value), and
// numeric bounds only on numbers/integers (as numbers).
func checkOpenAIStrictKeywordShapes(node map[string]any, types map[string]bool) (bool, string) {
	for _, key := range []string{"title", "description", "$schema", "$id", "$comment"} {
		if val, present := node[key]; present {
			if _, ok := val.(string); !ok {
				return false, fmt.Sprintf("%q must be a string", key)
			}
		}
	}
	for _, key := range []string{"properties", "required", "additionalProperties"} {
		if _, present := node[key]; present && !types["object"] {
			return false, fmt.Sprintf("%q requires type \"object\"", key)
		}
	}
	for _, key := range []string{"items", "minItems", "maxItems"} {
		if _, present := node[key]; present && !types["array"] {
			return false, fmt.Sprintf("%q requires type \"array\"", key)
		}
	}
	for _, key := range []string{"minLength", "maxLength", "pattern", "format"} {
		if _, present := node[key]; present && !types["string"] {
			return false, fmt.Sprintf("%q requires type \"string\"", key)
		}
	}
	for _, key := range []string{"minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum", "multipleOf"} {
		if val, present := node[key]; present {
			if !types["number"] && !types["integer"] {
				return false, fmt.Sprintf("%q requires type \"number\" or \"integer\"", key)
			}
			n, ok := val.(json.Number)
			if !ok {
				return false, fmt.Sprintf("%q must be a number", key)
			}
			if key == "multipleOf" {
				if multiple, ok := new(big.Rat).SetString(n.String()); !ok || multiple.Sign() <= 0 {
					return false, "\"multipleOf\" must be greater than zero"
				}
			}
		}
	}
	if val, present := node["pattern"]; present {
		pattern, ok := val.(string)
		if !ok {
			return false, "\"pattern\" must be a string"
		}
		if _, err := regexp.Compile(pattern); err != nil {
			return false, "\"pattern\" must be a valid regular expression"
		}
	}
	if val, present := node["format"]; present {
		format, ok := val.(string)
		if !ok {
			return false, "\"format\" must be a string"
		}
		if _, supported := openAIStrictFormats[format]; !supported {
			return false, fmt.Sprintf("unsupported format %q", format)
		}
	}
	for _, key := range []string{"minLength", "maxLength", "minItems", "maxItems"} {
		if val, present := node[key]; present {
			n, ok := val.(json.Number)
			if !ok {
				return false, fmt.Sprintf("%q must be a non-negative integer", key)
			}
			if value, integral := strictNumberInt(n); !integral || value.Sign() < 0 {
				return false, fmt.Sprintf("%q must be a non-negative integer", key)
			}
		}
	}
	return true, ""
}

func checkOpenAIStrictType(val any) (bool, string) {
	switch t := val.(type) {
	case string:
		if _, ok := openAIStrictValidTypes[t]; !ok {
			return false, fmt.Sprintf("unsupported type %q", t)
		}
		return true, ""
	case []any:
		if len(t) == 0 {
			return false, "type array must be non-empty"
		}
		nonNull := 0
		seen := make(map[string]struct{}, len(t))
		for _, elem := range t {
			s, ok := elem.(string)
			if !ok {
				return false, "type array elements must be strings"
			}
			if _, ok := openAIStrictValidTypes[s]; !ok {
				return false, fmt.Sprintf("unsupported type %q", s)
			}
			if _, dup := seen[s]; dup {
				return false, "type array must not contain duplicates"
			}
			seen[s] = struct{}{}
			if s != "null" {
				nonNull++
			}
		}
		// The documented union spelling is nullable: one concrete type
		// plus optional null. Multi-type unions are outside the subset,
		// and an all-null array names no value type at all.
		if nonNull != 1 {
			return false, "type array may include at most one non-null type"
		}
		return true, ""
	default:
		return false, "type must be a string or array of strings"
	}
}

func checkOpenAIStrictObject(node map[string]any, depth int, state *openAIStrictState) (bool, string) {
	addl, hasAddl := node["additionalProperties"]
	addlBool, ok := addl.(bool)
	if !hasAddl || !ok || addlBool {
		return false, "object schema must set additionalProperties: false"
	}

	propsVal, hasProps := node["properties"]
	if !hasProps {
		return false, "object schema missing properties"
	}
	props, ok := propsVal.(map[string]any)
	if !ok || props == nil {
		return false, "properties must be an object"
	}
	state.properties += len(props)
	if state.properties > openAIStrictMaxProperties {
		return false, fmt.Sprintf("schema exceeds %d object properties", openAIStrictMaxProperties)
	}
	for _, name := range slices.Sorted(maps.Keys(props)) {
		if strings.Contains(name, "\"") || strings.Contains(name, "\n") {
			return false, "property names must not contain quotes or newlines under strict mode"
		}
		if !state.chargeChars(utf16CodeUnits(name)) {
			return false, fmt.Sprintf("schema string content exceeds %d characters", openAIStrictMaxChars)
		}
	}

	reqVal, hasReq := node["required"]
	if !hasReq {
		return false, "object schema missing required"
	}
	reqSlice, ok := reqVal.([]any)
	if !ok {
		return false, "required must be an array of strings"
	}
	reqSet := make(map[string]struct{}, len(props))
	for _, elem := range reqSlice {
		name, ok := elem.(string)
		if !ok {
			return false, "required elements must be strings"
		}
		if _, exists := props[name]; !exists {
			return false, fmt.Sprintf("required lists unknown property %q", name)
		}
		if _, dup := reqSet[name]; dup {
			return false, fmt.Sprintf("required lists property %q more than once", name)
		}
		reqSet[name] = struct{}{}
	}

	for _, name := range slices.Sorted(maps.Keys(props)) {
		if _, required := reqSet[name]; !required {
			return false, fmt.Sprintf("property %q is missing from required", name)
		}
		propSchema, ok := props[name].(map[string]any)
		if !ok || propSchema == nil {
			return false, fmt.Sprintf("property %q schema must be an object", name)
		}
		if ok, reason := checkOpenAIStrictNode(propSchema, depth+1, false, state); !ok {
			return false, reason
		}
	}

	return true, ""
}
