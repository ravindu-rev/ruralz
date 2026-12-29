// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package graphql

import (
	"github.com/ravindu-rev/ruralz/internal/graphql/syntax"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// Size is how large an operation is once every fragment stands where it is
// spread. Counts past MaxCount are MaxCount.
type Size struct {
	// Depth is how many levels of fields the deepest field lies in, itself
	// included. The fields below __schema and __type lie in none: how deep
	// they go is up to the schema.
	Depth int
	// Lists is how deep the fields called fields, inputFields, interfaces and
	// possibleTypes nest below __schema and __type.
	Lists int
	// Aliases counts the fields that have an alias.
	Aliases int
	// Fields counts the fields.
	Fields int
	// Introspection is set for an operation that selects __schema or
	// __type.
	Introspection bool
}

// MaxCount is where a count stops, beyond every limit. Two of them add up
// without overflow.
const MaxCount = 1<<31 - 1

// measure is the size of a selection set wherever it stands. lists is what Lists
// is if the set stands below __schema or __type.
type measure struct {
	Size
	lists int
}

// add adds the measure of a selection that stands beside those of m.
func (m *measure) add(o measure) {
	m.Depth, m.Lists, m.lists = max(m.Depth, o.Depth), max(m.Lists, o.Lists), max(m.lists, o.lists)
	m.Aliases = count(int64(m.Aliases) + int64(o.Aliases))
	m.Fields = count(int64(m.Fields) + int64(o.Fields))
	m.Introspection = m.Introspection || o.Introspection
}

// count returns n, or MaxCount for more.
func count(n int64) int { return int(min(n, MaxCount)) }

// sizer measures the selection sets of one document. It walks each fragment
// once, at its first spread, so its work is that of reading the document
// whatever the document expands to.
type sizer struct {
	document *syntax.Document
	// index has the place of each fragment of the document by its name, and
	// fragments what is known of the size of each, in their places.
	index     map[string]int32
	fragments []fragmentSize
	// mem is where the memory of the operations of the document comes from.
	mem *account
}

// fragmentSize is what is known of the size of one fragment: nothing yet, that
// its measuring is under way, or the size itself.
type fragmentSize struct {
	open bool
	done bool
	size measure
}

// newSizer returns a sizer of the selection sets of d, a document of a Bundle.
func newSizer(d *syntax.Document) *sizer {
	z, _ := newSizerWithin(d, &account{})
	return z
}

// newSizerWithin returns a sizer of the selection sets of d, a document of a
// request, which takes its memory from mem, and returns the error of that.
func newSizerWithin(d *syntax.Document, mem *account) (*sizer, error) {
	z := &sizer{document: d, mem: mem}
	n := int64(len(d.Fragments))
	if n == 0 {
		return z, nil
	}
	spare := jsonval.MapSpare(n, indexEntryBytes)
	if err := mem.Reserve(jsonval.MapSizeOf(n, indexEntryBytes) + spare + jsonval.AllocSize(n*fragmentSizeBytes, false)); err != nil {
		return nil, err
	}
	z.index, z.fragments = make(map[string]int32, n), make([]fragmentSize, n)
	for i := range d.Fragments {
		z.index[d.Fragments[i].Name] = int32(i) // No document has more than MaxTokens of them.
	}
	mem.Release(spare)
	return z, nil
}

// What a sizer takes for each fragment: an entry of its index, and a fragmentSize.
const indexEntryBytes, fragmentSizeBytes = 24, 56

// fragment returns the fragment called name and what is known of its size, or nil
// for one that the document does not define.
func (z *sizer) fragment(name string) (*syntax.Fragment, *fragmentSize) {
	i, ok := z.index[name]
	if !ok {
		return nil, nil
	}
	return &z.document.Fragments[i], &z.fragments[i]
}

// operation returns the size of the operation def. Its error is that of
// selections.
func (z *sizer) operation(def *syntax.Operation) (Size, error) {
	m, err := z.selections(def.Selections)
	return m.Size, err
}

// selections returns the measure of a selection set. Its error is an *Error for
// a spread of a fragment that is missing or spreads itself.
func (z *sizer) selections(ss []syntax.Selection) (measure, error) {
	var all measure
	for i := range ss {
		s := &ss[i]
		var of measure
		var err error
		if s.Kind == syntax.Spread {
			of, err = z.spread(s)
		} else {
			of, err = z.selections(s.Selections)
		}
		if err != nil {
			return all, err
		}
		if s.Kind == syntax.Field {
			var one measure
			one.Fields, one.Introspection = 1, isIntrospection(s.Name)
			if s.Alias != "" {
				one.Aliases = 1
			}
			switch {
			case one.Introspection:
				of.Depth, of.Lists = 0, of.lists
			case isTypeList(s.Name):
				of.lists++
			default:
			}
			of.Depth++
			of.add(one)
		}
		all.add(of)
	}
	return all, nil
}

// spread returns the measure of the fragment that s spreads.
func (z *sizer) spread(s *syntax.Selection) (measure, error) {
	fragment, f := z.fragment(s.Name)
	switch {
	case f == nil:
		return measure{}, refusal(z.document.Source, s.Offset, "a spread names a fragment that the document does not define")
	case f.open:
		return measure{}, refusal(z.document.Source, s.Offset, "a fragment spreads itself")
	case f.done:
		return f.size, nil
	default:
	}
	f.open = true
	size, err := z.selections(fragment.Selections)
	if err != nil {
		return size, err
	}
	f.open, f.done, f.size = false, true, size
	return size, nil
}

// isIntrospection reports whether a field called name reads the schema.
func isIntrospection(name string) bool { return name == "__schema" || name == "__type" }

// isTypeList reports whether a field called name, below __schema or __type, leads
// from one type to several others. No other field of a type does.
func isTypeList(name string) bool {
	switch name {
	case "fields", "inputFields", "interfaces", "possibleTypes":
		return true
	default:
		return false
	}
}

// introspects returns the offset of the first field under ss that reads the
// schema, or -1. seen says of each fragment whether it was searched before.
func (z *sizer) introspects(ss []syntax.Selection, seen []bool) int {
	for i := range ss {
		s := &ss[i]
		under := s.Selections
		switch {
		case s.Kind == syntax.Field && isIntrospection(s.Name):
			return s.Offset
		case s.Kind == syntax.Spread:
			f := z.index[s.Name]
			if seen[f] {
				continue
			}
			seen[f] = true
			under = z.document.Fragments[f].Selections
		default:
		}
		if at := z.introspects(under, seen); at >= 0 {
			return at
		}
	}
	return -1
}

// beyond returns the offset of the first field under ss that lies more than
// levels deep, or -1. It enters neither a fragment without one nor a field that
// reads the schema, so it walks each fragment once at most.
func (z *sizer) beyond(ss []syntax.Selection, levels int) int {
	for i := range ss {
		s := &ss[i]
		under, left := s.Selections, levels
		switch s.Kind {
		case syntax.Field:
			if levels == 0 {
				return s.Offset
			}
			if isIntrospection(s.Name) {
				continue
			}
			left--
		case syntax.Spread:
			fragment, f := z.fragment(s.Name)
			if f.size.Depth <= levels {
				continue
			}
			under = fragment.Selections
		default:
		}
		if at := z.beyond(under, left); at >= 0 {
			return at
		}
	}
	return -1
}

// beyondLists returns the offset of the first field under ss that isTypeList has and
// that lies in more than levels others, or -1. Only those below __schema and __type
// count, where ss itself stands if below is set. It does not enter a fragment without
// one, so it walks each fragment once at most.
func (z *sizer) beyondLists(ss []syntax.Selection, below bool, levels int) int {
	for i := range ss {
		s := &ss[i]
		under, in, left := s.Selections, below, levels
		switch {
		case s.Kind == syntax.Spread:
			fragment, f := z.fragment(s.Name)
			lists := f.size.Lists
			if below {
				lists = f.size.lists
			}
			if lists <= levels {
				continue
			}
			under = fragment.Selections
		case s.Kind != syntax.Field:
		case isIntrospection(s.Name):
			in = true
		case below && isTypeList(s.Name):
			if levels == 0 {
				return s.Offset
			}
			left--
		default:
		}
		if at := z.beyondLists(under, in, left); at >= 0 {
			return at
		}
	}
	return -1
}
