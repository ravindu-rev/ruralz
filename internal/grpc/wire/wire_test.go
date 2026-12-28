// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package wire_test

import (
	"bytes"
	"errors"
	"math"
	"slices"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"

	"github.com/ravindu-rev/ruralz/internal/grpc/wire"
)

// read returns the records of b up to its end or an error.
func read(b []byte) ([]wire.Record, int, error) {
	r := wire.NewReader(b)
	var out []wire.Record
	for {
		var rec wire.Record
		ok, err := r.Next(&rec)
		if err != nil || !ok {
			return out, r.Offset(), err
		}
		out = append(out, rec)
	}
}

func TestRecords(t *testing.T) {
	for _, tt := range []struct {
		name string
		b    []byte
		want []wire.Record
	}{
		{"nothing", nil, nil},
		{"a varint", []byte{0x08, 0x96, 0x01}, []wire.Record{{Number: 1, Type: protowire.VarintType, Value: 150, End: 3}}},
		{"the largest varint", []byte{0x08, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x01}, []wire.Record{{Number: 1, Type: protowire.VarintType, Value: math.MaxUint64, End: 11}}},
		{"a varint longer than it has to be", []byte{0x08, 0x81, 0x80, 0x00}, []wire.Record{{Number: 1, Type: protowire.VarintType, Value: 1, End: 4}}},
		{"a tag longer than it has to be", []byte{0x88, 0x80, 0x00, 0x01}, []wire.Record{{Number: 1, Type: protowire.VarintType, Value: 1, End: 4}}},
		{"numbers of 32 and 64 bits", []byte{0x15, 1, 0, 0, 0x80, 0x19, 2, 0, 0, 0, 0, 0, 0, 0x80}, []wire.Record{
			{Number: 2, Type: protowire.Fixed32Type, Value: 1<<31 + 1, End: 5},
			{Number: 3, Type: protowire.Fixed64Type, Value: 1<<63 + 2, Start: 5, End: 14},
		}},
		{"text", []byte{0x22, 2, 'a', 'b', 0x22, 0}, []wire.Record{
			{Number: 4, Type: protowire.BytesType, Data: []byte("ab"), End: 4, At: 2},
			{Number: 4, Type: protowire.BytesType, Data: []byte{}, Start: 4, End: 6, At: 6},
		}},
		{"a length longer than it has to be", []byte{0x22, 0x82, 0x00, 'a', 'b'}, []wire.Record{{Number: 4, Type: protowire.BytesType, Data: []byte("ab"), End: 5, At: 3}}},
		{"groups", []byte{0x2b, 0x08, 1, 0x33, 0x34, 0x2c, 0x2b, 0x2c}, []wire.Record{
			{Number: 5, Type: protowire.StartGroupType, Data: []byte{0x08, 1, 0x33, 0x34}, End: 6, At: 1},
			{Number: 5, Type: protowire.StartGroupType, Data: []byte{}, Start: 6, End: 8, At: 7},
		}},
		{"a group whose last tag is longer than it has to be", []byte{0x2b, 0x08, 1, 0xac, 0x80, 0x00}, []wire.Record{{Number: 5, Type: protowire.StartGroupType, Data: []byte{0x08, 1}, End: 6, At: 1}}},
		{"the largest field number", append(protowire.AppendTag(nil, protowire.MaxValidNumber, protowire.VarintType), 7), []wire.Record{{Number: protowire.MaxValidNumber, Type: protowire.VarintType, Value: 7, End: 6}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, end, err := read(tt.b)
			if err != nil || end != len(tt.b) {
				t.Fatalf("the records end at byte %d with %v, want byte %d", end, err, len(tt.b))
			}
			same := func(a, b wire.Record) bool {
				return a.Number == b.Number && a.Type == b.Type && a.Value == b.Value && bytes.Equal(a.Data, b.Data) && (a.Data == nil) == (b.Data == nil) &&
					a.Start == b.Start && a.End == b.End && a.At == b.At
			}
			if !slices.EqualFunc(got, tt.want, same) {
				t.Errorf("the records are\n%+v, want\n%+v", got, tt.want)
			}
			for _, rec := range got {
				if rec.Data != nil && !bytes.Equal(tt.b[rec.At:rec.At+len(rec.Data)], rec.Data) {
					t.Errorf("the record %+v does not say where its data is", rec)
				}
			}
		})
	}
}

