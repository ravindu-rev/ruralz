// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package wasmlink

import (
	"encoding/binary"
	"fmt"
	"slices"
	"strings"
)

// The exports LinkWASI needs of a module, which a toolchain for WASI 0.2
// gives it: the function through which a component's host allocates, and the
// stack pointer, a global.
const (
	ReallocExport      = "cabi_realloc"
	StackPointerExport = "__stack_pointer"
)

// The modules of the host that a module imports from.
const (
	abiModule  = "ruralz.plugin.v1"
	shimModule = "wasi_snapshot_preview1"
)

// WASIOptions are the Capabilities of a Plugin that the host's WASI shim
// serves.
type WASIOptions struct {
	// Clock, Random and Log tell whether the Plugin holds clock.read,
	// random.read and log.write.
	Clock, Random, Log bool
}

// LinkWASI returns the module of a Plugin from a module that a toolchain built
// for WASI 0.2: a function of its own takes the place of each of WASI's that
// the module imports (docs/architecture/05-wasm-plugin-system.md "Import
// shim"), and the Host Functions stay as they are, so what the module imports
// besides them is what o grants and the module may call. It refuses an import
// of anything else. The module exports its memory and its functions, and none
// of what only a component's host needs; its memory has no maximum but the
// host's.
func LinkWASI(module []byte, o WASIOptions) ([]byte, error) {
	in, err := split(module)
	if err != nil {
		return nil, fmt.Errorf("the module: %w", err)
	}
	// What the functions call decides the imports the module gets, which come
	// before them: a first run over the imports finds it.
	first := newWASILinker(o)
	for _, s := range []struct {
		id    byte
		build func(*reader) ([]byte, error)
	}{{sectionType, first.types}, {sectionImport, first.imports}} {
		if _, _, err := first.section(in, s.id, s.build); err != nil {
			return nil, err
		}
	}
	for _, body := range first.stubs {
		body()
	}
	l := newWASILinker(o)
	l.counts = first.counts
	for _, f := range shimFunctions() {
		if first.calls[f.name] {
			l.added = append(l.added, f)
		}
	}
	return l.build(in, len(module), unbounded, l.globals, l.exports, 0, func(out []byte) []byte { return out })
}

// unbounded takes the maximum from a memory: the limit of the instance is the
// one that holds.
func unbounded(m limits) (limits, error) { return limits{minimum: m.minimum}, nil }

// shimFunctions are the functions of the host's WASI shim that take a
// Capability, in the order a module imports them.
func shimFunctions() []hostFunction {
	return []hostFunction{
		{shimModule, "clock_res_get", signature{i32 + i32, i32}},
		{shimModule, "clock_time_get", signature{i32 + i64 + i32, i32}},
		{shimModule, "fd_write", signature{i32 + i32 + i32 + i32, i32}},
		{shimModule, "random_get", signature{i32 + i32, i32}},
	}
}

// Value types in a signature.
const (
	i32 = string(rune(typeI32))
	i64 = string(rune(typeI64))
)

// wasiLinker is one run of LinkWASI.
type wasiLinker struct {
	linker
	o WASIOptions
	// calls holds the functions of the host's shim that the stubs call, and
	// counts whether one reads the counter.
	calls  map[string]bool
	counts bool
	// realloc is the module's function of ReallocExport, stack the global of
	// StackPointerExport and counter the one that stands for a clock.
	realloc, stack, counter uint32
}

func newWASILinker(o WASIOptions) *wasiLinker {
	l := &wasiLinker{o: o, calls: map[string]bool{}}
	l.what, l.replace = "the module", l.own
	return l
}

// own returns the function that takes the place of an import, or an error for
// one that is neither a Host Function nor known.
func (l *wasiLinker) own(module, name string, t signature) (stub, error) {
	if module == abiModule || module == shimModule {
		return nil, nil
	}
	for _, f := range wasiFunctions() {
		if f.module != module || f.name != name {
			continue
		}
		if f.signature != t {
			return nil, fmt.Errorf("the module imports %s %s with a type that WASI does not give it", module, name)
		}
		return func() []byte {
			b := &body{l: l, parameters: len(f.params)}
			f.body(b)
			return b.encode()
		}, nil
	}
	return nil, fmt.Errorf("the module imports %s %s, which a Plugin cannot have: no Host Function serves it", module, name)
}

