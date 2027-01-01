// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package pluginhost

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/phase"
	ht "github.com/ravindu-rev/ruralz/internal/pluginhost/pluginhosttest"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// filterSpec is the Plugin.spec of a filter in phases, those of its request headers when
// there are none.
func filterSpec(phases ...v1alpha1.Phase) *v1alpha1.PluginSpec {
	if len(phases) == 0 {
		phases = []v1alpha1.Phase{v1alpha1.PhaseOnRequestHeaders}
	}
	return &v1alpha1.PluginSpec{ABI: v1alpha1.PluginABIProxyWasm, Phases: phases}
}

// fullFilter returns a filter of version v with every callback, which change changed
// before.
func fullFilter(v string, change func(g *ht.Filter)) []byte {
	g := ht.NewFilter(v)
	if change != nil {
		change(g)
	}
	g.All()
	return g.Encode()
}

// TestCheckFilter: what keeps the module of a filter from an activation, all of it
// RZ-CFG-028 with a message that says what to change.
func TestCheckFilter(t *testing.T) {
	const markers = "proxy_abi_version_0_1_0, proxy_abi_version_0_2_0, proxy_abi_version_0_2_1"
	native := headersSpec()
	imports := func(module, name string, typ ht.FuncType) func(g *ht.Filter) {
		return func(g *ht.Filter) { g.M.ImportFunc(module, name, typ) }
	}
	for _, tc := range []struct {
		name string
		bin  []byte
		spec *v1alpha1.PluginSpec // filterSpec() when it is nil
		// msg is in the message of the refusal, "" for a module that passes.
		msg string
	}{
		{name: "0.1.0", bin: fullFilter("0.1.0", nil)},
		{name: "0.2.0", bin: fullFilter("0.2.0", nil)},
		{name: "0.2.1", bin: fullFilter("0.2.1", nil)},
		{name: "no marker", bin: fullFilter(newest, func(g *ht.Filter) { g.Markers = nil }), msg: "is no proxy-wasm filter: it exports none of " + markers},
		{name: "a later version", bin: fullFilter(newest, func(g *ht.Filter) { g.Markers = []string{"proxy_abi_version_0_3_0"} }), msg: "it exports proxy_abi_version_0_3_0, and the Node serves " + markers},
		{name: "two versions", bin: fullFilter(newest, func(g *ht.Filter) { g.Markers = append(g.Markers, "proxy_abi_version_0_2_0") }), msg: "more than one version of the proxy-wasm ABI: proxy_abi_version_0_2_1, proxy_abi_version_0_2_0"},
		{name: "a guest of Plugin ABI v1", bin: continueGuest(), msg: "is a guest of Plugin ABI v1: set spec.abi to ruralz.plugin.v1"},
		{name: "a filter as a guest of Plugin ABI v1", bin: fullFilter(newest, nil), spec: native, msg: "is a proxy-wasm filter: set spec.abi to proxy-wasm"},
		{name: "a filter of a later version as a guest of Plugin ABI v1", bin: fullFilter(newest, func(g *ht.Filter) { g.Markers = []string{"proxy_abi_version_0_3_0"} }), spec: native, msg: "is a proxy-wasm filter: set spec.abi to proxy-wasm"},

		{name: "no allocator", bin: fullFilter(newest, func(g *ht.Filter) { g.Allocator = "" }), msg: "exports neither proxy_on_memory_allocate nor malloc"},
		{name: "malloc", bin: fullFilter(newest, func(g *ht.Filter) { g.Allocator = "malloc" })},

		{name: "a Phase without a callback in the ABI", bin: fullFilter(newest, nil), spec: filterSpec(v1alpha1.PhaseOnRoute), msg: "spec.phases lists onRoute, for which the proxy-wasm ABI has no callback"},
		{name: "chunks", bin: fullFilter(newest, nil), spec: filterSpec(v1alpha1.PhaseOnChunk), msg: "spec.phases lists onChunk, for which the proxy-wasm ABI has no callback"},
		{name: "a callback that is not exported", bin: func() []byte {
			g := ht.NewFilter(newest)
			g.On("proxy_on_request_headers", nil, ht.I32Const(0))
			return g.Encode()
		}(), spec: filterSpec(v1alpha1.PhaseOnRequestHeaders, v1alpha1.PhaseOnUpstreamResponseBody), msg: "spec.phases lists onUpstreamResponseBody, and the Plugin artifact does not export its callback proxy_on_response_body"},
		{name: "only the callback of its Phase", bin: func() []byte {
			g := ht.NewFilter(newest)
			g.On("proxy_on_log", nil)
			return g.Encode()
		}(), spec: filterSpec(v1alpha1.PhaseOnLog)},

		{name: "imports that no host has", bin: fullFilter(newest, func(g *ht.Filter) {
			for _, name := range []string{"proxy_other", "abort", "proxy_other"} {
				g.M.ImportFunc("env", name, ht.Sig(nil))
			}
			g.M.ImportFunc("wasi_snapshot_preview1", "proc_raise", ht.Sig(ht.Params(ht.I32), ht.I32))
		}), msg: "imports what the host does not implement: env.abort, env.proxy_other, wasi_snapshot_preview1.proc_raise"},
		{name: "a Host Function of Plugin ABI v1", bin: fullFilter(newest, imports("ruralz.plugin.v1", "log", ht.Sig(ht.Params(ht.I32, ht.I32, ht.I32), ht.I32))), msg: "does not implement: ruralz.plugin.v1.log"},
		{name: "a function under the name of a memory", bin: fullFilter(newest, imports("env", "memory", ht.Sig(nil))), msg: "does not implement: env.memory"},
		{name: "WASI under its older name", bin: fullFilter(newest, imports("wasi_unstable", "fd_close", ht.Sig(ht.Params(ht.I32), ht.I32)))},

		{name: "a memory above the limit", bin: fullFilter(newest, func(g *ht.Filter) { g.M.Memory(300, 0, false) }), msg: "a memory minimum of 300 pages, above limits.memoryBytes (256 pages)"},
		{name: "an imported memory", bin: func() []byte {
			var m ht.Module
			m.ImportMemory("env", "memory", 1)
			f := m.Func(ht.Sig(nil), nil)
			m.ExportFunc("proxy_abi_version_0_2_1", f)
			return m.Encode()
		}(), msg: "imports its memory"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := tc.spec
			if spec == nil {
				spec = filterSpec()
			}
			err := CheckModule(tc.bin, spec)
			if tc.msg == "" {
				if err != nil {
					t.Fatalf("CheckModule = %v, want nil", err)
				}
				return
			}
			wantCode(t, err, CodeArtifact)
			if !strings.Contains(err.Error(), tc.msg) {
				t.Errorf("CheckModule = %q, want it to mention %q", err, tc.msg)
			}
			if IsTransient(err) {
				t.Errorf("%v is transient, want one that every Node reproduces", err)
			}
		})
	}
}

