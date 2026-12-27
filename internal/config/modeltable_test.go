// Copyright (C) 2026 Joseph Cumines
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU General Public License for more details.
//
// You should have received a copy of the GNU General Public License
// along with this program.  If not, see <https://www.gnu.org/licenses/>.

package config

import (
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode"
)

// TestParseModelTableEntry_HappyBare parses a bare entry with no facts.
func TestParseModelTableEntry_HappyBare(t *testing.T) {
	entry, err := parseModelTableEntry("opus@anthropic=claude-opus-4-1")
	if err != nil {
		t.Fatal(err)
	}
	want := modelTableEntry{
		Surrogate: "opus",
		Provider:  "anthropic",
		Wire:      "claude-opus-4-1",
		Raw:       "opus@anthropic=claude-opus-4-1",
	}
	if !reflect.DeepEqual(entry, want) {
		t.Fatalf("entry = %+v, want %+v", entry, want)
	}
}

// TestParseModelTableEntry_HappyFullFacts parses every fact kind at once.
func TestParseModelTableEntry_HappyFullFacts(t *testing.T) {
	entry, err := parseModelTableEntry(
		"s@openai=w;context=128000;max_output=4096;efforts=minimal+low+medium+high;modalities=text+image;default",
	)
	if err != nil {
		t.Fatal(err)
	}
	if entry.Context == nil || *entry.Context != 128000 {
		t.Fatalf("Context = %v", entry.Context)
	}
	if entry.MaxOutput == nil || *entry.MaxOutput != 4096 {
		t.Fatalf("MaxOutput = %v", entry.MaxOutput)
	}
	if want := []string{"minimal", "low", "medium", "high"}; !reflect.DeepEqual(entry.Efforts, want) {
		t.Fatalf("Efforts = %v, want %v", entry.Efforts, want)
	}
	if want := []string{"text", "image"}; !reflect.DeepEqual(entry.Modalities, want) {
		t.Fatalf("Modalities = %v, want %v", entry.Modalities, want)
	}
	if !entry.Default {
		t.Fatal("Default = false, want true")
	}
	if entry.Deprecated {
		t.Fatal("Deprecated = true, want false")
	}
}

// TestParseModelTableEntry_HappyDeprecated parses the bare deprecated flag.
func TestParseModelTableEntry_HappyDeprecated(t *testing.T) {
	entry, err := parseModelTableEntry("old@openai=gpt-3.5-turbo;deprecated")
	if err != nil {
		t.Fatal(err)
	}
	if !entry.Deprecated {
		t.Fatal("Deprecated = false, want true")
	}
	if entry.Default {
		t.Fatal("Default = true, want false")
	}
}

// TestParseModelTableEntry_WireOpaqueChars accepts the operator-facing wire
// spellings: the wire id is the upstream provider's own identifier and is
// opaque to the shaper, so no charset restricts it.
func TestParseModelTableEntry_WireOpaqueChars(t *testing.T) {
	entry, err := parseModelTableEntry("a@b=openai/gpt-4o:plus=v2@x+y")
	if err != nil {
		t.Fatal(err)
	}
	if entry.Wire != "openai/gpt-4o:plus=v2@x+y" {
		t.Fatalf("Wire = %q", entry.Wire)
	}
}

