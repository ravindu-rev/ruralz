// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package message_test

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor/descriptortest"
	"github.com/ravindu-rev/ruralz/internal/grpc/message"
)

// The bound of the package comment on the memory that a conversion allocates:
// that many bytes for each byte of its input and its result, and a base.
const (
	costBase    = 16 << 10
	costPerByte = 64
)

// times joins what f returns for 0 to n-1.
func times(n int, f func(i int) []byte) []byte {
	var b []byte
	for i := range n {
		b = append(b, f(i)...)
	}
	return b
}

// within puts content into depth messages, each made by wrap of the one inside.
func within(depth int, content []byte, wrap func([]byte) []byte) []byte {
	for range depth {
		content = wrap(content)
	}
	return content
}

// costly are messages that make the most of their bytes: each asks for time or
// memory beyond its size. n is how many times.
type costly struct {
	name, typ string
	data      func(n int) []byte
}

// costlyMessages returns the messages.
func costlyMessages() []costly {
	key := func(i int) []byte { return fmt.Appendf(nil, "%x", i) }
	entry := func(key, value []byte) []byte { return embed(1, data(1, key), data(2, value)) }
	packed := func(typ string, content []byte) []byte { return cat(data(1, "/"+typ), data(2, content)) }
	return []costly{
		{"fields that take turns", "t.Lists", func(n int) []byte {
			return times(n, func(int) []byte { return cat(varint(3, 1), varint(17, 1)) })
		}},
		{"a list in parts", "t.Lists", func(n int) []byte { return times(n, func(int) []byte { return data(3, "\x01") }) }},
		{"empty parts of a list", "t.Lists", func(n int) []byte { return times(n, func(int) []byte { return data(3, "") }) }},
		{"a packed list", "t.Lists", func(n int) []byte { return data(13, make([]byte, n)) }},
		{"a list of empty messages", "t.Lists", func(n int) []byte { return times(n, func(int) []byte { return embed(18) }) }},
		{"a map with one key", "t.Maps", func(n int) []byte { return times(n, func(int) []byte { return embed(1) }) }},
		{"a map with many keys", "t.Maps", func(n int) []byte {
			return times(n, func(i int) []byte { return entry(key(i), nil) })
		}},
		{"an entry with its key again and again", "t.Maps", func(n int) []byte {
			return cat(embed(1, times(n, func(int) []byte { return data(1, "") })), times(n, func(int) []byte { return embed(1) }))
		}},
		{"maps in maps", "t.Tree", func(n int) []byte {
			entries := times(n, func(i int) []byte { return embed(6, data(1, key(i))) })
			return within(20, entries, func(b []byte) []byte { return embed(6, data(1, "a"), data(2, b)) })
		}},
		{"a message in parts", "t.Tree", func(n int) []byte { return times(n, func(int) []byte { return embed(3, varint(2, 1)) }) }},
		{"messages in one another", "t.Tree", func(n int) []byte {
			return within(60, times(n, func(int) []byte { return embed(5) }), func(b []byte) []byte { return embed(3, b) })
		}},
		{"unknown fields", "t.Tree", func(n int) []byte {
			return times(n, func(int) []byte { return cat(varint(1000, 1), embed(3, varint(1000, 1))) })
		}},
		{"a list of groups", "t.two.Old", func(n int) []byte { return cat(data(1, ""), times(n, func(int) []byte { return group(4) })) }},
		{"groups in one another", "t.two.Old", func(n int) []byte {
			items := cat(data(1, ""), times(n, func(int) []byte { return group(4) }))
			return within(30, items, func(b []byte) []byte { return cat(data(1, ""), group(3, data(2, b))) })
		}},
		{"a oneof that changes", "t.Choice", func(n int) []byte {
			return times(n, func(int) []byte { return cat(data(1, "a"), varint(2, 1)) })
		}},
		{"an Any in an Any", "t.Known", func(n int) []byte {
			tree := packed("t.Tree", times(n, func(int) []byte { return embed(5) }))
			return data(1, within(30, tree, func(b []byte) []byte { return packed("google.protobuf.Any", b) }))
		}},
		{"a list of Any", "t.Lists", func(n int) []byte {
			return times(n, func(int) []byte { return data(22, packed("t.Tree", varint(2, 1))) })
		}},
		{"an Any of an unknown type", "t.Known", func(n int) []byte { return data(1, packed("x.Y", make([]byte, n))) }},
		{"a wide Struct", "t.Known", func(n int) []byte {
			return data(5, times(n, func(i int) []byte { return entry(key(i), varint(1, 0)) }))
		}},
		{"a deep ListValue", "t.Known", func(n int) []byte {
			values := times(n, func(int) []byte { return embed(1, varint(1, 0)) })
			return data(7, within(60, values, func(b []byte) []byte { return embed(1, data(6, b)) }))
		}},
		{"a FieldMask of many paths", "t.Known", func(n int) []byte { return data(4, times(n, func(int) []byte { return data(1, "a") })) }},
		{"a long path of a FieldMask", "t.Known", func(n int) []byte { return embed(4, data(1, bytes.Repeat([]byte("_a"), n))) }},
		{"bytes", "t.Scalars", func(n int) []byte { return data(15, make([]byte, n)) }},
		{"a string to escape", "t.Scalars", func(n int) []byte { return data(14, bytes.Repeat([]byte{1}, n)) }},
		{"names of an enum", "t.Lists", func(n int) []byte { return data(16, make([]byte, n)) }},
	}
}

