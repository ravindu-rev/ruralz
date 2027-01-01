// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package wasmlink makes the module of a Plugin from what the toolchain of a
// PDK built, for the two whose output no Node runs as it is
// (docs/architecture/05-wasm-plugin-system.md "Import shim").
//
// Link takes the prebuilt engine of an engine-based PDK and the Plugin's
// script. An engine is a WebAssembly module that imports every Host Function,
// exports every Phase and runs the script it finds through the global it
// exports as rz_script. Link gives it the script, and leaves of its imports
// and exports what the Plugin has: a function of the module that returns the
// ABI's denied error takes the place of each import the Plugin may not have,
// so the module asks its host for nothing else.
//
// LinkWASI takes a module built for WASI 0.2, whose functions no Node has. A
// function of the module takes the place of each: it asks the WASI shim of the
// host for what the Plugin holds the Capability of, and answers itself for the
// rest.
//
// Both read modules they did not make: they check the structure they depend on
// and refuse what is not WebAssembly 2.0. Whether the module is valid is for
// the compile to tell, as with the output of any other toolchain. The same
// input gives the same bytes.
package wasmlink

import (
	"encoding/binary"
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
	l := engineLinker{o: o}
	l.what, l.replace = "the engine", l.deny
	return l.build(in, len(engine)+len(o.Script), l.memory, l.globals, l.exports, segments, l.data)
}

// engineLinker is one run of Link.
type engineLinker struct {
	linker
	o Options
	// scriptAt is where the script starts, the end of the engine's memory.
	scriptAt int64
	// place is where the engine finds the script's address and length.
	place uint32
}

// deny puts a function that returns the denied error in the place of an import
// the Plugin may not have.
func (l *engineLinker) deny(module, name string, t signature) (stub, error) {
	if l.o.Deny == nil || !l.o.Deny(module, name) {
		return nil, nil
	}
	if t.results != string(typeI32) {
		return nil, fmt.Errorf("the engine imports %s.%s, which returns no i32 and so no error of the ABI", module, name)
	}
	return func() []byte { return append(appendI32Const([]byte{0}, l.o.Denied), opEnd) }, nil
}

// memory adds the pages that hold the script, above those the engine starts
// with: the memory it takes from the host later follows them.
func (l *engineLinker) memory(m limits) (limits, error) {
	l.scriptAt = int64(m.minimum) * pageSize
	// New memory is zero, as the byte after the script has to be.
	pages := uint64(len(l.o.Script)/pageSize) + 1
	most := uint64(maxPages)
	if m.hasMaximum {
		most = min(most, uint64(m.maximum))
	}
	if uint64(m.minimum)+pages > most {
		return m, fmt.Errorf("a script of %d bytes does not fit the engine's memory, %d pages of at most %d", len(l.o.Script), m.minimum, most)
	}
	m.minimum += uint32(pages) //nolint:gosec // G115: checked against maxPages.
	return m, nil
}

// exports keeps the memory and the functions the Plugin has, and finds the
// script's place. Any other export is of a Phase the script does not serve or
// of the engine's own toolchain.
func (l *engineLinker) exports(r *reader) ([]byte, error) {
	place := int64(-1)
	var functions []string
	out, err := l.keepExports(r, func(name string, kind byte, index uint32) bool {
		switch {
		case kind == kindFunction && slices.Contains(l.o.Exports, name):
			functions = append(functions, name)
			return true
		case kind == kindGlobal && name == ScriptExport && uint64(index) < uint64(len(l.globalsOf)):
			place = l.globalsOf[index].address
		}
		return kind == kindMemory
	})
	if err != nil {
		return nil, err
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
	return out, nil
}

// segments is the number of data segments data adds.
const segments = 2

// data adds the script and its place, after the engine's segments, so that
// none of them overwrites either.
func (l *engineLinker) data(out []byte) []byte {
	at := uint32(l.scriptAt) //nolint:gosec // G115: the page above it is within maxPages.
	out = appendSegment(out, at, l.o.Script)
	place := binary.LittleEndian.AppendUint32(nil, at)
	place = binary.LittleEndian.AppendUint32(place, uint32(len(l.o.Script))) //nolint:gosec // G115: its pages are within maxPages.
	return appendSegment(out, l.place, place)
}

// appendSegment appends the data segment that puts b at the address at.
func appendSegment(out []byte, at uint32, b []byte) []byte {
	out = appendI32Const(append(out, 0), int32(at)) //nolint:gosec // G115: an i32.const holds an address by its bits.
	return appendVector(append(out, opEnd), b)
}
