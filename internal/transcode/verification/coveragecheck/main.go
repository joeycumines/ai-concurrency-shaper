// Command coveragecheck validates a 100% coverage ledger JSON file.
//
//	coveragecheck [-root dir] [-require-covered] <ledger.json>
//
// The ledger is not part of the repository; -root names the checkout it
// describes. The tree, not the ledger's own metadata, is the authority: files,
// loss keys, mutations and tests named by the ledger must exist there.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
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

const (
	tablePath      = "internal/transcode/verification/mutate/mutations.json"
	lossesPath     = "internal/transcode/losses.go"
	mutationPrefix = "mutations.json:"
)

var testEvidence = regexp.MustCompile(`^go test (\./[\w./-]+) -run (Test\w+)$`)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("coveragecheck", flag.ContinueOnError)
	flags.SetOutput(stderr)
	root := flags.String("root", ".", "repository root the ledger describes")
	requireCovered := flags.Bool("require-covered", false, "fail when any row is uncovered")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if flags.NArg() != 1 {
		fmt.Fprintln(stderr, "usage: coveragecheck [-root dir] [-require-covered] <ledger.json>")
		return 2
	}
	data, err := os.ReadFile(flags.Arg(0))
	if err != nil {
		fmt.Fprintf(stderr, "read ledger: %v\n", err)
		return 2
	}
	var l ledger
	if err := json.Unmarshal(data, &l); err != nil {
		fmt.Fprintf(stderr, "invalid ledger JSON: %v\n", err)
		return 2
	}

	c := checker{root: *root, stderr: stderr}
	uncovered := c.check(&l)
	fmt.Fprintf(stdout, "ledger %s: rows=%d files=%d uncovered=%d invalid=%d\n",
		flags.Arg(0), len(l.Rows), c.files, uncovered, c.invalid)
	if c.invalid != 0 {
		return 1
	}
	if *requireCovered && uncovered != 0 {
		fmt.Fprintf(stderr, "%d uncovered rows remain\n", uncovered)
		return 1
	}
	return 0
}

type checker struct {
	root    string
	stderr  io.Writer
	files   int // distinct production files with rows
	invalid int
}

func (c *checker) fail(format string, args ...any) {
	fmt.Fprintf(c.stderr, format+"\n", args...)
	c.invalid++
}

func (c *checker) path(rel string) string {
	return filepath.Join(c.root, filepath.FromSlash(rel))
}

func (c *checker) check(l *ledger) (uncovered int) {
	if l.Schema != "coverage-ledger-v2" && l.Schema != "coverage-ledger-v1" {
		c.fail("unknown schema %q", l.Schema)
	}
	if l.RowCount != len(l.Rows) {
		c.fail("row_count %d != rows %d", l.RowCount, len(l.Rows))
	}

	// The area taxonomy is fixed: no missing, duplicate or unexpected areas.
	declared := map[string]bool{}
	for _, a := range l.Areas {
		if declared[a] {
			c.fail("duplicate declared area %q", a)
		}
		declared[a] = true
	}
	for _, a := range requiredAreas {
		if !declared[a] {
			c.fail("missing declared area %s", a)
		}
	}
	if len(declared) != len(requiredAreas) {
		c.fail("unexpected areas in %v", l.Areas)
	}

	mutations, err := c.mutationFiles()
	if err != nil {
		c.fail("mutation table: %v", err)
	}
	counts := map[string]int{}
	files := map[string]bool{}
	lossRows := map[string]bool{}
	for i, r := range l.Rows {
		counts[r.Area]++
		files[r.ProductionFile] = true
		if r.ProductionFile == lossesPath {
			lossRows[r.SymbolOrBranch] = true
		}
		if !declared[r.Area] {
			c.fail("row %d has undeclared area %q", i, r.Area)
		}
		if slices.Contains([]string{r.Area, r.ProductionFile, r.SymbolOrBranch, r.Behavior, r.CoverageKind, r.Status}, "") {
			c.fail("row %d has an empty required field", i)
		}
		switch r.Status {
		case "covered":
			c.checkCovered(i, r, mutations)
		case "uncovered":
			uncovered++
		default:
			c.fail("row %d has invalid status %q", i, r.Status)
		}
	}
	for area, count := range l.AreaCounts {
		if counts[area] != count {
			c.fail("area %s count %d != %d", area, count, counts[area])
		}
	}
	for area, count := range counts {
		if _, ok := l.AreaCounts[area]; !ok {
			c.fail("area %s count 0 != %d", area, count)
		}
	}

	expected, err := c.productionFiles()
	if err != nil {
		c.fail("enumerate production files: %v", err)
	}
	for f := range files {
		if !expected[f] {
			c.fail("row production_file is not a production .go file: %q", f)
		}
	}
	declOnly := map[string]bool{}
	for _, f := range l.DeclarationOnly {
		switch {
		case declOnly[f]:
			c.fail("duplicate declaration-only file %s", f)
		case files[f]:
			c.fail("declaration-only file has rows: %s", f)
		case !expected[f]:
			c.fail("declaration-only file is not a production .go file: %s", f)
		default:
			if err := c.checkDeclarationOnly(f); err != nil {
				c.fail("declaration-only file %s: %v", f, err)
			}
		}
		declOnly[f] = true
	}
	c.files = len(files)
	distinct := len(files)
	for f := range declOnly {
		if !files[f] {
			distinct++
		}
	}
	if distinct != l.ProductionGoFileCount {
		c.fail("production_go_file_count %d != distinct files %d", l.ProductionGoFileCount, distinct)
	}
	for f := range expected {
		if !files[f] && !declOnly[f] {
			c.fail("production file missing from ledger: %s", f)
		}
	}

	keys, err := c.lossKeys()
	if err != nil {
		c.fail("loss registry: %v", err)
	}
	for k := range keys {
		if !lossRows[k] {
			c.fail("registered loss key missing from ledger: %s", k)
		}
	}
	if l.RegisteredLossKeyCount != len(keys) {
		c.fail("registered_loss_key_count %d != %d", l.RegisteredLossKeyCount, len(keys))
	}
	return uncovered
}

