// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package planner

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/resolve"
)

// on returns the field name with the value v for the object types, for any
// without one.
func on(name string, v resolve.Node, types ...string) *resolve.Field {
	f := &resolve.Field{Name: []byte(name), Value: v}
	for _, t := range types {
		f.OnTypeNames = append(f.OnTypeNames, []byte(t))
	}
	return f
}

// text returns a string under the key, which may be null where null is set.
func text(key string, null bool) resolve.Node {
	return &resolve.String{Path: []string{key}, Nullable: null}
}

// of returns an object under the key, which may be null, of one of the types,
// that names separates.
func of(key, types string, fs ...*resolve.Field) *resolve.Object {
	o := &resolve.Object{Path: []string{key}, Nullable: true, Fields: fs, TypeName: types, PossibleTypes: map[string]struct{}{}}
	for name := range strings.FieldsSeq(types) {
		o.PossibleTypes[name] = struct{}{}
	}
	return o
}

// TestTidy holds what becomes of fields that have one name.
func TestTidy(t *testing.T) {
	list := func(key string, item resolve.Node) resolve.Node {
		return &resolve.Array{Path: []string{key}, Nullable: true, Item: item}
	}
	constant := func(value string) resolve.Node {
		return &resolve.StaticString{Path: []string{"k"}, Value: value}
	}
	for _, tc := range []struct {
		name string
		// entity says that the object is what a request says of an entity.
		entity bool
		object *resolve.Object
		want   string
		wrong  string
	}{
		{
			name:   "names that are there once",
			object: of("", "X Y", on("a", text("a", true)), on("b", text("b", false), "X"), on("c", text("b", true), "X")),
			want:   "{a b/X! b as c/X}",
		},
		{
			name:   "a value for any type before one for some",
			object: of("", "X Y", on("a", text("a", true)), on("b", text("b", true)), on("a", text("a", true), "X")),
			want:   "{a b}",
		},
		{
			name:   "a value for some types before one for any",
			object: of("", "X Y Z", on("a", text("a", true), "Y"), on("b", text("b", true)), on("a", text("a", true))),
			want:   "{a/Y b a/X|Z}",
		},
		{
			name:   "objects for any type and for one",
			object: of("", "X Y Z", on("o", of("o", "T", on("a", text("a", true)))), on("c", text("c", true)), on("o", of("o", "T", on("b", text("b", true))), "Y")),
			want:   "{o/Y{a b} o/X|Z{a} c}",
		},
		{
			name: "three that are for more and fewer types",
			object: of("", "W X Y Z", on("o", of("o", "T", on("a", text("a", true))), "X", "Y", "Z"), on("o", of("o", "T", on("b", text("b", true))), "Y", "Z"),
				on("o", of("o", "T", on("c", text("c", true))), "Z")),
			want: "{o/X{a} o/Y{a b} o/Z{a b c}}",
		},
		{
			name: "names that come together below",
			object: of("", "X Y", on("o", of("o", "S T", on("p", of("p", "U", on("a", text("a", true)))))),
				on("o", of("o", "S T", on("p", of("p", "U", on("a", text("a", true)), on("b", text("b", true))), "S")))),
			want: "{o{p/S{a b} p/T{a}}}",
		},
		{
			name: "objects in lists",
			object: of("", "X Y", on("l", list("l", of("", "T", on("a", text("a", true))))),
				on("l", list("l", of("", "T", on("b", text("b", true)))))),
			want: "{l[{a b}]}",
		},
		{
			name: "the one of fewer types tells what an object can be",
			object: of("", "X", on("o", of("o", "S T", on("a", text("a", true), "S"), on("a", text("a", true)))),
				on("o", of("o", "T", on("b", text("b", true))))),
			want: "{o{a/S a/T b}}",
		},
		{
			name:   "a value that only some types may lack",
			object: of("", "X Y", on("a", text("a", true), "X", "Y"), on("a", text("a", false), "X")),
			want:   "{a/X! a/Y}",
		},
		{
			name:   "one constant",
			object: of("", "X Y", on("k", constant("v"), "X"), on("k", constant("v"), "X", "Y")),
			want:   "{k=v/X! k=v/Y!}",
		},
		{
			name:   "one name for different fields of a type",
			object: of("", "X Y", on("a", text("a", true), "X"), on("a", text("b", true), "X")),
			wrong:  `the engine has the field "a" in ways that do not fit: they are of the fields ["a"] and ["b"]`,
		},
		{
			name:   "one name for different fields of two types",
			object: of("", "X Y", on("a", text("a", true), "X"), on("a", text("b", true), "Y")),
			want:   "{a/X b as a/Y}",
		},
		{
			name:   "one name for an object and a value",
			object: of("", "X Y", on("a", text("a", true), "X"), on("a", of("a", "T"), "X", "Y")),
			wrong:  `the engine has the field "a" in ways that do not fit: they are of different kinds`,
		},
		{
			name:   "one name for two kinds of values",
			object: of("", "X Y", on("a", text("a", true), "X"), on("a", &resolve.Integer{Path: []string{"a"}, Nullable: true}, "X")),
			wrong:  `the engine has the field "a" in ways that do not fit: they are of different kinds`,
		},
		{
			name:   "one name for two constants",
			object: of("", "X Y", on("k", constant("v"), "X"), on("k", constant("w"), "X")),
			wrong:  `the engine has the field "k" in ways that do not fit: they are different constants`,
		},

		{
			name: "an entity with a member for each type", entity: true,
			object: of("", "X Y", on("id", text("id", false), "X", "I"), on("id", text("id", false), "Y", "I")),
			want:   "{id/X! id/I! id/Y!}",
		},
		{
			name: "one that some types lack", entity: true,
			object: of("", "X Y", on("id", text("id", true), "X", "I"), on("id", text("id", false), "Y", "I")),
			want:   "{id/X id/I id/Y!}",
		},
		{
			name: "one that is of another kind for each type", entity: true,
			object: of("", "X Y", on("id", text("id", false), "X", "I"), on("id", &resolve.Integer{Path: []string{"id"}}, "Y", "I")),
			want:   "{id/X! id/I! id/Y!}",
		},
		{
			name: "an entity with objects in it", entity: true,
			object: of("", "X Y", on("w", of("w", "W", on("k", text("k", false), "W")), "X", "I"), on("w", of("w", "W", on("l", text("l", false), "W")), "Y", "I")),
			want:   "{w/X{k/W!} w/I{k/W! l/W!} w/Y{l/W!}}",
		},
		{
			name: "an object and a value in an entity", entity: true,
			object: of("", "X Y", on("w", of("w", "W"), "X", "I"), on("w", text("w", false), "Y", "I")),
			wrong:  `the engine has the field "w" in ways that do not fit: they are of different kinds`,
		},
		{
			name: "a member for an entity of any type beside others", entity: true,
			object: of("", "X Y", on("id", text("id", false), "X"), on("id", text("id", false))),
			wrong:  `the engine has the field "id" in ways that do not fit: one of them is for an entity of any type`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tidy(tc.object, tc.entity)
			if tc.wrong != "" {
				if err == nil || err.Error() != tc.wrong {
					t.Errorf("tidy = %v, want %s", err, tc.wrong)
				}
				return
			}
			if err != nil {
				t.Fatalf("tidy = %v", err)
			}
			if got := drawn(tc.object); got != tc.want {
				t.Errorf("tidy makes it %s, want %s", got, tc.want)
			}
		})
	}
}

