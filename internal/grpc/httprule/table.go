// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package httprule

import (
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor"
	"github.com/ravindu-rev/ruralz/internal/routematch"
)

// maxSegments is how many segments all templates of a table have together at
// the most.
const maxSegments = 1 << 18

// maxOverlap is how many places of the tree one path may lead to: every
// segment with both a literal and a wildcard after it may double them.
const maxOverlap = 32

// Table finds the binding of an HTTP request among those of many methods.
//
// The templates are joined into a tree, which [Table.Find] walks down once,
// at every place that a path leads to. [NewTable] keeps those few whatever
// the path is, so the time to find a binding depends on the path and not on
// the number of rules.
//
// Where several templates match a path, the first segment from the left in
// which they differ decides: a literal goes before "*", and "*" before "**".
// A template that ends goes before one that goes on with "**", which matches
// no segment too. A template with a custom verb goes before those without. A
// template that does not have the HTTP method of the request gives way to the
// next one, and a binding of the method itself goes before one of
// [AnyMethod] on the same template. A HEAD asks for the header section that a GET
// would get (https://www.rfc-editor.org/rfc/rfc9110.html#name-head): on a template
// without a binding of its own it has the one of GET.
//
// A Table does not change after NewTable and is safe for concurrent use.
type Table struct {
	bindings []*Binding
	// words numbers the literals and methods the HTTP methods, from 1.
	words, methods map[string]int32
	// nodes is the tree. Node 0 is none, and node 1 the root of the templates
	// without verb.
	nodes []node
	// child is the node after a literal, and ends the binding of an HTTP
	// method whose template ends at a node: its index plus one. The method 0
	// is AnyMethod.
	child, ends map[pair]int32
	// verbs is the root of the templates with each custom verb.
	verbs map[string]int32
}

// pair is a node and a word or an HTTP method.
type pair struct{ node, of int32 }

// wanted are the numbers of the HTTP methods whose bindings a request takes, the
// one that goes first ahead, 0 for none.
type wanted [2]int32

// node is a place in the tree: the segments that lead to it from a root.
type node struct {
	// one and rest are the nodes after "*" and "**".
	one, rest int32
	// accepts says that a template ends here.
	accepts bool
}

// Answer says whether a request has a binding, and why not.
type Answer uint8

// The answers of [Table.Find].
const (
	// Found is the answer to a request that has a binding.
	Found Answer = iota
	// NoPath is the answer to a path that no template matches.
	NoPath
	// NoMethod is the answer to a path that templates match, for other HTTP
	// methods than that of the request.
	NoMethod
)

// Find returns the binding of a request with an HTTP method, which compares
// exactly as the methods of a Route do, and a normalized path
// ([routematch.NormalizePath]). [Template.Match] of its template says what the
// variables hold. Find allocates nothing.
func (t *Table) Find(method, path string) (*Binding, Answer) {
	want := wanted{t.methods[method]}
	if method == http.MethodHead {
		want[1] = t.methods[http.MethodGet]
	}
	verb := NoPath
	if colon := strings.LastIndexByte(path, ':'); colon > strings.LastIndexByte(path, '/') {
		if root := t.verbs[path[colon+1:]]; root != 0 {
			var b *Binding
			if b, verb = t.find(root, want, path[:colon]); verb == Found {
				return b, Found
			}
		}
	}
	b, answer := t.find(1, want, path)
	if answer == NoPath {
		answer = verb
	}
	return b, answer
}

// find walks down from root.
func (t *Table) find(root int32, want wanted, path string) (*Binding, Answer) {
	// at holds the nodes that the segments so far lead to, in the order of the
	// templates. rest is the binding of a "**" that goes behind them, and
	// known says that some template matches the path for other methods.
	var a, b [maxOverlap]int32
	at, next := append(a[:0], root), b[:0]
	var rest int32
	known := false
	for i := 1; path != "/" && i <= len(path) && len(at) > 0; {
		var segment string
		segment, i = routematch.NextSegment(path, i)
		word := t.words[segment]
		next = next[:0]
		for _, n := range at {
			if word != 0 {
				if c := t.child[pair{n, word}]; c != 0 {
					next = append(next, c)
				}
			}
			if one := t.nodes[n].one; one != 0 && segment != "" {
				next = append(next, one)
			}
			if leaf := t.nodes[n].rest; leaf != 0 {
				known = true
				if e := t.end(leaf, want); e != 0 {
					// It matches whatever follows, before the nodes behind n.
					rest = e
					break
				}
			}
		}
		at, next = next, at
	}
	for _, n := range at {
		known = known || t.nodes[n].accepts || t.nodes[n].rest != 0
		e := t.end(n, want)
		if e == 0 {
			e = t.end(t.nodes[n].rest, want)
		}
		if e != 0 {
			return t.bindings[e-1], Found
		}
	}
	switch {
	case rest != 0:
		return t.bindings[rest-1], Found
	case known:
		return nil, NoMethod
	default:
		return nil, NoPath
	}
}

// end returns the binding that ends at node n for a request that wants one of
// these HTTP methods, or 0.
func (t *Table) end(n int32, want wanted) int32 {
	if !t.nodes[n].accepts {
		return 0
	}
	for _, m := range want {
		if m != 0 {
			if e := t.ends[pair{n, m}]; e != 0 {
				return e
			}
		}
	}
	return t.ends[pair{n, 0}]
}

