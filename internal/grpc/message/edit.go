// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package message

import (
	"cmp"
	"hash/maphash"
	"slices"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor"
	"github.com/ravindu-rev/ruralz/internal/grpc/wire"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// WriteEdited writes the message of type m that data encodes to to, as somebody
// changed it in its JSON form: text is what became of the text that
// [Codec.WriteJSON] gives for data. The records of data that the types do not
// declare have no JSON form, so they are carried over, each to the message
// that held it:
//
//   - The message itself and the message of a field that is still set are the
//     same as before, and so are the value of a map under its key and what a
//     google.protobuf.Any holds while its type stays.
//   - An element of a list is the one that had its content before, wherever it
//     stood. Those with new content are the ones at their places when the list
//     kept its length and no other element moved.
//   - A message that is gone takes its records along.
//
// When a message with such records is gone and another one of its type has
// come, it may have moved, and nothing says so: that is an [Unplaced] error,
// so that no record is lost unnoticed. The other errors are those of
// [Codec.WriteWire], where limit bounds the message without the records, the
// one with them, and what reading each of the two holds beside them. A caller
// whose text was not changed keeps data.
func (c *Codec) WriteEdited(to *jsonval.Buffer, m *descriptor.Message, data, text []byte, limit int) error {
	before, err := newWalk(c, to, data, limit)
	if err != nil {
		return err
	}
	defer before.free()
	whole := before.all()
	strange := false
	if err := before.messages(m, whole[:], func(_ *descriptor.Message, s bool) { strange = strange || s }); err != nil {
		return err
	}
	if !strange {
		before.free()
		return c.WriteWire(to, m, text, limit, Refuse)
	}
	// The message without the records, and what the walk of it writes: nothing.
	var edited, none jsonval.Buffer
	edited.Reset(to, 0)
	defer edited.Drop()
	if err := c.WriteWire(&edited, m, text, limit, Refuse); err != nil {
		return err
	}
	none.Reset(to, 0)
	after, err := newWalk(c, &none, edited.Bytes(), limit)
	if err != nil {
		return err
	}
	defer after.free()
	if err := newEditor(before, after).edit(m); err != nil {
		return err
	}
	return to.Err()
}

// maxMessages is how many messages lie in one another at the most in one with
// a JSON form: an object of a google.protobuf.Struct takes three, the struct,
// the entry of its map and the value.
const maxMessages = 4 * maxDepth

// descend goes one message deeper.
func (w *walk) descend(pieces []span) error {
	if w.depth++; w.depth > maxMessages {
		return w.fail(NoJSON, begin(pieces), "nests deeper than the 64 levels of a JSON text")
	}
	if w.depth > w.deepest {
		// Each level holds the record that it is at, and the place of a message in it.
		if !w.take(jsonval.ListSize[wire.Record](1) + jsonval.ListSize[span](1)) {
			return w.tooLarge(begin(pieces))
		}
		w.deepest = w.depth
	}
	return nil
}

// forEach calls yield with each record of h.
func (w *walk) forEach(h held, yield func(rec *wire.Record) error) error {
	r := w.records(h)
	var rec wire.Record
	for {
		ok, err := r.read(&rec)
		if err != nil || !ok {
			return err
		}
		if err := yield(&rec); err != nil {
			return err
		}
	}
}

// messages calls visit with the type of every message in pieces, m itself
// first, and whether it holds a record that the type does not declare.
func (w *walk) messages(m *descriptor.Message, pieces []span, visit func(m *descriptor.Message, strange bool)) error {
	if err := w.descend(pieces); err != nil {
		return err
	}
	w.unknown = false
	base, err := w.gather(m, pieces)
	if err != nil {
		return err
	}
	visit(m, w.unknown)
	if m.WellKnown() == descriptor.Any {
		t, content, err := w.packedIn(base)
		if err != nil {
			return err
		}
		if t != nil {
			if err := w.messages(t, content[:], visit); err != nil {
				return err
			}
		}
	}
	for i := base.held; i < len(w.held); i++ {
		h := w.held[i]
		if !h.field.IsMessage() {
			continue
		}
		if h.field.Repeated() {
			err = w.forEach(h, func(rec *wire.Record) error {
				one := payload(rec)
				return w.messages(h.field.Message(), one[:], visit)
			})
		} else {
			err = w.single(h, func(pieces []span) error {
				return w.messages(h.field.Message(), pieces, visit)
			})
		}
		if err != nil {
			return err
		}
	}
	w.release(base)
	w.depth--
	return nil
}

// single calls f with the pieces of the message that h holds.
func (w *walk) single(h held, f func(pieces []span) error) error {
	from, err := w.pieces(h)
	if err != nil {
		return err
	}
	if err := f(w.spans[from:]); err != nil {
		return err
	}
	w.spans = w.spans[:from]
	return nil
}

// packedIn returns the type and the place of the message in the
// google.protobuf.Any that was gathered at base, or nil for a type that no set
// declares.
func (w *walk) packedIn(base frame) (*descriptor.Message, [1]span, error) {
	var url, value wire.Record
	for _, h := range w.held[base.held:] {
		var err error
		switch h.field.Number() {
		case 1:
			url, err = w.last(h)
		case 2:
			value, err = w.last(h)
		default:
		}
		if err != nil {
			return nil, [1]span{}, err
		}
	}
	return w.codec.typeOf(url.Data), payload(&value), nil
}

// editor carries records over from the message before an edit, which is that of
// its walk, to the one after it.
type editor struct {
	*walk
	after *walk
	// gone are the types of the messages that the edit took out with records
	// that the type does not declare, and come those of the messages that it
	// put in.
	gone, come table[*descriptor.Message, bool]
}

// newEditor returns the editor of the messages before and after an edit.
func newEditor(before, after *walk) *editor {
	before.seed, before.seeded = maphash.MakeSeed(), true
	return &editor{walk: before, after: after}
}

// edit appends the message of type m after the edit, with the records that it
// carries over.
func (e *editor) edit(m *descriptor.Message) error {
	was, now := e.all(), e.after.all()
	if err := e.merge(m, was[:], now[:]); err != nil {
		return err
	}
	if err := e.out.Err(); err != nil {
		// Not all of the types may be there.
		return err
	}
	for m := range e.gone.at {
		if e.come.at[m] {
			return e.unplaced(m)
		}
	}
	return nil
}

// unplaced returns the error of a message of type m that may have moved.
func (e *editor) unplaced(m *descriptor.Message) error {
	e.places = e.places[:0]
	return e.fail(Unplaced, -1, "was changed so that nothing says which "+descriptor.Quote(m.Name())+" has the fields that the descriptor set does not declare")
}

// leave notes the message m in pieces, which the edit took out.
func (e *editor) leave(m *descriptor.Message, pieces []span) error {
	return e.messages(m, pieces, func(m *descriptor.Message, strange bool) {
		if strange {
			e.gone.set(&e.conversion, m, true)
		}
	})
}

// enters notes the message m in pieces, which the edit put in.
func (e *editor) enters(m *descriptor.Message, pieces []span) error {
	return e.after.messages(m, pieces, func(m *descriptor.Message, _ bool) { e.come.set(&e.conversion, m, true) })
}

// keepRecord appends a record of the message after the edit as it is.
func (e *editor) keepRecord(rec *wire.Record) error {
	return e.bytes(e.after.data[rec.Start:rec.End])
}

// bytes appends b.
func (e *editor) bytes(b []byte) error {
	if !e.room(len(b)) {
		return e.tooLarge(-1)
	}
	e.out.Append(b)
	return e.out.Err()
}

// merge appends the content of the message m as it is after the edit, and then
// the records from before it that m does not declare.
func (e *editor) merge(m *descriptor.Message, was, now []span) error {
	if err := e.descend(was); err != nil {
		return err
	}
	before, err := e.gather(m, was)
	if err != nil {
		return err
	}
	after, err := e.after.gather(m, now)
	if err != nil {
		return err
	}
	if m.WellKnown() == descriptor.Any {
		err = e.packedMessage(before, after)
	} else {
		err = e.fields(before, after)
	}
	if err != nil {
		return err
	}
	e.after.release(after)
	e.release(before)
	e.depth--
	for _, piece := range was {
		r := e.each(piece)
		var rec wire.Record
		for {
			ok, err := r.read(&rec)
			if err != nil {
				return err
			}
			if !ok {
				break
			}
			if f := m.ByNumber(int32(rec.Number)); f != nil && reads(f, rec.Type) {
				continue
			}
			if err := e.bytes(e.data[rec.Start:rec.End]); err != nil {
				return err
			}
		}
	}
	return nil
}

// fields appends the fields that were gathered at after, each merged with the
// one that was gathered at before.
func (e *editor) fields(before, after frame) error {
	var had table[*descriptor.Field, held]
	fields := 0
	for _, h := range e.held[before.held:] {
		if h.field.IsMessage() {
			// An entry of the map takes some 40 bytes with what the map keeps free.
			if !charge[[5]uint64](&e.conversion, 1) || !had.set(&e.conversion, h.field, h) {
				return e.tooLarge(-1)
			}
			fields++
		}
	}
	for i := after.held; i < len(e.after.held); i++ {
		h := e.after.held[i]
		old := had.at[h.field]
		delete(had.at, h.field)
		if err := e.field(old, h); err != nil {
			return err
		}
	}
	for f, h := range had.at {
		err := e.forEach(h, func(rec *wire.Record) error {
			one := payload(rec)
			return e.leave(f.Message(), one[:])
		})
		if err != nil {
			return err
		}
	}
	had.drop(&e.conversion)
	discharge[[5]uint64](&e.conversion, fields)
	return nil
}

// field appends the field that h holds after the edit. old is what the message
// held of it before, if anything.
func (e *editor) field(old, h held) error {
	f := h.field
	switch {
	case !f.IsMessage():
		return e.after.forEach(h, e.keepRecord)
	case f.Map():
		return e.entries(f, old, h)
	case f.Repeated():
		return e.elements(f, old, h)
	}
	return e.after.single(h, func(now []span) error {
		if old.first == 0 {
			if err := e.enters(f.Message(), now); err != nil {
				return err
			}
			return e.after.forEach(h, e.keepRecord)
		}
		return e.single(old, func(was []span) error { return e.embed(f, was, now) })
	})
}

// embed appends a record of f with a message that is the same one before and
// after the edit.
func (e *editor) embed(f *descriptor.Field, was, now []span) error {
	e.tag(f)
	if f.Kind() == protoreflect.GroupKind {
		if err := e.merge(f.Message(), was, now); err != nil {
			return err
		}
		e.key(protowire.Number(f.Number()), protowire.EndGroupType)
		return e.check(-1)
	}
	start := e.begin()
	if err := e.merge(f.Message(), was, now); err != nil {
		return err
	}
	e.end(start)
	return e.check(-1)
}

// packedMessage appends the fields of a google.protobuf.Any after the edit.
func (e *editor) packedMessage(before, after frame) error {
	was, old, err := e.packedIn(before)
	if err != nil {
		return err
	}
	is, now, err := e.after.packedIn(after)
	if err != nil {
		return err
	}
	same := was != nil && was == is
	if was != nil && !same {
		if err := e.leave(was, old[:]); err != nil {
			return err
		}
	}
	if is != nil && !same {
		if err := e.enters(is, now[:]); err != nil {
			return err
		}
	}
	for i := after.held; i < len(e.after.held); i++ {
		h := e.after.held[i]
		if same && h.field.Number() == 2 {
			continue
		}
		if err := e.after.forEach(h, e.keepRecord); err != nil {
			return err
		}
	}
	if !same {
		return nil
	}
	mark := e.size()
	e.key(2, protowire.BytesType)
	start := e.begin()
	if err := e.merge(is, old[:], now[:]); err != nil {
		return err
	}
	if e.size() == start+1 {
		e.cut(mark)
		return e.out.Err()
	}
	e.end(start)
	return e.check(-1)
}

// entries appends the entries of the map f after the edit. An entry is the one
// that had its key.
func (e *editor) entries(f *descriptor.Field, old, h held) error {
	key := f.MapKey()
	from, err := e.index(old, 1)
	if err != nil {
		return err
	}
	to, err := e.after.index(h, 1)
	if err != nil {
		return err
	}
	had, has := e.slotsFrom(from), e.after.slotsFrom(to)
	err = e.after.forEach(h, func(rec *wire.Record) error {
		var number [8]byte
		k, err := e.after.keyOf(key, rec, &number)
		if err != nil {
			return err
		}
		at, err := e.lookup(had, key, k)
		if err != nil {
			return err
		}
		was, now := payload(&at), payload(rec)
		if at.End > 0 {
			return e.embed(f, was[:], now[:])
		}
		if err := e.enters(f.Message(), now[:]); err != nil {
			return err
		}
		return e.keepRecord(rec)
	})
	if err != nil {
		return err
	}
	err = e.forEach(old, func(rec *wire.Record) error {
		var number [8]byte
		k, err := e.keyOf(key, rec, &number)
		if err != nil || !e.newest(had, k, rec) {
			return err
		}
		at, err := e.after.lookup(has, key, k)
		if err != nil || at.End > 0 {
			return err
		}
		was := payload(rec)
		return e.leave(f.Message(), was[:])
	})
	e.tables, e.after.tables = e.tables[:from], e.after.tables[:to]
	return err
}

// lookup returns the entry of a key in table, the zero record for none.
func (w *walk) lookup(table []slot, f *descriptor.Field, key []byte) (wire.Record, error) {
	if table == nil {
		return wire.Record{}, nil
	}
	for i, tag := w.hash(table, key); table[i].at != 0; i = (i + 1) & (len(table) - 1) {
		if table[i].tag != tag {
			continue
		}
		rec, same, err := w.sameKey(f, key, table[i])
		if err != nil || same {
			return rec, err
		}
	}
	return wire.Record{}, nil
}

// element is an element of a list: where its record and the message in it
// begin and end, a hash of what the types declare of it and one of all its
// bytes, whether it holds a record that they do not declare, and which element
// of the other list it is, or -1.
type element struct {
	record, content span
	known, exact    uint64
	other           int32
	strange         bool
}

// list returns the elements of the list that h holds in w.
func (e *editor) list(w *walk, h held) ([]element, error) {
	n := 0
	if err := w.forEach(h, func(*wire.Record) error { n++; return nil }); err != nil || n == 0 {
		return nil, err
	}
	// Each comes with its index in byContent.
	if !charge[element](&w.conversion, n) || !charge[int32](&w.conversion, n) || !w.take(listed(n)) {
		return nil, w.tooLarge(-1)
	}
	list := make([]element, 0, n)
	err := w.forEach(h, func(rec *wire.Record) error {
		w.unknown = false
		one := payload(rec)
		known, err := e.digest(w, h.field.Message(), one[:])
		if err != nil {
			return err
		}
		list = append(list, element{
			record:  span{position(rec.Start), position(rec.End)},
			content: one[0],
			known:   known,
			exact:   maphash.Bytes(e.seed, rec.Data),
			other:   -1,
			strange: w.unknown,
		})
		return nil
	})
	return list, err
}

// listed returns what a list of n elements takes with their indexes.
func listed(n int) int64 { return jsonval.ListSize[element](n) + jsonval.ListSize[int32](n) }

// drop takes back what the function list charged and reserved for so many elements,
// which are gone.
func (w *walk) drop(n int) {
	discharge[element](&w.conversion, n)
	discharge[int32](&w.conversion, n)
	w.give(listed(n))
}

// elements appends the elements of the list f after the edit.
func (e *editor) elements(f *descriptor.Field, old, h held) error {
	was, err := e.list(e.walk, old)
	if err != nil {
		return err
	}
	now, err := e.list(e.after, h)
	if err != nil {
		return err
	}
	if err := e.pair(f.Message(), was, now); err != nil {
		return err
	}
	for i := range now {
		one := [1]span{now[i].content}
		if now[i].other >= 0 {
			before := [1]span{was[now[i].other].content}
			if err := e.embed(f, before[:], one[:]); err != nil {
				return err
			}
			continue
		}
		if err := e.enters(f.Message(), one[:]); err != nil {
			return err
		}
		if err := e.bytes(e.after.data[now[i].record.start:now[i].record.end]); err != nil {
			return err
		}
	}
	for i := range was {
		if was[i].other < 0 {
			one := [1]span{was[i].content}
			if err := e.leave(f.Message(), one[:]); err != nil {
				return err
			}
		}
	}
	e.drop(len(was))
	e.after.drop(len(now))
	return nil
}

// pair finds which element before the edit each one after it is.
func (e *editor) pair(m *descriptor.Message, was, now []element) error {
	olds, news := byContent(was), byContent(now)
	kept := len(was) == len(now)
	for len(olds) > 0 && len(news) > 0 {
		o, n := alike(was, olds), alike(now, news)
		switch known, other := was[olds[0]].known, now[news[0]].known; {
		case known < other:
			olds = olds[o:]
			continue
		case known > other:
			news = news[n:]
			continue
		}
		free := interchangeable(was, olds[:o])
		if n < o && !free {
			return e.unplaced(m)
		}
		if free {
			atOnePlace(was, now, olds[:o], news[:n])
		}
		kept = inOrder(was, now, olds[:o], news[:n]) && kept
		olds, news = olds[o:], news[n:]
	}
	if kept {
		for i := range now {
			was[i].other, now[i].other = position32(i), position32(i)
		}
	}
	return nil
}

// atOnePlace pairs those of the elements olds and news, which have one content,
// that stand at one place.
func atOnePlace(was, now []element, olds, news []int32) {
	for len(olds) > 0 && len(news) > 0 {
		switch o, n := olds[0], news[0]; {
		case o < n:
			olds = olds[1:]
		case o > n:
			news = news[1:]
		default:
			was[o].other, now[n].other = n, o
			olds, news = olds[1:], news[1:]
		}
	}
}

// inOrder pairs the elements olds and news that have no other yet, in their
// order, as far as there are both. It reports whether all of them stand at one
// place.
func inOrder(was, now []element, olds, news []int32) bool {
	kept := true
	for {
		for len(olds) > 0 && was[olds[0]].other >= 0 {
			olds = olds[1:]
		}
		for len(news) > 0 && now[news[0]].other >= 0 {
			news = news[1:]
		}
		if len(olds) == 0 || len(news) == 0 {
			return kept
		}
		o, n := olds[0], news[0]
		was[o].other, now[n].other = n, o
		kept = kept && o == n
	}
}

// byContent returns the indexes of list by the content of the elements, and
// for equal ones in the order of the list.
func byContent(list []element) []int32 {
	at := make([]int32, len(list))
	for i := range at {
		at[i] = position32(i)
	}
	slices.SortFunc(at, func(a, b int32) int {
		return cmp.Or(cmp.Compare(list[a].known, list[b].known), cmp.Compare(a, b))
	})
	return at
}

// alike returns how many of the elements at the front of at have the content
// of the first.
func alike(list []element, at []int32) int {
	n := 1
	for n < len(at) && list[at[n]].known == list[at[0]].known {
		n++
	}
	return n
}

// interchangeable reports whether it does not matter which of the elements at
// goes, all of which have one content: none has a record that the types do not
// declare, or all have the same ones.
func interchangeable(list []element, at []int32) bool {
	strange, same := false, true
	for _, i := range at {
		strange = strange || list[i].strange
		same = same && list[i].exact == list[at[0]].exact
	}
	return same || !strange
}

// digest returns a hash of what the message m in pieces of w holds and the
// types declare, which depends neither on the order of the fields nor on that
// of the entries of a map. Nobody can choose two messages with one hash, since
// each editor has a seed of its own.
func (e *editor) digest(w *walk, m *descriptor.Message, pieces []span) (uint64, error) {
	if err := w.descend(pieces); err != nil {
		return 0, err
	}
	base, err := w.gather(m, pieces)
	if err != nil {
		return 0, err
	}
	var sum uint64
	packed := false
	if m.WellKnown() == descriptor.Any {
		t, content, err := w.packedIn(base)
		if err != nil {
			return 0, err
		}
		if packed = t != nil; packed {
			inner, err := e.digest(w, t, content[:])
			if err != nil {
				return 0, err
			}
			sum = e.mix(0, inner)
		}
	}
	for i := base.held; i < len(w.held); i++ {
		h := w.held[i]
		if packed && h.field.Number() == 2 {
			continue
		}
		v, some, err := e.fieldDigest(w, h)
		if err != nil {
			return 0, err
		}
		if some {
			sum += e.mix(uint64(position(h.field.Index()))+1, v)
		}
	}
	w.release(base)
	w.depth--
	return e.mix(1, sum), nil
}

// fieldDigest returns a hash of the value of the field that h holds, and false
// for a value that is no other than none.
func (e *editor) fieldDigest(w *walk, h held) (sum uint64, some bool, err error) {
	f := h.field
	switch {
	case f.Map():
		sum, err = e.mapDigest(w, h)
	case f.Repeated():
		return e.listDigest(w, h)
	case f.IsMessage():
		err = w.single(h, func(pieces []span) error {
			sum, err = e.digest(w, f.Message(), pieces)
			return err
		})
	default:
		var rec wire.Record
		if rec, err = w.last(h); err != nil {
			return 0, false, err
		}
		v := bits(f.Kind(), rec.Value)
		return e.scalarDigest(v, rec.Data), f.Presence() || v != 0 || len(rec.Data) > 0, nil
	}
	return sum, true, err
}

// scalarDigest returns a hash of a scalar.
func (e *editor) scalarDigest(v uint64, data []byte) uint64 {
	return e.mix(v, maphash.Bytes(e.seed, data))
}

// listDigest returns a hash of a list, and false for one without elements.
func (e *editor) listDigest(w *walk, h held) (sum uint64, some bool, err error) {
	f := h.field
	err = w.forEach(h, func(rec *wire.Record) error {
		if rec.Type != wireType(f.Kind()) {
			numbers := w.packed(f, rec)
			for {
				v, ok, err := numbers.read()
				if err != nil || !ok {
					return err
				}
				sum, some = e.mix(sum, e.scalarDigest(v, nil)), true
			}
		}
		some = true
		if !f.IsMessage() {
			sum = e.mix(sum, e.scalarDigest(bits(f.Kind(), rec.Value), rec.Data))
			return nil
		}
		one := payload(rec)
		v, err := e.digest(w, f.Message(), one[:])
		sum = e.mix(sum, v)
		return err
	})
	return sum, some, err
}

// mapDigest returns a hash of a map. An entry without its key or its value has
// the default one.
func (e *editor) mapDigest(w *walk, h held) (uint64, error) {
	f := h.field
	base, err := w.index(h, 1)
	if err != nil {
		return 0, err
	}
	table := w.slotsFrom(base)
	var sum uint64
	err = w.forEach(h, func(rec *wire.Record) error {
		var number [8]byte
		key, err := w.keyOf(f.MapKey(), rec, &number)
		if err != nil || !w.newest(table, key, rec) {
			return err
		}
		k := maphash.Bytes(e.seed, key)
		one := payload(rec)
		entry, err := w.gather(f.Message(), one[:])
		if err != nil {
			return err
		}
		var value held
		for _, h := range w.held[entry.held:] {
			if h.field == f.MapValue() {
				value = h
			}
		}
		var v uint64
		switch {
		case value.first != 0:
			v, _, err = e.fieldDigest(w, value)
		case f.MapValue().IsMessage():
			v, err = e.digest(w, f.MapValue().Message(), nil)
		default:
			v = e.scalarDigest(0, nil)
		}
		w.release(entry)
		sum += e.mix(k, v)
		return err
	})
	w.tables = w.tables[:base]
	return sum, err
}

// mix returns a hash of a and b.
func (e *editor) mix(a, b uint64) uint64 {
	var buf [16]byte
	return maphash.Bytes(e.seed, protowire.AppendFixed64(protowire.AppendFixed64(buf[:0], a), b))
}
