// Command coveragecheck validates a 100% coverage ledger JSON file.
// Usage: coveragecheck <ledger.json> [--require-covered]
//
// The ledger itself is gitignored scratch (scratch/coverage-ledger.json);
// this validator is committed so the acceptance can be re-run from any
// workspace with the live ledger path as an argument. Set COVERAGE_REPO_ROOT
// to the repo root when invoking from another directory.
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

type row struct {
	Area             string `json:"area"`
	ProductionFile   string `json:"production_file"`
	SymbolOrBranch   string `json:"symbol_or_branch"`
	Behavior         string `json:"behavior_description"`
	CoverageKind     string `json:"coverage_kind"`
	Evidence         string `json:"evidence"`
	MutantOrDetector string `json:"mutant_or_detector"`
	Status           string `json:"status"`
	Blocker          string `json:"blocker_if_any"`
}

type ledger struct {
	Schema                 string         `json:"schema"`
	Areas                  []string       `json:"areas"`
	RowCount               int            `json:"row_count"`
	AreaCounts             map[string]int `json:"area_counts"`
	RegisteredLossKeyCount int            `json:"registered_loss_key_count"`
	ProductionGoFileCount  int            `json:"production_go_file_count"`
	DeclarationOnly        []string       `json:"declaration_only_files"`
	Rows                   []row          `json:"rows"`
}

