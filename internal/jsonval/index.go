// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package jsonval

import (
	"bytes"
	"errors"
	"hash/maphash"
	"io"
	"iter"
	"math"
	"slices"
	"strconv"
	"strings"
)

// Pos names one value or member name of an Index. The top-level value is
// Pos 0. NoPos stands for a value that is not there: every accessor of an
// Index takes it and answers as for an absent value.
type Pos int32

// NoPos is the Pos of an absent value.
const NoPos Pos = -1

// IndexEntryBytes is what an Index holds for each value and member name.
const IndexEntryBytes = 16

// firstEntries is the number of entries that an Index has room for before it
// counts those of a text, and firstOpen the number of open objects and arrays that
// it has room for at first.
const firstEntries, firstOpen = 256, 16

// IndexOptions configures Index.Reset. The zero value is the strict default
// of a Scanner, without a cost budget.
type IndexOptions struct {
	// MaxDepth limits nesting as in ScanOptions.
	MaxDepth int
	// MaxCost bounds what Cost returns, in bytes; past it Reset fails with
	// ErrTooLarge before it takes the memory. Zero or negative means no
	// budget.
	MaxCost int64
	// AllowDuplicateNames turns off the duplicate member name check. Get
	// then finds the last member of a name.
	AllowDuplicateNames bool
	// Entries is the number of values and member names in the text, from
	// Index.Entries of an earlier Index of it, which spares counting them. A
	// text that has more fails with ErrTooLarge. Zero means that nobody knows.
	Entries int
	// Memory, unless it is nil, reserves n bytes more for storage that Reset is
	// about to take, as much as the allocator gives for it (AllocSize). What that
	// takes the place of is gone once Reset returns. An error ends Reset, which
	// returns it as it is.
	Memory func(n int64) error
}

// storage returns an empty slice with room for n elements that hold no pointers, whose
// memory it has o reserve first.
func storage[T any](o *IndexOptions, n int) ([]T, error) {
	if o.Memory != nil {
		if err := o.Memory(AllocSize(int64(n)*SizeOf[T](), false)); err != nil {
			return nil, err
		}
	}
	return make([]T, 0, n), nil
}

// indexNode is one value or member name. A name is followed by the node of
// its value, a container by the nodes of all it holds.
type indexNode struct {
	start, end int32
	// next is the node after this one and everything in it.
	next    int32
	kind    Kind
	escaped bool
}

// Index says where every value of one JSON text sits. It serves a reader
// that needs positions: one that edits a text in place, or that looks at a
// few values of a large one without building a tree. Reset reads a text
// under the rules of a Scanner; the text has to stay unchanged as long as
// the Index is in use. An Index is reusable through Reset and is owned by
// one goroutine at a time.
//
// An Index takes the memory for its entries once, in the size that they need:
// it reads a text of more than a few hundred of them twice, the first time to
// count. Its methods take none, but for those that return a string.
type Index struct {
	data  []byte
	nodes []indexNode
	open  []int32
	scan  Scanner
	// keys orders the names of one large object at a time, by a hash under
	// seed and then by their position.
	keys   []nameKey
	seed   maphash.Seed
	seeded bool
	cost   int64
	visits int64
}

// NewIndex returns the Index of data.
func NewIndex(data []byte, o IndexOptions) (*Index, error) {
	x := new(Index)
	if err := x.Reset(data, o); err != nil {
		return nil, err
	}
	return x, nil
}

// Reset indexes data, dropping what the Index held before. A failure is an
// *Error, or that of IndexOptions.Memory, and leaves the Index empty. Storage over
// about 64 KiB is not kept from one text to the next.
func (x *Index) Reset(data []byte, o IndexOptions) error {
	x.Clear()
	if len(data) > math.MaxInt32 {
		return tooLarge(0)
	}
	x.scan.Reset(data, ScanOptions{MaxDepth: o.MaxDepth, AllowDuplicateNames: true})
	x.data = data
	err := x.build(&o)
	x.scan.Reset(nil, ScanOptions{})
	if cap(x.keys) > maxScratchNames {
		x.keys = nil
	}
	x.visits = 0
	if err != nil {
		x.Clear()
		return err
	}
	return nil
}

