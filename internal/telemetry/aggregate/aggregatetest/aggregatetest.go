// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package aggregatetest reads what a metric registry exports, for the tests
// of the packages that record on one: OpenTelemetry's types stay in
// internal/telemetry (docs/adr/0018-telemetry-opentelemetry-prometheus-exporter.md).
package aggregatetest

import (
	"context"
	"fmt"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/ravindu-rev/ruralz/internal/telemetry/aggregate"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// Value returns the value of one series of a counter or gauge, and whether
// the registry exports it: name is the family's, and values are those of its
// labels in the order of the catalog. A collection within
// aggregate.ReuseWindow of the last one repeats it, so the caller moves the
// registry's clock first.
func Value(ctx context.Context, r *aggregate.Registry, name string, values ...string) (float64, bool, error) {
	f, ok := catalog.Lookup(name)
	if !ok || len(f.Labels) != len(values) {
		return 0, false, fmt.Errorf("aggregatetest: the catalog holds no family %s of %d labels", name, len(values))
	}
	labels := make([]attribute.KeyValue, len(values))
	for i, v := range values {
		labels[i] = attribute.String(f.Labels[i].Name, v)
	}
	series := attribute.NewSet(labels...)
	scopes, err := r.Producer().Produce(ctx)
	if err != nil {
		return 0, false, fmt.Errorf("aggregatetest: %w", err)
	}
	defer r.Producer().Release(scopes)
	for _, s := range scopes {
		for _, m := range s.Metrics {
			if m.Name != name {
				continue
			}
			switch data := m.Data.(type) {
			case metricdata.Sum[float64]:
				v, ok := at(data.DataPoints, series)
				return v, ok, nil
			case metricdata.Gauge[int64]:
				v, ok := at(data.DataPoints, series)
				return v, ok, nil
			default:
				return 0, false, fmt.Errorf("aggregatetest: %s is a %T, want a counter or a gauge", name, data)
			}
		}
	}
	return 0, false, nil
}

// at returns the value of a series among the points of its family.
func at[N int64 | float64](points []metricdata.DataPoint[N], series attribute.Set) (float64, bool) {
	for _, p := range points {
		if p.Attributes.Equals(&series) {
			return float64(p.Value), true
		}
	}
	return 0, false
}
