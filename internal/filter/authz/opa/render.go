// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package opa

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"text/template"
	"text/template/parse"
	"unicode"
	"unicode/utf8"

	"github.com/open-policy-agent/opa/v1/ast"
)

// rendering is a call of strings.render_template. OPA renders with a copy of Go's package
// text/template, and the lengths of the template and its values do not tell how often it
// goes through a loop. A rendering takes Go's own package and counts as it goes: it puts
// an empty text before each part of the template, which Go then writes each time that it
// comes there. A write that returns an error ends the rendering.
type rendering struct {
	b   *budget
	out strings.Builder
	// longest is the length of the longest text so far. It counts where the template
	// compares texts.
	longest  int
	compares bool
	// calls says that a name in the template is one of a method of json.Number.
	calls bool
}

// render is strings.render_template. Where it has no result, OPA's own function has the
// error.
func render(b *budget, ops []*ast.Term) *ast.Term {
	source, ok := ops[0].Value.(ast.String)
	values, object := ops[1].Value.(ast.Object)
	if !ok || !object {
		return nil
	}
	// Go reads the template in words, which end with a space or a sign, and looks for each
	// variable among all of them.
	words := 0
	for _, c := range []byte(source) {
		if c < utf8.RuneSelf && !unicode.IsLetter(rune(c)) && !unicode.IsDigit(rune(c)) {
			words++
		}
	}
	names := strings.Count(string(source), "$")
	n, bytes := b.deep(values)
	if !b.spend(300 + len(source)/4 + 15*words + times(names, names)/16 + 20*n + bytes/4) {
		return nil
	}
	r := &rendering{b: b}
	all, err := template.New("template").Funcs(r.functions()).Parse(string(source))
	if err != nil {
		return nil
	}
	for _, t := range all.Templates() {
		if t.Tree != nil {
			r.mark(t.Root)
		}
	}
	var data map[string]any
	if ast.As(values, &data) != nil {
		return nil
	}
	r.size(data)
	if r.calls {
		// OPA's package calls no methods. So the first run has numbers without methods, and
		// only tells whether the template has a result.
		if all.Execute(r, plain(data)) != nil {
			return nil
		}
		r.out.Reset()
	}
	if all.Execute(r, data) != nil {
		return nil
	}
	return ast.StringTerm(strings.ReplaceAll(r.out.String(), "<no value>", "<undefined>"))
}

// markSteps is what a part of a template takes.
const markSteps = 15

// Write counts and keeps what the template writes.
func (r *rendering) Write(p []byte) (int, error) {
	steps := markSteps + len(p)/4
	if r.compares {
		steps += r.longest / copyBytes
	}
	if !r.b.spend(steps) {
		return 0, r.b.err()
	}
	return r.out.Write(p)
}

// mark puts empty texts into a list of a template, as many before each node as this one
// has parts.
func (r *rendering) mark(list *parse.ListNode) {
	if list == nil {
		return
	}
	empty := &parse.TextNode{NodeType: parse.NodeText}
	nodes := []parse.Node{empty}
	for _, node := range list.Nodes {
		for range r.parts(node) {
			nodes = append(nodes, empty)
		}
		nodes = append(nodes, node)
	}
	list.Nodes = nodes
}

// parts returns how many parts a node of a template has beside the nodes of its lists,
// which it marks.
func (r *rendering) parts(node parse.Node) (n int) {
	switch node := node.(type) {
	case *parse.TextNode:
		return 0 // Its own write counts.
	case *parse.ActionNode:
		return r.parts(node.Pipe)
	case *parse.IfNode:
		r.mark(node.List)
		r.mark(node.ElseList)
		return 1 + r.parts(node.Pipe)
	case *parse.WithNode:
		r.mark(node.List)
		r.mark(node.ElseList)
		return 1 + r.parts(node.Pipe)
	case *parse.RangeNode:
		r.mark(node.List)
		r.mark(node.ElseList)
		return 3 + r.parts(node.Pipe)
	case *parse.TemplateNode:
		return 10 + r.parts(node.Pipe) // Go keeps some 3 kB until it returns.
	case *parse.BreakNode, *parse.ContinueNode:
		return 5
	case *parse.PipeNode:
		if node == nil {
			return 0
		}
		for _, command := range node.Cmds {
			for _, arg := range command.Args {
				n += r.parts(arg)
			}
		}
		return n + len(node.Decl)
	case *parse.ChainNode:
		r.fields(node.Field)
		return r.parts(node.Node) + len(node.Field)
	case *parse.FieldNode:
		r.fields(node.Ident)
		return len(node.Ident)
	case *parse.VariableNode:
		r.fields(node.Ident)
		return len(node.Ident)
	case *parse.IdentifierNode:
		r.compares = r.compares || slices.Contains([]string{"eq", "ne", "lt", "le", "gt", "ge", "index"}, node.Ident)
		return 2
	default:
		return 1
	}
}

// fields looks for the names of methods among those of fields. Of the values of a template
// only numbers have methods.
func (r *rendering) fields(names []string) {
	for _, name := range names {
		r.calls = r.calls || name == "String" || name == "Int64" || name == "Float64"
	}
}

// plainNumber is a json.Number without its methods.
type plainNumber string

// plain returns v with numbers that have no methods.
func plain(v any) any {
	switch v := v.(type) {
	case json.Number:
		return plainNumber(v)
	case []any:
		out := make([]any, len(v))
		for i := range v {
			out[i] = plain(v[i])
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(v))
		for name := range v {
			out[name] = plain(v[name])
		}
		return out
	default:
		return v
	}
}

// functions returns the functions of a template that make a text. They are Go's own, which
// count their arguments first.
func (r *rendering) functions() template.FuncMap {
	counted := func(f func(args ...any) string) func(args ...any) string {
		return func(args ...any) string {
			if !r.b.spend(2 + r.size(args...)) {
				return ""
			}
			return r.made(f(args...))
		}
	}
	return template.FuncMap{
		"html": counted(template.HTMLEscaper), "js": counted(template.JSEscaper), "urlquery": counted(template.URLQueryEscaper),
		"print": counted(fmt.Sprint), "println": counted(fmt.Sprintln),
		"printf": func(format string, args ...any) string {
			widest, size := 0, 0
			for _, arg := range args {
				if i, ok := arg.(int); ok && i >= -maxPad && i <= maxPad {
					widest = max(widest, i, -i)
				}
				size += r.size(arg)
			}
			verbs, pad, indexed := r.b.verbs(format, widest)
			if indexed {
				size = times(size, verbs)
			}
			if !r.b.spend(size + pad/5) {
				return ""
			}
			return r.made(fmt.Sprintf(format, args...))
		},
	}
}

// made keeps the length of a text, where it is the longest one.
func (r *rendering) made(text string) string {
	r.longest = max(r.longest, len(text))
	return text
}

// size returns the steps to write out values, and keeps the length of their longest text.
func (r *rendering) size(values ...any) int {
	n := 0
	for _, v := range values {
		n += 5
		switch v := v.(type) {
		case string:
			n += len(r.made(v))
		case []any:
			n += r.size(v...)
		case map[string]any:
			for name, v := range v {
				n += len(r.made(name)) + r.size(v)
			}
		}
	}
	return n
}