// NewTable returns the table of bindings, which are those of the methods that
// a Route can reach. Two bindings that match the same paths with the same HTTP
// method are an [*Error] under [descriptor.CodeUnusable] that names both.
// So are templates that overlap in more ways than a table holds.
func NewTable(bindings []*Binding) (*Table, error) {
	segments := 0
	for _, b := range bindings {
		segments += 1 + len(b.template.segments)
	}
	if segments > maxSegments {
		return nil, tooMuch("have more than %d path segments", maxSegments)
	}
	b := builder{
		Table: &Table{
			bindings: bindings,
			words:    map[string]int32{}, methods: map[string]int32{},
			nodes: make([]node, 1, segments+2),
			child: map[pair]int32{}, ends: map[pair]int32{},
			verbs: map[string]int32{},
		},
		parents: make([]parent, 1, segments+2),
	}
	root := b.add(0, true)
	for i, binding := range bindings {
		at := root
		if verb := binding.template.verb; verb != "" {
			if at = b.verbs[verb]; at == 0 {
				at = b.add(0, true)
				b.verbs[verb] = at
			}
		}
		if err := b.insert(at, number(i+1), binding); err != nil {
			return nil, err
		}
	}
	if b.overlaps() {
		return nil, tooMuch("overlap in too many ways to find a method by its path")
	}
	return b.Table, nil
}

// tooMuch returns the error of bindings that no table is built for.
func tooMuch(format string, args ...any) error {
	return errcode.Wrap(descriptor.CodeUnusable, &Error{
		Msg:  "the google.api.http rules of the methods that the Route can reach " + fmt.Sprintf(format, args...),
		Hint: "narrow the path of the Route, or pin a descriptor set with fewer services",
	})
}

// number returns the index of something that maxSegments bounds.
func number(i int) int32 {
	return int32(i) //nolint:gosec // G115: far below 2^31.
}

// intern returns the number of name.
func intern(names map[string]int32, name string) int32 {
	n := names[name]
	if n == 0 {
		n = number(len(names) + 1)
		names[name] = n
	}
	return n
}

// builder is a table that is still filled.
type builder struct {
	*Table
	// parents has the parent of each node.
	parents []parent
}

// parent is the node before a node, and whether a literal leads on.
type parent struct {
	node    int32
	literal bool
}

// add adds a node after another one.
func (b *builder) add(before int32, literal bool) int32 {
	b.nodes = append(b.nodes, node{})
	b.parents = append(b.parents, parent{node: before, literal: literal})
	return number(len(b.nodes) - 1)
}

// insert adds binding, which is number i, below the node at.
func (b *builder) insert(at, i int32, binding *Binding) error {
	for _, s := range binding.template.segments {
		var next int32
		switch s.Kind {
		case One:
			if next = b.nodes[at].one; next == 0 {
				next = b.add(at, false)
				b.nodes[at].one = next
			}
		case Rest:
			if next = b.nodes[at].rest; next == 0 {
				next = b.add(0, false)
				b.nodes[at].rest = next
			}
		case Literal:
			key := pair{at, intern(b.words, s.Text)}
			if next = b.child[key]; next == 0 {
				next = b.add(at, true)
				b.child[key] = next
			}
		}
		at = next
	}
	b.nodes[at].accepts = true
	end := pair{node: at}
	if binding.httpMethod != AnyMethod {
		end.of = intern(b.methods, binding.httpMethod)
	}
	if have := b.ends[end]; have != 0 {
		return equal(b.bindings[have-1], binding)
	}
	b.ends[end] = i
	return nil
}

// equal returns the error of two bindings that match the same requests.
func equal(first, second *Binding) error {
	at := where{method: second.method, additional: second.index}
	method := second.httpMethod
	if method == AnyMethod {
		method = "every HTTP method"
	}
	return at.failHint("give each method a path of its own, or pin a descriptor set without one of them",
		"has the path template %s for %s, which matches the same paths as %s in %s",
		descriptor.Quote(second.template.text), method, descriptor.Quote(first.template.text),
		where{method: first.method, additional: first.index})
}

// overlaps reports whether some path may lead to more than maxOverlap nodes
// after some segment. Of the literals after a node a path takes one, and the
// wildcard beside it: so below a node there are at most as many nodes as
// below the literal that has the most, and those below the wildcard. The
// literals of the two sides may differ, so that there are fewer in truth.
func (b *builder) overlaps() bool {
	// most holds for each node how many nodes a path may lead to in each depth
	// below it, the node itself last. The longer of two lists takes up the
	// shorter one, so the work of all nodes together is that of their number.
	literals, wildcards := make([][]int32, len(b.nodes)), make([][]int32, len(b.nodes))
	join := func(x, y []int32, of func(x, y int32) int32) []int32 {
		if len(x) < len(y) {
			x, y = y, x
		}
		tail := x[len(x)-len(y):]
		for i := range y {
			tail[i] = of(tail[i], y[i])
		}
		return x
	}
	for n := len(b.nodes) - 1; n > 0; n-- {
		both := min(len(literals[n]), len(wildcards[n]))
		most := join(literals[n], wildcards[n], func(x, y int32) int32 { return x + y })
		if both > 0 && slices.Max(most[len(most)-both:]) > maxOverlap {
			return true
		}
		literals[n], wildcards[n] = nil, nil
		most = append(most, 1)
		switch p := b.parents[n]; {
		case p.node == 0:
		case p.literal:
			literals[p.node] = join(literals[p.node], most, func(x, y int32) int32 { return max(x, y) })
		default:
			wildcards[p.node] = most
		}
	}
	return false
}
