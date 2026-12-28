// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package message_test

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/grpc/message"
)

// TestEditedMessage changes messages in their JSON form. x and y are records
// that no type of the tests declares.
func TestEditedMessage(t *testing.T) {
	s := newSchema(t)
	x, y := varint(98, 7), data(99, "y")
	tree := func(name string, more ...[]byte) []byte { return cat(data(1, name), cat(more...)) }
	packed := func(url string, content ...[]byte) []byte { return cat(data(1, url), data(2, cat(content...))) }
	tests := []struct {
		name, typ string
		data      []byte
		text      string
		want      []byte
	}{
		{"nothing that the types do not declare", "t.Tree", tree("a"), `{"name":"b"}`, tree("b")},
		{"a field of the message", "t.Tree", cat(x, tree("a"), y), `{"name":"b"}`, tree("b", x, y)},
		{"a field that goes", "t.Tree", tree("a", x), `{}`, x},
		{"a field that comes", "t.Tree", x, `{"size":"5"}`, cat(varint(2, 5), x)},
		{"records of the wrong type", "t.Tree", cat(tree("a"), varint(1, 5), fixed32(2, 7)), `{"name":"b"}`, tree("b", varint(1, 5), fixed32(2, 7))},
		{
			"a message that stays", "t.Tree", cat(embed(3, tree("a", x)), embed(4, tree("b", y))), `{"left":{"name":"c"},"right":{"name":"b","size":"1"}}`,
			cat(embed(3, tree("c", x)), embed(4, tree("b", varint(2, 1), y))),
		},
		{"a message in two pieces", "t.Tree", cat(embed(3, tree("a", x)), embed(3, y)), `{"left":{"name":"c"}}`, embed(3, tree("c", x, y))},
		{"a message that goes", "t.Tree", cat(tree("a"), embed(3, x)), `{"name":"a"}`, tree("a")},
		{"a message that is null", "t.Tree", cat(tree("a"), embed(3, x)), `{"name":"a","left":null}`, tree("a")},
		{"a message that goes and one of another type that comes", "t.Known", cat(embed(3, x), embed(17)), `{"time":"1970-01-01T00:00:01Z"}`, embed(2, varint(1, 1))},
		{"a message that comes beside one that stays", "t.Tree", embed(3, x), `{"left":{},"right":{"name":"n"}}`, cat(embed(3, x), embed(4, tree("n")))},
		{"a message that comes, and one goes that had nothing", "t.Tree", cat(x, embed(3, tree("a"))), `{"right":{"name":"a"}}`, cat(embed(4, tree("a")), x)},
		{"a group", "t.two.Old", cat(data(1, "i"), group(3, data(1, "l"), x)), `{"id":"i","box":{"label":"m"}}`, cat(data(1, "i"), group(3, data(1, "m"), x))},
		{"an extension", "t.two.Old", cat(data(1, "i"), embed(102, data(1, "j"), x)), `{"id":"i","[t.two.sub]":{"id":"k"}}`, cat(data(1, "i"), embed(102, data(1, "k"), x))},
		{"the other field of a oneof", "t.Choice", cat(embed(3, x), y), `{"text":"a"}`, cat(data(1, "a"), y)},
		{"deep inside", "t.Tree", embed(3, embed(4, embed(3, tree("a", x)))), `{"left":{"right":{"left":{"name":"b"}}}}`, embed(3, embed(4, embed(3, tree("b", x))))},

		{"a list whose elements change where they are", "t.Tree", cat(embed(5, tree("a", x)), embed(5, tree("b", y))), `{"nodes":[{"name":"c"},{"name":"d"}]}`, cat(embed(5, tree("c", x)), embed(5, tree("d", y)))},
		{"a list that loses an element", "t.Tree", cat(embed(5, tree("a", x)), embed(5, tree("b", y)), embed(5, tree("c"))), `{"nodes":[{"name":"b"},{"name":"c"}]}`, cat(embed(5, tree("b", y)), embed(5, tree("c")))},
		{"a list that gains an element", "t.Tree", cat(embed(5, tree("a", x)), embed(5, tree("b", y))), `{"nodes":[{"name":"new"},{"name":"a"},{"name":"b"}]}`, cat(embed(5, tree("new")), embed(5, tree("a", x)), embed(5, tree("b", y)))},
		{"a list in another order", "t.Tree", cat(embed(5, tree("a", x)), embed(5, tree("b", y))), `{"nodes":[{"name":"b"},{"name":"a"}]}`, cat(embed(5, tree("b", y)), embed(5, tree("a", x)))},
		{
			"an element that changes among others that stay", "t.Tree", cat(embed(5, tree("a", x)), embed(5, tree("b", y)), embed(5, tree("c", x))), `{"nodes":[{"name":"a"},{"name":"z"},{"name":"c"}]}`,
			cat(embed(5, tree("a", x)), embed(5, tree("z", y)), embed(5, tree("c", x))),
		},
		{"like elements that all stay", "t.Tree", cat(embed(5, x), embed(5, y), embed(5)), `{"nodes":[{},{},{}],"size":"1"}`, cat(embed(5, x), embed(5, y), embed(5), varint(2, 1))},
		{"like elements of which one goes that is the same", "t.Tree", cat(embed(5, x), embed(5, x)), `{"nodes":[{}]}`, embed(5, x)},
		{"like elements of which one changes", "t.Tree", cat(embed(5, x), embed(5, x), embed(5, x)), `{"nodes":[{},{"name":"b"},{}]}`, cat(embed(5, x), embed(5, data(1, "b"), x), embed(5, x))},
		{"like elements with records of their own behind one that goes", "t.Tree", cat(embed(5, tree("a")), embed(5, x), embed(5, y)), `{"nodes":[{},{}]}`, cat(embed(5, x), embed(5, y))},
		{"like elements of which one comes", "t.Tree", cat(embed(5, x)), `{"nodes":[{},{}]}`, cat(embed(5, x), embed(5))},
		{"an element whose fields come in another order", "t.Tree", cat(embed(5, tree("a", varint(2, 1), x)), embed(5, tree("b"))), `{"nodes":[{"name":"b"},{"size":1,"name":"a"}]}`, cat(embed(5, tree("b")), embed(5, varint(2, 1), data(1, "a"), x))},
		{
			"an element whose map comes in another order", "t.Tree", cat(embed(5, embed(6, data(1, "k"), embed(2)), embed(6, data(1, "l"), embed(2)), x), embed(5, tree("b"))),
			`{"nodes":[{"name":"b"},{"named":{"l":{},"k":{}}}]}`, cat(embed(5, tree("b")), embed(5, embed(6, data(1, "l"), embed(2)), embed(6, data(1, "k"), embed(2)), x)),
		},
		{"a list that becomes empty", "t.Tree", cat(tree("a"), embed(5, x)), `{"name":"a","nodes":[]}`, tree("a")},

		{
			"a map whose value changes", "t.Tree", cat(embed(6, data(1, "k"), embed(2, tree("a", x))), embed(6, data(1, "l"), embed(2, y))), `{"named":{"l":{"name":"n"},"k":{"name":"b"}}}`,
			cat(embed(6, data(1, "l"), embed(2, tree("n", y))), embed(6, data(1, "k"), embed(2, tree("b", x)))),
		},
		{"a map that loses a key", "t.Tree", cat(embed(6, data(1, "k"), embed(2, x)), embed(6, data(1, "l"), embed(2, y))), `{"named":{"l":{}}}`, embed(6, data(1, "l"), embed(2, y))},
		{"a map that gains a key", "t.Tree", embed(6, data(1, "k"), embed(2, x)), `{"named":{"k":{},"l":{}}}`, cat(embed(6, data(1, "k"), embed(2, x)), embed(6, data(1, "l"), embed(2)))},
		{"a map entry with a record of its own", "t.Maps", embed(2, varint(1, 5), varint(2, 6), x), `{"fInt32":{"5":7}}`, embed(2, varint(1, 5), varint(2, 7), x)},
		{"a map with a key twice", "t.Maps", cat(embed(2, varint(1, 5), varint(2, 6), x), embed(2, varint(1, 5), varint(2, 8), y)), `{"fInt32":{"5":7}}`, embed(2, varint(1, 5), varint(2, 7), y)},
		{"a map with a key that the entry leaves out", "t.Maps", embed(12, varint(2, 1), x), `{"fBool":{"false":false}}`, embed(12, varint(1, 0), varint(2, 0), x)},

		{"what an Any holds", "t.Known", embed(1, packed("x/t.Tree", tree("a", x)), y), `{"any":{"@type":"x/t.Tree","name":"b"}}`, embed(1, packed("x/t.Tree", tree("b", x)), y)},
		{"what an Any holds under another host", "t.Known", embed(1, packed("x/t.Tree", x)), `{"any":{"@type":"y/t.Tree","name":"b"}}`, embed(1, packed("y/t.Tree", tree("b", x)))},
		{"an Any that gets a value", "t.Known", embed(1, data(1, "x/t.Tree"), y), `{"any":{"@type":"x/t.Tree","name":"b"}}`, embed(1, packed("x/t.Tree", tree("b")), y)},
		{"an Any that loses its value", "t.Known", embed(1, packed("x/t.Tree", tree("a")), y), `{"any":{"@type":"x/t.Tree"}}`, embed(1, data(1, "x/t.Tree"), y)},
		{"an Any of another type", "t.Known", embed(1, packed("x/t.Tree", x), y), `{"any":{"@type":"x/google.protobuf.Duration","value":"1s"}}`, embed(1, packed("x/google.protobuf.Duration", varint(1, 1)), y)},
		{"an Any of a type that no set declares", "t.Known", embed(1, packed("x/a.B", x), y), `{"any":{"@type":"x/a.B","value":"AQ=="}}`, embed(1, packed("x/a.B", []byte("\x01")), y)},
		{"a list of Anys", "t.Lists", cat(embed(22, packed("x/t.Tree", tree("a", x))), embed(22, packed("x/t.Tree", tree("b", y)))), `{"fAny":[{"@type":"x/t.Tree","name":"b"}]}`, embed(22, packed("x/t.Tree", tree("b", y)))},
		{
			"what lies beside an Any whose message lacks a required field", "t.Known", cat(embed(1, packed("x/t.two.Old", varint(2, 1), x)), embed(2, varint(1, 5))),
			`{"any":{"@type":"x/t.two.Old","size":1},"time":"1970-01-01T00:00:06Z"}`, cat(embed(1, packed("x/t.two.Old", varint(2, 1), x)), embed(2, varint(1, 6))),
		},
		{"a time", "t.Known", cat(embed(2, varint(1, 5), x)), `{"time":"1970-01-01T00:00:06Z"}`, embed(2, varint(1, 6), x)},
		{"a struct", "t.Known", embed(5, embed(1, data(1, "k"), embed(2, data(3, "v"), x), y)), `{"object":{"k":"w"}}`, embed(5, embed(1, data(1, "k"), embed(2, data(3, "w"), x), y))},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := s.codec.AppendEdited([]byte("before"), s.message(t, tt.typ), tt.data, []byte(tt.text), noLimit)
			if err != nil || !bytes.Equal(got, cat([]byte("before"), tt.want)) {
				t.Errorf("AppendEdited(%x, %s)\n got %x, %v\nwant %x", tt.data, tt.text, got, err, tt.want)
			}
		})
	}
}

