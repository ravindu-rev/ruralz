// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package wasmlink makes the module of a Plugin from the prebuilt engine of
// an engine-based PDK and the Plugin's script
// (docs/architecture/05-wasm-plugin-system.md "Import shim").
//
// An engine is a WebAssembly module that imports every Host Function,
// exports every Phase and runs the script it finds through the global it
// exports as rz_script. Link gives it the script, and leaves of its imports
// and exports what the Plugin has: a function of the module that returns the
// ABI's denied error takes the place of each import the Plugin may not have,
// so the module asks its host for nothing else.
//
// Link reads modules it did not make: it checks the structure it depends on
// and refuses what is not WebAssembly 2.0. Whether the module is valid is for
// the compile to tell, as with the output of any other toolchain. The same
// engine and Options give the same bytes.
package wasmlink

import (
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
)

// ScriptExport is the global an engine exports with the address of its
// script's place: two little-endian 32-bit words, the script's address and
// its length in bytes, both zero in an engine without a script. A NUL byte
// follows the script in memory.
const ScriptExport = "rz_script"

// placeSize is the size of a script's place.
const placeSize = 8

// Options are what a Plugin makes of an engine.
type Options struct {
	// Script is what the engine runs.
	Script []byte
	// Exports are the functions the module exports; the engine has each.
	Exports []string
	// Deny reports whether the module may not import the function name of
	// module; nil denies none.
	Deny func(module, name string) bool
	// Denied is what a function returns that takes the place of an import.
	Denied int32
}

// Link returns the module of engine and o. The module keeps the engine's
// memory, exported as the engine exports it, and none of its custom
// sections, which may name functions by indexes that no longer hold.
func Link(engine []byte, o Options) ([]byte, error) {
	in, err := split(engine)
	if err != nil {
		return nil, fmt.Errorf("the engine: %w", err)
	}
	l := linker{o: o}
	out := make([]byte, 0, len(engine)+len(o.Script)+1024)
	out = append(out, header...)
	for _, s := range []struct {
		id    byte
		build func(*reader) ([]byte, error)
	}{
		{sectionType, l.types},
		{sectionImport, l.imports},
		{sectionFunction, l.functions},
		{sectionTable, l.tables},
		{sectionMemory, l.memory},
		{sectionGlobal, l.globals},
		{sectionExport, l.exports},
		{sectionStart, l.start},
		{sectionElement, l.elements},
		{sectionDataCount, l.dataCount},
		{sectionCode, l.code},
		{sectionData, l.data},
	} {
		payload, present := in[s.id]
		if !present {
			if s.id == sectionStart || s.id == sectionDataCount {
				continue
			}
			// Every other section holds a vector, an absent one no element.
			payload = []byte{0}
		}
		r := &reader{b: payload}
		b, err := s.build(r)
		if err == nil && !r.eof() {
			err = malformed("trailing bytes")
		}
		if errors.Is(err, errMalformed) {
			return nil, fmt.Errorf("the engine: section %d: %w", s.id, err)
		}
		if err != nil {
			return nil, err
		}
		if !present && len(b) == 1 {
			// Still no element.
			continue
		}
		out = append(out, s.id)
		out = binary.AppendUvarint(out, uint64(len(b)))
		out = append(out, b...)
	}
	return out, nil
}

// linker is one run of Link, whose methods each rebuild one section, in the
// order the sections have in a module.
type linker struct {
	o Options
	// deniable holds, for each type of the engine, whether a function of it
	// returns one i32, as every Host Function does.
	deniable []bool
	// moved holds the index in the module of each function the engine
	// imports: first those kept, then those that a stub takes the place of,
	// so the functions the engine defines keep their indexes.
	moved []uint32
	// stubs holds the type of each stub.
	stubs []uint32
	// addrs holds the value of each global of the engine that is a constant
	// i32, and -1 for any other.
	addrs []int64
	// functionCount is the number of functions the engine defines.
	functionCount int
	// scriptAt is where the script starts, the end of the engine's memory.
	scriptAt int64
	// place is where the engine finds the script's address and length.
	place uint32
}

// types keeps the types.
func (l *linker) types(r *reader) ([]byte, error) {
	n, err := r.count(3)
	if err != nil {
		return nil, err
	}
	l.deniable = make([]bool, n)
	for i := range l.deniable {
		form, err := r.byte()
		if err != nil {
			return nil, err
		}
		if form != 0x60 {
			return nil, malformed("type %d is no function type", i)
		}
		if _, err := r.valTypes(); err != nil {
			return nil, err
		}
		results, err := r.valTypes()
		if err != nil {
			return nil, err
		}
		l.deniable[i] = len(results) == 1 && results[0] == typeI32
	}
	return r.b, nil
}

