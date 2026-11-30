package main

import (
	"fmt"
	"go/ast"
	"path"
	"slices"
	"strconv"
	"strings"
)

// Generated identifiers. They are ASCII and collide with nothing hand-written.
const (
	selectorFile = "zz_mutant_selector.go"
	activeVar    = "mutantSelected"
	reachFunc    = "mutantReached"
	copySuffix   = "_mutantCopy"
)

type edit struct {
	at, end int
	text    string
}

func applyEdits(src []byte, edits []edit) []byte {
	slices.SortStableFunc(edits, func(a, b edit) int { return a.at - b.at })
	var out []byte
	pos := 0
	for _, e := range edits {
		out = append(out, src[pos:e.at]...)
		out = append(out, e.text...)
		pos = e.end
	}
	return append(out, src[pos:]...)
}

// lineOwner maps a line range of a generated file to the mutant it holds.
type lineOwner struct {
	first, last int
	m           *mutant
}

// schemataFile rewrites one production file so that every mutated function
// dispatches to a copy of itself when one of its mutants is selected. Copies
// are whole functions rather than inlined blocks: inlining would turn reuse of
// a parameter or named result into shadowing.
func schemataFile(src []byte, mutants []*mutant, reachIDs map[string]int) (out []byte, owners []lineOwner, err error) {
	s, err := parseFile(src)
	if err != nil {
		return nil, nil, err
	}
	byFunc := map[string][]*mutant{}
	for _, m := range mutants {
		byFunc[m.fn] = append(byFunc[m.fn], m)
	}
	var edits []edit
	var initializers []string
	for _, decl := range s.file.Decls {
		if g, ok := decl.(*ast.GenDecl); ok {
			for _, spec := range g.Specs {
				name, lit := literalVar(g.Tok, spec)
				group := byFunc[varPrefix+name]
				if lit == nil || len(group) == 0 {
					continue
				}
				delete(byFunc, varPrefix+name)
				fn := name + copySuffix
				edits = append(edits, edit{s.offset(lit.Pos()), s.offset(lit.End()), fn + "()"})
				initializers = append(initializers, fmt.Sprintf(
					"\n\nfunc %s() %s {\n\t%s(%d)\n\tswitch %s {%s\n\t}\n\treturn %s\n}\n",
					fn, s.text(lit.Type), reachFunc, reachIDs[reachKey(group[0])], activeVar, varCases(fn, group), s.text(lit)))
			}
			continue
		}
		d, ok := decl.(*ast.FuncDecl)
		if !ok {
			continue
		}
		group := byFunc[declName(d)]
		if len(group) == 0 {
			continue
		}
		delete(byFunc, declName(d))
		dispatch, more := s.dispatcher(d, group, reachIDs)
		at := s.offset(d.Body.Lbrace) + 1
		edits = append(edits, more...)
		edits = append(edits, edit{at, at, dispatch})
	}
	for fn := range byFunc {
		return nil, nil, fmt.Errorf("function %s not found", fn)
	}
	types := s.literalTypes()
	out = applyEdits(src, edits)
	for _, initializer := range initializers {
		out = append(out, initializer...)
	}
	line := 1 + strings.Count(string(out), "\n")
	for _, m := range mutants {
		decl := strings.Replace(string(m.decl), copyName, copySuffix+strconv.Itoa(m.id), 1)
		if name, ok := strings.CutPrefix(m.fn, varPrefix); ok {
			decl = fmt.Sprintf("func %s%s%d() %s { return %s }", name, copySuffix, m.id, types[name], m.decl)
		}
		text := "\n\n" + decl + "\n"
		owners = append(owners, lineOwner{line + 2, line + strings.Count(text, "\n"), m})
		out = append(out, text...)
		line += strings.Count(text, "\n")
	}
	return out, owners, nil
}

func varCases(fn string, group []*mutant) string {
	var b strings.Builder
	for _, m := range group {
		fmt.Fprintf(&b, "\n\tcase %d:\n\t\treturn %s%d()", m.id, fn, m.id)
	}
	return b.String()
}