// TestParseModelTableEntry_WireUnrestricted accepts a wire id carrying every
// character and length the former wire-id charset refused, including the
// reported "~recursive/flint-latest:free" id with its facts, its model-map
// projection, and its startup summary intact: the wire id is forwarded
// upstream verbatim, so the shaper imposes no charset or length restriction
// on it.
func TestParseModelTableEntry_WireUnrestricted(t *testing.T) {
	entry, err := parseModelTableEntry(
		"flint-latest-free-openrouter@openrouter-local=~recursive/flint-latest:free;context=262144;max_output=235929;modalities=text;via=chat",
	)
	if err != nil {
		t.Fatal(err)
	}
	if entry.Wire != "~recursive/flint-latest:free" {
		t.Fatalf("Wire = %q, want %q", entry.Wire, "~recursive/flint-latest:free")
	}
	if entry.Context == nil || *entry.Context != 262144 {
		t.Fatalf("Context = %v, want 262144", entry.Context)
	}
	if entry.MaxOutput == nil || *entry.MaxOutput != 235929 {
		t.Fatalf("MaxOutput = %v, want 235929", entry.MaxOutput)
	}
	if want := []string{"text"}; !reflect.DeepEqual(entry.Modalities, want) {
		t.Fatalf("Modalities = %v, want %v", entry.Modalities, want)
	}
	if entry.Via != transcode.NativeChat {
		t.Fatalf("Via = %q, want %q", entry.Via, transcode.NativeChat)
	}

	// The projection serves the wire id upstream and the surrogate back to
	// the client, with the via dialect intact.
	projected := modelMapFromTable([]modelTableEntry{entry})
	gotMap, ok := projected.Exact[entry.Surrogate]
	if !ok {
		t.Fatalf("projected Exact missing surrogate %q", entry.Surrogate)
	}
	if gotMap.UpstreamModel != "~recursive/flint-latest:free" {
		t.Fatalf("UpstreamModel = %q, want %q", gotMap.UpstreamModel, "~recursive/flint-latest:free")
	}
	if gotMap.ClientResponseModel != "flint-latest-free-openrouter" {
		t.Fatalf("ClientResponseModel = %q, want %q", gotMap.ClientResponseModel, "flint-latest-free-openrouter")
	}
	if gotMap.Via != transcode.NativeChat {
		t.Fatalf("projected Via = %q, want %q", gotMap.Via, transcode.NativeChat)
	}

	// The startup summary lists the entry verbatim.
	wantSummary := "model table: 1 surrogates across 1 providers: flint-latest-free-openrouter@openrouter-local->~recursive/flint-latest:free(context=262144,max_output=235929,modalities=text,via=chat)"
	if got := (&Config{modelTable: []modelTableEntry{entry}}).ModelTableSummary(); got != wantSummary {
		t.Fatalf("ModelTableSummary() = %q, want %q", got, wantSummary)
	}

	for _, wire := range []string{
		"w w",
		"w,w",
		"w?w",
		"w#w",
		"w%w",
		"w[w]",
		`w"w`,
		`w\w`,
		"a<b>&c",
		"~recursive/flint-latest:free",
		"ünïcode/wire",
		strings.Repeat("w", 257),
	} {
		entry, err := parseModelTableEntry("s@p=" + wire)
		if err != nil {
			t.Errorf("parseModelTableEntry(%q): %v, want acceptance", "s@p="+wire, err)
			continue
		}
		if entry.Wire != wire {
			t.Errorf("Wire = %q, want %q (verbatim)", entry.Wire, wire)
		}
	}

	// ';' always starts the facts section, so it cannot be carried inside a
	// wire id.
	splitEntry, err := parseModelTableEntry("s@p=wire;default")
	if err != nil {
		t.Fatalf("parseModelTableEntry(s@p=wire;default): %v", err)
	}
	if splitEntry.Wire != "wire" || !splitEntry.Default {
		t.Fatalf("splitEntry = %+v, want Wire=%q Default=true", splitEntry, "wire")
	}
}

// TestParseModelTableEntry_WireStructuralHygiene rejects wire ids that break
// UTF-8 JSON fidelity, carry control characters (log/terminal/URL hazards),
// or consist solely of whitespace.
func TestParseModelTableEntry_WireStructuralHygiene(t *testing.T) {
	cases := []struct {
		raw  string
		want string
	}{
		{"s@p= ", `invalid -model-table "s@p= ": empty wire id`},
		{"s@p=   ", `invalid -model-table "s@p=   ": empty wire id`},
		{"s@p=   ;context=1", `invalid -model-table "s@p=   ;context=1": empty wire id`},
		{"s@p=\u00a0", `invalid -model-table "s@p=\u00a0": empty wire id`},
		{"s@p=\t", `invalid -model-table "s@p=\t": invalid wire id "\t": must not contain control characters`},
		{"s@p=a\nb", `invalid -model-table "s@p=a\nb": invalid wire id "a\nb": must not contain control characters`},
		{"s@p=a\rb", `invalid -model-table "s@p=a\rb": invalid wire id "a\rb": must not contain control characters`},
		{"s@p=a\x00b", `invalid -model-table "s@p=a\x00b": invalid wire id "a\x00b": must not contain control characters`},
		{"s@p=a\x1b[31mb", `invalid -model-table "s@p=a\x1b[31mb": invalid wire id "a\x1b[31mb": must not contain control characters`},
		{"s@p=a\x7fb", `invalid -model-table "s@p=a\x7fb": invalid wire id "a\x7fb": must not contain control characters`},
		{"s@p=a\u0085b", `invalid -model-table "s@p=a\u0085b": invalid wire id "a\u0085b": must not contain control characters`},
		{"s@p=a\u009bb", `invalid -model-table "s@p=a\u009bb": invalid wire id "a\u009bb": must not contain control characters`},
		{"s@p=\xff", `invalid -model-table "s@p=\xff": invalid wire id "\xff": must be valid UTF-8`},
		{"s@p=a\x80b", `invalid -model-table "s@p=a\x80b": invalid wire id "a\x80b": must be valid UTF-8`},
	}
	for _, tc := range cases {
		assertModelTableParseError(t, tc.raw, tc.want)
	}
}

