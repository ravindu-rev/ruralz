// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package message_test

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/grpc/message"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
)

// writing returns the work of a function that writes to a Buffer.
func writing(name string, write func(to *jsonval.Buffer) error) allocs.Work {
	return allocs.Work{Name: name, Do: func(b *allocs.Ledger) (any, int64, error) {
		var to jsonval.Buffer
		to.Reset(b, 0)
		defer to.Drop()
		if err := write(&to); err != nil {
			return nil, 0, err
		}
		return to.Take()
	}}
}

// works returns every conversion of the costly messages, n being how many of what
// makes them costly they have. Those of broken are of messages and texts that end one
// byte before their end.
func works(tb testing.TB, s *schema, n int, broken bool) []allocs.Work {
	tb.Helper()
	var all []allocs.Work
	for _, tc := range costlyMessages() {
		m := s.message(tb, tc.typ)
		data := tc.data(n)
		text := []byte(s.json(tb, tc.typ, data))
		strange := cat(data, varint(1000, 1))
		if broken {
			data, text, strange = data[:len(data)-1], text[:len(text)-1], strange[:len(strange)-1]
		}
		first := m.ByNumber(1)
		var bound []string
		if !first.Repeated() && !first.IsMessage() {
			bound = []string{first.Name()}
		}
		query, whole := newShape(tb, s, tc.typ, bound, ""), newShape(tb, s, tc.typ, nil, "*")
		splitOf := func(shape *message.Shape) func(b *allocs.Ledger) (any, int64, error) {
			return func(b *allocs.Ledger) (any, int64, error) {
				parts, err := s.codec.Split(b, shape, data, noLimit)
				if err != nil {
					return nil, 0, err
				}
				return parts, parts.Held + parts.Beside, nil
			}
		}
		of := []allocs.Work{
			writing("to JSON", func(to *jsonval.Buffer) error { return s.codec.WriteJSON(to, m, data, noLimit) }),
			writing("to JSON that explains", func(to *jsonval.Buffer) error { return s.codec.Explaining().WriteJSON(to, m, data, noLimit) }),
			writing("a field to JSON", func(to *jsonval.Buffer) error { return s.codec.WriteFieldJSON(to, m, first, data, noLimit) }),
			writing("from JSON", func(to *jsonval.Buffer) error { return s.codec.WriteWire(to, m, text, noLimit, message.Refuse) }),
			writing("edited", func(to *jsonval.Buffer) error { return s.codec.WriteEdited(to, m, strange, text, noLimit) }),
			{Name: "to a query", Do: splitOf(query)},
			{Name: "to a body", Do: splitOf(whole)},
			{Name: "to a path", Do: func(b *allocs.Ledger) (any, int64, error) {
				values, held, err := s.codec.PathValues(b, query, data, noLimit, noLimit)
				return values, held, err
			}},
		}
		for _, w := range of {
			w.Refused = broken || w.Name == "to a query"
			w.Name = tc.name + ", " + w.Name
			all = append(all, w)
		}
	}
	return all
}