// literalTypes maps each dispatchable variable to its type.
func (s *source) literalTypes() map[string]string {
	out := map[string]string{}
	for _, decl := range s.file.Decls {
		if g, ok := decl.(*ast.GenDecl); ok {
			for _, spec := range g.Specs {
				if name, lit := literalVar(g.Tok, spec); lit != nil {
					out[name] = string(s.text(lit.Type))
				}
			}
		}
	}
	return out
}

func (s *source) dispatcher(d *ast.FuncDecl, group []*mutant, reachIDs map[string]int) (string, []edit) {
	var edits []edit
	name := func(f *ast.Field, prefix string) (args []string) {
		variadic := ""
		if _, ok := f.Type.(*ast.Ellipsis); ok {
			variadic = "..."
		}
		if len(f.Names) == 0 {
			id := fmt.Sprintf("%s%d", prefix, s.offset(f.Pos()))
			at := s.offset(f.Type.Pos())
			edits = append(edits, edit{at, at, id + " "})
			return []string{id + variadic}
		}
		for _, n := range f.Names {
			id := n.Name
			if id == "_" {
				id = fmt.Sprintf("%s%d", prefix, s.offset(n.Pos()))
				edits = append(edits, edit{s.offset(n.Pos()), s.offset(n.End()), id})
			}
			args = append(args, id+variadic)
		}
		return args
	}
	call := d.Name.Name
	if d.Recv != nil {
		call = name(d.Recv.List[0], "mutantRecv")[0] + "." + call
	}
	var args []string
	for _, f := range d.Type.Params.List {
		args = append(args, name(f, "mutantArg")...)
	}
	typeArgs := ""
	if d.Type.TypeParams != nil {
		var names []string
		for _, f := range d.Type.TypeParams.List {
			for _, n := range f.Names {
				names = append(names, n.Name)
			}
		}
		typeArgs = "[" + strings.Join(names, ", ") + "]"
	}
	var b strings.Builder
	fmt.Fprintf(&b, " %s(%d); switch %s {", reachFunc, reachIDs[reachKey(group[0])], activeVar)
	for _, m := range group {
		expr := fmt.Sprintf("%s%s%d%s(%s)", call, copySuffix, m.id, typeArgs, strings.Join(args, ", "))
		if d.Type.Results == nil {
			fmt.Fprintf(&b, " case %d: %s; return;", m.id, expr)
		} else {
			fmt.Fprintf(&b, " case %d: return %s;", m.id, expr)
		}
	}
	b.WriteString(" };")
	return b.String(), edits
}

// reachKey names a mutated function across packages.
func reachKey(m *mutant) string { return path.Dir(m.file) + "." + m.fn }

// selectorSource is the overlay file that chooses the active mutant. Arguments
// are scanned during package initialization, because initializers may already
// call a mutated function; the flags are registered so flag.Parse accepts them.
func selectorSource(pkg string, reaches int) string {
	return `package ` + pkg + `

import (
	mutantFlag "flag"
	mutantOS "os"
	mutantStrconv "strconv"
	mutantStrings "strings"
	mutantAtomic "sync/atomic"
)

var ` + activeVar + `, mutantTrace = mutantConfigure()

var mutantSeen [` + strconv.Itoa(reaches) + `]mutantAtomic.Bool

func mutantConfigure() (selected int, trace string) {
	if mutantFlag.Lookup("mutant") == nil {
		mutantFlag.Int("mutant", 0, "active mutant")
		mutantFlag.String("mutant-trace", "", "file recording reached functions")
	}
	for _, arg := range mutantOS.Args {
		if v, ok := mutantStrings.CutPrefix(arg, "-mutant="); ok {
			selected, _ = mutantStrconv.Atoi(v)
		}
		if v, ok := mutantStrings.CutPrefix(arg, "-mutant-trace="); ok {
			trace = v
		}
	}
	return selected, trace
}

func ` + reachFunc + `(id int) {
	if mutantTrace == "" || mutantSeen[id].Swap(true) {
		return
	}
	f, err := mutantOS.OpenFile(mutantTrace, mutantOS.O_APPEND|mutantOS.O_CREATE|mutantOS.O_WRONLY, 0o600)
	if err != nil {
		panic(err)
	}
	if _, err := f.WriteString(mutantStrconv.Itoa(id) + "\n"); err != nil {
		panic(err)
	}
	if err := f.Close(); err != nil {
		panic(err)
	}
}
`
}
