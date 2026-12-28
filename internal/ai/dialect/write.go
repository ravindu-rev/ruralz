// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"errors"
	"iter"
	"strconv"
	"unicode/utf8"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// SizeError reports a body that would be larger than its caller allows: that of
// a call than the MaxBody of its Attempt. What was asked for is sound, so it is
// no Refusal: the caller has not reserved the memory that the body needs. It
// matches jsonval.ErrTooLarge.
type SizeError struct {
	// Limit is what the caller allows, in bytes.
	Limit int64
}

// Error returns the limit in a sentence.
func (e *SizeError) Error() string {
	return "dialect: the body is larger than its limit of " + strconv.FormatInt(e.Limit, 10) + " bytes"
}

// Is reports whether target is jsonval.ErrTooLarge.
func (e *SizeError) Is(target error) bool { return target == jsonval.ErrTooLarge }

// written appends the JSON text that write writes to dst, and returns dst as it
// was with the error of a text that is larger than limit bytes, where limit is
// above 0, or that write cannot finish.
//
// It calls write twice. The first time only counts, and stops at the limit, so
// a text that is too large or that is refused takes no memory at all, and any
// other takes its own size at once: a text never moves while it grows. So write
// has to write the same both times.
func written(dst []byte, limit int64, write func(w *writer)) ([]byte, error) {
	var w writer
	size, err := w.measure(limit, write)
	if err != nil {
		return dst, err
	}
	return w.fill(dst, size, write)
}

// measure returns the size of the text that write writes, within limit as in
// written. The writer has nothing of another text after it, nor of this one.
func (w *writer) measure(limit int64, write func(w *writer)) (int, error) {
	*w = writer{counts: true, limit: limit}
	w.held = w.names[:0]
	write(w)
	return w.size, w.err
}

// fill appends to dst the text that write writes, whose size measure has
// returned.
func (w *writer) fill(dst []byte, size int, write func(w *writer)) ([]byte, error) {
	*w = writer{buf: dst}
	w.held = w.names[:0]
	if room := len(dst) + size; room > cap(dst) {
		w.buf = append(make([]byte, 0, room), dst...)
	}
	if write(w); w.err != nil {
		return dst, w.err
	}
	return w.buf, nil
}

// written is the function written for a text that goes on the budget. The error
// of one that is larger than what is left of it is that of the budget.
func (b *budget) written(write func(w *writer)) ([]byte, error) {
	var w writer
	size, err := w.measure(b.left(), write)
	switch {
	case errors.Is(err, jsonval.ErrTooLarge):
		return nil, overBudget()
	case err != nil:
		return nil, err
	}
	if err = b.take(taken(int64(size))); err != nil {
		return nil, err
	}
	return w.fill(nil, size, write)
}

// writer writes one JSON text from its start to its end, and puts the commas.
// Its first failure, a string that is no UTF-8 or a text that would pass the
// limit, sticks in err, and nothing is written after it.
type writer struct {
	buf []byte
	// counts is set for a writer that writes nothing and says in size how much
	// that is, up to limit, if that is above 0.
	counts bool
	size   int
	limit  int64
	// held opens the objects and the arrays that some has begun and that have
	// nothing in them so far. names has room for those that a dialect nests.
	held  []byte
	names [128]byte
	// more reports that something stands in front of the next value or member
	// in the object or the array at hand.
	more bool
	err  error
}

// room accounts for n bytes, and reports whether they are to be written.
func (w *writer) room(n int) bool {
	if w.err != nil {
		return false
	}
	if !w.counts {
		return true
	}
	if w.size += n; w.limit > 0 && int64(w.size) > w.limit {
		w.err = &SizeError{Limit: w.limit}
	}
	return false
}

// put appends v as it is.
func put[T string | []byte](w *writer, v T) {
	if w.room(len(v)) {
		w.buf = append(w.buf, v...)
	}
}

// next puts what stands in front of the next value or member: the start of the
// objects and arrays that it is the first one of, or a comma.
func (w *writer) next() {
	if len(w.held) > 0 {
		put(w, w.held)
		w.held = w.held[:0]
	}
	if w.more {
		put(w, ",")
	}
	w.more = true
}

// field starts a member, whose value comes next. The names that the Node
// writes need no escaping.
func (w *writer) field(name string) *writer {
	w.next()
	put(w, `"`)
	put(w, name)
	put(w, `":`)
	w.more = false
	return w
}

// member is field for a name that is a JSON string already.
func (w *writer) member(name []byte) *writer {
	w.next()
	put(w, name)
	put(w, ":")
	w.more = false
	return w
}

// object writes an object with the members that fill writes.
func (w *writer) object(fill func()) { w.nest("{", "}", fill) }

