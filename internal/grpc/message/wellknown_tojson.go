// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package message

import (
	"bytes"
	"errors"
	"math"
	"strconv"
	"time"
	"unicode/utf8"

	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor"
	"github.com/ravindu-rev/ruralz/internal/grpc/wire"
)

// The members of the JSON form of a google.protobuf.Any.
const (
	typeMember  = "@type"
	valueMember = "value"
)

// bare writes a message that is written as its first field: a
// google.protobuf.Struct as its map, a google.protobuf.ListValue as its list
// and a wrapper as its scalar.
func (w *walk) bare(m *descriptor.Message, pieces []span) error {
	base, err := w.gather(m, pieces)
	if err != nil {
		return err
	}
	f := m.ByNumber(1)
	done := false
	for _, h := range w.held[base.held:] {
		switch {
		case h.field != f:
		case f.Repeated():
			done, err = w.value(h, nil)
		default:
			var rec wire.Record
			if rec, err = w.last(h); err == nil {
				done, err = true, w.record(f, &rec)
			}
		}
		if err != nil {
			return err
		}
	}
	w.release(base)
	switch {
	case done:
		return nil
	case f.Map():
		return w.write("{}")
	case f.Repeated():
		return w.write("[]")
	default:
		return w.unset(f)
	}
}

// The field numbers of google.protobuf.Value that need care.
const (
	valueNull   = 1
	valueNumber = 2
)

// dynamic writes a google.protobuf.Value.
func (w *walk) dynamic(m *descriptor.Message, pieces []span) error {
	base, err := w.gather(m, pieces)
	if err != nil {
		return err
	}
	done := false
	for _, h := range w.held[base.held:] {
		done = true
		switch h.field.Number() {
		case valueNull:
			err = w.write("null")
		case valueNumber:
			var rec wire.Record
			if rec, err = w.last(h); err != nil {
				return err
			}
			if f := math.Float64frombits(rec.Value); math.IsNaN(f) || math.IsInf(f, 0) {
				return w.fail(NoJSON, rec.Start, "is a google.protobuf.Value of a number that is not finite")
			}
			err = w.record(h.field, &rec)
		default:
			_, err = w.value(h, nil)
		}
		if err != nil {
			return err
		}
	}
	if !done {
		return w.fail(NoJSON, begin(pieces), "is a google.protobuf.Value without a value")
	}
	w.release(base)
	return nil
}

// begin returns the offset of the first piece, or -1 for none.
func begin(pieces []span) int {
	if len(pieces) == 0 {
		return -1
	}
	return int(pieces[0].start)
}

// two returns the last values of the fields 1 and 2 of m, which are no lists.
func (w *walk) two(m *descriptor.Message, pieces []span) (one, two wire.Record, err error) {
	base, err := w.gather(m, pieces)
	if err != nil {
		return one, two, err
	}
	for _, h := range w.held[base.held:] {
		switch h.field.Number() {
		case 1:
			one, err = w.last(h)
		case 2:
			two, err = w.last(h)
		default:
		}
		if err != nil {
			return one, two, err
		}
	}
	w.release(base)
	return one, two, nil
}

// plain puts the JSON form of a google.protobuf.Timestamp, a
// google.protobuf.Duration or a google.protobuf.FieldMask, which is a string,
// into w.text.
func (w *walk) plain(m *descriptor.Message, pieces []span) error {
	var ok bool
	if w.text, ok = w.widen(w.text[:0], timeBytes); !ok {
		return w.out.Err()
	}
	switch m.WellKnown() {
	case descriptor.Timestamp:
		return w.timestamp(m, pieces)
	case descriptor.Duration:
		return w.duration(m, pieces)
	default:
		return w.fieldMask(m, pieces)
	}
}

// timeBytes is how many bytes the text of a time or a duration has at the most.
const timeBytes = 32

