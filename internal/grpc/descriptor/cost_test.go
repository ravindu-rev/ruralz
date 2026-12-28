// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package descriptor_test

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/descriptorpb"

	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor/descriptortest"
)

// The bound of docs/architecture/07-multi-protocol.md on what reading a set
// costs: 1 MiB and 64 bytes for each byte of the set, and as many steps.
const (
	base    = 1 << 20
	perByte = 64
)

// checkCost parses data and compares what Parse charged with what it
// allocated and with the bound. The set may be one Parse refuses.
func checkCost(tb testing.TB, data []byte, l descriptor.Limits) (*descriptor.Set, error) {
	tb.Helper()
	var set *descriptor.Set
	var cost descriptor.Cost
	var err error
	got := descriptortest.Allocated(func() { set, cost, err = descriptor.ParseCost(tb.Context(), data, l) })
	// The parser itself, a small table for each kind of type and the text of
	// an error are no part of the account.
	const fixed = 32 << 10
	if got > cost.Memory+fixed {
		tb.Errorf("Parse allocates %d bytes for a set of %d and accounts for %d", got, len(data), cost.Memory)
	}
	if bound := base + perByte*int64(len(data)); cost.Memory > bound || cost.MaxMemory > bound {
		tb.Errorf("Parse may take %d bytes of memory for a set of %d and took %d, more than %d", cost.MaxMemory, len(data), cost.Memory, bound)
	}
	// The charge that passes the bound is counted too.
	if bound := base + perByte*int64(len(data)); cost.MaxSteps > bound || (err == nil && cost.Steps > bound) {
		tb.Errorf("Parse may take %d steps for a set of %d bytes and took %d, more than %d", cost.MaxSteps, len(data), cost.Steps, bound)
	}
	if err == nil && set.Size() < set.Holds() {
		tb.Errorf("Size() = %d, less than the %d bytes the set reaches", set.Size(), set.Holds())
	}
	return set, err
}

// newFile returns a proto3 file.
func newFile(name, pkg string, change func(*descriptorpb.FileDescriptorProto)) *descriptorpb.FileDescriptorProto {
	f := &descriptorpb.FileDescriptorProto{Name: proto.String(name), Syntax: proto.String("proto3")}
	if pkg != "" {
		f.Package = proto.String(pkg)
	}
	if change != nil {
		change(f)
	}
	return f
}

// setOf encodes files.
func setOf(tb testing.TB, files ...*descriptorpb.FileDescriptorProto) []byte {
	tb.Helper()
	return descriptortest.Encode(tb, &descriptorpb.FileDescriptorSet{File: files})
}

// raw returns the file a without a package, whose field number holds content as
// it is.
func raw(number protowire.Number, content []byte) *descriptorpb.FileDescriptorProto {
	return newFile("a", "", func(f *descriptorpb.FileDescriptorProto) {
		f.ProtoReflect().SetUnknown(protowire.AppendBytes(protowire.AppendTag(nil, number, protowire.BytesType), content))
	})
}

// repeat returns n copies of a field number of content.
func repeat(n int, number protowire.Number, content func(i int) []byte) []byte {
	var b []byte
	for i := range n {
		b = protowire.AppendBytes(protowire.AppendTag(b, number, protowire.BytesType), content(i))
	}
	return b
}

// short returns a name of its own for each i, as short as names get.
func short(i int) string {
	const letters = "abcdefghijklmnopqrstuvwxyz"
	name := string(letters[i%26])
	for i /= 26; i > 0; i /= 26 {
		name += string(letters[i%26])
	}
	return name
}