// many is how many of what makes an input costly a test begins with.
const many = 5000

// checkCost runs convert with n and with twice as many of what makes an input
// costly. It returns the bytes of the input and the result together, and the
// steps between them.
func checkCost(t *testing.T, convert func(n int) (size, steps int)) {
	t.Helper()
	var size, steps int
	convert(many)
	got := descriptortest.Allocated(func() { size, steps = convert(many) })
	_, twice := convert(2 * many)
	if most := int64(costBase + costPerByte*size); got > most {
		t.Errorf("%d bytes of input and result take %d bytes of memory, more than %d", size, got, most)
	}
	// Each level that a message lies in reads it a few times at the most.
	if most := 64 * (size + 64); steps > most {
		t.Errorf("%d bytes of input and result take %d steps, more than %d", size, steps, most)
	}
	if twice > 2*steps+64 {
		t.Errorf("twice the input takes %d steps in place of %d", twice, steps)
	}
}

// TestCostOfAMessage converts messages that make the most of their bytes in
// every way there is.
func TestCostOfAMessage(t *testing.T) {
	s := newSchema(t)
	for _, tc := range costlyMessages() {
		m := s.message(t, tc.typ)
		shape, err := message.NewShape(m, nil, false, nil)
		if err != nil {
			t.Fatal(err)
		}
		inputs, texts := map[int][]byte{}, map[int][]byte{}
		for _, n := range []int{many, 2 * many} {
			inputs[n] = tc.data(n)
			texts[n] = []byte(s.json(t, tc.typ, inputs[n]))
		}
		t.Run(tc.name+" to JSON", func(t *testing.T) {
			checkCost(t, func(n int) (int, int) {
				text, err := s.codec.AppendJSON(nil, m, inputs[n], noLimit)
				if err != nil {
					t.Fatal(err)
				}
				steps, _ := s.codec.StepsToJSON(m, inputs[n])
				return len(inputs[n]) + len(text), steps
			})
		})
		t.Run(tc.name+" from JSON", func(t *testing.T) {
			checkCost(t, func(n int) (int, int) {
				data, err := s.codec.AppendWire(nil, m, texts[n], noLimit, message.Refuse)
				if err != nil {
					t.Fatal(err)
				}
				steps, _ := s.codec.StepsToWire(m, texts[n], message.Refuse)
				return len(texts[n]) + len(data), steps
			})
		})
		t.Run(tc.name+" to a request", func(t *testing.T) {
			checkCost(t, func(n int) (int, int) {
				size := len(inputs[n])
				if parts, err := split(t, s.codec, shape, inputs[n], noLimit); err == nil {
					size += len(parts.Query)
				} else if strings.Contains(err.Error(), "the query of the request") {
					// So long was the query until then.
					size += message.MaxQuery
				}
				steps, _ := s.codec.StepsToSplit(shape, inputs[n])
				return size, steps
			})
		})
		t.Run(tc.name+" edited", func(t *testing.T) {
			checkCost(t, func(n int) (int, int) {
				before := cat(inputs[n], varint(1000, 1))
				data, err := s.codec.AppendEdited(nil, m, before, texts[n], noLimit)
				if err != nil {
					t.Fatal(err)
				}
				steps, _ := s.codec.StepsToEdit(m, before, s.wire(t, tc.typ, string(texts[n])))
				return len(before) + len(texts[n]) + len(data), steps
			})
		})
	}
}

