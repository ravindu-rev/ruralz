// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package message_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/url"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/dynamicpb"

	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor/descriptortest"
	"github.com/ravindu-rev/ruralz/internal/grpc/message"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// request is a shape at random of a request for a message type.
type request struct {
	s     *schema
	typ   string
	shape *message.Shape
}

// randomRequest returns a request for a message of the type typ.
func randomRequest(tb testing.TB, r *rand.Rand, s *schema, typ string) request {
	tb.Helper()
	m := s.message(tb, typ)
	for {
		paths := make([][]*descriptor.Field, 0, 4)
		for range r.IntN(4) {
			var path []*descriptor.Field
			for at := m; at != nil && at.Len() > 0 && len(path) < 6; {
				f := at.Field(r.IntN(at.Len()))
				path, at = append(path, f), f.Message()
			}
			paths = append(paths, path)
		}
		whole := r.IntN(3) == 0
		var body *descriptor.Field
		if !whole && m.Len() > 0 && r.IntN(2) == 0 {
			body = m.Field(r.IntN(m.Len()))
		}
		// Most of what this makes is no shape. What is one has every sort of
		// path.
		if shape, err := message.NewShape(m, paths, whole, body); err == nil {
			return request{s: s, typ: typ, shape: shape}
		}
	}
}

// reads returns data as the protobuf library reads it, and false when it does
// not.
func (s *schema) reads(tb testing.TB, typ string, data []byte) (m *dynamicpb.Message, ok bool) {
	tb.Helper()
	m, ok, _ = s.tryRead(tb, typ, data)
	return m, ok
}

// tryRead is reads, and says whether the library failed at data rather than
// refuse it: it panics on an entry of a map with a boolean key that has no key,
// and on one that has a record with the number of the key and another wire type
// after the key.
func (s *schema) tryRead(tb testing.TB, typ string, data []byte) (m *dynamicpb.Message, ok, failed bool) {
	tb.Helper()
	m = s.oracle(tb, typ)
	defer func() {
		if recover() != nil {
			ok, failed = false, true
		}
	}()
	return m, proto.UnmarshalOptions{Resolver: s.files, AllowPartial: true}.Unmarshal(data, m) == nil, false
}

// kindOf returns the kind of an error of the package.
func kindOf(tb testing.TB, err error) message.Kind {
	tb.Helper()
	var e *message.Error
	if !errors.As(err, &e) {
		tb.Fatalf("the error %v is no *message.Error", err)
	}
	if e.Msg == "" || len(err.Error()) > 1024 || strings.ContainsAny(err.Error(), "\n\r") {
		tb.Errorf("the error %q is no sentence", err)
	}
	return e.Kind
}

// around splits the message data into the parts of a request and puts the
// message together again from them with codec. It returns false for a message
// that no request of the shape carries.
func (r request) around(tb testing.TB, codec *message.Codec, data []byte) ([]byte, bool) {
	tb.Helper()
	parts, err := split(tb, codec, r.shape, data, noLimit)
	if err != nil {
		if k := kindOf(tb, err); k != message.NoRequest && k != message.NoJSON && k != message.NotMessage {
			tb.Fatalf("Split(%x) = %v", data, err)
		}
		return nil, false
	}
	if values := pathValues(tb, r.s, r.shape, data); !slices.Equal(values, parts.Values) {
		tb.Fatalf("PathValues(%x) = %q, want %q", data, values, parts.Values)
	}
	b := newBuilder(tb, codec, r.shape, noLimit)
	for i, v := range parts.Values {
		if err := b.Bind(i, []byte(v)); err != nil {
			tb.Fatalf("Bind(%d, %q) = %v", i, v, err)
		}
	}
	for pair := range strings.SplitSeq(string(parts.Query), "&") {
		name, text, ok := strings.Cut(pair, "=")
		if !ok {
			continue
		}
		if err := b.Add(unescape(tb, name), unescape(tb, text)); err != nil {
			tb.Fatalf("Add(%q) = %v", pair, err)
		}
	}
	var out []byte
	if r.shape.HTTPBody() && parts.HasBody {
		out, err = b.AppendRaw(nil, parts.ContentType, parts.Body)
	} else {
		out, err = b.AppendJSON(nil, parts.Body)
	}
	if err != nil {
		tb.Fatalf("the parts %s of the message %x do not read back: %v", describe(parts), data, err)
	}
	return out, true
}