var requiredAreas = []string{
	"A_stream_state_machines", "B_request_converters", "C_response_converters",
	"D_concrete_refinement_and_production_mutation", "E_chained_and_official_client",
	"F_dispatch_config_passthrough",
}

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: coveragecheck <ledger.json> [--require-covered]")
		os.Exit(2)
	}
	data, err := os.ReadFile(os.Args[1])
	if err != nil {
		fmt.Fprintf(os.Stderr, "read ledger: %v\n", err)
		os.Exit(2)
	}
	var l ledger
	if err := json.Unmarshal(data, &l); err != nil {
		fmt.Fprintf(os.Stderr, "invalid ledger JSON: %v\n", err)
		os.Exit(2)
	}
	invalid := 0
	// A covered row's named detector must resolve in the real harness
	// source. Without this check a stale label passes validation while
	// naming no mutation that exists.
	root := os.Getenv("COVERAGE_REPO_ROOT")
	if root == "" {
		root = "."
	}
	harness, harnessErr := os.ReadFile(filepath.Join(root, "internal", "transcode", "production_mutation_test.go"))
	if harnessErr != nil {
		fmt.Fprintf(os.Stderr, "read mutation harness: %v\n", harnessErr)
		invalid++
	}
	harnessSrc := string(harness)
	// Map every mutation ID to its target file. A row that resolves to a
	// mutation in a different file is not evidence for that row: the
	// reviewer found seven such bindings despite name-only resolution.
	mutationFile := map[string]string{}
	for _, line := range strings.Split(harnessSrc, "\n") {
		trim := strings.TrimSpace(line)
		if !strings.HasPrefix(trim, `name: "`) {
			continue
		}
		rest := trim[len(`name: "`):]
		q := strings.IndexByte(rest, '"')
		if q < 0 {
			continue
		}
		name := rest[:q]
		for _, field := range strings.Split(trim, ",") {
			field = strings.TrimSpace(field)
			if strings.HasPrefix(field, `file: "`) {
				f := strings.TrimSuffix(strings.TrimPrefix(field, `file: "`), `"`)
				mutationFile[name] = f
				break
			}
		}
	}
	if l.Schema != "coverage-ledger-v2" && l.Schema != "coverage-ledger-v1" {
		fmt.Fprintf(os.Stderr, "unknown schema %q\n", l.Schema)
		invalid++
	}
	if l.RowCount != len(l.Rows) {
		fmt.Fprintf(os.Stderr, "row_count %d != rows %d\n", l.RowCount, len(l.Rows))
		invalid++
	}

	// Area taxonomy must match the blueprint schema exactly: no missing,
	// duplicate, or unexpected areas.
	declared := map[string]bool{}
	for _, a := range l.Areas {
		if declared[a] {
			fmt.Fprintf(os.Stderr, "duplicate declared area %q\n", a)
			invalid++
		}
		declared[a] = true
	}
	for _, a := range requiredAreas {
		if !declared[a] {
			fmt.Fprintf(os.Stderr, "missing declared area %s\n", a)
			invalid++
		}
	}
	if len(declared) != len(requiredAreas) {
		fmt.Fprintf(os.Stderr, "unexpected areas in %v\n", l.Areas)
		invalid++
	}

	counts := map[string]int{}
	files := map[string]bool{}
	uncovered := 0
	for i, r := range l.Rows {
		counts[r.Area]++
		files[r.ProductionFile] = true
		if !declared[r.Area] {
			fmt.Fprintf(os.Stderr, "row %d has undeclared area %q\n", i, r.Area)
			invalid++
		}
		// Every row must name a real production .go file (directories and
		// misspellings fail here rather than silently passing the gate).
		if !strings.HasSuffix(r.ProductionFile, ".go") {
			fmt.Fprintf(os.Stderr, "row %d production_file is not a .go file: %q\n", i, r.ProductionFile)
			invalid++
		} else if _, err := os.Stat(filepath.Join(root, r.ProductionFile)); err != nil {
			fmt.Fprintf(os.Stderr, "row %d production_file does not exist: %q\n", i, r.ProductionFile)
			invalid++
		}
		required := []string{r.Area, r.ProductionFile, r.SymbolOrBranch, r.Behavior, r.CoverageKind, r.Status}
		for _, v := range required {
			if v == "" {
				fmt.Fprintf(os.Stderr, "row %d has an empty required field\n", i)
				invalid++
				break
			}
		}
		switch r.Status {
		case "covered":
			switch r.CoverageKind {
			case "concrete_proof", "behavioral_test", "fail_closed_proven":
			default:
				fmt.Fprintf(os.Stderr, "row %d covered with invalid coverage_kind %q\n", i, r.CoverageKind)
				invalid++
			}
			if r.Evidence == "" || r.MutantOrDetector == "" || r.Evidence == "x" || r.MutantOrDetector == "x" {
				fmt.Fprintf(os.Stderr, "row %d covered with empty or trivial evidence/detector\n", i)
				invalid++
			}
			if harnessErr == nil {
				const prefix = "production_mutation_test.go:"
				if strings.HasPrefix(r.MutantOrDetector, prefix) {
					id := strings.TrimPrefix(r.MutantOrDetector, prefix)
					if !strings.Contains(harnessSrc, `name: "`+id+`"`) &&
						!strings.Contains(harnessSrc, `detectorID: "`+id+`"`) {
						fmt.Fprintf(os.Stderr, "row %d (%s/%s) names unresolved detector %q\n",
							i, r.ProductionFile, r.SymbolOrBranch, id)
						invalid++
					}
					if mf, ok := mutationFile[id]; ok && filepath.Base(mf) != filepath.Base(r.ProductionFile) {
						fmt.Fprintf(os.Stderr, "row %d (%s/%s) names detector %q which mutates %s\n",
							i, r.ProductionFile, r.SymbolOrBranch, id, mf)
						invalid++
					}
				}
			}
		case "uncovered":
			uncovered++
		default:
			fmt.Fprintf(os.Stderr, "row %d has invalid status %q\n", i, r.Status)
			invalid++
		}
	}
	// Independently enumerate the real production surface. A ledger that
	// silently drops a file (or a loss key) and adjusts its own counts must
	// still fail: the tree, not the ledger metadata, is the authority.
	expectedFiles := map[string]bool{}
	for _, scan := range []string{"internal/transcode", "internal/config", "internal/proxy"} {
		filepath.Walk(filepath.Join(root, scan), func(path string, info os.FileInfo, err error) error {
			if err != nil || info.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			rel0, _ := filepath.Rel(root, path)
			if strings.Contains(filepath.ToSlash(rel0), "/verification/") || strings.Contains(filepath.ToSlash(rel0), "/testcorpus/") {
				return nil // proof/test-only packages tracked in D1 refinement
			}
			rel, _ := filepath.Rel(root, path)
			expectedFiles[filepath.ToSlash(rel)] = true
			return nil
		})
	}
	declOnly := map[string]bool{}
	for _, f := range l.DeclarationOnly {
		declOnly[f] = true
	}
	if len(files)+len(declOnly) != l.ProductionGoFileCount {
		fmt.Fprintf(os.Stderr, "production_go_file_count %d != distinct files %d\n", l.ProductionGoFileCount, len(files))
		invalid++
	}
	for f := range expectedFiles {
		if declOnly[f] {
			continue // declaration-only file: no executable behavior by design
		}
		if !files[f] {
			fmt.Fprintf(os.Stderr, "production file missing from ledger: %s\n", f)
			invalid++
		}
	}
	lossSrc, err := os.ReadFile(filepath.Join(root, "internal/transcode/losses.go"))
	if err == nil {
		text := string(lossSrc)
		if i := strings.Index(text, "var lossRegistry = []lossEntry{"); i >= 0 {
			block := text[i:]
			if j := strings.Index(block, "\n}"); j >= 0 {
				block = block[:j]
			}
			keys := map[string]bool{}
			for _, tok := range strings.FieldsFunc(block, func(r rune) bool {
				return !((r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_')
			}) {
				if strings.HasPrefix(tok, "Feature") {
					keys[tok] = true
				}
			}
			ledgerKeys := map[string]bool{}
			for _, r := range l.Rows {
				if r.ProductionFile == "internal/transcode/losses.go" {
					ledgerKeys[r.SymbolOrBranch] = true
				}
			}
			for k := range keys {
				if !ledgerKeys[k] {
					fmt.Fprintf(os.Stderr, "registered loss key missing from ledger: %s\n", k)
					invalid++
				}
			}
			if l.RegisteredLossKeyCount != len(keys) {
				fmt.Fprintf(os.Stderr, "registered_loss_key_count %d != %d\n", l.RegisteredLossKeyCount, len(keys))
				invalid++
			}
		}
	}
	for area, count := range counts {
		if l.AreaCounts[area] != count {
			fmt.Fprintf(os.Stderr, "area %s count %d != %d\n", area, l.AreaCounts[area], count)
			invalid++
		}
	}
	fmt.Printf("ledger %s: rows=%d files=%d uncovered=%d invalid=%d\n", os.Args[1], len(l.Rows), len(files), uncovered, invalid)
	if invalid != 0 {
		os.Exit(1)
	}
	for _, arg := range os.Args[2:] {
		if arg == "--require-covered" && uncovered != 0 {
			fmt.Fprintf(os.Stderr, "%d uncovered rows remain\n", uncovered)
			os.Exit(1)
		}
	}
}
