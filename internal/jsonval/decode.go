// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package jsonval

import (
	"encoding/json"
	"errors"
	"io"
	"math"
)

// Cost accounting. Decode charges every value it builds, before building
// it, at an estimate of the bytes that its parts occupy; Cost computes the
// same figure for an existing tree. The cost is what limits measure a body
// with. What the values take of the memory is another number, which leaves
// nothing out (AllocSize). A value costs CostValue for its interface slot plus:
//
//   - null, true, false: nothing more;
//   - a string or number: CostString plus its decoded bytes;
//   - an array: CostArray plus its elements;
//   - an object: CostObject plus, per member, CostMember, the name bytes and
//     the member value; an *Object of more than 8 members also pays
//     CostIndexEntry per member for its name index (a map[string]any has
//     no separate index).
//
// The cost of a body depends on its density as well as its size. Measured
// ratios of cost to input bytes: about 3 for a typical API document
// (testdata/orders.json), about 10 for an object of short distinct members
// ({"k1":1,"k2":1,...}), 16.5 for an array of one-digit numbers
// ([0,0,...]), 21.3 for an array of empty objects, and never more than
// MaxCostPerByte for any input.
const (
	// CostValue is the interface slot every value takes.
	CostValue = 16
	// CostString is a string or number header.
	CostString = 16
	// CostArray is an array's slice header.
	CostArray = 24
	// CostObject is an object's header.
	CostObject = 48
	// CostMember is a member name's header.
	CostMember = 16
	// CostIndexEntry is one entry of the name index of an *Object with more
	// than 8 members: a map[string]int entry with its share of spare room,
	// 35 to 60 bytes measured on Go 1.27.
	CostIndexEntry = 48
	// MaxCostPerByte bounds the cost of any input relative to its length:
	// Cost(v) <= MaxCostPerByte * len(data) for every text Decode accepts.
	// The bound is reached by a lone one-digit number.
	MaxCostPerByte = CostValue + CostString + 1
)

// Options configures Decode. The zero value is the strict default: depth
// 64, duplicate names rejected, no cost budget, *Object objects.
type Options struct {
	// MaxDepth limits nesting as in ScanOptions.
	MaxDepth int
	// MaxCost is the cost budget; a value that would take the running cost
	// above it fails with ErrTooLarge. Zero or negative means no budget.
	// The request-path oversize stop is 4 times the raw limit the body
	// arrived under (target, CM "Body buffering and limits"). Because cost
	// grows with density (see CostValue), a budget of 4 times the raw limit
	// rejects dense bodies well inside that limit: an array of one-digit
	// numbers fails at about a quarter of it. Request-path callers still
	// pass filter.DecodedLimitFactor (4) times the raw limit and accept
	// that; MaxCostPerByte times the limit would admit every body the raw
	// limit admits.
	MaxCost int64
	// AllowDuplicateNames resolves duplicate member names "last wins": the
	// member keeps its first position and takes the last value. The default
	// rejects them with ErrDuplicateName.
	AllowDuplicateNames bool
	// MapObjects builds objects as map[string]any instead of *Object, for
	// callers that hand trees to code expecting the encoding/json data model
	// (JSON Schema validation, JWT claims).
	MapObjects bool
}

// Decode decodes the single JSON text in data into a tree and returns it
// with its cost. Objects are *Object (or map[string]any with MapObjects),
// arrays []any, numbers json.Number holding the input literal, strings
// string, and true, false and null bool and nil. Failures are *Error values;
// cost is then the charge up to the failure.
func Decode(data []byte, o Options) (v any, cost int64, err error) {
	return NewDecoder(o).Decode(data)
}

// Decoder decodes JSON texts with fixed options, reusing its scanner and
// scratch buffers between calls; the zero Decoder uses the zero Options.
// Its scratch is the elements of the open arrays, the members of the open
// objects and the scanner's member names (see Scanner). After each call it
// refers to nothing of the input or the values, and keeps 64 KiB of each at
// most, so a Decoder that a caller keeps in a sync.Pool never pins a large
// body.
type Decoder struct {
	opts Options
	s    Scanner
	mem  Meter
	// cost is what the text costs so far, and most what it may.
	cost, most int64
	// widest is what Widest returns.
	widest int
	// elements and members are those of the arrays and objects that are open.
	elements pile[any]
	members  pile[Member]
	// buf is where a short string with escapes is put together.
	buf [unescapeBytes]byte
}

// NewDecoder returns a Decoder with options o.
func NewDecoder(o Options) *Decoder { return &Decoder{opts: o} }

// Reset gives the Decoder the options o for the next texts.
func (d *Decoder) Reset(o Options) { d.opts = o }

// Widest returns the most members that one object of the last text has, which
// tells how much a list of the names of any of them takes.
func (d *Decoder) Widest() int { return d.widest }

