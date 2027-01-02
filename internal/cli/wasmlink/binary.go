// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package wasmlink

import (
	"encoding/binary"
	"errors"
	"fmt"
	"unicode/utf8"
)

// The binary format of WebAssembly 2.0
// (https://www.w3.org/TR/wasm-core-2/#binary-format), as far as the linker
// reads it.

// header starts a module: the magic number and version 1.
const header = "\x00asm\x01\x00\x00\x00"

// Section identifiers.
const (
	sectionCustom byte = iota
	sectionType
	sectionImport
	sectionFunction
	sectionTable
	sectionMemory
	sectionGlobal
	sectionExport
	sectionStart
	sectionElement
	sectionCode
	sectionData
	sectionDataCount
)

// The kinds of imports and exports.
const (
	kindFunction byte = iota
	kindTable
	kindMemory
	kindGlobal
)

// formFunction starts the type of a function.
const formFunction byte = 0x60

// Value types.
const (
	typeI32    byte = 0x7f
	typeI64    byte = 0x7e
	typeV128   byte = 0x7b
	typeFunc   byte = 0x70
	typeExtern byte = 0x6f
)

// Opcodes that the linker reads or writes by name.
const (
	opUnreachable byte = 0x00
	opBlock       byte = 0x02
	opLoop        byte = 0x03
	opIf          byte = 0x04
	opElse        byte = 0x05
	opEnd         byte = 0x0b
	opBr          byte = 0x0c
	opBrIf        byte = 0x0d
	opBrTable     byte = 0x0e
	opReturn      byte = 0x0f
	opCall        byte = 0x10
	opCallTable   byte = 0x11
	opDrop        byte = 0x1a
	opSelect      byte = 0x1b
	opSelectTyped byte = 0x1c
	opLocalGet    byte = 0x20
	opLocalSet    byte = 0x21
	opGlobalGet   byte = 0x23
	opGlobalSet   byte = 0x24
	opTableSet    byte = 0x26
	opI32Load     byte = 0x28
	opI64Load     byte = 0x29
	opI32Load8U   byte = 0x2d
	opI32Store    byte = 0x36
	opI64Store    byte = 0x37
	opI32Store8   byte = 0x3a
	opI64Store32  byte = 0x3e
	opMemorySize  byte = 0x3f
	opMemoryGrow  byte = 0x40
	opI32Const    byte = 0x41
	opI64Const    byte = 0x42
	opF32Const    byte = 0x43
	opF64Const    byte = 0x44
	opI32Eqz      byte = 0x45
	opI32Eq       byte = 0x46
	opI64GtU      byte = 0x56
	opI32Add      byte = 0x6a
	opI32Sub      byte = 0x6b
	opI64Add      byte = 0x7c
	opI64DivU     byte = 0x80
	opI64RemU     byte = 0x82
	opI32WrapI64  byte = 0xa7
	opI64Extend32 byte = 0xc4
	opRefNull     byte = 0xd0
	opRefIsNull   byte = 0xd1
	opRefFunc     byte = 0xd2
	opMisc        byte = 0xfc
	opVector      byte = 0xfd
)

const (
	pageSize = 64 << 10
	// maxPages is the most pages a memory has.
	maxPages = 1 << 16
)

// errMalformed reports a module that is no WebAssembly 2.0 binary.
var errMalformed = errors.New("not a WebAssembly 2.0 module")

// malformed returns an errMalformed that says why.
func malformed(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{errMalformed}, args...)...)
}

// split returns the content of each section of the module bin but the custom
// ones.
func split(bin []byte) (map[byte][]byte, error) {
	r := &reader{b: bin}
	if head, err := r.bytes(uint32(len(header))); err != nil || string(head) != header {
		return nil, malformed("no header")
	}
	sections := map[byte][]byte{}
	last := 0
	for !r.eof() {
		id, err := r.byte()
		if err != nil {
			return nil, err
		}
		payload, err := r.vector()
		if err != nil {
			return nil, err
		}
		if id == sectionCustom {
			continue
		}
		at := position(id)
		if at <= last {
			return nil, malformed("section %d is unknown or out of order", id)
		}
		last = at
		sections[id] = payload
	}
	return sections, nil
}

// position returns the place of the section id in the order of a module's
// sections, 0 for an unknown one.
func position(id byte) int {
	switch {
	case id >= sectionType && id <= sectionElement:
		return int(id)
	case id == sectionDataCount:
		return int(sectionElement) + 1
	case id == sectionCode || id == sectionData:
		return int(id) + 1
	default:
		return 0
	}
}

// reader reads the binary format.
type reader struct {
	b   []byte
	off int
}

func (r *reader) eof() bool { return r.off >= len(r.b) }

