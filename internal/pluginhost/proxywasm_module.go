// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package pluginhost

import (
	"slices"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/pluginhost/proxywasm"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// The names that start with pw, and the files proxywasm_*.go, are the proxy-wasm
// adapter (docs/architecture/05-wasm-plugin-system.md "proxy-wasm adapter"): a
// guest of that ABI, called a filter, runs in the pools, limits and failure rules
// of Plugin ABI v1.

// What a filter imports from, beside wasiModule.
const (
	// filterModule has the host functions of the proxy-wasm ABI, and two functions
	// that Emscripten wants.
	filterModule = "env"
	// wasiUnstable is the name under which older toolchains import WASI.
	wasiUnstable = "wasi_unstable"
)

// The exports of a filter that the host calls.
const (
	exportMain            = "main"
	exportConstructors    = "__wasm_call_ctors"
	exportMemoryAllocate  = "proxy_on_memory_allocate"
	exportMalloc          = "malloc"
	exportContextCreate   = "proxy_on_context_create"
	exportVMStart         = "proxy_on_vm_start"
	exportFilterConfigure = "proxy_on_configure"
	exportTick            = "proxy_on_tick"
	exportRequestHeaders  = "proxy_on_request_headers"
	exportRequestBody     = "proxy_on_request_body"
	exportResponseHeaders = "proxy_on_response_headers"
	exportResponseBody    = "proxy_on_response_body"
	exportDone            = "proxy_on_done"
	exportLog             = "proxy_on_log"
	exportDelete          = "proxy_on_delete"
)

// filterExports returns the signature of each export of a filter of version v, by
// name. 0.1.0 does not tell a headers callback whether a body follows.
func filterExports(v proxywasm.Version) map[string]funcType {
	takes := func(n int) []byte { return slices.Repeat([]byte{valI32}, n) }
	result := []byte{valI32}
	headers := funcType{params: takes(3), results: result}
	if v == proxywasm.Version010 {
		headers.params = takes(2)
	}
	return map[string]funcType{
		exportInitialize:      {},
		exportStart:           {},
		exportConstructors:    {},
		exportMain:            {params: takes(2), results: result},
		exportMemoryAllocate:  {params: takes(1), results: result},
		exportMalloc:          {params: takes(1), results: result},
		exportContextCreate:   {params: takes(2)},
		exportVMStart:         {params: takes(2), results: result},
		exportFilterConfigure: {params: takes(2), results: result},
		exportTick:            {params: takes(1)},
		exportRequestHeaders:  headers,
		exportRequestBody:     {params: takes(3), results: result},
		exportResponseHeaders: headers,
		exportResponseBody:    {params: takes(3), results: result},
		exportDone:            {params: takes(1), results: result},
		exportLog:             {params: takes(1)},
		exportDelete:          {params: takes(1)},
	}
}

// filterStart returns the exports that start a filter, in the order in which the host
// calls them (docs/architecture/05-wasm-plugin-system.md "proxy-wasm adapter", Start):
// _initialize, and main behind it; _start in a module without _initialize; and the
// constructors of the globals in one that has neither.
func filterStart(exports func(name string) bool) []string {
	switch {
	case exports(exportInitialize) && exports(exportMain):
		return []string{exportInitialize, exportMain}
	case exports(exportInitialize):
		return []string{exportInitialize}
	case exports(exportStart):
		return []string{exportStart}
	case exports(exportConstructors):
		return []string{exportConstructors}
	default:
		return nil
	}
}

// filterAllocator returns the export by which the host gets memory of a filter for
// what it answers, and "" for a filter without one.
func filterAllocator(exports func(name string) bool) string {
	switch {
	case exports(exportMemoryAllocate):
		return exportMemoryAllocate
	case exports(exportMalloc):
		return exportMalloc
	default:
		return ""
	}
}

// filterCallbacks are the callbacks that the host runs.
func filterCallbacks() []string {
	return []string{
		exportContextCreate, exportVMStart, exportFilterConfigure, exportTick,
		exportRequestHeaders, exportRequestBody, exportResponseHeaders, exportResponseBody,
		exportDone, exportLog, exportDelete,
	}
}

// filterCallback returns the callback of a filter that runs in Phase p
// (docs/architecture/05-wasm-plugin-system.md "proxy-wasm adapter", Phases and
// callbacks), and "" for the Phases that the proxy-wasm ABI has nothing for.
func filterCallback(p phase.Phase) string {
	switch p {
	case phase.OnRequestHeaders, phase.OnUpstreamRequest:
		return exportRequestHeaders
	case phase.OnRequestBody:
		return exportRequestBody
	case phase.OnUpstreamResponseHeaders, phase.OnResponse:
		return exportResponseHeaders
	case phase.OnUpstreamResponseBody:
		return exportResponseBody
	case phase.OnLog:
		return exportLog
	default:
		return ""
	}
}

// checkFilter checks the module of a filter against its Plugin.spec
// (docs/architecture/05-wasm-plugin-system.md "proxy-wasm adapter", Activation;
// RZ-CFG-028): the version that its marker names; its memory, as for any guest; the
// signatures of the exports that the host calls, one allocator among them; for each
// Phase of spec.phases the callback that runs in it; and imports that the host
// implements, with their signatures. What its imports could use refuses nothing,
// since SDKs import functions that the filter never calls: each call checks the
// Capability that it needs.
func checkFilter(info *moduleInfo, spec *v1alpha1.PluginSpec, pages uint32) (*artifact, error) {
	v, err := filterVersion(info)
	if err != nil {
		return nil, err
	}
	if err := checkMemory(info, pages); err != nil {
		return nil, err
	}
	if err := checkFilterExports(info, v); err != nil {
		return nil, err
	}
	phases, err := checkFilterPhases(info, spec.Phases)
	if err != nil {
		return nil, err
	}
	uses, unserved, err := checkFilterImports(info)
	if err != nil {
		return nil, err
	}
	return &artifact{info: info, abi: guestFilter, version: v, requested: uses, phases: phases, unserved: unserved}, nil
}

// filterVersion returns the version of the proxy-wasm ABI that a module names by
// its marker, of which it exports one.
func filterVersion(info *moduleInfo) (proxywasm.Version, error) {
	if _, ok := info.exportedFunc(exportABIVersion); ok {
		return 0, fail(CodeArtifact, "the Plugin artifact is a guest of Plugin ABI v1: set spec.abi to %s", abiModule)
	}
	var markers []string
	for _, e := range info.exports {
		if e.kind == externFunc && proxywasm.IsMarker(e.name) {
			markers = append(markers, e.name)
		}
	}
	var served []string
	for _, v := range proxywasm.Versions() {
		if len(markers) == 1 && markers[0] == v.Marker() {
			return v, nil
		}
		served = append(served, v.Marker())
	}
	switch names := strings.Join(served, ", "); len(markers) {
	case 0:
		return 0, fail(CodeArtifact, "the Plugin artifact is no proxy-wasm filter: it exports none of %s", names)
	case 1:
		return 0, fail(CodeArtifact, "the Plugin artifact is built for a version of the proxy-wasm ABI that the Node does not serve: it exports %s, and the Node serves %s", clip(markers[0]), names)
	default:
		return 0, fail(CodeArtifact, "the Plugin artifact names more than one version of the proxy-wasm ABI: %s", clip(strings.Join(clipList(markers, 8), ", ")))
	}
}

// checkFilterExports requires the signatures of a filter's exports that the host
// calls, and one of the two functions by which the host gets memory for what it
// answers.
func checkFilterExports(info *moduleInfo, v proxywasm.Version) error {
	exports := func(name string) bool {
		_, ok := info.exportedFunc(name)
		return ok
	}
	allocator := filterAllocator(exports)
	if allocator == "" {
		return fail(CodeArtifact, "the Plugin artifact exports neither %s nor %s, so the host has no memory for what it answers", exportMemoryAllocate, exportMalloc)
	}
	want := filterExports(v)
	for _, name := range append(append(filterStart(exports), allocator), filterCallbacks()...) {
		if t, ok := info.exportedFunc(name); ok && !t.equal(want[name].params, want[name].results) {
			return fail(CodeArtifact, "the Plugin artifact's %s has the wrong signature for version %s of the proxy-wasm ABI", name, v)
		}
	}
	return nil
}

// checkFilterPhases returns the Phases of spec.phases, in each of which the filter
// has a callback to run. SDKs export every callback, so callbacks whose Phases
// spec.phases leaves out are no fault.
func checkFilterPhases(info *moduleInfo, declared []v1alpha1.Phase) (phase.Set, error) {
	var out phase.Set
	for _, name := range declared {
		p, ok := phase.Parse(name)
		if !ok {
			continue
		}
		callback := filterCallback(p)
		if callback == "" {
			return 0, fail(CodeArtifact, "spec.phases lists %s, for which the proxy-wasm ABI has no callback", p)
		}
		if _, ok := info.exportedFunc(callback); !ok {
			return 0, fail(CodeArtifact, "spec.phases lists %s, and the Plugin artifact does not export its callback %s", p, callback)
		}
		out = out.Add(p)
	}
	return out, nil
}

// UnservedWarning says that a filter imports the functions names, which a Node does
// not serve: the warning of ruralz plugin build and of the online stage.
func UnservedWarning(names []string) string {
	return "the filter imports functions that a Node does not serve, should it call them: " + strings.Join(names, ", ")
}

// inspectFilter returns what the module of a filter states about itself, whose
// exports and imports it checks as an activation does.
func inspectFilter(info *moduleInfo) (ModuleInfo, error) {
	v, err := filterVersion(info)
	if err != nil {
		return ModuleInfo{}, err
	}
	if err := checkFilterExports(info, v); err != nil {
		return ModuleInfo{}, err
	}
	uses, unserved, err := checkFilterImports(info)
	if err != nil {
		return ModuleInfo{}, err
	}
	out := ModuleInfo{
		ABI: v1alpha1.PluginABIProxyWasm, FilterVersion: v.String(), Capabilities: uses.names(), Unserved: unserved,
	}
	for _, p := range filterPhases(info).Phases() {
		out.Phases = append(out.Phases, v1alpha1.Phase(p.String()))
	}
	return out, nil
}

// filterPhases returns the Phases in which a filter has a callback.
func filterPhases(info *moduleInfo) phase.Set {
	var out phase.Set
	for p := phase.OnRequestHeaders; p < phase.Count; p++ {
		if callback := filterCallback(p); callback != "" {
			if _, ok := info.exportedFunc(callback); ok {
				out = out.Add(p)
			}
		}
	}
	return out
}

// checkFilterImports requires every import of a filter to be a function that the
// host implements, with its signature. It returns the Capabilities that they could
// use, and the names of those that the host only answers.
func checkFilterImports(info *moduleInfo) (uses capSet, unserved []string, err error) {
	var unknown []string
	for _, im := range info.imports {
		f, ok := hostFunc{}, false
		if im.kind == externFunc {
			f, ok = lookupImport(guestFilter, im.module, im.name)
		}
		if !ok {
			unknown = append(unknown, im.module+"."+im.name)
			continue
		}
		if !f.links(im.typ) {
			return 0, nil, fail(CodeArtifact, "the Plugin artifact imports %s.%s with the wrong signature", im.module, im.name)
		}
		uses |= f.uses.add(f.capability)
		if f.unserved {
			unserved = append(unserved, f.name)
		}
	}
	if len(unknown) > 0 {
		slices.Sort(unknown)
		return 0, nil, fail(CodeArtifact, "the Plugin artifact imports what the host does not implement: %s",
			strings.Join(clipList(slices.Compact(unknown), 8), ", "))
	}
	slices.Sort(unserved)
	return uses, slices.Compact(unserved), nil
}