// unescape decodes a name or a value of a query.
func unescape(tb testing.TB, s string) []byte {
	tb.Helper()
	v, err := url.PathUnescape(s)
	if err != nil {
		tb.Fatal(err)
	}
	return []byte(v)
}

// same reports whether two encoded messages of a type are equal, but for the
// fields that the type does not declare.
func (s *schema) same(tb testing.TB, typ string, a, b []byte) bool {
	tb.Helper()
	x, y := s.unmarshal(tb, typ, a), s.unmarshal(tb, typ, b)
	descriptortest.Strip(s.files.Types, x)
	descriptortest.Strip(s.files.Types, y)
	return proto.Equal(x, y)
}

// messageTypes returns the names of the message types of s that a test goes
// over.
func (s *schema) messageTypes() []string {
	var names []string
	for _, name := range slices.Concat(everyType(), []string{"r.M0", "r.M1", "r.M2", "r.M3", "r.M4", "google.api.HttpBody", "google.protobuf.Any", "google.protobuf.Struct", "google.protobuf.Timestamp", "google.protobuf.Empty", "google.protobuf.StringValue", "google.protobuf.Value"}) {
		if s.set.Message(name) != nil {
			names = append(names, name)
		}
	}
	return names
}

// checkMessage holds the package to its promises for a message that has a JSON
// form: a request carries it whole or not at all, and an edit without a change
// changes nothing.
func checkMessage(t *testing.T, r request, m proto.Message) (carried bool) {
	t.Helper()
	data := marshal(t, m)
	if err := proto.CheckInitialized(m); err != nil {
		t.Fatal(err)
	}
	back, carried := r.around(t, r.s.codec, data)
	if carried && !r.s.same(t, r.typ, back, data) {
		t.Fatalf("the message %x of type %s comes back as %x", data, r.typ, back)
	}
	text := r.s.json(t, r.typ, data)
	edited, err := r.s.codec.AppendEdited(nil, r.s.message(t, r.typ), data, []byte(text), noLimit)
	if err != nil || !r.s.same(t, r.typ, edited, data) {
		t.Fatalf("AppendEdited(%x, %s) = %x, %v", data, text, edited, err)
	}
	return carried
}

// TestAnyRequestAndBack makes requests of every shape for messages of every
// type at random, and reads the messages back from them.
func TestAnyRequestAndBack(t *testing.T) {
	carried, total := 0, 0
	run := func(s *schema, seed uint64, rounds int) {
		f := newFiller(s, seed)
		for _, typ := range s.messageTypes() {
			for range rounds {
				r := randomRequest(t, f.Rand, s, typ)
				m := s.oracle(t, typ)
				f.Fill(m, 2)
				total++
				if checkMessage(t, r, m) {
					carried++
				}
			}
		}
	}
	run(newSchema(t), 1, 200)
	for seed := range uint64(150) {
		run(randomSchema(t, seed), seed, 3)
	}
	if carried < total/4 {
		t.Errorf("a request carries %d of %d messages, which shows little", carried, total)
	}
}

