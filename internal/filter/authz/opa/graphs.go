// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package opa

import (
	"slices"

	"github.com/open-policy-agent/opa/v1/ast"
	"github.com/open-policy-agent/opa/v1/topdown"
)

// graphs returns the functions of the built-ins for graphs. A graph is an object that has
// under the name of each node an array or a set of its neighbors.
func graphs() map[string]own {
	return map[string]own{"graph.reachable": reachable, "graph.reachable_paths": reachablePaths}
}

// nodes calls f for the nodes of an array or a set. OPA takes none from any other value.
func (b *budget) nodes(v ast.Value, f func(node *ast.Term) bool) {
	if _, ok := v.(ast.Object); !ok {
		b.each(v, f)
	}
}

// isList reports whether v is an array or a set.
func isList(v ast.Value) bool {
	_, object := v.(ast.Object)
	return length(v) >= 0 && !object
}

// reachable is graph.reachable: the nodes of the graph to which a way leads from the nodes
// of the second operand, and these.
func reachable(b *budget, ops []*ast.Term) *ast.Term {
	graph, ok := ops[0].Value.(ast.Object)
	if !ok || !isList(ops[1].Value) {
		return nil
	}
	var queue []*ast.Term
	queued, reached := ast.NewSet(), ast.NewSet()
	enqueue := func(node *ast.Term) bool {
		if !b.has(queued, node) && b.spend(insertSteps) {
			queued.Add(node)
			queue = append(queue, node)
		}
		return true
	}
	b.nodes(ops[1].Value, enqueue)
	for i := 0; i < len(queue) && b.err() == nil; i++ {
		if neighbors := b.get(graph, queue[i]); neighbors != nil && b.spend(insertSteps) {
			reached.Add(queue[i])
			b.nodes(neighbors.Value, enqueue)
		}
	}
	return ast.NewTerm(reached)
}

// reachablePaths is graph.reachable_paths: the paths from the nodes of the second operand
// as far as they lead without a node that is there twice.
func reachablePaths(b *budget, ops []*ast.Term) *ast.Term {
	graph, ok := ops[0].Value.(ast.Object)
	if !ok || !isList(ops[1].Value) {
		return nil
	}
	out := ast.NewSet()
	b.nodes(ops[1].Value, func(node *ast.Term) bool {
		path := []*ast.Term{node}
		switch neighbors := b.get(graph, node); {
		case neighbors == nil:
		case !isList(neighbors.Value) || length(neighbors.Value) == 0:
			b.addPath(out, path)
		default:
			b.nodes(neighbors.Value, func(next *ast.Term) bool {
				b.follow(graph, next, path, out)
				return b.err() == nil
			})
		}
		return b.err() == nil
	})
	return ast.NewTerm(out)
}

// follow adds the paths to out that go on with node after path.
func (b *budget) follow(graph ast.Object, node *ast.Term, path []*ast.Term, out ast.Set) {
	neighbors := b.get(graph, node)
	if neighbors == nil {
		b.addPath(out, path)
		return
	}
	path = append(path, node)
	if !isList(neighbors.Value) || length(neighbors.Value) == 0 {
		b.addPath(out, path)
		return
	}
	b.nodes(neighbors.Value, func(next *ast.Term) bool {
		if slices.ContainsFunc(path, func(t *ast.Term) bool { return b.equal(t, next) }) {
			b.addPath(out, path)
		} else {
			b.follow(graph, next, path, out)
		}
		return b.err() == nil
	})
}

// addPath puts a copy of path into out.
func (b *budget) addPath(out ast.Set, path []*ast.Term) {
	steps := insertSteps
	for _, node := range path {
		steps += elementSteps + hashSteps(node.Value)
	}
	if b.spend(steps) {
		out.Add(ast.ArrayTerm(slices.Clone(path)...))
	}
}

// walker hands the evaluation each value that walk goes through, with its path.
type walker struct {
	b    *budget
	iter func(*ast.Term) error
}

