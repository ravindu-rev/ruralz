// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package aggregatetest reads what a metric registry exports, for the tests
// of the packages that record on one: OpenTelemetry's types stay in
// internal/telemetry (docs/adr/0018-telemetry-opentelemetry-prometheus-exporter.md).
package aggregatetest

import (
	"context"
	"fmt"
	"strings"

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

// Series is one series that a registry exports.
type Series struct {
	Name string
	// Labels are the values of its labels, in the order of the catalog.
	Labels []string
	// Value is that of a counter or a gauge, and the sum of what a histogram has
	// recorded Count times.
	Value float64
	Count uint64
}

// Moved returns the series of the families whose names begin with prefix that
// are not at 0, in the order in which the registry exports them: what a request
// has moved, when nothing else has come before it. The caller moves the
// registry's clock before a second call, as for Value.
func Moved(ctx context.Context, r *aggregate.Registry, prefix string) ([]Series, error) {
	scopes, err := r.Producer().Produce(ctx)
	if err != nil {
		return nil, fmt.Errorf("aggregatetest: %w", err)
	}
	defer r.Producer().Release(scopes)
	var out []Series
	for _, s := range scopes {
		for _, m := range s.Metrics {
			if !strings.HasPrefix(m.Name, prefix) {
				continue
			}
			f, ok := catalog.Lookup(m.Name)
			if !ok {
				return nil, fmt.Errorf("aggregatetest: the catalog holds no family %s", m.Name)
			}
			switch data := m.Data.(type) {
			case metricdata.Sum[float64]:
				out = appendMoved(out, &f, data.DataPoints)
			case metricdata.Gauge[int64]:
				out = appendMoved(out, &f, data.DataPoints)
			case metricdata.Histogram[float64]:
				for _, p := range data.DataPoints {
					if p.Count > 0 {
						out = append(out, Series{Name: f.Name, Labels: labelsOf(&f, &p.Attributes), Value: p.Sum, Count: p.Count})
					}
				}
			default:
				return nil, fmt.Errorf("aggregatetest: %s is a %T", m.Name, data)
			}
		}
	}
	return out, nil
}

// appendMoved appends the points of f that are not at 0.
func appendMoved[N int64 | float64](out []Series, f *catalog.Family, points []metricdata.DataPoint[N]) []Series {
	for _, p := range points {
		if p.Value != 0 {
			out = append(out, Series{Name: f.Name, Labels: labelsOf(f, &p.Attributes), Value: float64(p.Value)})
		}
	}
	return out
}

// labelsOf returns the values of the labels of f in set, "" for one that is not
// there.
func labelsOf(f *catalog.Family, set *attribute.Set) []string {
	out := make([]string, len(f.Labels))
	for i, l := range f.Labels {
		v, _ := set.Value(attribute.Key(l.Name))
		out[i] = v.AsString()
	}
	return out
}
