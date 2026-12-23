// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package aggregatetest

import (
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/telemetry/aggregate"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// TestValue reads the series of a counter and a gauge by their labels, and
// refuses what is neither or not in the catalog.
func TestValue(t *testing.T) {
	r, err := aggregate.New(aggregate.Options{
		Clock: clocktest.New(time.Date(2026, 10, 30, 12, 0, 0, 0, time.UTC)), Stripes: 1, Families: catalog.ControlFamilies(),
	})
	if err != nil {
		t.Fatal(err)
	}
	named := func(name string, kind catalog.Kind) *aggregate.Named {
		n, err := r.Named(name, kind)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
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