// checkCovered requires a covered row to name evidence that exists: a mutation
// of the row's own file, or a test in a package of this tree.
func (c *checker) checkCovered(i int, r row, mutations map[string][]string) {
	switch r.CoverageKind {
	case "concrete_proof", "behavioral_test", "fail_closed_proven":
	default:
		c.fail("row %d covered with invalid coverage_kind %q", i, r.CoverageKind)
	}
	if r.Evidence == "" {
		c.fail("row %d covered with empty evidence", i)
	}
	if id, ok := strings.CutPrefix(r.MutantOrDetector, mutationPrefix); ok {
		switch targets := mutations[id]; {
		case len(targets) == 0:
			c.fail("row %d (%s/%s) names unresolved detector %q", i, r.ProductionFile, r.SymbolOrBranch, id)
		case !slices.Contains(targets, r.ProductionFile):
			c.fail("row %d (%s/%s) names detector %q which mutates %s",
				i, r.ProductionFile, r.SymbolOrBranch, id, strings.Join(targets, ", "))
		}
		return
	}
	m := testEvidence.FindStringSubmatch(r.MutantOrDetector)
	if m == nil {
		c.fail("row %d (%s/%s) names unverifiable detector %q", i, r.ProductionFile, r.SymbolOrBranch, r.MutantOrDetector)
		return
	}
	if err := c.findTest(m[1], m[2]); err != nil {
		c.fail("row %d (%s/%s) detector %q: %v", i, r.ProductionFile, r.SymbolOrBranch, r.MutantOrDetector, err)
	}
}

// findTest reports whether the package directory declares the named test.
func (c *checker) findTest(pkg, name string) error {
	dir := c.path(pkg)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), filepath.Join(dir, entry.Name()), nil, 0)
		if err != nil {
			return err
		}
		for _, decl := range file.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv == nil && fn.Name.Name == name {
				return nil
			}
		}
	}
	return fmt.Errorf("no test %s in %s", name, pkg)
}

// mutationFiles maps every mutation name and detector ID in the table to the
// repo-relative files it mutates. Names and IDs share one namespace because a
// ledger row may cite either.
func (c *checker) mutationFiles() (map[string][]string, error) {
	data, err := os.ReadFile(c.path(tablePath))
	if err != nil {
		return nil, err
	}
	var table []struct {
		Name       string `json:"name"`
		Pkg        string `json:"pkg"`
		File       string `json:"file"`
		DetectorID string `json:"detectorID"`
	}
	if err := json.Unmarshal(data, &table); err != nil {
		return nil, fmt.Errorf("%s: %w", tablePath, err)
	}
	out := map[string][]string{}
	for _, m := range table {
		target := m.File
		if !strings.Contains(target, "/") {
			pkg := m.Pkg
			if pkg == "" {
				pkg = "internal/transcode"
			}
			target = path.Join(pkg, target)
		}
		for _, id := range []string{m.Name, m.DetectorID} {
			if id != "" && !slices.Contains(out[id], target) {
				out[id] = append(out[id], target)
			}
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no mutations found in %s", tablePath)
	}
	return out, nil
}

// productionFiles enumerates the ledger's whole scope. The proof and corpus
// packages are test-only and excluded.
func (c *checker) productionFiles() (map[string]bool, error) {
	out := map[string]bool{}
	for _, scan := range []string{"internal/transcode", "internal/config", "internal/proxy"} {
		err := filepath.WalkDir(c.path(scan), func(p string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(c.root, p)
			if err != nil {
				return err
			}
			rel = filepath.ToSlash(rel)
			if entry.IsDir() {
				if rel == "internal/transcode/verification" || rel == "internal/transcode/testcorpus" {
					return filepath.SkipDir
				}
				return nil
			}
			if strings.HasSuffix(rel, ".go") && !strings.HasSuffix(rel, "_test.go") {
				out[rel] = true
			}
			return nil
		})
		if err != nil {
			return out, err
		}
	}
	return out, nil
}

// checkDeclarationOnly rejects an exemption for a file that has executable
// function bodies.
func (c *checker) checkDeclarationOnly(rel string) error {
	file, err := parser.ParseFile(token.NewFileSet(), c.path(rel), nil, 0)
	if err != nil {
		return err
	}
	var found error
	ast.Inspect(file, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.FuncDecl:
			if n.Body != nil && len(n.Body.List) != 0 {
				found = fmt.Errorf("function %s has a body", n.Name.Name)
			}
		case *ast.FuncLit:
			if len(n.Body.List) != 0 {
				found = errors.New("a function literal has a body")
			}
		}
		return found == nil
	})
	return found
}

// lossKeys returns the Feature identifiers registered in lossRegistry.
func (c *checker) lossKeys() (map[string]bool, error) {
	file, err := parser.ParseFile(token.NewFileSet(), c.path(lossesPath), nil, 0)
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok {
			continue
		}
		for _, spec := range gen.Specs {
			value, ok := spec.(*ast.ValueSpec)
			if !ok || len(value.Names) != 1 || value.Names[0].Name != "lossRegistry" {
				continue
			}
			ast.Inspect(value, func(n ast.Node) bool {
				if id, ok := n.(*ast.Ident); ok && strings.HasPrefix(id.Name, "Feature") {
					out[id.Name] = true
				}
				return true
			})
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no lossRegistry entries in %s", lossesPath)
	}
	return out, nil
}
