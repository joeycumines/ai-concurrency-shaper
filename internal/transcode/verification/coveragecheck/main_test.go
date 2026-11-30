package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testTable = `[
	{"name": "config_auth", "pkg": "internal/config", "file": "auth.go", "detectorID": "config_rule"},
	{"name": "transcode_auth", "file": "auth.go", "detectorID": "transcode_rule"},
	{"name": "losses", "file": "internal/transcode/losses.go", "detectorID": "loss_rule"}
]
`

func writeTree(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	for name, content := range map[string]string{
		tablePath:                              testTable,
		lossesPath:                             "package transcode\n\nvar lossRegistry = []lossEntry{\n\t{FeatureOne, \"one\"},\n}\n",
		"internal/transcode/auth.go":           "package transcode\n\nfunc a() int { return 1 }\n",
		"internal/transcode/types.go":          "package transcode\n\ntype T int\n",
		"internal/config/auth.go":              "package config\n\nfunc b() int { return 1 }\n",
		"internal/proxy/proxy.go":              "package proxy\n\ntype P int\n",
		"internal/proxy/proxy_test.go":         "package proxy\n\nimport \"testing\"\n\nfunc TestP(t *testing.T) {}\n",
		"internal/transcode/verification/x.go": "package verification\n\nfunc c() int { return 1 }\n",
	} {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func validLedger() *ledger {
	covered := func(file, symbol, detector string) row {
		return row{
			Area: "B_request_converters", ProductionFile: file, SymbolOrBranch: symbol, Behavior: "b",
			CoverageKind: "behavioral_test", Evidence: "e", MutantOrDetector: detector, Status: "covered",
		}
	}
	return &ledger{
		Schema: "coverage-ledger-v2", Areas: append([]string(nil), requiredAreas...),
		RowCount: 4, AreaCounts: map[string]int{"B_request_converters": 4},
		RegisteredLossKeyCount: 1, ProductionGoFileCount: 5,
		DeclarationOnly: []string{"internal/transcode/types.go"},
		Rows: []row{
			covered("internal/transcode/auth.go", "a", mutationPrefix+"transcode_auth"),
			covered("internal/config/auth.go", "b", mutationPrefix+"config_rule"),
			covered(lossesPath, "FeatureOne", mutationPrefix+"losses"),
			covered("internal/proxy/proxy.go", "P", "go test ./internal/proxy -run TestP"),
		},
	}
}

func TestRun(t *testing.T) {
	for _, tc := range []struct {
		name   string
		ledger func(*ledger)
		tree   func(t *testing.T, root string)
		want   string // empty: the ledger is valid
	}{
		{name: "valid"},
		{name: "uncovered", want: "uncovered rows remain", ledger: func(l *ledger) {
			l.Rows[0].Status = "uncovered"
		}},
		{name: "same basename in another package by name", want: "which mutates internal/config/auth.go", ledger: func(l *ledger) {
			l.Rows[0].MutantOrDetector = mutationPrefix + "config_auth"
		}},
		{name: "same basename in another package by detector ID", want: "which mutates internal/config/auth.go", ledger: func(l *ledger) {
			l.Rows[0].MutantOrDetector = mutationPrefix + "config_rule"
		}},
		{name: "mutation of another file", want: "which mutates internal/transcode/auth.go", ledger: func(l *ledger) {
			l.Rows[1].MutantOrDetector = mutationPrefix + "transcode_auth"
		}},
		{name: "unknown mutation", want: "unresolved detector", ledger: func(l *ledger) {
			l.Rows[0].MutantOrDetector = mutationPrefix + "nope"
		}},
		{name: "free-form detector", want: "unverifiable detector", ledger: func(l *ledger) {
			l.Rows[0].MutantOrDetector = "reviewed by hand"
		}},
		{name: "absent test", want: "no test TestQ", ledger: func(l *ledger) {
			l.Rows[3].MutantOrDetector = "go test ./internal/proxy -run TestQ"
		}},
		{name: "exempted executable file", want: "function a has a body", ledger: func(l *ledger) {
			l.Rows, l.RowCount = l.Rows[1:], 3
			l.AreaCounts["B_request_converters"] = 3
			l.DeclarationOnly = append(l.DeclarationOnly, "internal/transcode/auth.go")
		}},
		{name: "exempted absent file", want: "not a production .go file: internal/transcode/gone.go", ledger: func(l *ledger) {
			l.DeclarationOnly = append(l.DeclarationOnly, "internal/transcode/gone.go")
			l.ProductionGoFileCount = 6
		}},
		{name: "exempted file with rows", want: "declaration-only file has rows", ledger: func(l *ledger) {
			l.DeclarationOnly = append(l.DeclarationOnly, "internal/proxy/proxy.go")
		}},
		{name: "extra area count", want: "area X count 1 != 0", ledger: func(l *ledger) {
			l.AreaCounts["X"] = 1
		}},
		{name: "missing scanned directory", want: "enumerate production files", tree: func(t *testing.T, root string) {
			if err := os.RemoveAll(filepath.Join(root, "internal", "proxy")); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "missing loss registry file", want: "loss registry", tree: func(t *testing.T, root string) {
			if err := os.Remove(filepath.Join(root, filepath.FromSlash(lossesPath))); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "renamed loss registry", want: "no lossRegistry entries", tree: func(t *testing.T, root string) {
			path := filepath.Join(root, filepath.FromSlash(lossesPath))
			if err := os.WriteFile(path, []byte("package transcode\n\nvar losses = []string{}\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := writeTree(t)
			l := validLedger()
			if tc.ledger != nil {
				tc.ledger(l)
			}
			if tc.tree != nil {
				tc.tree(t, root)
			}
			data, err := json.Marshal(l)
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(t.TempDir(), "ledger.json")
			if err := os.WriteFile(path, data, 0o600); err != nil {
				t.Fatal(err)
			}
			var stdout, stderr bytes.Buffer
			code := run([]string{"-root", root, "-require-covered", path}, &stdout, &stderr)
			if tc.want == "" {
				if code != 0 {
					t.Fatalf("exit %d: %s", code, stderr.String())
				}
				return
			}
			if code != 1 || !strings.Contains(stderr.String(), tc.want) {
				t.Fatalf("exit %d, stderr %q, want exit 1 mentioning %q", code, stderr.String(), tc.want)
			}
		})
	}
}
