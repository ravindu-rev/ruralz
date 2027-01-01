// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"io/fs"
	"path"
	"slices"
	"strings"
)

const (
	// goroutinePackage starts the goroutines of the other packages.
	goroutinePackage = modulePath + "/internal/goroutine"
	// goroutineRule is where the rule of checkGoroutines stands.
	goroutineRule = `(docs/architecture/03-data-plane.md "Goroutines")`
)

// checkGoroutines checks that no goroutine of a binary starts without someone who takes
// its panic, which ends the whole process otherwise. packages are the parsed files of the
// repository outside of its tests, by import path. The check looks at those that a binary
// under cmd/ links, which leaves out test support and the tools of CI, and there at what
// starts a goroutine: a go statement, and Go of a sync.WaitGroup. What starts has to be a
// function of the module that begins with a deferred function that recovers, such as
// goroutine.Catch, or does nothing but call one. internal/goroutine starts such functions
// for the others. An entry of allow excuses the goroutines of one function, and one that
// excuses nothing is a finding too.
func checkGoroutines(fset *token.FileSet, packages map[string][]*ast.File, allow *startAllowlist) []finding {
	c := &startChecker{
		fset: fset, packages: packages, allow: allow,
		known: map[string]*types.Package{"sync": syncPackage()}, begins: map[string]bool{}, recovers: map[string]bool{},
	}
	for p := range packages {
		if strings.HasPrefix(p, modulePath+"/cmd/") {
			_, _ = c.Import(p)
		}
	}
	return append(c.out, allow.unused()...)
}

// syncPackage returns what the check has to know of the package sync: the type WaitGroup
// with its methods.
func syncPackage() *types.Package {
	pkg := types.NewPackage("sync", "sync")
	name := types.NewTypeName(token.NoPos, pkg, "WaitGroup", nil)
	group := types.NewNamed(name, types.NewStruct(nil, nil), nil)
	method := func(name string, params ...types.Type) {
		var in []*types.Var
		for _, t := range params {
			in = append(in, types.NewParam(token.NoPos, pkg, "", t))
		}
		recv := types.NewParam(token.NoPos, pkg, "", types.NewPointer(group))
		group.AddMethod(types.NewFunc(token.NoPos, pkg, name, types.NewSignatureType(recv, nil, nil, types.NewTuple(in...), nil, false)))
	}
	method("Add", types.Typ[types.Int])
	method("Done")
	method("Go", types.NewSignatureType(nil, nil, nil, nil, nil, false))
	method("Wait")
	pkg.Scope().Insert(name)
	pkg.MarkComplete()
	return pkg
}

// startChecker checks the packages that a binary links, each after those that it imports:
// it is the importer of their types. What is outside of the module stays unknown to it,
// sync apart, and so do the types that come from there.
type startChecker struct {
	fset     *token.FileSet
	packages map[string][]*ast.File
	allow    *startAllowlist

	// known are the packages that were checked, nil while one is.
	known map[string]*types.Package
	// begins has the functions of these packages that begin with a deferred function that
	// recovers, and recovers those that recover once they are deferred (functionName).
	begins, recovers map[string]bool
	out              []finding
}

// Import implements types.Importer.
func (c *startChecker) Import(importPath string) (*types.Package, error) {
	pkg, seen := c.known[importPath]
	files := c.packages[importPath]
	switch {
	case pkg != nil:
		return pkg, nil
	case seen:
		return nil, errors.New("an import cycle")
	case files == nil:
		return nil, errors.New("outside of the module")
	}
	c.known[importPath] = nil
	p := &startPackage{
		startChecker: c, path: importPath, functions: map[string][]*ast.FuncDecl{},
		info: &types.Info{Defs: map[*ast.Ident]types.Object{}, Uses: map[*ast.Ident]types.Object{}, Selections: map[*ast.SelectorExpr]*types.Selection{}},
	}
	// The errors are about what is outside of the module, and about the files of several
	// platforms that declare the same.
	conf := types.Config{Importer: c, Error: func(error) {}}
	pkg, _ = conf.Check(importPath, c.fset, files, p.info)
	c.known[importPath] = pkg
	p.learn(files)
	for _, f := range files {
		p.check(f)
	}
	return pkg, nil
}

