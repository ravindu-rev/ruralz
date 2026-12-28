// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package wasmlink

import (
	"bytes"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/pluginhost"
	"github.com/ravindu-rev/ruralz/internal/pluginhost/harness"
	ht "github.com/ravindu-rev/ruralz/internal/pluginhost/pluginhosttest"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// denied is the ABI's ERR_DENIED, what a stub returns in these tests.
const denied = -7

// placeAt is where the engines of these tests keep their script's place.
const placeAt = 64

// newEngine returns an engine under construction: a guest of Plugin ABI v1
// that imports imports and has a place for a script.
func newEngine(imports ...string) *ht.Guest {
	g := ht.NewGuest(imports...)
	g.M.Export(ScriptExport, ht.KindGlobal, g.M.Global(ht.I32, false, placeAt))
	return g
}

// options returns the Options of a Plugin that runs phases and may import
// all but denies.
func options(script string, phases []v1alpha1.Phase, denies ...string) Options {
	return Options{
		Script:  []byte(script),
		Exports: pluginhost.Exports(phases),
		Deny:    func(module, name string) bool { return module == ht.ABIModule && slices.Contains(denies, name) },
		Denied:  denied,
	}
}

// onRequestHeaders is the one Phase of most engines.
func onRequestHeaders() []v1alpha1.Phase {
	return []v1alpha1.Phase{v1alpha1.PhaseOnRequestHeaders}
}

// run activates bin, a Plugin in phases granted caps, and returns the result
// of the first of them and the guest's log.
func run(t *testing.T, bin []byte, phases []v1alpha1.Phase, caps ...v1alpha1.Capability) (harness.Result, []string) {
	t.Helper()
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	p, err := harness.Load(t.Context(), harness.Options{
		Binary: bin, Spec: v1alpha1.PluginSpec{ABI: v1alpha1.PluginABIV1, Phases: phases, Capabilities: caps},
		Clock: harness.NewClock(start, clocktest.New(start)),
	})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	defer p.Close()
	ph, _ := phase.Parse(phases[0])
	x := p.NewRequest(harness.Request{})
	r, err := x.Call(t.Context(), ph)
	if err != nil {
		t.Fatal(err)
	}
	x.Finish(t.Context())
	var lines []string
	for _, l := range p.Logs() {
		if l.Text != "" {
			lines = append(lines, l.Text)
		}
	}
	return r, lines
}

// tell returns the instructions that write the character c plus the i32 value
// leaves to the byte i of the scratch buffer.
func tell(i uint32, c byte, value ...[]byte) []byte {
	return ht.Code(ht.Addr(ht.Scratch+i), ht.Code(value...), ht.I32Const(int32(c)), ht.Op(ht.OpI32Add), ht.I32Store8(0))
}

// hostEngine returns an engine whose Phase logs one line: what its Host
// Functions and a function of its own return, called directly and through a
// table, each as the letter that many past "h", then the first and the last
// byte of its script and, past "h" too, the byte after it.
func hostEngine() []byte {
	g := newEngine("clock_now", "log", "random_bytes", "request_header_get")
	name := g.Str("x-none")
	five := g.Func(ht.Sig(nil, ht.I32), nil, ht.I32Const(5))
	g.M.Table(4)
	g.M.Elements(five, g.Fn("random_bytes"), g.Fn("request_header_get"), g.Fn("clock_now"))
	out, size := ht.Addr(ht.Scratch+128), ht.I32Const(8)
	// indirect calls the function at i of the table, which takes params
	// integers.
	indirect := func(i int32, params int, args ...[]byte) []byte {
		t := g.M.Type(ht.Sig(slices.Repeat(ht.Params(ht.I32), params), ht.I32))
		return ht.Code(ht.Code(args...), ht.I32Const(i), ht.CallIndirect(t))
	}
	script, length := ht.Code(ht.I32Const(placeAt), ht.I32Load(0)), ht.Code(ht.I32Const(placeAt), ht.I32Load(4))
	end := ht.Code(script, length, ht.Op(ht.OpI32Add))
	g.Phase("rz_on_request_headers", nil,
		tell(0, 'h', g.Call("clock_now", out)),
		tell(1, 'h', g.Call("random_bytes", out, size)),
		tell(2, 'h', g.Call("request_header_get", name, out, size)),
		tell(3, 'h', ht.Call(five)),
		tell(4, 'h', indirect(3, 1, out)),
		tell(5, 'h', indirect(1, 2, out, size)),
		tell(6, 'h', indirect(2, 4, name, out, size)),
		tell(7, 'h', indirect(0, 0)),
		tell(8, 0, script, ht.I32Load8U(0)),
		tell(9, 0, end, ht.I32Const(-1), ht.Op(ht.OpI32Add), ht.I32Load8U(0)),
		tell(10, 'h', end, ht.I32Load8U(0)),
		g.Call("log", ht.I32Const(1), ht.Addr(ht.Scratch), ht.I32Const(11)),
		ht.Op(ht.OpDrop), ht.I32Const(0))
	return g.Encode()
}

// TestLink: a linked module runs as its engine does, whichever Host Functions
// a stub takes the place of: every call, direct or through a table, reaches
// the function it named, a denied one returns the denied error, and the
// engine finds its script with a NUL after it. The module imports what it may
// and no more.
func TestLink(t *testing.T) {
	const (
		clock, random = v1alpha1.CapabilityClockRead, v1alpha1.CapabilityRandomRead
		headers, logs = v1alpha1.CapabilityRequestHeadersRead, v1alpha1.CapabilityLogWrite
	)
	cases := []struct {
		name   string
		denies []string
		// caps are the Capabilities the module's imports still request, in
		// Capability order.
		caps []v1alpha1.Capability
		// want has "h" for the clock's 0, "p" for the 8 random bytes, "g" for
		// the absent header, "m" for the engine's own function and "a" for
		// the denied error.
		want string
	}{
		{"none", nil, []v1alpha1.Capability{headers, logs, clock, random}, "hpgmhpgm<>h"},
		{"the first", []string{"clock_now"}, []v1alpha1.Capability{headers, logs, random}, "apgmapgm<>h"},
		{"the last", []string{"request_header_get"}, []v1alpha1.Capability{logs, clock, random}, "hpamhpam<>h"},
		{"two", []string{"clock_now", "random_bytes"}, []v1alpha1.Capability{headers, logs}, "aagmaagm<>h"},
		{"all but log", []string{"clock_now", "random_bytes", "request_header_get"}, []v1alpha1.Capability{logs}, "aaamaaam<>h"},
	}
	for _, c := range cases {
		t.Run(c.name+" denied", func(t *testing.T) {
			bin, err := Link(hostEngine(), options("<script>", onRequestHeaders(), c.denies...))
			if err != nil {
				t.Fatal(err)
			}
			r, lines := run(t, bin, onRequestHeaders(), c.caps...)
			if r.Outcome != filter.Continue || !slices.Equal(lines, []string{c.want}) {
				t.Errorf("outcome %v (%s), log %q, want Continue and %q", r.Outcome, r.Code, lines, c.want)
			}
			if info, err := pluginhost.Inspect(bin); err != nil || !slices.Equal(info.Capabilities, c.caps) {
				t.Errorf("the imports request %v (%v), want %v", info.Capabilities, err, c.caps)
			}
		})
	}
	t.Run("every import denied", func(t *testing.T) {
		g := newEngine("clock_now", "random_bytes")
		g.Phase("rz_on_request_headers", nil,
			ht.Check(g.Call("clock_now", ht.Addr(ht.Scratch)), denied),
			ht.Check(g.Call("random_bytes", ht.Addr(ht.Scratch), ht.I32Const(1)), denied), ht.I32Const(0))
		bin, err := Link(g.Encode(), options("x", onRequestHeaders(), "clock_now", "random_bytes"))
		if err != nil {
			t.Fatal(err)
		}
		if r, _ := run(t, bin, onRequestHeaders()); r.Outcome != filter.Continue {
			t.Errorf("outcome %v (%s), want Continue", r.Outcome, r.Code)
		}
	})
}

// TestLinkExports: the module exports its memory and the functions of the
// Plugin, and neither the Phases the script does not serve nor what only the
// engine's build needs.
func TestLinkExports(t *testing.T) {
	g := newEngine("log")
	for _, name := range []string{"rz_on_request_headers", "rz_on_response", "rz_on_log"} {
		g.Phase(name, nil, ht.I32Const(0))
	}
	g.M.Export("__heap_base", ht.KindGlobal, g.M.Global(ht.I32, false, 4096))
	g.M.ExportFunc("helper", g.Func(ht.Sig(nil), nil))
	bin, err := Link(g.Encode(), options("x", []v1alpha1.Phase{v1alpha1.PhaseOnRequestHeaders, v1alpha1.PhaseOnLog}, "log"))
	if err != nil {
		t.Fatal(err)
	}
	info, err := pluginhost.Inspect(bin)
	if err != nil {
		t.Fatal(err)
	}
	if want := []v1alpha1.Phase{v1alpha1.PhaseOnRequestHeaders, v1alpha1.PhaseOnLog}; !slices.Equal(info.Phases, want) {
		t.Errorf("Phases %v, want %v", info.Phases, want)
	}
	sections, err := split(bin)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{ScriptExport, "__heap_base", "helper", "rz_on_response"} {
		if bytes.Contains(sections[sectionExport], []byte(name)) {
			t.Errorf("the module exports %s", name)
		}
	}
	if !bytes.Contains(sections[sectionExport], []byte("memory")) {
		t.Error("the module does not export its memory")
	}
}

// TestLinkScript: a script of any size lies above the engine's own memory,
// followed by a NUL byte, and what the engine holds there is untouched.
func TestLinkScript(t *testing.T) {
	for _, size := range []int{0, 1, pageSize - 1, pageSize, pageSize + 1, 3 * pageSize} {
		t.Run(fmt.Sprintf("%d bytes", size), func(t *testing.T) {
			g := newEngine()
			script := bytes.Repeat([]byte("s"), size)
			// The guest compares its place, then sums the script and the
			// byte after it.
			g.Phase("rz_on_request_headers", []ht.Locals{{N: 2, Type: ht.I32}},
				ht.Check(ht.Code(ht.I32Const(placeAt), ht.I32Load(0)), 2*pageSize),
				ht.Check(ht.Code(ht.I32Const(placeAt), ht.I32Load(4)), int32(size)), //nolint:gosec // G115: a small constant.
				ht.Check(ht.MemorySize(), int32(3+size/pageSize)),                   //nolint:gosec // G115: a small constant.
				ht.Loop(ht.BlockEmpty),
				ht.LocalGet(0), ht.LocalGet(1), ht.I32Load8U(2*pageSize), ht.Op(ht.OpI32Add), ht.LocalSet(0),
				ht.LocalGet(1), ht.I32Const(1), ht.Op(ht.OpI32Add), ht.LocalTee(1),
				ht.I32Const(int32(size)), ht.Op(ht.OpI32LeS), ht.BrIf(0), //nolint:gosec // G115: a small constant.
				ht.End(),
				ht.Check(ht.LocalGet(0), int32(size)*'s'), //nolint:gosec // G115: a small constant.
				ht.I32Const(0))
			bin, err := Link(g.Encode(), Options{Script: script, Exports: pluginhost.Exports(onRequestHeaders())})
			if err != nil {
				t.Fatal(err)
			}
			if r, _ := run(t, bin, onRequestHeaders()); r.Outcome != filter.Continue {
				t.Errorf("outcome %v (%s), want Continue", r.Outcome, r.Code)
			}
		})
	}
}

// TestLinkIsReproducible: the same engine and Options give the same bytes,
// and Link changes neither.
func TestLinkIsReproducible(t *testing.T) {
	engine := hostEngine()
	before := bytes.Clone(engine)
	o := options("<script>", onRequestHeaders(), "log")
	first, err := Link(engine, o)
	if err != nil {
		t.Fatal(err)
	}
	second, err := Link(engine, o)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(first, second) {
		t.Error("two links of one engine differ")
	}
	if !bytes.Equal(engine, before) || string(o.Script) != "<script>" {
		t.Error("Link changed its input")
	}
}

// TestLinkDropsCustomSections: a custom section, which may name functions by
// index, does not reach the module.
func TestLinkDropsCustomSections(t *testing.T) {
	g := newEngine()
	g.Phase("rz_on_request_headers", nil, ht.I32Const(0))
	g.M.Custom("name", []byte("stale-names"))
	engine := g.Encode()
	bin, err := Link(engine, options("x", onRequestHeaders()))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(engine, []byte("stale-names")) || bytes.Contains(bin, []byte("stale-names")) {
		t.Error("the custom section is missing from the engine or left in the module")
	}
}

// TestLinkStart: a start function the engine defines keeps its index, and one
// it imports gets the index the import has in the module.
func TestLinkStart(t *testing.T) {
	for _, c := range []struct {
		name  string
		start func(*ht.Guest) uint32
		// moved is by how much the function's index changes: log, the first
		// import, goes behind the two others.
		moved int
	}{
		{"defined", func(g *ht.Guest) uint32 { return g.Func(ht.Sig(nil), nil) }, 0},
		{"imported", func(g *ht.Guest) uint32 { return g.Fn("clock_now") }, -1},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := newEngine("log", "clock_now", "random_bytes")
			f := c.start(g)
			g.M.Start(f)
			g.Phase("rz_on_request_headers", nil, ht.I32Const(0))
			bin, err := Link(g.Encode(), options("x", onRequestHeaders(), "log"))
			if err != nil {
				t.Fatal(err)
			}
			sections, err := split(bin)
			if err != nil {
				t.Fatal(err)
			}
			got, want := sections[sectionStart], ht.U32(uint32(int(f)+c.moved)) //nolint:gosec // G115: a small index.
			if !bytes.Equal(got, want) {
				t.Errorf("start section % x, want % x", got, want)
			}
		})
	}
}

