// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package graphql

import (
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/graphql/syntax"
)

// expand returns ss with each fragment of o in the places that spread it, or
// false where that takes more than most selections.
func expand(o *Operation, ss []syntax.Selection, most *int) ([]syntax.Selection, bool) {
	out := make([]syntax.Selection, len(ss))
	for i, s := range ss {
		if *most--; *most < 0 {
			return nil, false
		}
		if s.Kind == syntax.Spread {
			f := o.Fragment(s.Name)
			s = syntax.Selection{Kind: syntax.Inline, Name: f.On, Directives: s.Directives, Selections: f.Selections}
		}
		var ok bool
		if s.Selections, ok = expand(o, s.Selections, most); !ok {
			return nil, false
		}
		out[i] = s
	}
	return out, true
}

// sizeOf counts the fields of selections that spread no fragment, one by one.
func sizeOf(ss []syntax.Selection, level int) Size {
	var size Size
	for i := range ss {
		s, below := &ss[i], level
		if s.Kind == syntax.Field {
			below++
			size.Depth = max(size.Depth, below)
			size.Fields++
			if s.Alias != "" {
				size.Aliases++
			}
			size.Introspection = size.Introspection || s.Name == "__schema" || s.Name == "__type"
		}
		of := sizeOf(s.Selections, below)
		size.Depth = max(size.Depth, of.Depth)
		size.Fields += of.Fields
		size.Aliases += of.Aliases
		size.Introspection = size.Introspection || of.Introspection
	}
	return size
}

// FuzzOperationSize: the size of an operation, which is worked out without
// expanding it, is that of the operation with every fragment in its places, so
// the limits hold after fragment expansion; and each limit lets through what
// is just as large and nothing larger.
func FuzzOperationSize(f *testing.F) {
	for _, document := range []string{
		"{ a }",
		"{ x: a { b: b } c }",
		"{ ... { ... on T { a } } ... @include(if: true) { b { c } } }",
		"{ ...F a { ...F } } fragment F on T { x: b { c } }",
		"{ ...F ...G } fragment F on T { a { ...G } } fragment G on T { b { x: c } }",
		`query Q { ...F } mutation M { b } fragment F on Query { t: __type(name: "A") { name } }`,
		"{ __type: a { __schema } }",
		"{ ...A } fragment A on T { ...B ...B } fragment B on T { ...C ...C } fragment C on T { ...D ...D } fragment D on T { x: a }",
		strings.Repeat("{a", 13) + strings.Repeat("}", 13),
	} {
		f.Add(document)
	}
	f.Fuzz(func(t *testing.T, document string) {
		d, err := syntax.ParseExecutable(document, MaxTokens)
		if err != nil {
			return
		}
		for i := range d.Operations {
			o, err := (&Request{Query: document, OperationName: d.Operations[i].Name}).Operation()
			if err != nil {
				// It spreads a fragment that is missing, or one in itself.
				continue
			}
			most := 20_000
			all, ok := expand(o, o.Definition.Selections, &most)
			if !ok {
				continue
			}
			size := sizeOf(all, 0)
			if o.Size != size {
				t.Fatalf("the size of %q is %+v, want %+v", o.Text(), o.Size, size)
			}
			again, err := (&Request{Query: o.Text()}).Operation()
			if err != nil || again.Text() != o.Text() || again.Size != size {
				t.Fatalf("the canonical text %q reads as %+v, %v, want itself with the size %+v", o.Text(), again, err, size)
			}
			limits := Limits{MaxDepth: size.Depth, MaxAliases: size.Aliases, MaxFields: size.Fields, Introspection: size.Introspection}
			check := func(l Limits) error {
				if err := l.Check(o); err != nil {
					return err
				}
				return l.CheckFields(o)
			}
			if err := check(limits); err != nil {
				t.Fatalf("%q is refused at its own size %+v: %v", o.Text(), size, err)
			}
			for name, lower := range map[string]func(*Limits){
				"depth":   func(l *Limits) { l.MaxDepth-- },
				"aliases": func(l *Limits) { l.MaxAliases-- },
				"fields":  func(l *Limits) { l.MaxFields-- },
			} {
				l := limits
				if lower(&l); check(l) == nil {
					t.Fatalf("%q of the size %+v passes a limit on its %s of one less", o.Text(), size, name)
				}
			}
			limits.Introspection = false
			if err := check(limits); (err != nil) != size.Introspection {
				t.Fatalf("Check(%q) = %v without introspection, want a refusal: %t", o.Text(), err, size.Introspection)
			}
		}
	})
}
