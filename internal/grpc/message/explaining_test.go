// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package message_test

import (
	"testing"

	"github.com/ravindu-rev/ruralz/internal/grpc/message"
)

// TestExplainingCodec writes messages with a value that has no JSON form. The
// codec refuses each of them. One that explains writes why in the place of that
// value alone, be it a field, an element or an entry, and all that is around it
// as it is.
func TestExplainingCodec(t *testing.T) {
	s := newSchema(t)
	packed := func(typ string, content ...[]byte) []byte { return cat(data(1, "x/"+typ), embed(2, content...)) }
	wrong := varint(2, -1)
	const (
		late   = `"a google.protobuf.Timestamp outside the years 1 to 9999, or with nanoseconds that are no part of a second"`
		noText = `"a string that is no valid UTF-8"`
		noType = `"a google.protobuf.Any whose value is no message of its type"`
	)
	for _, tt := range []struct {
		name, typ string
		data      []byte
		want      string
	}{
		{"a field", "t.Known", cat(embed(3, varint(1, 1)), embed(2, wrong), embed(4, data(1, "a"))), `{"span":"1s","time":` + late + `,"mask":"a"}`},
		{"an element", "t.Lists", cat(embed(19), embed(19, wrong), embed(19)), `{"fTime":["1970-01-01T00:00:00Z",` + late + `,"1970-01-01T00:00:00Z"]}`},
		{
			"an entry", "t.Maps", cat(embed(17, data(1, "a")), embed(17, data(1, "b"), embed(2, data(3, "c")))),
			`{"fValue":{"a":"a google.protobuf.Value without a value","b":"c"}}`,
		},
		{"a field of a message inside", "t.Tree", cat(embed(3, data(1, "\xff"), varint(2, 7)), data(1, "a")), `{"left":{"name":` + noText + `,"size":"7"},"name":"a"}`},
		{"a key", "t.Maps", cat(embed(1, data(1, "a")), embed(1, data(1, "\xff"))), `{"fString":` + noText + `}`},
		{"the innermost level", "t.Tree", nest(65), nested(64, `"nests deeper than the 64 levels of a JSON text"`)},
		{"the message itself", "google.protobuf.Timestamp", wrong, late},

		{"bytes in an Any", "t.Known", cat(embed(1, packed("t.Tree", []byte("\x0a"))), embed(3, varint(1, 1))), `{"any":` + noType + `,"span":"1s"}`},
		{"a field in an Any", "t.Known", embed(1, packed("t.Known", embed(2, wrong))), `{"any":{"@type":"x/t.Known","time":` + late + `}}`},
		{
			"a type in an Any that has a form of its own", "t.Known", embed(1, packed("google.protobuf.Timestamp", wrong)),
			`{"any":{"@type":"x/google.protobuf.Timestamp","value":` + late + `}}`,
		},
		{
			"an Any in an Any", "t.Known", embed(1, packed("google.protobuf.Any", packed("t.Tree", []byte("\x0a")))),
			`{"any":{"@type":"x/google.protobuf.Any","value":` + noType + `}}`,
		},
		{"a type URL", "t.Known", embed(1, data(1, "\xff")), `{"any":"has a type URL that is no valid UTF-8"}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m := s.message(t, tt.typ)
			if text, err := s.codec.AppendJSON(nil, m, tt.data, noLimit); err == nil {
				t.Errorf("the codec writes %s", text)
			}
			explaining := s.codec.Explaining()
			got, err := explaining.AppendJSON([]byte("before "), m, tt.data, noLimit)
			if err != nil || string(got) != "before "+tt.want {
				t.Errorf("the codec that explains writes %s, %v, want %s", got, err, tt.want)
			}
			if _, err := explaining.AppendJSON(nil, m, tt.data, len(tt.want)); err != nil {
				t.Errorf("with a limit of %d bytes: %v", len(tt.want), err)
			}
			if _, err := explaining.AppendJSON(nil, m, tt.data, len(tt.want)-1); err == nil || kindOf(t, err) != message.TooLarge {
				t.Errorf("with a limit of a byte less: %v, want an error that it is too large", err)
			}
		})
	}
	known := s.message(t, "t.Known")
	if got, err := s.codec.Explaining().AppendFieldJSON(nil, known, known.ByName("time"), embed(2, wrong), noLimit); err != nil || string(got) != late {
		t.Errorf("the codec that explains writes the field as %s, %v, want %s", got, err, late)
	}
}

// nested returns the JSON form of a t.Tree with n messages, each the left one
// of that before it, and v as that of the last.
func nested(n int, v string) string {
	for range n {
		v = `{"left":` + v + `}`
	}
	return v
}

// TestExplainingCodecRefuses gives a codec that explains what no codec takes:
// bytes that are no message, but for those that lie in a google.protobuf.Any.
func TestExplainingCodecRefuses(t *testing.T) {
	s := newSchema(t)
	for _, tt := range []struct {
		name string
		data []byte
		want string
	}{
		{"the message", []byte("\x0a"), "the message ends inside a record at byte 0"},
		{"a message inside", embed(3, varint(1, 1), []byte("\x12")), `field "left" ends inside a record at byte 4`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := s.codec.Explaining().AppendJSON(nil, s.message(t, "t.Tree"), tt.data, noLimit)
			checkError(t, err, message.NotMessage, tt.want)
		})
	}
}