// checkBytes holds the package to its promises for any bytes: no function
// panics, and what has a JSON form reads back as the same message, without the
// required fields that it lacks.
func checkBytes(t *testing.T, r request, data []byte) {
	t.Helper()
	m := r.s.message(t, r.typ)
	text, err := r.s.codec.AppendJSON(nil, m, data, noLimit)
	if err != nil {
		if k := kindOf(t, err); k != message.NotMessage && k != message.NoJSON {
			t.Fatalf("AppendJSON(%x) = %v", data, err)
		}
	} else if err := jsonval.Validate(text, jsonval.ScanOptions{}); err != nil {
		t.Fatalf("AppendJSON(%x) = %s, which is no strict JSON: %v", data, text, err)
	}
	checkTolerant(t, r, data, text)
	if _, err := boundValues(t, r.s.codec, r.shape, data, 16, noLimit); err != nil {
		kindOf(t, err)
	}
	var members map[string]json.RawMessage
	if w := m.WellKnown(); text != nil && (w == descriptor.NotWellKnown || w == descriptor.HTTPBody) {
		if err := json.Unmarshal(text, &members); err != nil {
			t.Fatal(err)
		}
	}
	for f := range m.Fields() {
		if f.IsMessage() && !f.Repeated() && f.Message().WellKnown() == descriptor.HTTPBody {
			if _, _, err := rawBody(t, r.s.codec, m, f, data, noLimit); err != nil {
				kindOf(t, err)
			}
		}
		one, err := r.s.codec.AppendFieldJSON(nil, m, f, data, noLimit)
		if err != nil {
			kindOf(t, err)
			continue
		}
		if err := jsonval.Validate(one, jsonval.ScanOptions{}); err != nil {
			t.Fatalf("AppendFieldJSON(%s, %x) = %s, which is no strict JSON: %v", f.Name(), data, one, err)
		}
		if member, ok := members[f.JSONName()]; ok && !bytes.Equal(one, member) {
			t.Fatalf("AppendFieldJSON(%s, %x) = %s, and the message has %s", f.Name(), data, one, member)
		} else if !ok && members != nil && f.Presence() && string(one) != "null" {
			t.Fatalf("AppendFieldJSON(%s, %x) = %s, and the message does not have it", f.Name(), data, one)
		}
	}
	oracle, valid := r.s.reads(t, r.typ, data)
	back, carried := r.around(t, r.s.codec.Partial(), data)
	if carried && valid && !r.s.same(t, r.typ, back, data) {
		t.Fatalf("the message %x of type %s comes back as %x", data, r.typ, back)
	}
	if !valid {
		return
	}
	want, libraryErr := protojson.MarshalOptions{Resolver: r.s.files, AllowPartial: true}.Marshal(oracle)
	if text == nil {
		if libraryErr == nil && !deeperThanJSON(err) {
			t.Fatalf("AppendJSON(%x) = %v, and the library writes %s", data, err, want)
		}
		return
	}
	again, err := r.s.codec.Partial().AppendWire(nil, m, text, noLimit, message.Refuse)
	if err != nil {
		if strings.Contains(err.Error(), "@type") {
			return
		}
		t.Fatalf("the JSON form %s of %x does not read back: %v", text, data, err)
	}
	if !r.s.same(t, r.typ, again, data) {
		t.Fatalf("the JSON form %s of %x reads back as %x", text, data, again)
	}
}

// checkTolerant holds a tolerant codec to its promise for any bytes, whose JSON
// form is text, or nil when they have none: it writes the same text, or strict
// JSON where there is none.
func checkTolerant(t *testing.T, r request, data, text []byte) {
	t.Helper()
	got, err := r.s.codec.Tolerant().AppendJSON(nil, r.s.message(t, r.typ), data, noLimit)
	switch {
	case text != nil:
		if err != nil || !bytes.Equal(got, text) {
			t.Fatalf("the tolerant codec writes %x as %s, %v, want %s", data, got, err, text)
		}
	case err != nil:
		if k := kindOf(t, err); k != message.NotMessage && k != message.NoJSON {
			t.Fatalf("the tolerant codec refuses %x: %v", data, err)
		}
	default:
		if err := jsonval.Validate(got, jsonval.ScanOptions{}); err != nil {
			t.Fatalf("the tolerant codec writes %x as %s, which is no strict JSON: %v", data, got, err)
		}
	}
}