// globals keeps the globals and adds the counter when a stub reads it.
func (l *wasiLinker) globals(r *reader) ([]byte, error) {
	out, err := l.linker.globals(r)
	if err != nil || !l.counts {
		return out, err
	}
	l.counter = uint32(len(l.globalsOf)) //nolint:gosec // G115: a count the section held.
	defined, size := binary.Uvarint(out)
	out = append(binary.AppendUvarint(nil, defined+1), out[size:]...)
	return append(appendI64Const(append(out, typeI64, 1), 0), opEnd), nil
}

// exports keeps the memory and the functions, but those of a component's host,
// and finds what the stubs need of them.
func (l *wasiLinker) exports(r *reader) ([]byte, error) {
	realloc, stack := false, false
	out, err := l.keepExports(r, func(name string, kind byte, index uint32) bool {
		switch {
		case kind == kindFunction && name == ReallocExport:
			t, _ := l.typeOf(index)
			realloc, l.realloc = t == signature{i32 + i32 + i32 + i32, i32}, l.index(index)
			return false
		case kind == kindGlobal && name == StackPointerExport && uint64(index) < uint64(len(l.globalsOf)):
			stack, l.stack = l.globalsOf[index].globalType == globalType{valType: typeI32, mutable: true}, index
		}
		return kind == kindFunction || kind == kindMemory
	})
	if err != nil {
		return nil, err
	}
	if !realloc || !stack {
		return nil, fmt.Errorf("the module is not built for a Plugin: it does not export the function %s and the stack pointer as %s", ReallocExport, StackPointerExport)
	}
	return out, nil
}

// wasiFunction is a function of WASI 0.2, and what the one does that takes its
// place.
type wasiFunction struct {
	hostFunction
	body func(*body)
}