func (r *reader) byte() (byte, error) {
	if r.eof() {
		return 0, malformed("cut short")
	}
	c := r.b[r.off]
	r.off++
	return c, nil
}

// bytes returns the next n bytes.
func (r *reader) bytes(n uint32) ([]byte, error) {
	if uint64(n) > uint64(len(r.b)-r.off) { //nolint:gosec // G115: off is a place in b.
		return nil, malformed("cut short")
	}
	b := r.b[r.off : r.off+int(n)]
	r.off += int(n)
	return b, nil
}

// u32 reads an unsigned integer of 32 bits.
func (r *reader) u32() (uint32, error) {
	var v uint32
	for shift := 0; ; shift += 7 {
		c, err := r.byte()
		if err != nil {
			return 0, err
		}
		if shift == 28 && c > 0x0f {
			return 0, malformed("an integer past 32 bits")
		}
		v |= uint32(c&0x7f) << shift
		if c&0x80 == 0 {
			return v, nil
		}
	}
}

// signed reads a signed integer of at most bits bits.
func (r *reader) signed(bits int) (int64, error) {
	var v int64
	for shift := 0; shift < bits; {
		c, err := r.byte()
		if err != nil {
			return 0, err
		}
		v |= int64(c&0x7f) << shift
		shift += 7
		if c&0x80 != 0 {
			continue
		}
		if shift < 64 {
			// Bit 6 of the last byte is the sign.
			v = v << (64 - shift) >> (64 - shift)
		}
		return v, nil
	}
	return 0, malformed("an integer past %d bits", bits)
}

// count reads the length of a vector whose elements take at least size bytes
// each, so that no length passes what the section can hold.
func (r *reader) count(size int) (int, error) {
	n, err := r.u32()
	if err != nil {
		return 0, err
	}
	if uint64(n)*uint64(size) > uint64(len(r.b)-r.off) { //nolint:gosec // G115: size is a small constant.
		return 0, malformed("a vector longer than its section")
	}
	return int(n), nil
}

// vector reads a vector of bytes.
func (r *reader) vector() ([]byte, error) {
	n, err := r.u32()
	if err != nil {
		return nil, err
	}
	return r.bytes(n)
}

// name reads a name.
func (r *reader) name() (string, error) {
	b, err := r.vector()
	if err != nil {
		return "", err
	}
	if !utf8.Valid(b) {
		return "", malformed("a name that is not UTF-8")
	}
	return string(b), nil
}

// valType reads a value type.
func (r *reader) valType() (byte, error) {
	t, err := r.byte()
	if err != nil {
		return 0, err
	}
	if t >= typeV128 && t <= typeI32 || t == typeFunc || t == typeExtern {
		return t, nil
	}
	return 0, malformed("value type 0x%02x", t)
}

// valTypes reads a vector of value types.
func (r *reader) valTypes() ([]byte, error) {
	n, err := r.count(1)
	if err != nil {
		return nil, err
	}
	at := r.off
	for range n {
		if _, err := r.valType(); err != nil {
			return nil, err
		}
	}
	return r.b[at:r.off], nil
}

// limits are the sizes of a memory or table.
type limits struct {
	minimum, maximum uint32
	hasMaximum       bool
}

// append appends the encoding of l to out.
func (l limits) append(out []byte) []byte {
	if !l.hasMaximum {
		return binary.AppendUvarint(append(out, 0), uint64(l.minimum))
	}
	return binary.AppendUvarint(binary.AppendUvarint(append(out, 1), uint64(l.minimum)), uint64(l.maximum))
}

func (r *reader) limits() (limits, error) {
	flags, err := r.byte()
	if err != nil {
		return limits{}, err
	}
	if flags > 1 {
		return limits{}, malformed("a memory or table of flags 0x%02x", flags)
	}
	l := limits{hasMaximum: flags == 1}
	if l.minimum, err = r.u32(); err != nil {
		return limits{}, err
	}
	if l.hasMaximum {
		l.maximum, err = r.u32()
	}
	return l, err
}

// table reads the type of a table.
func (r *reader) table() error {
	t, err := r.byte()
	if err != nil {
		return err
	}
	if t != typeFunc && t != typeExtern {
		return malformed("a table of type 0x%02x", t)
	}
	_, err = r.limits()
	return err
}

// globalType is the type of a global.
type globalType struct {
	valType byte
	mutable bool
}

// global reads the type of a global.
func (r *reader) global() (globalType, error) {
	t, err := r.valType()
	if err != nil {
		return globalType{}, err
	}
	mutable, err := r.byte()
	if err != nil {
		return globalType{}, err
	}
	if mutable > 1 {
		return globalType{}, malformed("a global of mutability 0x%02x", mutable)
	}
	return globalType{valType: t, mutable: mutable == 1}, nil
}