// deeperThanJSON reports whether err is that of a message whose JSON form is
// too deep for a reader, which the protobuf library writes all the same.
func deeperThanJSON(err error) bool {
	return err != nil && strings.Contains(err.Error(), "nests deeper than the 64 levels")
}

// checkText holds the package to its promises for any text: no function
// panics, and it reads what the protobuf library reads, as the same message,
// but for texts that it is stricter about.
func checkText(t *testing.T, r request, data, text []byte) {
	t.Helper()
	m := r.s.message(t, r.typ)
	strict := ""
	var notStrict *jsonval.Error
	if errors.As(jsonval.Validate(text, jsonval.ScanOptions{}), &notStrict) {
		strict = fmt.Sprintf("the JSON text is not strict JSON: %s at byte %d", notStrict.Msg, notStrict.Offset)
	}
	for _, how := range []struct {
		partial bool
		unknown message.Unknown
	}{{false, message.Refuse}, {false, message.Ignore}, {true, message.Refuse}, {true, message.Ignore}} {
		codec := r.s.codec
		if how.partial {
			codec = codec.Partial()
		}
		got, err := codec.AppendWire(nil, m, text, noLimit, how.unknown)
		if is := err != nil && kindOf(t, err) == message.NotJSON; is != (strict != "") || (is && err.Error() != strict) {
			t.Fatalf("AppendWire(%s) = %v, and strict JSON says %q", text, err, strict)
		}
		oracle := r.s.oracle(t, r.typ)
		libraryErr := protojson.UnmarshalOptions{Resolver: r.s.files, DiscardUnknown: how.unknown == message.Ignore, AllowPartial: how.partial}.Unmarshal(text, oracle)
		if err == nil && libraryErr != nil && strings.Contains(libraryErr.Error(), "required field") && !namesGroup(text) {
			t.Fatalf("AppendWire(%s) = %x, and the library says %v", text, got, libraryErr)
		}
		if err != nil {
			if k := kindOf(t, err); k != message.NotJSON && k != message.Mismatch {
				t.Fatalf("AppendWire(%s) = %v", text, err)
			}
			if libraryErr == nil && !stricter(err, text) {
				t.Fatalf("AppendWire(%s) = %v, and the library reads %v", text, err, oracle)
			}
			continue
		}
		mine := r.s.unmarshal(t, r.typ, got)
		if libraryErr == nil && !proto.Equal(mine, oracle) && !namesGroup(text) {
			t.Fatalf("AppendWire(%s) is\n%v, and the library reads\n%v", text, mine, oracle)
		}
		if _, err := r.s.codec.AppendJSON(nil, m, got, noLimit); err != nil && !strings.Contains(err.Error(), "@type") {
			t.Fatalf("the message %x that %s stands for has no JSON form: %v", got, text, err)
		}
	}
	b := newBuilder(t, r.s.codec, r.shape, noLimit)
	if _, err := b.AppendJSON(nil, text); err != nil {
		kindOf(t, err)
	}
	edited, err := r.s.codec.AppendEdited(nil, m, data, text, noLimit)
	if err != nil {
		kindOf(t, err)
		return
	}
	if _, valid, failed := r.s.tryRead(t, r.typ, edited); !valid {
		if _, valid := r.s.reads(t, r.typ, data); valid && !failed {
			t.Fatalf("AppendEdited(%x, %s) = %x, which is no message", data, text, edited)
		}
		return
	}
	plain, err := r.s.codec.AppendWire(nil, m, text, noLimit, message.Refuse)
	if err != nil || !r.s.same(t, r.typ, edited, plain) {
		t.Fatalf("AppendEdited(%x, %s) = %x, which is not %x, %v", data, text, edited, plain, err)
	}
}

