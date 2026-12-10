package main

import (
	"embed"
	"encoding/json"
	"sort"
	"strconv"
	"strings"
)

// Golden fixture templates: the canonical vendor response for each profile's
// plain-text turn, captured from the modeled wire and then parameterized. They
// preserve field order, nulls, omitted fields, and extension fields exactly.
//
//go:embed fixtures
var fixtureFS embed.FS

// renderFixture substitutes {{KEY}} placeholders in one embedded template.
// Values are inserted verbatim: callers pass fixtureString for JSON string
// members and raw numerals for numeric members. Keys are substituted in sorted
// order so a value containing another placeholder can never be re-expanded
// nondeterministically.
func renderFixture(profile, name string, vars map[string]string) ([]byte, bool) {
	data, err := fixtureFS.ReadFile("fixtures/" + profile + "/" + name)
	if err != nil {
		return nil, false
	}
	out := string(data)
	keys := make([]string, 0, len(vars))
	for key := range vars {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		out = strings.ReplaceAll(out, "{{"+key+"}}", vars[key])
	}
	return []byte(out), true
}

// fixtureString encodes a value as a JSON string (quotes and escapes included)
// for safe substitution into a JSON template.
func fixtureString(value string) string {
	encoded, err := json.Marshal(value)
	if err != nil {
		return `""`
	}
	return string(encoded)
}

// itoa formats a token counter for a fixture placeholder.
func itoa(n int64) string { return strconv.FormatInt(n, 10) }
