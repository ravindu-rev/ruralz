// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package message

import (
	"bytes"
	"encoding/binary"
	"math"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// maxDepth is how many objects and arrays the JSON form of a message nests at
// the most: what every reader of strict JSON takes.
const maxDepth = jsonval.DefaultMaxDepth

// Codec converts messages between the wire format and JSON. It finds the types
// that a google.protobuf.Any holds in its descriptor sets. It is safe for
// concurrent use.
type Codec struct {
	sets                          []*descriptor.Set
	tolerant, partial, explaining bool
}

// NewCodec returns a Codec that finds the types of a google.protobuf.Any in
// sets, the first one first.
func NewCodec(sets ...*descriptor.Set) *Codec { return &Codec{sets: sets} }

// Tolerant returns a Codec with the sets of c that has a JSON form for every
// google.protobuf.Any. A value that has none by its type, such as bytes that
// are no message of it, is the base64 text, as one whose type no set declares.
// Bytes of a type URL that are no UTF-8 become U+FFFD. It is for a message that
// has to reach a reader whatever it holds, which an error does. A value whose
// form by its type is over the limit is an error still.
func (c *Codec) Tolerant() *Codec {
	d := *c
	d.tolerant = true
	return &d
}

// Partial returns a Codec with the sets of c that reads a JSON text too that
// lacks a required field, as the message without it. It is for a text that says
// some fields of a message, such as those that a test expects of a reply, and
// not for one that stands for a message to send.
func (c *Codec) Partial() *Codec {
	d := *c
	d.partial = true
	return &d
}

// Explaining returns a Codec with the sets of c that has a JSON form for every
// message. A value that has none by its type, such as a
// google.protobuf.Timestamp beyond the year 9999 or a google.protobuf.Any whose
// value is no message of its type, is a string that says why, and all that is
// around it is as it is. It is for a text that a person reads, or whoever
// compares some fields of a message, and never for one that a program takes for
// the message.
func (c *Codec) Explaining() *Codec {
	d := *c
	d.explaining = true
	return &d
}

// typeOf returns the type that the type URL of a google.protobuf.Any names
// after its last slash, or nil when no set declares it.
func (c *Codec) typeOf(url []byte) *descriptor.Message {
	name := url[bytes.LastIndexByte(url, '/')+1:]
	for _, s := range c.sets {
		if m := s.MessageNamed(name); m != nil {
			return m
		}
	}
	return nil
}

// appended returns dst with what write writes behind it, or dst as it was with an
// error, for a caller that has no budget for the memory.
func appended(dst []byte, write func(to *jsonval.Buffer) error) ([]byte, error) {
	var to jsonval.Buffer
	to.Append(dst)
	if err := write(&to); err != nil {
		return dst, err
	}
	return to.Bytes(), nil
}

// conversion is what the conversions of both directions share: the result,
// what it may cost, and the value that it is at.
//
// It counts what it holds beside the result twice. beside is for the limit, which
// says what a message may be; reserved is for the memory of the Node, which it asks
// for before it makes anything. When the budget refuses some, the conversion is over:
// out has the error, takes nothing more, and fail and check return it.
type conversion struct {
	codec *Codec
	// out has what the caller had, start bytes, and then the result.
	out   *jsonval.Buffer
	start int
	// limit is how many bytes the result may have, aside how many of them are
	// not in out, and beside how many bytes the conversion holds beside the
	// result.
	limit, aside, beside int
	// reserved is how many bytes of the budget of out are reserved for what the
	// conversion holds beside the result, as the allocator gives them.
	reserved int64
	// steps is how many records, numbers and tokens the conversion has read,
	// and how many bytes of groups, whose end only reading finds. The tests
	// hold it to the size of the input.
	steps int
	// depth is how many objects and arrays are open in the JSON form.
	depth  int
	places []place
	// param is which parameter of a query the conversion is at, from 1, or 0.
	param int
}

// allowance is what a conversion may hold beside its result without a charge,
// so that the limit of a small message is one of the message alone.
const allowance = 64 << 10

// newConversion returns a conversion that appends at most limit bytes to to.
// There is no limit that means none: one below 0 is 0, and one above the size
// of the largest message is that size.
func newConversion(c *Codec, to *jsonval.Buffer, limit int) conversion {
	return conversion{codec: c, out: to, start: len(to.Bytes()), limit: max(0, min(limit, math.MaxInt32))}
}

// room reports whether the result may have n more bytes.
func (c *conversion) room(n int) bool {
	return c.size()-c.start+c.aside+n <= c.limit-max(0, c.beside-allowance)
}

// size returns how many bytes out has.
func (c *conversion) size() int { return len(c.out.Bytes()) }

// cut takes back what was written behind the first size bytes of out.
func (c *conversion) cut(size int) { c.out.Set(c.out.Bytes()[:size]) }

// fail returns the error of the value that the conversion is at, or that of the
// budget once it had no memory for the conversion.
func (c *conversion) fail(kind Kind, offset int, msg string) error {
	if err := c.out.Err(); err != nil {
		return err
	}
	return &Error{Kind: kind, Field: render(c.places), Msg: msg, Offset: offset, Param: c.param}
}

// tooLarge returns the error of a result over the limit, or of one for which there
// is no memory.
func (c *conversion) tooLarge(offset int) error {
	return c.fail(TooLarge, offset, "is over the limit when it is converted")
}

// check returns an error when the result is over the limit, or when there is no
// memory for all of it.
func (c *conversion) check(offset int) error {
	if c.out.Err() != nil || !c.room(0) {
		return c.tooLarge(offset)
	}
	return nil
}

// key appends the tag of a record of field n.
func (c *conversion) key(n protowire.Number, t protowire.Type) {
	if out, ok := c.out.Spare(binary.MaxVarintLen32); ok {
		c.out.Set(protowire.AppendTag(out, n, t))
	}
}

// tag appends the tag of a record of f that is not packed.
func (c *conversion) tag(f *descriptor.Field) {
	c.key(protowire.Number(f.Number()), wireType(f.Kind()))
}

// varint appends v.
func (c *conversion) varint(v uint64) {
	if out, ok := c.out.Spare(binary.MaxVarintLen64); ok {
		c.out.Set(protowire.AppendVarint(out, v))
	}
}

// number appends a number, a boolean or an enum value of kind k, whose bits are v,
// in the wire format.
func (c *conversion) number(k protoreflect.Kind, v uint64) {
	if out, ok := c.out.Spare(binary.MaxVarintLen64); ok {
		c.out.Set(appendNumber(out, k, v))
	}
}

// begin begins a value of the wire format that has its length before it, and
// returns where. The length gets one byte for now.
func (c *conversion) begin() int {
	c.out.AppendByte(0)
	return c.size() - 1
}

// end ends the value that begins at start and writes its length. Few values
// have a length of more than one byte, and each of their bytes moves once.
func (c *conversion) end(start int) {
	if c.out.Err() != nil {
		// The value is not whole, and may not even have begun.
		return
	}
	n := c.size() - start - 1
	if n < 0x80 {
		c.out.Bytes()[start] = byte(n) //nolint:gosec // G115: below 0x80.
		return
	}
	size := protowire.SizeVarint(uint64(n))
	if c.out.AppendText("        "[:size-1]); c.out.Err() != nil {
		return
	}
	out := c.out.Bytes()
	copy(out[start+size:], out[start+1:start+1+n])
	protowire.AppendVarint(out[:start], uint64(n))
}

// enter goes one object or array deeper. It reports whether the JSON form may
// go so deep.
func (c *conversion) enter() bool {
	c.depth++
	return c.depth <= maxDepth
}

// at notes the step that the conversion takes to a value, until back.
func (c *conversion) at(p place) {
	if len(c.places) == cap(c.places) {
		c.deepen()
	}
	c.places = append(c.places, p)
}

// deepen makes room for more places, of which there are a few for each level of
// nesting. When there is no memory for them, the next check says so.
func (c *conversion) deepen() {
	size := max(4, 2*cap(c.places))
	c.take(jsonval.ListSize[place](size))
	places := append(make([]place, 0, size), c.places...)
	was := cap(c.places)
	if c.places = places; c.out.Err() == nil {
		c.give(jsonval.ListSize[place](was))
	}
}

// back undoes the last at.
func (c *conversion) back() { c.places = c.places[:len(c.places)-1] }
