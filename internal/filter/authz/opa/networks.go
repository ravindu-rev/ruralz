// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package opa

import (
	"net"

	"github.com/open-policy-agent/opa/v1/ast"
	"github.com/open-policy-agent/opa/v1/topdown"
)

// networkSteps is what it takes to read an IP address or a network, and addressSteps what
// it takes to write an address and to put it into a set.
const networkSteps, addressSteps = 20, 15

// networks returns the costs of the built-ins for IP addresses and networks.
func networks() map[string]cost {
	out := map[string]cost{"net.cidr_expand": expand, "net.cidr_merge": mergeNetworks}
	for _, name := range []string{"net.cidr_contains", "net.cidr_intersects", "net.cidr_is_valid", "net.cidr_overlap"} {
		out[name] = func(b *budget, ops []*ast.Term) {
			for _, op := range ops {
				b.spend(networkSteps + textSteps(len(text(op))))
			}
		}
	}
	return out
}

// expand counts the addresses of a network, all of which OPA writes.
func expand(b *budget, ops []*ast.Term) {
	b.spend(networkSteps + textSteps(len(text(ops[0]))))
	if _, network, err := net.ParseCIDR(text(ops[0])); err == nil {
		ones, bits := network.Mask.Size()
		b.spend(times(1<<min(bits-ones, 40), addressSteps))
	}
}

// mergeNetworks counts the networks, which OPA sorts. It takes one after the other out of
// an array for each two that it merges.
func mergeNetworks(b *budget, ops []*ast.Term) {
	n, _, all := b.lengths(ops[0].Value)
	b.spend(times(n, 2*networkSteps+addressSteps) + times(n, n)/100 + all/readBytes)
}

// matchNetworks is net.cidr_contains_matches: the pairs of an element of x and an element
// of y of which the first one contains the second one. How many pairs there are the lengths
// of x and y do not tell, so it counts each one that it puts into the set.
func matchNetworks(b *budget, ops []*ast.Term) *ast.Term {
	contains := topdown.GetBuiltin("net.cidr_contains")
	out := ast.NewSet()
	ok := b.cidrs(ops[0], func(x, i *ast.Term) bool {
		return b.cidrs(ops[1], func(y, j *ast.Term) bool {
			if !b.spend(networkSteps + textSteps(len(text(x))+len(text(y)))) {
				return false
			}
			err := contains(topdown.BuiltinContext{}, []*ast.Term{x, y}, func(in *ast.Term) error {
				if in.Value.Compare(ast.Boolean(true)) == 0 && b.spend(insertSteps+hashSteps(i.Value)+hashSteps(j.Value)) {
					out.Add(ast.ArrayTerm(i, j))
				}
				return nil
			})
			return err == nil
		})
	})
	if !ok {
		return nil
	}
	return ast.NewTerm(out)
}

// cidrs calls f for each network of an operand of net.cidr_contains_matches, with what stands
// for it in the result, until f returns false. It reports whether it came to the end. A network
// is a text, or the first element of an array.
func (b *budget) cidrs(op *ast.Term, f func(cidr, index *ast.Term) bool) bool {
	next := func(t, index *ast.Term) bool {
		if a, ok := t.Value.(*ast.Array); ok && a.Len() > 0 {
			t = a.Elem(0)
		} else if _, ok := t.Value.(ast.String); !ok {
			return false
		}
		return b.spend(1) && f(t, index)
	}
	if !b.order(op.Value) {
		return false
	}
	switch v := op.Value.(type) {
	case ast.String:
		return next(op, op)
	case *ast.Array:
		for i := range v.Len() {
			if !next(v.Elem(i), ast.InternedTerm(i)) {
				return false
			}
		}
	case ast.Set:
		return !v.Until(func(t *ast.Term) bool { return !next(t, t) })
	case ast.Object:
		return !v.Until(func(name, t *ast.Term) bool { return !next(t, name) })
	}
	return true
}
