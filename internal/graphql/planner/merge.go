// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package planner

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"

	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/resolve"
)

// maxTidied is how much work it may take to give a result or an entity each
// name once, in looks at a field or at a type that one is for (target).
const maxTidied = 2_000_000

// errLongTidy says that a result did not have each name once within maxTidied.
var errLongTidy = errors.New("it takes too long to unite the fields of the result that have one name")

// tidy makes the object top, and all below it, have each name once, whatever
// type an object is of. The engine gives a result a field for each place that
// one has in the operation, as one on an interface and one in a fragment on
// an object type of it, and an entity one for each object type that it may be
// of. Its own step for the result is off: it copies a field with all below it
// for each object type that a fragment on an interface is for, and does so
// again in each copy. entity is set where top is what a request says of an
// entity.
//
// What a field has can differ between the types of the objects around it, at
// each level anew, so a result can have many more fields than the operation.
// These are bounded as the work is.
func tidy(top *resolve.Object, entity bool) error {
	t := &tidier{entity: entity, numbers: map[resolve.Node]int{}, united: map[string]resolve.Node{}}
	fields, done := 0, map[*resolve.Object]bool{}
	next := []*resolve.Object{top}
	for len(next) > 0 {
		o := next[len(next)-1]
		next = next[:len(next)-1]
		if done[o] {
			continue
		}
		done[o] = true
		if err := t.fold(o); errors.Is(err, errLongTidy) {
			return &refused{messageWork, errLongTidy}
		} else if err != nil {
			return err
		}
		if fields += len(o.Fields); fields > maxWritten {
			return &refused{messageWork, fmt.Errorf("its result has more than %d fields once each type of object has its own", maxWritten)}
		}
		for _, f := range o.Fields {
			if below := objectOf(f.Value); below != nil {
				next = append(next, below)
			}
		}
	}
	return nil
}

// tidier unites the fields of objects.
type tidier struct {
	entity bool
	// numbers has a number for each value that was united with others, and
	// united what became of them by the numbers. The same values meet more
	// than once, below each of those that the fields around them became.
	numbers map[resolve.Node]int
	united  map[string]resolve.Node
	looks   int
}

// look counts work.
func (t *tidier) look(n int) error {
	if t.looks += n; t.looks > maxTidied {
		return errLongTidy
	}
	return nil
}

// fold unites the fields of o that have one name and are for objects of one
// type, for these, in the place of the first.
func (t *tidier) fold(o *resolve.Object) error {
	if err := t.look(len(o.Fields)); err != nil {
		return err
	}
	at := make(map[string][]int, len(o.Fields))
	for i, f := range o.Fields {
		at[string(f.Name)] = append(at[string(f.Name)], i)
	}
	if len(at) == len(o.Fields) {
		return nil
	}
	places := make([][]*resolve.Field, len(o.Fields))
	for i, f := range o.Fields {
		same := at[string(f.Name)]
		switch {
		case len(same) == 1:
			places[i] = []*resolve.Field{f}
			continue
		case same[0] != i:
			continue
		default:
		}
		cs, err := t.classes(o, same)
		for j := 0; j < len(cs) && err == nil; j++ {
			var united *resolve.Field
			united, err = t.field(cs[j], o.Fields)
			places[cs[j].in[0]] = append(places[cs[j].in[0]], united)
		}
		if err != nil {
			return fmt.Errorf("the engine has the field %q in ways that do not fit: %w", f.Name, err)
		}
	}
	o.Fields = slices.Concat(places...)
	return nil
}

// class are the types that the same fields are for, nil for any type, with
// the places of these fields.
type class struct {
	types [][]byte
	in    []int
}

// classes returns the classes of the types that the fields of o in the places
// same are for.
func (t *tidier) classes(o *resolve.Object, same []int) ([]*class, error) {
	first := o.Fields[same[0]]
	if first.OnTypeNames == nil && !slices.ContainsFunc(same, func(i int) bool { return !alike(o.Fields[i].Value, first.Value) }) {
		// The one for any type has all that the others have.
		return []*class{{in: same[:1]}}, nil
	}
	// types are those that some of the fields name, of has the places of the
	// fields for each, and open those of the fields for any type.
	var types [][]byte
	of := map[string][]int{}
	var open []int
	for _, i := range same {
		names := o.Fields[i].OnTypeNames
		if names == nil {
			if err := t.look(1 + len(of)); err != nil {
				return nil, err
			}
			open = append(open, i)
			for on := range of {
				of[on] = append(of[on], i)
			}
			continue
		}
		if err := t.look(len(names)); err != nil {
			return nil, err
		}
		for _, name := range names {
			on := string(name)
			if of[on] == nil {
				if err := t.look(len(open)); err != nil {
					return nil, err
				}
				types, of[on] = append(types, name), slices.Clone(open)
			}
			if in := of[on]; len(in) == 0 || in[len(in)-1] != i {
				of[on] = append(in, i)
			}
		}
	}
	if len(types) == 0 {
		return []*class{{in: open}}, nil
	}
	if len(open) > 0 {
		if t.entity {
			return nil, errors.New("one of them is for an entity of any type")
		}
		for _, on := range slices.Sorted(maps.Keys(o.PossibleTypes)) {
			if of[on] == nil {
				types, of[on] = append(types, []byte(on)), open
			}
		}
	}
	var out []*class
	by := map[string]*class{}
	var key []byte
	for _, name := range types {
		in := of[string(name)]
		key = key[:0]
		for _, i := range in {
			key = number(key, i)
		}
		c := by[string(key)]
		if c == nil {
			c = &class{in: in}
			by[string(key)], out = c, append(out, c)
		}
		c.types = append(c.types, name)
	}
	return out, nil
}

