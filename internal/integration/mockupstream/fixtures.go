package main

import (
	"embed"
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
func renderFixture(profile, name string, vars map[string]string) ([]byte, bool) {
	data, err := fixtureFS.ReadFile("fixtures/" + profile + "/" + name)
	if err != nil {
		return nil, false
	}
	out := string(data)
	for key, value := range vars {
		out = strings.ReplaceAll(out, "{{"+key+"}}", value)
	}
	return []byte(out), true
}

// itoa formats a token counter for a fixture placeholder.
func itoa(n int64) string { return strconv.FormatInt(n, 10) }
