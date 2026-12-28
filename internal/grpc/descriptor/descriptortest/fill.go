// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package descriptortest

import (
	"math"
	"math/rand/v2"
	"strings"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/dynamicpb"
)

// Filler fills messages of the protobuf library with values at random, which
// keep to what has a JSON form.
type Filler struct {
	*rand.Rand
	// Partial says that required fields are left out as often as others.
	Partial bool
	types   *dynamicpb.Types
	// held are the names of the types that a google.protobuf.Any holds.
	held []protoreflect.FullName
}

// NewFiller returns a Filler of the messages of types. A google.protobuf.Any
// holds a message of one of the types held, but for those that types does not
// have. The same seed gives the same values.
func NewFiller(types *dynamicpb.Types, seed uint64, held ...protoreflect.FullName) *Filler {
	r := &Filler{Rand: rand.New(rand.NewPCG(seed, 2)), types: types} //nolint:gosec // G404: a fixed seed, no secret.
	for _, name := range held {
		if _, err := types.FindMessageByName(name); err == nil {
			r.held = append(r.held, name)
		}
	}
	return r
}

// Fill sets some fields of m, which has messages in it to a depth of depth
// levels at the most, but for those that are required. It sets all of these
// unless r is Partial.
func (r *Filler) Fill(m protoreflect.Message, depth int) {
	md := m.Descriptor()
	switch md.FullName() {
	case "google.protobuf.Any":
		if depth > 0 {
			r.any(m, depth)
		}
		return
	case "google.protobuf.Timestamp":
		r.time(m, -62_135_596_800, 253_402_300_799, false)
		return
	case "google.protobuf.Duration":
		r.time(m, -315_576_000_000, 315_576_000_000, true)
		return
	case "google.protobuf.FieldMask":
		paths := []string{"a", "a_b", "user.display_name", "x1.y2", "book"}
		list := m.Mutable(md.Fields().ByNumber(1)).List()
		for range r.IntN(3) {
			list.Append(protoreflect.ValueOfString(paths[r.IntN(len(paths))]))
		}
		return
	case "google.protobuf.Value":
		n := protoreflect.FieldNumber(1 + r.IntN(6)) //nolint:gosec // G115: 1 to 6.
		if depth <= 0 {
			n = protoreflect.FieldNumber(1 + r.IntN(4)) //nolint:gosec // G115: 1 to 4.
		}
		f := md.Fields().ByNumber(n)
		switch n {
		case 2:
			m.Set(f, protoreflect.ValueOfFloat64(float64(r.IntN(1000))/8))
		case 5, 6:
			r.Fill(m.Mutable(f).Message(), depth-1)
		default:
			m.Set(f, r.scalar(f))
		}
		if n == 1 {
			m.Set(f, protoreflect.ValueOfEnum(0))
		}
		return
	}
	for i := range md.Fields().Len() {
		f := md.Fields().Get(i)
		if !r.must(f) && r.IntN(3) > 0 {
			continue
		}
		r.field(m, f, depth)
	}
}

// must reports whether a message has to have field f.
func (r *Filler) must(f protoreflect.FieldDescriptor) bool {
	return f.Cardinality() == protoreflect.Required && !r.Partial
}

// any sets the fields of a google.protobuf.Any.
func (r *Filler) any(m protoreflect.Message, depth int) {
	name := r.held[r.IntN(len(r.held))]
	t, err := r.types.FindMessageByName(name)
	if err != nil {
		panic(err)
	}
	inner := t.New()
	r.Fill(inner, depth-1)
	data, err := proto.MarshalOptions{Deterministic: true, AllowPartial: true}.Marshal(inner.Interface())
	if err != nil {
		panic(err)
	}
	fields := m.Descriptor().Fields()
	m.Set(fields.ByNumber(1), protoreflect.ValueOfString("type.googleapis.com/"+string(name)))
	if len(data) > 0 {
		m.Set(fields.ByNumber(2), protoreflect.ValueOfBytes(data))
	}
}

// time sets the fields of a time.
func (r *Filler) time(m protoreflect.Message, low, high int64, signed bool) {
	fields := m.Descriptor().Fields()
	seconds := low + r.Int64N(high-low+1)
	if r.IntN(3) == 0 {
		seconds = r.Int64N(100)
	}
	nanos := []int32{0, 1, 500_000_000, 123_000, 999_999_999, 120_000_000}[r.IntN(6)]
	if signed && seconds < 0 {
		nanos = -nanos
	}
	m.Set(fields.ByNumber(1), protoreflect.ValueOfInt64(seconds))
	m.Set(fields.ByNumber(2), protoreflect.ValueOfInt32(nanos))
}

// field sets field f of m.
func (r *Filler) field(m protoreflect.Message, f protoreflect.FieldDescriptor, depth int) {
	isMessage := f.Message() != nil
	if isMessage && depth <= 0 && !r.must(f) && !f.IsMap() {
		return
	}
	switch {
	case f.IsMap():
		if f.MapValue().Message() != nil && depth <= 0 {
			return
		}
		entries := m.Mutable(f).Map()
		for range 1 + r.IntN(3) {
			key := r.scalar(f.MapKey()).MapKey()
			if f.MapValue().Message() == nil {
				entries.Set(key, r.scalar(f.MapValue()))
				continue
			}
			v := entries.NewValue()
			r.Fill(v.Message(), depth-1)
			entries.Set(key, v)
		}
	case f.IsList():
		list := m.Mutable(f).List()
		for range 1 + r.IntN(3) {
			if !isMessage {
				list.Append(r.scalar(f))
				continue
			}
			v := list.NewElement()
			r.Fill(v.Message(), depth-1)
			list.Append(v)
		}
	case isMessage:
		r.Fill(m.Mutable(f).Message(), depth-1)
	default:
		m.Set(f, r.scalar(f))
	}
}