// namesGroup reports whether text may call a group by the name of its type, as
// the protobuf library does beside the name of the field. The ProtoJSON mapping
// has no such name.
func namesGroup(text []byte) bool {
	return bytes.Contains(text, []byte(`"Box"`)) || bytes.Contains(text, []byte(`"Item"`))
}

// stricter reports whether err refuses in text what the protobuf library lets
// pass.
func stricter(err error, text []byte) bool {
	if namesGroup(text) {
		return true
	}
	for _, s := range []string{
		"is not strict JSON", "in decimal digits", "is no base64 text", "is no duration", "is no time of RFC 3339",
		"is no list of field paths", "of which one is empty", "has only the member value", "without the member @type",
	} {
		if strings.Contains(err.Error(), s) {
			return true
		}
	}
	return false
}

// FuzzMessage holds every function of the package to its promises: for types
// and shapes at random, which seed names, and any encoded message and JSON
// text. An empty message or text is one at random.
func FuzzMessage(f *testing.F) {
	for seed := range uint64(40) {
		f.Add(seed, []byte(nil), []byte(nil))
	}
	fixed := newSchema(f)
	r := newFiller(fixed, 5)
	for i, typ := range fixed.messageTypes() {
		m := fixed.oracle(f, typ)
		r.Fill(m, 2)
		data := marshal(f, m)
		f.Add(uint64(i)*2, data, []byte(fixed.json(f, typ, data)))
	}
	// What the fuzzer found, each once a difference from the protobuf library.
	for _, found := range []struct {
		seed       uint64
		data, text string
	}{
		{6, "*\x002\x02\b\x00:\n\b\x02\b\x00\n\x02 \x00b\x00", ""},
		{14, "0", `{"id":"","box":{},"Item":[{},{}]}`},
		{29, "\x9d\x9d\xe3\xfb,\xdd_\xf7%", ""},
		{44, "\"\r\n\ttwo words*\x00", ""},
		{77, "0", `{"hing":null,"first":"é\u2028😀"}`},
		{122, "\n\x03<\x00\x80", `{"contentType":"<&>"}`},
		{222, "*\x002\x02\b\x00:\b\n\x02\b\x00\n\x02 \x00", ""},
		{280, "2\x02\b\x00", ""},
	} {
		f.Add(found.seed, []byte(found.data), []byte(found.text))
	}
	schemas := map[uint64]*schema{}
	f.Fuzz(func(t *testing.T, seed uint64, data, text []byte) {
		s := fixed
		if seed%2 == 1 {
			if s = schemas[seed]; s == nil {
				if len(schemas) == 64 {
					clear(schemas)
				}
				s = randomSchema(t, seed)
				schemas[seed] = s
			}
		}
		r := newFiller(s, seed)
		types := s.messageTypes()
		typ := types[seed/2%uint64(len(types))]
		req := randomRequest(t, r.Rand, s, typ)
		m := s.oracle(t, typ)
		r.Fill(m, 2)
		checkMessage(t, req, m)
		if len(data) == 0 {
			other := s.oracle(t, typ)
			r.Partial = r.IntN(2) == 0
			r.Fill(other, 2)
			data = marshal(t, other)
		}
		checkBytes(t, req, data)
		if len(text) == 0 {
			other := s.oracle(t, typ)
			r.Partial = r.IntN(2) == 0
			r.Fill(other, 2)
			text = []byte(s.json(t, typ, marshal(t, other)))
		}
		checkText(t, req, data, text)
		if !bytes.ContainsAny(text, "=&") {
			return
		}
		b := newBuilder(t, s.codec, req.shape, noLimit)
		for pair := range bytes.SplitSeq(text, []byte("&")) {
			name, value, _ := bytes.Cut(pair, []byte("="))
			if err := b.Add(name, value); err != nil {
				kindOf(t, err)
				return
			}
		}
		if _, err := b.Append(nil); err != nil {
			kindOf(t, err)
		}
	})
}
