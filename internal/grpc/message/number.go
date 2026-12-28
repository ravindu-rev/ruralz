// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package message

import (
	"math"
	"strconv"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// integer returns the value of s, a number in the grammar of JSON, when it is
// an integer: "1.0", "1e3" and "12.5e1" are. It reads each digit once and
// saturates, so a long number costs no more than its length. whole is false
// for a number with a fraction, and fits for one beyond 64 bits.
func integer(s []byte) (negative bool, v uint64, whole, fits bool) {
	if s[0] == '-' {
		negative, s = true, s[1:]
	}
	digits, point := len(s), -1
	for i, c := range s {
		if c == '.' {
			point = i
		}
		if c == 'e' || c == 'E' {
			digits = i
			break
		}
	}
	// place is how many digits stand before the decimal point once the exponent
	// has moved it.
	place := point
	if point < 0 {
		place = digits
	}
	if digits < len(s) {
		place += exponent(s[digits+1:])
	}
	fits = true
	n := 0
	for i, c := range s[:digits] {
		if i == point {
			continue
		}
		if n >= place {
			if c != '0' {
				return negative, 0, false, true
			}
			continue
		}
		v, fits = shift(v, c-'0', fits)
		n++
	}
	for ; n < place && v != 0 && fits; n++ {
		v, fits = shift(v, 0, fits)
	}
	return negative, v, true, fits
}

// shift returns v with one more digit. fits stays false once it is.
func shift(v uint64, digit byte, fits bool) (uint64, bool) {
	const last = math.MaxUint64 / 10
	if !fits || v > last || (v == last && digit > math.MaxUint64%10) {
		return v, false
	}
	return v*10 + uint64(digit), true
}

// exponent reads the exponent of a JSON number, which saturates beyond what
// any length of digits can undo.
func exponent(s []byte) int {
	const enough = math.MaxInt32
	negative := s[0] == '-'
	if s[0] == '-' || s[0] == '+' {
		s = s[1:]
	}
	n := 0
	for _, c := range s {
		if n = n*10 + int(c-'0'); n > enough {
			n = enough
		}
	}
	if negative {
		return -n
	}
	return n
}

// integerOf returns the bits of the integer that s, a number in the grammar of
// JSON, is in a type of kind k, or what is wrong with it.
func integerOf(s []byte, k protoreflect.Kind) (v uint64, problem string) {
	negative, v, whole, fits := integer(s)
	if !whole {
		return 0, "is no integer"
	}
	switch k {
	case protoreflect.Uint32Kind, protoreflect.Fixed32Kind:
		if !fits || v > math.MaxUint32 || (negative && v != 0) {
			return 0, "is outside the range of an unsigned 32-bit integer"
		}
	case protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
		if !fits || (negative && v != 0) {
			return 0, "is outside the range of an unsigned 64-bit integer"
		}
	case protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind:
		if !fits || !inRange(negative, v, math.MaxInt64) {
			return 0, "is outside the range of a 64-bit integer"
		}
	default:
		if !fits || !inRange(negative, v, math.MaxInt32) {
			return 0, "is outside the range of a 32-bit integer"
		}
	}
	if negative {
		v = -v
	}
	return v, ""
}

// inRange reports whether a signed integer of a type with the largest value
// most can have the magnitude v.
func inRange(negative bool, v, most uint64) bool {
	if negative {
		most++
	}
	return v <= most
}

// onStack is the length up to which a number is read without memory of the heap.
const onStack = 32

// floatOf returns the bits of the number that s, a number in the grammar of
// JSON, is in a type of kind k, or what is wrong with it. Its error is that of the
// budget: strconv reads a string, and puts another one with the number into its own
// error.
func (c *conversion) floatOf(s []byte, k protoreflect.Kind) (v uint64, problem string, err error) {
	copies := int64(0)
	if len(s) > onStack {
		if copies = 2 * jsonval.StringSize(int64(len(s))); !c.take(copies) {
			return 0, "", c.out.Err()
		}
	}
	v, problem = parseFloat(s, k)
	c.give(copies)
	return v, problem, nil
}

// parseFloat is floatOf once there is memory for it.
func parseFloat(s []byte, k protoreflect.Kind) (v uint64, problem string) {
	if k == protoreflect.FloatKind {
		f, err := strconv.ParseFloat(string(s), 32)
		if err != nil {
			return 0, "is outside the range of a 32-bit float"
		}
		return uint64(math.Float32bits(float32(f))), ""
	}
	f, err := strconv.ParseFloat(string(s), 64)
	if err != nil {
		return 0, "is outside the range of a 64-bit float"
	}
	return math.Float64bits(f), ""
}

// special returns the bits of the values of a float that JSON has no number
// for, by the strings that the ProtoJSON mapping has for them.
func special(s []byte, k protoreflect.Kind) (v uint64, ok bool) {
	var f float64
	switch string(s) {
	case "NaN":
		f = math.NaN()
	case "Infinity":
		f = math.Inf(1)
	case "-Infinity":
		f = math.Inf(-1)
	default:
		return 0, false
	}
	if k == protoreflect.FloatKind {
		return uint64(math.Float32bits(float32(f))), true
	}
	return math.Float64bits(f), true
}

// isFloat reports whether k is the kind of a float.
func isFloat(k protoreflect.Kind) bool {
	return k == protoreflect.FloatKind || k == protoreflect.DoubleKind
}

// numberOf returns the bits of the number that the text s, which stood between
// quotes or in a parameter, is in a type of kind k. Its error is that of floatOf.
func (c *conversion) numberOf(s []byte, k protoreflect.Kind) (v uint64, problem string, err error) {
	float := isFloat(k)
	if float {
		if v, ok := special(s, k); ok {
			return v, "", nil
		}
	}
	switch valid := jsonval.ValidNumber(s); {
	case !valid && float:
		return 0, "is no number", nil
	case !valid:
		return 0, "is no integer", nil
	case float:
		return c.floatOf(s, k)
	}
	v, problem = integerOf(s, k)
	return v, problem, nil
}

// appendNumber appends a number, a boolean or an enum value of kind k, whose
// bits are v, in the wire format.
func appendNumber(dst []byte, k protoreflect.Kind, v uint64) []byte {
	switch k {
	case protoreflect.Sint32Kind, protoreflect.Sint64Kind:
		return protowire.AppendVarint(dst, protowire.EncodeZigZag(int64(v))) //nolint:gosec // G115: the bits of the number.
	case protoreflect.Fixed32Kind, protoreflect.Sfixed32Kind, protoreflect.FloatKind:
		return protowire.AppendFixed32(dst, uint32(v)) //nolint:gosec // G115: the bits of the number.
	case protoreflect.Fixed64Kind, protoreflect.Sfixed64Kind, protoreflect.DoubleKind:
		return protowire.AppendFixed64(dst, v)
	default:
		return protowire.AppendVarint(dst, v)
	}
}