// TestCostOfOtherForms writes messages with values of a google.protobuf.Any
// that turn out to have no JSON form when most of it is written, by a codec that
// is tolerant and by one that explains.
func TestCostOfOtherForms(t *testing.T) {
	s := newSchema(t)
	m := s.message(t, "t.Known")
	packed := func(typ string, content []byte) []byte { return cat(data(1, "/"+typ), data(2, content)) }
	// late is a message with an Any and behind it a time out of range.
	late := func(content []byte) []byte { return cat(data(1, content), embed(2, varint(2, -1))) }
	for _, tc := range []struct {
		name string
		data func(n int) []byte
	}{
		{"values in a list", func(n int) []byte {
			return data(1, packed("t.Lists", times(n, func(int) []byte { return data(22, packed("t.Known", late(nil))) })))
		}},
		{"values in one another", func(n int) []byte {
			tree := packed("t.Tree", times(n, func(int) []byte { return embed(5) }))
			return data(1, within(50, tree, func(b []byte) []byte { return packed("t.Known", late(b)) }))
		}},
		{"type URLs that are no text", func(n int) []byte {
			return data(1, packed("t.Lists", times(n, func(int) []byte { return embed(22, data(1, "\xff")) })))
		}},
		{"a long type URL that is no text", func(n int) []byte {
			return embed(1, data(1, bytes.Repeat([]byte("\xff/"), n)))
		}},
	} {
		inputs := map[int][]byte{many: tc.data(many), 2 * many: tc.data(2 * many)}
		for name, codec := range map[string]*message.Codec{"tolerant": s.codec.Tolerant(), "explaining": s.codec.Explaining()} {
			t.Run(tc.name+"/"+name, func(t *testing.T) {
				checkCost(t, func(n int) (int, int) {
					text, err := codec.AppendJSON(nil, m, inputs[n], noLimit)
					if err != nil {
						t.Fatal(err)
					}
					steps, _ := codec.StepsToJSON(m, inputs[n])
					return len(inputs[n]) + len(text), steps
				})
			})
		}
	}
}

