// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"bytes"
	"errors"
	"slices"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// edit replaces the bytes [start, end) of a body.
type edit struct {
	start, end int
	with       []byte
}

// errOverlap reports two edits that both change one stretch of a body, in
// ways that no order of making them brings together. The Node sends such a
// request to nobody.
var errOverlap = errors.New("dialect: two edits of one part of the body contradict each other")

// applyEdits returns body with the edits made. What one takes out goes with
// everything in it, so an edit inside another one is not made; one that is
// there twice is made once; and two that overlap in any other way are
// errOverlap, so no body goes out edited in part. It returns body itself
// when the edits change nothing, so an unedited request goes out as the very
// bytes that came in. Any other body is a new one, of which the size is known
// before the memory for it is taken: a SizeError if that is more than limit
// bytes, where limit is above 0, and otherwise reserve, unless it is nil, has it
// first.
func applyEdits(body []byte, edits []edit, limit int64, reserve func(size int64) error) ([]byte, error) {
	edits = slices.DeleteFunc(edits, func(e edit) bool { return bytes.Equal(body[e.start:e.end], e.with) })
	if len(edits) == 0 {
		return body, nil
	}
	// What is inserted at an offset comes before what is replaced from there
	// on, and of two edits from one offset the longer one comes first.
	slices.SortStableFunc(edits, func(a, b edit) int {
		switch insert := a.start == a.end; {
		case a.start != b.start:
			return a.start - b.start
		case insert != (b.start == b.end):
			if insert {
				return -1
			}
			return 1
		default:
			return b.end - a.end
		}
	})
	size := len(body)
	kept := edits[:0]
	at := 0
	for _, e := range edits {
		if len(kept) > 0 {
			switch last := kept[len(kept)-1]; {
			case last.start == e.start && last.end == e.end:
				if bytes.Equal(last.with, e.with) {
					continue
				}
				return nil, errOverlap
			case e.start >= at:
			case e.end <= at:
				continue
			default:
				return nil, errOverlap
			}
		}
		kept, at = append(kept, e), e.end
		size += len(e.with) - (e.end - e.start)
	}
	if limit > 0 && int64(size) > limit {
		return nil, &SizeError{Limit: limit}
	}
	if reserve != nil {
		if err := reserve(int64(size)); err != nil {
			return nil, err
		}
	}
	out := make([]byte, 0, size)
	at = 0
	for _, e := range kept {
		out = append(append(out, body[at:e.start]...), e.with...)
		at = e.end
	}
	return append(out, body[at:]...), nil
}

// edited is applyEdits for a body that goes on the budget. The error of one that
// is larger than what is left of it is that of the budget.
func (b *budget) edited(body []byte, edits []edit) ([]byte, error) {
	out, err := applyEdits(body, edits, b.left(), func(size int64) error { return b.take(taken(size)) })
	if errors.Is(err, jsonval.ErrTooLarge) {
		return nil, overBudget()
	}
	return out, err
}

// list is an object of a body that an edit adds members to.
type list struct {
	// span is empty for an object that the body does not have.
	span Span
	// n is the number of its members.
	n int
}

// slot is one member, from its name on, or one element of an object or an
// array, which starts at the offset in.
type slot struct {
	Span
	in int
}

// place says where a field sits that may be missing: a member of the
// body's object, or of an object that is itself a member of it and may be
// missing too.
type place struct {
	// object is what holds the field, or would.
	object list
	// value is the field's value, empty when the field is missing.
	value Span
	name  string
	// outer is the name of the missing object, which goes into the body's
	// object, or into the place of null, a member that is null.
	outer string
	null  Span
}

// editor collects the edits of one body. Every edit is about the body as it
// was, whatever the other edits do.
type editor struct {
	body []byte
	top  list
	// edits has room for all of them, one for each of cuts and of added
	// included.
	edits []edit
	cuts  []slot
	added []addition
	// looked counts the bytes read to find the commas around what is
	// removed or added, which stays in proportion to the body.
	looked int
}

// addition is a member that goes to the end of an object.
type addition struct {
	in     list
	member []byte
}

// newEditor returns an editor for a body that is one object, top, with room for
// so many edits and removals.
func newEditor(body []byte, top list, edits, cuts int) *editor {
	return &editor{body: body, top: top, edits: make([]edit, 0, edits), cuts: make([]slot, 0, cuts)}
}

// replace puts with in the place of s.
func (e *editor) replace(s Span, with []byte) {
	e.edits = append(e.edits, edit{s.Start, s.End, with})
}