// Clear empties the Index, which otherwise refers to its text until the next
// Reset. It is for a caller that keeps the Index longer than the text and gives
// the memory of the text back to a budget: before that, not after it.
func (x *Index) Clear() {
	x.data, x.nodes, x.cost = nil, x.nodes[:0], 0
	if cap(x.nodes) > maxScratch/IndexEntryBytes {
		x.nodes = nil
	}
}

// tooLarge returns the error of a text that goes over its budget at offset.
func tooLarge(offset int) error {
	return &Error{Kind: ErrTooLarge, Msg: msgTooLarge, Offset: offset, Other: -1}
}

// build records every token of the scanner's text.
func (x *Index) build(o *IndexOptions) (err error) {
	open := x.open[:0]
	defer func() { x.open = open[:0] }()
	if o.Entries > cap(x.nodes) {
		if o.MaxCost > 0 && int64(o.Entries)*IndexEntryBytes > o.MaxCost {
			return tooLarge(0)
		}
		if x.nodes, err = storage[indexNode](o, o.Entries); err != nil {
			return err
		}
	}
	for {
		t, err := x.scan.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if t.Kind == KindObjectEnd || t.Kind == KindArrayEnd {
			n := open[len(open)-1]
			open = open[:len(open)-1]
			x.nodes[n].end = int32(t.End)         //nolint:gosec // Reset bounds the text to MaxInt32 bytes
			x.nodes[n].next = int32(len(x.nodes)) //nolint:gosec // a node takes at least one byte of the text
			if t.Kind == KindObjectEnd && !o.AllowDuplicateNames {
				if err := x.distinct(Pos(n), o); err != nil {
					return err
				}
			}
			continue
		}
		if x.cost += IndexEntryBytes; o.MaxCost > 0 && x.cost > o.MaxCost {
			return tooLarge(t.Offset)
		}
		if o.Entries > 0 && len(x.nodes) == o.Entries {
			return tooLarge(t.Offset)
		}
		if len(x.nodes) == cap(x.nodes) {
			if err := x.grow(o); err != nil {
				return err
			}
		}
		n := int32(len(x.nodes)) //nolint:gosec // a node takes at least one byte of the text
		x.nodes = append(x.nodes, indexNode{
			start: int32(t.Offset), end: int32(t.End), //nolint:gosec // Reset bounds the text to MaxInt32 bytes
			next: n + 1, kind: t.Kind, escaped: t.Escaped,
		})
		if t.Kind == KindObjectStart || t.Kind == KindArrayStart {
			if len(open) == cap(open) {
				room, err := storage[int32](o, max(2*cap(open), firstOpen))
				if err != nil {
					return err
				}
				open = append(room, open...)
			}
			open = append(open, n)
		}
	}
}

// grow makes room for the token at hand and for all that the rest of the text
// has, which it counts. So the storage moves once, whatever the size of the
// text, and none is taken for a text that is no JSON or over its budget.
func (x *Index) grow(o *IndexOptions) (err error) {
	if cap(x.nodes) == 0 {
		// Every value or name but one takes at least two bytes.
		n := min(firstEntries, len(x.data)/2+1)
		if o.MaxCost > 0 {
			n = min(n, int(o.MaxCost/IndexEntryBytes))
		}
		x.nodes, err = storage[indexNode](o, n)
		return err
	}
	rest := x.scan
	rest.stack = slices.Clone(rest.stack)
	n, cost := len(x.nodes)+1, x.cost
	for {
		t, err := rest.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		if t.Kind == KindObjectEnd || t.Kind == KindArrayEnd {
			continue
		}
		n++
		if cost += IndexEntryBytes; o.MaxCost > 0 && cost > o.MaxCost {
			return tooLarge(t.Offset)
		}
	}
	room, err := storage[indexNode](o, n)
	if err != nil {
		return err
	}
	x.nodes = append(room, x.nodes...)
	return nil
}

