// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package jsonval

import (
	"math"
	"math/bits"
)

// Buffer is text that is written with memory from a Budget: the bytes of a
// larger array are reserved before it is made, and those of the smaller one are
// given back when its text has moved over. The array of a text of up to 64 KiB
// serves the next text too, which then reserves only as much of it as it fills.
//
// Text that does not fit is an error that stays: nothing is written from then on,
// and Err returns it, so a writer may ask at the end. It is ErrOutputTooLarge for
// a text that is longer than Reset allows, and the error of the Budget, as it is,
// where that refuses the memory.
//
// A Buffer is a Budget too, for what its writer holds beside the text. The zero
// Buffer has no budget and no limit. One goroutine at a time uses a Buffer.
type Buffer struct {
	text []byte
	// room is how many bytes of the array are reserved, and fit how long the
	// text may get before more has to look at it: at most room, and most.
	room, fit int
	most      int
	budget    Budget
	err       error
}

// Reset empties the Buffer for a text of at most most bytes, or of any length
// where that is not above 0, with memory from b, or from no budget where b is nil.
func (t *Buffer) Reset(b Budget, most int) {
	t.Drop()
	t.budget, t.most = b, most
}

// Drop empties the Buffer and gives back what is reserved for its text.
func (t *Buffer) Drop() {
	if cap(t.text) > maxScratch {
		t.text = nil
	}
	room := int64(t.room)
	t.text, t.room, t.fit, t.err = t.text[:0], 0, 0, nil
	t.Release(room)
}

// Clear empties the Buffer for another text of the same bounds. Its array stays, and
// what is reserved for that. After an error it does nothing.
func (t *Buffer) Clear() {
	if t.err == nil {
		t.made(t.text[:0], t.room)
	}
}

// Bytes returns the text, which is valid until the next call that changes the
// Buffer.
func (t *Buffer) Bytes() []byte { return t.text }

// Err returns why the text is not whole, or nil.
func (t *Buffer) Err() error { return t.err }

// Fail makes err the reason that the text is not whole, unless there is one.
func (t *Buffer) Fail(err error) {
	if t.err == nil {
		t.err, t.fit = err, -1
	}
}

// Left returns how many more bytes the text may have.
func (t *Buffer) Left() int {
	if t.most <= 0 {
		return math.MaxInt - len(t.text)
	}
	return t.most - len(t.text)
}

// Reserve reserves n bytes beside the text.
func (t *Buffer) Reserve(n int64) error {
	if t.budget == nil {
		return nil
	}
	return t.budget.Reserve(n)
}

// Release gives n bytes back that were reserved beside the text.
func (t *Buffer) Release(n int64) {
	if t.budget != nil && n > 0 {
		t.budget.Release(n)
	}
}

// Append appends p.
func (t *Buffer) Append(p []byte) {
	if len(p) <= t.fit-len(t.text) || t.more(len(p)) {
		t.text = append(t.text, p...)
	}
}

// AppendText appends s as it is.
func (t *Buffer) AppendText(s string) {
	if len(s) <= t.fit-len(t.text) || t.more(len(s)) {
		t.text = append(t.text, s...)
	}
}

// AppendByte appends c.
func (t *Buffer) AppendByte(c byte) {
	if len(t.text) < t.fit || t.more(1) {
		t.text = append(t.text, c)
	}
}

// AppendEscaped appends what the function AppendEscaped appends for p. Text that
// is not valid UTF-8 is ErrInvalidUTF8.
func (t *Buffer) AppendEscaped(p []byte) {
	if len(p) > (t.fit-len(t.text))/maxEscape {
		if n := EscapedLen(p); n > t.fit-len(t.text) && !t.more(n) {
			return
		}
	}
	text, err := AppendEscaped(t.text, p)
	if t.text = text; err != nil {
		t.Fail(err)
	}
}

// more reports whether there is room for n more bytes, and makes it where that
// is what it takes.
func (t *Buffer) more(n int) bool {
	switch {
	case t.err != nil:
		return false
	case n > t.Left():
		t.Fail(ErrOutputTooLarge)
		return false
	}
	return t.enlarge(len(t.text) + n)
}

// Grow makes room for n more bytes, or for as many as the text may have: a writer
// that knows how long its text gets, or how long at most, has it written into one
// array of that size.
func (t *Buffer) Grow(n int) {
	if n = min(n, t.Left()); n > t.room-len(t.text) && t.err == nil {
		t.enlarge(len(t.text) + n)
	}
}

// SpareString is Spare for a function that appends s as a JSON string, and more bytes
// after it.
func (t *Buffer) SpareString(s string, more int) (text []byte, ok bool) {
	// Mostly there is room for the longest string that comes of s, so that nobody has to
	// work out how long it is.
	if n := maxEscape*len(s) + len(`""`) + more; n <= t.fit-len(t.text) {
		return t.text, true
	}
	return t.Spare(EscapedLen(s) + len(`""`) + more)
}

// maxEscape is how many bytes one byte of a string becomes at most in its JSON form.
const maxEscape = len(`\u0000`)

// Spare returns the text with room for n more bytes behind it, for a function that
// appends to a slice, and false, with nothing to write, where they do not fit. Set
// takes the text that comes of it.
func (t *Buffer) Spare(n int) (text []byte, ok bool) {
	ok = n <= t.fit-len(t.text) || t.more(n)
	return t.text, ok
}