// newPairSteps makes a pair of a path and a value, and nextPairSteps puts another value into
// one.
const newPairSteps, nextPairSteps = 12, 4

// walk is the built-in of that name. It gives the evaluation one value after the other. The
// second operand is what the evaluation compares each with, [path, value]. Where the path
// there is of no use, walk makes none, and where it has names, walk goes only there.
func walk(bctx topdown.BuiltinContext, ops []*ast.Term, iter func(*ast.Term) error) error {
	w := walker{b: bctx.Cancel.(*budget), iter: iter}
	w.b.spend(callSteps)
	var names []*ast.Term
	if len(ops) == 2 {
		if pair, ok := ops[1].Value.(*ast.Array); ok && pair.Len() == 2 { //nolint:gosec // G602: ops has two elements here.
			switch path := pair.Elem(0).Value.(type) {
			case ast.Var:
				if path.IsWildcard() {
					return w.values(ast.ArrayTerm(ast.InternedEmptyArray, ops[0]), ops[0])
				}
			case *ast.Array:
				w.b.each(path, func(t *ast.Term) bool { names = append(names, t); return true })
			}
		}
	}
	return w.pairs(names, nil, ops[0])
}

// give hands t to the evaluation after so many steps, unless the budget has ended.
func (w walker) give(t *ast.Term, steps int) error {
	if w.b.spend(steps); w.b.err() != nil {
		return topdown.Halt{Err: w.b.err()}
	}
	return w.iter(t)
}

// values goes through v. It gives the term pair each time, with another value in it.
func (w walker) values(pair, v *ast.Term) error {
	pair.Value.(*ast.Array).Set(1, v)
	if err := w.give(pair, nextPairSteps); err != nil || length(v.Value) <= 0 {
		return err
	}
	return w.under(v.Value, func(_, value *ast.Term) error { return w.values(pair, value) })
}

// pairs goes through v, to which path leads. It gives nothing before it has gone through
// all names, of which a variable is any name.
func (w walker) pairs(names, path []*ast.Term, v *ast.Term) error {
	if len(names) == 0 {
		err := w.give(ast.ArrayTerm(ast.ArrayTerm(path...), v), newPairSteps+times(len(path), elementSteps))
		if err != nil || length(v.Value) <= 0 {
			return err
		}
		return w.under(v.Value, func(name, value *ast.Term) error { return w.pairs(nil, with(path, name), value) })
	}
	name, names := names[0], names[1:]
	if !name.IsGround() {
		return w.under(v.Value, func(name, value *ast.Term) error { return w.pairs(names, with(path, name), value) })
	}
	if w.b.deep(name.Value); w.b.err() != nil {
		return topdown.Halt{Err: w.b.err()}
	}
	if value := v.Get(name); value != nil {
		return w.pairs(names, with(path, name), value)
	}
	return nil
}

// with returns path and one more name, in an array of its own.
func with(path []*ast.Term, name *ast.Term) []*ast.Term {
	out := make([]*ast.Term, len(path)+1)
	copy(out, path)
	out[len(path)] = name
	return out
}

// under calls f for all that is in v, with its name there.
func (w walker) under(v ast.Value, f func(name, value *ast.Term) error) (err error) {
	step := func(name, value *ast.Term) bool {
		if w.b.spend(findSteps); w.b.err() != nil {
			err = topdown.Halt{Err: w.b.err()}
		} else {
			err = f(name, value)
		}
		return err != nil
	}
	if !w.b.order(v) {
		return topdown.Halt{Err: w.b.err()}
	}
	switch v := v.(type) {
	case *ast.Array:
		for i := range v.Len() {
			if step(ast.InternedTerm(i), v.Elem(i)) {
				break
			}
		}
	case ast.Object:
		v.Until(step)
	case ast.Set:
		v.Until(func(t *ast.Term) bool { return step(t, t) })
	}
	return err
}