// TestParseModelTableEntry_MissingEquals rejects an entry without the
// surrogate@provider=wire split point.
func TestParseModelTableEntry_MissingEquals(t *testing.T) {
	assertModelTableParseError(t, "opus@anthropic",
		`invalid -model-table "opus@anthropic": want surrogate@provider=wire[;facts]`)
}

// TestParseModelTableEntry_MissingAt rejects an entry whose left side has no
// provider separator.
func TestParseModelTableEntry_MissingAt(t *testing.T) {
	assertModelTableParseError(t, "opus=wire",
		`invalid -model-table "opus=wire": want surrogate@provider=wire[;facts]`)
}

// TestParseModelTableEntry_EmptyParts names the empty part in every position.
func TestParseModelTableEntry_EmptyParts(t *testing.T) {
	cases := []struct {
		raw  string
		want string
	}{
		{"@p=w", `invalid -model-table "@p=w": empty surrogate`},
		{"s@=w", `invalid -model-table "s@=w": empty provider`},
		{"s@p=", `invalid -model-table "s@p=": empty wire id`},
		{"s@p=;context=1", `invalid -model-table "s@p=;context=1": empty wire id`},
	}
	for _, tc := range cases {
		assertModelTableParseError(t, tc.raw, tc.want)
	}
}

// TestParseModelTableEntry_BadSurrogateCharset rejects every character the
// surrogate charset forbids.
func TestParseModelTableEntry_BadSurrogateCharset(t *testing.T) {
	for _, raw := range []string{
		"my model@a=b",
		"a,b@c=d",
		"a/b@c=d",
		"a:b@c=d",
		"a?b@c=d",
		"a#b@c=d",
		".@a=b",
		"..@a=b",
		strings.Repeat("s", 129) + "@a=b",
	} {
		err := modelTableParseErr(t, raw)
		if !strings.Contains(err, `invalid surrogate`) || !strings.Contains(err, `want 1-128 chars of [A-Za-z0-9._-]`) {
			t.Errorf("error for %q = %q, want invalid surrogate charset", raw, err)
		}
	}

	// A second '@' in the left side lands in the provider, whose charset
	// forbids it: the wire id (right of the first '=') may still contain '@'.
	err := modelTableParseErr(t, "a@b@c=d")
	if !strings.Contains(err, `invalid provider "b@c"`) {
		t.Errorf("second @ in left side error = %q, want invalid provider", err)
	}
}

// TestParseModelTableEntry_EmptyFact rejects a trailing or empty fact segment.
func TestParseModelTableEntry_EmptyFact(t *testing.T) {
	assertModelTableParseError(t, "s@p=w;",
		`invalid -model-table "s@p=w;": empty fact`)
	assertModelTableParseError(t, "s@p=w;;context=1",
		`invalid -model-table "s@p=w;;context=1": empty fact`)
	assertModelTableParseError(t, "s@p=w; context=1",
		`invalid -model-table "s@p=w; context=1": empty fact`)
}

// TestParseModelTableEntry_UnknownFact rejects an unmodelled fact key.
func TestParseModelTableEntry_UnknownFact(t *testing.T) {
	assertModelTableParseError(t, "s@p=w;foo=1",
		`invalid -model-table "s@p=w;foo=1": unknown fact "foo" (want context, max_output, efforts, modalities, default, deprecated, cost_input, cost_output, tags, description, created, via, reasoning_group)`)
}

