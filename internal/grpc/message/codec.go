// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package message

import (
	"math"
	"reflect"
	"strings"

	"google.golang.org/protobuf/encoding/protowire"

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
func (c *Codec) typeOf(url string) *descriptor.Message {
	name := url[strings.LastIndexByte(url, '/')+1:]
	for _, s := range c.sets {
		if m := s.Message(name); m != nil {
			return m
		}
	}
	return nil
}

// conversion is what the conversions of both directions share: the result,
// what it may cost, and the value that it is at.
type conversion struct {
	codec *Codec
	// out is what the caller had, start bytes, and then the result.
	out   []byte
	start int
	// limit is how many bytes the result may have, aside how many of them are
	// not in out, and beside how many bytes the conversion holds beside the
	// result.
	limit, aside, beside int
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

// newConversion returns a conversion that appends at most limit bytes to dst.
// There is no limit that means none: one below 0 is 0, and one above the size
// of the largest message is that size.
func newConversion(c *Codec, dst []byte, limit int) conversion {
	return conversion{codec: c, out: dst, start: len(dst), limit: max(0, min(limit, math.MaxInt32))}
}

// room reports whether the result may have n more bytes.
func (c *conversion) room(n int) bool {
	return len(c.out)-c.start+c.aside+n <= c.limit-max(0, c.beside-allowance)
}

// fail returns the error of the value that the conversion is at.
func (c *conversion) fail(kind Kind, offset int, msg string) error {
	return &Error{Kind: kind, Field: render(c.places), Msg: msg, Offset: offset, Param: c.param}
}

// tooLarge returns the error of a result over the limit.
func (c *conversion) tooLarge(offset int) error {
	return c.fail(TooLarge, offset, "is over the limit when it is converted")
}

// check returns an error when the result is over the limit.
func (c *conversion) check(offset int) error {
	if !c.room(0) {
		return c.tooLarge(offset)
	}
	return nil
}

// begin begins a value of the wire format that has its length before it, and
// returns where. The length gets one byte for now.
func (c *conversion) begin() int {
	c.out = append(c.out, 0)
	return len(c.out) - 1
}

// end ends the value that begins at start and writes its length. Few values
// have a length of more than one byte, and each of their bytes moves once.
func (c *conversion) end(start int) {
	n := len(c.out) - start - 1
	if n < 0x80 {
		c.out[start] = byte(n) //nolint:gosec // G115: below 0x80.
		return
	}
	size := protowire.SizeVarint(uint64(n))
	c.out = append(c.out, "        "[:size-1]...)
	copy(c.out[start+size:], c.out[start+1:start+1+n])
	protowire.AppendVarint(c.out[:start], uint64(n))
}

// enter goes one object or array deeper. It reports whether the JSON form may
// go so deep.
func (c *conversion) enter() bool {
	c.depth++
	return c.depth <= maxDepth
}

// at notes the step that the conversion takes to a value, until back.
func (c *conversion) at(p place) { c.places = append(c.places, p) }

// back undoes the last at.
func (c *conversion) back() { c.places = c.places[:len(c.places)-1] }

// push appends v to s and charges c for what s grows by. It reports whether
// that is within the limit.
func push[T any](c *conversion, s []T, v T) ([]T, bool) {
	if len(s) == cap(s) {
		size := max(16, 2*cap(s))
		if !charge[T](c, size-cap(s)) {
			return s, false
		}
		s = append(make([]T, 0, size), s...)
	}
	return append(s, v), true
}

// extend appends n zero values to s and charges c for what s grows by. It
// reports whether that is within the limit.
func extend[T any](c *conversion, s []T, n int) ([]T, bool) {
	if len(s)+n > cap(s) {
		size := max(16, 2*cap(s), len(s)+n)
		if !charge[T](c, size-cap(s)) {
			return s, false
		}
		s = append(make([]T, 0, size), s...)
	}
	s = s[:len(s)+n]
	clear(s[len(s)-n:])
	return s, true
}

// charge charges c for n more values of type T. It reports whether that is
// within the limit.
func charge[T any](c *conversion, n int) bool {
	c.beside += n * int(reflect.TypeFor[T]().Size())
	return c.room(0)
}

// discharge takes back the charge for n values of type T, which the conversion
// holds no more.
func discharge[T any](c *conversion, n int) {
	c.beside -= n * int(reflect.TypeFor[T]().Size())
}
