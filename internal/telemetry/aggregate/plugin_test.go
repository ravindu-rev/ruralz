// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package aggregate

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

var _ emit.EventCounter = (*eventsH)(nil)

// pluginPolicy is a plugin Policy of plugin that runs in ps.
func pluginPolicy(name, plugin string, ps ...phase.Phase) emit.PolicyShape {
	return emit.PolicyShape{Name: name, Type: typePlugin, Plugin: plugin, Phases: phases(ps...)}
}

// pluginFamilies are the families of a plugin Policy, then that of a
// Plugin.
func pluginFamilies() []string {
	return []string{
		catalog.PluginCallDurationSeconds, catalog.PluginCallOverheadSeconds, catalog.PluginPoolWaitSeconds, catalog.PluginFailuresTotal,
		catalog.PluginPoolInstances, catalog.PluginGuestEventsTotal, catalog.PluginGuestLogsTotal, catalog.PluginMemoryReservedBytes,
	}
}

// pluginSeries returns the sorted keys of the Plugin families' series in
// pts, those of _overflow only when overflow is set.
func pluginSeries(pts map[string]point, overflow bool) []string {
	var out []string
	for _, name := range pluginFamilies() {
		for k := range familySeries(pts, name) {
			if overflow || !strings.Contains(k, `"_overflow"`) {
				out = append(out, k)
			}
		}
	}
	slices.Sort(out)
	return out
}

