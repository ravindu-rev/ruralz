// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package message_test

import (
	"encoding/base64"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/grpc/message"
)

// opaque returns the JSON form of a google.protobuf.Any whose value of the type
// typ is base64 text.
func opaque(typ string, value []byte) string {
	return `{"@type":"x/` + typ + `","value":"` + base64.StdEncoding.EncodeToString(value) + `"}`
}

// TestTolerantCodec writes messages with a google.protobuf.Any that has no JSON
// form by its type or its type URL. The codec refuses each of them. A tolerant
// one writes the value as base64 text and the type URL as far as it is text, and
// all that is around them as it is.
func TestTolerantCodec(t *testing.T) {
	s := newSchema(t)
	packed := func(typ string, content ...[]byte) []byte { return cat(data(1, "x/"+typ), embed(2, content...)) }
	var (
		// broken ends inside a record, and late has a string that is no UTF-8
		// behind much that has a JSON form.
		broken = []byte("\x0a")
		late   = cat(
			data(1, "a"),
			embed(3, data(1, "b")),
			embed(6, data(1, "k"), embed(2, embed(6, data(1, "l"), embed(2, data(1, "\xff"))))),
			embed(6, data(1, "m")),
		)
		tooDeep = deep(64, 3, nil)
		wrong   = varint(2, -1)
		good    = cat(data(1, "b"), embed(3, data(1, "c")), embed(6, data(1, "k"), embed(2, data(1, "d"))))
	)
	const goodText = `{"@type":"x/t.Tree","name":"b","left":{"name":"c"},"named":{"k":{"name":"d"}}}`
	tests := []struct {
		name, typ string
		data      []byte
		want      string
	}{
		{"bytes that are no message", "t.Known", embed(1, packed("t.Tree", broken)), `{"any":` + opaque("t.Tree", broken) + `}`},
		{"a string deep inside that is no UTF-8", "t.Known", embed(1, packed("t.Tree", late)), `{"any":` + opaque("t.Tree", late) + `}`},
		{"a time outside of its years", "t.Known", embed(1, packed("google.protobuf.Timestamp", wrong)), `{"any":` + opaque("google.protobuf.Timestamp", wrong) + `}`},
		{"a message that is too deep", "t.Known", embed(1, packed("t.Tree", tooDeep)), `{"any":` + opaque("t.Tree", tooDeep) + `}`},
		{"a Value without a value", "t.Known", embed(1, packed("google.protobuf.Value")), `{"any":{"@type":"x/google.protobuf.Value"}}`},
		{
			"an Any inside an Any", "t.Known", embed(1, packed("google.protobuf.Any", packed("t.Tree", broken))),
			`{"any":{"@type":"x/google.protobuf.Any","value":` + opaque("t.Tree", broken) + `}}`,
		},
		{
			"a type URL that is no text", "t.Known", embed(1, data(1, "\xff\xfea\u00e9\xc3x/\xff"), data(2, "\x01")),
			`{"any":{"@type":"` + "\uFFFDa\u00e9\uFFFDx/\uFFFD" + `","value":"AQ=="}}`,
		},
		{
			"a type URL that is no text, but for the name of a type", "t.Known", embed(1, data(1, "\xff/t.Tree"), embed(2, data(1, "a"))),
			`{"any":{"@type":"` + "\uFFFD" + `/t.Tree","name":"a"}}`,
		},
		{
			"a type URL inside an Any that is no text", "t.Known", embed(1, packed("google.protobuf.Any", data(1, "\xff"))),
			`{"any":{"@type":"x/google.protobuf.Any","value":{"@type":"` + "\uFFFD" + `"}}}`,
		},
		{"the message itself", "google.protobuf.Any", packed("t.Tree", broken), opaque("t.Tree", broken)},
		{
			"an element before others", "t.Lists",
			cat(embed(22, packed("t.Tree", late)), embed(22, packed("t.Tree", good)), embed(22, packed("t.Tree", late)), data(14, "z")),
			`{"fAny":[` + opaque("t.Tree", late) + `,` + goodText + `,` + opaque("t.Tree", late) + `],"fString":["z"]}`,
		},
		{
			"an entry before others", "t.Maps",
			cat(embed(21, data(1, "a"), embed(2, packed("t.Tree", late))), embed(21, data(1, "b"), embed(2, packed("t.Tree", good))), embed(1, data(1, "c"), data(2, "z"))),
			`{"fAny":{"a":` + opaque("t.Tree", late) + `,"b":` + goodText + `},"fString":{"c":"z"}}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := s.message(t, tt.typ)
			if text, err := s.codec.AppendJSON(nil, m, tt.data, noLimit); err == nil {
				t.Errorf("the codec writes %s", text)
			}
			got, err := s.codec.Tolerant().AppendJSON([]byte("before "), m, tt.data, noLimit)
			if err != nil || string(got) != "before "+tt.want {
				t.Errorf("the tolerant codec writes %s, %v, want %s", got, err, tt.want)
			}
		})
	}
}

// TestTolerantCodecRefuses gives a tolerant codec what it refuses as any other
// one does: what is wrong outside of the value of a google.protobuf.Any, and a
// result over the limit.
func TestTolerantCodecRefuses(t *testing.T) {
	s := newSchema(t)
	tolerant := s.codec.Tolerant()
	known := s.message(t, "t.Known")
	for _, tt := range []struct {
		name string
		data []byte
		kind message.Kind
		want string
	}{
		{"a time outside of its years", embed(2, varint(2, -1)), message.NoJSON, `field "time" is a google.protobuf.Timestamp outside the years 1 to 9999, or with nanoseconds that are no part of a second at byte 2`},
		{"bytes that are no message", cat(embed(1, data(1, "x/t.Tree")), []byte("\x0a")), message.NotMessage, "the message ends inside a record at byte 12"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := tolerant.AppendJSON(nil, known, tt.data, noLimit)
			checkError(t, err, tt.kind, tt.want)
		})
	}
	for _, value := range [][]byte{data(1, "a"), []byte("\x0a")} {
		data := embed(1, data(1, "x/t.Tree"), data(2, value))
		text, err := tolerant.AppendJSON(nil, known, data, noLimit)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tolerant.AppendJSON(nil, known, data, len(text)); err != nil {
			t.Errorf("%s with a limit of its length: %v", text, err)
		}
		if _, err := tolerant.AppendJSON(nil, known, data, len(text)-1); err == nil || kindOf(t, err) != message.TooLarge {
			t.Errorf("%s with a limit of a byte less: %v, want an error that it is too large", text, err)
		}
	}
}