// address returns the address that the constant expression at r is, or -1 when
// it is no constant. It leaves the expression unread.
func (r *reader) address() int64 {
	p := *r
	if op, err := p.byte(); err != nil || op != opI32Const {
		return -1
	}
	v, err := p.signed(32)
	if err != nil {
		return -1
	}
	if op, err := p.byte(); err != nil || op != opEnd {
		return -1
	}
	return int64(uint32(v)) //nolint:gosec // G115: an address is the unsigned value of the i32's bits.
}

// immediates skips what follows the opcode op, any but those that name a
// function.
func (r *reader) immediates(op byte) error {
	switch op {
	case opBlock, opLoop, opIf:
		// A type, or the index of one as a signed integer of 33 bits.
		_, err := r.signed(33)
		return err
	case opBrTable:
		n, err := r.count(1)
		if err != nil {
			return err
		}
		return r.indexes(n + 1)
	case opCallTable:
		return r.indexes(2)
	case opSelectTyped:
		_, err := r.valTypes()
		return err
	case opBr, opBrIf, opMemorySize, opMemoryGrow:
		return r.indexes(1)
	case opI32Const:
		_, err := r.signed(32)
		return err
	case opI64Const:
		_, err := r.signed(64)
		return err
	case opF32Const:
		_, err := r.bytes(4)
		return err
	case opF64Const:
		_, err := r.bytes(8)
		return err
	case opRefNull:
		_, err := r.valType()
		return err
	case opMisc:
		return r.misc()
	case opVector:
		return r.vectorImmediates()
	case opElse, opEnd, opReturn, opDrop, opSelect, opRefIsNull:
		return nil
	}
	switch {
	case op <= 0x01, op >= opI32Eqz && op <= opI64Extend32:
		// unreachable, nop and the numeric instructions.
		return nil
	case op >= opLocalGet && op <= opTableSet:
		return r.indexes(1)
	case op >= opI32Load && op <= opI64Store32:
		return r.memoryArgument()
	default:
		return malformed("opcode 0x%02x", op)
	}
}

// indexes skips n indexes.
func (r *reader) indexes(n int) error {
	for range n {
		if _, err := r.u32(); err != nil {
			return err
		}
	}
	return nil
}

// memoryArgument skips the alignment and offset of a load or store.
func (r *reader) memoryArgument() error {
	align, err := r.u32()
	if err != nil {
		return err
	}
	if align > 4 {
		// Past the widest access; a bit above it would name another memory.
		return malformed("a memory access of alignment 2^%d", align)
	}
	_, err = r.u32()
	return err
}

// misc skips what follows the prefix 0xfc: the number of the instruction and
// its immediates.
func (r *reader) misc() error {
	op, err := r.u32()
	if err != nil {
		return err
	}
	switch {
	case op <= 7:
		// The saturating truncations.
		return nil
	case op == 8, op == 10, op == 12, op == 14:
		// memory.init, memory.copy, table.init and table.copy.
		return r.indexes(2)
	case op <= 17:
		// data.drop, memory.fill, elem.drop, table.grow, table.size and
		// table.fill.
		return r.indexes(1)
	default:
		return malformed("opcode 0xfc %d", op)
	}
}

// vectorImmediates skips what follows the prefix 0xfd: the number of the
// vector instruction and its immediates.
func (r *reader) vectorImmediates() error {
	op, err := r.u32()
	if err != nil {
		return err
	}
	switch {
	case op <= 11, op == 92, op == 93:
		// The loads and v128.store.
		return r.memoryArgument()
	case op == 12, op == 13:
		// v128.const and i8x16.shuffle.
		_, err = r.bytes(16)
		return err
	case op >= 21 && op <= 34:
		// The instructions on one lane.
		_, err = r.byte()
		return err
	case op >= 84 && op <= 91:
		// The loads and stores of one lane.
		if err := r.memoryArgument(); err != nil {
			return err
		}
		_, err = r.byte()
		return err
	case op <= 255:
		return nil
	default:
		return malformed("opcode 0xfd %d", op)
	}
}

// appendVector appends the vector of bytes b.
func appendVector(out, b []byte) []byte {
	return append(binary.AppendUvarint(out, uint64(len(b))), b...)
}

// appendI32Const appends the instruction i32.const v.
func appendI32Const(out []byte, v int32) []byte {
	return appendSigned(append(out, opI32Const), int64(v))
}

// appendI64Const appends the instruction i64.const v.
func appendI64Const(out []byte, v int64) []byte { return appendSigned(append(out, opI64Const), v) }

// appendSigned appends the signed integer v.
func appendSigned(out []byte, v int64) []byte {
	for {
		c := byte(v & 0x7f)
		v >>= 7
		if v == 0 && c&0x40 == 0 || v == -1 && c&0x40 != 0 {
			return append(out, c)
		}
		out = append(out, c|0x80)
	}
}