// functionName returns the name that the function or method name of the package pkg has in
// the maps of a startChecker; recv is the type of its receiver, or "".
func functionName(pkg, recv, name string) string { return pkg + "." + recv + "." + name }

// startPackage is a package of a startChecker.
type startPackage struct {
	*startChecker
	path string
	info *types.Info
	// functions are the functions that the package declares, by functionName: several of one
	// name where the files of several platforms declare it.
	functions map[string][]*ast.FuncDecl
}

// learn takes the functions of files into the maps. Of those that the files of several
// platforms declare each has to hold what the maps say.
func (p *startPackage) learn(files []*ast.File) {
	for _, f := range files {
		for _, d := range f.Decls {
			if d, ok := d.(*ast.FuncDecl); ok && d.Body != nil {
				name := functionName(p.path, receiver(d), d.Name.Name)
				p.functions[name] = append(p.functions[name], d)
			}
		}
	}
	for name, decls := range p.functions {
		// Wait and Stop of a Group recover to raise the panic again.
		p.recovers[name] = (p.path != goroutinePackage || name == functionName(goroutinePackage, "", "Catch")) &&
			!slices.ContainsFunc(decls, func(d *ast.FuncDecl) bool { return !callsRecover(d.Body) })
	}
	for name := range p.functions {
		p.beginsWell(name, nil)
	}
}

// receiver returns the name of the type of d's receiver, or "".
func receiver(d *ast.FuncDecl) string {
	if d.Recv == nil || len(d.Recv.List) == 0 {
		return ""
	}
	t := d.Recv.List[0].Type
	for {
		switch x := t.(type) {
		case *ast.ParenExpr:
			t = x.X
		case *ast.StarExpr:
			t = x.X
		case *ast.IndexExpr:
			t = x.X
		case *ast.IndexListExpr:
			t = x.X
		case *ast.Ident:
			return x.Name
		default:
			return ""
		}
	}
}

// callsRecover reports whether body calls recover by itself, outside of the function
// literals in it: a deferred function takes a panic in no other way.
func callsRecover(body *ast.BlockStmt) bool {
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.CallExpr:
			if id, ok := ast.Unparen(n.Fun).(*ast.Ident); ok && id.Name == "recover" {
				found = true
			}
		}
		return !found
	})
	return found
}

// beginsWell reports whether the function name begins with a deferred function that
// recovers, in each of its declarations. within are the functions that ask for it.
func (p *startPackage) beginsWell(name string, within []string) bool {
	if known, ok := p.begins[name]; ok {
		return known
	}
	decls := p.functions[name]
	if len(decls) == 0 || slices.Contains(within, name) {
		return false
	}
	well := !slices.ContainsFunc(decls, func(d *ast.FuncDecl) bool { return !p.guarded(d.Body, append(within, name)) })
	p.begins[name] = well
	return well
}

// guarded reports whether nothing in body can panic without a recover: it begins with a
// deferred function that recovers, or its one statement makes one call, of a function that
// does. Ahead of that may stand other deferred functions and variables that take a name, a
// field or a constant. within are the functions that ask for it.
func (p *startPackage) guarded(body *ast.BlockStmt, within []string) bool {
	for i, s := range body.List {
		switch s := s.(type) {
		case *ast.DeferStmt:
			if p.takesPanic(s.Call) {
				return true
			}
			continue
		case *ast.DeclStmt:
			if d, ok := s.Decl.(*ast.GenDecl); ok && !slices.ContainsFunc(d.Specs, func(s ast.Spec) bool {
				v, ok := s.(*ast.ValueSpec)
				return ok && !plain(v.Values)
			}) {
				continue
			}
		case *ast.AssignStmt:
			if s.Tok == token.DEFINE && plain(s.Rhs) {
				continue
			}
		}
		call := p.onlyCall(s)
		return i == len(body.List)-1 && call != nil && p.beginsWell(p.called(call.Fun), within)
	}
	return false
}

