// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package aggregate

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// controlFamilies are Ruralz Control's registry families.
func controlFamilies() []catalog.Family {
	return append(catalog.ProcessFamilies(), catalog.ControlFamilies()...)
}

// TestControlRegistry: a registry of Ruralz Control's families exports
// them and the shared ones, none of a Node's, and has no Node handles.
func TestControlRegistry(t *testing.T) {
	r, clk := newTestRegistry(t, func(o *Options) { o.Families = controlFamilies() })
	if r.Node() != nil {
		t.Error("a Control registry has Node handles")
	}
	applied, err := r.Counter(catalog.ControlConfigReloadsTotal, "applied")
	if err != nil {
		t.Fatal(err)
	}
	applied.Add(0, 2)
	commit, err := r.Histogram(catalog.ControlRaftCommitDurationSeconds)
	if err != nil {
		t.Fatal(err)
	}
	commit.Record(0, uint64(30*time.Millisecond))
	if err := r.GaugeFunc(catalog.ControlLeaderInfo, nil, func() int64 { return 1 }); err != nil {
		t.Fatal(err)
	}
	pts := collectNow(t, r, clk)
	for key, want := range map[string]float64{
		catalog.ControlConfigReloadsTotal + `{result="applied"}`: 2,
		catalog.ControlConfigReloadsTotal + `{result="refused"}`: 0,
		catalog.ControlLeaderInfo + `{}`:                         1,
		catalog.ControlLeaderContactAgeSeconds + `{}`:            0,
	} {
		if p := mustGet(t, pts, key); p.value != want {
			t.Errorf("%s = %v, want %v", key, p.value, want)
		}
	}
	if p := mustGet(t, pts, catalog.ControlRaftCommitDurationSeconds+`{}`); p.count != 1 {
		t.Errorf("commit histogram count = %d, want 1", p.count)
	}
	mustGet(t, pts, catalog.RuntimeGoroutines+`{}`)
	for key := range pts {
		if strings.HasPrefix(key, "ruralz_http_") || strings.HasPrefix(key, catalog.NodeDegradedInfo) || strings.HasPrefix(key, "ruralz_state_") {
			t.Errorf("a Control registry exports %s", key)
		}
	}
	if _, err := r.Counter(catalog.HTTPNodeResponsesTotal); !errors.Is(err, ErrUnknownFamily) {
		t.Errorf("a Node family = %v, want ErrUnknownFamily", err)
	}
	if _, err := r.Histogram(catalog.ControlConfigReloadsTotal, "applied"); !errors.Is(err, ErrNotNodeFamily) {
		t.Errorf("Histogram of a counter = %v, want ErrNotNodeFamily", err)
	}
}

// TestSetInfo keeps one series per info family, starting a new series
// when its labels change and removing it without values.
func TestSetInfo(t *testing.T) {
	r, clk := newTestRegistry(t, func(o *Options) { o.Families = controlFamilies() })
	if pts := familySeries(collectNow(t, r, clk), catalog.ControlConfigInfo); len(pts) != 0 {
		t.Errorf("an unset info family exports %v", pts)
	}
	if err := r.SetInfo(catalog.ControlConfigInfo, "sha256:aa"); err != nil {
		t.Fatal(err)
	}
	first := mustGet(t, collectNow(t, r, clk), catalog.ControlConfigInfo+`{digest="sha256:aa"}`)
	if err := r.SetInfo(catalog.ControlConfigInfo, "sha256:aa"); err != nil {
		t.Fatal(err)
	}
	if again := mustGet(t, collectNow(t, r, clk), catalog.ControlConfigInfo+`{digest="sha256:aa"}`); !again.start.Equal(first.start) {
		t.Error("setting the same digest restarted the series")
	}
	if err := r.SetInfo(catalog.ControlConfigInfo, "sha256:bb"); err != nil {
		t.Fatal(err)
	}
	pts := familySeries(collectNow(t, r, clk), catalog.ControlConfigInfo)
	if p, ok := pts[catalog.ControlConfigInfo+`{digest="sha256:bb"}`]; len(pts) != 1 || !ok || p.value != 1 || !p.start.After(first.start) {
		t.Errorf("after a change: %v", pts)
	}
	if err := r.SetInfo(catalog.ControlConfigInfo); err != nil {
		t.Fatal(err)
	}
	if pts := familySeries(collectNow(t, r, clk), catalog.ControlConfigInfo); len(pts) != 0 {
		t.Errorf("a removed info series exports %v", pts)
	}
	for name, values := range map[string][]string{"an empty value": {""}, "two values": {"a", "b"}} {
		if err := r.SetInfo(catalog.ControlConfigInfo, values...); !errors.Is(err, ErrLabelValues) {
			t.Errorf("%s: SetInfo = %v, want ErrLabelValues", name, err)
		}
	}
	if err := r.SetInfo(catalog.ControlLeaderInfo, "x"); !errors.Is(err, ErrNotNodeFamily) {
		t.Errorf("SetInfo of a plain gauge = %v, want ErrNotNodeFamily", err)
	}
}