// array writes an array with the elements that fill writes.
func (w *writer) array(fill func()) { w.nest("[", "]", fill) }

func (w *writer) nest(open, end string, fill func()) {
	w.next()
	put(w, open)
	w.more = false
	fill()
	put(w, end)
	w.more = true
}

// someObject writes the member name with an object, and nothing at all where
// fill has no member for it.
func (w *writer) someObject(name string, fill func()) { w.some(name, "{", "}", fill) }

// someArray writes the member name with an array, and nothing at all where
// fill has no element for it.
func (w *writer) someArray(name string, fill func()) { w.some(name, "[", "]", fill) }

func (w *writer) some(name, open, end string, fill func()) {
	held, more := len(w.held), w.more
	if more {
		w.held = append(w.held, ',')
	}
	w.held = append(append(append(append(w.held, '"'), name...), `":`...), open...)
	w.more = false
	fill()
	if len(w.held) > held {
		w.held, w.more = w.held[:held], more
		return
	}
	put(w, end)
	w.more = true
}

// raw writes a value that is JSON already.
func (w *writer) raw(v []byte) {
	w.next()
	put(w, v)
}

// condense writes a value that is JSON already without the space between its
// tokens, for a line of a stream has no room for a line break.
func (w *writer) condense(v []byte) {
	w.next()
	w.condensed(v, false)
}

// condensed puts the JSON text v without the space between its tokens where the
// writer is, escaped if that is in a string.
func (w *writer) condensed(v []byte, escaped bool) {
	for run := range runs(v) {
		if w.err != nil {
			return
		}
		if escaped {
			w.escaped(run)
		} else {
			put(w, run)
		}
	}
}

// runs yields the JSON text v without the space between its tokens, which is all of
// it at once where there is none.
func runs(v []byte) iter.Seq[[]byte] {
	return func(yield func([]byte) bool) {
		quoted, from := false, 0
		for at := 0; at < len(v); at++ {
			switch c := v[at]; {
			case quoted && c == '\\':
				at++
			case c == '"':
				quoted = !quoted
			case !quoted && isSpace(c):
				if at > from && !yield(v[from:at]) {
					return
				}
				from = at + 1
			}
		}
		if from < len(v) {
			yield(v[from:])
		}
	}
}

// text writes one string that fill puts together from pieces, with put, escaped,
// unescaped and condensed.
func (w *writer) text(fill func()) {
	w.next()
	put(w, `"`)
	fill()
	put(w, `"`)
}

// string writes s.
func (w *writer) string(s string) {
	switch w.next(); {
	case !utf8.ValidString(s):
		if w.err == nil {
			w.err = jsonval.ErrInvalidUTF8
		}
	case w.room(jsonval.EscapedLen(s) + len(`""`)):
		w.buf, w.err = jsonval.AppendString(w.buf, s)
	}
}

// inner writes the text v, which is valid UTF-8, as a string.
func (w *writer) inner(v []byte) { w.text(func() { w.escaped(v) }) }

// escaped puts v, whole characters of UTF-8, into the string at hand.
func (w *writer) escaped(v []byte) {
	if w.room(jsonval.EscapedLen(v)) {
		w.buf, w.err = jsonval.AppendEscaped(w.buf, v)
	}
}

// lossy puts v, which need not be UTF-8, into the string at hand, with a ? for
// every run of bytes that is none.
func (w *writer) lossy(v []byte) {
	for len(v) > 0 && w.err == nil {
		n := 0
		for n < len(v) {
			char, size := utf8.DecodeRune(v[n:])
			if char == utf8.RuneError && size == 1 {
				break
			}
			n += size
		}
		w.escaped(v[:n])
		if v = v[n:]; len(v) == 0 {
			return
		}
		put(w, "?")
		for char, size := utf8.DecodeRune(v); char == utf8.RuneError && size == 1; char, size = utf8.DecodeRune(v) {
			v = v[1:]
		}
	}
}

// unescaped puts what the text raw of a JSON string reads as where the writer
// is. That is JSON of its own there, or needs no escaping.
func (w *writer) unescaped(raw []byte) {
	if w.room(jsonval.UnescapedLen(raw)) {
		w.buf = jsonval.AppendUnescaped(w.buf, raw)
	}
}

// base64 writes the text raw of another string, which is base64, as a string.
func (w *writer) base64(raw []byte) { w.text(func() { w.unescaped(raw) }) }

// int writes n.
func (w *writer) int(n int64) {
	var buf [20]byte
	w.next()
	put(w, strconv.AppendInt(buf[:0], n, 10))
}

// bool writes v.
func (w *writer) bool(v bool) {
	w.next()
	put(w, strconv.FormatBool(v))
}

// null writes a null.
func (w *writer) null() {
	w.next()
	put(w, "null")
}