// replaceString puts the JSON string of s in the place of the value at old,
// unless that value reads as s already.
func (e *editor) replaceString(old Span, s string) error {
	raw := e.body[old.Start:old.End]
	if raw[0] == '"' && jsonval.TextIs(raw[1:len(raw)-1], s) {
		return nil
	}
	with, err := quoted(s)
	if err != nil {
		return err
	}
	e.replace(old, with)
	return nil
}

// quoted returns s as a JSON string.
func quoted(s string) ([]byte, error) {
	return jsonval.AppendString(make([]byte, 0, jsonval.EscapedLen(s)+len(`""`)), s)
}

// remove takes s out of its list, with one of the commas around it.
func (e *editor) remove(s slot) { e.cuts = append(e.cuts, s) }

// add puts a member at the end of an object.
func (e *editor) add(in list, m []byte) { e.added = append(e.added, addition{in, m}) }

// set gives the field at p a value.
func (e *editor) set(p place, value []byte) {
	switch {
	case p.value.End > 0:
		e.replace(p.value, value)
	case p.object.span.End > 0:
		e.add(p.object, member(p.name, value))
	case p.null.End > 0:
		e.replace(p.null, concat([]byte("{"), member(p.name, value), []byte("}")))
	default:
		inner := concat([]byte("{"), member(p.name, value), []byte("}"))
		e.add(e.top, member(p.outer, inner))
	}
}

// member writes one member. The names the Node writes need no escaping.
func member(name string, value []byte) []byte {
	return concat([]byte{'"'}, []byte(name), []byte(`":`), value)
}

// concat returns the parts one behind the other. It takes their length and no
// more in any build, whereas slices.Concat takes it twice in one with the race
// detector.
func concat(parts ...[]byte) []byte {
	n := 0
	for _, p := range parts {
		n += len(p)
	}
	out := make([]byte, 0, n)
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

// bytes returns the edited body, or the body itself when nothing changed. The
// limit and reserve are those of applyEdits.
func (e *editor) bytes(limit int64, reserve func(size int64) error) ([]byte, error) {
	slices.SortFunc(e.cuts, func(a, b slot) int {
		if a.in != b.in {
			return a.in - b.in
		}
		return a.Start - b.Start
	})
	e.cuts = slices.Compact(e.cuts)
	for rest := e.cuts; len(rest) > 0; {
		n := 1
		for n < len(rest) && rest[n].in == rest[0].in {
			n++
		}
		e.cut(rest[:n])
		rest = rest[n:]
	}
	for len(e.added) > 0 {
		e.grow(e.added[0].in)
	}
	return applyEdits(e.body, e.edits, limit, reserve)
}

// cut takes slots out of the one list that they are in, in their order. A run
// of neighbors goes as one, together with the comma before it, or after it when
// it starts the list.
func (e *editor) cut(slots []slot) {
	for rest := slots; len(rest) > 0; {
		run := rest[0].Span
		before := e.lastByte(run.Start)
		after := e.nextByte(run.End)
		rest = rest[1:]
		for len(rest) > 0 && e.body[after] == ',' && e.nextByte(after+1) == rest[0].Start {
			run.End = rest[0].End
			after = e.nextByte(run.End)
			rest = rest[1:]
		}
		switch {
		case e.body[before] == ',':
			run.Start = before
		case e.body[after] == ',':
			run.End = e.nextByte(after + 1)
		}
		e.replace(run, nil)
	}
}

// grow adds the members that go to the end of the object in, and takes them
// off the list of added ones.
func (e *editor) grow(in list) {
	left := in.n
	for _, s := range e.cuts {
		if s.in == in.span.Start {
			left--
		}
	}
	var with []byte
	e.added = slices.DeleteFunc(e.added, func(a addition) bool {
		if a.in.span != in.span {
			return false
		}
		if left > 0 || len(with) > 0 {
			with = append(with, ',')
		}
		with = append(with, a.member...)
		return true
	})
	// The end of the last member's value, or the opening brace.
	at := e.lastByte(in.span.End-1) + 1
	e.replace(Span{at, at}, with)
}

// lastByte returns the offset of the last byte before at that is no JSON
// whitespace.
func (e *editor) lastByte(at int) int {
	for at--; isSpace(e.body[at]); at-- {
		e.looked++
	}
	e.looked++
	return at
}

// nextByte returns the offset of the first byte from at on that is none.
func (e *editor) nextByte(at int) int {
	for ; isSpace(e.body[at]); at++ {
		e.looked++
	}
	e.looked++
	return at
}

func isSpace(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\r' }