func TestEditThatIsRefused(t *testing.T) {
	s := newSchema(t)
	x, y := varint(98, 7), data(99, "y")
	const unplaced = `the message was changed so that nothing says which "t.Tree" has the fields that the descriptor set does not declare`
	tests := []struct {
		name, typ string
		data      []byte
		text      string
		kind      message.Kind
		want      string
	}{
		{"a message that moves", "t.Tree", embed(3, x), `{"right":{}}`, message.Unplaced, unplaced},
		{"a message that moves into a list", "t.Tree", embed(3, data(1, "a"), x), `{"nodes":[{"name":"a"}]}`, message.Unplaced, unplaced},
		{"a message that moves deeper", "t.Tree", embed(3, x), `{"right":{"left":{}}}`, message.Unplaced, unplaced},
		{"an inner message that goes, and one comes elsewhere", "t.Tree", embed(3, embed(3, x)), `{"left":{"right":{}}}`, message.Unplaced, unplaced},
		{"like elements of a list of which one goes", "t.Tree", cat(embed(5, x), embed(5, y)), `{"nodes":[{}]}`, message.Unplaced, unplaced},
		{"a list of new elements of another length", "t.Tree", cat(embed(5, data(1, "a"), x), embed(5, data(1, "b"))), `{"nodes":[{"name":"c"}]}`, message.Unplaced, unplaced},
		{"an element that changes while another one moves", "t.Tree", cat(embed(5, data(1, "a"), x), embed(5, data(1, "b")), embed(5, data(1, "c"))), `{"nodes":[{"name":"z"},{"name":"c"},{"name":"b"}]}`, message.Unplaced, unplaced},
		{"a map with another key", "t.Tree", embed(6, data(1, "k"), embed(2, x)), `{"named":{"l":{}}}`, message.Unplaced, unplaced},
		{"what an Any held moves into a field", "t.Lists", embed(22, data(1, "x/t.Tree"), data(2, x)), `{"fTree":[{}]}`, message.Unplaced, unplaced},
		{"a message that moves into an Any", "t.Lists", embed(18, x), `{"fAny":[{"@type":"x/t.Tree"}]}`, message.Unplaced, unplaced},

		{"a text that does not fit", "t.Tree", x, `{"name":1}`, message.Mismatch, `field "name" is no string at byte 8`},
		{"a text that is no JSON", "t.Tree", x, `{`, message.NotJSON, `the JSON text is not strict JSON: unexpected end of input at byte 1`},
		{"no message", "t.Tree", []byte{0x0a}, `{}`, message.NotMessage, `the message ends inside a record at byte 0`},
		{"a message that is no message inside", "t.Tree", embed(3, []byte{0x0a}), `{}`, message.NotMessage, `the message ends inside a record at byte 2`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := s.codec.AppendEdited([]byte("before"), s.message(t, tt.typ), tt.data, []byte(tt.text), noLimit)
			checkError(t, err, tt.kind, tt.want)
			if string(got) != "before" {
				t.Errorf("AppendEdited leaves %q in dst, want what was there", got)
			}
		})
	}
}