// TestParseModelTableEntry_ReasoningGroup proves the reasoning-group fact is
// parsed, validated, projected, and round-tripped through the canonical form.
func TestParseModelTableEntry_ReasoningGroup(t *testing.T) {
	entry, err := parseModelTableEntry("s@p=w;reasoning_group=shared-backend.1")
	if err != nil {
		t.Fatal(err)
	}
	if entry.ReasoningGroup != "shared-backend.1" {
		t.Fatalf("ReasoningGroup = %q", entry.ReasoningGroup)
	}
	mappings := modelMapFromTable([]modelTableEntry{entry})
	if got := mappings.Exact["s"].ReasoningGroup; got != "shared-backend.1" {
		t.Fatalf("projected ReasoningGroup = %q", got)
	}
	if canonical := entry.factSuffix(); !strings.Contains(canonical, "reasoning_group=shared-backend.1") {
		t.Fatalf("canonical form %q omits the reasoning_group fact", canonical)
	}
	for _, invalid := range []string{
		"s@p=w;reasoning_group=",
		"s@p=w;reasoning_group=has space",
		"s@p=w;reasoning_group=" + strings.Repeat("x", 129),
	} {
		if _, err := parseModelTableEntry(invalid); err == nil {
			t.Errorf("invalid reasoning_group accepted: %q", invalid)
		}
	}
}

func TestParseModelTableEntry_RichFacts(t *testing.T) {
	entry, err := parseModelTableEntry("s@p=w;cost_input=0.0015;cost_output=0.002;tags=chat+fast;description=  Fast model  ;created=1710000000")
	if err != nil {
		t.Fatal(err)
	}
	if entry.CostInput == nil || *entry.CostInput != 0.0015 {
		t.Errorf("CostInput = %v", entry.CostInput)
	}
	if entry.CostOutput == nil || *entry.CostOutput != 0.002 {
		t.Errorf("CostOutput = %v", entry.CostOutput)
	}
	if want := []string{"chat", "fast"}; !reflect.DeepEqual(entry.Tags, want) {
		t.Errorf("Tags = %v, want %v", entry.Tags, want)
	}
	if entry.Description != "Fast model" {
		t.Errorf("Description = %q", entry.Description)
	}
	if entry.Created != 1710000000 {
		t.Errorf("Created = %d", entry.Created)
	}
	if _, err := parseModelTableEntry("s@p=w;description=" + strings.Repeat("x", modelTableMaxDescriptionLen+1)); err == nil {
		t.Fatal("oversized description was accepted")
	}
	if _, err := parseModelTableEntry("s@p=w;tags=" + strings.Repeat("x", 65)); err == nil {
		t.Fatal("oversized tag was accepted")
	}
	assertModelTableParseError(t, "s@p=w;description=a\xffb",
		`invalid -model-table "s@p=w;description=a\xffb": invalid description: must be valid UTF-8`)
	assertModelTableParseError(t, "s@p=w;description=a\u009bb",
		`invalid -model-table "s@p=w;description=a\u009bb": empty fact`)
	if _, err := parseModelTableEntry("s@p=w;created=" + strconv.FormatInt(transcode.MaxModelCreatedUnix+1, 10)); err == nil {
		t.Fatal("created timestamp beyond the RFC3339 four-digit year range was accepted")
	}
}