// TestCostOfAText reads JSON texts that make the most of their bytes, beside
// those of TestCostOfAMessage. A text may be one that does not fit the message.
func TestCostOfAText(t *testing.T) {
	s := newSchema(t)
	list := func(n int, element func(i int) string) string {
		var b strings.Builder
		for i := range n {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(element(i))
		}
		return b.String()
	}
	repeat := strings.Repeat
	tests := []struct {
		name, typ string
		text      func(n int) string
		unknown   message.Unknown
	}{
		{"names in escapes", "t.Maps", func(n int) string {
			return `{"fString":{` + list(n, func(i int) string { return fmt.Sprintf(`"\u0061%x":""`, i) }) + `}}`
		}, message.Refuse},
		{"the member @type at the end", "t.Lists", func(n int) string {
			return `{"fAny":[` + list(n, func(int) string { return `{"size":"1","@type":"/t.Tree"}` }) + `]}`
		}, message.Refuse},
		{"the member @type after what it says how to read", "t.Known", func(n int) string {
			tree := `{"nodes":[` + list(n, func(int) string { return `{}` }) + `],"@type":"/t.Tree"}`
			return `{"any":` + repeat(`{"value":`, 30) + tree + repeat(`,"@type":"/google.protobuf.Any"}`, 30) + `}`
		}, message.Refuse},
		{"the member @type where it means nothing", "t.Known", func(n int) string {
			return `{"list":[` + list(n, func(int) string { return `{"@type":""}` }) + `]}`
		}, message.Refuse},
		{"a fraction of many digits", "t.Scalars", func(n int) string { return `{"fDouble":0.` + repeat("1", n) + `}` }, message.Refuse},
		{"an integer with many zeros after the point", "t.Scalars", func(n int) string { return `{"fInt64":1.` + repeat("0", n) + `}` }, message.Refuse},
		{"an integer with an exponent that takes many zeros away", "t.Scalars", func(n int) string {
			return fmt.Sprintf(`{"fInt64":1%se-%d}`, repeat("0", n), n)
		}, message.Refuse},
		{"an integer beyond every type", "t.Scalars", func(n int) string { return `{"fInt64":"` + repeat("9", n) + `"}` }, message.Refuse},
		{"members of a newer version", "t.Tree", func(n int) string {
			return `{` + list(n, func(i int) string { return fmt.Sprintf(`"x%x":[{}]`, i) }) + `}`
		}, message.Ignore},
		{"values of a newer version", "t.Lists", func(n int) string {
			return `{"fColor":[` + list(n, func(int) string { return `"PINK"` }) + `]}`
		}, message.Ignore},
		{"white space", "t.Tree", func(n int) string { return `{` + repeat(" ", n) + `}` }, message.Refuse},
		{"a string in escapes", "t.Tree", func(n int) string { return `{"name":"` + repeat(`\n`, n) + `"}` }, message.Refuse},
		{"lists in a list", "t.Known", func(n int) string { return `{"list":[` + list(n, func(int) string { return `[]` }) + `]}` }, message.Refuse},
		{"a duration of many digits", "t.Known", func(n int) string { return `{"span":"0.` + repeat("0", n) + `s"}` }, message.Refuse},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			m := s.message(t, tc.typ)
			texts := map[int][]byte{many: []byte(tc.text(many)), 2 * many: []byte(tc.text(2 * many))}
			checkCost(t, func(n int) (int, int) {
				data, err := s.codec.AppendWire(nil, m, texts[n], noLimit, tc.unknown)
				if err != nil && kindOf(t, err) != message.Mismatch {
					t.Fatal(err)
				}
				steps, _ := s.codec.StepsToWire(m, texts[n], tc.unknown)
				return len(texts[n]) + len(data), steps
			})
		})
	}
}

// TestCostOfARequest puts messages together from parameters that make the most
// of their bytes.
func TestCostOfARequest(t *testing.T) {
	s := newSchema(t)
	// turns is a path of n names, left or right by the bits of i.
	turns := func(n, i int) string {
		var b strings.Builder
		for ; n > 0; n, i = n-1, i/2 {
			b.WriteString([]string{"left.", "right."}[i%2])
		}
		return b.String()
	}
	one := func(name, text string) func(int) (string, string) {
		return func(int) (string, string) { return name, text }
	}
	tests := []struct {
		name, typ string
		// add returns parameter i of n, and count how many there are.
		add   func(n int) func(i int) (name, text string)
		count func(n int) int
	}{
		{"a list of numbers", "t.Lists", func(int) func(int) (string, string) { return one("fInt32", "0") }, func(n int) int { return n }},
		{"a list of empty strings", "t.Lists", func(int) func(int) (string, string) { return one("fString", "") }, func(n int) int { return n }},
		{"many messages", "t.Tree", func(int) func(int) (string, string) {
			return func(i int) (string, string) { return turns(14, i) + "size", "1" }
		}, func(n int) int { return n }},
		{"messages in one another", "t.Tree", func(int) func(int) (string, string) {
			return func(i int) (string, string) { return turns(62, i) + "size", "1" }
		}, func(n int) int { return n }},
		{"a name of many names", "t.Tree", func(n int) func(int) (string, string) { return one(turns(n, 0)+"size", "1") }, func(int) int { return 1 }},
		{"a long name", "t.Tree", func(n int) func(int) (string, string) { return one(strings.Repeat("x", n), "1") }, func(int) int { return 1 }},
		{"a long string", "t.Scalars", func(n int) func(int) (string, string) { return one("fString", strings.Repeat("x", n)) }, func(int) int { return 1 }},
		{"base64", "t.Scalars", func(n int) func(int) (string, string) { return one("fBytes", strings.Repeat("AAAA", n)) }, func(int) int { return 1 }},
		{"a number of many digits", "t.Scalars", func(n int) func(int) (string, string) { return one("fDouble", "0."+strings.Repeat("1", n)) }, func(int) int { return 1 }},
		{"a field mask", "t.Known", func(n int) func(int) (string, string) { return one("mask", strings.Repeat("a,", n)+"a") }, func(int) int { return 1 }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			shape, err := message.NewShape(s.message(t, tc.typ), nil, false, nil)
			if err != nil {
				t.Fatal(err)
			}
			type parameter struct{ name, text []byte }
			var query []parameter
			size := 0
			add := tc.add(many)
			for i := range tc.count(many) {
				name, text := add(i)
				size += len(name) + len(text)
				query = append(query, parameter{[]byte(name), []byte(text)})
			}
			got := descriptortest.Allocated(func() {
				b := newBuilder(t, s.codec, shape, noLimit)
				for _, p := range query {
					if err := b.Add(p.name, p.text); err != nil {
						if kindOf(t, err) != message.Mismatch {
							t.Fatal(err)
						}
						return
					}
				}
				data, err := b.Append(nil)
				if err != nil {
					t.Fatal(err)
				}
				size += len(data)
			})
			if most := int64(costBase + costPerByte*size); got > most {
				t.Errorf("%d bytes of parameters and message take %d bytes of memory, more than %d", size, got, most)
			}
		})
	}
}

