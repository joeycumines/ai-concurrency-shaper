package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"strings"
)

// shadowSurface holds the JSON field names and string constants modeled by a
// wire shadow Go package.
type shadowSurface struct {
	structs map[string]map[string]bool // Go struct name -> set of JSON field names
	consts  map[string]bool            // string literal values declared as consts
}

func loadShadow(root, pkgRel string) (*shadowSurface, error) {
	dir := filepath.Join(root, filepath.FromSlash(pkgRel))
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read shadow %s: %w", pkgRel, err)
	}
	fset := token.NewFileSet()
	surf := &shadowSurface{
		structs: map[string]map[string]bool{},
		consts:  map[string]bool{},
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, filepath.Join(dir, entry.Name()), nil, 0)
		if err != nil {
			return nil, fmt.Errorf("parse %s/%s: %w", pkgRel, entry.Name(), err)
		}
		for _, decl := range file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok {
				continue
			}
			for _, spec := range gen.Specs {
				switch s := spec.(type) {
				case *ast.TypeSpec:
					if st, ok := s.Type.(*ast.StructType); ok {
						fields := surf.structs[s.Name.Name]
						if fields == nil {
							fields = map[string]bool{}
							surf.structs[s.Name.Name] = fields
						}
						collectStructFields(st, fields)
					}
				case *ast.ValueSpec:
					if gen.Tok == token.CONST {
						for _, val := range s.Values {
							if lit, ok := val.(*ast.BasicLit); ok && lit.Kind == token.STRING {
								raw := strings.Trim(lit.Value, `"`+"`")
								if raw != "" {
									surf.consts[raw] = true
								}
							}
						}
					}
				}
			}
		}
	}
	return surf, nil
}

func collectStructFields(st *ast.StructType, out map[string]bool) {
	if st.Fields == nil {
		return
	}
	for _, field := range st.Fields.List {
		if field.Tag == nil {
			continue
		}
		tag := reflect.StructTag(strings.Trim(field.Tag.Value, "`"))
		jsonTag := tag.Get("json")
		if jsonTag == "" || jsonTag == "-" {
			continue
		}
		name, _, _ := strings.Cut(jsonTag, ",")
		if name != "" && name != "-" {
			out[name] = true
		}
	}
}

func (s *shadowSurface) hasField(structNames []string, jsonField string) bool {
	for _, name := range structNames {
		if fields, ok := s.structs[name]; ok && fields[jsonField] {
			return true
		}
	}
	return false
}

func (s *shadowSurface) hasAnyField(jsonField string) bool {
	for _, fields := range s.structs {
		if fields[jsonField] {
			return true
		}
	}
	return false
}