// TestPluginFamilies: a plugin Policy has its label sets at 0 from
// admission, the per-Phase ones for the Phases it runs in, but the codes
// and event names, which appear with their first record; a Policy of
// another type has none of them; and Policies of one Plugin share its
// memory series.
func TestPluginFamilies(t *testing.T) {
	r, clk := newTestRegistry(t, nil)
	pl, bind := admitBind(t, r, emit.Shape{Policies: []emit.PolicyShape{
		pluginPolicy("a", "tenant", phase.OnRequestHeaders, phase.OnResponse),
		pluginPolicy("b", "tenant", phase.OnLog),
		pluginPolicy("c", "other"),
		{Name: "h", Type: "headers", Phases: phases(phase.OnRequestHeaders)},
	}})
	defer bind.Release()
	want := []string{
		`ruralz_plugin_call_duration_seconds{phase="onRequestHeaders",policy="a"}`,
		`ruralz_plugin_call_duration_seconds{phase="onResponse",policy="a"}`,
		`ruralz_plugin_call_duration_seconds{phase="onLog",policy="b"}`,
		`ruralz_plugin_call_overhead_seconds{phase="onRequestHeaders",policy="a"}`,
		`ruralz_plugin_call_overhead_seconds{phase="onResponse",policy="a"}`,
		`ruralz_plugin_call_overhead_seconds{phase="onLog",policy="b"}`,
		`ruralz_plugin_memory_reserved_bytes{plugin="other"}`,
		`ruralz_plugin_memory_reserved_bytes{plugin="tenant"}`,
	}
	for _, p := range []string{"a", "b", "c"} {
		want = append(want,
			fmt.Sprintf(`ruralz_plugin_pool_wait_seconds{policy=%q}`, p),
			fmt.Sprintf(`ruralz_plugin_pool_instances{policy=%q,state="busy"}`, p),
			fmt.Sprintf(`ruralz_plugin_pool_instances{policy=%q,state="idle"}`, p),
			fmt.Sprintf(`ruralz_plugin_guest_logs_total{policy=%q,result="dropped"}`, p),
			fmt.Sprintf(`ruralz_plugin_guest_logs_total{policy=%q,result="truncated"}`, p),
			fmt.Sprintf(`ruralz_plugin_guest_logs_total{policy=%q,result="written"}`, p))
	}
	slices.Sort(want)
	pts := collectNow(t, r, clk)
	if got := pluginSeries(pts, false); !slices.Equal(got, want) {
		t.Errorf("series at admission:\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	for _, k := range want {
		if p := pts[k]; p.value != 0 || p.count != 0 {
			t.Errorf("%s starts at %v (count %d), want 0", k, p.value, p.count)
		}
	}

	a, b := pl.Policy("a").Plugin, pl.Policy("b").Plugin
	a.CallDuration[phase.OnRequestHeaders].Record(0, 50_000)
	a.CallDuration[phase.OnRoute].Record(0, 50_000) // not a Phase of the Policy
	a.CallOverhead[phase.OnResponse].Record(1, 5_000)
	a.PoolWait.Record(2, 1_000)
	a.Failures.Inc(0, "RZ-PLG-001")
	a.Failures.Inc(3, "RZ-PLG-001")
	a.Instances[emit.PluginIdle].Set(3)
	b.Instances[emit.PluginBusy].Set(2)
	a.GuestLogs[emit.GuestLogTruncated].Add(1, 4)
	if !a.GuestEvents.Add(0, "seen", 2) || !a.GuestEvents.Add(1, "seen", 5) {
		t.Error("a first event name was refused")
	}
	a.MemoryReserved.Set(16 << 20)
	b.MemoryReserved.Add(0, 16<<20)
	pts = collectNow(t, r, clk)
	for k, v := range map[string]float64{
		`ruralz_plugin_failures_total{code="RZ-PLG-001",policy="a"}`:          2,
		`ruralz_plugin_pool_instances{policy="a",state="idle"}`:               3,
		`ruralz_plugin_pool_instances{policy="b",state="busy"}`:               2,
		`ruralz_plugin_guest_logs_total{policy="a",result="truncated"}`:       4,
		`ruralz_plugin_guest_events_total{name="seen",policy="a"}`:            7,
		`ruralz_plugin_memory_reserved_bytes{plugin="tenant"}`:                32 << 20,
		`ruralz_plugin_memory_reserved_bytes{plugin="other"}`:                 0,
		`ruralz_plugin_pool_instances{policy="b",state="idle"}`:               0,
		`ruralz_plugin_guest_logs_total{policy="_overflow",result="written"}`: 0,
	} {
		if got := mustGet(t, pts, k).value; got != v {
			t.Errorf("%s = %v, want %v", k, got, v)
		}
	}
	for k, n := range map[string]uint64{
		`ruralz_plugin_call_duration_seconds{phase="onRequestHeaders",policy="a"}`: 1,
		`ruralz_plugin_call_overhead_seconds{phase="onResponse",policy="a"}`:       1,
		`ruralz_plugin_pool_wait_seconds{policy="a"}`:                              1,
	} {
		if got := mustGet(t, pts, k).count; got != n {
			t.Errorf("%s count = %d, want %d", k, got, n)
		}
	}
	if got, more := len(pluginSeries(pts, false)), len(want)+2; got != more {
		t.Errorf("%d series after one code and one event name, want %d", got, more)
	}
	// The other type's handles record nothing.
	h := pl.Policy("h").Plugin
	h.CallDuration[phase.OnRequestHeaders].Record(0, 1)
	h.CallOverhead[phase.OnRequestHeaders].Record(0, 1)
	h.PoolWait.Record(0, 1)
	h.Failures.Inc(0, "RZ-PLG-001")
	h.Instances[emit.PluginIdle].Set(1)
	h.GuestLogs[emit.GuestLogWritten].Add(0, 1)
	h.MemoryReserved.Set(1)
	if !h.GuestEvents.Add(0, "x", 1) {
		t.Error("a handle that records nothing refused an event name")
	}
	for k := range collectNow(t, r, clk) {
		if strings.HasPrefix(k, "ruralz_plugin_") && strings.Contains(k, `policy="h"`) {
			t.Errorf("a headers Policy has the series %s", k)
		}
	}
}

// TestPluginFailureCodes: a plugin Policy counts every registered code of
// the Plugin and State Store areas, however many it meets, and no other.
func TestPluginFailureCodes(t *testing.T) {
	r, clk := newTestRegistry(t, nil)
	pl, bind := admitBind(t, r, emit.Shape{Policies: []emit.PolicyShape{pluginPolicy("a", "p", phase.OnRequestHeaders)}})
	defer bind.Release()
	want := map[string]float64{}
	for _, code := range registeredCodes() {
		if strings.HasPrefix(code, "RZ-PLG-") || strings.HasPrefix(code, "RZ-STS-") {
			want[fmt.Sprintf(`ruralz_plugin_failures_total{code=%q,policy="a"}`, code)] = 1
			pl.Policy("a").Plugin.Failures.Inc(0, code)
		}
	}
	if len(want) < 10 {
		t.Fatalf("%d registered codes of the Plugin and State Store areas", len(want))
	}
	for _, code := range []string{"RZ-PLG-" + "999", "", "seen"} {
		pl.Policy("a").Plugin.Failures.Inc(0, code)
	}
	got := familySeries(collectNow(t, r, clk), catalog.PluginFailuresTotal)
	if len(got) != len(want) {
		t.Errorf("%d code series, want %d", len(got), len(want))
	}
	for k, v := range want {
		if got[k].value != v {
			t.Errorf("%s = %v, want %v", k, got[k].value, v)
		}
	}
}

// TestPluginFailureCodesWithoutList: a registry without the list of codes
// still counts codes, up to the spare room.
func TestPluginFailureCodesWithoutList(t *testing.T) {
	r, clk := newTestRegistry(t, func(o *Options) { o.Codes = nil })
	pl, bind := admitBind(t, r, emit.Shape{Policies: []emit.PolicyShape{pluginPolicy("a", "p", phase.OnRequestHeaders)}})
	defer bind.Release()
	pl.Policy("a").Plugin.Failures.Inc(0, "RZ-PLG-002")
	if got := mustGet(t, collectNow(t, r, clk), `ruralz_plugin_failures_total{code="RZ-PLG-002",policy="a"}`).value; got != 1 {
		t.Errorf("RZ-PLG-002 = %v, want 1", got)
	}
}

// TestGuestEventNames: a Policy counts its first 16 event names and
// refuses a 17th, across the reloads that keep it; a name's series starts
// with its first record, one of 0 included.
func TestGuestEventNames(t *testing.T) {
	r, clk := newTestRegistry(t, nil)
	shape := emit.Shape{Policies: []emit.PolicyShape{pluginPolicy("a", "p", phase.OnRequestHeaders), pluginPolicy("b", "p", phase.OnRequestHeaders)}}
	pl, first := admitBind(t, r, shape)
	events := pl.Policy("a").Plugin.GuestEvents
	if !events.Add(0, "zero", 0) {
		t.Fatal("the first name was refused")
	}
	if got := mustGet(t, collectNow(t, r, clk), `ruralz_plugin_guest_events_total{name="zero",policy="a"}`).value; got != 0 {
		t.Errorf("zero = %v, want 0", got)
	}
	for i := range guestEventNames - 1 {
		if !events.Add(stripe(i), fmt.Sprintf("n%d", i), 1) {
			t.Fatalf("name %d of %d was refused", i+2, guestEventNames)
		}
	}
	next, bind := admitBind(t, r, shape)
	first.Release()
	defer bind.Release()
	events = next.Policy("a").Plugin.GuestEvents
	if events.Add(0, "late", 1) {
		t.Errorf("name %d was counted", guestEventNames+1)
	}
	if !events.Add(0, "n0", 2) {
		t.Error("a name already counted was refused once the names ran out")
	}
	if !next.Policy("b").Plugin.GuestEvents.Add(0, "late", 1) {
		t.Error("another Policy's names used up this one's")
	}
	pts := familySeries(collectNow(t, r, clk), catalog.PluginGuestEventsTotal)
	if got := pts[`ruralz_plugin_guest_events_total{name="n0",policy="a"}`].value; got != 3 {
		t.Errorf("n0 = %v, want 3 over the reload", got)
	}
	if _, ok := pts[`ruralz_plugin_guest_events_total{name="late",policy="a"}`]; ok {
		t.Error("the refused name has a series")
	}
	if got := len(pts); got != guestEventNames+2 {
		t.Errorf("%d event series, want %d, b's one and the _overflow one", got, guestEventNames)
	}
}

// TestPluginFolding: Policies past a family's limit record into its
// _overflow, their events all into one series whatever their names, and
// Plugins past it share one memory series.
func TestPluginFolding(t *testing.T) {
	r, clk := newTestRegistry(t, func(o *Options) { o.Limits = Limits{CounterFamily: 1, HistogramFamily: 1} })
	pl, bind := admitBind(t, r, emit.Shape{Policies: []emit.PolicyShape{
		pluginPolicy("a", "x", phase.OnRequestHeaders), pluginPolicy("b", "y", phase.OnRequestHeaders), pluginPolicy("c", "z", phase.OnRequestHeaders),
	}})
	defer bind.Release()
	for _, name := range []string{"a", "b", "c"} {
		m := pl.Policy(name).Plugin
		m.CallDuration[phase.OnRequestHeaders].Record(0, 1)
		m.CallOverhead[phase.OnRequestHeaders].Record(0, 1)
		m.PoolWait.Record(0, 1)
		m.Failures.Inc(0, "RZ-PLG-001")
		m.Instances[emit.PluginIdle].Add(0, 1)
		m.GuestLogs[emit.GuestLogDropped].Add(0, 1)
		m.MemoryReserved.Add(0, 1)
		for i := range guestEventNames + 5 {
			if !m.GuestEvents.Add(stripe(i), fmt.Sprintf("n%d", i), 1) {
				t.Errorf("a folded Policy refused event name %d", i+1)
			}
		}
	}
	pts := collectNow(t, r, clk)
	for k, v := range map[string]float64{
		`ruralz_plugin_failures_total{code="RZ-PLG-001",policy="_overflow"}`:  3,
		`ruralz_plugin_pool_instances{policy="_overflow",state="idle"}`:       3,
		`ruralz_plugin_guest_logs_total{policy="_overflow",result="dropped"}`: 3,
		`ruralz_plugin_guest_events_total{name="_overflow",policy="_overflow"}`: 3 *
			(guestEventNames + 5),
		`ruralz_plugin_memory_reserved_bytes{plugin="x"}`:         1,
		`ruralz_plugin_memory_reserved_bytes{plugin="_overflow"}`: 2,
	} {
		if got := mustGet(t, pts, k).value; got != v {
			t.Errorf("%s = %v, want %v", k, got, v)
		}
	}
	for k, n := range map[string]uint64{
		`ruralz_plugin_call_duration_seconds{phase="onRequestHeaders",policy="a"}`:         1,
		`ruralz_plugin_call_duration_seconds{phase="onRequestHeaders",policy="_overflow"}`: 2,
		`ruralz_plugin_call_overhead_seconds{phase="onRequestHeaders",policy="_overflow"}`: 2,
		`ruralz_plugin_pool_wait_seconds{policy="_overflow"}`:                              2,
	} {
		if got := mustGet(t, pts, k).count; got != n {
			t.Errorf("%s count = %d, want %d", k, got, n)
		}
	}
	if got := len(familySeries(pts, catalog.PluginGuestEventsTotal)); got != 1 {
		t.Errorf("%d event series, want the one of _overflow", got)
	}
}

// TestPluginSeriesCounted: what a plugin Policy may come to export counts
// against the Revision from admission: every code and 16 event names.
func TestPluginSeriesCounted(t *testing.T) {
	r, _ := newTestRegistry(t, nil)
	fans := map[string]int{}
	for _, u := range decideShape(t, r, emit.Shape{Policies: []emit.PolicyShape{pluginPolicy("a", "p", phase.OnRequestHeaders)}}) {
		fans[u.fam.cat.Name] += u.series
	}
	for name, want := range map[string]int{
		catalog.PluginFailuresTotal:       len(pluginCodesOf(registeredCodes())),
		catalog.PluginGuestEventsTotal:    guestEventNames,
		catalog.PluginGuestLogsTotal:      emit.NumGuestLogResults,
		catalog.PluginPoolInstances:       emit.NumPluginStates,
		catalog.PluginMemoryReservedBytes: 1,
	} {
		if got := fans[name]; got != want {
			t.Errorf("%s admits %d series, want %d", name, got, want)
		}
	}
}

// TestPluginShapeErrors: a plugin Policy names its Plugin, no other type
// does, and a Plugin's name is a resource name.
func TestPluginShapeErrors(t *testing.T) {
	r, _ := newTestRegistry(t, nil)
	for name, p := range map[string]emit.PolicyShape{
		"a plugin Policy without a Plugin": {Name: "a", Type: typePlugin},
		"a headers Policy with a Plugin":   {Name: "a", Type: "headers", Plugin: "p"},
		"a reserved Plugin name":           {Name: "a", Type: typePlugin, Plugin: Overflow},
	} {
		if _, err := r.Admit(emit.Shape{Policies: []emit.PolicyShape{p}}); !errors.Is(err, ErrShape) {
			t.Errorf("%s: Admit err = %v, want ErrShape", name, err)
		}
	}
}

// TestOnCollect: the functions registered run in order before each
// collection, which exports what they set, and not for a reader that
// shares one.
func TestOnCollect(t *testing.T) {
	r, clk := newTestRegistry(t, nil)
	pl, bind := admitBind(t, r, emit.Shape{Policies: []emit.PolicyShape{pluginPolicy("a", "p", phase.OnRequestHeaders)}})
	defer bind.Release()
	idle := pl.Policy("a").Plugin.Instances[emit.PluginIdle]
	var runs []string
	r.OnCollect(func() { runs = append(runs, "first"); idle.Set(int64(len(runs))) })
	r.OnCollect(func() { runs = append(runs, "second"); idle.Add(0, 10) })
	const series = `ruralz_plugin_pool_instances{policy="a",state="idle"}`
	for _, want := range []float64{11, 13} {
		if got := mustGet(t, collectNow(t, r, clk), series).value; got != want {
			t.Errorf("idle = %v, want %v set by this collection", got, want)
		}
	}
	sm, err := r.Producer().Produce(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	r.Producer().Release(sm)
	if want := []string{"first", "second", "first", "second"}; !slices.Equal(runs, want) {
		t.Errorf("functions ran %v, want %v", runs, want)
	}
}

// TestPluginRecordingZeroAllocs: a Phase call's records allocate nothing.
func TestPluginRecordingZeroAllocs(t *testing.T) {
	r, _ := newTestRegistry(t, nil)
	pl, bind := admitBind(t, r, emit.Shape{Policies: []emit.PolicyShape{pluginPolicy("a", "p", phase.OnRequestHeaders)}})
	defer bind.Release()
	m := &pl.Policy("a").Plugin
	m.Failures.Inc(0, "RZ-PLG-001")
	m.GuestEvents.Add(0, "seen", 1)
	if n := testing.AllocsPerRun(1000, func() {
		m.PoolWait.Record(1, 1_000)
		m.CallDuration[phase.OnRequestHeaders].Record(1, 50_000)
		m.CallOverhead[phase.OnRequestHeaders].Record(1, 5_000)
		m.Failures.Inc(1, "RZ-PLG-001")
		m.GuestEvents.Add(1, "seen", 1)
		m.GuestLogs[emit.GuestLogWritten].Add(1, 1)
	}); n != 0 {
		t.Errorf("%v allocations per call, want 0", n)
	}
}