// TestCostOfAnEdit edits messages of which each holds records that its type
// does not declare.
func TestCostOfAnEdit(t *testing.T) {
	s := newSchema(t)
	strange := func(content ...[]byte) []byte { return cat(append(content, varint(1000, 1))...) }
	nodes := func(n int, name func(i int) string) []byte {
		return times(n, func(i int) []byte { return embed(5, strange(data(1, name(i)))) })
	}
	own := func(i int) string { return fmt.Sprintf("n%x", i) }
	tests := []struct {
		name string
		// before is the message, and after what became of it without the
		// records.
		before, after func(n int) []byte
	}{
		{"a list that is turned around", func(n int) []byte { return nodes(n, own) }, func(n int) []byte {
			return times(n, func(i int) []byte { return embed(5, data(1, own(n-1-i))) })
		}},
		{"a list of one content", func(n int) []byte { return nodes(n, func(int) string { return "x" }) }, func(n int) []byte {
			return times(n, func(int) []byte { return embed(5, data(1, "x")) })
		}},
		{"a list of which every element changed", func(n int) []byte { return nodes(n, own) }, func(n int) []byte {
			return times(n, func(i int) []byte { return embed(5, data(1, own(i)+"x")) })
		}},
		{"a list that lost every other element", func(n int) []byte { return nodes(n, own) }, func(n int) []byte {
			return times(n/2, func(i int) []byte { return embed(5, data(1, own(2*i))) })
		}},
		{"a map", func(n int) []byte {
			return times(n, func(i int) []byte { return embed(6, data(1, own(i)), data(2, strange())) })
		}, func(n int) []byte {
			return times(n, func(i int) []byte { return embed(6, data(1, own(n-1-i)), data(2, "")) })
		}},
		{"lists in one another", func(n int) []byte {
			return within(30, nodes(n, own), func(b []byte) []byte { return embed(5, strange(b)) })
		}, func(n int) []byte {
			return within(30, times(n, func(i int) []byte { return embed(5, data(1, own(i))) }), func(b []byte) []byte { return embed(5, b) })
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			m := s.message(t, "t.Tree")
			before, after, texts := map[int][]byte{}, map[int][]byte{}, map[int][]byte{}
			for _, n := range []int{many, 2 * many} {
				before[n], after[n] = tc.before(n), tc.after(n)
				texts[n] = []byte(s.json(t, "t.Tree", after[n]))
			}
			checkCost(t, func(n int) (int, int) {
				out, err := s.codec.AppendEdited(nil, m, before[n], texts[n], noLimit)
				if err != nil {
					t.Fatal(err)
				}
				steps, _ := s.codec.StepsToEdit(m, before[n], after[n])
				return len(before[n]) + len(texts[n]) + len(out), steps
			})
		})
	}
}