// distinct returns the error of an object whose members do not all have names
// of their own. A few names are compared with each other, more of them in the
// order of their hashes.
func (x *Index) distinct(p Pos, o *IndexOptions) (err error) {
	var few [linearNames]Pos
	n := 0
	for k := range x.Members(p) {
		if n < len(few) {
			for _, first := range few[:n] {
				if x.Same(first, k) {
					return x.duplicate(first, k)
				}
			}
			few[n] = k
		}
		n++
	}
	if n <= len(few) {
		return nil
	}
	if x.cost += int64(n) * NameBytes; o.MaxCost > 0 && x.cost > o.MaxCost {
		return tooLarge(int(x.nodes[p].start))
	}
	if n > cap(x.keys) {
		x.keys = nil
		if x.keys, err = storage[nameKey](o, n); err != nil {
			return err
		}
	}
	if !x.seeded {
		x.seed, x.seeded = maphash.MakeSeed(), true
	}
	keys, split := x.keys[:0], splitFor(len(x.nodes))
	for k := range x.Members(p) {
		keys = append(keys, split.key(x.Hash(x.seed, k), int(k)))
	}
	same := func(a, b int) bool {
		return x.Same(Pos(a), Pos(b)) //nolint:gosec // both are places that key got from a Pos
	}
	if first, second, ok := repeated(keys, split, same); ok {
		return x.duplicate(Pos(first), Pos(second)) //nolint:gosec // both are places that key got from a Pos
	}
	return nil
}

// duplicate returns the error of two members with one name.
func (x *Index) duplicate(first, second Pos) error {
	return &Error{
		Kind: ErrDuplicateName, Msg: msgDuplicate,
		Offset: int(x.nodes[second].start), Other: int(x.nodes[first].start),
	}
}

// Data returns the text the Index is of.
func (x *Index) Data() []byte { return x.data }

// Entries returns the number of values and member names in the text, which is
// the number after the largest Pos.
func (x *Index) Entries() int { return len(x.nodes) }

// Cost returns the memory that Reset took for the text, in bytes:
// IndexEntryBytes for each value and member name, and NameBytes more for each
// member of an object of more than 16, which are gone after the check for
// duplicate names. Beside that an Index has a few KiB that do not depend on the text.
func (x *Index) Cost() int64 { return x.cost }

// Visits returns how many values and member names the methods of the Index
// have walked over since Reset, however little of them the caller looked
// at. It is the work of the reader, which has to stay in proportion to the
// text whoever wrote that: a test compares it for a text and for one of
// twice the size.
func (x *Index) Visits() int64 { return x.visits }

// Kept returns the memory of the storage that the Index has for its next text,
// in bytes. After Clear that is less than 200 KiB.
func (x *Index) Kept() int64 {
	return AllocSize(IndexEntryBytes*int64(cap(x.nodes)), false) + AllocSize(NameBytes*int64(cap(x.keys)), false) + AllocSize(4*int64(cap(x.open)), false)
}

// node returns the node of p, or nil for a value that is not there.
func (x *Index) node(p Pos) *indexNode {
	if p < 0 || int(p) >= len(x.nodes) {
		return nil
	}
	return &x.nodes[p]
}

// Kind returns the kind of p: KindObjectStart for an object, KindArrayStart
// for an array, KindName for a member name, KindInvalid for an absent value
// and otherwise the kind of its token.
func (x *Index) Kind(p Pos) Kind {
	if n := x.node(p); n != nil {
		return n.kind
	}
	return KindInvalid
}

// Token returns p as a token. That of a container runs from its first byte
// to its last.
func (x *Index) Token(p Pos) Token {
	n := x.node(p)
	if n == nil {
		return Token{}
	}
	return Token{Kind: n.kind, Escaped: n.escaped, Offset: int(n.start), End: int(n.end)}
}

// Raw returns the text of p, quotes included for a string, aliasing the
// indexed text.
func (x *Index) Raw(p Pos) []byte {
	n := x.node(p)
	if n == nil {
		return nil
	}
	return x.data[n.start:n.end]
}

