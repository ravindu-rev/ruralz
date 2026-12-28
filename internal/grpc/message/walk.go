// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package message

import (
	"errors"
	"hash/maphash"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor"
	"github.com/ravindu-rev/ruralz/internal/grpc/wire"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// maxMessage is the most bytes of an encoded message, as every protobuf
// library has it.
const maxMessage = 1<<31 - 1

// position returns an offset or an index as a span holds it.
func position(n int) uint32 {
	return uint32(n) //nolint:gosec // G115: no message is larger than maxMessage.
}

// span is a part of the encoded message.
type span struct{ start, end uint32 }

// run is a stretch of records of one field that follow one another.
type run struct {
	span
	// next is the next run of the field: its index plus one, or 0.
	next uint32
}

// held is a field that a message holds, and its runs: their indexes plus one.
type held struct {
	field       *descriptor.Field
	first, last uint32
}

// walk reads an encoded message by its type. The format lets a message hold
// its fields in any order, a list in several parts, and a message in several
// pieces that count as one. So a message is gathered first: one look at each
// of its records finds the runs of every field it holds. What is gathered
// lives on stacks that every message leaves as it found them.
type walk struct {
	conversion
	data []byte

	spans []span
	runs  []run
	held  []held
	// slots holds for each field of the message that is gathered, and then for
	// each of its oneofs, the index of the entry in held plus one.
	slots []uint32
	// tables are the hash tables of the maps that are open, and seed is that of
	// their hashes.
	tables []slot
	seed   maphash.Seed
	seeded bool
	// text is the string or the parameter that is put together.
	text []byte
	// unknown is set when a message held a record that its type does not
	// declare.
	unknown bool
	// deepest is for how many levels of messages an edit has memory.
	deepest int

	// values are the values of the fields that go to the path of a request, and
	// kept is how many bytes are reserved for the texts that outlive the walk:
	// theirs, and the content type of a google.api.HttpBody.
	values []PathValue
	kept   int64
	// own says that out is a Buffer of the walk alone, which goes with it.
	own bool
}

// newWalk returns a walk of data that appends at most limit bytes to to. The caller
// frees it.
func newWalk(c *Codec, to *jsonval.Buffer, data []byte, limit int) (*walk, error) {
	n := newConversion(c, to, limit)
	if len(data) > maxMessage {
		return nil, n.fail(TooLarge, 0, "has more bytes than a message may have")
	}
	if !n.take(jsonval.ListSize[walk](1)) {
		return nil, n.tooLarge(0)
	}
	return &walk{conversion: n, data: data}, nil
}

// free gives back what is reserved for the walk, of which nothing is needed any
// more. It may come again.
func (w *walk) free() {
	if w.out != nil {
		out, reserved, own := w.out, w.reserved, w.own
		*w = walk{}
		out.Release(reserved)
		if own {
			out.Drop()
		}
	}
}

// mark is how far a walk has come: the lengths of its result and its stacks,
// and its depth.
type mark struct{ out, spans, runs, held, tables, places, depth int }

// mark returns how far w has come.
func (w *walk) mark() mark {
	return mark{
		out: w.size(), spans: len(w.spans), runs: len(w.runs), held: len(w.held),
		tables: len(w.tables), places: len(w.places), depth: w.depth,
	}
}

// undo takes back what w wrote and put on its stacks since m, so that the value
// it was at gets another form.
func (w *walk) undo(m mark) {
	w.cut(m.out)
	w.places, w.depth = w.places[:m.places], m.depth
	w.spans, w.runs, w.held, w.tables = w.spans[:m.spans], w.runs[:m.runs], w.held[:m.held], w.tables[:m.tables]
}

// all returns the only piece of the whole message.
func (w *walk) all() [1]span { return [1]span{{end: position(len(w.data))}} }

// broken returns the error of bytes that are no records.
func (w *walk) broken(offset int, err error) error {
	if errors.Is(err, wire.ErrTruncated) {
		return w.fail(NotMessage, offset, "ends inside a record")
	}
	return w.fail(NotMessage, offset, "holds bytes that are no protobuf record")
}

// wireType returns the wire type of one value of a kind.
func wireType(k protoreflect.Kind) protowire.Type {
	switch k {
	case protoreflect.Fixed32Kind, protoreflect.Sfixed32Kind, protoreflect.FloatKind:
		return protowire.Fixed32Type
	case protoreflect.Fixed64Kind, protoreflect.Sfixed64Kind, protoreflect.DoubleKind:
		return protowire.Fixed64Type
	case protoreflect.StringKind, protoreflect.BytesKind, protoreflect.MessageKind:
		return protowire.BytesType
	case protoreflect.GroupKind:
		return protowire.StartGroupType
	default:
		return protowire.VarintType
	}
}

// packable reports whether a list of values of a kind may be packed.
func packable(k protoreflect.Kind) bool {
	switch wireType(k) {
	case protowire.BytesType, protowire.StartGroupType:
		return false
	default:
		return true
	}
}

// reads reports whether a record of type t holds values of f. A list of
// numbers comes packed or not, whatever the field declares. Another type is
// that of an unknown field, as every protobuf library treats it.
func reads(f *descriptor.Field, t protowire.Type) bool {
	return t == wireType(f.Kind()) || (t == protowire.BytesType && f.Repeated() && packable(f.Kind()))
}

// frame is where the fields of one message begin on the stacks of a walk.
type frame struct{ held, runs int }

// gather finds the runs of the fields that the message m in pieces holds, as
// the entries of w.held from the held of the frame on, in the order in which
// the message holds them first, where the fields of a oneof count as one. The
// caller releases the frame.
func (w *walk) gather(m *descriptor.Message, pieces []span) (frame, error) {
	return w.gatherOnly(m, pieces, nil)
}

// gatherOnly is gather for a caller that reads the fields of p and no others,
// or every field when p is nil. It reads past the records of the others, which
// take no place, but notes the fields that unset one of p.
func (w *walk) gatherOnly(m *descriptor.Message, pieces []span, p *plan) (frame, error) {
	base := frame{held: len(w.held), runs: len(w.runs)}
	if n := m.Len() + m.Oneofs(); n > len(w.slots) && !blank(&w.conversion, &w.slots, n) {
		return base, w.tooLarge(0)
	}
	err := w.collect(m, pieces, p)
	w.forget(m, base)
	return base, err
}

// collect notes the records of the message m in pieces that belong to the
// fields of p, or to any field when p is nil.
func (w *walk) collect(m *descriptor.Message, pieces []span, p *plan) error {
	for _, piece := range pieces {
		r := wire.NewReader(w.data[piece.start:piece.end])
		var rec wire.Record
		for {
			ok, err := r.Next(&rec)
			if err != nil {
				return w.broken(int(piece.start)+r.Offset(), err)
			}
			if !ok {
				break
			}
			w.count(&rec)
			f := m.ByNumber(int32(rec.Number))
			if f == nil || !reads(f, rec.Type) {
				w.unknown = true
				continue
			}
			if p != nil && !p.needs(f) {
				continue
			}
			if !w.note(m, f, span{piece.start + position(rec.Start), piece.start + position(rec.End)}) {
				return w.tooLarge(int(piece.start) + rec.Start)
			}
		}
	}
	return nil
}

// count counts the reading of rec.
func (w *walk) count(rec *wire.Record) {
	w.steps++
	if rec.Type == protowire.StartGroupType {
		w.steps += len(rec.Data)
	}
}

// forget clears the slots that gathering m used.
func (w *walk) forget(m *descriptor.Message, base frame) {
	for i := base.held; i < len(w.held); i++ {
		f := w.held[i].field
		w.slots[f.Index()] = 0
		if o := f.Oneof(); o >= 0 {
			w.slots[m.Len()+o] = 0
		}
	}
}

// release takes the fields of a message off the stacks.
func (w *walk) release(base frame) {
	w.held, w.runs = w.held[:base.held], w.runs[:base.runs]
}

// note adds the record at to the runs of f. It reports whether that is within
// the limit.
func (w *walk) note(m *descriptor.Message, f *descriptor.Field, at span) bool {
	var ok bool
	slot := &w.slots[f.Index()]
	if *slot == 0 {
		o := f.Oneof()
		if o >= 0 && w.slots[m.Len()+o] != 0 {
			// The field of a oneof that comes last is the one that is set. It
			// takes the place of the one before it, whose value is gone, even
			// when that field comes again.
			*slot = w.slots[m.Len()+o]
			h := &w.held[*slot-1]
			w.slots[h.field.Index()] = 0
			w.runs[h.first-1] = run{span: at}
			*h = held{field: f, first: h.first, last: h.first}
			return true
		}
		if w.held, ok = push(&w.conversion, w.held, held{field: f}, shared); !ok {
			return false
		}
		*slot = position(len(w.held))
		if o >= 0 {
			w.slots[m.Len()+o] = *slot
		}
	}
	h := &w.held[*slot-1]
	if h.last != 0 {
		switch last := &w.runs[h.last-1]; {
		case !f.Repeated() && !f.IsMessage():
			// Of the values of a scalar only the last one counts, and it takes the
			// place of the one before it.
			last.span = at
			return true
		case last.end == at.start:
			last.end = at.end
			return true
		}
	}
	if w.runs, ok = push(&w.conversion, w.runs, run{span: at}, alone); !ok {
		return false
	}
	n := position(len(w.runs))
	if h.last == 0 {
		h.first = n
	} else {
		w.runs[h.last-1].next = n
	}
	h.last = n
	return true
}

// records reads the records of one field, one after another, each with its
// offsets in the data of the walk.
type records struct {
	w *walk
	// next is the index of the next run plus one, or 0.
	next uint32
	base int
	r    wire.Reader
}

// records returns the records of h.
func (w *walk) records(h held) records { return records{w: w, next: h.first} }

// each returns the records in at, a run that was gathered or a message.
func (w *walk) each(at span) records {
	return records{w: w, base: int(at.start), r: wire.NewReader(w.data[at.start:at.end])}
}

// read reads the next record into rec, and returns false after the last one.
func (r *records) read(rec *wire.Record) (bool, error) {
	for {
		ok, err := r.r.Next(rec)
		if err != nil {
			return false, r.w.broken(r.base+r.r.Offset(), err)
		}
		if ok {
			r.w.count(rec)
			rec.Start += r.base
			rec.End += r.base
			rec.At += r.base
			return true, nil
		}
		if r.next == 0 {
			return false, nil
		}
		at := r.w.runs[r.next-1]
		*r = records{w: r.w, next: at.next, base: int(at.start), r: wire.NewReader(r.w.data[at.start:at.end])}
	}
}

// last returns the last record of h, a field that is no list and no message:
// the one record that counts, and the only one that note keeps.
func (w *walk) last(h held) (wire.Record, error) {
	r := w.each(w.runs[h.last-1].span)
	var rec wire.Record
	_, err := r.read(&rec)
	return rec, err
}

// payload returns the place of the message that rec holds.
func payload(rec *wire.Record) [1]span {
	return [1]span{{position(rec.At), position(rec.At + len(rec.Data))}}
}

// pieces pushes the pieces of the message that h holds, from the returned
// index of w.spans on, which the caller cuts back.
func (w *walk) pieces(h held) (int, error) {
	base := len(w.spans)
	r := w.records(h)
	var rec wire.Record
	for {
		ok, err := r.read(&rec)
		if err != nil || !ok {
			return base, err
		}
		if w.spans, ok = push(&w.conversion, w.spans, payload(&rec)[0], shared); !ok {
			return base, w.tooLarge(rec.Start)
		}
	}
}

// bits returns what a record of a kind holds: the bits of a number, sign
// extended to 64 for a signed one of 32, and 0 or 1 for a boolean.
func bits(k protoreflect.Kind, v uint64) uint64 {
	switch k {
	case protoreflect.BoolKind:
		return min(v, 1)
	case protoreflect.Int32Kind, protoreflect.EnumKind, protoreflect.Sfixed32Kind:
		return signed(wire.Int32(v))
	case protoreflect.Uint32Kind:
		return uint64(wire.Uint32(v))
	case protoreflect.Sint32Kind:
		return uint64(protowire.DecodeZigZag(uint64(wire.Uint32(v)))) //nolint:gosec // G115: the bits of the number.
	case protoreflect.Sint64Kind:
		return uint64(protowire.DecodeZigZag(v)) //nolint:gosec // G115: the bits of the number.
	default:
		return v
	}
}

// signed returns the bits of v, sign extended.
func signed(v int32) uint64 {
	return uint64(int64(v)) //nolint:gosec // G115: the bits of the number.
}

// packed reads the numbers of a packed record, one after another.
type packed struct {
	w    *walk
	b    []byte
	end  int
	kind protoreflect.Kind
}

// packed returns the numbers of rec, a packed record of f.
func (w *walk) packed(f *descriptor.Field, rec *wire.Record) packed {
	return packed{w: w, b: rec.Data, end: rec.End, kind: f.Kind()}
}

// read returns the bits of the next number, and false after the last one.
func (p *packed) read() (uint64, bool, error) {
	if len(p.b) == 0 {
		return 0, false, nil
	}
	p.w.steps++
	var v uint64
	var n int
	switch wireType(p.kind) {
	case protowire.Fixed32Type:
		var v32 uint32
		v32, n = protowire.ConsumeFixed32(p.b)
		v = uint64(v32)
	case protowire.Fixed64Type:
		v, n = protowire.ConsumeFixed64(p.b)
	default:
		v, n = protowire.ConsumeVarint(p.b)
	}
	if n < 0 {
		return 0, false, p.w.fail(NotMessage, p.end-len(p.b), "ends inside a number")
	}
	p.b = p.b[n:]
	return bits(p.kind, v), true, nil
}
