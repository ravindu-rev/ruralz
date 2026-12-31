// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package graphql

import (
	"errors"
	"slices"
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

// sizeOf counts the fields of selections that spread no fragment, one by one. lists
// is how many lists of a type they lie in below __schema or __type, or -1 for those
// that lie elsewhere, and third the offset of the first list that lies in two, or -1.
func sizeOf(ss []syntax.Selection, level, lists int) (size Size, third int) {
	third = -1
	for i := range ss {
		s, below, in, reads := &ss[i], level, lists, false
		if s.Kind == syntax.Field {
			below++
			size.Depth = max(size.Depth, below)
			size.Fields++
			if s.Alias != "" {
				size.Aliases++
			}
			reads = s.Name == "__schema" || s.Name == "__type"
			size.Introspection = size.Introspection || reads
			switch {
			case reads:
				in = max(lists, 0)
			case lists >= 0 && slices.Contains([]string{"fields", "inputFields", "interfaces", "possibleTypes"}, s.Name):
				in++
				size.Lists = max(size.Lists, in)
				if in == 3 && third < 0 {
					third = s.Offset
				}
			}
		}
		of, at := sizeOf(s.Selections, below, in)
		if !reads {
			size.Depth = max(size.Depth, of.Depth)
		}
		size.Lists = max(size.Lists, of.Lists)
		size.Fields += of.Fields
		size.Aliases += of.Aliases
		size.Introspection = size.Introspection || of.Introspection
		if third < 0 {
			third = at
		}
	}
	return size, third
}

// FuzzOperationSize: the size of an operation, which is worked out without
// expanding it, is that of the operation with every fragment in its places, so
// the limits hold after fragment expansion; and each limit lets through what
// is just as large and nothing larger. The lists of a type nest two deep at the
// most below __schema and __type, whatever these limits are.
func FuzzOperationSize(f *testing.F) {
	for _, document := range []string{
		"{ a }",
		"{ x: a { b: b } c }",
		"{ ... { ... on T { a } } ... @include(if: true) { b { c } } }",
		"{ ...F a { ...F } } fragment F on T { x: b { c } }",
		"{ ...F ...G } fragment F on T { a { ...G } } fragment G on T { b { x: c } }",
		`query Q { ...F } mutation M { b } fragment F on Query { t: __type(name: "A") { name } }`,
		"{ __type: a { __schema } }",
		"{ a { __schema { types { name } } } b { c { d } } }",
		`{ a: __type(name: "A") { ...F } b { ...F } } fragment F on T { c { d: c { __typename } } }`,
		"{ __schema { types { fields { type { interfaces { name } } } inputFields { type { possibleTypes { name } } } } } }",
		`{ __type(name: "A") { x: fields { type { ...F } } } fields { ...F } } fragment F on T { fields { a { ...G } } } fragment G on T { interfaces { name } }`,
		"{ ...Q ...Q } fragment Q on Query { __schema { ...S } __type { ...S } } fragment S on T { possibleTypes { inputFields { __type { fields { a } } } } }",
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
			size, third := sizeOf(all, 0, -1)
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
			if third >= 0 {
				var e *Error
				if err := check(limits); !errors.As(err, &e) || e.Limit != "" || e.Position != syntax.PositionOf(document, third) {
					t.Fatalf("Check(%q) = %v, want a refusal of the list at byte %d", document, err, third)
				}
				continue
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