// TestPartialGatewayFamiliesRefused: a family set holding some of the
// Gateway's Node-wide families but not all is a catalog error.
func TestPartialGatewayFamiliesRefused(t *testing.T) {
	f, _ := catalog.Lookup(catalog.HTTPNodeResponsesTotal)
	if _, err := New(Options{Families: append(controlFamilies(), f)}); !errors.Is(err, errCatalog) {
		t.Errorf("New = %v, want errCatalog", err)
	}
}

// TestLeaderOnlyFamilies: a leader-only family exports nothing outside a
// term; each Lead starts its series anew at 0 with the term's start time,
// and handles taken before keep recording into the current term.
func TestLeaderOnlyFamilies(t *testing.T) {
	r, clk := newTestRegistry(t, func(o *Options) {
		o.Families, o.LeaderOnly = controlFamilies(), catalog.ControlLeaderFamilies()
	})
	events, err := r.Counter(catalog.ControlAuditEventsTotal, "control.config.applied", "success")
	if err != nil {
		t.Fatal(err)
	}
	key := catalog.ControlAuditEventsTotal + `{action="control.config.applied",result="success"}`
	if pts := familySeries(collectNow(t, r, clk), catalog.ControlAuditEventsTotal); len(pts) != 0 {
		t.Fatalf("a follower exports %d leader series", len(pts))
	}
	events.Add(0, 5)
	if err := r.Lead(catalog.ControlLeaderFamilies()...); err != nil {
		t.Fatal(err)
	}
	termStart := clk.Now()
	events.Add(0, 2)
	p := mustGet(t, collectNow(t, r, clk), key)
	if p.value != 2 || !p.start.Equal(termStart) {
		t.Errorf("first term = %v from %v, want 2 from %v", p.value, p.start, termStart)
	}
	mustGet(t, collectNow(t, r, clk), catalog.ControlAuditExportLagEntries+`{}`)
	if err := r.Unlead(catalog.ControlLeaderFamilies()...); err != nil {
		t.Fatal(err)
	}
	if pts := familySeries(collectNow(t, r, clk), catalog.ControlAuditEventsTotal); len(pts) != 0 {
		t.Error("an ended term still exports")
	}
	if err := r.Lead(catalog.ControlAuditEventsTotal); err != nil {
		t.Fatal(err)
	}
	if p := mustGet(t, collectNow(t, r, clk), key); p.value != 0 || !p.start.After(termStart) {
		t.Errorf("second term = %v from %v, want 0 from a later start", p.value, p.start)
	}
	if err := r.Lead(catalog.ControlConfigInfo); !errors.Is(err, ErrNotNodeFamily) {
		t.Errorf("Lead of an info family = %v, want ErrNotNodeFamily", err)
	}
	if _, err := New(Options{Families: controlFamilies(), LeaderOnly: []string{"ruralz_control_missing_total"}}); !errors.Is(err, errCatalog) {
		t.Errorf("an unknown leader-only family = %v, want errCatalog", err)
	}
}
