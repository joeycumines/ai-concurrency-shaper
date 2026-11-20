package config

import "testing"

// Behavioral detectors for the CLI auth grammar: these functions decide what
// an operator can configure at startup, so a wrong split is a real behavior
// change (valid config rejected or invalid config accepted).
func TestAuthFlagGrammarHelpers(t *testing.T) {
	if h, err := resolveAuthHeader("header:X-Api-Key", "X-Api-Key", ""); err != nil || h != "X-Api-Key" {
		t.Fatalf("resolveAuthHeader agreed case: %q %v", h, err)
	}
	if _, err := resolveAuthHeader("header:A", "A", "B"); err == nil {
		t.Fatal("conflicting header names accepted")
	}
	if _, err := resolveAuthHeader("header:A", "", ""); err == nil {
		t.Fatal("header mode without a name accepted")
	}

	for _, tc := range []struct{ raw, kind, arg string }{
		{"", "", ""}, {"none", "none", ""},
		{"env:KEY", "env", "KEY"}, {"file:/tmp/k", "file", "/tmp/k"},
		{"exec:[\"tool\"]", "exec", "[\"tool\"]"},
	} {
		kind, arg, err := parseAuthSource(tc.raw)
		if err != nil || kind != tc.kind || arg != tc.arg {
			t.Fatalf("parseAuthSource(%q) = %q %q %v", tc.raw, kind, arg, err)
		}
	}
	for _, bad := range []string{"env:", "file:", "exec:", "nonsense"} {
		if _, _, err := parseAuthSource(bad); err == nil {
			t.Fatalf("parseAuthSource accepted %q", bad)
		}
	}

	for _, tc := range []struct{ raw, name, arg string }{
		{"", "", ""}, {"header:X-Key", "header", "X-Key"},
		{"bearer", "bearer", ""}, {"goog-api-key", "goog-api-key", ""},
	} {
		name, arg, err := splitAuthMode(tc.raw)
		if err != nil || name != tc.name || arg != tc.arg {
			t.Fatalf("splitAuthMode(%q) = %q %q %v", tc.raw, name, arg, err)
		}
	}
	if _, _, err := splitAuthMode("bogus-mode"); err == nil {
		t.Fatal("splitAuthMode accepted an unknown mode")
	}
}
