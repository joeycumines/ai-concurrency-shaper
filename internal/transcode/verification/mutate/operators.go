package main

import (
	"context"
	"fmt"
	"go/ast"
	"go/token"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// generatedPrefix marks operator-generated mutants.
const generatedPrefix = "gen:"

// generateMutants applies the operators to every function of the packages that
// can be dispatched. Functions that recover, and package-level variables, are
// left to the hand-written table.
// A wire package is exercised mostly through the converters, so the transcode
// tests may catch its mutants too.
func generateMutants(root string, pkgs []string) ([]*mutant, error) {
	var out []*mutant
	for _, pkg := range pkgs {
		pkg = path.Clean(filepath.ToSlash(pkg))
		entries, err := os.ReadDir(filepath.Join(root, filepath.FromSlash(pkg)))
		if err != nil {
			return nil, err
		}
		testPkg := []string{pkg}
		if strings.HasPrefix(pkg, defaultPackage+"/wire") {
			testPkg = append(testPkg, defaultPackage)
		}
		for _, entry := range entries {
			name := entry.Name()
			if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				continue
			}
			file := path.Join(pkg, name)
			src, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(file)))
			if err != nil {
				return nil, err
			}
			mutants, err := generateFile(file, src)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", file, err)
			}
			for _, m := range mutants {
				m.testPkg = testPkg
			}
			out = append(out, mutants...)
		}
	}
	return out, nil
}

func generateFile(file string, src []byte) ([]*mutant, error) {
	s, err := parseFile(src)
	if err != nil {
		return nil, err
	}
	g := &generator{source: s, file: file, seen: map[string]bool{}, wording: map[*ast.KeyValueExpr]bool{}}
	for _, decl := range s.file.Decls {
		d, ok := decl.(*ast.FuncDecl)
		if !ok || !canDispatch(d) {
			continue
		}
		g.fn = d
		g.count = map[string]int{}
		g.block(d.Body)
		ast.Inspect(d.Body, g.visit)
	}
	return g.out, nil
}

type generator struct {
	*source
	file  string
	fn    *ast.FuncDecl
	count map[string]int
	seen  map[string]bool
	out   []*mutant

	wording map[*ast.KeyValueExpr]bool
}

// emit adds the mutant that replaces src[start:end] with text.
func (g *generator) emit(op string, start, end token.Pos, text string) {
	from, to := g.offset(start), g.offset(end)
	if string(g.src[from:to]) == text {
		return
	}
	declStart, declEnd := g.offset(g.fn.Pos()), g.offset(g.fn.End())
	decl := slices.Concat(g.src[declStart:from], []byte(text), g.src[to:declEnd])
	key := declName(g.fn) + string(decl)
	if g.seen[key] {
		return
	}
	g.seen[key] = true
	nameEnd := g.offset(g.fn.Name.End()) - declStart
	g.count[op]++
	g.out = append(g.out, &mutant{
		name:    fmt.Sprintf("%s%s:%s#%d@%d", generatedPrefix, declName(g.fn), op, g.count[op], g.fset.Position(start).Line),
		file:    g.file,
		mutated: slices.Concat(g.src[:from], []byte(text), g.src[to:]),
		fn:      declName(g.fn),
		where:   declName(g.fn),
		decl:    slices.Concat(decl[:nameEnd], []byte(copyName), decl[nameEnd:]),
		compile: true,
	})
}

func (g *generator) str(n ast.Node) string { return string(g.text(n)) }