// wasiFunctions returns the functions of WASI 0.2.0 that a C library for it
// imports, all but those of its sockets, each with its type in the canonical
// ABI of the component model. A Plugin has no directory, no connection and no
// error, so it has no handle for their functions to take: one that it calls
// all the same traps, as a component that passes an unknown handle does.
func wasiFunctions() []wasiFunction {
	const (
		cli        = "wasi:cli/"
		clocks     = "wasi:clocks/"
		filesystem = "wasi:filesystem/"
		io         = "wasi:io/"
		random     = "wasi:random/"
		version    = "@0.2.0"

		descriptor = "[method]descriptor."
		input      = "[method]input-stream."
		output     = "[method]output-stream."
	)
	var out []wasiFunction
	add := func(module, name, params, results string, body func(*body)) {
		out = append(out, wasiFunction{hostFunction{module + version, name, signature{params, results}}, body})
	}

	// A sandbox has no environment, no arguments, no terminal and no
	// directories.
	add(cli+"environment", "get-environment", i32, "", emptyList)
	add(cli+"environment", "get-arguments", i32, "", emptyList)
	add(cli+"environment", "initial-cwd", i32, "", zeroTag)
	add(cli+"terminal-stdin", "get-terminal-stdin", i32, "", zeroTag)
	add(cli+"terminal-stdout", "get-terminal-stdout", i32, "", zeroTag)
	add(cli+"terminal-stderr", "get-terminal-stderr", i32, "", zeroTag)
	add(cli+"terminal-input", "[resource-drop]terminal-input", i32, "", nothing)
	add(cli+"terminal-output", "[resource-drop]terminal-output", i32, "", nothing)
	add(filesystem+"preopens", "get-directories", i32, "", emptyList)
	add(cli+"exit", "exit", i32, "", trap)

	add(cli+"stdin", "get-stdin", "", i32, constant(stdin))
	add(cli+"stdout", "get-stdout", "", i32, constant(stdout))
	add(cli+"stderr", "get-stderr", "", i32, constant(stderr))
	for _, name := range []string{"read", "blocking-read"} {
		add(io+"streams", input+name, i32+i64+i32, "", closed(2, 4))
	}
	for _, name := range []string{"skip", "blocking-skip"} {
		add(io+"streams", input+name, i32+i64+i32, "", closed(2, 8))
	}
	for _, name := range []string{"splice", "blocking-splice"} {
		add(io+"streams", output+name, i32+i32+i64+i32, "", closed(3, 8))
	}
	add(io+"streams", output+"check-write", i32+i32, "", allowance)
	for _, name := range []string{"write", "blocking-write-and-flush"} {
		add(io+"streams", output+name, i32+i32+i32+i32, "", writeLine)
	}
	for _, name := range []string{"flush", "blocking-flush"} {
		add(io+"streams", output+name, i32+i32, "", success(1))
	}
	// Zero bytes are no text for the guest log.
	for _, name := range []string{"write-zeroes", "blocking-write-zeroes-and-flush"} {
		add(io+"streams", output+name, i32+i64+i32, "", success(2))
	}
	add(io+"streams", "[resource-drop]input-stream", i32, "", nothing)
	add(io+"streams", "[resource-drop]output-stream", i32, "", nothing)

	// Nothing makes a Plugin wait: a call has a deadline, and every stream and
	// every instant is ready.
	add(io+"streams", input+"subscribe", i32, i32, constant(pollable))
	add(io+"streams", output+"subscribe", i32, i32, constant(pollable))
	add(clocks+"monotonic-clock", "subscribe-instant", i64, i32, constant(pollable))
	add(clocks+"monotonic-clock", "subscribe-duration", i64, i32, constant(pollable))
	add(io+"poll", "[method]pollable.ready", i32, i32, constant(1))
	add(io+"poll", "[method]pollable.block", i32, "", nothing)
	add(io+"poll", "poll", i32+i32+i32, "", firstReady)
	add(io+"poll", "[resource-drop]pollable", i32, "", nothing)

	add(clocks+"monotonic-clock", "now", "", i64, monotonicNow)
	add(clocks+"monotonic-clock", "resolution", "", i64, monotonicResolution)
	add(clocks+"wall-clock", "now", i32, "", wallClock("clock_time_get"))
	add(clocks+"wall-clock", "resolution", i32, "", wallClock("clock_res_get"))

	add(random+"random", "get-random-bytes", i64+i32, "", randomBytes)
	add(random+"random", "get-random-u64", "", i64, randomInteger)
	add(random+"insecure", "get-insecure-random-bytes", i64+i32, "", randomBytes)
	add(random+"insecure", "get-insecure-random-u64", "", i64, randomInteger)
	add(random+"insecure-seed", "insecure-seed", i32, "", randomSeed)

	add(io+"error", "[method]error.to-debug-string", i32+i32, "", trap)
	add(io+"error", "[resource-drop]error", i32, "", nothing)
	add(filesystem+"types", "filesystem-error-code", i32+i32, "", trap)
	for _, f := range []struct{ name, params string }{
		{"advise", i32 + i64 + i64 + i32 + i32},
		{"append-via-stream", i32 + i32},
		{"create-directory-at", i32 + i32 + i32 + i32},
		{"get-flags", i32 + i32},
		{"get-type", i32 + i32},
		{"link-at", strings.Repeat(i32, 8)},
		{"metadata-hash", i32 + i32},
		{"metadata-hash-at", strings.Repeat(i32, 5)},
		{"open-at", strings.Repeat(i32, 7)},
		{"read", i32 + i64 + i64 + i32},
		{"read-directory", i32 + i32},
		{"read-via-stream", i32 + i64 + i32},
		{"readlink-at", i32 + i32 + i32 + i32},
		{"remove-directory-at", i32 + i32 + i32 + i32},
		{"rename-at", strings.Repeat(i32, 7)},
		{"set-size", i32 + i64 + i32},
		{"set-times", i32 + i32 + i64 + i32 + i32 + i64 + i32 + i32},
		{"set-times-at", strings.Repeat(i32, 5) + i64 + i32 + i32 + i64 + i32 + i32},
		{"stat", i32 + i32},
		{"stat-at", strings.Repeat(i32, 5)},
		{"symlink-at", strings.Repeat(i32, 6)},
		{"sync", i32 + i32},
		{"sync-data", i32 + i32},
		{"unlink-file-at", i32 + i32 + i32 + i32},
		{"write", i32 + i32 + i32 + i64 + i32},
		{"write-via-stream", i32 + i64 + i32},
	} {
		add(filesystem+"types", descriptor+f.name, f.params, "", trap)
	}
	add(filesystem+"types", descriptor+"is-same-object", i32+i32, i32, trap)
	add(filesystem+"types", "[resource-drop]descriptor", i32, "", nothing)
	add(filesystem+"types", "[method]directory-entry-stream.read-directory-entry", i32+i32, "", trap)
	add(filesystem+"types", "[resource-drop]directory-entry-stream", i32, "", nothing)
	return out
}