// Decode decodes data as the package function Decode does.
func (d *Decoder) Decode(data []byte) (v any, cost int64, err error) {
	v, cost, _, err = d.DecodeWithin(data, nil)
	return v, cost, err
}

// DecodeWithin is Decode with the memory taken from b. Whatever it allocates is
// reserved before, at the size that the allocator gives it: the values
// (StringSize, ArraySize, ObjectSize and MapSize), and what decoding them takes
// beside that, the scratch that the Decoder has from an earlier text included.
// On success held is what the values hold, which stays reserved until the caller
// releases it together with them; members that a later one of the same name
// replaced count too. The rest is given back, and on a failure all of it. When b
// refuses, the decode ends there and returns the error of b as it is. A nil b
// refuses nothing.
func (d *Decoder) DecodeWithin(data []byte, b Budget) (v any, cost, held int64, err error) {
	d.mem.Begin(b)
	d.s.Reset(data, ScanOptions{MaxDepth: d.opts.MaxDepth, AllowDuplicateNames: d.opts.AllowDuplicateNames, Budget: &d.mem})
	d.cost, d.most, d.widest = 0, d.opts.MaxCost, 0
	if d.most <= 0 {
		d.most = math.MaxInt64
	}
	v, err = d.document()
	d.s.Reset(nil, ScanOptions{})
	d.elements.drop(&d.mem)
	d.members.drop(&d.mem)
	if err != nil {
		d.mem.Drop()
	}
	return v, d.cost, d.mem.End(), err
}

// document builds the value of the whole text.
func (d *Decoder) document() (any, error) {
	t, err := d.s.Next()
	if err != nil {
		return nil, err
	}
	v, err := d.value(t)
	if err != nil {
		return nil, err
	}
	// After the top-level value the scanner yields io.EOF or an error.
	if _, err = d.s.Next(); !errors.Is(err, io.EOF) {
		return nil, err
	}
	return v, nil
}

// charge adds n to the running cost, failing at the offset at when over the
// budget.
func (d *Decoder) charge(n int64, at int) error {
	if d.cost += n; d.cost > d.most {
		return tooLarge(at)
	}
	return nil
}

// take charges n bytes of a string, name or number at the offset at on top of
// cost, and reserves their string on top of box.
func (d *Decoder) take(at, n int, cost, box int64) error {
	if err := d.charge(cost+int64(n), at); err != nil {
		return err
	}
	return d.mem.Reserve(box + StringSize(int64(n)))
}

// text returns what a string or name token reads as, for the cost and the memory
// that take adds to its bytes.
func (d *Decoder) text(t Token, cost, box int64) (string, error) {
	raw := d.s.data[t.Offset+1 : t.End-1]
	if t.Escaped {
		if len(raw) > len(d.buf) {
			if err := d.take(t.Offset, UnescapedLen(raw), cost, box); err != nil {
				return "", err
			}
			return Unescaped(raw), nil
		}
		raw = appendUnescaped(d.buf[:0], raw)
	}
	n := int64(len(raw))
	if err := d.charge(cost+n, t.Offset); err != nil {
		return "", err
	}
	if err := d.mem.Reserve(box + StringSize(n)); err != nil {
		return "", err
	}
	return string(raw), nil
}

// value builds the value starting with token t.
func (d *Decoder) value(t Token) (any, error) {
	switch t.Kind {
	case KindNull:
		return nil, d.charge(CostValue, t.Offset)
	case KindTrue:
		return true, d.charge(CostValue, t.Offset)
	case KindFalse:
		return false, d.charge(CostValue, t.Offset)
	case KindNumber:
		if err := d.take(t.Offset, t.End-t.Offset, CostValue+CostString, boxBytes); err != nil {
			return nil, err
		}
		return json.Number(d.s.Bytes(t)), nil
	case KindString:
		s, err := d.text(t, CostValue+CostString, boxBytes)
		if err != nil {
			return nil, err
		}
		return s, nil
	case KindArrayStart:
		return d.array(t)
	case KindObjectStart:
		if d.opts.MapObjects {
			return d.mapObject(t)
		}
		return d.object(t)
	default:
		// Unreachable: the scanner yields only value starts here.
		return nil, &Error{Kind: ErrSyntax, Msg: msgValueStart, Offset: t.Offset, Other: -1}
	}
}

// array builds an array after its start token. Its elements wait on the pile
// until it ends, except where it has only one.
func (d *Decoder) array(start Token) (any, error) {
	if err := d.charge(CostValue+CostArray, start.Offset); err != nil {
		return nil, err
	}
	var first any
	for n := 0; ; n++ {
		t, err := d.s.Next()
		if err != nil {
			return nil, err
		}
		if t.Kind == KindArrayEnd {
			return d.arrayOf(n, first)
		}
		v, err := d.value(t)
		if err != nil {
			return nil, err
		}
		switch n {
		case 0:
			first = v
			continue
		case 1:
			if err := d.elements.push(&d.mem, slotBytes, first); err != nil {
				return nil, err
			}
		}
		if err := d.elements.push(&d.mem, slotBytes, v); err != nil {
			return nil, err
		}
	}
}

