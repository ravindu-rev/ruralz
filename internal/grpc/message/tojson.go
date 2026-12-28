// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package message

import (
	"encoding/base64"
	"errors"
	"hash/maphash"
	"math"
	"strconv"
	"strings"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor"
	"github.com/ravindu-rev/ruralz/internal/grpc/wire"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// WriteJSON writes the JSON form of the message that data encodes, of type m, to
// to. Its members come in the order in which data first holds the fields, where
// those of a oneof count as one field. A record that m does not declare has no
// JSON form and is left out, as every protobuf library does.
//
// The error is an [*Error]: [NotMessage], [NoJSON], or [TooLarge] for a JSON
// form that has, with what the conversion holds beside it, more than limit
// bytes. Or it is that of the budget of to, from which all memory is taken. After
// an error to has a part of the form.
func (c *Codec) WriteJSON(to *jsonval.Buffer, m *descriptor.Message, data []byte, limit int) error {
	w, err := newWalk(c, to, data, limit)
	if err != nil {
		return err
	}
	defer w.free()
	before, pieces := w.mark(), w.all()
	if err := w.explain(before, w.message(m, pieces[:], nil)); err != nil {
		return err
	}
	return to.Err()
}

// AppendJSON is [Codec.WriteJSON] for a caller without a budget: it appends the
// JSON form to dst, which it returns as it was with an error.
func (c *Codec) AppendJSON(dst []byte, m *descriptor.Message, data []byte, limit int) ([]byte, error) {
	return appended(dst, func(to *jsonval.Buffer) error { return c.WriteJSON(to, m, data, limit) })
}

// explain takes the place of a value that turned out to have no JSON form, for
// a Codec that explains: it writes why that is, as a string, over what the walk
// wrote of the value since before. It returns err, the error of the value, when
// that is another one, and for every other Codec.
func (w *walk) explain(before mark, err error) error {
	e, ok := errors.AsType[*Error](err)
	if !ok || e.Kind != NoJSON || !w.codec.explaining {
		return err
	}
	w.undo(before)
	return w.quote([]byte(strings.TrimPrefix(e.Msg, "is ")), -1)
}

// WriteFieldJSON writes the JSON form of the value that field f has in the message
// that data encodes, of type m, to to. A field that the message does not hold has
// the value that it reads as: null for one with presence, else its default value,
// the empty list or the empty object of a map. The records of other fields are
// read past. limit and the errors are those of [Codec.WriteJSON].
func (c *Codec) WriteFieldJSON(to *jsonval.Buffer, m *descriptor.Message, f *descriptor.Field, data []byte, limit int) error {
	w, err := newWalk(c, to, data, limit)
	if err != nil {
		return err
	}
	defer w.free()
	pieces := w.all()
	if err := w.only(m, f, pieces[:]); err != nil {
		return err
	}
	return to.Err()
}

// AppendFieldJSON is [Codec.WriteFieldJSON] for a caller without a budget, as
// [Codec.AppendJSON] is.
func (c *Codec) AppendFieldJSON(dst []byte, m *descriptor.Message, f *descriptor.Field, data []byte, limit int) ([]byte, error) {
	return appended(dst, func(to *jsonval.Buffer) error { return c.WriteFieldJSON(to, m, f, data, limit) })
}

// only writes the value of field f of the message m in pieces.
func (w *walk) only(m *descriptor.Message, f *descriptor.Field, pieces []span) error {
	if _, err := w.gatherOnly(m, pieces, planOf(f)); err != nil {
		return err
	}
	w.at(place{field: f})
	for _, h := range w.held {
		if h.field == f {
			before := w.mark()
			if ok, err := w.value(h, nil); ok || err != nil {
				return w.explain(before, err)
			}
		}
	}
	switch {
	case f.Map():
		return w.write("{}")
	case f.Repeated():
		return w.write("[]")
	case f.Presence():
		return w.write("null")
	default:
		return w.unset(f)
	}
}

// write writes s, a few bytes that are not over the limit by much.
func (w *walk) write(s string) error {
	w.out.AppendText(s)
	return w.check(0)
}

// open begins an object or an array.
func (w *walk) open(c byte) error {
	if !w.enter() {
		return w.fail(NoJSON, -1, "nests deeper than the 64 levels of a JSON text")
	}
	w.out.AppendByte(c)
	return nil
}

// close ends an object or an array.
func (w *walk) close(c byte) error {
	w.depth--
	w.out.AppendByte(c)
	return w.check(0)
}

// message writes the message m in pieces. p are the fields inside it that go to
// the path of a request instead, or nil. It writes nothing for a message that
// is in the path as a whole and has a JSON form of its own.
func (w *walk) message(m *descriptor.Message, pieces []span, p *plan) error {
	if p != nil && ownForm(m) {
		return w.inPath(m, pieces, p)
	}
	switch m.WellKnown() {
	case descriptor.Any:
		return w.any(m, pieces)
	case descriptor.Timestamp, descriptor.Duration, descriptor.FieldMask:
		if err := w.plain(m, pieces); err != nil {
			return err
		}
		return w.quote(w.text, begin(pieces))
	case descriptor.Struct, descriptor.ListValue, descriptor.Wrapper:
		return w.bare(m, pieces)
	case descriptor.Value:
		return w.dynamic(m, pieces)
	default:
	}
	if err := w.open('{'); err != nil {
		return err
	}
	if err := w.members(m, pieces, p, false); err != nil {
		return err
	}
	return w.close('}')
}

// members writes the fields of m as members of the object that is open, but for
// those of p. after says that the object has a member already, the @type of a
// google.protobuf.Any.
func (w *walk) members(m *descriptor.Message, pieces []span, p *plan, after bool) error {
	base, err := w.gather(m, pieces)
	if err != nil {
		return err
	}
	typed := after
	for i := base.held; i < len(w.held); i++ {
		h := w.held[i]
		w.at(place{field: h.field})
		child := p.child(h.field)
		if child.leaf() {
			if err := w.capture(h, child); err != nil {
				return err
			}
			w.back()
			continue
		}
		mark := w.size()
		if after {
			w.out.AppendByte(',')
		}
		name := h.field.JSONName()
		if typed && name == typeMember {
			return w.fail(NoJSON, -1, "has the JSON name of the type of a google.protobuf.Any")
		}
		if out, ok := w.out.SpareString(name, len(":")); ok {
			if out, err = jsonval.AppendString(out, name); err != nil {
				return w.fail(NoJSON, -1, "has a name that is no valid UTF-8")
			}
			w.out.Set(append(out, ':'))
		}
		before := w.mark()
		ok, err := w.value(h, child)
		if err != nil {
			if err := w.explain(before, err); err != nil {
				return err
			}
			ok = true
		}
		w.back()
		if !ok || (child != nil && w.size()-before.out <= len("{}")) {
			// The value is a default one, or all that it holds is in the path.
			w.cut(mark)
			continue
		}
		after = true
	}
	w.release(base)
	return w.rest(p)
}

// value writes the value of the field that h holds. It returns false, with
// nothing written, for a value that the JSON form leaves out: the default of a
// field without presence, and a list without elements. p are the fields inside
// a message that go to the path of a request instead, or nil.
func (w *walk) value(h held, p *plan) (bool, error) {
	f := h.field
	switch {
	case f.Map():
		return true, w.entries(h)
	case f.Repeated():
		return w.list(h)
	case f.IsMessage():
		base, err := w.pieces(h)
		if err != nil {
			return false, err
		}
		if err := w.message(f.Message(), w.spans[base:], p); err != nil {
			return false, err
		}
		w.spans = w.spans[:base]
		return true, nil
	}
	rec, err := w.last(h)
	if err != nil {
		return false, err
	}
	if !f.Presence() && bits(f.Kind(), rec.Value) == 0 && len(rec.Data) == 0 {
		return false, nil
	}
	return true, w.record(f, &rec)
}

// unset writes the value of a field that is not set.
func (w *walk) unset(f *descriptor.Field) error {
	if f.IsMessage() {
		return w.message(f.Message(), nil, nil)
	}
	return w.record(f, &wire.Record{})
}

// list writes the elements of the list that h holds.
func (w *walk) list(h held) (bool, error) {
	mark, n := w.size(), 0
	if err := w.open('['); err != nil {
		return false, err
	}
	f := h.field
	r := w.records(h)
	var rec wire.Record
	for {
		ok, err := r.read(&rec)
		if err != nil {
			return false, err
		}
		if !ok {
			break
		}
		if rec.Type != wireType(f.Kind()) {
			numbers := w.packed(f, &rec)
			for {
				v, ok, err := numbers.read()
				if err != nil {
					return false, err
				}
				if !ok {
					break
				}
				w.element(&n)
				if err := w.scalar(f, v, nil, rec.At); err != nil {
					return false, err
				}
				w.back()
			}
			continue
		}
		w.element(&n)
		before := w.mark()
		if f.IsMessage() {
			pieces := payload(&rec)
			err = w.message(f.Message(), pieces[:], nil)
		} else {
			err = w.record(f, &rec)
		}
		if err := w.explain(before, err); err != nil {
			return false, err
		}
		w.back()
	}
	if n == 0 {
		w.depth--
		w.cut(mark)
		return false, nil
	}
	return true, w.close(']')
}

// element begins element n of a list.
func (w *walk) element(n *int) {
	if *n > 0 {
		w.out.AppendByte(',')
	}
	w.at(place{index: *n})
	*n++
}

// record writes the scalar that rec holds.
func (w *walk) record(f *descriptor.Field, rec *wire.Record) error {
	return w.scalar(f, bits(f.Kind(), rec.Value), rec.Data, rec.At)
}

// scalar writes a scalar or an enum: v are the bits of a number, data is a
// string or bytes, and offset where the value is.
func (w *walk) scalar(f *descriptor.Field, v uint64, data []byte, offset int) error {
	switch f.Kind() {
	case protoreflect.StringKind:
		return w.quote(data, offset)
	case protoreflect.BytesKind:
		return w.base64(data, offset)
	case protoreflect.EnumKind:
		w.enum(f.Enum(), wire.Int32(v))
	case protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind, protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
		w.digits(f.Kind(), v, true)
	default:
		w.digits(f.Kind(), v, !finite(f.Kind(), v))
	}
	return w.check(offset)
}

// maxDigits is how many bytes the text of a number or a boolean has at the most,
// that of a double with 17 digits behind five zeros, with the quotes around it.
const maxDigits = 32

// digits writes the number or the boolean of kind k whose bits are v, as a string
// when quoted is true.
func (w *walk) digits(k protoreflect.Kind, v uint64, quoted bool) {
	out, ok := w.out.Spare(maxDigits)
	switch {
	case !ok:
	case quoted:
		w.out.Set(append(appendDigits(append(out, '"'), k, v), '"'))
	default:
		w.out.Set(appendDigits(out, k, v))
	}
}

// enum writes an enum value: its name, its number when the enum declares
// none, and null for the value of google.protobuf.NullValue.
func (w *walk) enum(e *descriptor.Enum, v int32) {
	name, ok := e.ValueName(v)
	switch {
	case !ok:
		w.digits(protoreflect.EnumKind, signed(v), false)
	case e.Null():
		w.out.AppendText("null")
	default:
		w.out.AppendByte('"')
		w.out.AppendText(name)
		w.out.AppendByte('"')
	}
}

// finite reports whether JSON has a number or a literal for the value of kind
// k whose bits are v: it has none for a float that is no number or infinite.
func finite(k protoreflect.Kind, v uint64) bool {
	var f float64
	switch k {
	case protoreflect.FloatKind:
		f = float64(math.Float32frombits(wire.Uint32(v)))
	case protoreflect.DoubleKind:
		f = math.Float64frombits(v)
	default:
	}
	return !math.IsNaN(f) && !math.IsInf(f, 0)
}

// appendDigits appends the text of the number or the boolean of kind k whose
// bits are v.
func appendDigits(dst []byte, k protoreflect.Kind, v uint64) []byte {
	switch k {
	case protoreflect.BoolKind:
		return strconv.AppendBool(dst, v != 0)
	case protoreflect.Uint32Kind, protoreflect.Fixed32Kind, protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
		return strconv.AppendUint(dst, v, 10)
	case protoreflect.FloatKind:
		return appendFloat(dst, float64(math.Float32frombits(wire.Uint32(v))), 32)
	case protoreflect.DoubleKind:
		return appendFloat(dst, math.Float64frombits(v), 64)
	default:
		return strconv.AppendInt(dst, wire.Int64(v), 10)
	}
}

// appendFloat appends the shortest number that reads back as f in a type of
// size bits, in the form of ECMAScript, which the ProtoJSON mapping shares
// with every JSON library but for a negative zero, or the word for a value
// that is no number.
func appendFloat(dst []byte, f float64, size int) []byte {
	switch {
	case math.IsNaN(f):
		return append(dst, "NaN"...)
	case math.IsInf(f, 1):
		return append(dst, "Infinity"...)
	case math.IsInf(f, -1):
		return append(dst, "-Infinity"...)
	}
	abs := math.Abs(f)
	plain := abs == 0 || (abs >= 1e-6 && abs < 1e21)
	if size == 32 {
		// The two bounds are those of the type.
		plain = abs == 0 || (float32(abs) >= 1e-6 && float32(abs) < 1e21)
	}
	if plain {
		return strconv.AppendFloat(dst, f, 'f', -1, size)
	}
	start := len(dst)
	dst = strconv.AppendFloat(dst, f, 'e', -1, size)
	// The exponent has at least two digits, which ECMAScript writes as few as
	// it can.
	if n := len(dst); n-start >= 4 && dst[n-4] == 'e' && dst[n-2] == '0' {
		dst[n-2] = dst[n-1]
		dst = dst[:n-1]
	}
	return dst
}

// quote writes a string.
func (w *walk) quote(s []byte, offset int) error {
	n := len(s) + 2
	for _, c := range s {
		switch {
		case c >= 0x20 && c != '"' && c != '\\':
		case c == '"', c == '\\', c == '\b', c == '\t', c == '\n', c == '\f', c == '\r':
			n++
		default:
			n += 5
		}
	}
	if !w.room(n) {
		return w.tooLarge(offset)
	}
	out, ok := w.out.Spare(n)
	if !ok {
		return w.out.Err()
	}
	out, err := jsonval.AppendStringBytes(out, s)
	if w.out.Set(out); err != nil {
		return w.fail(NoJSON, offset, "is a string that is no valid UTF-8")
	}
	return nil
}

// base64 writes bytes.
func (w *walk) base64(b []byte, offset int) error {
	n := base64.StdEncoding.EncodedLen(len(b)) + 2
	if !w.room(n) {
		return w.tooLarge(offset)
	}
	out, ok := w.out.Spare(n)
	if !ok {
		return w.out.Err()
	}
	w.out.Set(append(base64.StdEncoding.AppendEncode(append(out, '"'), b), '"'))
	return nil
}

// slot is a place of the hash table of the entries of a map: where the last
// entry of a key begins, plus one, and a part of the hash of the key.
type slot struct{ at, tag uint32 }

// entries writes the entries of the map that h holds as an object. Of the
// entries with one key, the last one counts.
func (w *walk) entries(h held) error {
	if err := w.open('{'); err != nil {
		return err
	}
	base, err := w.index(h, 2)
	if err != nil {
		return err
	}
	table := w.slotsFrom(base)
	r := w.records(h)
	var rec wire.Record
	var number [8]byte
	for i, n := 0, 0; ; i++ {
		ok, err := r.read(&rec)
		if err != nil {
			return err
		}
		if !ok {
			break
		}
		w.at(place{index: i, entry: true})
		if table != nil {
			key, err := w.keyOf(h.field.MapKey(), &rec, &number)
			if err != nil {
				return err
			}
			if !w.newest(table, key, &rec) {
				w.back()
				continue
			}
		}
		if n++; n > 1 {
			w.out.AppendByte(',')
		}
		if err := w.entry(h.field, &rec); err != nil {
			return err
		}
		w.back()
	}
	w.tables = w.tables[:base]
	return w.close('}')
}

// entry writes the entry of the map f that rec holds as a member.
func (w *walk) entry(f *descriptor.Field, rec *wire.Record) error {
	pieces := payload(rec)
	base, err := w.gather(f.Message(), pieces[:])
	if err != nil {
		return err
	}
	var key, value held
	for _, h := range w.held[base.held:] {
		if h.field == f.MapKey() {
			key = h
		} else {
			value = h
		}
	}
	var k wire.Record
	if key.first != 0 {
		if k, err = w.last(key); err != nil {
			return err
		}
	}
	if f.MapKey().Kind() == protoreflect.StringKind {
		err = w.quote(k.Data, k.At)
	} else {
		w.digits(f.MapKey().Kind(), bits(f.MapKey().Kind(), k.Value), true)
	}
	if err != nil {
		return err
	}
	w.out.AppendByte(':')
	before := w.mark()
	if value.first == 0 {
		err = w.unset(f.MapValue())
	} else {
		err = w.entryValue(value)
	}
	if err := w.explain(before, err); err != nil {
		return err
	}
	w.release(base)
	return nil
}

// entryValue writes the value of a map entry, its default value too.
func (w *walk) entryValue(h held) error {
	if h.field.IsMessage() {
		_, err := w.value(h, nil)
		return err
	}
	rec, err := w.last(h)
	if err != nil {
		return err
	}
	return w.record(h.field, &rec)
}

// keyOf returns the key of the map entry that rec holds: the bytes of a string,
// or a number in eight bytes, which it puts into number.
func (w *walk) keyOf(f *descriptor.Field, rec *wire.Record, number *[8]byte) ([]byte, error) {
	r := w.each(payload(rec)[0])
	var member, key wire.Record
	for {
		ok, err := r.read(&member)
		if err != nil {
			return nil, err
		}
		if !ok {
			break
		}
		if int32(member.Number) == f.Number() && member.Type == wireType(f.Kind()) {
			key = member
		}
	}
	if f.Kind() == protoreflect.StringKind {
		return key.Data, nil
	}
	return protowire.AppendFixed64(number[:0], bits(f.Kind(), key.Value)), nil
}

// index puts the entries of the map that h holds into a hash table on
// w.tables, from the returned index on, unless there are fewer than least. An
// entry takes the place of an earlier one with its key.
func (w *walk) index(h held, least int) (int, error) {
	base := len(w.tables)
	n := 0
	r := w.records(h)
	var rec wire.Record
	for {
		ok, err := r.read(&rec)
		if err != nil {
			return base, err
		}
		if !ok {
			break
		}
		n++
	}
	if n < least {
		return base, nil
	}
	size := 4
	for size*3/4 < n {
		size *= 2
	}
	var ok bool
	if w.tables, ok = extend(&w.conversion, w.tables, size, shared); !ok {
		return base, w.tooLarge(rec.Start)
	}
	table := w.tables[base:]
	r = w.records(h)
	for {
		ok, err := r.read(&rec)
		if err != nil || !ok {
			return base, err
		}
		if err := w.insert(table, h.field.MapKey(), &rec); err != nil {
			return base, err
		}
	}
}

// slotsFrom returns the table that index put at base, or nil for none.
func (w *walk) slotsFrom(base int) []slot {
	if base == len(w.tables) {
		return nil
	}
	return w.tables[base:]
}

// hash returns the first place of a key in a table, and the tag of its slot.
func (w *walk) hash(table []slot, key []byte) (place int, tag uint32) {
	if !w.seeded {
		w.seed, w.seeded = maphash.MakeSeed(), true
	}
	h := maphash.Bytes(w.seed, key)
	return int(wire.Uint32(h)) & (len(table) - 1), wire.Uint32(h >> 32)
}

// insert puts the entry in rec into table.
func (w *walk) insert(table []slot, f *descriptor.Field, rec *wire.Record) error {
	var number [8]byte
	key, err := w.keyOf(f, rec, &number)
	if err != nil {
		return err
	}
	i, tag := w.hash(table, key)
	at := slot{at: position(rec.Start) + 1, tag: tag}
	for ; table[i].at != 0; i = (i + 1) & (len(table) - 1) {
		if table[i].tag != tag {
			continue
		}
		_, same, err := w.sameKey(f, key, table[i])
		if err != nil {
			return err
		}
		if same {
			break
		}
	}
	table[i] = at
	return nil
}

// sameKey returns the entry in s, and whether it has the key.
func (w *walk) sameKey(f *descriptor.Field, key []byte, s slot) (wire.Record, bool, error) {
	r := w.each(span{s.at - 1, position(len(w.data))})
	var rec wire.Record
	if _, err := r.read(&rec); err != nil {
		return rec, false, err
	}
	var number [8]byte
	have, err := w.keyOf(f, &rec, &number)
	return rec, string(have) == string(key), err
}

// newest reports whether the entry in rec is the one that table holds for its
// key.
func (w *walk) newest(table []slot, key []byte, rec *wire.Record) bool {
	for i, _ := w.hash(table, key); table[i].at != 0; i = (i + 1) & (len(table) - 1) {
		if table[i].at == position(rec.Start)+1 {
			return true
		}
	}
	return false
}
