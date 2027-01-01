// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package pluginhost

import (
	"errors"

	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// ModuleInfo is what a Plugin module states about itself.
type ModuleInfo struct {
	// ABI is the ABI that it is built for, the value of Plugin.spec.abi.
	ABI v1alpha1.PluginABI
	// FilterVersion is the version of the proxy-wasm ABI that a filter's marker
	// names, such as 0.2.1; "" for Plugin ABI v1.
	FilterVersion string
	// Phases are the Phases it exports, in Phase order; for a filter of the
	// proxy-wasm ABI those that it has a callback for.
	Phases []v1alpha1.Phase
	// Capabilities are the Capabilities its imports request, in Capability
	// order; for a filter those that the host functions it imports could need,
	// of which a call needs those of what it asks for.
	Capabilities []v1alpha1.Capability
	// Unserved are the host functions that a filter imports and that a Node does
	// not serve, in the order of their names.
	Unserved []string
}

// Inspect reads bin, a Plugin module, and returns the Phases it exports
// and the Capabilities its imports request, what ruralz plugin build
// derives and ruralz plugin inspect shows
// (docs/architecture/05-wasm-plugin-system.md "Contract"). A module the
// host cannot read fails as activation fails it: RZ-CFG-048 past the size
// and structure limits, RZ-CFG-047 when it does not compile, RZ-CFG-028
// for a Phase export of the wrong signature or an import the host does not
// implement. A filter of the proxy-wasm ABI is known by its marker, and states
// less: SDKs export every callback and import functions that the filter never
// calls.
func Inspect(bin []byte) (ModuleInfo, error) {
	info, err := readModule(bin)
	if err != nil {
		var se *structureError
		if errors.As(err, &se) {
			return ModuleInfo{}, fail(CodeStructure, "Plugin artifact: %s", se.msg)
		}
		return ModuleInfo{}, fail(CodeCompile, "Plugin artifact does not compile: %s", err.Error())
	}
	if guestABIOf(info) == guestFilter {
		return inspectFilter(info)
	}
	out := ModuleInfo{ABI: v1alpha1.PluginABIV1}
	for p := phase.OnRequestHeaders; p < phase.Count; p++ {
		t, ok := info.exportedFunc(phaseExport(p))
		if !ok {
			continue
		}
		if !t.equal(nil, []byte{valI32}) {
			return ModuleInfo{}, fail(CodeArtifact, "the Plugin artifact's %s has the wrong signature", phaseExport(p))
		}
		out.Phases = append(out.Phases, v1alpha1.Phase(p.String()))
	}
	caps, err := checkImports(info)
	if err != nil {
		return ModuleInfo{}, err
	}
	out.Capabilities = caps.names()
	return out, nil
}

// Capabilities returns every Capability of Plugin ABI v1, in Capability
// order.
func Capabilities() []v1alpha1.Capability {
	names := capabilityNames()
	return names[:]
}

// HostFunctionCapability returns the Capability that the Host Function name
// of Plugin ABI v1 requires; ok is false for a name this release does not
// serve.
func HostFunctionCapability(name string) (c v1alpha1.Capability, ok bool) {
	f, ok := lookupImport(guestNative, abiModule, name)
	if !ok {
		return "", false
	}
	return v1alpha1.Capability(f.capability.String()), true
}

// Exports returns the functions a module that runs phases exports: the four
// Plugin ABI v1 requires, then one per Phase.
func Exports(phases []v1alpha1.Phase) []string {
	out := []string{exportABIVersion, exportAlloc, exportFree, exportConfigure}
	for _, v := range phases {
		if p, ok := phase.Parse(v); ok {
			out = append(out, phaseExport(p))
		}
	}
	return out
}

// CheckModule checks bin against spec as a Node's activation does
// (checkArtifact): structure and size, one memory whose declared limits
// fit spec's limits.memoryBytes, the four required exports and no _start,
// Phase exports equal to spec.phases, imports the host implements, and
// Capabilities within spec.capabilities. The error carries its RZ-CFG
// code.
func CheckModule(bin []byte, spec *v1alpha1.PluginSpec) error {
	memBytes, _ := limitsOf(spec)
	_, err := checkArtifact(bin, spec, uint32(memBytes/pageBytes)) //nolint:gosec // G115: limits.memoryBytes is far below 2^48.
	return err
}
