// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package graphql

import "github.com/ravindu-rev/ruralz/internal/graphql/syntax"

// Size is how large an operation is once every fragment stands where it is
// spread. Counts past MaxCount are MaxCount.
type Size struct {
	// Depth is how many levels of fields the deepest field lies in, itself
	// included.
	Depth int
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

// add adds the size of a selection that stands beside those of s.
func (s *Size) add(o Size) {
	s.Depth = max(s.Depth, o.Depth)
	s.Aliases = count(int64(s.Aliases) + int64(o.Aliases))
	s.Fields = count(int64(s.Fields) + int64(o.Fields))
	s.Introspection = s.Introspection || o.Introspection
}

// count returns n, or MaxCount for more.
func count(n int64) int { return int(min(n, MaxCount)) }

// sizer measures the selection sets of one document. It walks each fragment
// once, at its first spread, so its work is that of reading the document
// whatever the document expands to.
type sizer struct {
	document  *syntax.Document
	fragments map[string]*fragmentSize
}

// fragmentSize is one fragment and what is known of its size: nothing yet,
// that its measuring is under way, or the size itself.
type fragmentSize struct {
	fragment *syntax.Fragment
	open     bool
	done     bool
	size     Size
}

// newSizer returns a sizer of the selection sets of d.
func newSizer(d *syntax.Document) *sizer {
	z := &sizer{document: d, fragments: make(map[string]*fragmentSize, len(d.Fragments))}
	for i := range d.Fragments {
		z.fragments[d.Fragments[i].Name] = &fragmentSize{fragment: &d.Fragments[i]}
	}
	return z
}

// selections returns the size of a selection set. Its error is an *Error for
// a spread of a fragment that is missing or spreads itself.
func (z *sizer) selections(ss []syntax.Selection) (Size, error) {
	var size Size
	for i := range ss {
		s := &ss[i]
		var of Size
		var err error
		if s.Kind == syntax.Spread {
			of, err = z.spread(s)
		} else {
			of, err = z.selections(s.Selections)
		}
		if err != nil {
			return size, err
		}
		if s.Kind == syntax.Field {
			one := Size{Fields: 1, Introspection: isIntrospection(s.Name)}
			if s.Alias != "" {
				one.Aliases = 1
			}
			of.Depth++
			of.add(one)
		}
		size.add(of)
	}
	return size, nil
}

// spread returns the size of the fragment that s spreads.
func (z *sizer) spread(s *syntax.Selection) (Size, error) {
	f := z.fragments[s.Name]
	switch {
	case f == nil:
		return Size{}, refusal(z.document.Source, s.Offset, "a spread names a fragment that the document does not define")
	case f.open:
		return Size{}, refusal(z.document.Source, s.Offset, "a fragment spreads itself")
	case f.done:
		return f.size, nil
	default:
	}
	f.open = true
	size, err := z.selections(f.fragment.Selections)
	if err != nil {
		return size, err
	}
	f.open, f.done, f.size = false, true, size
	return size, nil
}

// isIntrospection reports whether a field called name reads the schema.
func isIntrospection(name string) bool { return name == "__schema" || name == "__type" }

// introspects returns the offset of the first field under ss that reads the
// schema, or -1. seen holds the fragments searched before.
func (z *sizer) introspects(ss []syntax.Selection, seen map[string]bool) int {
	for i := range ss {
		s := &ss[i]
		under := s.Selections
		switch {
		case s.Kind == syntax.Field && isIntrospection(s.Name):
			return s.Offset
		case s.Kind == syntax.Spread:
			if seen[s.Name] {
				continue
			}
			seen[s.Name] = true
			under = z.fragments[s.Name].fragment.Selections
		default:
		}
		if at := z.introspects(under, seen); at >= 0 {
			return at
		}
	}
	return -1
}

// beyond returns the offset of the first field under ss that lies more than
// levels deep, or -1. It enters no fragment without one, so it walks each
// fragment once at most.
func (z *sizer) beyond(ss []syntax.Selection, levels int) int {
	for i := range ss {
		s := &ss[i]
		under, left := s.Selections, levels
		switch s.Kind {
		case syntax.Field:
			if levels == 0 {
				return s.Offset
			}
			left--
		case syntax.Spread:
			f := z.fragments[s.Name]
			if f.size.Depth <= levels {
				continue
			}
			under = f.fragment.Selections
		default:
		}
		if at := z.beyond(under, left); at >= 0 {
			return at
		}
	}
	return -1
}