// takesPanic reports whether call, once deferred, recovers.
func (p *startPackage) takesPanic(call *ast.CallExpr) bool {
	if f, ok := ast.Unparen(call.Fun).(*ast.FuncLit); ok {
		return callsRecover(f.Body)
	}
	return p.recovers[p.called(call.Fun)]
}

// plain reports whether each of values is a name, a field or a constant.
func plain(values []ast.Expr) bool {
	for _, v := range values {
		for {
			s, ok := v.(*ast.SelectorExpr)
			if !ok {
				break
			}
			v = s.X
		}
		switch v.(type) {
		case *ast.Ident, *ast.BasicLit:
		default:
			return false
		}
	}
	return true
}

// onlyCall returns the one call of a statement that is a call, or that assigns or sends what
// the call returns, and nil for another statement. What a function literal among the
// arguments calls is the business of the function that gets it.
func (p *startPackage) onlyCall(s ast.Stmt) *ast.CallExpr {
	var value ast.Expr
	switch s := s.(type) {
	case *ast.ExprStmt:
		value = s.X
	case *ast.SendStmt:
		if plain([]ast.Expr{s.Chan}) {
			value = s.Value
		}
	case *ast.AssignStmt:
		if len(s.Rhs) == 1 && plain(s.Lhs) {
			value = s.Rhs[0]
		}
	}
	call, ok := ast.Unparen(value).(*ast.CallExpr)
	if !ok {
		return nil
	}
	for _, arg := range call.Args {
		ast.Inspect(arg, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.FuncLit:
				return false
			case *ast.CallExpr:
				if _, conversion := p.object(n.Fun).(*types.TypeName); !conversion {
					call = nil
				}
			}
			return call != nil
		})
		if call == nil {
			return nil
		}
	}
	return call
}

// object returns what the name or the selector e stands for, or nil.
func (p *startPackage) object(e ast.Expr) types.Object {
	switch e := ast.Unparen(e).(type) {
	case *ast.Ident:
		return p.info.Uses[e]
	case *ast.SelectorExpr:
		return p.info.Uses[e.Sel]
	case *ast.IndexExpr:
		return p.object(e.X)
	case *ast.IndexListExpr:
		return p.object(e.X)
	}
	return nil
}

// called returns the name that the function fun has in the maps, or "".
func (p *startPackage) called(fun ast.Expr) string {
	f, ok := p.object(fun).(*types.Func)
	if !ok || f.Pkg() == nil {
		return ""
	}
	recv := ""
	if r := f.Signature().Recv(); r != nil {
		t := types.Unalias(r.Type())
		if ptr, ok := t.(*types.Pointer); ok {
			t = types.Unalias(ptr.Elem())
		}
		named, ok := t.(*types.Named)
		if !ok {
			return ""
		}
		recv = named.Obj().Name()
	}
	return functionName(f.Pkg().Path(), recv, f.Name())
}

// check looks at every place of f that starts a goroutine.
func (p *startPackage) check(f *ast.File) {
	for _, d := range f.Decls {
		function := ""
		if d, ok := d.(*ast.FuncDecl); ok {
			function = d.Name.Name
			if recv := receiver(d); recv != "" {
				function = recv + "." + function
			}
		}
		called := map[*ast.SelectorExpr]*ast.CallExpr{}
		ast.Inspect(d, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.GoStmt:
				if !p.starts(n.Call.Fun) {
					p.refuse(n.Pos(), function, "starts a goroutine that recovers no panic")
				}
			case *ast.CallExpr:
				if s, ok := ast.Unparen(n.Fun).(*ast.SelectorExpr); ok {
					called[s] = n
				}
			case *ast.SelectorExpr:
				p.checkGo(n, called[n], function)
			}
			return true
		})
	}
}

