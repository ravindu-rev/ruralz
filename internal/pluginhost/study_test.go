// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package pluginhost

// The wazero study (docs/architecture/05-wasm-plugin-system.md "wazero
// study"): the behavior of the pinned wazero version that the runtime
// rules rest on, measured as tests so a version bump re-runs it. The
// compiled-code measurements read the process's executable mappings and
// run on Linux (study_linux_test.go); the rest run everywhere.

import (
	"context"
	"errors"
	"runtime"
	"runtime/metrics"
	"testing"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/experimental"
	"github.com/tetratelabs/wazero/sys"

	ht "github.com/ravindu-rev/ruralz/internal/pluginhost/pluginhosttest"
)

// studyConfig is the runtime configuration ruralzd runs (ADR-0004):
// compiler mode, the shared in-memory cache, the wasm32 page maximum, and
// interruption on context done.
func studyConfig(cache wazero.CompilationCache) wazero.RuntimeConfig {
	return wazero.NewRuntimeConfigCompiler().
		WithCompilationCache(cache).
		WithMemoryLimitPages(wasmMaxPages).
		WithCloseOnContextDone(true).
		WithDebugInfoEnabled(false)
}

// manyFunctions returns a module of n functions, each returning its index
// plus a constant, so no two modules of different n share bytes.
func manyFunctions(n int, salt int32) []byte {
	var m ht.Module
	sig := ht.Sig(nil, ht.I32)
	for i := range n {
		f := m.Func(sig, nil, ht.I32Const(int32(i)+salt), ht.I32Const(salt), ht.Op(ht.OpI32Add))
		if i == 0 {
			m.ExportFunc("f0", f)
		}
	}
	return m.Encode()
}

// TestStudyCompileChecksContextPerFunctionWithTwoWorkers: with two or more
// compilation workers, wazero checks the compile context before it takes
// each function and returns the context's error, so a deadline cancels a
// compile between functions; with one worker it never checks and the
// compile runs to its end.
func TestStudyCompileChecksContextPerFunctionWithTwoWorkers(t *testing.T) {
	bin := manyFunctions(64, 7)
	cases := []struct {
		name    string
		workers int
		wantErr bool
	}{
		{name: "one worker compiles a canceled compile to its end", workers: 1},
		{name: "two workers stop a canceled compile", workers: 2, wantErr: true},
		{name: "four workers stop a canceled compile", workers: 4, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cache := wazero.NewCompilationCache()
			defer func() { _ = cache.Close(context.Background()) }()
			rt := wazero.NewRuntimeWithConfig(t.Context(), studyConfig(cache))
			defer func() { _ = rt.Close(context.Background()) }()
			ctx, cancel := context.WithCancel(experimental.WithCompilationWorkers(t.Context(), tc.workers))
			cancel()
			cm, err := rt.CompileModule(ctx, bin)
			if tc.wantErr {
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("CompileModule(canceled, %d workers) = %v, want context.Canceled", tc.workers, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("CompileModule(canceled, %d workers) = %v, want a compiled module", tc.workers, err)
			}
			_ = cm.Close(context.Background())
		})
	}
}

// TestStudyCompileInAClosedCachePanics: a compile that ends after its cache
// closed panics where it runs, so the cache of a compile nobody waits for any
// more stays open until it ended.
func TestStudyCompileInAClosedCachePanics(t *testing.T) {
	cache := wazero.NewCompilationCache()
	rt := wazero.NewRuntimeWithConfig(t.Context(), studyConfig(cache))
	defer func() { _ = rt.Close(context.Background()) }()
	if err := cache.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if recover() == nil {
			t.Error("CompileModule in a closed cache did not panic")
		}
	}()
	_, err := rt.CompileModule(t.Context(), manyFunctions(1, 7))
	t.Logf("CompileModule in a closed cache = %v", err)
}