// AppendText appends the decoded value of a string or member name to dst,
// and the text of any other value.
func (x *Index) AppendText(dst []byte, p Pos) []byte {
	n := x.node(p)
	switch {
	case n == nil:
		return dst
	case n.kind != KindString && n.kind != KindName:
		return append(dst, x.data[n.start:n.end]...)
	case !n.escaped:
		return append(dst, x.data[n.start+1:n.end-1]...)
	default:
		return appendUnescaped(dst, x.data[n.start+1:n.end-1])
	}
}

// Text returns what AppendText appends. It takes the memory of that string and
// no more.
func (x *Index) Text(p Pos) string {
	raw, escaped, ok := x.inside(p)
	switch {
	case !ok:
		return string(x.Raw(p))
	case !escaped:
		return string(raw)
	default:
		return Unescaped(raw)
	}
}

// inside returns the text between the quotes of a string or a member name,
// and false for any other value.
func (x *Index) inside(p Pos) (raw []byte, escaped, ok bool) {
	n := x.node(p)
	if n == nil || n.kind != KindString && n.kind != KindName {
		return nil, false, false
	}
	return x.data[n.start+1 : n.end-1], n.escaped, true
}

// Is reports whether p is a string or a member name whose decoded value is s.
func (x *Index) Is(p Pos, s string) bool {
	raw, escaped, ok := x.inside(p)
	if !escaped {
		return ok && string(raw) == s
	}
	return TextIs(raw, s)
}

// Same reports whether p and q are strings or member names that read the
// same.
func (x *Index) Same(p, q Pos) bool {
	a, ea, oka := x.inside(p)
	b, eb, okb := x.inside(q)
	if !oka || !okb {
		return false
	}
	if !ea && !eb {
		return bytes.Equal(a, b)
	}
	return sameText(a, b)
}

// Hash returns the hash under seed of what the string or the member name p
// reads as, and 0 for any other value. Two that read the same have one hash,
// whatever their escape sequences are.
func (x *Index) Hash(seed maphash.Seed, p Pos) uint64 {
	raw, escaped, ok := x.inside(p)
	if !ok {
		return 0
	}
	if !escaped {
		return maphash.Bytes(seed, raw)
	}
	return hashUnescaped(seed, raw)
}

// Int returns the integer the number p stands for, whatever its spelling:
// 1000, 1000.0 and 1e3 are one integer. One outside the range of an int64
// is returned as its nearest bound. ok is false for any other value.
func (x *Index) Int(p Pos) (v int64, ok bool) {
	n := x.node(p)
	if n == nil || n.kind != KindNumber {
		return 0, false
	}
	return Integer(x.data[n.start:n.end])
}

// Float returns the double that the number p stands for. ok is false for one
// that is out of its range, and for any other value.
func (x *Index) Float(p Pos) (v float64, ok bool) {
	n := x.node(p)
	if n == nil || n.kind != KindNumber {
		return 0, false
	}
	return Double(x.data[n.start:n.end])
}

// Len returns the number of members of an object or elements of an array,
// and 0 for any other value.
func (x *Index) Len(p Pos) int {
	n := 0
	switch x.Kind(p) {
	case KindObjectStart:
		for range x.Members(p) {
			n++
		}
	case KindArrayStart:
		for range x.Elements(p) {
			n++
		}
	default:
	}
	return n
}

// Members yields the member names of an object with their values, in the
// order of the text, and nothing for any other value.
func (x *Index) Members(p Pos) iter.Seq2[Pos, Pos] {
	return func(yield func(name, value Pos) bool) {
		if x.Kind(p) != KindObjectStart {
			return
		}
		end := Pos(x.nodes[p].next)
		for k := p + 1; k < end; k = Pos(x.nodes[k+1].next) {
			x.visits++
			if !yield(k, k+1) {
				return
			}
		}
	}
}

// Elements yields the elements of an array with their positions in it, and
// nothing for any other value.
func (x *Index) Elements(p Pos) iter.Seq2[int, Pos] {
	return func(yield func(int, Pos) bool) {
		if x.Kind(p) != KindArrayStart {
			return
		}
		end, i := Pos(x.nodes[p].next), 0
		for v := p + 1; v < end; v = Pos(x.nodes[v].next) {
			x.visits++
			if !yield(i, v) {
				return
			}
			i++
		}
	}
}