// long returns conversions of inputs in which one value has n bytes: a number, a name,
// a text or a type URL.
func long(tb testing.TB, s *schema, n int) []allocs.Work {
	tb.Helper()
	repeat := strings.Repeat
	var all []allocs.Work
	add := func(name string, refused bool, write func(to *jsonval.Buffer) error) {
		w := writing(name, write)
		w.Refused = refused
		all = append(all, w)
	}
	for _, tt := range []struct {
		name, typ, text string
		unknown         message.Unknown
		refused         bool
	}{
		{name: "a fraction", typ: "t.Scalars", text: `{"fDouble":0.` + repeat("1", n) + `}`},
		{name: "a fraction in a string", typ: "t.Scalars", text: `{"fDouble":"0.` + repeat("1", n) + `"}`},
		{name: "a fraction in a string of escapes", typ: "t.Scalars", text: `{"fFloat":"0.` + repeat(`\u0031`, n/6) + `"}`},
		{name: "an integer with a fraction", typ: "t.Scalars", text: `{"fInt64":1.` + repeat("0", n) + `}`},
		{name: "an integer in a string of escapes", typ: "t.Scalars", refused: true, text: `{"fUint64":"` + repeat(`\u0031`, n/6) + `"}`},
		{name: "an integer beyond every type", typ: "t.Scalars", refused: true, text: `{"fInt64":` + repeat("9", n) + `}`},
		{name: "a number of an enum", typ: "t.Scalars", refused: true, text: `{"fColor":` + repeat("9", n) + `}`},
		{name: "a name of an enum", typ: "t.Scalars", refused: true, text: `{"fColor":"` + repeat(`\u0041`, n/6) + `"}`},
		{name: "a name of an enum of a newer version", typ: "t.Scalars", unknown: message.Ignore, text: `{"fColor":"` + repeat(`\u0041`, n/6) + `"}`},
		{name: "a number in a Value", typ: "t.Known", text: `{"value":0.` + repeat("3", n) + `}`},
		{name: "a member", typ: "t.Scalars", refused: true, text: `{"` + repeat("x", n) + `":1}`},
		{name: "a member of a newer version", typ: "t.Scalars", unknown: message.Ignore, text: `{"` + repeat(`\u0061`, n/6) + `":1,"` + repeat(`\u0062`, n/6) + `":1}`},
		{name: "a string", typ: "t.Scalars", text: `{"fString":"` + repeat("x", n) + `"}`},
		{name: "a string of escapes", typ: "t.Scalars", text: `{"fString":"` + repeat(`\u00e9`, n/6) + `"}`},
		{name: "bytes", typ: "t.Scalars", text: `{"fBytes":"` + repeat("AAAA", n/4) + `"}`},
		{name: "bytes in escapes", typ: "t.Scalars", text: `{"fBytes":"` + repeat(`\u0041AAA`, n/9) + `"}`},
		{name: "a key of a map", typ: "t.Maps", text: `{"fString":{"` + repeat(`\u0061`, n/6) + `":""}}`},
		{name: "keys of a map that differ at their end", typ: "t.Maps", text: `{"fString":{"` + repeat("a", n/2) + `1":"","` + repeat("a", n/2) + `2":""}}`},
		{name: "a type URL", typ: "t.Known", text: `{"any":{"@type":"` + repeat("x", n) + `/t.Tree","size":"1"}}`},
		{name: "a type URL of escapes", typ: "t.Known", text: `{"any":{"size":"1","@type":"` + repeat(`\u0078`, n/6) + `/t.Tree"}}`},
		{name: "a type that is not declared", typ: "t.Known", refused: true, text: `{"any":{"@type":"/` + repeat("x", n) + `","size":"1"}}`},
		{name: "a FieldMask", typ: "t.Known", text: `{"mask":"` + repeat("aB,", n/3) + `a"}`},
		{name: "a FieldMask of escapes", typ: "t.Known", text: `{"mask":"` + repeat(`\u0061,`, n/7) + `a"}`},
		{name: "a duration", typ: "t.Known", refused: true, text: `{"span":"` + repeat("0", n) + `s"}`},
		{name: "a duration of escapes", typ: "t.Known", refused: true, text: `{"span":"` + repeat(`\u0030`, n/6) + `s"}`},
		{name: "white space", typ: "t.Tree", text: `{` + repeat(" ", n) + `}`},
	} {
		m, text := s.message(tb, tt.typ), []byte(tt.text)
		add(tt.name+" from JSON", tt.refused, func(to *jsonval.Buffer) error { return s.codec.WriteWire(to, m, text, noLimit, tt.unknown) })
	}
	packed := func(url string, content []byte) []byte { return cat(data(1, url), data(2, content)) }
	for _, tt := range []struct {
		name, typ string
		data      []byte
		tolerant  bool
	}{
		{name: "a string to escape", typ: "t.Scalars", data: data(14, repeat("\x01", n))},
		{name: "bytes", typ: "t.Scalars", data: data(15, make([]byte, n))},
		{name: "a key of a map", typ: "t.Maps", data: embed(1, data(1, repeat("\n", n)))},
		{name: "a type URL", typ: "t.Known", data: data(1, packed(repeat("x", n)+"/t.Tree", varint(2, 1)))},
		{name: "a type that is not declared", typ: "t.Known", data: data(1, packed("/"+repeat("x", n), varint(2, 1)))},
		{name: "a type URL that is no text", typ: "t.Known", tolerant: true, data: data(1, packed(repeat("\xff/", n/2), varint(2, 1)))},
		{name: "a FieldMask", typ: "t.Known", data: embed(4, data(1, repeat("_a", n/2)), data(1, repeat("b", n)))},
	} {
		m, codec := s.message(tb, tt.typ), s.codec
		if tt.tolerant {
			codec = codec.Tolerant()
		}
		add(tt.name+" to JSON", false, func(to *jsonval.Buffer) error { return codec.WriteJSON(to, m, tt.data, noLimit) })
	}
	return append(all, parameters(tb, s, n)...)
}

