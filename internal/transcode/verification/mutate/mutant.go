package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// mutation is one row of the hand-written table: a textual replacement inside
// one named declaration.
type mutation struct {
	Name       string `json:"name"`
	Pkg        string `json:"pkg,omitempty"` // repo-relative; defaults to internal/transcode
	File       string `json:"file"`          // relative to Pkg, or repo-relative when it contains a slash
	Scope      string `json:"scope,omitempty"`
	From       string `json:"from"`
	To         string `json:"to"`
	Detector   string `json:"detector,omitempty"` // the only test that may catch it
	DetectorID string `json:"detectorID,omitempty"`
}

const defaultPackage = "internal/transcode"

func (m mutation) packagePath() string {
	if m.Pkg == "" {
		return defaultPackage
	}
	return m.Pkg
}

func (m mutation) sourcePath() string {
	if strings.Contains(m.File, "/") {
		return m.File
	}
	return path.Join(m.packagePath(), m.File)
}

// apply returns src with the mutation's single target replaced. A target that
// is missing or ambiguous within its scope is an error: replacing whichever
// occurrence comes first would mutate code the mutation does not name.
func (m mutation) apply(src []byte) ([]byte, error) {
	start, end := 0, len(src)
	if m.Scope != "" {
		var err error
		if start, end, err = declarationRange(src, m.Scope); err != nil {
			return nil, fmt.Errorf("mutation %s in %s: %w", m.Name, m.File, err)
		}
	}
	if n := bytes.Count(src[start:end], []byte(m.From)); n != 1 {
		return nil, fmt.Errorf("mutation %s target found %d times in %s %s, want exactly 1", m.Name, n, m.File, m.Scope)
	}
	at := start + bytes.Index(src[start:end], []byte(m.From))
	out := slices.Concat(src[:at], []byte(m.To), src[at+len(m.From):])
	if bytes.Equal(out, src) {
		return nil, fmt.Errorf("mutation %s does not change %s", m.Name, m.File)
	}
	return out, nil
}

func loadTable(name string) ([]mutation, error) {
	data, err := os.ReadFile(name)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var out []mutation
	if err := dec.Decode(&out); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return out, nil
}

// mutant is a mutated production file, whatever produced it.
type mutant struct {
	id      int
	name    string
	file    string // repo-relative
	testPkg []string
	only    string // the only test that may catch it
	mutated []byte

	// fn is the mutated function, or "var name" for a variable initialized by
	// a composite literal. It is "" when the change is confined to neither.
	fn      string
	decl    []byte // the mutated function declaration or literal
	where   string // the changed declaration, "" when several changed
	compile bool   // false once the compiler rejected it
	reason  string // what the compiler said
}

// digest identifies the change itself, independent of its name and id, and for
// a change confined to one declaration of the rest of its file.
func (m *mutant) digest() string {
	body := m.mutated
	if m.fn != "" {
		body = m.decl
	}
	sum := sha256.Sum256(slices.Concat([]byte(m.file), []byte{0}, []byte(m.fn), []byte{0}, body))
	return hex.EncodeToString(sum[:])
}

func tableMutants(root string, table []mutation) ([]*mutant, error) {
	var out []*mutant
	seen := map[string]string{}
	for _, row := range table {
		src, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(row.sourcePath())))
		if err != nil {
			return nil, err
		}
		mutated, err := row.apply(src)
		if err != nil {
			return nil, err
		}
		m := &mutant{name: row.Name, file: row.sourcePath(), testPkg: []string{row.packagePath()}, only: row.Detector, mutated: mutated, compile: true}
		if err := m.locate(src); err != nil {
			return nil, err
		}
		if prior, ok := seen[m.digest()]; ok {
			return nil, fmt.Errorf("mutation %s duplicates %s", row.Name, prior)
		}
		seen[m.digest()] = row.Name
		out = append(out, m)
	}
	return out, nil
}

// locate decides whether the change is confined to the body of one function
// or to one variable's composite literal.
func (m *mutant) locate(original []byte) error {
	before, err := parseFile(original)
	if err != nil {
		return err
	}
	after, err := parseFile(m.mutated)
	if err != nil {
		return fmt.Errorf("mutant %s: %w", m.name, err)
	}
	if len(before.file.Decls) != len(after.file.Decls) {
		return nil
	}
	changed := -1
	for i := range before.file.Decls {
		b, a := before.text(before.file.Decls[i]), after.text(after.file.Decls[i])
		if bytes.Equal(a, b) {
			continue
		}
		if changed >= 0 {
			return nil
		}
		changed = i
	}
	if changed < 0 {
		return nil
	}
	m.where = declKey(before.file.Decls[changed])
	if bg, ok := before.file.Decls[changed].(*ast.GenDecl); ok {
		if ag, ok := after.file.Decls[changed].(*ast.GenDecl); ok {
			m.locateVar(before, bg, after, ag)
		}
		return nil
	}
	bd, ok := before.file.Decls[changed].(*ast.FuncDecl)
	if !ok {
		return nil
	}
	ad, ok := after.file.Decls[changed].(*ast.FuncDecl)
	if !ok || !canDispatch(bd) || ad.Body == nil || callsRecover(ad.Body) {
		return nil
	}
	if !bytes.Equal(before.header(bd), after.header(ad)) {
		return nil
	}
	m.fn = declName(bd)
	m.decl = after.renamed(ad)
	return nil
}

