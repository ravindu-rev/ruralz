// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"bytes"
	"errors"
	"iter"
	"unicode/utf8"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// walker reads the values of one body through its index.
//
// Its first failure, be it a refusal or a spent budget, sticks in err and ends
// every loop over the body, so a body costs time in proportion to what was
// read of it, whatever it holds.
//
// What it keeps of the body is charged before the memory for it is taken, and
// what it only looks at takes none, so no value of a body, however long, takes
// memory that nobody counts.
type walker struct {
	x   *jsonval.Index
	err error
	// lenient is set for an answer. Nothing in it is refused: a value of a
	// kind the API does not document is left to decoder.sweep.
	lenient bool
	// draft is set for a body that a transform may change before it is a request.
	// Nothing in that is refused either, and all else is as in a request.
	draft bool
	// The budget has the memory that was taken for what was read, the index
	// included, and scratch the part of it that is gone when the reader is.
	budget
	scratch int64

	// short holds the last word that had to be written out to be read.
	short [maxWord]byte
	// labels are the last strings that label has made, and turn says which one
	// gives way to the next.
	labels [8]string
	turn   uint8
}

// charge counts n bytes that are about to be taken.
func (w *walker) charge(n int64) {
	if err := w.take(n); err != nil && w.err == nil {
		w.err = err
	}
}

// Memory reserves n bytes more for the work at hand, before the work takes them.
// Its error, of a Node that has none left, ends the work and is wrapped in what
// that returns.
//
// A frame of a stream takes a few KiB to read, but one that closes a thousand
// calls takes a thousand times that, and nothing in its length says so. So
// nobody can reserve the memory ahead, unless it is the bound of the work.
type Memory func(n int64) error

// aside has the Memory reserve n bytes for what the reader of an answer goes on to
// remember, which its bound is not about.
func (w *walker) aside(n int64) {
	if err := w.beside(n); err != nil && w.err == nil {
		w.err = err
	}
}

// budget counts memory before it is taken.
type budget struct {
	// cost is what was taken so far, and max the bound of that, or 0.
	cost, max int64
	// memory reserves what is taken, if there is one, and reserved is how much it
	// has reserved for cost.
	memory   Memory
	reserved int64
}

// take counts n bytes more. The error of a sum over the bound matches
// jsonval.ErrTooLarge, and that of a Memory which has none left is its own.
func (b *budget) take(n int64) error {
	if b.cost += n; b.max > 0 && b.cost > b.max {
		return overBudget()
	}
	return b.reserve(0)
}

// memoryStep is how much a budget asks its Memory for at least.
const memoryStep = 8 << 10

// reserve has the Memory cover what was taken and n bytes more, which are taken
// next. It never asks for more than the bound allows.
func (b *budget) reserve(n int64) error {
	need := b.cost + n - b.reserved
	if b.memory == nil || need <= 0 {
		return nil
	}
	step := (need + memoryStep - 1) / memoryStep * memoryStep
	if b.max > 0 {
		step = min(step, max(need, b.max-b.reserved))
	}
	if err := b.beside(step); err != nil {
		return err
	}
	b.reserved += step
	return nil
}

// beside has the Memory reserve n bytes that do not count toward the bound.
func (b *budget) beside(n int64) error {
	if b.memory == nil || n <= 0 {
		return nil
	}
	if err := b.memory(n); err != nil {
		return &memoryError{err}
	}
	return nil
}

// memoryError is the error of a Memory that has none left.
type memoryError struct{ err error }

func (e *memoryError) Error() string { return "dialect: no memory for the work: " + e.err.Error() }

func (e *memoryError) Unwrap() error { return e.err }

// spent reports whether err says that there is no memory left for some work, and
// nothing about what the work is on.
func spent(err error) bool {
	var none *memoryError
	return errors.Is(err, jsonval.ErrTooLarge) || errors.As(err, &none)
}

// indexing returns o for an index that takes no more than is left on the budget, and
// whose storage the Memory has before it is taken. The index does not count toward the
// bound yet: who reads it counts its entries.
func (b *budget) indexing(o jsonval.IndexOptions) jsonval.IndexOptions {
	if o.MaxCost = b.left(); b.memory != nil {
		asked := int64(0)
		o.Memory = func(n int64) error {
			asked += n
			return b.reserve(asked)
		}
	}
	return o
}