// imports drops the functions the Plugin may not have.
func (l *linker) imports(r *reader) ([]byte, error) {
	n, err := r.count(4)
	if err != nil {
		return nil, err
	}
	var kept []byte
	var count uint64
	// denied holds, for each function import, whether a stub takes its
	// place.
	var denied []bool
	for range n {
		at := r.off
		module, err := r.name()
		if err != nil {
			return nil, err
		}
		name, err := r.name()
		if err != nil {
			return nil, err
		}
		kind, err := r.byte()
		if err != nil {
			return nil, err
		}
		deny := false
		switch kind {
		case kindFunction:
			var t uint32
			if t, err = r.u32(); err != nil {
				return nil, err
			}
			deny = l.o.Deny != nil && l.o.Deny(module, name)
			denied = append(denied, deny)
			if !deny {
				break
			}
			if uint64(t) >= uint64(len(l.deniable)) || !l.deniable[t] {
				return nil, fmt.Errorf("the engine imports %s.%s, which returns no i32 and so no error of the ABI", module, name)
			}
			l.stubs = append(l.stubs, t)
		case kindTable:
			err = r.table()
		case kindMemory:
			err = fmt.Errorf("the engine imports its memory, %s.%s", module, name)
		case kindGlobal:
			l.addrs = append(l.addrs, -1)
			_, err = r.global()
		default:
			err = malformed("import kind 0x%02x", kind)
		}
		if err != nil {
			return nil, err
		}
		if !deny {
			kept = append(kept, r.b[at:r.off]...)
			count++
		}
	}
	l.moved = make([]uint32, len(denied))
	next := uint32(0)
	for _, stubs := range []bool{false, true} {
		for i, d := range denied {
			if d == stubs {
				l.moved[i] = next
				next++
			}
		}
	}
	return append(binary.AppendUvarint(nil, count), kept...), nil
}

// index returns the index in the module of the engine's function i.
func (l *linker) index(i uint32) uint32 {
	if uint64(i) < uint64(len(l.moved)) {
		return l.moved[i]
	}
	return i
}

// functions puts the types of the stubs before those of the engine's own
// functions.
func (l *linker) functions(r *reader) ([]byte, error) {
	n, err := r.count(1)
	if err != nil {
		return nil, err
	}
	l.functionCount = n
	out := binary.AppendUvarint(nil, uint64(n)+uint64(len(l.stubs))) //nolint:gosec // G115: two counts.
	for _, t := range l.stubs {
		out = binary.AppendUvarint(out, uint64(t))
	}
	for range n {
		t, err := r.u32()
		if err != nil {
			return nil, err
		}
		out = binary.AppendUvarint(out, uint64(t))
	}
	return out, nil
}

// tables keeps the tables.
func (l *linker) tables(r *reader) ([]byte, error) {
	n, err := r.count(3)
	if err != nil {
		return nil, err
	}
	for range n {
		if err := r.table(); err != nil {
			return nil, err
		}
	}
	return r.b, nil
}

// memory adds the pages that hold the script, above those the engine starts
// with: the memory it takes from the host later follows them.
func (l *linker) memory(r *reader) ([]byte, error) {
	n, err := r.count(2)
	if err != nil {
		return nil, err
	}
	if n != 1 {
		return nil, fmt.Errorf("the engine has %d memories, want 1", n)
	}
	m, err := r.limits()
	if err != nil {
		return nil, err
	}
	l.scriptAt = int64(m.minimum) * pageSize
	// New memory is zero, as the byte after the script has to be.
	pages := uint64(len(l.o.Script)/pageSize) + 1
	most := uint64(maxPages)
	if m.hasMaximum {
		most = min(most, uint64(m.maximum))
	}
	if uint64(m.minimum)+pages > most {
		return nil, fmt.Errorf("a script of %d bytes does not fit the engine's memory, %d pages of at most %d", len(l.o.Script), m.minimum, most)
	}
	m.minimum += uint32(pages) //nolint:gosec // G115: checked against maxPages.
	return m.append([]byte{1}), nil
}