// TestParseModelTableEntry_Costs verifies that non-negative decimal costs (including 0 and 0.0)
// are accepted, while negative values, NaN, and Inf are rejected.
func TestParseModelTableEntry_Costs(t *testing.T) {
	entry, err := parseModelTableEntry("s@p=w;cost_input=0;cost_output=0.0")
	if err != nil {
		t.Fatalf("expected cost_input=0;cost_output=0.0 to succeed, got: %v", err)
	}
	if entry.CostInput == nil || *entry.CostInput != 0.0 {
		t.Errorf("CostInput = %v, want 0.0", entry.CostInput)
	}
	if entry.CostOutput == nil || *entry.CostOutput != 0.0 {
		t.Errorf("CostOutput = %v, want 0.0", entry.CostOutput)
	}
	zeroExponent, err := parseModelTableEntry("s@p=w;cost_input=0e-999")
	if err != nil || zeroExponent.CostInput == nil || *zeroExponent.CostInput != 0 {
		t.Fatalf("explicit zero with exponent = %+v, %v", zeroExponent.CostInput, err)
	}

	badCases := []struct {
		raw  string
		want string
	}{
		{"s@p=w;cost_input=-1", `invalid -model-table "s@p=w;cost_input=-1": invalid cost_input "-1": want non-negative decimal`},
		{"s@p=w;cost_input=-0", `invalid -model-table "s@p=w;cost_input=-0": invalid cost_input "-0": want non-negative decimal`},
		{"s@p=w;cost_input=-0.0", `invalid -model-table "s@p=w;cost_input=-0.0": invalid cost_input "-0.0": want non-negative decimal`},
		{"s@p=w;cost_input=-0.01", `invalid -model-table "s@p=w;cost_input=-0.01": invalid cost_input "-0.01": want non-negative decimal`},
		{"s@p=w;cost_input=NaN", `invalid -model-table "s@p=w;cost_input=NaN": invalid cost_input "NaN": want non-negative decimal`},
		{"s@p=w;cost_input=+Inf", `invalid -model-table "s@p=w;cost_input=+Inf": invalid cost_input "+Inf": want non-negative decimal`},
		{"s@p=w;cost_input=-Inf", `invalid -model-table "s@p=w;cost_input=-Inf": invalid cost_input "-Inf": want non-negative decimal`},
		{"s@p=w;cost_input=Inf", `invalid -model-table "s@p=w;cost_input=Inf": invalid cost_input "Inf": want non-negative decimal`},
		{"s@p=w;cost_output=-1", `invalid -model-table "s@p=w;cost_output=-1": invalid cost_output "-1": want non-negative decimal`},
		{"s@p=w;cost_output=NaN", `invalid -model-table "s@p=w;cost_output=NaN": invalid cost_output "NaN": want non-negative decimal`},
		{"s@p=w;cost_output=+Inf", `invalid -model-table "s@p=w;cost_output=+Inf": invalid cost_output "+Inf": want non-negative decimal`},
		{"s@p=w;cost_input=abc", `invalid -model-table "s@p=w;cost_input=abc": invalid cost_input "abc": want non-negative decimal`},
		{"s@p=w;cost_input=0x1p-2", `invalid -model-table "s@p=w;cost_input=0x1p-2": invalid cost_input "0x1p-2": want non-negative decimal`},
		{"s@p=w;cost_input=0.1_0", `invalid -model-table "s@p=w;cost_input=0.1_0": invalid cost_input "0.1_0": want non-negative decimal`},
		{"s@p=w;cost_input=1e-400", `invalid -model-table "s@p=w;cost_input=1e-400": invalid cost_input "1e-400": want non-negative decimal`},
		{"s@p=w;cost_input=", `invalid -model-table "s@p=w;cost_input=": invalid cost_input "": want non-negative decimal`},
	}
	for _, tc := range badCases {
		assertModelTableParseError(t, tc.raw, tc.want)
	}
}

// TestParseModelTableEntry_DuplicateFact rejects a repeated fact key.
func TestParseModelTableEntry_DuplicateFact(t *testing.T) {
	assertModelTableParseError(t, "s@p=w;context=1;context=2",
		`invalid -model-table "s@p=w;context=1;context=2": duplicate fact "context"`)
}

// TestParseModelTableEntry_BadContext rejects every malformed positive-integer
// fact value.
func TestParseModelTableEntry_BadContext(t *testing.T) {
	cases := []struct {
		raw  string
		want string
	}{
		{"s@p=w;context=0", `invalid -model-table "s@p=w;context=0": invalid context "0": want 1-999999999`},
		{"s@p=w;context=-1", `invalid -model-table "s@p=w;context=-1": invalid context "-1": want 1-999999999`},
		{"s@p=w;context=abc", `invalid -model-table "s@p=w;context=abc": invalid context "abc": want 1-999999999`},
		{"s@p=w;context=1.5", `invalid -model-table "s@p=w;context=1.5": invalid context "1.5": want 1-999999999`},
		{"s@p=w;context=", `invalid -model-table "s@p=w;context=": invalid context "": want 1-999999999`},
		{"s@p=w;max_output=1000000000", `invalid -model-table "s@p=w;max_output=1000000000": invalid max_output "1000000000": want 1-999999999`},
	}
	for _, tc := range cases {
		assertModelTableParseError(t, tc.raw, tc.want)
	}
}

