// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package aggregatetest

import (
	"reflect"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/telemetry/aggregate"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// controlRegistry returns a registry of the families of Ruralz Control, its clock
// and what returns the family name.
func controlRegistry(t *testing.T) (*aggregate.Registry, *clocktest.Fake, func(name string, kind catalog.Kind) *aggregate.Named) {
	t.Helper()
	clk := clocktest.New(time.Date(2026, 10, 30, 12, 0, 0, 0, time.UTC))
	r, err := aggregate.New(aggregate.Options{Clock: clk, Stripes: 1, Families: catalog.ControlFamilies()})
	if err != nil {
		t.Fatal(err)
	}
	return r, clk, func(name string, kind catalog.Kind) *aggregate.Named {
		t.Helper()
		n, err := r.Named(name, kind)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
}

// TestValue reads the series of a counter and a gauge by their labels, and
// refuses what is neither or not in the catalog.
func TestValue(t *testing.T) {
	r, _, named := controlRegistry(t)
	named(catalog.ControlRolloutsTotal, catalog.Counter).Add(2, "prod-eu", "complete")
	named(catalog.ControlClusterNodes, catalog.Gauge).Set(3, "prod-eu")
	took := []string{"prod-eu", catalog.RolloutStrategies()[0], catalog.RolloutSizeClasses()[0]}
	named(catalog.ControlRolloutDurationSeconds, catalog.Histogram).Ensure(took...)
	for _, tt := range []struct {
		name   string
		family string
		values []string
		want   float64
		ok     bool
		err    bool
	}{
		{"a counter", catalog.ControlRolloutsTotal, []string{"prod-eu", "complete"}, 2, true, false},
		{"another series of the family", catalog.ControlRolloutsTotal, []string{"prod-eu", "failed"}, 0, false, false},
		{"a gauge", catalog.ControlClusterNodes, []string{"prod-eu"}, 3, true, false},
		{"a family without a series", catalog.ControlNacksTotal, []string{"prod-eu", "RZ-CFG-026", "transient"}, 0, false, false},
		{"a histogram", catalog.ControlRolloutDurationSeconds, took, 0, false, true},
		{"too few labels", catalog.ControlRolloutsTotal, []string{"prod-eu"}, 0, false, true},
		{"no family of the catalog", "ruralz_control_unknown", nil, 0, false, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, ok, err := Value(t.Context(), r, tt.family, tt.values...)
			if got != tt.want || ok != tt.ok || (err != nil) != tt.err {
				t.Errorf("Value = %v, %v, %v; want %v, %v and an error: %v", got, ok, err, tt.want, tt.ok, tt.err)
			}
		})
	}
}

// TestMoved: the list has each series of the families asked for that is not at 0,
// with its labels in the order of the catalog, and nothing of the others.
func TestMoved(t *testing.T) {
	r, clk, named := controlRegistry(t)
	moved := func(prefix string, want ...Series) {
		t.Helper()
		clk.Advance(aggregate.ReuseWindow)
		if got, err := Moved(t.Context(), r, prefix); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("Moved(%q) = %+v, %v; want %+v", prefix, got, err, want)
		}
	}
	rollouts, durations := named(catalog.ControlRolloutsTotal, catalog.Counter), named(catalog.ControlRolloutDurationSeconds, catalog.Histogram)
	took := []string{"prod-eu", catalog.RolloutStrategies()[0], catalog.RolloutSizeClasses()[0]}
	rollouts.Add(0, "prod-eu", "failed")
	durations.Ensure(took...)
	moved(catalog.ControlRolloutsTotal)
	moved(catalog.ControlRolloutDurationSeconds)

	rollouts.Add(2, "prod-eu", "complete")
	durations.Record(uint64(1500*time.Millisecond), took...)
	durations.Record(uint64(2*time.Second), took...)
	named(catalog.ControlClusterNodes, catalog.Gauge).Set(3, "prod-eu")
	count := Series{Name: catalog.ControlRolloutsTotal, Labels: []string{"prod-eu", "complete"}, Value: 2}
	timed := Series{Name: catalog.ControlRolloutDurationSeconds, Labels: took, Value: 3.5, Count: 2}
	moved(catalog.ControlRolloutsTotal, count)
	moved(catalog.ControlRolloutDurationSeconds, timed)
	moved(catalog.ControlClusterNodes, Series{Name: catalog.ControlClusterNodes, Labels: []string{"prod-eu"}, Value: 3})
	moved("ruralz_ai_")
}