// number appends n to a key made of numbers.
func number(key []byte, n int) []byte {
	return append(strconv.AppendInt(key, int64(n), 36), ' ')
}

// alike reports whether a and b are one value without others in it.
func alike(a, b resolve.Node) bool {
	return a.NodeKind() != resolve.NodeKindObject && a.NodeKind() != resolve.NodeKindArray && a.Equals(b)
}

// field returns what becomes of the fields in the places of c, for its types.
func (t *tidier) field(c *class, fields []*resolve.Field) (*resolve.Field, error) {
	first := fields[c.in[0]]
	out := &resolve.Field{Name: first.Name, Value: first.Value, OnTypeNames: c.types, Info: first.Info}
	if len(c.in) == 1 {
		return out, nil
	}
	values := make([]resolve.Node, len(c.in))
	var key []byte
	for i, at := range c.in {
		values[i] = fields[at].Value
		n, ok := t.numbers[values[i]]
		if !ok {
			n = len(t.numbers)
			t.numbers[values[i]] = n
		}
		key = number(key, n)
	}
	if one, ok := t.united[string(key)]; ok {
		out.Value = one
		return out, nil
	}
	one, err := t.unite(values)
	if err != nil {
		return nil, err
	}
	out.Value, t.united[string(key)] = one, one
	return out, nil
}

// unite returns the value that a field has for an object which each of vs is
// for, with all that one of them has. In a result it may be null where all of
// them may, for the type of the object itself says so then. In an entity,
// whose type may be that of any of them, it may be null where one may.
func (t *tidier) unite(vs []resolve.Node) (resolve.Node, error) {
	first := vs[0]
	nullable, one := first.NodeNullable(), true
	for _, v := range vs[1:] {
		if !slices.Equal(v.NodePath(), first.NodePath()) {
			return nil, fmt.Errorf("they are of the fields %q and %q", first.NodePath(), v.NodePath())
		}
		if may := v.NodeNullable(); may != nullable {
			nullable = t.entity
		}
		one = one && v.NodeKind() == first.NodeKind()
	}
	holds := func(v resolve.Node) bool {
		return v.NodeKind() == resolve.NodeKindObject || v.NodeKind() == resolve.NodeKindArray
	}
	switch {
	case !one && (!t.entity || slices.ContainsFunc(vs, holds)):
		return nil, errors.New("they are of different kinds")
	case !one:
		// Whatever the kind is, the value goes on as it came.
		return &resolve.Scalar{Path: first.NodePath(), Nullable: nullable}, nil
	default:
	}
	switch first := first.(type) {
	case *resolve.Object:
		out := *first
		out.Nullable, out.Fields = nullable, nil
		for _, v := range vs {
			o, ok := v.(*resolve.Object)
			if !ok {
				return nil, fmt.Errorf("one is a %T", v)
			}
			if err := t.look(len(o.Fields)); err != nil {
				return nil, err
			}
			out.Fields = append(out.Fields, o.Fields...)
			out.Unresolvable = out.Unresolvable || o.Unresolvable
			if len(o.PossibleTypes) < len(out.PossibleTypes) {
				out.TypeName, out.PossibleTypes, out.InaccessibleTypes = o.TypeName, o.PossibleTypes, o.InaccessibleTypes
			}
		}
		return &out, nil
	case *resolve.Array:
		out := *first
		items := make([]resolve.Node, len(vs))
		for i, v := range vs {
			a, ok := v.(*resolve.Array)
			if !ok {
				return nil, fmt.Errorf("one is a %T", v)
			}
			items[i] = a.Item
		}
		var err error
		out.Nullable = nullable
		out.Item, err = t.unite(items)
		return &out, err
	case *resolve.StaticString:
		for _, v := range vs {
			if !first.Equals(v) {
				return nil, errors.New("they are different constants")
			}
		}
		return first, nil
	default:
		return vs[slices.IndexFunc(vs, func(v resolve.Node) bool { return v.NodeNullable() == nullable })], nil
	}
}