// room returns an empty slice with room for n bytes.
func (b *budget) room(n int) ([]byte, error) {
	if err := b.take(taken(int64(n))); err != nil {
		return nil, err
	}
	return make([]byte, 0, n), nil
}

// escaped returns s as it reads between the quotes of a JSON string, which is s
// itself where nothing in it needs an escape sequence.
func (b *budget) escaped(s []byte) ([]byte, error) {
	n := jsonval.EscapedLen(s)
	if n == len(s) && utf8.Valid(s) {
		return s, nil
	}
	out, err := b.room(n)
	if err != nil {
		return nil, err
	}
	return jsonval.AppendEscaped(out, s)
}

// quoted returns s as a JSON string.
func (b *budget) quoted(s []byte) ([]byte, error) {
	out, err := b.room(jsonval.EscapedLen(s) + len(`""`))
	if err != nil {
		return nil, err
	}
	return jsonval.AppendStringBytes(out, s)
}

// overBudget is the error of a budget that is spent.
func overBudget() error { return tooLarge("decoded value over its limit") }

// left returns what is left to take, at least 1 byte, and 0 for no bound.
func (b *budget) left() int64 {
	if b.max <= 0 {
		return 0
	}
	return max(b.max-b.cost, 1)
}

// tooLarge returns an error that matches jsonval.ErrTooLarge.
func tooLarge(msg string) error {
	return &jsonval.Error{Kind: jsonval.ErrTooLarge, Msg: msg, Other: -1}
}

// taken returns what n bytes that are asked for at once take at most: an
// allocator rounds a small piece of memory up to one of its sizes, by less than
// a fifth, and a large one to whole pages.
func taken(n int64) int64 {
	const small, page = 32 << 10, 8 << 10
	switch {
	case n == 0:
		return 0
	case n > small:
		return (n + page - 1) &^ (page - 1)
	default:
		return n + n/5 + 16
	}
}

// grow returns the list s with room for n entries more, each of size bytes. A
// list at least doubles its room when it is full, for which the old one is
// copied.
func grow[T any](b *budget, s []T, n int, size int64) ([]T, error) {
	if len(s)+n <= cap(s) {
		return s, nil
	}
	room := max(2*cap(s), len(s)+n, 2)
	if err := b.take(taken(int64(room) * size)); err != nil {
		return s, err
	}
	return append(make([]T, 0, room), s...), nil
}

// push appends v, which takes size bytes, to s, a list of what w has read.
func push[T any](w *walker, s []T, v T, size int64) []T {
	if w.err != nil {
		return s
	}
	room := cap(s)
	if s, w.err = grow(&w.budget, s, 1, size); w.err != nil {
		return s
	}
	if cap(s) > room {
		w.scratch += taken(int64(room) * size)
	}
	return append(s, v)
}

// members yields the member names of the object at p with their values.
func (w *walker) members(p jsonval.Pos) iter.Seq2[jsonval.Pos, jsonval.Pos] {
	return func(yield func(k, v jsonval.Pos) bool) {
		if w.err != nil {
			return
		}
		for k, v := range w.x.Members(p) {
			if !yield(k, v) || w.err != nil {
				return
			}
		}
	}
}

// elements yields the elements of the array at p with their positions.
func (w *walker) elements(p jsonval.Pos) iter.Seq2[int, jsonval.Pos] {
	return func(yield func(i int, v jsonval.Pos) bool) {
		if w.err != nil {
			return
		}
		for i, v := range w.x.Elements(p) {
			if !yield(i, v) || w.err != nil {
				return
			}
		}
	}
}

// all yields p and everything in it.
func (w *walker) all(p jsonval.Pos) iter.Seq[jsonval.Pos] {
	return func(yield func(jsonval.Pos) bool) {
		if w.err != nil {
			return
		}
		for v := range w.x.All(p) {
			if !yield(v) || w.err != nil {
				return
			}
		}
	}
}

// refuse records that the value at p does not do.
func (w *walker) refuse(p jsonval.Pos, reason string) {
	if w.err == nil && !w.lenient && !w.draft {
		w.err = refuse(w.x.Path(p), reason)
	}
}

// span returns the place of p.
func (w *walker) span(p jsonval.Pos) Span {
	t := w.x.Token(p)
	return Span{t.Offset, t.End}
}