// The handles of the resources that a Plugin has: the one of an output stream is
// its file descriptor in the host's shim, and that of a pollable stands for all of
// them. None is 0, which the component model gives no resource and a C library
// takes for none.
const (
	stdout   = 1
	stderr   = 2
	stdin    = 3
	pollable = 4
)

// nothing returns no result.
func nothing(*body) {}

// trap ends the call.
func trap(b *body) { b.op(opUnreachable) }

// constant returns v.
func constant(v int32) func(*body) {
	return func(b *body) { b.i32(v) }
}

// emptyList returns a list of no elements, at the address in the first
// parameter.
func emptyList(b *body) { b.get(0).i64(0).access(opI64Store, 0) }

// zeroTag returns an option that is none, at the address in the first
// parameter.
func zeroTag(b *body) { success(0)(b) }

// success returns a result that is no error, or an option that is none, at the
// address in the parameter at.
func success(at int) func(*body) {
	return func(b *body) { b.get(at).i32(0).access(opI32Store8, 0) }
}

// closed returns the error of a stream at its end, at the address in the
// parameter at; the error lies payload bytes into the result.
func closed(at int, payload uint32) func(*body) {
	return func(b *body) {
		b.get(at).i32(1).access(opI32Store8, 0)
		b.get(at).i32(1).access(opI32Store8, payload)
	}
}

// allowance lets the next write have any length.
func allowance(b *body) {
	success(1)(b)
	b.get(1).i64(1<<31-1).access(opI64Store, 8)
}

// writeLine writes the contents to the guest log as one line, whose own end is
// no part of it: of an error for the standard error stream, whose handle is
// its file descriptor, else of information. Without log.write the contents go
// nowhere.
func writeLine(b *body) {
	const self, contents, length, result = 0, 1, 2, 3
	if b.l.o.Log {
		// The length falls by 1 when the contents end in a newline.
		b.get(length)
		b.op(opIf, blockEmpty)
		b.get(contents).get(length).op(opI32Add).i32(1).op(opI32Sub).access(opI32Load8U, 0).i32('\n').op(opI32Eq)
		b.op(opIf, blockEmpty)
		b.get(length).i32(1).op(opI32Sub).set(length)
		b.op(opEnd, opEnd)
		b.scratch(16).get(contents).access(opI32Store, 0)
		b.scratch(16).get(length).access(opI32Store, 4)
		b.get(self).scratch(16).i32(1).scratch(16).i32(8).op(opI32Add).shim("fd_write").op(opDrop)
	}
	success(result)(b)
}

// firstReady returns a list that holds the first of the pollables, each of
// which is ready.
func firstReady(b *body) {
	const result = 2
	list := b.local()
	b.i32(0).i32(0).i32(4).i32(4).call(b.l.realloc).set(list)
	b.get(list).i32(0).access(opI32Store, 0)
	b.get(result).get(list).access(opI32Store, 0)
	b.get(result).i32(1).access(opI32Store, 4)
}