// TestStudyGuestLoopDoesNotHoldGarbageCollection: under
// WithCloseOnContextDone, compiled loops leave native code at every loop
// header to check the module's exit code in Go, so a garbage collection
// started while a guest loops forever completes without waiting for the
// call, which then ends on its context.
func TestStudyGuestLoopDoesNotHoldGarbageCollection(t *testing.T) {
	cache := wazero.NewCompilationCache()
	defer func() { _ = cache.Close(context.Background()) }()
	ctx := t.Context()
	rt := wazero.NewRuntimeWithConfig(ctx, studyConfig(cache))
	defer func() { _ = rt.Close(context.Background()) }()

	entered := make(chan struct{})
	_, err := rt.NewHostModuleBuilder("study").NewFunctionBuilder().
		WithGoFunction(api.GoFunc(func(context.Context, []uint64) { close(entered) }), nil, nil).
		Export("entered").Instantiate(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var m ht.Module
	enter := m.ImportFunc("study", "entered", ht.Sig(nil))
	spin := m.Func(ht.Sig(nil), nil, ht.Call(enter), ht.Loop(ht.BlockEmpty), ht.Br(0), ht.End())
	m.ExportFunc("spin", spin)
	mod, err := rt.InstantiateWithConfig(ctx, m.Encode(), wazero.NewModuleConfig().WithStartFunctions())
	if err != nil {
		t.Fatal(err)
	}
	callCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := mod.ExportedFunction("spin").Call(callCtx)
		done <- err
	}()
	<-entered
	before := gcCycles()
	runtime.GC()
	if after := gcCycles(); after <= before {
		t.Fatalf("GC cycles %d after runtime.GC, want more than %d", after, before)
	}
	select {
	case err := <-done:
		t.Fatalf("guest returned %v before its context was canceled", err)
	default:
	}
	cancel()
	err = <-done
	var exit *sys.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != sys.ExitCodeContextCanceled {
		t.Fatalf("spin after cancel = %v, want exit code %d", err, sys.ExitCodeContextCanceled)
	}
	if !mod.IsClosed() {
		t.Error("the module is open after its call ended on its context, want closed")
	}
}

// gcCycles returns the completed GC cycles.
func gcCycles() uint64 {
	s := []metrics.Sample{{Name: "/gc/cycles/total:gc-cycles"}}
	metrics.Read(s)
	return s[0].Value.Uint64()
}

// heapBytes returns the bytes ever allocated on the Go heap, and those of the
// objects that a collection leaves alive.
func heapBytes() (allocated, live uint64) {
	runtime.GC()
	s := []metrics.Sample{{Name: "/gc/heap/allocs:bytes"}, {Name: "/memory/classes/heap/objects:bytes"}}
	metrics.Read(s)
	return s[0].Value.Uint64(), s[1].Value.Uint64()
}

// TestStudyLinearMemoryIsGoHeap: each instance's linearMemory is one Go
// heap allocation of its whole limit at instantiation, so reserved Plugin
// memory counts toward GOMEMLIMIT and the GOGC heap goal whether or not
// the guest touches it.
func TestStudyLinearMemoryIsGoHeap(t *testing.T) {
	const pages, instances = 256, 4 // 16 MiB each
	cache := wazero.NewCompilationCache()
	defer func() { _ = cache.Close(context.Background()) }()
	ctx := t.Context()
	rt := wazero.NewRuntimeWithConfig(ctx, studyConfig(cache))
	defer func() { _ = rt.Close(context.Background()) }()
	var m ht.Module
	m.Memory(1, 0, false)
	cm, err := rt.CompileModule(ctx, m.Encode())
	if err != nil {
		t.Fatal(err)
	}
	before, _ := heapBytes()
	mods := make([]api.Module, 0, instances)
	for range instances {
		mem := newLinearMemory(pages * pageBytes)
		mod, err := rt.InstantiateModule(experimental.WithMemoryAllocator(ctx, mem.allocator()), cm, wazero.NewModuleConfig().WithName("").WithStartFunctions())
		if err != nil {
			t.Fatal(err)
		}
		mods = append(mods, mod)
	}
	after, live := heapBytes()
	// The live heap is not compared with an earlier one: a collection may
	// free what other tests left between the two.
	const want = instances * pages * pageBytes
	if after-before < want {
		t.Errorf("%d instances of %d pages allocated %d bytes on the Go heap, want at least %d", instances, pages, after-before, want)
	}
	if live < want {
		t.Errorf("the live heap is %d bytes with %d instances of %d pages, want at least %d", live, instances, pages, want)
	}
	for _, mod := range mods {
		if got := mod.Memory().Size(); got != pageBytes {
			t.Errorf("Memory().Size() = %d, want one page in use", got)
		}
		_ = mod.Close(ctx)
	}
	runtime.KeepAlive(mods)
}