// TestLimitHoldsTheMemory converts large messages with a small limit. What a
// conversion allocates, it holds at some time, or held before a slice grew.
func TestLimitHoldsTheMemory(t *testing.T) {
	const (
		limit = 32 << 10
		one   = 5 * (limit + message.Allowance)
	)
	s := newSchema(t)
	refused := 0
	for _, tc := range costlyMessages() {
		m := s.message(t, tc.typ)
		shape, err := message.NewShape(m, nil, false, nil)
		if err != nil {
			t.Fatal(err)
		}
		input := tc.data(10 * many)
		text := []byte(s.json(t, tc.typ, input))
		strange := cat(input, varint(1000, 1))
		conversions := []struct {
			name    string
			convert func() error
			most    int64
		}{
			{"to JSON", func() error {
				_, err := s.codec.AppendJSON(nil, m, input, limit)
				return err
			}, one},
			{"from JSON", func() error {
				_, err := s.codec.AppendWire(nil, m, text, limit, message.Refuse)
				return err
			}, one},
			{"to a request", func() error {
				_, err := split(t, s.codec, shape, input, limit)
				return err
			}, one},
			// The text is read first, and then both messages.
			{"edited", func() error {
				_, err := s.codec.AppendEdited(nil, m, strange, text, limit)
				return err
			}, 2 * one},
		}
		for _, c := range conversions {
			t.Run(tc.name+" "+c.name, func(t *testing.T) {
				_ = c.convert()
				var err error
				got := descriptortest.Allocated(func() { err = c.convert() })
				var e *message.Error
				if errors.As(err, &e) && e.Kind == message.TooLarge {
					refused++
				}
				if got > c.most {
					t.Errorf("%d bytes of input take %d bytes of memory with a limit of %d, more than %d: %v", len(input), got, limit, c.most, err)
				}
			})
		}
	}
	if refused < 40 {
		t.Errorf("the limit refuses %d conversions, which shows little", refused)
	}
}

// TestReadingSomeFields reads a few fields of messages of 1 MiB, the default of
// limits.maxChunkBytes, whose records take turns between two or three fields.
// Records of other fields take no memory, nor do those of a scalar beside the
// last one. The pieces of a message do, within the limit.
func TestReadingSomeFields(t *testing.T) {
	const (
		size  = 1 << 20
		limit = 32 << 10
	)
	s := newSchema(t)
	turns := func(records ...[]byte) []byte {
		one := cat(records...)
		return bytes.Repeat(one, size/len(one))
	}
	path := func(typ string, fields ...string) func([]byte, int) error {
		shape := newShape(t, s, typ, fields, "")
		return func(data []byte, limit int) error {
			_, err := boundValues(t, s.codec, shape, data, 16, limit)
			return err
		}
	}
	field := func(typ, name string) func([]byte, int) error {
		m := s.message(t, typ)
		return func(data []byte, limit int) error {
			_, err := s.codec.AppendFieldJSON(nil, m, m.ByName(name), data, limit)
			return err
		}
	}
	raw := func(typ, name string) func([]byte, int) error {
		m := s.message(t, typ)
		return func(data []byte, limit int) error {
			_, _, err := rawBody(t, s.codec, m, m.ByName(name), data, limit)
			return err
		}
	}
	numbers, messages := turns(varint(3, 1), varint(4, 1)), turns(embed(3), embed(4))
	for _, tc := range []struct {
		name string
		data []byte
		read func(data []byte, limit int) error
		// pieces is set when the read has to hold the pieces of a message.
		pieces bool
	}{
		{"a path, of the fields it does not bind", numbers, path("t.Scalars", "f_string"), false},
		{"a path, of the messages it does not bind", messages, path("t.Tree", "name"), false},
		{"a path, of the scalars it binds", numbers, path("t.Scalars", "f_int32", "f_int64"), false},
		{"a path, of the oneof of a field it binds", turns(varint(2, 1), varint(6, 1)), path("t.Choice", "number"), false},
		{"a path, of the messages it binds a field of", messages, path("t.Tree", "left.name", "right.name"), true},
		{"a path, inside a message", embed(3, numbers), path("t.Tree", "left.name"), false},
		{"a field, of the other fields", numbers, field("t.Scalars", "f_string"), false},
		{"a field, of its own records", numbers, field("t.Scalars", "f_int32"), false},
		{"a field, of its oneof", turns(varint(2, 1), varint(6, 1)), field("t.Choice", "number"), false},
		{"a field, of the pieces of a message", messages, field("t.Tree", "left"), true},
		{"an HTTP body, of the other fields", messages, raw("t.Known", "body"), false},
		{"an HTTP body, of its own fields", turns(data(1, ""), data(2, ""), data(3, "")), raw("google.api.HttpBody", ""), false},
		{"an HTTP body, of the fields of one piece", embed(19, turns(data(1, ""), data(2, ""), data(3, ""))), raw("t.Known", "body"), false},
		{"an HTTP body, of its pieces", turns(embed(19), embed(2)), raw("t.Known", "body"), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			check := func(limit int, most int64) error {
				t.Helper()
				_ = tc.read(tc.data, limit)
				var err error
				if got := descriptortest.Allocated(func() { err = tc.read(tc.data, limit) }); got > most {
					t.Errorf("%d bytes of input take %d bytes of memory with a limit of %d, more than %d: %v", len(tc.data), got, limit, most, err)
				}
				return err
			}
			if !tc.pieces {
				if err := check(limit, 4<<10); err != nil {
					t.Error(err)
				}
				return
			}
			if err := check(noLimit, costBase+costPerByte*size); err != nil {
				t.Error(err)
			}
			if err := check(limit, 5*(limit+message.Allowance)); err == nil || kindOf(t, err) != message.TooLarge {
				t.Errorf("the error with a limit of %d is %v, want one of the kind TooLarge", limit, err)
			}
		})
	}
}