// globals keeps the globals.
func (l *linker) globals(r *reader) ([]byte, error) {
	n, err := r.count(4)
	if err != nil {
		return nil, err
	}
	out := binary.AppendUvarint(nil, uint64(n)) //nolint:gosec // G115: a count.
	for range n {
		at := r.off
		fixed, err := r.global()
		if err != nil {
			return nil, err
		}
		out = append(out, r.b[at:r.off]...)
		addr := int64(-1)
		if fixed {
			addr = r.address()
		}
		l.addrs = append(l.addrs, addr)
		if out, err = l.expression(out, r); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// exports keeps the memory and the functions the Plugin has, and finds the
// script's place. Any other export is of a Phase the script does not serve or
// of the engine's own toolchain.
func (l *linker) exports(r *reader) ([]byte, error) {
	n, err := r.count(3)
	if err != nil {
		return nil, err
	}
	place := int64(-1)
	var kept []byte
	var count uint64
	var functions []string
	for range n {
		at := r.off
		name, err := r.name()
		if err != nil {
			return nil, err
		}
		kind, err := r.byte()
		if err != nil {
			return nil, err
		}
		head := r.b[at:r.off]
		index, err := r.u32()
		if err != nil {
			return nil, err
		}
		switch {
		case kind == kindFunction && slices.Contains(l.o.Exports, name):
			functions = append(functions, name)
			index = l.index(index)
		case kind == kindMemory:
		case kind == kindGlobal && name == ScriptExport && uint64(index) < uint64(len(l.addrs)):
			place = l.addrs[index]
			continue
		default:
			continue
		}
		kept = append(kept, head...)
		kept = binary.AppendUvarint(kept, uint64(index))
		count++
	}
	if place < 0 || place+placeSize > l.scriptAt {
		return nil, fmt.Errorf("the module is no engine: it exports no address of a script's place as %s", ScriptExport)
	}
	l.place = uint32(place)
	for _, name := range l.o.Exports {
		if !slices.Contains(functions, name) {
			return nil, fmt.Errorf("the engine exports no function %s", name)
		}
	}
	return append(binary.AppendUvarint(nil, count), kept...), nil
}

// start keeps the start function.
func (l *linker) start(r *reader) ([]byte, error) {
	i, err := r.u32()
	if err != nil {
		return nil, err
	}
	return binary.AppendUvarint(nil, uint64(l.index(i))), nil
}

// elements keeps the element segments, which hold the functions that indirect
// calls reach.
func (l *linker) elements(r *reader) ([]byte, error) {
	n, err := r.count(3)
	if err != nil {
		return nil, err
	}
	out := binary.AppendUvarint(nil, uint64(n)) //nolint:gosec // G115: a count.
	for range n {
		if out, err = l.element(out, r); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// The bits of an element segment's flags.
const (
	// elementInactive is set in a passive and in a declarative segment.
	elementInactive = 1 << iota
	// elementExplicit is set in an active segment that names its table, and
	// in a declarative one.
	elementExplicit
	// elementExpressions is set when each element is an expression, not the
	// index of a function.
	elementExpressions
	elementFlags
)

// element appends the element segment at r to out.
func (l *linker) element(out []byte, r *reader) ([]byte, error) {
	at := r.off
	flags, err := r.u32()
	if err != nil {
		return nil, err
	}
	if flags >= elementFlags {
		return nil, malformed("element segment of flags %d", flags)
	}
	if flags&elementInactive == 0 {
		if flags&elementExplicit != 0 {
			if _, err := r.u32(); err != nil {
				return nil, err
			}
		}
		out = append(out, r.b[at:r.off]...)
		if out, err = l.expression(out, r); err != nil {
			return nil, err
		}
		at = r.off
	}
	if flags&(elementInactive|elementExplicit) != 0 {
		// The kind or the type of the elements.
		if _, err := r.byte(); err != nil {
			return nil, err
		}
	}
	n, err := r.count(1)
	if err != nil {
		return nil, err
	}
	out = append(out, r.b[at:r.off]...)
	for range n {
		if flags&elementExpressions != 0 {
			if out, err = l.expression(out, r); err != nil {
				return nil, err
			}
			continue
		}
		i, err := r.u32()
		if err != nil {
			return nil, err
		}
		out = binary.AppendUvarint(out, uint64(l.index(i)))
	}
	return out, nil
}

// segments is the number of data segments data adds.
const segments = 2

// dataCount counts the data segments data adds.
func (l *linker) dataCount(r *reader) ([]byte, error) {
	n, err := r.u32()
	if err != nil {
		return nil, err
	}
	return binary.AppendUvarint(nil, uint64(n)+segments), nil
}

// code puts the bodies of the stubs before those of the engine's own
// functions.
func (l *linker) code(r *reader) ([]byte, error) {
	n, err := r.count(3)
	if err != nil {
		return nil, err
	}
	if n != l.functionCount {
		return nil, malformed("%d functions and %d bodies", l.functionCount, n)
	}
	out := make([]byte, 0, len(r.b)+1024)
	out = binary.AppendUvarint(out, uint64(n)+uint64(len(l.stubs))) //nolint:gosec // G115: two counts.
	// A function without locals.
	stub := append(appendI32Const([]byte{0}, l.o.Denied), opEnd)
	for range l.stubs {
		out = appendVector(out, stub)
	}
	var body []byte
	for range n {
		b, err := r.vector()
		if err != nil {
			return nil, err
		}
		if body, err = l.body(body[:0], &reader{b: b}); err != nil {
			return nil, err
		}
		out = appendVector(out, body)
	}
	return out, nil
}

// body appends the body of a function to out.
func (l *linker) body(out []byte, r *reader) ([]byte, error) {
	runs, err := r.count(2)
	if err != nil {
		return nil, err
	}
	for range runs {
		if _, err := r.u32(); err != nil {
			return nil, err
		}
		if _, err := r.valType(); err != nil {
			return nil, err
		}
	}
	out = append(out, r.b[:r.off]...)
	var last byte
	for !r.eof() {
		if out, last, err = l.instruction(out, r); err != nil {
			return nil, err
		}
	}
	if last != opEnd {
		return nil, malformed("a function without an end")
	}
	return out, nil
}

// expression appends the constant expression at r, up to its end, to out.
func (l *linker) expression(out []byte, r *reader) ([]byte, error) {
	for {
		var op byte
		var err error
		if out, op, err = l.instruction(out, r); err != nil {
			return nil, err
		}
		switch op {
		case opEnd:
			return out, nil
		case opBlock, opLoop, opIf:
			// Each has an end of its own, so the first end would not be the
			// expression's.
			return nil, malformed("a block in a constant expression")
		}
	}
}

// instruction appends the instruction at r to out, a function it names by its
// index in the module, and returns its opcode.
func (l *linker) instruction(out []byte, r *reader) ([]byte, byte, error) {
	at := r.off
	op, err := r.byte()
	if err != nil {
		return nil, 0, err
	}
	if op == opCall || op == opRefFunc {
		i, err := r.u32()
		if err != nil {
			return nil, 0, err
		}
		return binary.AppendUvarint(append(out, op), uint64(l.index(i))), op, nil
	}
	if err := r.immediates(op); err != nil {
		return nil, 0, err
	}
	return append(out, r.b[at:r.off]...), op, nil
}

// data adds the script and its place, after the engine's segments, so that
// none of them overwrites either.
func (l *linker) data(r *reader) ([]byte, error) {
	n, err := r.count(2)
	if err != nil {
		return nil, err
	}
	out := make([]byte, 0, len(r.b)+len(l.o.Script)+64)
	out = binary.AppendUvarint(out, uint64(n)+segments) //nolint:gosec // G115: a count is not negative.
	for range n {
		at := r.off
		flags, err := r.u32()
		if err != nil {
			return nil, err
		}
		if flags > 2 {
			return nil, malformed("data segment of flags %d", flags)
		}
		if flags == 2 {
			// The index of its memory.
			if _, err := r.u32(); err != nil {
				return nil, err
			}
		}
		out = append(out, r.b[at:r.off]...)
		if flags != 1 {
			if out, err = l.expression(out, r); err != nil {
				return nil, err
			}
		}
		b, err := r.vector()
		if err != nil {
			return nil, err
		}
		out = appendVector(out, b)
	}
	at := uint32(l.scriptAt) //nolint:gosec // G115: the page above it is within maxPages.
	out = appendSegment(out, at, l.o.Script)
	place := binary.LittleEndian.AppendUint32(nil, at)
	place = binary.LittleEndian.AppendUint32(place, uint32(len(l.o.Script))) //nolint:gosec // G115: its pages are within maxPages.
	return appendSegment(out, l.place, place), nil
}

// appendSegment appends the data segment that puts b at the address at.
func appendSegment(out []byte, at uint32, b []byte) []byte {
	out = appendI32Const(append(out, 0), int32(at)) //nolint:gosec // G115: an i32.const holds an address by its bits.
	return appendVector(append(out, opEnd), b)
}