// TestParseCostsInProportion reads sets that make the most of a few bytes:
// each asks a reader for memory or time far beyond its size, or is as dense
// as sets get. accepted says whether the set is one that Parse takes.
func TestParseCostsInProportion(t *testing.T) {
	long := strings.TrimSuffix(strings.Repeat("a.", 480), ".")
	for _, tc := range []struct {
		name     string
		data     []byte
		accepted bool
		msg      string
	}{
		{"a million bindings of a rule", methodFile(t, rule([]byte(strings.Repeat("\x5a\x00", 1<<20)))), false, "HTTP bindings"},
		{"a million bindings of a binding", methodFile(t, rule(slices.Concat(text(2, "/a"),
			protowire.AppendString(protowire.AppendTag(nil, 11, protowire.BytesType), strings.Repeat("\x5a\x00", 1<<20))))), true, ""},
		{"a rule in a million parts", methodFile(t, slices.Concat(slices.Repeat(rule(nil), 1<<20), rule(text(2, "/a")))), true, ""},
		{"packages of many parts", func() []byte {
			var files []*descriptorpb.FileDescriptorProto
			for i := range 16_384 {
				files = append(files, newFile(short(i), short(i)+strings.Repeat(".a", 500), nil))
			}
			return setOf(t, files...)
		}(), true, ""},
		{"extensions with long full names", func() []byte {
			return setOf(t, newFile("a", long, func(f *descriptorpb.FileDescriptorProto) {
				f.Syntax = proto.String("proto2")
				f.MessageType = []*descriptorpb.DescriptorProto{{Name: proto.String("M"), ExtensionRange: []*descriptorpb.DescriptorProto_ExtensionRange{{Start: proto.Int32(20000), End: proto.Int32(1 << 29)}}}}
				for i := range 100_000 {
					f.Extension = append(f.Extension, &descriptorpb.FieldDescriptorProto{
						Name: proto.String(short(i)), Extendee: proto.String("M"), Number: proto.Int32(int32(20000 + i)),
						Type: descriptorpb.FieldDescriptorProto_TYPE_BOOL.Enum(),
					})
				}
			}))
		}(), false, "bytes of memory to read"},
		{"messages with long full names", setOf(t, newFile("a", long, func(f *descriptorpb.FileDescriptorProto) {
			f.ProtoReflect().SetUnknown(repeat(60_000, 4, func(i int) []byte { return text(1, short(i)) }))
		})), false, "bytes of memory to read"},
		{"enums with long full names", setOf(t, newFile("a", long, func(f *descriptorpb.FileDescriptorProto) {
			f.ProtoReflect().SetUnknown(repeat(100_000, 5, func(i int) []byte { return slices.Concat(text(1, short(i)), text(2, "\x0a\x01Z\x10\x00")) }))
		})), false, "bytes of memory to read"},
		{"services with long full names", setOf(t, newFile("a", long, func(f *descriptorpb.FileDescriptorProto) {
			f.ProtoReflect().SetUnknown(repeat(16_000, 6, func(i int) []byte { return text(1, short(i)) }))
		})), false, "bytes of memory to read"},
		{"messages that hold nothing", setOf(t, newFile("a", "", func(f *descriptorpb.FileDescriptorProto) {
			f.ProtoReflect().SetUnknown(repeat(65_536, 4, func(i int) []byte { return text(1, short(i)) }))
		})), true, ""},
		{"fields of the shortest names", setOf(t, raw(4, slices.Concat(text(1, "M"), repeat(200_000, 2, func(i int) []byte {
			b := protowire.AppendVarint(protowire.AppendTag(text(1, short(i)), 3, protowire.VarintType), uint64(20_000+i)) //nolint:gosec // G115: a small constant.
			return protowire.AppendVarint(protowire.AppendTag(b, 5, protowire.VarintType), 9)
		})))), true, ""},
		{"fields that share a long prefix", setOf(t, raw(4, slices.Concat(text(1, "M"), repeat(20_000, 2, func(i int) []byte {
			b := protowire.AppendVarint(protowire.AppendTag(text(1, strings.Repeat("a_", 480)+short(i)), 3, protowire.VarintType), uint64(20_000+i)) //nolint:gosec // G115: a small constant.
			return protowire.AppendVarint(protowire.AppendTag(b, 5, protowire.VarintType), 9)
		})))), true, ""},
		{"values of the shortest names", setOf(t, raw(5, slices.Concat(text(1, "E"), repeat(200_000, 2, func(i int) []byte {
			return protowire.AppendVarint(protowire.AppendTag(text(1, short(i)), 2, protowire.VarintType), uint64(i)) //nolint:gosec // G115: a small constant.
		})))), true, ""},
		{"a million empty fields", setOf(t, raw(4, []byte(strings.Repeat("\x12\x00", 1<<20)))), false, "fields, oneofs and extensions"},
		{"messages nested without end", func() []byte {
			b := text(1, "M")
			for range 2000 {
				b = slices.Concat(text(1, "M"), text(3, string(b)))
			}
			return setOf(t, raw(4, b))
		}(), false, "levels deep"},
		{"groups nested without end", setOf(t, newFile("a", "", func(f *descriptorpb.FileDescriptorProto) {
			f.ProtoReflect().SetUnknown([]byte(strings.Repeat("\xa3\x06", 9_000) + strings.Repeat("\xa4\x06", 9_000)))
		})), true, ""},
		{"a type of a mebibyte in many scopes", setOf(t, newFile("a", long, func(f *descriptorpb.FileDescriptorProto) {
			f.MessageType = []*descriptorpb.DescriptorProto{{Name: proto.String("M"), Field: []*descriptorpb.FieldDescriptorProto{{
				Name: proto.String("a"), Number: proto.Int32(1), TypeName: proto.String(strings.Repeat("a", 1<<20)),
			}}}}
		})), false, "names a type of more than 1024 bytes"},
		{"types looked up in many scopes", setOf(t, newFile("a", long, func(f *descriptorpb.FileDescriptorProto) {
			m := &descriptorpb.DescriptorProto{Name: proto.String("M")}
			for i := range 20_000 {
				m.Field = append(m.Field, &descriptorpb.FieldDescriptorProto{
					Name: proto.String(short(i)), Number: proto.Int32(int32(20000 + i)), TypeName: proto.String("Top"),
				})
			}
			f.MessageType, f.Dependency = []*descriptorpb.DescriptorProto{m}, []string{"b"}
		}), newFile("b", "", func(f *descriptorpb.FileDescriptorProto) {
			f.MessageType = []*descriptorpb.DescriptorProto{{Name: proto.String("Top")}}
		})), false, "steps to read"},
		{"a ladder of public imports", func() []byte {
			// Following every public import of every file doubles at each rung.
			var files []*descriptorpb.FileDescriptorProto
			for i := range 200 {
				for _, side := range "ab" {
					files = append(files, newFile(fmt.Sprintf("%d%c", i, side), short(i)+string(side), func(f *descriptorpb.FileDescriptorProto) {
						f.MessageType = []*descriptorpb.DescriptorProto{{Name: proto.String("M")}}
						if i > 0 {
							f.Dependency = []string{fmt.Sprintf("%da", i-1), fmt.Sprintf("%db", i-1)}
							f.PublicDependency = []int32{0, 1}
							f.MessageType[0].Field = []*descriptorpb.FieldDescriptorProto{{Name: proto.String("f"), Number: proto.Int32(1), TypeName: proto.String("aa.M")}}
						}
					}))
				}
			}
			return setOf(t, files...)
		}(), true, ""},
		{"a chain of imports", func() []byte {
			var files []*descriptorpb.FileDescriptorProto
			for i := range 16_000 {
				files = append(files, newFile(short(i), "", func(f *descriptorpb.FileDescriptorProto) {
					if i > 0 {
						f.Dependency = []string{short(i - 1)}
					}
				}))
			}
			return setOf(t, files...)
		}(), true, ""},
		{"a file name of a mebibyte that is not there", setOf(t, newFile("a", "", func(f *descriptorpb.FileDescriptorProto) {
			f.Dependency = []string{strings.Repeat("a", 1<<20)}
		})), false, "which the FileDescriptorSet does not hold"},
		{"a syntax of a mebibyte", setOf(t, newFile("a", "", func(f *descriptorpb.FileDescriptorProto) {
			f.Syntax = proto.String(strings.Repeat("a", 1<<20))
		})), false, "unknown syntax"},
		{"a name of a mebibyte", setOf(t, newFile("a", "", func(f *descriptorpb.FileDescriptorProto) {
			f.MessageType = []*descriptorpb.DescriptorProto{{Name: proto.String(strings.Repeat("a", 1<<20))}}
		})), false, "more than 1024 bytes in full"},
		{"a package of a mebibyte", setOf(t, newFile("a", strings.Repeat("a", 1<<20), nil)), false, "more than 1024 bytes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := checkCost(t, tc.data, descriptor.Limits{})
			var e *descriptor.Error
			switch {
			case tc.accepted && err != nil:
				t.Errorf("Parse refuses the set: %v", err)
			case tc.accepted:
			case err == nil:
				t.Error("Parse takes the set")
			case !errors.As(err, &e) || (e.Reason != descriptor.ReasonLimit && e.Reason != descriptor.ReasonImport && e.Reason != descriptor.ReasonLink) ||
				!strings.Contains(e.Msg, tc.msg) || len(e.Msg) > 512:
				t.Errorf("Parse says %v, want %q", err, tc.msg)
			}
		})
	}
}