// scalar returns a value of the kind of f, often one at an edge.
func (r *Filler) scalar(f protoreflect.FieldDescriptor) protoreflect.Value {
	switch f.Kind() {
	case protoreflect.BoolKind:
		return protoreflect.ValueOfBool(r.IntN(2) == 0)
	case protoreflect.EnumKind:
		if f.Enum().FullName() == "google.protobuf.NullValue" {
			return protoreflect.ValueOfEnum(0)
		}
		values := f.Enum().Values()
		if f.Enum().IsClosed() || r.IntN(4) > 0 {
			return protoreflect.ValueOfEnum(values.Get(r.IntN(values.Len())).Number())
		}
		return protoreflect.ValueOfEnum(77)
	case protoreflect.Int32Kind, protoreflect.Sint32Kind, protoreflect.Sfixed32Kind:
		return protoreflect.ValueOfInt32([]int32{0, 1, -1, 42, math.MaxInt32, math.MinInt32}[r.IntN(6)])
	case protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind:
		return protoreflect.ValueOfInt64([]int64{0, 1, -1, 1<<53 + 1, math.MaxInt64, math.MinInt64}[r.IntN(6)])
	case protoreflect.Uint32Kind, protoreflect.Fixed32Kind:
		return protoreflect.ValueOfUint32([]uint32{0, 1, 42, math.MaxUint32}[r.IntN(4)])
	case protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
		return protoreflect.ValueOfUint64([]uint64{0, 1, 1<<53 + 1, math.MaxUint64}[r.IntN(4)])
	case protoreflect.FloatKind:
		return protoreflect.ValueOfFloat32([]float32{0, 1.1, -2.5, 1e30, 1e-7, math.MaxFloat32, float32(math.Inf(1)), float32(math.Inf(-1)), 16777216}[r.IntN(9)])
	case protoreflect.DoubleKind:
		return protoreflect.ValueOfFloat64([]float64{0, 1.1, -2.5, 1e21, 1e20, 1e-6, 1e-7, math.MaxFloat64, math.SmallestNonzeroFloat64, math.Inf(1), math.Inf(-1), 0.1}[r.IntN(12)])
	case protoreflect.BytesKind:
		return protoreflect.ValueOfBytes([][]byte{{}, {0}, {0xFF, 0xFE}, {1, 2, 3}, []byte("some bytes?>")}[r.IntN(5)])
	default:
		// The last two are values of the variables that [Random] has.
		return protoreflect.ValueOfString([]string{
			"", "a", "two words", "\"\\/\b\f\n\r\t\x00\x1f", "é\u2028😀", "<&>", strings.Repeat("long ", 40), "as/1", "as/a b/bs/%2F?",
		}[r.IntN(9)])
	}
}

// Strip takes out of m, a message of types, what its JSON form does not have:
// the fields that its type does not declare, which null a google.protobuf.Value
// is, and how the value of a google.protobuf.Any is encoded. Two messages with
// one JSON form are equal then.
func Strip(types *dynamicpb.Types, m protoreflect.Message) {
	m.SetUnknown(nil)
	fields := m.Descriptor().Fields()
	switch m.Descriptor().FullName() {
	case "google.protobuf.Value":
		if null := fields.ByNumber(1); m.Has(null) {
			m.Set(null, protoreflect.ValueOfEnum(0))
		}
	case "google.protobuf.Any":
		stripAny(types, m)
	}
	m.Range(func(f protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		switch {
		case f.IsMap():
			if f.MapValue().Message() != nil {
				v.Map().Range(func(_ protoreflect.MapKey, v protoreflect.Value) bool {
					Strip(types, v.Message())
					return true
				})
			}
		case f.Message() == nil:
		case f.IsList():
			for i := range v.List().Len() {
				Strip(types, v.List().Get(i).Message())
			}
		default:
			Strip(types, v.Message())
		}
		return true
	})
}

// stripAny strips the message that the google.protobuf.Any m holds, if it is
// one of a type of types.
func stripAny(types *dynamicpb.Types, m protoreflect.Message) {
	fields := m.Descriptor().Fields()
	t, err := types.FindMessageByURL(m.Get(fields.ByNumber(1)).String())
	if err != nil {
		return
	}
	inner, ok := readAny(t, m.Get(fields.ByNumber(2)).Bytes())
	if !ok {
		return
	}
	Strip(types, inner)
	data, err := proto.MarshalOptions{Deterministic: true, AllowPartial: true}.Marshal(inner.Interface())
	if err != nil {
		return
	}
	m.Clear(fields.ByNumber(2))
	if len(data) > 0 {
		m.Set(fields.ByNumber(2), protoreflect.ValueOfBytes(data))
	}
}

// readAny reads data as a message of type t. The library panics on some maps
// that every other one reads.
func readAny(t protoreflect.MessageType, data []byte) (m protoreflect.Message, ok bool) {
	defer func() {
		if recover() != nil {
			ok = false
		}
	}()
	m = t.New()
	return m, proto.UnmarshalOptions{AllowPartial: true}.Unmarshal(data, m.Interface()) == nil
}