// declKey names a top-level declaration for -changed. A grouped declaration is
// one key: its specs may depend on each other (iota).
func declKey(decl ast.Decl) string {
	switch d := decl.(type) {
	case *ast.FuncDecl:
		return declName(d)
	case *ast.GenDecl:
		var names []string
		for _, spec := range d.Specs {
			switch spec := spec.(type) {
			case *ast.TypeSpec:
				names = append(names, spec.Name.Name)
			case *ast.ValueSpec:
				for _, name := range spec.Names {
					names = append(names, name.Name)
				}
			}
		}
		return d.Tok.String() + " " + strings.Join(names, ",")
	}
	return ""
}

func (m *mutant) locateVar(before *source, b *ast.GenDecl, after *source, a *ast.GenDecl) {
	if len(a.Specs) != len(b.Specs) {
		return
	}
	for i := range b.Specs {
		if bytes.Equal(before.text(b.Specs[i]), after.text(a.Specs[i])) {
			continue
		}
		bn, bl := literalVar(b.Tok, b.Specs[i])
		an, al := literalVar(a.Tok, a.Specs[i])
		if bl == nil || al == nil || an != bn || m.fn != "" || !bytes.Equal(before.text(bl.Type), after.text(al.Type)) {
			m.fn, m.decl = "", nil
			return
		}
		m.fn, m.decl = varPrefix+bn, after.text(al)
	}
}

const varPrefix = "var "

// literalVar returns a variable initialized by a typed composite literal.
func literalVar(tok token.Token, spec ast.Spec) (string, *ast.CompositeLit) {
	v, ok := spec.(*ast.ValueSpec)
	if !ok || tok != token.VAR || len(v.Names) != 1 || len(v.Values) != 1 || v.Type != nil || v.Names[0].Name == "_" {
		return "", nil
	}
	lit, ok := v.Values[0].(*ast.CompositeLit)
	if !ok || lit.Type == nil {
		return "", nil
	}
	if array, ok := lit.Type.(*ast.ArrayType); ok {
		if _, ok := array.Len.(*ast.Ellipsis); ok {
			return "", nil
		}
	}
	return v.Names[0].Name, lit
}

// source is a parsed file with its bytes.
type source struct {
	src  []byte
	fset *token.FileSet
	file *ast.File
}

func parseFile(src []byte) (*source, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "", src, parser.SkipObjectResolution)
	if err != nil {
		return nil, err
	}
	return &source{src: src, fset: fset, file: file}, nil
}

func (s *source) offset(p token.Pos) int { return s.fset.Position(p).Offset }

func (s *source) text(n ast.Node) []byte { return s.src[s.offset(n.Pos()):s.offset(n.End())] }

func (s *source) header(d *ast.FuncDecl) []byte {
	return s.src[s.offset(d.Pos()):s.offset(d.Body.Lbrace)]
}

// copyName marks where the mutant's id belongs in a renamed declaration.
const copyName = "\x00"

// renamed returns the declaration with a placeholder after its name.
func (s *source) renamed(d *ast.FuncDecl) []byte {
	end := s.offset(d.Name.End())
	return slices.Concat(s.src[s.offset(d.Pos()):end], []byte(copyName), s.src[end:s.offset(d.End())])
}

// canDispatch reports whether a function can be replaced by a call to a copy of
// itself. recover only works in the function the defer names, and init and main
// are not callable.
func canDispatch(d *ast.FuncDecl) bool {
	if d.Body == nil || d.Name.Name == "_" {
		return false
	}
	if d.Recv == nil && (d.Name.Name == "init" || d.Name.Name == "main") {
		return false
	}
	return !callsRecover(d.Body)
}

func callsRecover(body *ast.BlockStmt) bool {
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.CallExpr:
			if id, ok := n.Fun.(*ast.Ident); ok && id.Name == "recover" {
				found = true
			}
		}
		return !found
	})
	return found
}

// declName is "Func" or "Type.Method".
func declName(d *ast.FuncDecl) string {
	if d.Recv == nil || len(d.Recv.List) == 0 {
		return d.Name.Name
	}
	typ := d.Recv.List[0].Type
	for {
		switch t := typ.(type) {
		case *ast.StarExpr:
			typ = t.X
		case *ast.ParenExpr:
			typ = t.X
		case *ast.IndexExpr:
			typ = t.X
		case *ast.IndexListExpr:
			typ = t.X
		case *ast.Ident:
			return t.Name + "." + d.Name.Name
		default:
			return d.Name.Name
		}
	}
}

// declarationRange returns the byte range of the named top-level declaration.
func declarationRange(src []byte, scope string) (start, end int, err error) {
	s, err := parseFile(src)
	if err != nil {
		return 0, 0, err
	}
	var found []ast.Node
	for _, decl := range s.file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if declName(d) == scope {
				found = append(found, d)
			}
		case *ast.GenDecl:
			for _, spec := range d.Specs {
				switch spec := spec.(type) {
				case *ast.TypeSpec:
					if spec.Name.Name == scope {
						found = append(found, spec)
					}
				case *ast.ValueSpec:
					for _, name := range spec.Names {
						if name.Name == scope {
							found = append(found, spec)
						}
					}
				}
			}
		}
	}
	if len(found) != 1 {
		return 0, 0, fmt.Errorf("declaration %q found %d times", scope, len(found))
	}
	return s.offset(found[0].Pos()), s.offset(found[0].End()), nil
}