// timestamp puts a google.protobuf.Timestamp into w.text.
func (w *walk) timestamp(m *descriptor.Message, pieces []span) error {
	seconds, nanos, err := w.two(m, pieces)
	if err != nil {
		return err
	}
	s, n := wire.Int64(seconds.Value), wire.Int32(nanos.Value)
	if s < minTimestamp || s > maxTimestamp || n < 0 || n > 999_999_999 {
		return w.fail(NoJSON, begin(pieces), "is a google.protobuf.Timestamp outside the years 1 to 9999, or with nanoseconds that are no part of a second")
	}
	w.text = time.Unix(s, 0).UTC().AppendFormat(w.text[:0], "2006-01-02T15:04:05")
	w.text = append(appendNanos(w.text, n), 'Z')
	return nil
}

// duration puts a google.protobuf.Duration into w.text.
func (w *walk) duration(m *descriptor.Message, pieces []span) error {
	seconds, nanos, err := w.two(m, pieces)
	if err != nil {
		return err
	}
	s, n := wire.Int64(seconds.Value), wire.Int32(nanos.Value)
	if s < -maxDuration || s > maxDuration || n < -999_999_999 || n > 999_999_999 || (s < 0 && n > 0) || (s > 0 && n < 0) {
		return w.fail(NoJSON, begin(pieces), "is a google.protobuf.Duration over 10,000 years, or with nanoseconds that are no part of its last second")
	}
	w.text = w.text[:0]
	if s < 0 || n < 0 {
		s, n = -s, -n
		w.text = append(w.text, '-')
	}
	w.text = append(appendNanos(strconv.AppendInt(w.text, s, 10), n), 's')
	return nil
}

// appendNanos appends the fraction of a second in 0, 3, 6 or 9 digits, with
// its point.
func appendNanos(dst []byte, n int32) []byte {
	if n == 0 {
		return dst
	}
	digits := 9
	for n%1000 == 0 {
		n /= 1000
		digits -= 3
	}
	start := len(dst)
	dst = append(dst, ".000000000"[:digits+1]...)
	for i := start + digits; n > 0; i-- {
		dst[i] = byte('0' + n%10)
		n /= 10
	}
	return dst
}

// fieldMask puts a google.protobuf.FieldMask into w.text: its paths in
// lowerCamelCase, separated by commas.
func (w *walk) fieldMask(m *descriptor.Message, pieces []span) error {
	base, err := w.gather(m, pieces)
	if err != nil {
		return err
	}
	w.text = w.text[:0]
	for _, h := range w.held[base.held:] {
		if h.field.Number() != 1 {
			continue
		}
		r := w.records(h)
		var rec wire.Record
		for n := 0; ; n++ {
			ok, err := r.read(&rec)
			if err != nil {
				return err
			}
			if !ok {
				break
			}
			if n > 0 {
				if w.text, ok = w.widen(w.text, 1); !ok {
					return w.out.Err()
				}
				w.text = append(w.text, ',')
			}
			// The form has a byte for each two of a path at the least.
			if !w.room(len(rec.Data) / 2) {
				return w.tooLarge(rec.At)
			}
			size := cap(w.text)
			if w.text, ok = w.widen(w.text, len(rec.Data)-bytes.Count(rec.Data, []byte("_"))); !ok {
				return w.out.Err()
			}
			if w.text, ok = appendCamel(w.text, rec.Data); !ok {
				return w.fail(NoJSON, rec.At, "is a google.protobuf.FieldMask with a path that is empty or does not read back from its lowerCamelCase form")
			}
			if !charge[byte](&w.conversion, cap(w.text)-size) {
				return w.tooLarge(rec.At)
			}
		}
	}
	w.release(base)
	return nil
}

// appendCamel appends the lowerCamelCase form of a path of field names. It
// returns false for a path that the form does not tell from another, and for
// one that has what the form never has.
func appendCamel(dst, path []byte) ([]byte, bool) {
	if !utf8.Valid(path) {
		return dst, false
	}
	for i := 0; i < len(path); i++ {
		c := path[i]
		switch {
		case c == '_':
			i++
			if i == len(path) || path[i] < 'a' || path[i] > 'z' {
				return dst, false
			}
			c = path[i] - 'a' + 'A'
		case c <= ' ', c == ',', c == 0x7F, 'A' <= c && c <= 'Z':
			return dst, false
		}
		dst = append(dst, c)
	}
	return dst, len(path) > 0
}