// TestLimitOfAnEdit gives an edited message exactly the bytes it needs, and one
// less, with a record that is carried over at every place.
func TestLimitOfAnEdit(t *testing.T) {
	s := newSchema(t)
	x := data(99, strings.Repeat("x", 200))
	for _, tt := range []struct {
		name string
		data []byte
		text string
	}{
		{"nothing to carry", data(1, "a"), `{"name":"b"}`},
		{"the message", cat(data(1, "a"), x), `{"name":"b"}`},
		{"a message inside", embed(3, x), `{"left":{"name":"b"}}`},
		{"a list", cat(embed(5, x), embed(5, x)), `{"nodes":[{"name":"b"},{}]}`},
		{"a map", embed(6, data(1, "k"), embed(2, x)), `{"named":{"k":{"name":"b"}}}`},
		{"a message that comes", x, `{"left":{"name":"b"}}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m := s.message(t, "t.Tree")
			want, err := s.codec.AppendEdited(nil, m, tt.data, []byte(tt.text), noLimit)
			if err != nil {
				t.Fatal(err)
			}
			if got, err := s.codec.AppendEdited(nil, m, tt.data, []byte(tt.text), len(want)); err != nil || !bytes.Equal(got, want) {
				t.Errorf("with a limit of %d bytes: %x, %v, want %x", len(want), got, err, want)
			}
			var e *message.Error
			if _, err := s.codec.AppendEdited(nil, m, tt.data, []byte(tt.text), len(want)-1); !errors.As(err, &e) || e.Kind != message.TooLarge {
				t.Errorf("with a limit of %d bytes: %v, want an error that it is too large", len(want)-1, err)
			}
		})
	}
}