// First returns the first element of the array at p, and NoPos for an array
// without any and for any other value. With Next it serves a caller that walks
// through two arrays at once.
func (x *Index) First(p Pos) Pos {
	if x.Kind(p) != KindArrayStart || Pos(x.nodes[p].next) == p+1 {
		return NoPos
	}
	x.visits++
	return p + 1
}

// Next returns the element behind p in the array in, and NoPos behind the last
// one.
func (x *Index) Next(in, p Pos) Pos {
	array, n := x.node(in), x.node(p)
	if array == nil || n == nil || array.kind != KindArrayStart || p <= in || n.next >= array.next {
		return NoPos
	}
	x.visits++
	return Pos(n.next)
}

// All yields p and everything in it, member names included, in the order of
// the text.
func (x *Index) All(p Pos) iter.Seq[Pos] {
	return func(yield func(Pos) bool) {
		n := x.node(p)
		if n == nil {
			return
		}
		for v := p; v < Pos(n.next); v++ {
			x.visits++
			if !yield(v) {
				return
			}
		}
	}
}

// Get returns the value at the end of a path of member names, starting at
// the object p, or NoPos when one of them is missing or is no object.
func (x *Index) Get(p Pos, path ...string) Pos {
	for _, name := range path {
		found := NoPos
		for k, v := range x.Members(p) {
			if x.Is(k, name) {
				found = v
			}
		}
		if found == NoPos {
			return NoPos
		}
		p = found
	}
	return p
}

// Path returns what PathAt does for p, and "" for an absent value. It walks
// the text from its start, so it is for the one value that an error names.
func (x *Index) Path(p Pos) string {
	n := x.node(p)
	if n == nil {
		return ""
	}
	path, steps := pathAt(x.data, int(n.start))
	x.visits += steps
	return path
}

// PathAt returns where the value or member name that starts at offset sits
// in data, a text a Scanner accepts: messages[2].content[0].text, and "" for
// the top-level value and for an offset at which nothing starts. A member
// name that is not plain, one with anything but up to 64 ASCII letters,
// digits, '_', '-' and '$', reads as *. It reads data up to offset and holds
// no more than the nesting there.
func PathAt(data []byte, offset int) string {
	path, _ := pathAt(data, offset)
	return path
}

// pathAt returns also the number of tokens it read.
func pathAt(data []byte, offset int) (path string, steps int64) {
	type level struct {
		array bool
		// index is the position of the element at hand, name the name of the
		// member at hand.
		index int
		name  Token
	}
	var levels []level
	s := NewScanner(data, ScanOptions{MaxDepth: MaxDepthLimit, AllowDuplicateNames: true})
	for {
		t, err := s.Next()
		if err != nil || t.Offset > offset {
			return "", steps
		}
		steps++
		if t.Kind == KindObjectEnd || t.Kind == KindArrayEnd {
			levels = levels[:len(levels)-1]
			continue
		}
		if len(levels) > 0 {
			if in := &levels[len(levels)-1]; in.array {
				in.index++
			} else if t.Kind == KindName {
				in.name = t
			}
		}
		if t.Offset == offset {
			break
		}
		if t.Kind == KindObjectStart || t.Kind == KindArrayStart {
			levels = append(levels, level{array: t.Kind == KindArrayStart, index: -1})
		}
	}
	var b strings.Builder
	for _, l := range levels {
		if l.array {
			b.WriteByte('[')
			b.WriteString(strconv.Itoa(l.index))
			b.WriteByte(']')
			continue
		}
		if b.Len() > 0 {
			b.WriteByte('.')
		}
		b.WriteString(plainName(data[l.name.Offset+1 : l.name.End-1]))
	}
	return b.String(), steps
}

// plainName returns the raw text of a member name when a path can show it.
func plainName(raw []byte) string {
	const plain = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-$"
	if len(raw) == 0 || len(raw) > 64 || len(bytes.Trim(raw, plain)) > 0 {
		return "*"
	}
	return string(raw)
}
