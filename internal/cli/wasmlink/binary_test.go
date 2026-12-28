// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package wasmlink

import (
	"bytes"
	"fmt"
	"math"
	"slices"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/filter"
	ht "github.com/ravindu-rev/ruralz/internal/pluginhost/pluginhosttest"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// call is the opcode that Link rewrites. The immediates of the vectors below
// hold it wherever a value may, so a reader that takes an immediate for an
// instruction shows.
const call = opCall

// vectors returns every instruction of WebAssembly 2.0 but call and ref.func,
// each a sequence that is valid in a function of everyInstruction after an
// unreachable; void is the index of the type without parameters and results.
func vectors(void byte) [][]byte {
	out := [][]byte{
		{opBlock, 0x40, opEnd},                         // block
		{opBlock, typeI32, 0x00, opEnd},                // block (result i32)
		{opLoop, void | 0x80, 0x00, opEnd},             // loop of a type, in two bytes
		{opIf, 0x40, opElse, opEnd},                    // if, else
		{opBr, 0x00},                                   // br
		{opBrIf, 0x80, 0x00},                           // br_if, its label in two bytes
		{opBrTable, 0x02, 0x00, 0x00, 0x00},            // br_table
		{opCallTable, void, 0x00},                      // call_indirect
		{opSelectTyped, 0x01, typeExtern},              // select externref
		{0x20, call},                                   // local.get
		{0x21, call},                                   // local.set
		{0x22, call},                                   // local.tee
		{0x23, call},                                   // global.get
		{0x24, call},                                   // global.set
		{0x25, 0x01},                                   // table.get
		{0x26, 0x00},                                   // table.set
		{opMemorySize, 0x00},                           // memory.size
		{opMemoryGrow, 0x00},                           // memory.grow
		{opI32Const, call},                             // i32.const 16
		{opI32Const, 0xff, 0xff, 0xff, 0xff, 0x07},     // i32.const, the largest
		{opI32Const, 0x80, 0x80, 0x80, 0x80, 0x78},     // i32.const, the smallest
		{opI64Const, call | 0x80, call},                // i64.const
		append([]byte{opI64Const}, minI64()...),        // i64.const, the smallest
		append([]byte{opF32Const}, repeat(4, call)...), // f32.const
		append([]byte{opF64Const}, repeat(8, call)...), // f64.const
		{opRefNull, typeFunc},                          // ref.null func
		{opRefNull, typeExtern},                        // ref.null extern
		{opMisc, 0x08, 0x00, 0x00},                     // memory.init
		{opMisc, 0x09, 0x00},                           // data.drop
		{opMisc, 0x0a, 0x00, 0x00},                     // memory.copy
		{opMisc, 0x0b, 0x00},                           // memory.fill
		{opMisc, 0x0c, 0x00, 0x00},                     // table.init
		{opMisc, 0x0d, 0x00},                           // elem.drop
		{opMisc, 0x0e, 0x00, 0x00},                     // table.copy
		{opMisc, 0x0f, 0x01},                           // table.grow
		{opMisc, 0x10, 0x00},                           // table.size
		{opMisc, 0x11, 0x01},                           // table.fill
	}
	for _, op := range []byte{0x00, 0x01, opReturn, opDrop, opSelect, opRefIsNull} {
		out = append(out, []byte{op})
	}
	for op := opI32Load; op <= opI64Store32; op++ {
		// An alignment of 1 and the offset 2064, which is 0x90 0x10.
		out = append(out, []byte{op, 0x00, call | 0x80, call})
	}
	for op := opI32Eqz; op <= opI64Extend32; op++ {
		out = append(out, []byte{op})
	}
	for op := range byte(8) {
		out = append(out, []byte{opMisc, op}) // The saturating truncations.
	}
	// What WebAssembly 2.0 leaves undefined among the vector instructions.
	reserved := []uint32{154, 162, 165, 166, 175, 176, 178, 179, 180, 187, 194, 197, 198, 207, 208, 210, 211, 212, 226, 238}
	for op := range uint32(256) {
		if slices.Contains(reserved, op) {
			continue
		}
		v := append([]byte{opVector}, ht.U32(op)...)
		switch {
		case op <= 11, op == 92, op == 93:
			v = append(v, 0x00, call)
		case op == 12, op == 13:
			v = append(v, repeat(16, call)...)
		case op >= 21 && op <= 34:
			v = append(v, 0x01)
		case op >= 84 && op <= 91:
			v = append(v, 0x00, call, 0x01)
		}
		out = append(out, v)
	}
	return out
}

func repeat(n int, b byte) []byte { return bytes.Repeat([]byte{b}, n) }

// minI64 returns the encoding of the smallest 64-bit integer, ten bytes.
func minI64() []byte { return append(repeat(9, 0x80), 0x7f) }

// everyInstruction returns an engine with a function for each of vectors,
// which calls clock_now after it, and with every form of an element and of a
// data segment.
func everyInstruction() []byte {
	g := newEngine("log", "clock_now", "random_bytes")
	clock := g.Fn("clock_now")
	void := g.M.Type(ht.Sig(nil))
	for g.M.Global(ht.I32, true, 0) < uint32(call) {
		// The vectors name the global call.
		continue
	}
	// The table 0 holds functions, the table 1 host references.
	g.M.RawSection(ht.SectionTable, []byte{2, typeFunc, 0, 8, typeExtern, 0, 8})
	for _, v := range vectors(byte(void)) { //nolint:gosec // G115: a small index.
		g.Func(ht.Sig(nil), []ht.Locals{{N: uint32(call) + 1, Type: ht.I32}},
			ht.Op(ht.OpUnreachable), v, ht.Op(ht.OpUnreachable), []byte{opRefFunc}, ht.U32(clock), ht.Op(ht.OpDrop),
			ht.I32Const(0), ht.Call(clock), ht.Op(ht.OpDrop))
	}
	at := ht.Code(ht.I32Const(0), ht.End())
	functions := ht.Code(ht.U32(2), ht.U32(clock), ht.U32(clock+3))
	expressions := ht.Code(ht.U32(2), []byte{opRefFunc}, ht.U32(clock), ht.End(), []byte{opRefNull, typeFunc}, ht.End())
	g.M.RawSection(ht.SectionElement, ht.Code(ht.U32(8),
		[]byte{0}, at, functions,
		[]byte{1, 0}, functions,
		[]byte{2, 0}, at, []byte{0}, functions,
		[]byte{3, 0}, functions,
		[]byte{4}, at, expressions,
		[]byte{5, typeFunc}, expressions,
		[]byte{6, 1}, at, []byte{typeExtern, 1, opRefNull, typeExtern}, ht.End(),
		[]byte{7, typeFunc}, expressions))
	g.M.RawSection(ht.SectionDataCount, []byte{3})
	g.M.RawSection(ht.SectionData, ht.Code(ht.U32(3),
		[]byte{1}, ht.Name("passive"),
		[]byte{0}, at, ht.Name("active"),
		[]byte{2, 0}, at, ht.Name("active in a memory it names")))
	g.Phase("rz_on_request_headers", nil, ht.I32Const(0))
	return g.Encode()
}

// TestEveryInstruction: Link rewrites the call after each instruction of
// WebAssembly 2.0 and leaves the instruction as it is. The host's compiler
// accepts every one of them, so the vectors have the encodings of the
// standard.
func TestEveryInstruction(t *testing.T) {
	l := linker{moved: []uint32{1, 0}}
	for _, v := range vectors(0) {
		t.Run(fmt.Sprintf("% x", v), func(t *testing.T) {
			body := func(f byte) []byte {
				return ht.Code([]byte{0x01, 0x03, typeI32}, v, []byte{opCall, f, opRefFunc, f, opEnd})
			}
			got, err := l.body(nil, &reader{b: body(0)})
			if err != nil || !bytes.Equal(got, body(1)) {
				t.Errorf("% x became % x (%v), want % x", body(0), got, err, body(1))
			}
		})
	}
	bin, err := Link(everyInstruction(), options("x", onRequestHeaders(), "log", "random_bytes"))
	if err != nil {
		t.Fatal(err)
	}
	if r, _ := run(t, bin, onRequestHeaders(), v1alpha1.CapabilityClockRead); r.Outcome != filter.Continue {
		t.Errorf("outcome %v (%s), want Continue", r.Outcome, r.Code)
	}
}

// TestIntegers: the reader takes each integer of the format, in every
// encoding the format allows it, and no longer one.
func TestIntegers(t *testing.T) {
	for _, c := range []struct {
		b    []byte
		want uint32
		ok   bool
	}{
		{[]byte{0x00}, 0, true},
		{[]byte{0x7f}, 127, true},
		{[]byte{0x80, 0x01}, 128, true},
		{[]byte{0x90, 0x80, 0x80, 0x80, 0x00}, 16, true},
		{[]byte{0xff, 0xff, 0xff, 0xff, 0x0f}, math.MaxUint32, true},
		{[]byte{0xff, 0xff, 0xff, 0xff, 0x1f}, 0, false},
		{[]byte{0x80, 0x80, 0x80, 0x80, 0x80, 0x00}, 0, false},
		{[]byte{0x80}, 0, false},
		{nil, 0, false},
	} {
		r := &reader{b: c.b}
		got, err := r.u32()
		if (err == nil) != c.ok || got != c.want || c.ok && !r.eof() {
			t.Errorf("u32 of % x = %d, %v, want %d, ok %v", c.b, got, err, c.want, c.ok)
		}
	}
	for _, v := range []int32{0, 1, -1, 63, 64, -64, -65, 8191, 8192, denied, math.MaxInt32, math.MinInt32} {
		b := appendI32Const(nil, v)
		r := &reader{b: b[1:]}
		got, err := r.signed(32)
		if err != nil || got != int64(v) || !r.eof() || !bytes.Equal(b, ht.I32Const(v)) {
			t.Errorf("i32.const %d is % x, which reads as %d, %v", v, b, got, err)
		}
	}
	for _, c := range []struct {
		bits int
		b    []byte
		want int64
		ok   bool
	}{
		{64, minI64(), math.MinInt64, true},
		{64, append(repeat(9, 0xff), 0x00), math.MaxInt64, true},
		{64, repeat(11, 0x80), 0, false},
		{33, []byte{0x40}, -64, true},
		{33, []byte{0xc0, 0x00}, 64, true},
		{33, repeat(6, 0x80), 0, false},
		{32, repeat(6, 0xff), 0, false},
		{32, []byte{0xff}, 0, false},
	} {
		got, err := (&reader{b: c.b}).signed(c.bits)
		if (err == nil) != c.ok || got != c.want {
			t.Errorf("signed(%d) of % x = %d, %v, want %d, ok %v", c.bits, c.b, got, err, c.want, c.ok)
		}
	}
}
