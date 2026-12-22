// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package aggregate

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// namedRegistry returns a registry of Ruralz Control's families, every
// leader series exported, and what it logs.
func namedRegistry(t *testing.T, limits Limits) (*Registry, *clocktest.Fake, *bytes.Buffer) {
	t.Helper()
	var logs bytes.Buffer
	r, clk := newTestRegistry(t, func(o *Options) {
		o.Families, o.Limits = controlFamilies(), limits
		o.Logger = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	})
	return r, clk, &logs
}

// named returns a family's recorder.
func named(t *testing.T, r *Registry, name string, kind catalog.Kind) *Named {
	t.Helper()
	n, err := r.Named(name, kind)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// wantSeries checks that a family exports exactly the series of want, by
// their labels and values.
func wantSeries(t *testing.T, r *Registry, clk *clocktest.Fake, name string, want map[string]float64) {
	t.Helper()
	pts := familySeries(collectNow(t, r, clk), name)
	for labels, v := range want {
		if p, ok := pts[name+labels]; !ok || p.value != v {
			t.Errorf("%s%s = %v (exported %v), want %v", name, labels, p.value, ok, v)
		}
	}
	for key := range pts {
		if _, ok := want[strings.TrimPrefix(key, name)]; !ok {
			t.Errorf("%s is exported", key)
		}
	}
}

// TestNamedCounter: a label set exists from Ensure or its first record on,
// at 0 before its first event, until its resource is gone; a returning
// resource starts anew.
func TestNamedCounter(t *testing.T) {
	r, clk, logs := namedRegistry(t, Limits{})
	n := named(t, r, catalog.ControlRolloutsTotal, catalog.Counter)
	wantSeries(t, r, clk, catalog.ControlRolloutsTotal, nil)
	n.Ensure("edge", "failed")
	n.Add(2, "prod-eu", "complete")
	n.Ensure("prod-eu", "complete")
	n.Add(1, "prod-eu", "complete")
	wantSeries(t, r, clk, catalog.ControlRolloutsTotal, map[string]float64{
		`{cluster="edge",state="failed"}`: 0, `{cluster="prod-eu",state="complete"}`: 3,
	})
	first := mustGet(t, collectNow(t, r, clk), catalog.ControlRolloutsTotal+`{cluster="prod-eu",state="complete"}`).start

	n.Keep(func(values []string) bool { return values[0] == "edge" })
	wantSeries(t, r, clk, catalog.ControlRolloutsTotal, map[string]float64{`{cluster="edge",state="failed"}`: 0})
	n.Add(1, "prod-eu", "complete")
	if p := mustGet(t, collectNow(t, r, clk), catalog.ControlRolloutsTotal+`{cluster="prod-eu",state="complete"}`); p.value != 1 || !p.start.After(first) {
		t.Errorf("a returning Cluster = %v from %v, want 1 from after %v", p.value, p.start, first)
	}
	if logs.Len() != 0 {
		t.Errorf("logged %s", logs)
	}
}

// TestNamedCodes: a code this release does not register, as one a newer
// Node sends, counts under _unmatched.
func TestNamedCodes(t *testing.T) {
	r, clk, _ := namedRegistry(t, Limits{})
	n := named(t, r, catalog.ControlNacksTotal, catalog.Counter)
	n.Add(1, "prod-eu", "deterministic", "RZ-CFG-027")
	for _, code := range []string{"RZ-CFG-" + "999", "nonsense", Unmatched} {
		n.Add(1, "prod-eu", "transient", code)
	}
	wantSeries(t, r, clk, catalog.ControlNacksTotal, map[string]float64{
		`{cluster="prod-eu",code="RZ-CFG-027",kind="deterministic"}`: 1,
		`{cluster="prod-eu",code="_unmatched",kind="transient"}`:     3,
	})
}

// TestNamedGaugeAndHistogram: a gauge keeps its last value, a histogram its
// buckets and sum.
func TestNamedGaugeAndHistogram(t *testing.T) {
	r, clk, _ := namedRegistry(t, Limits{})
	g := named(t, r, catalog.ControlDriftNodes, catalog.Gauge)
	g.Set(3, "prod-eu", "laggard")
	g.Set(2, "prod-eu", "laggard")
	g.Ensure("prod-eu", "laggard")
	g.Set(-1, "prod-eu", "lkg")
	wantSeries(t, r, clk, catalog.ControlDriftNodes, map[string]float64{
		`{cluster="prod-eu",kind="laggard"}`: 2, `{cluster="prod-eu",kind="lkg"}`: -1,
	})
	h := named(t, r, catalog.ControlRolloutDurationSeconds, catalog.Histogram)
	h.Record(uint64(30*time.Second), "prod-eu", "all-at-once", "le100")
	h.Record(uint64(90*time.Second), "prod-eu", "all-at-once", "le100")
	h.Ensure("edge", "canary", "gt1000")
	pts := collectNow(t, r, clk)
	p := mustGet(t, pts, catalog.ControlRolloutDurationSeconds+`{cluster="prod-eu",size_class="le100",strategy="all-at-once"}`)
	if p.count != 2 || p.sum != 120 {
		t.Errorf("histogram count %d sum %v, want 2 and 120", p.count, p.sum)
	}
	// 30 s and 90 s fall into the buckets up to 30 and up to 120.
	want := make([]uint64, numBuckets)
	want[slices.Index(catalog.BoundsControl.Seconds(), 30)], want[slices.Index(catalog.BoundsControl.Seconds(), 120)] = 1, 1
	if !slices.Equal(p.buckets, want) {
		t.Errorf("buckets %v, want %v", p.buckets, want)
	}
	if p := mustGet(t, pts, catalog.ControlRolloutDurationSeconds+`{cluster="edge",size_class="gt1000",strategy="canary"}`); p.count != 0 || p.sum != 0 {
		t.Errorf("an ensured histogram holds %d observations", p.count)
	}
}

// TestNamedSeriesAreCounted: ruralz_telemetry_series counts named label
// sets, a histogram's as its 16 series.
func TestNamedSeriesAreCounted(t *testing.T) {
	r, clk, _ := namedRegistry(t, Limits{})
	live := func() float64 {
		return mustGet(t, collectNow(t, r, clk), catalog.TelemetrySeries+`{state="live"}`).value
	}
	before := live()
	named(t, r, catalog.ControlRolloutsTotal, catalog.Counter).Ensure("prod-eu", "failed")
	named(t, r, catalog.ControlRolloutDurationSeconds, catalog.Histogram).Ensure("prod-eu", "canary", "le100")
	if got := live() - before; got != 1+histSeries {
		t.Errorf("%v more series, want %d", got, 1+histSeries)
	}
}

// TestNamedRefusals: a label set the family cannot hold records nothing and
// is logged once.
func TestNamedRefusals(t *testing.T) {
	for name, values := range map[string][]string{
		"no value":                     nil,
		"a value too few":              {"prod-eu"},
		"a value too many":             {"prod-eu", "complete", "x"},
		"an empty Cluster":             {"", "complete"},
		"a value outside the states":   {"prod-eu", "pending"},
		"the separator of a set's key": {"prod\x00eu", "complete"},
	} {
		t.Run(name, func(t *testing.T) {
			r, clk, logs := namedRegistry(t, Limits{})
			n := named(t, r, catalog.ControlRolloutsTotal, catalog.Counter)
			n.Add(1, values...)
			n.Ensure(values...)
			wantSeries(t, r, clk, catalog.ControlRolloutsTotal, nil)
			if got := logs.String(); strings.Count(got, "metric label set not recorded") != 1 ||
				!strings.Contains(got, "metric="+catalog.ControlRolloutsTotal) || !strings.Contains(got, "label_values") {
				t.Errorf("logged %q, want one record naming the family", got)
			}
		})
	}
}

// TestNamedLimit: a family holds as many label sets as its admission limit,
// existing ones record on, and a dropped resource makes room.
func TestNamedLimit(t *testing.T) {
	r, clk, logs := namedRegistry(t, Limits{CounterFamily: 2, HistogramFamily: 1})
	g := named(t, r, catalog.ControlClusterNodes, catalog.Gauge)
	for i, c := range []string{"a", "b", "c", "d"} {
		g.Set(int64(i+1), c)
	}
	g.Set(9, "a")
	wantSeries(t, r, clk, catalog.ControlClusterNodes, map[string]float64{`{cluster="a"}`: 9, `{cluster="b"}`: 2})
	if got := logs.String(); strings.Count(got, "table_full") != 1 {
		t.Errorf("logged %q, want one table_full", got)
	}
	g.Keep(func(values []string) bool { return values[0] != "a" })
	g.Set(4, "d")
	wantSeries(t, r, clk, catalog.ControlClusterNodes, map[string]float64{`{cluster="b"}`: 2, `{cluster="d"}`: 4})
	h := named(t, r, catalog.ControlRolloutDurationSeconds, catalog.Histogram)
	h.Ensure("a", "canary", "le100")
	h.Record(1, "b", "canary", "le100")
	if pts := familySeries(collectNow(t, r, clk), catalog.ControlRolloutDurationSeconds); len(pts) != 1 {
		t.Errorf("%d histogram label sets, want the limit of 1", len(pts))
	}
}

// TestNamedRead: a gauge someone else holds is read at each collection,
// exactly the label sets that pass, in place of the stored ones.
func TestNamedRead(t *testing.T) {
	r, clk, _ := namedRegistry(t, Limits{CounterFamily: 3})
	g := named(t, r, catalog.ControlConnectedNodes, catalog.Gauge)
	g.Set(7, "stored")
	nodes := map[string]int64{"prod-eu": 2, "edge": 0}
	if err := g.Read(func(set func(v int64, values ...string)) {
		for c, v := range nodes {
			set(v, c)
		}
		set(1, "twice")
		set(5, "twice")
		set(1)
		set(1, "")
	}); err != nil {
		t.Fatal(err)
	}
	wantSeries(t, r, clk, catalog.ControlConnectedNodes, map[string]float64{
		`{cluster="prod-eu"}`: 2, `{cluster="edge"}`: 0, `{cluster="twice"}`: 5,
	})
	start := mustGet(t, collectNow(t, r, clk), catalog.ControlConnectedNodes+`{cluster="edge"}`).start
	if again := mustGet(t, collectNow(t, r, clk), catalog.ControlConnectedNodes+`{cluster="edge"}`).start; !again.Equal(start) {
		t.Error("a read gauge starts anew at every collection")
	}
	delete(nodes, "edge")
	nodes["a"], nodes["b"], nodes["c"] = 1, 1, 1
	if pts := familySeries(collectNow(t, r, clk), catalog.ControlConnectedNodes); len(pts) != 3 {
		t.Errorf("%d label sets, want the limit of 3", len(pts))
	}
	if err := g.Read(nil); err != nil {
		t.Fatal(err)
	}
	wantSeries(t, r, clk, catalog.ControlConnectedNodes, map[string]float64{`{cluster="stored"}`: 7})
	if err := named(t, r, catalog.ControlRolloutsTotal, catalog.Counter).Read(func(func(int64, ...string)) {}); !errors.Is(err, ErrNotNodeFamily) {
		t.Errorf("Read of a counter = %v, want ErrNotNodeFamily", err)
	}
}

// TestNamedLeaderOnly: a leader series is exported in a term alone, and
// every term starts without a label set.
func TestNamedLeaderOnly(t *testing.T) {
	r, clk := newTestRegistry(t, func(o *Options) {
		o.Families, o.LeaderOnly = controlFamilies(), catalog.ControlLeaderFamilies()
	})
	n := named(t, r, catalog.ControlRolloutsTotal, catalog.Counter)
	n.Add(4, "prod-eu", "failed")
	wantSeries(t, r, clk, catalog.ControlRolloutsTotal, nil)
	if err := r.Lead(catalog.ControlLeaderFamilies()...); err != nil {
		t.Fatal(err)
	}
	wantSeries(t, r, clk, catalog.ControlRolloutsTotal, nil)
	n.Ensure("prod-eu", "failed")
	n.Add(1, "prod-eu", "failed")
	first := mustGet(t, collectNow(t, r, clk), catalog.ControlRolloutsTotal+`{cluster="prod-eu",state="failed"}`)
	if first.value != 1 {
		t.Errorf("first term = %v, want 1", first.value)
	}
	if err := r.Unlead(catalog.ControlLeaderFamilies()...); err != nil {
		t.Fatal(err)
	}
	wantSeries(t, r, clk, catalog.ControlRolloutsTotal, nil)
	if err := r.Lead(catalog.ControlLeaderFamilies()...); err != nil {
		t.Fatal(err)
	}
	n.Ensure("prod-eu", "failed")
	if p := mustGet(t, collectNow(t, r, clk), catalog.ControlRolloutsTotal+`{cluster="prod-eu",state="failed"}`); p.value != 0 || !p.start.After(first.start) {
		t.Errorf("second term = %v from %v, want 0 from a later start", p.value, p.start)
	}
}

// TestNamedFamilies: Named serves the families that name a resource, of
// their kind, and those have no handles of enumerated label sets.
func TestNamedFamilies(t *testing.T) {
	r, _, _ := namedRegistry(t, Limits{})
	for _, f := range catalog.ControlFamilies() {
		n, err := r.Named(f.Name, f.Kind)
		if f.Class != catalog.ClassNamed {
			if n != nil || !errors.Is(err, ErrNotNodeFamily) {
				t.Errorf("Named(%s) = %v, want ErrNotNodeFamily", f.Name, err)
			}
			continue
		}
		if err != nil {
			t.Errorf("Named(%s) = %v", f.Name, err)
		}
		if _, err := r.Counter(f.Name, "prod-eu"); !errors.Is(err, ErrNotNodeFamily) {
			t.Errorf("Counter(%s) = %v, want ErrNotNodeFamily", f.Name, err)
		}
	}
	if _, err := r.Named("ruralz_control_missing_total", catalog.Counter); !errors.Is(err, ErrUnknownFamily) {
		t.Errorf("an unknown family = %v, want ErrUnknownFamily", err)
	}
	if _, err := r.Named(catalog.ControlRolloutsTotal, catalog.Gauge); !errors.Is(err, ErrNotNodeFamily) {
		t.Errorf("a counter as a gauge = %v, want ErrNotNodeFamily", err)
	}
	for name, labels := range map[string][]catalog.Label{
		"no label":             nil,
		"an enumeration first": {{Name: "kind", Values: []string{"a"}}, {Name: "cluster"}},
		"a code first":         {{Name: "code", Code: true}},
	} {
		bad := catalog.Family{Name: "ruralz_control_bad_total", Kind: catalog.Counter, Unit: "{x}", Labels: labels, Class: catalog.ClassNamed}
		if _, err := New(Options{Families: append(controlFamilies(), bad)}); !errors.Is(err, errCatalog) {
			t.Errorf("%s: New = %v, want errCatalog", name, err)
		}
	}
}

// TestNamedConcurrency records, drops and collects at once; the race
// detector finds an unguarded access.
func TestNamedConcurrency(t *testing.T) {
	r, clk, _ := namedRegistry(t, Limits{})
	n := named(t, r, catalog.ControlRolloutsTotal, catalog.Counter)
	h := named(t, r, catalog.ControlRolloutDurationSeconds, catalog.Histogram)
	var wg sync.WaitGroup
	for i := range 4 {
		wg.Go(func() {
			for range 200 {
				n.Add(1, fmt.Sprintf("c%d", i), "complete")
				h.Record(uint64(time.Second), "shared", "canary", "le100")
				if i == 0 {
					n.Keep(func(values []string) bool { return values[0] != "c3" })
				}
			}
		})
	}
	for range 20 {
		collectNow(t, r, clk)
	}
	wg.Wait()
	pts := collectNow(t, r, clk)
	if p := mustGet(t, pts, catalog.ControlRolloutsTotal+`{cluster="c1",state="complete"}`); p.value != 200 {
		t.Errorf("c1 = %v, want 200", p.value)
	}
	if p := mustGet(t, pts, catalog.ControlRolloutDurationSeconds+`{cluster="shared",size_class="le100",strategy="canary"}`); p.count != 800 || p.sum != 800 {
		t.Errorf("shared = %d observations of %v s, want 800 of 800", p.count, p.sum)
	}
}