// The identifiers of the clocks in the host's shim.
const (
	realtime  = 0
	monotonic = 1
)

// step is what a clock that the host does not tell moves on by at each reading, in
// nanoseconds: the garbage collector of a runtime, which times itself, and a loop
// that waits for an instant both get on.
const step = 1_000_000

// monotonicNow returns the monotonic clock of the host, in nanoseconds; without
// clock.read a counter, which tells no time. The host answers no more readings once
// the call has made all the calls of Host Functions that it may: whatever the guest
// then returns fails, so its clock goes on as the counter does, for the guest to
// reach its end. The clock never goes back.
func monotonicNow(b *body) {
	b.l.counts = true
	tick := func() {
		b.op(opGlobalGet).index(b.l.counter).i64(step).op(opI64Add, opGlobalSet).index(b.l.counter)
	}
	if b.l.o.Clock {
		b.i32(monotonic).i64(0).scratch(16).shim("clock_time_get").op(opIf, blockEmpty)
		tick()
		b.op(opElse).scratch(16).access(opI64Load, 0).op(opGlobalGet).index(b.l.counter).op(opI64GtU, opIf, blockEmpty)
		b.scratch(16).access(opI64Load, 0).op(opGlobalSet).index(b.l.counter).op(opEnd, opEnd)
	} else {
		tick()
	}
	b.op(opGlobalGet).index(b.l.counter)
}

// monotonicResolution returns what the clock of monotonicNow moves on by.
func monotonicResolution(b *body) {
	if !b.l.o.Clock {
		b.i64(step)
		return
	}
	b.i32(monotonic).scratch(16).shim("clock_res_get").op(opIf, typeI64).i64(step)
	b.op(opElse).scratch(16).access(opI64Load, 0).op(opEnd)
}

// wallClock returns what function of the host's shim tells of the clock of the
// host, as seconds and nanoseconds at the address in the first parameter. A
// Plugin without clock.read traps: no time is better than a wrong one.
func wallClock(function string) func(*body) {
	return func(b *body) {
		const result, second = 0, 1_000_000_000
		if !b.l.o.Clock {
			b.refuse("the wall clock needs the Capability clock.read")
			return
		}
		b.i32(realtime)
		if function == "clock_time_get" {
			b.i64(0)
		}
		b.get(result).shim(function).check()
		b.get(result).get(result).access(opI64Load, 0).i64(second).op(opI64RemU, opI32WrapI64).access(opI32Store, 8)
		b.get(result).get(result).access(opI64Load, 0).i64(second).op(opI64DivU).access(opI64Store, 0)
	}
}

// noRandom is why random bytes trap without random.read: bytes that are not
// random would make a token that anyone can guess.
const noRandom = "random bytes need the Capability random.read"

// randomBytes returns a list of random bytes, as many as the first parameter
// says, at the address in the second. A Plugin without random.read traps.
func randomBytes(b *body) {
	const length, result = 0, 1
	if !b.l.o.Random {
		b.refuse(noRandom)
		return
	}
	list := b.local()
	b.i32(0).i32(0).i32(1).get(length).op(opI32WrapI64).call(b.l.realloc).set(list)
	b.get(result).get(list).access(opI32Store, 0)
	b.get(result).get(length).op(opI32WrapI64).access(opI32Store, 4)
	b.get(list).get(length).op(opI32WrapI64).shim("random_get").check()
}

// randomInteger returns 8 random bytes. A Plugin without random.read traps.
func randomInteger(b *body) {
	if !b.l.o.Random {
		b.refuse(noRandom)
		return
	}
	b.scratch(16).i32(8).shim("random_get").check()
	b.scratch(16).access(opI64Load, 0)
}

// randomSeed returns the 16 bytes of a seed for hash tables, at the address in
// the first parameter. Without random.read they are alike in every instance, as
// WASI allows for a seed, and no zeros, which some generators refuse.
func randomSeed(b *body) {
	if !b.l.o.Random {
		b.get(0).i64(-0x61c8864680b583eb).access(opI64Store, 0)
		b.get(0).i64(-0x40a7b892e31b1a47).access(opI64Store, 8)
		return
	}
	b.get(0).i32(16).shim("random_get").check()
}

