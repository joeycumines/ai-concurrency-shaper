package transcode

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"
)

// longEnumVals builds n string enum literals of contentLen characters each
// (plus quotes), the shape that trips BOTH arms of the upstream limit.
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

func TestTruncateOversizedEnums(t *testing.T) {
	// Under both limits: byte-identical, unchanged.
	small := json.RawMessage(`{"type":"object","properties":{"c":{"type":"string","enum":["a","b"]}}}`)
	if got, changed, err := truncateOversizedEnums(small); err != nil || changed || string(got) != string(small) {
		t.Fatalf("small enum: got %s changed=%v err=%v, want byte-identical", got, changed, err)
	}

	// Exactly 250 values: under the count arm, combined length small.
	vals := make([]string, 250)
	for i := range vals {
		vals[i] = `"v` + strings.Repeat("x", i%3) + `"`
	}
	exact := json.RawMessage(`{"type":"string","enum":[` + strings.Join(vals, ",") + `]}`)
	if got, changed, err := truncateOversizedEnums(exact); err != nil || changed || string(got) != string(exact) {
		t.Fatalf("250 values: changed=%v err=%v", changed, err)
	}

	// 251 SHORT values: over the count arm only. The documented rule is
	// a conjunction (both arms), so this enum is valid and must pass
	// through byte-identical — truncating it would delete allowed values
	// for no upstream reason.
	vals = append(vals, `"dropped"`)
	overCount := json.RawMessage(`{"type":"object","properties":{"c":{"type":"string","enum":[` + strings.Join(vals, ",") + `]},"description":"keep me"}}`)
	if got, changed, err := truncateOversizedEnums(overCount); err != nil || changed || string(got) != string(overCount) {
		t.Fatalf("251 short values: got changed=%v err=%v, want byte-identical", changed, err)
	}

	// 300 values of 100 characters each: trips BOTH arms (300 > 250 and
	// 30000 > 15000). Truncation keeps the longest prefix within BOTH
	// limits: 150 values (15000 characters), not merely the first 250.
	longVals := longEnumVals(300, 100)
	both := json.RawMessage(`{"type":"object","properties":{"c":{"type":"string","enum":[` + strings.Join(longVals, ",") + `]},"description":"keep me"}}`)
	got, changed, err := truncateOversizedEnums(both)
	if err != nil || !changed {
		t.Fatalf("both arms exceeded: changed=%v err=%v", changed, err)
	}
	want := `{"type":"object","properties":{"c":{"type":"string","enum":[` + strings.Join(longVals[:150], ",") + `]},"description":"keep me"}}`
	if string(got) != want {
		t.Fatalf("both arms exceeded:\n got %s\nwant %s", got, want)
	}
	if strings.Contains(string(got), longVals[299]) {
		t.Fatalf("truncated enum must not contain dropped value")
	}

	// Combined length over 15000 characters with few values: over the length
	// arm only, so valid under the conjunction and left byte-identical.
	long := `"` + strings.Repeat("é", 8000) + `"`
	byLen := json.RawMessage(`{"enum":[` + long + `,"x"]}`)
	if got, changed, err := truncateOversizedEnums(byLen); err != nil || changed || string(got) != string(byLen) {
		t.Fatalf("long-only enum: changed=%v err=%v, want byte-identical", changed, err)
	}

	// 15000 characters exactly with 2 values: under the limit, unchanged.
	exactLen := `"` + strings.Repeat("z", 14999) + `"`
	atLimit := json.RawMessage(`{"enum":[` + exactLen + `,"x"]}`)
	if got, changed, err := truncateOversizedEnums(atLimit); err != nil || changed || string(got) != string(atLimit) {
		t.Fatalf("at-limit enum: changed=%v err=%v", changed, err)
	}

	// A single string value longer than the combined limit trips only
	// the length arm: left whole and unchanged (shortening it would
	// change the value, not just the constraint's breadth).
	huge := `"` + strings.Repeat("z", 16000) + `"`
	hugeEnum := json.RawMessage(`{"enum":[` + huge + `]}`)
	if got, changed, err := truncateOversizedEnums(hugeEnum); err != nil || changed || string(got) != string(hugeEnum) {
		t.Fatalf("single huge value: changed=%v err=%v, want byte-identical", changed, err)
	}

	// The combined limit is counted in characters (runes), not bytes:
	// 300 values of 50 two-byte runes are exactly 15000 characters, so
	// the enum is valid and must pass through byte-identical.
	runeVals := make([]string, 300)
	for i := range runeVals {
		runeVals[i] = `"` + strings.Repeat("é", 50) + `"`
	}
	runeExact := json.RawMessage(`{"enum":[` + strings.Join(runeVals, ",") + `]}`)
	if got, changed, err := truncateOversizedEnums(runeExact); err != nil || changed || string(got) != string(runeExact) {
		t.Fatalf("15000-rune enum: changed=%v err=%v, want byte-identical", changed, err)
	}
	// 300 values of 100 runes (30000 characters) trip both arms: cut to
	// the longest prefix within both (150 values / 15000 characters).
	for i := range runeVals {
		runeVals[i] = `"` + strings.Repeat("é", 100) + `"`
	}
	runeOver := json.RawMessage(`{"enum":[` + strings.Join(runeVals, ",") + `]}`)
	got, changed, err = truncateOversizedEnums(runeOver)
	if err != nil || !changed {
		t.Fatalf("30000-rune enum: changed=%v err=%v", changed, err)
	}
	if want := `{"enum":[` + strings.Join(runeVals[:150], ",") + `]}`; string(got) != want {
		t.Fatalf("30000-rune enum truncation:\n got %s\nwant %s", got, want)
	}

	// A triggering enum whose first value alone exceeds the character
	// limit keeps that value whole and drops the rest: the result holds
	// one value, so the count arm is false and the conjunction the
	// upstream enforces cannot trip.
	firstHuge := json.RawMessage(`{"enum":[` + huge + `,` + strings.Join(longEnumVals(299, 100), ",") + `]}`)
	got, changed, err = truncateOversizedEnums(firstHuge)
	if err != nil || !changed {
		t.Fatalf("first-huge triggering enum: changed=%v err=%v", changed, err)
	}
	if want := `{"enum":[` + huge + `]}`; string(got) != want {
		t.Fatalf("first-huge triggering enum: got %s…, want only the first value kept whole", string(got)[:80])
	}

	// A float-overflow element (1e400) counts as a value without
	// defeating the oversize count: append it to a both-arms enum.
	overflowVals := append(longEnumVals(300, 100), "1e400")
	overflowEnum := json.RawMessage(`{"enum":[` + strings.Join(overflowVals, ",") + `]}`)
	got, changed, err = truncateOversizedEnums(overflowEnum)
	if err != nil || !changed {
		t.Fatalf("overflow-element enum: changed=%v err=%v, want truncation", changed, err)
	}
	if want := `{"enum":[` + strings.Join(longEnumVals(300, 100)[:150], ",") + `]}`; string(got) != want {
		t.Fatalf("overflow-element enum truncation mismatch")
	}

	// An escaped "enum" key spelling does not bypass truncation.
	escaped := json.RawMessage(`{"\u0065num":[` + strings.Join(longEnumVals(300, 100), ",") + `]}`)
	got, changed, err = truncateOversizedEnums(escaped)
	if err != nil || !changed {
		t.Fatalf("escaped enum key: changed=%v err=%v, want truncation", changed, err)
	}
	if strings.Contains(string(got), `\u0065num`) {
		t.Fatalf("escaped enum key must be rewritten with the plain spelling: %s", got)
	}

	// Non-string enum values count toward the count arm but contribute
	// no combined string length, so 251 numerics never trip both arms.
	nums := make([]string, 251)
	for i := range nums {
		nums[i] = "1"
	}
	numEnum := json.RawMessage(`{"enum":[` + strings.Join(nums, ",") + `]}`)
	if got, changed, err := truncateOversizedEnums(numEnum); err != nil || changed || string(got) != string(numEnum) {
		t.Fatalf("251 numeric values: changed=%v err=%v, want byte-identical", changed, err)
	}

	// An "enum" key that is not an array is data, not an enum: kept verbatim.
	notArray := json.RawMessage(`{"default":{"enum":"not-an-array"}}`)
	if got, changed, err := truncateOversizedEnums(notArray); err != nil || changed || string(got) != string(notArray) {
		t.Fatalf("non-array enum member: got %s changed=%v err=%v", got, changed, err)
	}

	// "enum" arrays inside data payloads (default, const) are literal
	// data, not schema keywords, even when oversized: byte-identical.
	bigArray := `[` + strings.Join(longVals, ",") + `]`
	for _, dataKey := range []string{"default", "const"} {
		payload := json.RawMessage(`{"type":"object","properties":{"c":{"` + dataKey + `":{"enum":` + bigArray + `}}}}`)
		if got, changed, err := truncateOversizedEnums(payload); err != nil || changed || string(got) != string(payload) {
			t.Fatalf("%s payload enum array: changed=%v err=%v, want byte-identical", dataKey, changed, err)
		}
	}

	// Literal object values inside a real enum array are data: an
	// "enum" field on such an object is never truncated.
	literal := json.RawMessage(`{"type":"object","properties":{"c":{"enum":[{"enum":` + bigArray + `}]}}}`)
	if got, changed, err := truncateOversizedEnums(literal); err != nil || changed || string(got) != string(literal) {
		t.Fatalf("literal enum object value: changed=%v err=%v, want byte-identical", changed, err)
	}

	// Nested oversized enums (inside properties, items, anyOf, $defs)
	// are all rewritten; enums elsewhere in the document are untouched
	// when small.
	nested := json.RawMessage(`{"type":"object","properties":{"a":{"enum":[` + strings.Join(longVals, ",") + `]},"b":{"type":"array","items":{"enum":["x","y"]}}},"$defs":{"E":{"enum":[` + strings.Join(longVals, ",") + `]}}}`)
	got, changed, err = truncateOversizedEnums(nested)
	if err != nil || !changed {
		t.Fatalf("nested: changed=%v err=%v", changed, err)
	}
	if strings.Contains(string(got), longVals[299]) {
		t.Fatalf("nested: dropped value must be gone: %s", got)
	}
	if strings.Count(string(got), `"enum":[`+strings.Join(longVals[:150], ",")) != 2 {
		t.Fatalf("nested: both oversized enums must keep exactly the in-limit prefix: %s", got)
	}
	if !strings.Contains(string(got), `"items":{"enum":["x","y"]}`) {
		t.Fatalf("nested: small enum must be verbatim: %s", got)
	}

	// A property NAMED "enum" whose value is a sub-schema object: the
	// inner oversized enum is truncated too (name-map values are
	// schemas regardless of the name).
	named := json.RawMessage(`{"type":"object","properties":{"enum":{"type":"object","properties":{"x":{"enum":[` + strings.Join(longVals, ",") + `]}}}}}`)
	got, changed, err = truncateOversizedEnums(named)
	if err != nil || !changed {
		t.Fatalf("enum-named property: changed=%v err=%v", changed, err)
	}
	if strings.Contains(string(got), longVals[299]) {
		t.Fatalf("enum-named property: inner dropped value must be gone: %s", got)
	}

	// No enum anywhere: byte-identical fast path.
	noEnum := json.RawMessage(`{"type":"object","properties":{"n":{"type":"number"}}}`)
	if got, changed, err := truncateOversizedEnums(noEnum); err != nil || changed || string(got) != string(noEnum) {
		t.Fatalf("no enum: got %s changed=%v err=%v", got, changed, err)
	}

	// Trailing data is an error.
	if _, _, err := truncateOversizedEnums(json.RawMessage(`{"enum":["a"]} {}`)); err == nil {
		t.Fatal("trailing data must be an error")
	}
}

