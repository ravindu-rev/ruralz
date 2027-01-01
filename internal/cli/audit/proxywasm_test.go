// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package audit

import (
	"slices"
	"strings"
	"testing"
)

// filterPlugin is plugin of the proxy-wasm ABI.
func filterPlugin(name, caps, tail string) string {
	return strings.Replace(plugin(name, caps, tail), "abi: ruralz.plugin.v1", "abi: proxy-wasm", 1)
}

// ruleLines returns the rule and message of each finding of docs whose rule
// starts with plugin-, in a build that serves the milestone in progress.
func ruleLines(t *testing.T, docs ...string) []string {
	t.Helper()
	var out []string
	for _, f := range auditedBy(t, previewPipeline, docs...) {
		if strings.HasPrefix(f.Rule, "plugin-") {
			out = append(out, f.Rule+" "+f.Resource.Kind+"/"+f.Resource.Name+": "+f.Message)
		}
	}
	return out
}

// TestFilterCapabilities: the shared data of a proxy-wasm filter is on the Node, so
// its state.* Capabilities are no State Store round trip; every other finding of a
// Plugin applies, the exfiltration path of state.write included.
func TestFilterCapabilities(t *testing.T) {
	got := ruleLines(t, gateway(""), orders(), filterPlugin("p", "state.read, state.write, response.send, credentials.read, log.write", ""))
	want := []string{
		`plugin-credential-exposure Plugin/p: Plugin "p" grants credentials.read: credential exposure`,
		`plugin-can-deny-traffic Plugin/p: Plugin "p" grants response.send: the Plugin can deny traffic`,
		`plugin-exfiltration-path Plugin/p: Plugin "p" grants log.write with credentials.read: an exfiltration path`,
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("findings =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// TestFilterPools: every Policy of a proxy-wasm filter has a pool of its own, so equal
// configs add up in the warm reservation, where they are one pool for a guest of
// Plugin ABI v1; and a state.* Capability makes no state.* pool of it.
func TestFilterPools(t *testing.T) {
	docs := func(p string) []string {
		return []string{
			gateway(""), orders(), p,
			pluginPolicy("run-1", "p", "  config: {}\n"), pluginPolicy("run-2", "p", "  config: {}\n"), pluginPolicy("run-3", "p", "  config: {}\n"),
			route("orders", "  policies: [{name: run-1}, {name: run-2}, {name: run-3}]\n"),
		}
	}
	const limits = "  limits: {memoryBytes: 512Mi}\n"
	want := []string{`plugin-warm-reservation Gateway/edge: warm Plugin reservations of 1610612736 bytes exceed half of the 2147483648-byte Node cap`}
	if got := ruleLines(t, docs(filterPlugin("p", "state.read", limits))...); !slices.Equal(got, want) {
		t.Errorf("findings of a filter = %q, want %q", got, want)
	}
	if got := ruleLines(t, docs(plugin("p", "request.headers.read", limits))...); len(got) > 0 {
		t.Errorf("findings of a guest of Plugin ABI v1 = %q, want none", got)
	}
}