// TestStudyAllocatorSeesEveryGrowUpToTheModuleMaximum: with the runtime's
// page limit at the wasm32 maximum, a module that declares no maximum gets
// that maximum, and wazero hands every memory.grow up to the module's
// maximum to the instance's allocator, whose refusal memory.grow returns as
// -1 with the memory unchanged, however far past the reservation the grow
// reaches; a grow past a declared maximum fails before the allocator.
func TestStudyAllocatorSeesEveryGrowUpToTheModuleMaximum(t *testing.T) {
	const limit = 16
	cases := []struct {
		name        string
		max         uint32
		hasMax      bool
		delta       int32
		wantResult  int32
		wantPages   uint32
		wantRefused bool
	}{
		{name: "within the reservation", delta: 4, wantResult: 1, wantPages: 5},
		{name: "to the reservation", delta: limit - 1, wantResult: 1, wantPages: limit},
		{name: "one page past the reservation", delta: limit, wantResult: -1, wantPages: 1, wantRefused: true},
		{name: "far past the reservation", delta: 4096, wantResult: -1, wantPages: 1, wantRefused: true},
		{name: "to the wasm32 maximum", delta: wasmMaxPages - 1, wantResult: -1, wantPages: 1, wantRefused: true},
		{name: "past a declared maximum", max: 8, hasMax: true, delta: 8, wantResult: -1, wantPages: 1},
	}
	cache := wazero.NewCompilationCache()
	defer func() { _ = cache.Close(context.Background()) }()
	ctx := t.Context()
	rt := wazero.NewRuntimeWithConfig(ctx, studyConfig(cache))
	defer func() { _ = rt.Close(context.Background()) }()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var m ht.Module
			m.Memory(1, tc.max, tc.hasMax)
			m.Export("memory", ht.KindMemory, 0)
			m.ExportFunc("grow", m.Func(ht.Sig(ht.Params(ht.I32), ht.I32), nil, ht.LocalGet(0), ht.MemoryGrow()))
			cm, err := rt.CompileModule(ctx, m.Encode())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = cm.Close(ctx) }()
			wantMax := uint32(wasmMaxPages)
			if tc.hasMax {
				wantMax = tc.max
			}
			if got, _ := cm.ExportedMemories()["memory"].Max(); got != wantMax {
				t.Errorf("Max() = %d, want %d", got, wantMax)
			}
			mem := newLinearMemory(limit * pageBytes)
			mod, err := rt.InstantiateModule(experimental.WithMemoryAllocator(ctx, mem.allocator()), cm, wazero.NewModuleConfig().WithName("").WithStartFunctions())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = mod.Close(ctx) }()
			res, err := mod.ExportedFunction("grow").Call(ctx, api.EncodeI32(tc.delta))
			if err != nil {
				t.Fatal(err)
			}
			if got := api.DecodeI32(res[0]); got != tc.wantResult {
				t.Errorf("memory.grow(%d) = %d, want %d", tc.delta, got, tc.wantResult)
			}
			if got := mod.Memory().Size() / pageBytes; got != tc.wantPages {
				t.Errorf("memory is %d pages, want %d", got, tc.wantPages)
			}
			if got := mem.takeRefused(); got != tc.wantRefused {
				t.Errorf("the allocator recorded a refusal: %v, want %v", got, tc.wantRefused)
			}
		})
	}
}