// TestLinkRefuses: what is no engine, and a Plugin its engine cannot serve,
// fail with a message that tells why.
func TestLinkRefuses(t *testing.T) {
	// engine returns the engine change made.
	engine := func(change func(*ht.Guest)) []byte {
		g := newEngine("log", "clock_now")
		change(g)
		g.Phase("rz_on_request_headers", nil, ht.I32Const(0))
		return g.Encode()
	}
	same := func(*ht.Guest) {}
	raw := func(id byte, payload ...byte) func(*ht.Guest) {
		return func(g *ht.Guest) { g.M.RawSection(id, payload) }
	}
	o := options("script", onRequestHeaders())
	void := ht.NewGuest()
	void.M.ImportFunc(ht.ABIModule, "log", ht.Sig(nil))
	void.M.Export(ScriptExport, ht.KindGlobal, void.M.Global(ht.I32, false, placeAt))
	void.Phase("rz_on_request_headers", nil, ht.I32Const(0))
	memory := ht.NewGuest()
	memory.M.ImportMemory("env", "memory", 1)
	memory.Phase("rz_on_request_headers", nil, ht.I32Const(0))
	cases := []struct {
		name   string
		engine []byte
		o      Options
		want   string
	}{
		{"nothing", nil, o, "the engine: not a WebAssembly 2.0 module: no header"},
		{"another file", []byte("#!/usr/bin/env node\n"), o, "no header"},
		{"a component", []byte("\x00asm\x0d\x00\x01\x00"), o, "no header"},
		{"a section cut short", engine(same)[:len(engine(same))-1], o, "cut short"},
		{"a section twice", engine(func(g *ht.Guest) {
			g.M.AppendSection(ht.SectionData, []byte{0})
			g.M.AppendSection(ht.SectionData, []byte{0})
		}), o, "section 11 is unknown or out of order"},
		{"an unknown section", append(engine(same), ht.Section(13, []byte{0})...), o, "section 13 is unknown or out of order"},
		{"trailing bytes", engine(raw(ht.SectionMemory, 1, 0, 2, 9)), o, "section 5: not a WebAssembly 2.0 module: trailing bytes"},
		{"a module that is no engine", continueGuest(), o, "the module is no engine: it exports no address of a script's place as rz_script"},
		{"a script's place that changes", place(func(g *ht.Guest) uint32 { return g.M.Global(ht.I32, true, placeAt) }), o, "the module is no engine"},
		{"a script's place of 64 bits", place(func(g *ht.Guest) uint32 { return g.M.Global(ht.I64, false, placeAt) }), o, "the module is no engine"},
		{"a script's place past the memory", place(func(g *ht.Guest) uint32 { return g.M.Global(ht.I32, false, 2*pageSize-placeSize+1) }), o, "the module is no engine"},
		{"a script's place at a negative address", place(func(g *ht.Guest) uint32 { return g.M.Global(ht.I32, false, -8) }), o, "the module is no engine"},
		{"a global that is not there", place(func(*ht.Guest) uint32 { return 99 }), o, "the module is no engine"},
		{"a Phase the engine lacks", engine(same), options("x", []v1alpha1.Phase{v1alpha1.PhaseOnChunk}), "the engine exports no function rz_on_chunk"},
		{"an import that cannot tell an error", void.Encode(), options("x", onRequestHeaders(), "log"), "the engine imports ruralz.plugin.v1.log, which returns no i32 and so no error of the ABI"},
		{"an imported memory", memory.Encode(), o, "the engine imports its memory, env.memory"},
		{"no memory", engine(raw(ht.SectionMemory, 0)), o, "the engine has 0 memories, want 1"},
		{"two memories", engine(raw(ht.SectionMemory, 2, 0, 1, 0, 1)), o, "the engine has 2 memories, want 1"},
		{"a shared memory", engine(raw(ht.SectionMemory, 1, 3, 1, 1)), o, "a memory or table of flags 0x03"},
		{"a memory of 64 bits", engine(raw(ht.SectionMemory, 1, 4, 1)), o, "a memory or table of flags 0x04"},
		{"a script past the memory's maximum", engine(func(g *ht.Guest) { g.M.Memory(2, 3, true) }), Options{Script: make([]byte, pageSize), Exports: o.Exports}, "a script of 65536 bytes does not fit the engine's memory, 2 pages of at most 3"},
		{"a script past every memory", engine(func(g *ht.Guest) { g.M.Memory(maxPages, 0, false) }), o, "a script of 6 bytes does not fit the engine's memory, 65536 pages of at most 65536"},
		{"an instruction of a later version", engine(func(g *ht.Guest) { g.Func(ht.Sig(nil), nil, []byte{0x12, 0}) }), o, "opcode 0x12"},
		{"a function without an end", engine(raw(ht.SectionCode, append([]byte{5}, bytes.Repeat([]byte{2, 0, 1}, 5)...)...)), o, "a function without an end"},
		{"bodies without functions", engine(raw(ht.SectionFunction, 0)), o, "0 functions and 5 bodies"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			bin, err := Link(c.engine, c.o)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("Link: %v, want an error with %q", err, c.want)
			}
			if bin != nil {
				t.Error("Link returned a module with its error")
			}
		})
	}
}