// TestCheckFilterExports: an export that the host calls has the signature of the
// version, and one that it does not call may have any.
func TestCheckFilterExports(t *testing.T) {
	odd := ht.Sig(ht.Params(ht.I64))
	two, three := ht.Sig(ht.Params(ht.I32, ht.I32), ht.I32), ht.Sig(ht.Params(ht.I32, ht.I32, ht.I32), ht.I32)
	for _, v := range filterVersions() {
		for _, name := range append(filterCallbacks(), exportInitialize, exportStart, exportConstructors, exportMalloc) {
			t.Run(v+" "+name, func(t *testing.T) {
				bin := fullFilter(v, func(g *ht.Filter) {
					g.Typed(name, odd)
					if name == exportMalloc {
						g.Allocator = ""
					}
				})
				err := CheckModule(bin, filterSpec())
				wantCode(t, err, CodeArtifact)
				if want := "the Plugin artifact's " + name + " has the wrong signature for version " + v + " of the proxy-wasm ABI"; !strings.Contains(err.Error(), want) {
					t.Errorf("CheckModule = %q, want it to mention %q", err, want)
				}
			})
		}
		for _, name := range []string{exportRequestHeaders, exportResponseHeaders} {
			right, wrong := three, two
			if v == "0.1.0" {
				right, wrong = two, three
			}
			if err := CheckModule(fullFilter(v, func(g *ht.Filter) { g.Typed(name, right, ht.I32Const(0)) }), filterSpec()); err != nil {
				t.Errorf("%s with %d parameters in %s: %v", name, len(right.Params), v, err)
			}
			if err := CheckModule(fullFilter(v, func(g *ht.Filter) { g.Typed(name, wrong, ht.I32Const(0)) }), filterSpec()); err == nil {
				t.Errorf("%s with %d parameters passes in %s", name, len(wrong.Params), v)
			}
		}
	}
	for name, change := range map[string]func(g *ht.Filter){
		"_start beside _initialize": func(g *ht.Filter) {
			g.On(exportInitialize, nil)
			g.Typed(exportStart, odd)
		},
		"main without _initialize": func(g *ht.Filter) { g.Typed(exportMain, odd) },
		"malloc beside proxy_on_memory_allocate": func(g *ht.Filter) {
			g.Typed(exportMalloc, odd)
		},
		"a callback for trailers": func(g *ht.Filter) { g.Typed("proxy_on_request_trailers", odd) },
	} {
		if err := CheckModule(fullFilter(newest, change), filterSpec()); err != nil {
			t.Errorf("%s, which the host does not call: %v", name, err)
		}
	}
	wrongMain := fullFilter(newest, func(g *ht.Filter) {
		g.On(exportInitialize, nil)
		g.Typed(exportMain, odd)
	})
	if err := CheckModule(wrongMain, filterSpec()); err == nil || !strings.Contains(err.Error(), "main has the wrong signature") {
		t.Errorf("main of another signature beside _initialize: %v, want a refusal", err)
	}
}