// present reports whether p is there and not null, which every API takes
// for a field that was not sent.
func (w *walker) present(p jsonval.Pos) bool {
	k := w.x.Kind(p)
	return k != jsonval.KindInvalid && k != jsonval.KindNull
}

// word returns what wordAt does. The next call overwrites it.
func (w *walker) word(p jsonval.Pos) []byte { return wordAt(w.x, p, &w.short) }

// label returns the word at p as a string that the reader can keep, and * for
// one that no API would have. There are few of them in one body, so the last
// ones serve again.
func (w *walker) label(p jsonval.Pos) string {
	word := w.word(p)
	switch {
	case len(word) == 0:
		return ""
	case !plainWord(word):
		return "*"
	}
	for _, l := range w.labels {
		if l == string(word) {
			return l
		}
	}
	if w.charge(taken(int64(len(word)))); w.err != nil {
		return "*"
	}
	l := string(word)
	w.labels[w.turn], w.turn = l, (w.turn+1)%uint8(len(w.labels))
	return l
}

// copied returns the string at p as one that the reader can keep, and "" for
// any other value.
func (w *walker) copied(p jsonval.Pos) string {
	if w.x.Kind(p) != jsonval.KindString {
		return ""
	}
	if w.charge(taken(int64(jsonval.UnescapedLen(w.inside(p))))); w.err != nil {
		return ""
	}
	return w.x.Text(p)
}

// object reports whether p is an object. A value of another kind is
// refused, and a missing or null one is none.
func (w *walker) object(p jsonval.Pos) bool {
	return w.is(p, jsonval.KindObjectStart, "is not an object")
}

// array is object for an array.
func (w *walker) array(p jsonval.Pos) bool {
	return w.is(p, jsonval.KindArrayStart, "is not an array")
}

// string is object for a string.
func (w *walker) string(p jsonval.Pos) bool {
	return w.is(p, jsonval.KindString, "is not a string")
}

func (w *walker) is(p jsonval.Pos, k jsonval.Kind, reason string) bool {
	if !w.present(p) {
		return false
	}
	if w.x.Kind(p) != k {
		w.refuse(p, reason)
		return false
	}
	return true
}

// bool returns the boolean at p, and false for a missing or null one.
func (w *walker) bool(p jsonval.Pos) bool {
	switch w.x.Kind(p) {
	case jsonval.KindTrue:
		return true
	case jsonval.KindFalse, jsonval.KindNull, jsonval.KindInvalid:
		return false
	default:
		w.refuse(p, "is not a boolean")
		return false
	}
}

// integer returns the integer at p, and false for a missing or null one.
// The parsers of protobuf also take the digits in a string, so quoted reads
// one.
func (w *walker) integer(p jsonval.Pos, quoted bool) (int64, bool) {
	if !w.present(p) {
		return 0, false
	}
	v, ok := w.x.Int(p)
	if !ok && quoted && w.x.Kind(p) == jsonval.KindString {
		if v, ok = jsonval.Integer(w.inside(p)); !ok {
			v, ok = jsonval.Integer(w.word(p))
		}
	}
	if !ok {
		w.refuse(p, "is not an integer")
	}
	return v, ok
}

// inside returns the text between the quotes of the string at p, with its
// escape sequences.
func (w *walker) inside(p jsonval.Pos) []byte {
	raw := w.x.Raw(p)
	return raw[1 : len(raw)-1]
}

// scheme returns data, http or https, whichever is the scheme of the URL at p,
// and "" for one that has none or another. It looks at the start of the string
// only, which may be long.
func (w *walker) scheme(p jsonval.Pos) string {
	raw := w.inside(p)
	var buf [64]byte
	head := jsonval.AppendUnescaped(buf[:0], raw[:cutRaw(raw, min(len(raw), len(buf)))])
	scheme, _, ok := bytes.Cut(bytes.TrimLeft(head, " \t\r\n"), []byte(":"))
	if !ok {
		return ""
	}
	return pickFold("data http https", scheme)
}

// starts reports whether p is a string that starts with prefix.
func (w *walker) starts(p jsonval.Pos, prefix string) bool {
	if w.x.Kind(p) != jsonval.KindString {
		return false
	}
	_, ok := cutStart(w.inside(p), prefix)
	return ok
}