// continueGuest returns a module that is no engine.
func continueGuest() []byte {
	g := ht.NewGuest()
	g.Phase("rz_on_request_headers", nil, ht.I32Const(0))
	return g.Encode()
}

// place returns an engine whose script's place is the global global returns.
func place(global func(*ht.Guest) uint32) []byte {
	g := ht.NewGuest()
	g.M.Export(ScriptExport, ht.KindGlobal, global(g))
	g.Phase("rz_on_request_headers", nil, ht.I32Const(0))
	return g.Encode()
}

// FuzzLink: Link never panics, whatever engine and script it gets. A module
// it returns has the engine's imports but the denied ones and exports only
// what it was asked for, and the host's reader, which shares no code with
// Link's, accepts it whenever it accepts the engine.
func FuzzLink(f *testing.F) {
	f.Add(hostEngine(), []byte("<script>"), uint8(0))
	f.Add(hostEngine(), []byte("<script>"), uint8(5))
	f.Add(hostEngine()[:200], []byte{}, uint8(1))
	f.Add(everyInstruction(), []byte("x"), uint8(3))
	f.Fuzz(func(t *testing.T, engine, script []byte, mask uint8) {
		names := []string{"clock_now", "log", "random_bytes", "request_header_get"}
		var denies []string
		for i, name := range names {
			if mask&(1<<i) != 0 {
				denies = append(denies, name)
			}
		}
		o := options(string(script), onRequestHeaders(), denies...)
		bin, err := Link(engine, o)
		if err != nil {
			return
		}
		again, err := Link(engine, o)
		if err != nil || !bytes.Equal(bin, again) {
			t.Fatalf("a second Link differs: %v", err)
		}
		sections, err := split(bin)
		if err != nil {
			t.Fatalf("the module is malformed: %v", err)
		}
		for _, name := range denies {
			if bytes.Contains(sections[sectionImport], append(ht.Name(ht.ABIModule), ht.Name(name)...)) {
				t.Errorf("the module imports %s", name)
			}
		}
		if bytes.Contains(sections[sectionExport], append(ht.Name(ScriptExport), kindGlobal)) {
			t.Error("the module exports its script's place")
		}
		if hostReads(engine) && !hostReads(bin) {
			t.Error("the host reads the engine and not the module")
		}
	})
}

// hostReads reports whether the host's structure check can read bin.
func hostReads(bin []byte) bool {
	_, err := pluginhost.Inspect(bin)
	code, _ := errcode.CodeOf(err)
	return code != pluginhost.CodeCompile
}
