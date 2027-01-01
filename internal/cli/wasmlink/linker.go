// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package wasmlink

import (
	"encoding/binary"
	"errors"
	"fmt"
)

// signature is the type of a function: the value types of its parameters and
// of its results.
type signature struct {
	params, results string
}

// append appends the encoding of t to out.
func (t signature) append(out []byte) []byte {
	return appendVector(appendVector(append(out, formFunction), []byte(t.params)), []byte(t.results))
}

// stub returns the body of a function that takes the place of an import, once
// every section before the code is read.
type stub func() []byte

// hostFunction is a function that the module imports.
type hostFunction struct {
	module, name string
	signature
}

// global is what the linker knows of a global of the input.
type global struct {
	globalType
	// address is the value of a constant i32, and -1 for any other global.
	address int64
}

// linker is one run over a module, whose methods each rebuild one section, in
// the order the sections have in a module: it puts functions of the module's
// own in the place of imports, which changes the index of every function.
type linker struct {
	// what names the input in an error.
	what string
	// replace returns the function that takes the place of an import, or nil
	// for one that stays.
	replace func(module, name string, t signature) (stub, error)
	// added are the functions the module imports besides those of the input
	// that stay.
	added []hostFunction

	// typesOf holds the types of the input.
	typesOf []signature
	// moved holds the index in the module of each function the input imports:
	// first those that stay, then, behind those added, the ones that a stub
	// takes the place of. So every function the input defines moves up by as
	// many as are added.
	moved []uint32
	// stubs holds the stubs and stubTypes the type of each.
	stubs     []stub
	stubTypes []uint32
	// functionTypes holds the type of each function of the input, by its index
	// there: first the imports.
	functionTypes []uint32
	// defined is the number of functions the input defines.
	defined int
	// globalsOf holds the globals of the input, first the imports.
	globalsOf []global
}

// build returns the module of the sections in, about size bytes. memory
// changes the limits of the one memory, globals and exports rebuild their
// sections, and data appends extra data segments behind those of the input.
func (l *linker) build(
	in map[byte][]byte, size int, memory func(limits) (limits, error), globals, exports func(*reader) ([]byte, error), extra int, data func([]byte) []byte,
) ([]byte, error) {
	out := make([]byte, 0, size+1024)
	out = append(out, header...)
	for _, s := range []struct {
		id    byte
		build func(*reader) ([]byte, error)
	}{
		{sectionType, l.types},
		{sectionImport, l.imports},
		{sectionFunction, l.functions},
		{sectionTable, l.tables},
		{sectionMemory, func(r *reader) ([]byte, error) { return l.memories(r, memory) }},
		{sectionGlobal, globals},
		{sectionExport, exports},
		{sectionStart, l.start},
		{sectionElement, l.elements},
		{sectionDataCount, func(r *reader) ([]byte, error) { return l.dataCount(r, extra) }},
		{sectionCode, l.code},
		{sectionData, func(r *reader) ([]byte, error) { return l.datas(r, extra, data) }},
	} {
		b, present, err := l.section(in, s.id, s.build)
		if err != nil {
			return nil, err
		}
		if !present && (len(b) == 0 || len(b) == 1 && b[0] == 0) {
			// Still no element.
			continue
		}
		out = append(out, s.id)
		out = binary.AppendUvarint(out, uint64(len(b)))
		out = append(out, b...)
	}
	return out, nil
}

// section rebuilds the section id, and reports whether the input has it.
func (l *linker) section(in map[byte][]byte, id byte, build func(*reader) ([]byte, error)) (b []byte, present bool, err error) {
	payload, present := in[id]
	if !present {
		if id == sectionStart || id == sectionDataCount {
			return nil, false, nil
		}
		// Every other section holds a vector, an absent one no element.
		payload = []byte{0}
	}
	r := &reader{b: payload}
	b, err = build(r)
	if err == nil && !r.eof() {
		err = malformed("trailing bytes")
	}
	if errors.Is(err, errMalformed) {
		err = fmt.Errorf("%s: section %d: %w", l.what, id, err)
	}
	return b, present, err
}

// types keeps the types, and adds those of the imports it adds.
func (l *linker) types(r *reader) ([]byte, error) {
	n, err := r.count(3)
	if err != nil {
		return nil, err
	}
	at := r.off
	l.typesOf = make([]signature, n)
	for i := range l.typesOf {
		form, err := r.byte()
		if err != nil {
			return nil, err
		}
		if form != formFunction {
			return nil, malformed("type %d is no function type", i)
		}
		params, err := r.valTypes()
		if err != nil {
			return nil, err
		}
		results, err := r.valTypes()
		if err != nil {
			return nil, err
		}
		l.typesOf[i] = signature{string(params), string(results)}
	}
	out := binary.AppendUvarint(nil, uint64(n)+uint64(len(l.added))) //nolint:gosec // G115: two counts.
	out = append(out, r.b[at:r.off]...)
	for _, f := range l.added {
		out = f.append(out)
	}
	return out, nil
}