func TestBrokenRecords(t *testing.T) {
	good := []byte{0x08, 1}
	for _, tt := range []struct {
		name      string
		b         []byte
		truncated bool
	}{
		{"half a tag", []byte{0x88}, true},
		{"no varint", []byte{0x08}, true},
		{"half a varint", []byte{0x08, 0x80}, true},
		{"half a number of 32 bits", []byte{0x15, 1, 2, 3}, true},
		{"half a number of 64 bits", []byte{0x19, 1, 2, 3, 4, 5, 6, 7}, true},
		{"no length", []byte{0x22}, true},
		{"half a text", []byte{0x22, 3, 'a', 'b'}, true},
		{"a length beyond every message", []byte{0x22, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x01, 'a'}, true},
		{"a group that does not end", []byte{0x2b, 0x08, 1}, true},
		{"a varint of more than 64 bits", []byte{0x08, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x02}, false},
		{"the field number 0", []byte{0x00, 1}, false},
		{"a field number that is too large", append(protowire.AppendVarint(nil, uint64(protowire.MaxValidNumber+1)<<3), 1), false},
		{"a field number of more than 32 bits", append(protowire.AppendVarint(nil, 1<<40), 1), false},
		{"the wire type 6", []byte{0x0e, 1}, false},
		{"the wire type 7", []byte{0x0f, 1}, false},
		{"the end of a group that did not begin", []byte{0x2c}, false},
		{"the end of another group", []byte{0x2b, 0x34}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, at, err := read(slices.Concat(good, tt.b))
			if len(got) != 1 || at != len(good) || !errors.Is(err, wire.ErrMalformed) || errors.Is(err, wire.ErrTruncated) != tt.truncated {
				t.Errorf("%d records up to byte %d and %v, want 1 up to byte %d and an error, truncated %v", len(got), at, err, len(good), tt.truncated)
			}
		})
	}
	if errors.Is(wire.ErrMalformed, wire.ErrTruncated) {
		t.Error("every malformed message counts as a truncated one")
	}
}

func TestNumbersOfAVarint(t *testing.T) {
	for _, tt := range []struct {
		v   uint64
		i32 int32
		i64 int64
		u32 uint32
	}{
		{0, 0, 0, 0},
		{math.MaxInt32, math.MaxInt32, math.MaxInt32, math.MaxInt32},
		{1 << 31, math.MinInt32, 1 << 31, 1 << 31},
		{math.MaxUint64, -1, -1, math.MaxUint32},
		{1<<32 + 5, 5, 1<<32 + 5, 5},
		{1 << 63, 0, math.MinInt64, 0},
	} {
		if i32, i64, u32 := wire.Int32(tt.v), wire.Int64(tt.v), wire.Uint32(tt.v); i32 != tt.i32 || i64 != tt.i64 || u32 != tt.u32 {
			t.Errorf("the varint %d is %d, %d and %d, want %d, %d and %d", tt.v, i32, i64, u32, tt.i32, tt.i64, tt.u32)
		}
	}
}

// TestReaderAllocatesNothing reads a message of every sort of record.
func TestReaderAllocatesNothing(t *testing.T) {
	b := []byte{0x08, 1, 0x15, 1, 2, 3, 4, 0x22, 2, 'a', 'b', 0x2b, 0x08, 1, 0x2c}
	n := testing.AllocsPerRun(100, func() {
		r := wire.NewReader(b)
		var rec wire.Record
		for {
			if ok, err := r.Next(&rec); err != nil || !ok {
				return
			}
		}
	})
	if n != 0 {
		t.Errorf("reading a message allocates %v times", n)
	}
}