// TestParseModelTableEntry_EffortsVocabulary pins the closed effort
// vocabulary: xhigh and max are accepted (real Responses clients dispatch
// them), while values outside the set or in the wrong case are rejected.
func TestParseModelTableEntry_EffortsVocabulary(t *testing.T) {
	entry, err := parseModelTableEntry("s@p=w;efforts=minimal+low+medium+high+xhigh+max")
	if err != nil {
		t.Fatalf("parseModelTableEntry returned error: %v", err)
	}
	if want := []string{"minimal", "low", "medium", "high", "xhigh", "max"}; !reflect.DeepEqual(entry.Efforts, want) {
		t.Fatalf("Efforts = %v, want %v", entry.Efforts, want)
	}

	assertModelTableParseError(t, "s@p=w;efforts=ultra",
		`invalid -model-table "s@p=w;efforts=ultra": unknown effort "ultra" (want minimal, low, medium, high, xhigh, max)`)
	assertModelTableParseError(t, "s@p=w;efforts=Low",
		`invalid -model-table "s@p=w;efforts=Low": unknown effort "Low" (want minimal, low, medium, high, xhigh, max)`)
	assertModelTableParseError(t, "s@p=w;modalities=hologram",
		`invalid -model-table "s@p=w;modalities=hologram": unknown modality "hologram" (want text, image, audio, video)`)
	assertModelTableParseError(t, "s@p=w;modalities=Audio",
		`invalid -model-table "s@p=w;modalities=Audio": unknown modality "Audio" (want text, image, audio, video)`)
}

// TestParseModelTableEntry_BareFlagWithValue rejects a value attached to a
// bare flag fact.
func TestParseModelTableEntry_BareFlagWithValue(t *testing.T) {
	assertModelTableParseError(t, "s@p=w;default=true",
		`invalid -model-table "s@p=w;default=true": fact "default" takes no value`)
	assertModelTableParseError(t, "s@p=w;deprecated=1",
		`invalid -model-table "s@p=w;deprecated=1": fact "deprecated" takes no value`)
}

// TestParseModelTableEntry_DefaultDeprecatedConflict rejects the
// self-contradictory combination.
func TestParseModelTableEntry_DefaultDeprecatedConflict(t *testing.T) {
	assertModelTableParseError(t, "s@p=w;default;deprecated",
		`invalid -model-table "s@p=w;default;deprecated": default and deprecated cannot combine`)
}

// TestParseModelTableEntry_FactsDoNotAffectProjection proves facts are
// presentation-only: they never reach the projected model map.
func TestParseModelTableEntry_FactsDoNotAffectProjection(t *testing.T) {
	bare, err := parseModelTableEntry("a@p=w")
	if err != nil {
		t.Fatal(err)
	}
	full, err := parseModelTableEntry("a@p=w;context=1;default")
	if err != nil {
		t.Fatal(err)
	}
	bareMap := modelMapFromTable([]modelTableEntry{bare})
	fullMap := modelMapFromTable([]modelTableEntry{full})
	if !reflect.DeepEqual(bareMap.Exact, fullMap.Exact) {
		t.Fatalf("projection differs: %+v vs %+v", bareMap.Exact, fullMap.Exact)
	}
	want := map[string]struct{}{"a": {}}
	if _, ok := bareMap.Exact["a"]; !ok || len(bareMap.Exact) != len(want) {
		t.Fatalf("Exact = %+v", bareMap.Exact)
	}
}

// modelTableParseErr returns the parse error text for raw.
func modelTableParseErr(t *testing.T, raw string) string {
	t.Helper()
	_, err := parseModelTableEntry(raw)
	if err == nil {
		t.Fatalf("parseModelTableEntry(%q): want error, got nil", raw)
	}
	return err.Error()
}

// assertModelTableParseError asserts the exact error text for raw.
func assertModelTableParseError(t *testing.T, raw, want string) {
	t.Helper()
	if got := modelTableParseErr(t, raw); got != want {
		t.Errorf("parseModelTableEntry(%q) error = %q, want %q", raw, got, want)
	}
}