// TestParseMeetsItsMemory finds the least memory a set is read with. One byte
// less refuses it, whatever part of the set the memory is for.
func TestParseMeetsItsMemory(t *testing.T) {
	for name, data := range map[string][]byte{
		"extensions": descriptortest.Compile(t, descriptortest.Text(`syntax = "proto2"; package `+strings.Repeat("a.", 480)+`a;
			message M { extensions 1 to max; } `+func() string {
			var b strings.Builder
			for i := range 500 {
				fmt.Fprintf(&b, "extend M { optional bool x%d = %d; } ", i, i+1)
			}
			return b.String()
		}())),
		"bindings": methodFile(t, rule([]byte(strings.Repeat("\x5a\x00", 5000)))),
		"fields":   large(t, 200),
	} {
		t.Run(name, func(t *testing.T) {
			_, cost, err := descriptor.ParseCost(t.Context(), data, descriptor.Limits{})
			if err != nil {
				t.Fatal(err)
			}
			enough := int(cost.Memory)
			if _, err := checkCost(t, data, descriptor.Limits{Memory: enough}); err != nil {
				t.Errorf("Parse refuses the set under the %d bytes it takes: %v", enough, err)
			}
			if e := refused(t, data, descriptor.Limits{Memory: enough - 1}); e.Reason != descriptor.ReasonLimit || !strings.Contains(e.Msg, "bytes of memory to read") {
				t.Errorf("Parse says %v: %s", e.Reason, e.Msg)
			}
		})
	}
}