func (g *generator) visit(n ast.Node) bool {
	switch n := n.(type) {
	case *ast.CallExpr:
		return !describesError(n)
	case *ast.BlockStmt:
		g.block(n)
	case *ast.CaseClause:
		g.statements(n.Body)
		if n.List != nil {
			g.dropCase(n)
		}
	case *ast.CommClause:
		g.statements(n.Body)
	case *ast.IfStmt:
		cond := g.str(n.Cond)
		g.emit("if-negate", n.Cond.Pos(), n.Cond.End(), "!("+cond+")")
		g.emit("if-false", n.Cond.Pos(), n.Cond.End(), "false && ("+cond+")")
	case *ast.ForStmt:
		if n.Cond != nil {
			g.emit("for-skip", n.Cond.Pos(), n.Cond.End(), "false && ("+g.str(n.Cond)+")")
		}
	case *ast.BinaryExpr:
		g.binary(n)
	case *ast.UnaryExpr:
		if n.Op == token.NOT {
			g.emit("not", n.Pos(), n.End(), g.str(n.X))
		}
	case *ast.Ident:
		switch n.Name {
		case "true":
			g.emit("bool", n.Pos(), n.End(), "false")
		case "false":
			g.emit("bool", n.Pos(), n.End(), "true")
		}
	case *ast.KeyValueExpr:
		return !g.wording[n]
	case *ast.CompositeLit:
		if isErrorLiteral(n) {
			g.markWording(n)
		}
		for i, elt := range n.Elts {
			kv, ok := elt.(*ast.KeyValueExpr)
			if !ok || g.wording[kv] {
				continue
			}
			if i+1 < len(n.Elts) {
				g.emit("field", elt.Pos(), n.Elts[i+1].Pos(), "")
			} else if i > 0 {
				g.emit("field", n.Elts[i-1].End(), n.Rbrace, "")
			} else {
				g.emit("field", elt.Pos(), n.Rbrace, "")
			}
		}
	case *ast.BasicLit:
		if n.Kind == token.STRING && len(n.Value) > 2 && n.Value[0] == '"' {
			g.emit("string", n.Pos(), n.End(), `"mutated_`+n.Value[1:])
		}
	case *ast.ReturnStmt:
		g.returns(n)
	}
	return true
}

// describesError reports calls whose arguments only word an error or a panic:
// the wording is not a behaviour a test should pin.
func describesError(c *ast.CallExpr) bool {
	switch fun := c.Fun.(type) {
	case *ast.Ident:
		return fun.Name == "panic"
	case *ast.SelectorExpr:
		if x, ok := fun.X.(*ast.Ident); ok {
			return (x.Name == "fmt" && fun.Sel.Name == "Errorf") || (x.Name == "errors" && fun.Sel.Name == "New")
		}
	}
	return false
}

// markWording excludes the prose members of an error literal. Its other members
// (status, protocol, code, feature) are what the client or the breaker acts on.
func (g *generator) markWording(c *ast.CompositeLit) {
	for _, elt := range c.Elts {
		kv, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		if key, ok := kv.Key.(*ast.Ident); ok {
			switch key.Name {
			case "Message", "Detail", "Reason", "Cause":
				g.wording[kv] = true
			}
		}
	}
}

func isErrorLiteral(c *ast.CompositeLit) bool {
	id, ok := c.Type.(*ast.Ident)
	return ok && strings.HasSuffix(id.Name, "Error")
}

var binarySwaps = map[token.Token][]string{
	token.LSS: {"<="}, token.LEQ: {"<"}, token.GTR: {">="}, token.GEQ: {">"},
	token.EQL: {"!="}, token.NEQ: {"=="}, token.ADD: {"-"}, token.SUB: {"+"},
	token.LAND: {"||"}, token.LOR: {"&&"}, token.MUL: {"/"}, token.QUO: {"*"},
}

func (g *generator) binary(n *ast.BinaryExpr) {
	if n.Op == token.ADD && (isString(n.X) || isString(n.Y)) {
		return
	}
	for _, op := range binarySwaps[n.Op] {
		g.emit("op", n.OpPos, n.OpPos+token.Pos(len(n.Op.String())), op)
	}
	if n.Op == token.LAND || n.Op == token.LOR {
		g.emit("operand", n.Pos(), n.End(), "("+g.str(n.X)+")")
		g.emit("operand", n.Pos(), n.End(), "("+g.str(n.Y)+")")
	}
}

func isString(e ast.Expr) bool {
	switch e := e.(type) {
	case *ast.BasicLit:
		return e.Kind == token.STRING
	case *ast.BinaryExpr:
		return isString(e.X) || isString(e.Y)
	}
	return false
}

func (g *generator) block(b *ast.BlockStmt) { g.statements(b.List) }

