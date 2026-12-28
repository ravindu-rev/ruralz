// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package graphql

import (
	"bytes"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// apiOnly writes into dir, for every source file of the package in the directory
// pkg, one that has the same API and nothing behind it: its functions panic, its
// structs have their exported fields alone, and it imports what those name. It
// returns which file stands for which, as an overlay of the go command does.
func apiOnly(t *testing.T, pkg, dir string) map[string]string {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(pkg, "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	fset, files, types := token.NewFileSet(), map[string]*ast.File{}, map[string]*ast.TypeSpec{}
	for _, p := range paths {
		if strings.HasSuffix(p, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, p, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		files[p] = f
		for _, d := range f.Decls {
			if d, ok := d.(*ast.GenDecl); ok && d.Tok == token.TYPE {
				for _, s := range d.Specs {
					types[s.(*ast.TypeSpec).Name.Name] = s.(*ast.TypeSpec)
				}
			}
		}
	}
	if len(files) == 0 {
		t.Fatalf("no source files in %s", pkg)
	}

	kept := map[string]bool{} // the types that stay: the exported ones, and what the API names besides
	names := func(n ast.Node) {
		ast.Inspect(n, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok && types[id.Name] != nil {
				kept[id.Name] = true
			}
			return true
		})
	}
	for name, s := range types {
		if s.Name.IsExported() {
			kept[name] = true
		}
		if s, ok := s.Type.(*ast.StructType); ok {
			s.Fields.List = slices.DeleteFunc(s.Fields.List, func(f *ast.Field) bool { return !exported(f) })
		}
	}
	for _, f := range files {
		f.Decls = slices.DeleteFunc(f.Decls, func(d ast.Decl) bool {
			switch d := d.(type) {
			case *ast.FuncDecl:
				if !d.Name.IsExported() || d.Recv != nil && !ast.IsExported(receiver(d)) {
					return true
				}
				d.Doc, d.Body = nil, &ast.BlockStmt{List: []ast.Stmt{&ast.ExprStmt{X: &ast.CallExpr{
					Fun: ast.NewIdent("panic"), Args: []ast.Expr{&ast.BasicLit{Kind: token.STRING, Value: `"no engine"`}},
				}}}}
				names(d.Type)
			case *ast.GenDecl:
				d.Doc = nil
				if d.Tok == token.VAR {
					d.Specs = slices.DeleteFunc(d.Specs, func(s ast.Spec) bool { return !s.(*ast.ValueSpec).Names[0].IsExported() })
				}
				if d.Tok == token.VAR || d.Tok == token.CONST {
					names(d)
				}
				return d.Tok != token.IMPORT && len(d.Specs) == 0
			}
			return false
		})
	}
	for n := -1; n != len(kept); {
		n = len(kept)
		for name := range kept {
			names(types[name].Type)
		}
	}

	replaced := map[string]string{}
	for p, f := range files {
		used := map[string]bool{}
		for _, d := range f.Decls {
			if d, ok := d.(*ast.GenDecl); ok && d.Tok == token.TYPE {
				d.Specs = slices.DeleteFunc(d.Specs, func(s ast.Spec) bool { return !kept[s.(*ast.TypeSpec).Name.Name] })
			}
			ast.Inspect(d, func(n ast.Node) bool {
				if s, ok := n.(*ast.SelectorExpr); ok {
					if x, ok := s.X.(*ast.Ident); ok {
						used[x.Name] = true
					}
				}
				return true
			})
		}
		f.Decls = slices.DeleteFunc(f.Decls, func(d ast.Decl) bool {
			g, ok := d.(*ast.GenDecl)
			if ok && g.Tok == token.IMPORT {
				g.Specs = slices.DeleteFunc(g.Specs, func(s ast.Spec) bool { return !used[importName(s.(*ast.ImportSpec))] })
			}
			return ok && len(g.Specs) == 0
		})
		f.Doc, f.Comments = nil, nil
		var b bytes.Buffer
		if err := format.Node(&b, fset, f); err != nil {
			t.Fatal(err)
		}
		from, err := filepath.Abs(p)
		if err != nil {
			t.Fatal(err)
		}
		replaced[from] = filepath.Join(dir, filepath.Base(p))
		if err := os.WriteFile(replaced[from], b.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return replaced
}

// exported reports whether a field of a struct belongs to the API.
func exported(f *ast.Field) bool {
	if len(f.Names) > 0 {
		return f.Names[0].IsExported()
	}
	x := f.Type
	if s, ok := x.(*ast.StarExpr); ok {
		x = s.X
	}
	if s, ok := x.(*ast.SelectorExpr); ok {
		return s.Sel.IsExported()
	}
	id, ok := x.(*ast.Ident)
	return ok && id.IsExported()
}

// receiver returns the name of the type whose method d is.
func receiver(d *ast.FuncDecl) string {
	x := d.Recv.List[0].Type
	if s, ok := x.(*ast.StarExpr); ok {
		x = s.X
	}
	switch g := x.(type) {
	case *ast.IndexExpr:
		x = g.X
	case *ast.IndexListExpr:
		x = g.X
	}
	id, _ := x.(*ast.Ident)
	return id.Name
}

// importName returns the name by which a file calls the package it imports.
func importName(s *ast.ImportSpec) string {
	if s.Name != nil {
		return s.Name.Name
	}
	p, _ := strconv.Unquote(s.Path.Value)
	return path.Base(p)
}