// ending is a context that ends after its error was looked at a number of
// times.
type ending struct {
	context.Context
	left int
}

func (c *ending) Err() error {
	if c.left--; c.left < 0 {
		return context.Canceled
	}
	return nil
}

func TestParseStopsWithItsContext(t *testing.T) {
	// One file, so that only looking inside it can stop its reading, whose
	// types have names that take long to resolve and long to sort.
	pkg := strings.TrimSuffix(strings.Repeat("a.", 300), ".")
	data := setOf(t, newFile("a", pkg, func(f *descriptorpb.FileDescriptorProto) {
		m := &descriptorpb.DescriptorProto{Name: proto.String("M")}
		for i := range 5_000 {
			m.Field = append(m.Field, &descriptorpb.FieldDescriptorProto{
				Name: proto.String("field_of_the_message_" + short(i)), Number: proto.Int32(int32(5000 - i)), TypeName: proto.String("." + pkg + ".M"),
			})
		}
		f.MessageType = []*descriptorpb.DescriptorProto{m}
	}))
	_, cost, err := descriptor.ParseCost(t.Context(), data, descriptor.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	looks := 0
	for ; ; looks++ {
		set, err := descriptor.Parse(&ending{Context: t.Context(), left: looks}, data, descriptor.Limits{})
		if err == nil {
			break
		}
		if !errors.Is(err, context.Canceled) || set != nil {
			t.Fatalf("Parse = %v, %v after %d looks, want context.Canceled", set, err, looks)
		}
	}
	// A charge may be larger than the distance between two looks.
	if want := int(cost.Steps / descriptor.StepsPerCheck / 4); looks < max(want, 20) {
		t.Errorf("Parse looks at its context %d times in %d steps, want at least %d", looks, cost.Steps, max(want, 20))
	}
}

// large returns a set of n messages of 10 fields each.
func large(tb testing.TB, n int) []byte {
	tb.Helper()
	return setOf(tb, newFile("large.proto", "large.v1", func(f *descriptorpb.FileDescriptorProto) {
		for i := range n {
			m := &descriptorpb.DescriptorProto{Name: proto.String(fmt.Sprintf("Message%d", i))}
			for j := range 10 {
				name := fmt.Sprintf("field_%d_of_%d", j, i)
				m.Field = append(m.Field, &descriptorpb.FieldDescriptorProto{
					Name: proto.String(name), JsonName: proto.String(strings.ReplaceAll(name, "_o", "O")), Number: proto.Int32(int32(j + 1)),
					Type: descriptorpb.FieldDescriptorProto_TYPE_STRING.Enum(), Label: descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(),
				})
			}
			f.MessageType = append(f.MessageType, m)
		}
	}))
}

func TestSizeIsWhatTheSetHolds(t *testing.T) {
	for name, data := range map[string][]byte{
		"fields": large(t, 20_000),
		"names": setOf(t, newFile("a", strings.Repeat("a", 100), func(f *descriptorpb.FileDescriptorProto) {
			for i := range 20_000 {
				f.MessageType = append(f.MessageType, &descriptorpb.DescriptorProto{Name: proto.String("AMessageOfTheSet" + short(i))})
			}
		})),
		"values": setOf(t, raw(5, slices.Concat(text(1, "E"), repeat(100_000, 2, func(i int) []byte {
			return protowire.AppendVarint(protowire.AppendTag(text(1, short(i)), 2, protowire.VarintType), uint64(i)) //nolint:gosec // G115: a small constant.
		})))),
		"rules": methodFile(t, rule(repeat(50_000, 11, func(i int) []byte { return text(2, "/v1/things/"+short(i)) }))),
	} {
		t.Run(name, func(t *testing.T) {
			var before, after runtime.MemStats
			runtime.GC()
			runtime.ReadMemStats(&before)
			set := parse(t, data)
			runtime.GC()
			runtime.ReadMemStats(&after)
			held := int64(after.HeapAlloc) - int64(before.HeapAlloc) //nolint:gosec // G115: no heap has 2^63 bytes.
			const noise = 64 << 10
			if s := set.Size(); s+noise < held || s > 2*held+noise {
				t.Errorf("Size() = %d, want at least the %d bytes the heap grew by and no more than twice as many", s, held)
			}
			if name == "fields" && set.Size() > 200*200_000 {
				t.Errorf("the set takes %d bytes for each field, more than 200", set.Size()/200_000)
			}
			runtime.KeepAlive(data)
			runtime.KeepAlive(set)
		})
	}
}

func BenchmarkParse(b *testing.B) {
	data := large(b, 6_000)
	b.SetBytes(int64(len(data)))
	b.ReportAllocs()
	var size int64
	for b.Loop() {
		size = parse(b, data).Size()
	}
	b.ReportMetric(float64(size)/60_000, "held-B/field")
}