// filterImports are the functions that a filter may import, by the module they come from.
func filterImports() map[string][]string {
	out := map[string][]string{"env": append(ht.FilterFunctions(), "emscripten_notify_memory_growth", "pthread_equal")}
	for _, f := range filterWASIFuncs() {
		out["wasi_snapshot_preview1"] = append(out["wasi_snapshot_preview1"], f.name)
	}
	return out
}

// TestFilterImportSignatures: every function of the specification links with the signature
// that it has there, and is refused with another one. Those that the host only answers,
// whatever their arguments are, have no signature to keep but numbers in and a status
// out, and those of 0.1.0 that end a pause may have no result.
func TestFilterImportSignatures(t *testing.T) {
	unserved := []string{
		"proxy_http_call", "proxy_grpc_call", "proxy_grpc_stream", "proxy_grpc_send", "proxy_grpc_cancel", "proxy_grpc_close",
		"proxy_resolve_shared_queue", "proxy_enqueue_shared_queue", "proxy_dequeue_shared_queue",
	}
	void := []string{"proxy_continue_request", "proxy_continue_response", "proxy_clear_route_cache"}
	with := func(name string, change func(t *ht.FuncType)) error {
		typ := ht.FilterType(name)
		change(&typ)
		g := ht.NewFilter(newest)
		g.M.ImportFunc(ht.FilterModule, name, typ)
		g.All()
		return CheckModule(g.Encode(), filterSpec())
	}
	for _, name := range append(ht.FilterFunctions(), "emscripten_notify_memory_growth", "pthread_equal") {
		if err := with(name, func(*ht.FuncType) {}); err != nil {
			t.Errorf("%s with its signature: %v", name, err)
		}
		for change, err := range map[string]error{
			"one more parameter": with(name, func(t *ht.FuncType) { t.Params = append(slices.Clone(t.Params), ht.I32) }),
			"a wide parameter":   with(name, func(t *ht.FuncType) { t.Params = append([]ht.ValType{ht.I64}, t.Params...) }),
		} {
			if got, want := err == nil, slices.Contains(unserved, name); got != want {
				t.Errorf("%s with %s: %v, want it accepted: %t", name, change, err, want)
			}
		}
		if err := with(name, func(t *ht.FuncType) { t.Params = append([]ht.ValType{ht.F32}, t.Params...) }); err == nil {
			t.Errorf("%s with a parameter that is no integer passes", name)
		}
		if name == "emscripten_notify_memory_growth" {
			continue
		}
		if err := with(name, func(t *ht.FuncType) { t.Results = nil }); (err == nil) != slices.Contains(void, name) {
			t.Errorf("%s without a result: %v", name, err)
		}
		if err := with(name, func(t *ht.FuncType) { t.Results = []ht.ValType{ht.I64} }); err == nil {
			t.Errorf("%s with a wide result passes", name)
		}
	}
	// The host has nothing that the specification does not name.
	for _, f := range filterFuncs() {
		if !slices.Contains(filterImports()["env"], f.name) {
			t.Errorf("the host serves %s, which no version of the ABI has", f.name)
		}
	}
}