// TestNoLimitIsZero holds every function to a limit of 0 and to one below, which
// have no room for a result.
func TestNoLimitIsZero(t *testing.T) {
	s := newSchema(t)
	tree, body := s.message(t, "t.Tree"), s.message(t, "google.api.HttpBody")
	shape := newShape(t, s, "t.Tree", []string{"name"}, "")
	name := tree.ByName("name")
	for _, limit := range []int{0, -1, math.MinInt} {
		for _, tt := range []struct {
			name    string
			convert func() error
		}{
			{"AppendJSON", func() error {
				_, err := s.codec.AppendJSON(nil, tree, data(1, "a"), limit)
				return err
			}},
			{"AppendFieldJSON", func() error {
				_, err := s.codec.AppendFieldJSON(nil, tree, name, data(1, "a"), limit)
				return err
			}},
			{"AppendWire", func() error {
				_, err := s.codec.AppendWire(nil, tree, []byte(`{"name":"a"}`), limit, message.Refuse)
				return err
			}},
			{"AppendFieldWire", func() error {
				_, err := s.codec.AppendFieldWire(nil, tree, name, []byte(`"a"`), limit, message.Refuse)
				return err
			}},
			{"AppendEdited", func() error {
				_, err := s.codec.AppendEdited(nil, tree, nil, []byte(`{"name":"a"}`), limit)
				return err
			}},
			{"Split", func() error {
				_, err := split(t, s.codec, shape, data(1, "a"), limit)
				return err
			}},
			{"PathValues", func() error {
				_, err := boundValues(t, s.codec, shape, data(1, "a"), 16, limit)
				return err
			}},
			{"RawBody", func() error {
				_, _, err := rawBody(t, s.codec, body, nil, data(2, "a"), limit)
				return err
			}},
			{"Builder", func() error {
				b := newBuilder(t, s.codec, shape, limit)
				if err := b.Bind(0, []byte("a")); err != nil {
					return err
				}
				_, err := b.Append(nil)
				return err
			}},
		} {
			if err := tt.convert(); err == nil || kindOf(t, err) != message.TooLarge {
				t.Errorf("%s with a limit of %d returns the error %v, want one of the kind TooLarge", tt.name, limit, err)
			}
		}
	}
}