// arrayOf returns the array of the last n elements, the first of which is not on
// the pile when it is the only one.
func (d *Decoder) arrayOf(n int, first any) (any, error) {
	if err := d.mem.Reserve(ArraySize(int64(n))); err != nil {
		return nil, err
	}
	switch n {
	case 0:
		return []any{}, nil
	case 1:
		return []any{first}, nil
	}
	a := make([]any, n)
	for left := n; left > 0; {
		last := d.elements.pop(&d.mem, left)
		left -= len(last)
		copy(a[left:], last)
	}
	return a, nil
}

// object builds an *Object after its start token, as array does an array.
func (d *Decoder) object(start Token) (any, error) {
	if err := d.charge(CostValue+CostObject, start.Offset); err != nil {
		return nil, err
	}
	var first Member
	for n := 0; ; n++ {
		t, err := d.s.Next()
		if err != nil {
			return nil, err
		}
		if t.Kind == KindObjectEnd {
			return d.objectOf(n, first, t)
		}
		m, err := d.member(t)
		if err != nil {
			return nil, err
		}
		if !d.opts.AllowDuplicateNames {
			if err := d.charge(indexCost(n+1), t.Offset); err != nil {
				return nil, err
			}
		}
		switch n {
		case 0:
			first = m
			continue
		case 1:
			if err := d.members.push(&d.mem, memberBytes, first); err != nil {
				return nil, err
			}
		}
		if err := d.members.push(&d.mem, memberBytes, m); err != nil {
			return nil, err
		}
	}
}

// member reads the member whose name token is t.
func (d *Decoder) member(t Token) (m Member, err error) {
	if m.Name, err = d.text(t, CostMember, 0); err != nil {
		return m, err
	}
	if t, err = d.s.Next(); err != nil {
		return m, err
	}
	m.Value, err = d.value(t)
	return m, err
}

// indexCost returns the index charge for growing an *Object to n members:
// all n entries when the index appears, one entry after that.
func indexCost(n int) int64 {
	switch {
	case n <= indexedMembers:
		return 0
	case n == indexedMembers+1:
		return int64(n) * CostIndexEntry
	default:
		return CostIndexEntry
	}
}

// objectOf returns the *Object of the last n members, which ends with the token
// end. The first of them is not on the pile when it is the only one. An object
// of more than indexedMembers leaves with its name index built, so a decoded
// tree is safe for concurrent reads.
func (d *Decoder) objectOf(n int, first Member, end Token) (any, error) {
	if err := d.mem.Reserve(ObjectSize(int64(n))); err != nil {
		return nil, err
	}
	d.widest = max(d.widest, n)
	switch n {
	case 0:
		return &Object{}, nil
	case 1:
		return &Object{members: []Member{first}}, nil
	}
	if n > mapTableFull {
		split := splitBytes()
		if err := d.mem.Reserve(split); err != nil {
			return nil, err
		}
		defer d.mem.Release(split)
	}
	o := &Object{members: make([]Member, n)}
	for left := n; left > 0; {
		last := d.members.pop(&d.mem, left)
		left -= len(last)
		copy(o.members[left:], last)
	}
	if !d.opts.AllowDuplicateNames {
		o.reindex()
		return o, nil
	}
	o.unite()
	if n = len(o.members); n > indexedMembers {
		return o, d.charge(int64(n)*CostIndexEntry, end.Offset)
	}
	return o, nil
}

// mapObject builds a map[string]any after its start token. The map grows with
// its members, and what it takes then is reserved before it does.
func (d *Decoder) mapObject(start Token) (any, error) {
	if err := d.charge(CostValue+CostObject, start.Offset); err != nil {
		return nil, err
	}
	// The first members get their room with the map, and an empty one gives it
	// back.
	m, room, size := map[string]any{}, mapGroup, int64(smallMapBytes)
	if err := d.mem.Reserve(size); err != nil {
		return nil, err
	}
	for {
		t, err := d.s.Next()
		if err != nil {
			return nil, err
		}
		if t.Kind == KindObjectEnd {
			d.widest = max(d.widest, len(m))
			if len(m) == 0 || room > mapTableFull {
				d.mem.Release(size - MapSize(int64(len(m))))
			}
			return m, nil
		}
		member, err := d.member(t)
		if err != nil {
			return nil, err
		}
		moved := int64(0)
		if len(m) == room {
			had := size
			room, size, moved = MapGrowth(room, mapSlotBytes)
			if err := d.mem.Reserve(size - had + moved); err != nil {
				return nil, err
			}
		}
		m[member.Name] = member.Value
		d.mem.Release(moved)
	}
}