// parameters returns messages that are put together from parts of a request with n
// bytes or so.
func parameters(tb testing.TB, s *schema, n int) []allocs.Work {
	tb.Helper()
	repeat := strings.Repeat
	var all []allocs.Work
	for _, tt := range []struct {
		name, typ, path, body, text string
		query                       [][2]string
		refused                     bool
	}{
		{name: "many elements", typ: "t.Lists", query: many2(n/20, func(int) [2]string { return [2]string{"fInt32", "12345678"} })},
		{name: "many messages", typ: "t.Tree", query: many2(n/200, func(i int) [2]string {
			return [2]string{strings.NewReplacer("0", "left.", "1", "right.").Replace(fmt.Sprintf("%016b", i)) + "size", "1"}
		})},
		{name: "a long value", typ: "t.Scalars", query: [][2]string{{"fString", repeat("x", n)}, {"fInt32", "1"}}},
		{name: "a long number", typ: "t.Scalars", query: [][2]string{{"fDouble", "0." + repeat("1", n)}}},
		{name: "a long number that is none", typ: "t.Scalars", refused: true, query: [][2]string{{"fDouble", repeat("1", n) + "x"}}},
		{name: "a long value in the path", typ: "t.Scalars", path: "f_string", body: "*", text: `{"fBytes":"` + repeat("AAAA", n/4) + `"}`},
		{name: "a body that is another value", typ: "t.Scalars", refused: true, path: "f_string", body: "*", text: `{"fString":"` + repeat("y", n) + `"}`},
		{name: "a body that ends", typ: "t.Scalars", refused: true, path: "f_string", body: "*", text: `{"fBytes":"` + repeat("AAAA", n/4) + `"`},
	} {
		var paths []string
		if tt.path != "" {
			paths = []string{tt.path}
		}
		shape, value, text := newShape(tb, s, tt.typ, paths, tt.body), []byte(repeat("z", n)), []byte(tt.text)
		var query [][2][]byte
		for _, p := range tt.query {
			query = append(query, [2][]byte{[]byte(p[0]), []byte(p[1])})
		}
		w := writing(tt.name, func(to *jsonval.Buffer) error {
			b := s.codec.NewBuilder(to, shape, noLimit)
			defer b.Drop()
			for i := range paths {
				if err := b.Bind(i, value); err != nil {
					return err
				}
			}
			for _, p := range query {
				if err := b.Add(p[0], p[1]); err != nil {
					return err
				}
			}
			return b.WriteJSON(to, text)
		})
		w.Refused = tt.refused
		all = append(all, w)
	}
	body := newShape(tb, s, "t.Known", []string{"w_string.value"}, "body")
	content := bytes.Repeat([]byte{1}, n)
	all = append(all, writing("an HTTP body", func(to *jsonval.Buffer) error {
		b := s.codec.NewBuilder(to, body, noLimit)
		defer b.Drop()
		if err := b.Bind(0, []byte("a")); err != nil {
			return err
		}
		return b.WriteRaw(to, "a/b", content)
	}))
	known, sent := s.message(tb, "t.Known"), embed(19, data(1, "a/b"), data(2, content))
	return append(all, allocs.Work{Name: "the content of an HTTP body", Do: func(b *allocs.Ledger) (any, int64, error) {
		contentType, content, err := s.codec.RawBody(b, known, known.ByName("body"), sent, noLimit)
		return []any{contentType, content}, sizeOf(contentType), err
	}})
}

// many2 returns n of what one returns.
func many2(n int, one func(i int) [2]string) [][2]string {
	all := make([][2]string, n)
	for i := range all {
		all[i] = one(i)
	}
	return all
}

// TestConversionsReserveFirst: whatever a conversion makes is reserved before it is
// there, what it held is given back at its end, and what comes of it stays reserved. The
// same is so when the input ends one byte before its end.
func TestConversionsReserveFirst(t *testing.T) {
	s := newSchema(t)
	t.Run("whole", func(t *testing.T) { allocs.CheckFirst(t, works(t, s, many, false)...) })
	t.Run("broken", func(t *testing.T) { allocs.CheckFirst(t, works(t, s, many, true)...) })
	t.Run("long", func(t *testing.T) { allocs.CheckFirst(t, long(t, s, 1<<20)...) })
}

// TestConversionsWithoutRoom: wherever the memory of a conversion ends, its error is
// that of the budget, and nothing stays reserved.
func TestConversionsWithoutRoom(t *testing.T) {
	s := newSchema(t)
	allocs.CheckRefusals(t, append(works(t, s, 200, false), long(t, s, 100<<10)...)...)
}
