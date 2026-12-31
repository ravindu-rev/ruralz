// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package opa

import (
	"strings"

	"github.com/open-policy-agent/opa/v1/ast"
)

// patching counts a call of json.patch. OPA unfolds each value that the path of an
// operation goes through. It puts together what is unfolded at the end, and before that for
// an operation that reads there. In an array, it goes through all elements to the one of an
// index, and moves the new ones after it.
type patching struct {
	b      *budget
	source *ast.Term
	// unfolded holds the values of the source that are unfolded, with the round of that.
	// A new round begins when the elements of an array get other indexes, since an
	// unfolded one is not found then by its place in the source.
	unfolded map[ast.Value]int
	round    int
	// folds is what it takes to put together all that is unfolded, and longest is the
	// length of the longest value that a path may go through.
	folds, longest int
	// inserted holds what the operations have put somewhere, and moved how many of these
	// may be in one array.
	inserted []insertion
	moved    int
}

// insertion is a value that json.patch has put at path. It has so many parts, and was
// unfolded in that round, or never where this is 0.
type insertion struct {
	path         []*ast.Term
	parts, round int
}

const (
	// pathSteps goes down one name of a path, moveSteps moves a new element of an array, and
	// passItems is how many elements of one a step goes past.
	pathSteps, moveSteps, passItems = 8, 4, 6
	// itemSteps and memberSteps put an element of an array and a member of an object or
	// an element of a set where they were.
	itemSteps, memberSteps = 2, 18
	// showSteps writes or compares a part of a value.
	showSteps = 10
)

// patch is the cost of json.patch.
func patch(b *budget, ops []*ast.Term) {
	all, ok := ops[1].Value.(*ast.Array)
	if !ok {
		return
	}
	p := &patching{b: b, source: ops[0], unfolded: map[ast.Value]int{}, round: 1}
	b.each(all, func(t *ast.Term) bool {
		op, ok := t.Value.(ast.Object)
		if ok {
			p.operation(op)
		}
		return ok // Anything else ends the call with an error.
	})
	b.spend(p.folds)
}

// operation counts one operation of the patch.
func (p *patching) operation(op ast.Object) {
	parts := p.b.parts(op)
	path := p.b.segments(op.Get(ast.InternedTerm("path")))
	p.longest = max(p.longest, parts)
	if kind := op.Get(ast.InternedTerm("op")); kind != nil {
		switch text(kind) {
		case "test":
			// OPA writes both values for its error where they are not equal.
			p.b.spend(times(parts+p.read(path), showSteps))
			return
		case "copy", "move":
			from := p.b.segments(op.Get(ast.InternedTerm("from")))
			parts += p.read(from)
			p.longest = max(p.longest, parts)
			p.change(from)
		}
	}
	p.change(path)
	p.b.spend(parts)
	p.inserted = append(p.inserted, insertion{path: path, parts: parts})
}

// parts returns how many parts v has, which are its values and each readBytes of their
// texts.
func (b *budget) parts(v ast.Value) int {
	values, bytes := b.deep(v)
	return values + bytes/readBytes
}

// change counts how OPA goes down path, and takes away what is there or puts a value there.
func (p *patching) change(path []*ast.Term) {
	p.unfold(path)
	if n := len(path); n > 0 && isIndex(path[n-1]) {
		p.pass()
		p.moved++
		p.round++
	}
}

// unfold counts how OPA goes down path, and returns the value that the source has there, or
// nil.
func (p *patching) unfold(path []*ast.Term) *ast.Term {
	at := p.source
	for _, name := range path {
		if at != nil {
			at = p.below(at.Value, name)
		}
		if p.b.spend(pathSteps + hashSteps(name.Value)); length(name.Value) >= 0 {
			p.b.spend(p.folds) // OPA puts a set together again before it looks for such an element.
		}
		if at != nil && p.unfolded[at.Value] == p.round {
			continue
		}
		if isIndex(name) {
			p.pass()
		}
	}
	for i := range p.inserted {
		in := &p.inserted[i]
		if p.b.spend(1) && in.round != p.round && len(in.path) < len(path) && meet(in.path, path) {
			in.round = p.round
			p.fold(in.parts, memberSteps)
		}
	}
	return at
}

// pass counts how OPA goes through an array once.
func (p *patching) pass() { p.b.spend(p.longest/passItems + times(p.moved, moveSteps)) }

// fold adds n values to those that OPA puts together, each of which takes so many steps.
func (p *patching) fold(n, steps int) { p.folds = min(p.folds+times(n, steps), maxSteps+1) }

// below returns the value under name in v, a value of the source that is unfolded, or nil.
func (p *patching) below(v ast.Value, name *ast.Term) *ast.Term {
	n := length(v)
	if n < 0 {
		return nil
	}
	p.longest = max(p.longest, n)
	if p.unfolded[v] != p.round {
		p.unfolded[v] = p.round
		if _, ok := v.(*ast.Array); ok {
			p.fold(n, itemSteps)
		} else {
			p.fold(n, memberSteps)
		}
	}
	switch v := v.(type) {
	case *ast.Array:
		i, ok := ast.Number(text(name)).Int()
		if number, is := name.Value.(ast.Number); is {
			i, ok = number.Int()
		}
		if ok && i >= 0 && i < n {
			return v.Elem(i)
		}
	case ast.Object:
		return p.b.get(v, name)
	case ast.Set:
		if p.b.has(v, name) {
			return name
		}
	}
	return nil
}

// read counts how OPA puts together what is at path, and returns how many parts that has at
// most: those of the source, and what operations have put above, at or below that place.
func (p *patching) read(path []*ast.Term) int {
	parts := 0
	if at := p.unfold(path); at != nil {
		parts = p.b.parts(at.Value)
	}
	for _, in := range p.inserted {
		if p.b.spend(1) && meet(in.path, path) {
			parts = min(parts+in.parts, maxSteps+1)
		}
	}
	p.b.spend(min(p.folds, times(parts, memberSteps)))
	return parts
}

// meet reports whether one of two paths may lead through the end of the other one. An
// index may be that of any element, since operations move these.
func meet(x, y []*ast.Term) bool {
	for i := range min(len(x), len(y)) {
		if (!isIndex(x[i]) || !isIndex(y[i])) && !x[i].Equal(y[i]) {
			return false
		}
	}
	return true
}

// isIndex reports whether name may be the index of an element of an array.
func isIndex(name *ast.Term) bool {
	if _, ok := name.Value.(ast.Number); ok {
		return true
	}
	s := text(name)
	return s != "" && strings.IndexByte("0123456789+-", s[0]) >= 0
}

// segments returns the names of a path, which is an array of them or a text that separates
// them by slashes (RFC 6901). For any other value it returns none.
func (b *budget) segments(path *ast.Term) []*ast.Term {
	if path == nil {
		return nil
	}
	var out []*ast.Term
	if a, ok := path.Value.(*ast.Array); ok {
		b.each(a, func(t *ast.Term) bool { out = append(out, t); return true })
		return out
	}
	s := text(path)
	if s == "" || !b.spend(textSteps(len(s))) {
		return nil
	}
	for name := range strings.SplitSeq(strings.TrimLeft(s, "/"), "/") {
		if !b.spend(partSteps) {
			break
		}
		out = append(out, ast.StringTerm(strings.ReplaceAll(strings.ReplaceAll(name, "~1", "/"), "~0", "~")))
	}
	return out
}