// checkGo looks at s where it may be Go of a sync.WaitGroup; call is the call of it, or nil
// where it is a value.
func (p *startPackage) checkGo(s *ast.SelectorExpr, call *ast.CallExpr, function string) {
	if s.Sel.Name != "Go" {
		return
	}
	switch obj := p.info.Uses[s.Sel]; {
	case obj == nil:
		p.refuse(s.Sel.Pos(), function, "calls a Go of a type that this check does not know, which may be a sync.WaitGroup")
	case obj.Pkg() == nil || obj.Pkg().Path() != "sync":
	case call == nil || len(call.Args) != 1:
		p.refuse(s.Sel.Pos(), function, "passes on Go of a sync.WaitGroup, whose goroutines recover no panic")
	case !p.starts(call.Args[0]):
		p.refuse(s.Sel.Pos(), function, "starts a goroutine that recovers no panic")
	}
}

// starts reports whether a goroutine may start with the function f.
func (p *startPackage) starts(f ast.Expr) bool {
	if f, ok := ast.Unparen(f).(*ast.FuncLit); ok {
		return p.guarded(f.Body, nil)
	}
	return p.beginsWell(p.called(f), nil)
}

// refuse adds a finding about what function does at pos, unless an entry excuses it.
func (p *startPackage) refuse(pos token.Pos, function, what string) {
	at := p.fset.Position(pos)
	if !p.allow.excuses(at.Filename, function) {
		p.out = append(p.out, finding{path: at.Filename, line: at.Line, msg: what + ": start it with internal/goroutine, or have it begin with a deferred goroutine.Catch " + goroutineRule})
	}
}

// startAllowlist is the functions whose goroutines may start without a recover.
type startAllowlist struct {
	// path is the file, relative to the root of the repository.
	path    string
	entries []startAllowance
}

// startAllowance excuses the goroutines that one function of a file starts.
type startAllowance struct {
	line           int
	file, function string
	used           bool
}

// loadStartAllowlist reads the "<path> <function> # <reason>" lines of the file at name below
// root, where the function is "serve", or "Conn.serve" for a method. The reason is required,
// because every entry needs maintainer review.
func loadStartAllowlist(r *repo, name string) (*startAllowlist, error) {
	a := &startAllowlist{path: name}
	data, err := r.read(name)
	if errors.Is(err, fs.ErrNotExist) {
		return a, nil
	}
	if err != nil {
		return nil, err
	}
	sc := bufio.NewScanner(bytes.NewReader(data))
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		entry, reason, _ := strings.Cut(line, "#")
		fields := strings.Fields(entry)
		if strings.TrimSpace(reason) == "" || len(fields) != 2 || path.Ext(fields[0]) != ".go" {
			return nil, fmt.Errorf("%s:%d: want \"<path> <function> # <reason>\"", name, n)
		}
		a.entries = append(a.entries, startAllowance{line: n, file: fields[0], function: fields[1]})
	}
	return a, sc.Err()
}

// excuses reports whether an entry names function of file.
func (a *startAllowlist) excuses(file, function string) bool {
	for i := range a.entries {
		if e := &a.entries[i]; e.file == file && e.function == function {
			e.used = true
			return true
		}
	}
	return false
}

// unused returns a finding for each entry that excused nothing.
func (a *startAllowlist) unused() []finding {
	var out []finding
	for _, e := range a.entries {
		if !e.used {
			out = append(out, finding{path: a.path, line: e.line, msg: fmt.Sprintf("%s of %s starts no goroutine without a recover: remove the entry", e.function, e.file)})
		}
	}
	return out
}