// any writes a google.protobuf.Any: the members of the message it holds beside
// its type URL, or the JSON form of a type that has one of its own as the
// member value. A message whose type no set declares is the base64 text of its
// bytes, and so is one without a JSON form for a tolerant Codec. For one that
// explains, bytes that are no message of their type leave the Any without a
// form, and not the message that holds it.
func (w *walk) any(m *descriptor.Message, pieces []span) error {
	url, value, err := w.two(m, pieces)
	if err != nil {
		return err
	}
	if len(url.Data) == 0 && len(value.Data) == 0 {
		return w.write("{}")
	}
	name := url.Data
	if !utf8.Valid(name) {
		if !w.codec.tolerant {
			return w.fail(NoJSON, url.At, "has a type URL that is no valid UTF-8")
		}
		if name, err = w.valid(name, url.At); err != nil {
			return err
		}
	}
	if err := w.open('{'); err != nil {
		return err
	}
	w.out.AppendText(`"` + typeMember + `":`)
	if err := w.quote(name, url.At); err != nil {
		return err
	}
	if t := w.codec.typeOf(url.Data); t != nil {
		before := w.mark()
		err := w.typed(t, &value)
		if err == nil {
			return w.close('}')
		}
		switch e, ok := errors.AsType[*Error](err); {
		case !ok || e.Kind == TooLarge:
			return err
		case w.codec.explaining && e.Kind == NotMessage:
			w.undo(before)
			return w.fail(NoJSON, value.At, "is a google.protobuf.Any whose value is no message of its type")
		case !w.codec.tolerant:
			return err
		}
		w.undo(before)
	}
	if len(value.Data) > 0 {
		w.out.AppendText(`,"` + valueMember + `":`)
		if err := w.base64(value.Data, value.At); err != nil {
			return err
		}
	}
	return w.close('}')
}

// valid returns text with U+FFFD in the place of every run of bytes that are no
// UTF-8, in w.text.
func (w *walk) valid(text []byte, offset int) ([]byte, error) {
	size := cap(w.text)
	var ok bool
	if w.text, ok = w.widen(w.text[:0], validLen(text)); !ok {
		return nil, w.out.Err()
	}
	for broken := false; len(text) > 0; {
		c, n := utf8.DecodeRune(text)
		if c == utf8.RuneError && n == 1 {
			if !broken {
				w.text = utf8.AppendRune(w.text, c)
			}
			broken = true
		} else {
			w.text = append(w.text, text[:n]...)
			broken = false
		}
		text = text[n:]
	}
	if !charge[byte](&w.conversion, cap(w.text)-size) {
		return nil, w.tooLarge(offset)
	}
	return w.text, nil
}

// validLen returns how many bytes text has once U+FFFD stands in the place of every
// run of bytes that are no UTF-8.
func validLen(text []byte) int {
	size := 0
	for broken := false; len(text) > 0; {
		c, n := utf8.DecodeRune(text)
		switch wrong := c == utf8.RuneError && n == 1; {
		case !wrong:
			size, broken = size+n, false
		case !broken:
			size, broken = size+utf8.RuneLen(utf8.RuneError), true
		}
		text = text[n:]
	}
	return size
}

// typed writes the message of type t that value, the value of a
// google.protobuf.Any, holds.
func (w *walk) typed(t *descriptor.Message, value *wire.Record) error {
	content := payload(value)
	if !ownForm(t) {
		return w.members(t, content[:], nil, true)
	}
	w.out.AppendText(`,"` + valueMember + `":`)
	before := w.mark()
	return w.explain(before, w.message(t, content[:], nil))
}

// ownForm reports whether a type has a JSON form of its own, which a
// google.protobuf.Any holds as its member value.
func ownForm(m *descriptor.Message) bool {
	switch m.WellKnown() {
	case descriptor.NotWellKnown, descriptor.HTTPBody:
		return false
	default:
		return true
	}
}

// isNull reports whether null is a value of f, and not a field that is not
// set.
func isNull(f *descriptor.Field) bool {
	switch f.Kind() {
	case protoreflect.EnumKind:
		return f.Enum().Null()
	case protoreflect.MessageKind, protoreflect.GroupKind:
		return f.Message().WellKnown() == descriptor.Value
	default:
		return false
	}
}