// Set makes text the text of the Buffer, whose array it stands in: that of Spare with
// no more bytes behind it than were asked for, or that of Bytes cut back to fewer.
func (t *Buffer) Set(text []byte) {
	// The array is the same, so its length says all.
	t.text = t.text[:len(text)]
}

// Extend has add append to the text: n bytes at most, for which there is room. An
// error of add is why the text is not whole.
func (t *Buffer) Extend(n int, add func(dst []byte) ([]byte, error)) {
	if t.err != nil || n > t.room-len(t.text) && !t.enlarge(len(t.text)+n) {
		return
	}
	text, err := add(t.text)
	t.text = text
	switch {
	case err != nil:
		t.Fail(err)
	case t.Left() < 0:
		t.Fail(ErrOutputTooLarge)
	}
}

// Fill appends a text whose length only its writer can tell. write puts as much of
// it into dst, from the start, as there is room for, and returns how long all of
// it is. When that is more, it is called once again, with room for all of it. It
// need not count beyond most, which is how long the text may get.
func (t *Buffer) Fill(write func(dst []byte, most int) (n int, err error)) {
	at, most := len(t.text), t.Left()
	t.Grow(max(min(max(cap(t.text), firstStep), lastStep)-at, 0))
	for t.err == nil {
		dst := t.text[at:max(t.room, at)]
		n, err := write(dst, most)
		switch {
		case err != nil:
			t.Fail(err)
		case n > most:
			t.Fail(ErrOutputTooLarge)
		case n <= len(dst):
			t.text = t.text[:at+n]
			return
		default:
			t.enlarge(at + n)
		}
	}
}

// Take returns the text and empties the Buffer. held is what stays reserved for
// its array, which nothing else refers to: the caller gives that back when it lets
// go of the text, or hands it on together with it. The text is copied out of an
// array that may serve the next one, and out of one that it leaves mostly empty.
// With an error it stays in the Buffer, until Drop.
func (t *Buffer) Take() (text []byte, held int64, err error) { return t.take(cap(t.text) > maxScratch) }

// Finish is Take for a Buffer that writes no text after this one: however short the
// text is, its array goes with it, unless that is mostly empty.
func (t *Buffer) Finish() (text []byte, held int64, err error) {
	return t.take(t.room > 0 && t.room == cap(t.text))
}

// emptyRoom is how much of its array a text may leave empty, whatever its length, and
// still take it along: a copy of the text would save no more than that.
const emptyRoom = 512

// take is Take. whole tells that the array may go with the text.
func (t *Buffer) take(whole bool) (text []byte, held int64, err error) {
	switch {
	case t.err != nil:
		return nil, 0, t.err
	case len(t.text) == 0:
		// No text needs no array, whatever there was room for.
		t.Drop()
		return []byte{}, 0, nil
	}
	if !whole || cap(t.text)-len(t.text) > max(cap(t.text)/4, emptyRoom) {
		held = AllocSize(int64(len(t.text)), false)
		if err = t.Reserve(held); err == nil {
			text = make([]byte, len(t.text))
			copy(text, t.text)
			t.Drop()
			return text, held, nil
		}
	}
	if !whole {
		return nil, 0, err
	}
	text, held = t.text, int64(t.room)
	t.text, t.room, t.fit = nil, 0, 0
	return text, held, nil
}

// Build returns the text that write makes of an input of size bytes, with memory from b.
// The text gets as much room at first, up to 64 KiB, and grows from there; write knows
// itself how long it may get. held is how much stays reserved with the text: the caller
// gives that back when it lets go of the text, or hands it on together with it. With an
// error, that of b or of write, nothing stays reserved.
func Build(b Budget, size int, write func(to *Buffer) error) (text []byte, held int64, err error) {
	var to Buffer
	to.Reset(b, 0)
	defer to.Drop()
	if to.Grow(min(size, maxScratch)); to.Err() != nil {
		// The text may be shorter than its input.
		to.Drop()
	}
	if err := write(&to); err != nil {
		return nil, 0, err
	}
	return to.Finish()
}

// enlarge makes room for a text of need bytes: for that alone when the Buffer is
// empty, and otherwise for some more, as further pieces are likely to follow.
func (t *Buffer) enlarge(need int) bool {
	size := cap(t.text)
	if need <= size {
		// The array is there already, from an earlier text.
		more := min(max(need, 2*t.room, firstStep), size) - t.room
		err := t.Reserve(int64(more))
		if err != nil && t.room+more > need {
			more = need - t.room
			err = t.Reserve(int64(more))
		}
		if err != nil {
			t.Fail(err)
			return false
		}
		t.made(t.text, t.room+more)
		return true
	}
	want := need
	switch {
	case need <= maxScratch:
		want = max(need, 1<<bits.Len(uint(need-1)), 64)
	case len(t.text) > 0:
		want = max(need, min(size+size/4, len(t.text)+t.Left()))
	}
	was := int64(t.room)
	held := AllocSize(int64(want), false)
	err := t.Reserve(held)
	if err != nil && want > need {
		held = AllocSize(int64(need), false)
		err = t.Reserve(held)
	}
	if err != nil {
		t.Fail(err)
		return false
	}
	text := make([]byte, len(t.text), held)
	copy(text, t.text)
	t.made(text, int(held))
	t.Release(was)
	return true
}

// made makes text the text, whose array has so many bytes that are reserved.
func (t *Buffer) made(text []byte, room int) {
	t.text, t.room = text, room
	t.fit = min(room, len(text)+t.Left())
}