func TestRenderChatRequestTruncatesOversizedToolEnum(t *testing.T) {
	// 300 values of 100 characters each trip BOTH arms of the limit.
	vals := longEnumVals(300, 100)
	schema := `{"type":"object","properties":{"choice":{"type":"string","enum":[` + strings.Join(vals, ",") + `]}},"required":["choice"],"additionalProperties":false}`
	request := CanonicalRequest{
		ClientModel: "m",
		Turns: []CanonicalTurn{{
			Role:  CanonicalUser,
			Parts: []CanonicalPart{CanonicalText{Text: "hi"}},
		}},
		Tools: []CanonicalTool{{
			Name:       "pick",
			JSONSchema: json.RawMessage(schema),
		}},
	}

	// Truncation narrows the schema, so the strict policy refuses it.
	if _, _, err := RenderChatRequest(request, testExchangeContext(), ChatCapabilities{StructuredOutputs: true}); err == nil || !strings.Contains(err.Error(), string(FeatureToolSchemaEnumSize)) {
		t.Fatalf("strict policy error = %v, want %s rejection", err, FeatureToolSchemaEnumSize)
	}

	// Under a policy allowing the loss, the enum is cut to the longest
	// in-limit prefix (150 values / 15000 characters) and recorded as a loss.
	context := testExchangeContext()
	context.LossPolicy = LossPolicy{Allowed: map[Feature]struct{}{FeatureToolSchemaEnumSize: {}}}
	rendered, report, err := RenderChatRequest(request, context, ChatCapabilities{StructuredOutputs: true})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rendered), `"enum":[`+strings.Join(vals[:150], ",")+`]`) {
		t.Fatalf("rendered request must carry the truncated enum")
	}
	if strings.Contains(string(rendered), vals[299]) {
		t.Fatalf("rendered request must not carry dropped enum values")
	}
	if !reportHasAt(report, FeatureToolSchemaEnumSize, "tools[].function.parameters.enum") {
		t.Fatalf("report = %+v, want %s at tools[].function.parameters.enum", report.Losses, FeatureToolSchemaEnumSize)
	}
	for _, loss := range report.Losses {
		if loss.Feature == FeatureToolSchemaEnumSize && loss.Kind != LossRecord {
			t.Fatalf("enum truncation must be a policy-gated loss, got kind %v", loss.Kind)
		}
	}

	// A small enum renders byte-exact with no record.
	small := CanonicalRequest{
		ClientModel: "m",
		Turns: []CanonicalTurn{{
			Role:  CanonicalUser,
			Parts: []CanonicalPart{CanonicalText{Text: "hi"}},
		}},
		Tools: []CanonicalTool{{
			Name:       "pick",
			JSONSchema: json.RawMessage(`{"type":"object","properties":{"c":{"enum":["a","b"]}}}`),
		}},
	}
	rendered, report, err = RenderChatRequest(small, testExchangeContext(), ChatCapabilities{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rendered), `"enum":["a","b"]`) {
		t.Fatalf("small enum must render verbatim: %s", rendered)
	}
	if reportHasFeature(report, FeatureToolSchemaEnumSize) {
		t.Fatalf("small enum must not record the loss: %+v", report.Losses)
	}
}
