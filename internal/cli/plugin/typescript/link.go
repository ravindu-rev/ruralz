// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package typescript

import (
	"fmt"
	"slices"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/cli/wasmlink"
	pluginv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/plugin/v1"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/pluginhost"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// engineScheme starts the name of each module the engine gives a script: the
// name of a Host Function in the ABI, or "engine".
const engineScheme = "ruralz:"

// engineCalls are the Host Functions the engine calls itself: for the line it
// logs about an uncaught error, for Date, and for Math.random and its seeds.
func engineCalls() []string { return []string{"log", "clock_now", "random_bytes"} }

// link returns the module that runs a's script on engine. It exports the
// Phases that the script exports by name, which CheckModule then holds to
// those the Plugin declares.
//
// A call of a Host Function whose Capability the Plugin does not declare is
// an error at run time only, so link warns of it. One this release does not
// know stays an import, which CheckModule refuses for its later ABI level.
func link(p Project, a *answer, engine []byte) ([]byte, error) {
	var phases []v1alpha1.Phase
	for _, name := range a.Exports {
		if _, ok := phase.Parse(v1alpha1.Phase(name)); ok {
			phases = append(phases, v1alpha1.Phase(name))
		}
	}
	calls := engineCalls()
	for _, module := range slices.Compact(slices.Sorted(slices.Values(a.Imports))) {
		name, ok := strings.CutPrefix(module, engineScheme)
		if !ok {
			continue
		}
		calls = append(calls, name)
		if c, ok := pluginhost.HostFunctionCapability(name); ok && !slices.Contains(p.Capabilities, c) {
			_, _ = fmt.Fprintf(p.Stderr, "ruralz plugin: warning: the script calls the Host Function %s, which fails with ERR_DENIED: plugin.yaml does not declare the Capability %s\n", name, c)
		}
	}
	return wasmlink.Link(engine, wasmlink.Options{
		Script:  []byte(a.Script),
		Exports: append(pluginhost.Exports(phases), "_initialize"),
		Deny: func(module, name string) bool {
			if module != string(v1alpha1.PluginABIV1) {
				return false
			}
			c, known := pluginhost.HostFunctionCapability(name)
			return !slices.Contains(calls, name) || known && !slices.Contains(p.Capabilities, c)
		},
		Denied: int32(pluginv1.Err_ERR_DENIED),
	})
}