// blockEmpty is the type of a block without a result.
const blockEmpty byte = 0x40

// body is the code of a function that takes the place of an import, which its
// methods append to. Its locals are all of the type i32.
type body struct {
	l                  *wasiLinker
	parameters, locals int
	code               []byte
}

// encode returns the body in the binary format.
func (b *body) encode() []byte {
	out := []byte{0}
	if b.locals > 0 {
		out = append(binary.AppendUvarint([]byte{1}, uint64(b.locals)), typeI32)
	}
	return append(append(out, b.code...), opEnd)
}

// op appends bytes as they are: opcodes and what follows them.
func (b *body) op(ops ...byte) *body {
	b.code = append(b.code, ops...)
	return b
}

// index appends the index of a function, a local or a global.
func (b *body) index(i uint32) *body {
	b.code = binary.AppendUvarint(b.code, uint64(i))
	return b
}

func (b *body) i32(v int32) *body {
	b.code = appendI32Const(b.code, v)
	return b
}

func (b *body) i64(v int64) *body {
	b.code = appendI64Const(b.code, v)
	return b
}

// local adds a local and returns it.
func (b *body) local() int {
	b.locals++
	return b.parameters + b.locals - 1
}

func (b *body) get(local int) *body { return b.op(opLocalGet).index(uint32(local)) } //nolint:gosec // G115: a few locals.
func (b *body) set(local int)       { b.op(opLocalSet).index(uint32(local)) }        //nolint:gosec // G115: a few locals.

// access appends the load or the store op, at the address on the stack and
// offset. It claims no alignment.
func (b *body) access(op byte, offset uint32) *body { return b.op(op, 0).index(offset) }

// call calls the function i of the module.
func (b *body) call(i uint32) *body { return b.op(opCall).index(i) }

// shim calls a function of the host's WASI shim.
func (b *body) shim(name string) *body {
	b.l.calls[name] = true
	stays := len(b.l.moved) - len(b.l.stubs)
	for i, f := range b.l.added {
		if f.name == name {
			return b.call(uint32(stays + i)) //nolint:gosec // G115: a few functions.
		}
	}
	// The first run only finds what the functions call.
	return b.call(0)
}

// check traps when the call before it returned an error: the host gives one where
// the call of the guest has used up its calls of Host Functions, and there is no
// answer to make up in the place of the wall clock or of random bytes.
func (b *body) check() { b.op(opIf, blockEmpty, opUnreachable, opEnd) }

// scratch pushes the address of n bytes that the function may use, a multiple
// of 16: below the stack pointer, where its caller keeps nothing.
func (b *body) scratch(n int32) *body {
	return b.op(opGlobalGet).index(b.l.stack).i32(n).op(opI32Sub)
}

// refuse traps, after a line in the guest log that tells why when the Plugin
// holds log.write.
func (b *body) refuse(why string) {
	if b.l.o.Log {
		// The line's address and length, room for the result, then the line.
		const head = 16
		text := []byte(why)
		padded := slices.Concat(text, make([]byte, (head-len(text)%head)%head))
		size := int32(head + len(padded)) //nolint:gosec // G115: a short line.
		for i := 0; i < len(padded); i += 8 {
			b.scratch(size).i64(int64(binary.LittleEndian.Uint64(padded[i:]))).access(opI64Store, uint32(head+i)) //nolint:gosec // G115: the bits of eight bytes, and a small offset.
		}
		b.scratch(size).scratch(size).i32(head).op(opI32Add).access(opI32Store, 0)
		b.scratch(size).i32(int32(len(text))).access(opI32Store, 4) //nolint:gosec // G115: a short line.
		b.i32(2).scratch(size).i32(1).scratch(size).i32(8).op(opI32Add).shim("fd_write").op(opDrop)
	}
	b.op(opUnreachable)
}