// TestFilterImportsLink: a filter that imports everything there is runs, those without a
// result among it: the SDKs of 0.1.0 and its specification do not agree on that.
func TestFilterImportsLink(t *testing.T) {
	h := newHarness(t)
	g := ht.NewFilter("0.1.0")
	for _, name := range filterImports()["env"] {
		typ := ht.FilterType(name)
		if strings.HasPrefix(name, "proxy_continue_re") || name == "proxy_clear_route_cache" {
			typ.Results = nil
		}
		g.M.ImportFunc("env", name, typ)
	}
	clears := g.M.ImportFunc("env", "proxy_clear_route_cache", ht.Sig(nil)) // Once more, as coraza does with another.
	for _, f := range filterWASIFuncs() {
		var typ ht.FuncType
		for _, p := range f.params {
			typ.Params = append(typ.Params, ht.ValType(p))
		}
		if !f.void {
			typ.Results = []ht.ValType{ht.I32}
		}
		g.M.ImportFunc("wasi_snapshot_preview1", f.name, typ)
		g.M.ImportFunc("wasi_unstable", f.name, typ)
	}
	g.On(onHeaders, nil, ht.Call(clears), ht.I32Const(0))
	g.All()
	f := h.filter(filterPlugin(g, v1alpha1.PhaseOnRequestHeaders), buildOpts{})
	pass(t, f, phase.OnRequestHeaders, posted(nil, ""))
}

// TestInspectFilter: a filter states the version of its marker, the Phases that it has a
// callback for, what the functions it imports could use, and those that a Node does not
// serve; a module that could not run fails as its activation does.
func TestInspectFilter(t *testing.T) {
	g := ht.NewFilter("0.2.0", fnMapValue, fnRespond, "proxy_http_call", "proxy_enqueue_shared_queue", "wasi.fd_write", fnGetShared)
	g.On(onAnswer, nil, ht.I32Const(0))
	g.On("proxy_on_log", nil)
	got, err := Inspect(g.Encode())
	want := ModuleInfo{
		ABI: v1alpha1.PluginABIProxyWasm, FilterVersion: "0.2.0",
		Phases: []v1alpha1.Phase{v1alpha1.PhaseOnUpstreamResponseHeaders, v1alpha1.PhaseOnResponse, v1alpha1.PhaseOnLog},
		Capabilities: []v1alpha1.Capability{
			v1alpha1.CapabilityLogWrite, v1alpha1.CapabilityRequestMetadataRead, v1alpha1.CapabilityRequestHeadersRead,
			v1alpha1.CapabilityResponseHeadersRead, v1alpha1.CapabilityResponseSend, v1alpha1.CapabilityStateRead,
		},
		Unserved: []string{"proxy_enqueue_shared_queue", "proxy_http_call"},
	}
	slices.Sort(got.Capabilities)
	slices.Sort(want.Capabilities)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("Inspect = %+v, %v, want %+v", got, err, want)
	}

	full, err := Inspect(fullFilter(newest, nil))
	if want := []v1alpha1.Phase{
		v1alpha1.PhaseOnRequestHeaders, v1alpha1.PhaseOnRequestBody, v1alpha1.PhaseOnUpstreamRequest, v1alpha1.PhaseOnUpstreamResponseHeaders,
		v1alpha1.PhaseOnUpstreamResponseBody, v1alpha1.PhaseOnResponse, v1alpha1.PhaseOnLog,
	}; err != nil || !slices.Equal(full.Phases, want) || len(full.Capabilities)+len(full.Unserved) > 0 {
		t.Errorf("Inspect of a filter with every callback and no import = %+v, %v, want the Phases %v", full, err, want)
	}

	for name, bin := range map[string][]byte{
		"a later version":   fullFilter(newest, func(g *ht.Filter) { g.Markers = []string{"proxy_abi_version_0_3_0"} }),
		"no allocator":      fullFilter(newest, func(g *ht.Filter) { g.Allocator = "" }),
		"an unknown import": fullFilter(newest, func(g *ht.Filter) { g.M.ImportFunc("env", "abort", ht.Sig(nil)) }),
	} {
		if _, err := Inspect(bin); err == nil {
			t.Errorf("Inspect of a filter with %s passes", name)
		} else {
			wantCode(t, err, CodeArtifact)
		}
	}
}

// TestFilterImportCapabilities: what Inspect says that a function could use is what its
// calls need, whatever they ask for.
func TestFilterImportCapabilities(t *testing.T) {
	needs := map[string]capSet{}
	for _, tc := range capabilityCases() {
		needs[tc.fn] |= parseCapabilities(tc.needs)
	}
	for _, f := range filterFuncs() {
		if got := f.uses.add(f.capability); got != needs[f.name] {
			t.Errorf("%s could use %v, and its calls need %v", f.name, got.names(), needs[f.name].names())
		}
	}
}
