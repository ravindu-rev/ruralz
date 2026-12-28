// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package message

import (
	"encoding/base64"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor"
	"github.com/ravindu-rev/ruralz/internal/grpc/wire"
	"github.com/ravindu-rev/ruralz/internal/httpfield"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// Parts are the parts of the HTTP request that carries a message.
type Parts struct {
	// Values are the values of the fields that the path binds, in the order of
	// the paths of the [Shape], not escaped.
	Values []string
	// Query is the query, escaped, without its question mark, or empty.
	Query []byte
	// Body is the body: JSON text, or the data of a google.api.HttpBody, which
	// shares the memory of the message. HasBody is false when there is none.
	Body    []byte
	HasBody bool
	// ContentType is the media type of a google.api.HttpBody, or "" for JSON.
	ContentType string
	// Held is how many bytes are reserved for the body, 0 for one that shares the
	// memory of the message, and Beside how many are for the rest. Whoever has the
	// parts gives them back when nothing refers to them any more.
	Held, Beside int64
}

// MaxQuery is how many bytes the query of a request has at the most that
// [Codec.Split] makes. A query repeats the name of a field for each element of a
// list, and so it may be hundreds of times as long as the message. It goes on
// the request line, which no server reads without a bound: the one here is that
// of a Node, the default of limits.maxRequestHeaderBytes
// (docs/architecture/02-configuration-model.md "Gateway").
const MaxQuery = 64 << 10

// PathValue is the value of a field that goes to the path of a request.
type PathValue struct {
	// Text is the value as a parameter has it, not escaped.
	Text string
	// Set is false when the message does not hold the field.
	Set bool
	// Long is true for a text that is longer than one may be, which is left
	// out.
	Long bool
}

// Split returns the parts of the HTTP request of shape s that carries the
// message that data encodes. The message is a [NoRequest] error when no request
// of the shape carries it whole: a field of the path is not set, a field of the
// query has no text, such as a map, or the query has more than [MaxQuery] bytes.
// A record that the type does not declare is left out, since neither JSON nor a
// query has a name for it. The parts, with what the conversion holds beside
// them, have at most limit bytes together, or the error is [TooLarge]. Their
// memory is reserved in b, and with an error none of it is.
func (c *Codec) Split(b jsonval.Budget, s *Shape, data []byte, limit int) (*Parts, error) {
	var w splitter
	defer w.free()
	if err := w.reset(c, b, s, data, limit); err != nil {
		return nil, err
	}
	pieces := w.all()
	if err := w.split(pieces[:]); err != nil {
		return nil, err
	}
	return w.whole()
}

// splitter walks a message to split it. What the walk writes is the body.
type splitter struct {
	*walk
	shape *Shape
	parts *Parts
	// prefix is what the name of a parameter begins with, escaped, and query the
	// query.
	prefix []byte
	query  jsonval.Buffer
}

// reset makes w, which is zero, a splitter of the message that data encodes. The caller
// has it on its stack, and frees it, after an error too.
func (w *splitter) reset(c *Codec, b jsonval.Budget, s *Shape, data []byte, limit int) (err error) {
	if w.walk, err = newAside(c, b, data, limit); err != nil {
		return err
	}
	w.shape, w.parts = s, &Parts{}
	w.query.Reset(b, 0)
	return w.bound(s)
}

// free gives back what is reserved for the splitter and not for its parts.
func (w *splitter) free() {
	w.query.Drop()
	if w.walk != nil {
		w.walk.free()
	}
}

// whole returns the parts of the message, which was read to its end.
func (w *splitter) whole() (*Parts, error) {
	for i, v := range w.values {
		if !v.Set {
			w.places = w.places[:0]
			for _, f := range w.shape.paths[i] {
				w.at(place{field: f})
			}
			return nil, w.fail(NoRequest, -1, "is in the path of the request, and is not set")
		}
	}
	p, n := w.parts, len(w.values)
	size := jsonval.ListSize[string](n)
	if !charge[string](&w.conversion, n) || !w.take(size) {
		return nil, w.tooLarge(-1)
	}
	if w.size() > 0 {
		body, held, err := w.out.Finish()
		if err != nil {
			return nil, err
		}
		p.Body, p.Held = body, held
	}
	if len(w.query.Bytes()) > 0 {
		query, held, err := w.query.Finish()
		if err != nil {
			w.out.Release(p.Held)
			return nil, err
		}
		p.Query, p.Beside = query, held
	}
	p.Values = make([]string, n)
	for i, v := range w.values {
		p.Values[i] = v.Text
	}
	// The texts are the caller's from here on, and so is their list.
	w.reserved -= w.kept + size
	p.Beside += w.kept + size
	return p, nil
}

// newAside returns a walk of data that writes nothing, or what it writes into a
// Buffer of its own with memory from b. The caller frees it.
func newAside(c *Codec, b jsonval.Budget, data []byte, limit int) (*walk, error) {
	var out jsonval.Buffer
	out.Reset(b, 0)
	w, err := newWalk(c, &out, data, limit)
	if err != nil {
		return nil, err
	}
	w.own = true
	return w, nil
}

// bound makes room for the values of the fields that the path binds.
func (w *walk) bound(s *Shape) error {
	if !charge[PathValue](&w.conversion, len(s.paths)) || !w.take(jsonval.ListSize[PathValue](len(s.paths))) {
		return w.tooLarge(-1)
	}
	w.values = make([]PathValue, len(s.paths))
	return nil
}

// split writes every field to its part.
func (w *splitter) split(pieces []span) error {
	s := w.shape
	switch {
	case s.whole && s.HTTPBody():
		return w.raw(s.message, pieces)
	case s.whole:
		if err := w.message(s.message, pieces, s.plan); err != nil {
			return err
		}
		w.parts.HasBody = true
		return nil
	default:
		return w.fields(s.message, pieces, s.plan)
	}
}

// fields writes the fields of the message m in pieces: to the body, or as
// parameters of the query. p are those that go to the path.
func (w *splitter) fields(m *descriptor.Message, pieces []span, p *plan) error {
	base, err := w.gather(m, pieces)
	if err != nil {
		return err
	}
	outer := len(w.places) == 0
	for i := base.held; i < len(w.held); i++ {
		h := w.held[i]
		child := p.child(h.field)
		w.at(place{field: h.field})
		switch {
		case child.leaf():
			err = w.capture(h, child)
		case outer && h.field == w.shape.body:
			err = w.body(h, child)
		default:
			err = w.parameter(m, h, child)
		}
		if err != nil {
			return err
		}
		w.back()
	}
	w.release(base)
	if outer && w.shape.body != nil && !w.parts.HasBody && !w.shape.body.Presence() {
		if err := w.empty(w.shape.body); err != nil {
			return err
		}
	}
	return w.rest(p)
}

// body writes the body, the field that h holds. p are the fields inside it that
// go to the path.
func (w *splitter) body(h held, p *plan) error {
	if w.shape.HTTPBody() {
		base, err := w.pieces(h)
		if err != nil {
			return err
		}
		return w.raw(h.field.Message(), w.spans[base:])
	}
	ok, err := w.value(h, p)
	w.parts.HasBody = ok && w.size() > 0
	return err
}

// empty writes a body that is a field without a value, a list or a map
// without elements or a scalar.
func (w *splitter) empty(f *descriptor.Field) error {
	var err error
	switch {
	case f.Map():
		err = w.write("{}")
	case f.Repeated():
		err = w.write("[]")
	default:
		err = w.unset(f)
	}
	w.parts.HasBody = true
	return err
}

// parameterName returns the name of the field f of m in a query: its JSON name,
// or the name of the .proto file when a query reads the JSON name as something
// else, for it has a point or begins as the name of an extension does. It
// returns false for a field whose other name is the JSON name of another one.
func parameterName(m *descriptor.Message, f *descriptor.Field) (string, bool) {
	name := f.JSONName()
	if f.Extension() || (!strings.Contains(name, ".") && !strings.HasPrefix(name, "[")) {
		return name, true
	}
	return f.Name(), m.ByJSON([]byte(f.Name())) == f
}

// parameter writes the field of m that h holds as parameters of the query. p
// are the fields inside it that go to the path.
func (w *splitter) parameter(m *descriptor.Message, h held, p *plan) error {
	f := h.field
	if f.Map() || (f.Repeated() && f.IsMessage()) {
		return w.fail(NoRequest, -1, "is a map or a list of messages, which no query carries")
	}
	if !w.enter() {
		return w.fail(NoRequest, -1, "nests deeper than the 64 levels of a JSON text")
	}
	name, ok := parameterName(m, f)
	if !ok {
		return w.fail(NoRequest, -1, "has no name that a query can carry")
	}
	mark := len(w.prefix)
	if w.prefix, ok = w.widen(w.prefix, escapedMost*len(name)+len(".")); !ok {
		return w.tooLarge(-1)
	}
	w.prefix = httpfield.AppendQueryEscape(w.prefix, name)
	var err error
	switch {
	case f.Repeated():
		err = w.elements(h)
	case f.IsMessage() && p == nil && asText(f.Message()):
		err = w.own(h)
	case f.IsMessage():
		err = w.inner(h, p)
	default:
		var rec wire.Record
		if rec, err = w.last(h); err != nil {
			break
		}
		if v := bits(f.Kind(), rec.Value); f.Presence() || v != 0 || len(rec.Data) > 0 {
			err = w.pair(f, v, rec.Data, rec.At)
		}
	}
	w.prefix = w.prefix[:mark]
	w.depth--
	return err
}

// elements writes the elements of a list, each as a parameter.
func (w *splitter) elements(h held) error {
	f := h.field
	r := w.records(h)
	var rec wire.Record
	for {
		ok, err := r.read(&rec)
		if err != nil || !ok {
			return err
		}
		if rec.Type == wireType(f.Kind()) {
			if err := w.pair(f, bits(f.Kind(), rec.Value), rec.Data, rec.At); err != nil {
				return err
			}
			continue
		}
		numbers := w.packed(f, &rec)
		for {
			v, ok, err := numbers.read()
			if err != nil {
				return err
			}
			if !ok {
				break
			}
			if err := w.pair(f, v, nil, rec.At); err != nil {
				return err
			}
		}
	}
}

// inner writes the fields of a message, each as a parameter with the name of
// the message before its own.
func (w *splitter) inner(h held, p *plan) error {
	base, err := w.pieces(h)
	if err != nil {
		return err
	}
	w.prefix = append(w.prefix, '.')
	before := len(w.query.Bytes())
	if err := w.fields(h.field.Message(), w.spans[base:], p); err != nil {
		return err
	}
	w.spans = w.spans[:base]
	if p == nil && len(w.query.Bytes()) == before {
		return w.fail(NoRequest, -1, "is a message without a field that is set, which no query carries")
	}
	return nil
}

// own writes a message whose JSON form is one string or one scalar as a
// parameter.
func (w *splitter) own(h held) error {
	m := h.field.Message()
	base, err := w.pieces(h)
	if err != nil {
		return err
	}
	pieces := w.spans[base:]
	if m.WellKnown() == descriptor.Wrapper {
		f := m.ByNumber(1)
		var one wire.Record
		if one, _, err = w.two(m, pieces); err == nil {
			err = w.pair(f, bits(f.Kind(), one.Value), one.Data, one.At)
		}
	} else if err = w.plain(m, pieces); err == nil {
		err = w.escaped(w.text, begin(pieces))
	}
	w.spans = w.spans[:base]
	return err
}

// pair writes a parameter whose value is a scalar.
func (w *splitter) pair(f *descriptor.Field, v uint64, data []byte, offset int) error {
	if err := w.scalarText(f, v, data, offset); err != nil {
		return err
	}
	return w.escaped(w.text, offset)
}

// escapedMost is how many bytes of a query stand for one of a text at the most.
const escapedMost = len("%00")

// escaped writes a parameter with the value text, which it escapes.
func (w *splitter) escaped(text []byte, offset int) error {
	q := &w.query
	before := len(q.Bytes())
	if before > 0 {
		q.AppendByte('&')
	}
	q.Append(w.prefix)
	q.AppendByte('=')
	// The text may be long, and the query is not.
	for part := range slices.Chunk(text, 1<<10) {
		if out, ok := q.Spare(escapedMost * len(part)); ok {
			q.Set(httpfield.AppendQueryEscape(out, part))
		}
		if !w.room(len(q.Bytes()) - before) {
			return w.tooLarge(offset)
		}
		if q.Err() != nil || len(q.Bytes()) > MaxQuery {
			break
		}
	}
	if err := q.Err(); err != nil {
		w.out.Fail(err)
		return err
	}
	if len(q.Bytes()) > MaxQuery {
		return w.fail(NoRequest, offset, "takes the query of the request over "+strconv.Itoa(MaxQuery)+" bytes")
	}
	w.aside += len(q.Bytes()) - before
	return w.check(offset)
}

// scalarText puts the text that a parameter or a path has for a scalar or an
// enum value into w.text: what a JSON string has for it, and for bytes base64
// in the alphabet of URLs, with its padding, which every reader takes.
func (w *walk) scalarText(f *descriptor.Field, v uint64, data []byte, offset int) error {
	if !w.room(len(data)) {
		return w.tooLarge(offset)
	}
	var name string
	var digits [maxDigits]byte
	switch f.Kind() {
	case protoreflect.StringKind:
		if !utf8.Valid(data) {
			return w.fail(NoJSON, offset, "is a string that is no valid UTF-8")
		}
	case protoreflect.BytesKind:
	case protoreflect.EnumKind:
		name, _ = f.Enum().ValueName(wire.Int32(v))
		fallthrough
	default:
		data = appendDigits(digits[:0], f.Kind(), v)
	}
	size, n := cap(w.text), len(data)
	switch {
	case f.Kind() == protoreflect.BytesKind:
		n = base64.URLEncoding.EncodedLen(n)
	case name != "":
		n = len(name)
	}
	var ok bool
	if w.text, ok = w.widen(w.text[:0], n); !ok {
		return w.tooLarge(offset)
	}
	switch {
	case f.Kind() == protoreflect.BytesKind:
		w.text = base64.URLEncoding.AppendEncode(w.text, data)
	case name != "":
		w.text = append(w.text, name...)
	default:
		w.text = append(w.text, data...)
	}
	if !charge[byte](&w.conversion, cap(w.text)-size) {
		return w.tooLarge(offset)
	}
	return nil
}

// capture keeps the value of the field that h holds for the path of the
// request, where p is the field.
func (w *walk) capture(h held, p *plan) error {
	rec, err := w.last(h)
	if err != nil {
		return err
	}
	f := h.field
	return w.keep(f, p, bits(f.Kind(), rec.Value), rec.Data, rec.At)
}

// inPath keeps what p has of the message m in pieces for the path of the
// request. The JSON form of m has no parts, so m holds nothing else.
func (w *walk) inPath(m *descriptor.Message, pieces []span, p *plan) error {
	base, err := w.gather(m, pieces)
	if err != nil {
		return err
	}
	for i := base.held; i < len(w.held); i++ {
		h := w.held[i]
		if child := p.child(h.field); child.leaf() {
			if err := w.capture(h, child); err != nil {
				return err
			}
			continue
		}
		rec, err := w.last(h)
		if err != nil {
			return err
		}
		if h.field.Presence() || h.field.Repeated() || bits(h.field.Kind(), rec.Value) != 0 || len(rec.Data) > 0 {
			return w.fail(NoRequest, begin(pieces), "is in the path in part, and its JSON form has no parts")
		}
	}
	w.release(base)
	return w.rest(p)
}

// keep keeps the text of a scalar for the path of the request.
func (w *walk) keep(f *descriptor.Field, p *plan, v uint64, data []byte, offset int) error {
	if err := w.scalarText(f, v, data, offset); err != nil {
		return err
	}
	w.aside += len(w.text)
	size := jsonval.StringSize(int64(len(w.text)))
	if !w.take(size) {
		return w.tooLarge(offset)
	}
	w.kept += size
	w.values[p.variable-1] = PathValue{Text: string(w.text), Set: true}
	return w.check(offset)
}

// rest keeps the default value of every field for the path that p has in the
// message which the walk leaves, and that the message does not hold: a field
// without presence is never unset.
func (w *walk) rest(p *plan) error {
	if p == nil {
		return nil
	}
	for _, c := range p.children {
		if c.plan.leaf() && !w.values[c.plan.variable-1].Set && !c.field.Presence() {
			if err := w.keep(c.field, c.plan, 0, nil, -1); err != nil {
				return err
			}
		}
	}
	return nil
}

// PathValues returns what the fields have that the path of a request of shape
// s binds, in the order of the paths, when the request carries the message that
// data encodes. It reads past the records of all other fields, so that of
// several shapes the one whose path holds the values is found without a
// [Codec.Split] by each.
//
// longest is how many bytes one text may have: of a longer one the result only
// says that it is. The texts, with what the conversion holds beside them, have
// at most limit bytes together, or the error is [TooLarge], as that of
// [Codec.Split]. Their memory is reserved in b: held bytes, which the caller
// gives back when nothing refers to the values any more.
func (c *Codec) PathValues(b jsonval.Budget, s *Shape, data []byte, longest, limit int) (values []PathValue, held int64, err error) {
	w, err := newAside(c, b, data, limit)
	if err != nil {
		return nil, 0, err
	}
	defer w.free()
	if err := w.bound(s); err != nil {
		return nil, 0, err
	}
	if s.plan != nil {
		pieces := w.all()
		if err := w.path(s.message, pieces[:], s.plan, longest); err != nil {
			return nil, 0, err
		}
	}
	held = w.kept + jsonval.ListSize[PathValue](len(w.values))
	w.reserved -= held
	return w.values, held, nil
}

// path keeps the values of the fields that p has in the message m in pieces.
func (w *walk) path(m *descriptor.Message, pieces []span, p *plan, longest int) error {
	base, err := w.gatherOnly(m, pieces, p)
	if err != nil {
		return err
	}
	for i := base.held; i < len(w.held); i++ {
		h := w.held[i]
		child := p.child(h.field)
		if child == nil {
			continue
		}
		w.at(place{field: h.field})
		if child.leaf() {
			err = w.short(h, child, longest)
		} else {
			err = w.deeper(h, child, longest)
		}
		if err != nil {
			return err
		}
		w.back()
	}
	w.release(base)
	return w.rest(p)
}

// short keeps the value of the field that h holds, where p is the field, when
// its text has at most longest bytes.
func (w *walk) short(h held, p *plan, longest int) error {
	rec, err := w.last(h)
	if err != nil {
		return err
	}
	// The text of bytes is longer than they are, and no other one is shorter
	// than its data.
	v := &w.values[p.variable-1]
	if len(rec.Data) <= longest {
		f := h.field
		if err := w.keep(f, p, bits(f.Kind(), rec.Value), rec.Data, rec.At); err != nil {
			return err
		}
	}
	if !v.Set || len(v.Text) > longest {
		size := jsonval.StringSize(int64(len(v.Text)))
		*v = PathValue{Set: true, Long: true}
		w.kept -= size
		w.give(size)
	}
	return nil
}

// deeper goes on with the message that h holds, where p are its fields.
func (w *walk) deeper(h held, p *plan, longest int) error {
	base, err := w.pieces(h)
	if err != nil {
		return err
	}
	err = w.path(h.field.Message(), w.spans[base:], p, longest)
	w.spans = w.spans[:base]
	return err
}
