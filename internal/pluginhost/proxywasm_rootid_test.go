// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package pluginhost

import (
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/phase"
	ht "github.com/ravindu-rev/ruralz/internal/pluginhost/pluginhosttest"
	"github.com/ravindu-rev/ruralz/internal/pluginhost/proxywasm"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestFilterRootID: the root ID of a Plugin is the property plugin_root_id of every
// context of its filter, from the creation of the root context to its end, and needs no
// Capability. Without one the property is there and empty, and plugin_vm_id always is.
func TestFilterRootID(t *testing.T) {
	for _, id := range []string{"", "größe/add header"} {
		t.Run(fmt.Sprintf("%q", id), func(t *testing.T) {
			h := newHarness(t)
			g := ht.NewFilter(newest, fnProperty, fnTick, fnLog)
			reads := map[string]*probe{}
			in := func(name string, then ...[]byte) {
				p := &probe{g: g}
				p.gives(id, fnProperty, "plugin_root_id")
				p.gives("", fnProperty, "plugin_vm_id")
				reads[name] = p
				g.On(name, nil, append([][]byte{p.code}, then...)...)
			}
			in(exportContextCreate)
			in(exportVMStart, ht.I32Const(1))
			in(exportFilterConfigure, g.Drop(fnTick, 1000), ht.I32Const(1))
			in(onTick)
			in(onHeaders, ht.I32Const(0))
			in(exportDone, ht.I32Const(1))
			in(exportLog)
			last := g.Out()
			in(exportDelete, g.Drop(fnProperty, "plugin_root_id", last),
				g.Drop(fnLog, proxywasm.LevelInfo, ht.Addr(uint32(last)), ht.I32Load(0), ht.Addr(uint32(last)+4), ht.I32Load(0)))
			g.All()
			p := filterPlugin(g, v1alpha1.PhaseOnRequestHeaders, v1alpha1.PhaseOnLog)
			p.rootID, p.caps = id, []v1alpha1.Capability{v1alpha1.CapabilityLogWrite, v1alpha1.CapabilityClockRead} // For the log and the timer.
			f := h.filter(p, buildOpts{})
			pi := sole(t, f)
			check := func(names ...string) {
				t.Helper()
				for _, name := range names {
					reads[name].check(t, pi)
				}
			}
			check(exportContextCreate, exportVMStart, exportFilterConfigure)
			h.tick(time.Second, time.Second, 1)
			check(onTick)
			x := posted(nil, "")
			pass(t, f, phase.OnRequestHeaders, x)
			pass(t, f, phase.OnLog, x)
			check(exportContextCreate, onHeaders, exportDone, exportLog, exportDelete)
			if _ = f.Close(); id == "" {
				return
			}
			if got, want := guestLines(t, h), []string{"INFO " + id, "INFO " + id}; !slices.Equal(got, want) {
				t.Errorf("at the end of the request and of the instance the filter reads %q, want %q", got, want)
			}
		})
	}
}

// rootPlugin returns the Plugin name of ht.RootFilter with a root ID, and its Policy.
func rootPlugin(bin []byte, name, rootID string) pluginOpts {
	return pluginOpts{
		name: name, policy: name, abi: v1alpha1.PluginABIProxyWasm, rootID: rootID, bin: bin, phases: []v1alpha1.Phase{v1alpha1.PhaseOnRequestHeaders},
		caps: []v1alpha1.Capability{v1alpha1.CapabilityResponseSend, v1alpha1.CapabilityRequestHeadersWrite}, capBytes: 16 * DefaultMemoryBytes,
	}
}

// actsAs fails unless f does with a request what the root context root does: deny answers
// it, mark marks it, and "" lets it go on as it is.
func actsAs(t *testing.T, what string, f *pwFilter, root string) {
	t.Helper()
	x := exchange(http.Header{})
	r := run(f, phase.OnRequestHeaders, x)
	got := ""
	switch {
	case r.Outcome == filter.Respond && r.Response.Status == http.StatusForbidden:
		got = string(r.Response.Body)
	case r.Outcome == filter.Continue:
		got = x.Hdr.Get("X-Filter")
	default:
		t.Fatalf("%s: Handle = %+v (%v)", what, r, r.Err)
	}
	if got != root || (r.Outcome == filter.Respond) != (root == "deny") {
		t.Errorf("%s: the request is %v with %q, want what the root context %q does", what, r.Outcome, got, root)
	}
	f.Finish(t.Context(), x)
}

// TestFilterRootContexts: Plugins with one artifact and different root IDs run each its
// own root context of it, in instances of their own, and the artifact is compiled once.
// One without a root ID, or with one that the filter does not know, runs neither.
func TestFilterRootContexts(t *testing.T) {
	h := newHarness(t)
	bin := ht.RootFilter(newest, "deny", "mark").Encode()
	plugins := []struct{ name, rootID, root string }{
		{"refuses", "deny", "deny"}, {"marks", "mark", "mark"}, {"without", "", ""}, {"unknown", "denies", ""}, {"same-length", "dent", ""},
	}
	var opts []pluginOpts
	for _, p := range plugins {
		opts = append(opts, rootPlugin(bin, p.name, p.rootID))
	}
	b := h.bundleOf(opts...)
	pools := map[*pool]bool{}
	for _, p := range plugins {
		built, err := h.buildAny(t.Context(), b, p.name, buildOpts{})
		if err != nil {
			t.Fatal(err)
		}
		f := built.(*pwFilter)
		t.Cleanup(func() { _ = f.Close() })
		actsAs(t, p.name, f, p.root)
		pools[f.pool] = true
	}
	if len(pools) != len(plugins) {
		t.Errorf("%d Plugins have %d pools, want one for each", len(plugins), len(pools))
	}
	h.e.mu.Lock()
	defer h.e.mu.Unlock()
	if got := len(h.e.digests); got != 1 {
		t.Errorf("the Node holds %d artifacts, want the one of all", got)
	}
}

// TestFilterRootIDChanges: a Hot Reload that changes only the root ID of a Plugin starts
// new instances with it, while those of the old one serve the requests of the old
// snapshot. A reload that leaves the root ID as it is keeps the instances.
func TestFilterRootIDChanges(t *testing.T) {
	h := newHarness(t)
	p := rootPlugin(ht.RootFilter(newest, "deny", "mark").Encode(), "p", "deny")
	old := h.filter(p, buildOpts{})
	actsAs(t, "the first snapshot", old, "deny")
	if same := h.filter(p, buildOpts{previous: old}); same.pool != old.pool {
		t.Error("a reload that changes nothing starts new instances")
	}
	p.rootID = "mark"
	next := h.filter(p, buildOpts{previous: old})
	if next.pool == old.pool {
		t.Fatal("another root ID runs in the instances of the old one")
	}
	actsAs(t, "after a reload with another root ID", next, "mark")
	actsAs(t, "a request of the first snapshot", old, "deny")
	p.rootID = ""
	actsAs(t, "after a reload without a root ID", h.filter(p, buildOpts{previous: next}), "")
}

// TestCheckerFilterRootID: the online stage starts a filter with the root ID of its
// Plugin, as a Node does, so it finds one that the filter refuses.
func TestCheckerFilterRootID(t *testing.T) {
	// The filter takes its configuration under a root ID of four bytes alone.
	g := ht.NewFilter(newest, fnProperty)
	id := g.Out()
	g.On(exportFilterConfigure, nil, g.Drop(fnProperty, "plugin_root_id", id), ht.Addr(uint32(id)+4), ht.I32Load(0), ht.I32Const(4), ht.Op(ht.OpI32Eq))
	g.All()
	bin := g.Encode()
	plugin := func(name, rootID string) hub.PluginCheck {
		spec := filterSpec()
		spec.RootID = rootID
		return checkPlugin(name, bin, spec, hub.PluginConfigCheck{Policy: name, Config: map[string]any{}})
	}
	got, err := Checker{}.Check(t.Context(), []hub.PluginCheck{plugin("good", "mark"), plugin("bad", "marks"), plugin("none", "")})
	if err != nil {
		t.Fatal(err)
	}
	var refused []string
	for _, f := range got {
		if f.Code == CodeConfigRejected {
			refused = append(refused, f.Plugin)
		}
	}
	if want := []string{"bad", "none"}; len(got) != len(want) || !slices.Equal(refused, want) {
		t.Errorf("Check = %+v, want that %q are refused", got, want)
	}
}