// imports keeps the imports that no stub takes the place of, and adds others.
func (l *linker) imports(r *reader) ([]byte, error) {
	n, err := r.count(4)
	if err != nil {
		return nil, err
	}
	var kept []byte
	count := uint64(len(l.added))
	// replaced holds, for each function import, whether a stub takes its
	// place.
	var replaced []bool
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
		stays := true
		switch kind {
		case kindFunction:
			stays, err = l.importedFunction(r, module, name)
			replaced = append(replaced, !stays)
		case kindTable:
			err = r.table()
		case kindMemory:
			err = fmt.Errorf("%s imports its memory, %s.%s", l.what, module, name)
		case kindGlobal:
			var t globalType
			t, err = r.global()
			l.globalsOf = append(l.globalsOf, global{globalType: t, address: -1})
		default:
			err = malformed("import kind 0x%02x", kind)
		}
		if err != nil {
			return nil, err
		}
		if stays {
			kept = append(kept, r.b[at:r.off]...)
			count++
		}
	}
	for i, f := range l.added {
		kept = appendVector(appendVector(kept, []byte(f.module)), []byte(f.name))
		kept = binary.AppendUvarint(append(kept, kindFunction), uint64(len(l.typesOf)+i))
	}
	l.moved = make([]uint32, len(replaced))
	next := uint32(0)
	for _, stubs := range []bool{false, true} {
		for i, is := range replaced {
			if is == stubs {
				l.moved[i] = next
				next++
			}
		}
		if !stubs {
			next += uint32(len(l.added)) //nolint:gosec // G115: a few functions.
		}
	}
	return append(binary.AppendUvarint(nil, count), kept...), nil
}

// importedFunction reads the type of the import of a function, and reports
// whether the import stays.
func (l *linker) importedFunction(r *reader, module, name string) (bool, error) {
	t, err := r.u32()
	if err != nil {
		return false, err
	}
	if uint64(t) >= uint64(len(l.typesOf)) {
		return false, malformed("an import of type %d, which is not there", t)
	}
	l.functionTypes = append(l.functionTypes, t)
	s, err := l.replace(module, name, l.typesOf[t])
	if err != nil || s == nil {
		return true, err
	}
	l.stubs, l.stubTypes = append(l.stubs, s), append(l.stubTypes, t)
	return false, nil
}

// index returns the index in the module of the function i of the input.
func (l *linker) index(i uint32) uint32 {
	if uint64(i) < uint64(len(l.moved)) {
		return l.moved[i]
	}
	return i + uint32(len(l.added)) //nolint:gosec // G115: a few functions; an index that wraps named no function before.
}

// functions puts the types of the stubs before those of the functions the
// input defines.
func (l *linker) functions(r *reader) ([]byte, error) {
	n, err := r.count(1)
	if err != nil {
		return nil, err
	}
	l.defined = n
	out := binary.AppendUvarint(nil, uint64(n)+uint64(len(l.stubs))) //nolint:gosec // G115: two counts.
	for _, t := range l.stubTypes {
		out = binary.AppendUvarint(out, uint64(t))
	}
	for range n {
		t, err := r.u32()
		if err != nil {
			return nil, err
		}
		l.functionTypes = append(l.functionTypes, t)
		out = binary.AppendUvarint(out, uint64(t))
	}
	return out, nil
}

// typeOf returns the type of the function i of the input, and whether there is
// such a function.
func (l *linker) typeOf(i uint32) (signature, bool) {
	if uint64(i) >= uint64(len(l.functionTypes)) || uint64(l.functionTypes[i]) >= uint64(len(l.typesOf)) {
		return signature{}, false
	}
	return l.typesOf[l.functionTypes[i]], true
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

// memories keeps the one memory, with the limits that change gives it.
func (l *linker) memories(r *reader, change func(limits) (limits, error)) ([]byte, error) {
	n, err := r.count(2)
	if err != nil {
		return nil, err
	}
	if n != 1 {
		return nil, fmt.Errorf("%s has %d memories, want 1", l.what, n)
	}
	m, err := r.limits()
	if err != nil {
		return nil, err
	}
	if m, err = change(m); err != nil {
		return nil, err
	}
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
		t, err := r.global()
		if err != nil {
			return nil, err
		}
		out = append(out, r.b[at:r.off]...)
		g := global{globalType: t, address: -1}
		if t.valType == typeI32 && !t.mutable {
			g.address = r.address()
		}
		l.globalsOf = append(l.globalsOf, g)
		if out, err = l.expression(out, r); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// keepExports keeps the exports that keep reports true for, which gets the
// index an export has in the input.
func (l *linker) keepExports(r *reader, keep func(name string, kind byte, index uint32) bool) ([]byte, error) {
	n, err := r.count(3)
	if err != nil {
		return nil, err
	}
	var kept []byte
	var count uint64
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
		if !keep(name, kind, index) {
			continue
		}
		if kind == kindFunction {
			index = l.index(index)
		}
		kept = append(kept, head...)
		kept = binary.AppendUvarint(kept, uint64(index))
		count++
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

// dataCount counts the data segments of the input and extra ones.
func (l *linker) dataCount(r *reader, extra int) ([]byte, error) {
	n, err := r.u32()
	if err != nil {
		return nil, err
	}
	return binary.AppendUvarint(nil, uint64(n)+uint64(extra)), nil //nolint:gosec // G115: a count.
}

// code puts the bodies of the stubs before those of the functions the input
// defines.
func (l *linker) code(r *reader) ([]byte, error) {
	n, err := r.count(3)
	if err != nil {
		return nil, err
	}
	if n != l.defined {
		return nil, malformed("%d functions and %d bodies", l.defined, n)
	}
	out := make([]byte, 0, len(r.b)+1024)
	out = binary.AppendUvarint(out, uint64(n)+uint64(len(l.stubs))) //nolint:gosec // G115: two counts.
	for _, body := range l.stubs {
		out = appendVector(out, body())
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

// datas keeps the data segments, behind which add appends extra ones.
func (l *linker) datas(r *reader, extra int, add func([]byte) []byte) ([]byte, error) {
	n, err := r.count(2)
	if err != nil {
		return nil, err
	}
	out := make([]byte, 0, len(r.b)+1024)
	out = binary.AppendUvarint(out, uint64(n)+uint64(extra)) //nolint:gosec // G115: two counts.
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
	return add(out), nil
}