func (g *generator) statements(list []ast.Stmt) {
	for i, stmt := range list {
		switch stmt := stmt.(type) {
		case *ast.ExprStmt:
			g.emit("drop", stmt.Pos(), stmt.End(), "")
		case *ast.IncDecStmt, *ast.DeferStmt, *ast.SendStmt, *ast.GoStmt:
			g.emit("drop", stmt.Pos(), stmt.End(), "")
		case *ast.AssignStmt:
			if stmt.Tok != token.DEFINE {
				g.emit("drop", stmt.Pos(), stmt.End(), "")
			}
		case *ast.IfStmt:
			if stmt.Init != nil {
				// `if err := report.Lose(...); err != nil { ... }`
				g.emit("drop", stmt.Pos(), stmt.End(), "")
			}
		case *ast.BranchStmt:
			if stmt.Tok == token.CONTINUE || stmt.Tok == token.BREAK {
				g.emit("drop", stmt.Pos(), stmt.End(), "")
			}
		}
		if i > 0 && g.appendsToSame(list[i-1], stmt) {
			g.emit("swap", list[i-1].Pos(), stmt.End(), g.str(stmt)+"\n"+g.str(list[i-1]))
		}
	}
}

// appendsToSame reports whether both statements append to one slice: only then
// does their order show.
func (g *generator) appendsToSame(a, b ast.Stmt) bool {
	x, y := appendTarget(a), appendTarget(b)
	return x != nil && y != nil && g.str(x) == g.str(y)
}

func appendTarget(s ast.Stmt) ast.Expr {
	a, ok := s.(*ast.AssignStmt)
	if !ok || len(a.Rhs) != 1 || len(a.Lhs) != 1 {
		return nil
	}
	call, ok := a.Rhs[0].(*ast.CallExpr)
	if !ok {
		return nil
	}
	if id, ok := call.Fun.(*ast.Ident); !ok || id.Name != "append" {
		return nil
	}
	return a.Lhs[0]
}

// dropCase removes one value of a case clause that lists several.
func (g *generator) dropCase(c *ast.CaseClause) {
	if len(c.List) < 2 {
		return
	}
	for i, e := range c.List {
		if i+1 < len(c.List) {
			g.emit("case", e.Pos(), c.List[i+1].Pos(), "")
		} else {
			g.emit("case", c.List[i-1].End(), e.End(), "")
		}
	}
}

// returns replaces a returned error with nil, so a failure is swallowed.
func (g *generator) returns(r *ast.ReturnStmt) {
	if len(r.Results) == 0 {
		return
	}
	last := r.Results[len(r.Results)-1]
	switch e := last.(type) {
	case *ast.Ident:
		if strings.HasSuffix(strings.ToLower(e.Name), "err") {
			g.emit("return-nil", e.Pos(), e.End(), "nil")
		}
	case *ast.CallExpr:
		if describesError(e) {
			g.emit("return-nil", e.Pos(), e.End(), "nil")
		}
	case *ast.UnaryExpr:
		if lit, ok := e.X.(*ast.CompositeLit); ok && isErrorLiteral(lit) {
			g.emit("return-nil", e.Pos(), e.End(), "nil")
		}
	}
}

// changedMutants drops the mutants of declarations whose text the package
// already had in the revision, in any of its files. A mutant that changes
// several declarations is always kept.
func changedMutants(ctx context.Context, root, rev string, mutants []*mutant) ([]*mutant, error) {
	before := map[string]map[string]string{}
	now := map[string]map[string]string{}
	var out []*mutant
	for _, m := range mutants {
		pkg := path.Dir(m.file)
		if before[pkg] == nil {
			old, err := declsAt(ctx, root, rev, pkg)
			if err != nil {
				return nil, err
			}
			before[pkg] = old
		}
		if now[m.file] == nil {
			src, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(m.file)))
			if err != nil {
				return nil, err
			}
			if now[m.file], err = declTexts(src); err != nil {
				return nil, err
			}
		}
		if m.where == "" || before[pkg][m.where] != now[m.file][m.where] {
			out = append(out, m)
		}
	}
	return out, nil
}

// declsAt returns the declarations of a package's production files in the
// revision.
func declsAt(ctx context.Context, root, rev, pkg string) (map[string]string, error) {
	names, err := output(ctx, root, "git", "ls-tree", "--name-only", rev, "./"+pkg+"/")
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for name := range strings.FieldsSeq(string(names)) {
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := output(ctx, root, "git", "show", rev+":./"+name)
		if err != nil {
			return nil, err
		}
		texts, err := declTexts(src)
		if err != nil {
			return nil, err
		}
		maps.Copy(out, texts)
	}
	return out, nil
}

func declTexts(src []byte) (map[string]string, error) {
	s, err := parseFile(src)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, decl := range s.file.Decls {
		out[declKey(decl)] = string(s.text(decl))
	}
	return out, nil
}