// TestTidyWork unites levels that each have a field for all types with the
// next level below it, and one for some types with a field of its own. What
// comes of it must grow with the levels, and not double at each of them.
func TestTidyWork(t *testing.T) {
	const levels = 60
	at := of("", "X Y", on("id", text("id", true)))
	for range levels {
		at = of("", "X Y", on("next", of("next", "X Y", at.Fields...)), on("next", of("next", "X Y", on("own", text("own", true))), "X"))
	}
	if err := tidy(at, false); err != nil {
		t.Fatal(err)
	}
	fields, seen := 0, map[*resolve.Object]bool{}
	var walk func(o *resolve.Object)
	walk = func(o *resolve.Object) {
		if seen[o] {
			return
		}
		seen[o] = true
		fields += len(o.Fields)
		for _, f := range o.Fields {
			if below := objectOf(f.Value); below != nil {
				walk(below)
			}
		}
	}
	walk(at)
	if most := 5 * levels; fields > most {
		t.Errorf("tidy leaves %d fields for %d levels, want at most %d", fields, levels, most)
	}
}

// TestTidyBounds refuses results that become too large, or take too long.
func TestTidyBounds(t *testing.T) {
	// Each level has both fields again below both of those above, so there
	// are more for one name at each of them.
	var both func(levels int) []*resolve.Field
	both = func(levels int) []*resolve.Field {
		if levels == 0 {
			return []*resolve.Field{on("id", text("id", true))}
		}
		return []*resolve.Field{on("next", of("next", "X Y", both(levels-1)...)), on("next", of("next", "X Y", both(levels-1)...), "X")}
	}
	types := make([]string, 1000)
	for i := range types {
		types[i] = fmt.Sprintf("X%03d", i)
	}
	all := strings.Join(types, " ")
	// Each of eight fields has some of its own below it, and there is a type
	// for each choice among the eight.
	choices := func(own int) (fs []*resolve.Field) {
		for i := range 8 {
			var below []*resolve.Field
			for j := range own {
				name := fmt.Sprintf("own%d_%d", i, j)
				below = append(below, on(name, text(name, true)))
			}
			var some []string
			for j, name := range types[:256] {
				if j>>i&1 == 1 {
					some = append(some, name)
				}
			}
			fs = append(fs, on("next", of("next", "Y", below...), some...))
		}
		return fs
	}
	var many []*resolve.Field
	for i := range 2000 {
		name := fmt.Sprintf("f%d", i)
		many = append(many, on(name, text(name, true), types[:600]...), on(name, text(name, true), types[400:]...))
	}
	for _, tc := range []struct {
		name   string
		object *resolve.Object
		want   string
	}{
		{"some for each choice of types", of("", all, choices(90)...), ""},
		{"more of them", of("", all, choices(110)...), "its result has more than 100000 fields once each type of object has its own"},
		{"fields below others of one name", of("", "X Y", both(9)...), ""},
		{"more levels of them", of("", "X Y", both(12)...), "it takes too long to unite the fields of the result that have one name"},
		{"fields for many types", of("", all, many[:2000]...), ""},
		{"more for many types", of("", all, many...), "it takes too long to unite the fields of the result that have one name"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tidy(tc.object, false)
			if tc.want == "" {
				if err != nil {
					t.Errorf("tidy = %v", explained(err))
				}
				return
			}
			no := (*refused)(nil)
			if !errors.As(err, &no) || no.message != messageWork || no.cause.Error() != tc.want {
				t.Errorf("tidy = %v, want %s: %s", err, messageWork, tc.want)
			}
		})
	}
}
