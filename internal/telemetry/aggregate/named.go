// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package aggregate

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// Named records into a family of class catalog.ClassNamed, whose label sets
// name a resource of Ruralz Control's, such as the Cluster of
// ruralz_control_rollouts_total{cluster,state}: a label set exists from
// Ensure or its first record on until Keep drops it, as when its Cluster is
// gone. Its records are rare, so each takes the registry's mutex.
//
// Values are the label values in catalog order. A code that is not
// registered, as one a newer Node sends, records under _unmatched. A label
// set with an empty name or a value outside its enumeration, and one past
// the family's limit of label sets, records nothing; the first is logged
// at DEBUG.
//
// A leader-only family starts every term without a label set, and what is
// recorded between two terms is not exported.
type Named struct {
	r *Registry
	f *family
}

// dropLabelValues is a reason a named label set is not recorded, beside
// those of a code label.
const dropLabelValues = "label_values"

// namedSep separates the values in the key of a label set; no label value
// holds it.
const namedSep = "\x00"

// namedSet is one label set of a named family: a counter's count, a
// gauge's value or a histogram's buckets and sum.
type namedSet struct {
	values []string
	attrs  attribute.Set
	start  time.Time
	count  uint64
	value  int64
	hist   *[histWords]uint64
}

// GaugeReader passes the label sets of a named gauge, and their values, to
// set.
type GaugeReader func(set func(v int64, values ...string))

// Named returns the recorder of a family of class catalog.ClassNamed and
// of the given kind.
func (r *Registry) Named(name string, kind catalog.Kind) (*Named, error) {
	f := r.byName[name]
	if f == nil {
		return nil, fmt.Errorf("%w: %s", ErrUnknownFamily, name)
	}
	if f.layout != layoutNamed || f.cat.Kind != kind {
		return nil, fmt.Errorf("%w: %s names no resource, or is of another kind", ErrNotNodeFamily, name)
	}
	return &Named{r: r, f: f}, nil
}

// Ensure creates the label set of values at 0, unless it exists: an alert
// rule reads the increase of a counter only from a series that existed
// before.
func (n *Named) Ensure(values ...string) {
	n.r.mu.Lock()
	defer n.r.mu.Unlock()
	n.set(values)
}

// Add adds v to a counter.
func (n *Named) Add(v uint64, values ...string) {
	n.r.mu.Lock()
	defer n.r.mu.Unlock()
	if s := n.set(values); s != nil {
		s.count += v
	}
}

// Set sets a gauge.
func (n *Named) Set(v int64, values ...string) {
	n.r.mu.Lock()
	defer n.r.mu.Unlock()
	if s := n.set(values); s != nil {
		s.value = v
	}
}

// Record adds an observation to a histogram, in the integer unit of
// emit.Histogram: nanoseconds for a histogram of seconds.
func (n *Named) Record(v uint64, values ...string) {
	n.r.mu.Lock()
	defer n.r.mu.Unlock()
	if s := n.set(values); s != nil && s.hist != nil {
		s.hist[n.f.bounds.bucket(v)]++
		s.hist[sumWord] += n.f.bounds.sumUnits(v)
	}
}

// Keep drops every label set for whose values keep returns false. keep must
// not call the registry.
func (n *Named) Keep(keep func(values []string) bool) {
	n.r.mu.Lock()
	defer n.r.mu.Unlock()
	maps.DeleteFunc(n.f.named, func(_ string, s *namedSet) bool { return !keep(s.values) })
}

// Read makes a gauge export, at each collection, exactly the label sets
// read passes to set instead of those Set stored, so that a gauge someone
// else holds needs no record of its own. read runs at every collection: it
// must be fast, must not block and must not call the registry. A nil read
// exports the stored label sets again.
func (n *Named) Read(read GaugeReader) error {
	if !n.f.gauge {
		return fmt.Errorf("%w: %s is not a gauge", ErrNotNodeFamily, n.f.cat.Name)
	}
	n.r.mu.Lock()
	defer n.r.mu.Unlock()
	n.f.read = read
	return nil
}

// set returns the label set of values, creating it, or nil when the family
// records none for them; r.mu is held.
func (n *Named) set(values []string) *namedSet {
	key := strings.Join(values, namedSep)
	if s := n.f.named[key]; s != nil {
		return s
	}
	values, ok := n.r.namedValues(n.f, values)
	if !ok {
		n.drop(values, dropLabelValues)
		return nil
	}
	key = strings.Join(values, namedSep)
	if s := n.f.named[key]; s != nil {
		return s
	}
	if len(n.f.named) >= n.r.namedLimit(n.f) {
		n.drop(values, dropTableFull)
		return nil
	}
	s := &namedSet{values: values, attrs: n.f.namedAttrs(values), start: n.r.clk.Now()}
	if n.f.hist {
		s.hist = new([histWords]uint64)
	}
	if n.f.named == nil {
		n.f.named = map[string]*namedSet{}
	}
	n.f.named[key] = s
	return s
}

// namedLimit is the number of label sets a named family may hold.
func (r *Registry) namedLimit(f *family) int {
	if f.hist {
		return r.limits.HistogramFamily
	}
	return r.limits.CounterFamily
}

// namedValues returns a copy of values as the family records them, a code
// that is not registered as Unmatched, and false when they are no label
// set of it.
func (r *Registry) namedValues(f *family, values []string) ([]string, bool) {
	out := slices.Clone(values)
	if len(out) != len(f.cat.Labels) {
		return out, false
	}
	for i, l := range f.cat.Labels {
		switch {
		case out[i] == "", strings.Contains(out[i], namedSep), l.Values != nil && !slices.Contains(l.Values, out[i]):
			return out, false
		case l.Code && !r.validCode(out[i]):
			out[i] = Unmatched
		}
	}
	return out, true
}

// namedAttrs returns the attributes of a label set.
func (f *family) namedAttrs(values []string) attribute.Set {
	kv := make([]attribute.KeyValue, len(values))
	for i, v := range values {
		kv[i] = attribute.String(f.cat.Labels[i].Name, v)
	}
	return attribute.NewSet(kv...)
}

// drop logs the first label set of the family that is not recorded; r.mu
// is held.
func (n *Named) drop(values []string, reason string) {
	if n.r.logger == nil || n.f.dropped {
		return
	}
	n.f.dropped = true
	n.r.logger.LogAttrs(context.Background(), slog.LevelDebug, "metric label set not recorded",
		slog.String(catalog.KeyMetric, n.f.cat.Name), slog.String(catalog.KeyReason, reason+": "+strings.Join(values, ", ")))
}

// namedSets copies the stored label sets of a named family in the order of
// their values; r.mu is held.
func (f *family) namedSets() []namedSet {
	if len(f.named) == 0 || f.read != nil {
		return nil
	}
	out := make([]namedSet, 0, len(f.named))
	for _, k := range slices.Sorted(maps.Keys(f.named)) {
		s := *f.named[k]
		if s.hist != nil {
			h := *s.hist
			s.hist = &h
		}
		out = append(out, s)
	}
	return out
}

// readSets returns the label sets a reader passes, in the order of their
// values; the last value of a label set passed twice counts.
func (r *Registry) readSets(f *family, read GaugeReader) []namedSet {
	sets := map[string]*namedSet{}
	read(func(v int64, values ...string) {
		values, ok := r.namedValues(f, values)
		if !ok {
			return
		}
		key := strings.Join(values, namedSep)
		if s := sets[key]; s != nil {
			s.value = v
			return
		}
		if len(sets) < r.namedLimit(f) {
			sets[key] = &namedSet{values: values, attrs: f.namedAttrs(values), start: r.start, value: v}
		}
	})
	out := make([]namedSet, 0, len(sets))
	for _, k := range slices.Sorted(maps.Keys(sets)) {
		out = append(out, *sets[k])
	}
	return out
}

// collectNamed appends the data points of a named family.
func (r *Registry) collectNamed(c *collection, f *family, fd *famData, snap famSnap, now time.Time, sc *seriesCount) {
	sets := snap.named
	if snap.read != nil {
		sets = r.readSets(f, snap.read)
	}
	for i := range sets {
		s := &sets[i]
		switch {
		case f.hist:
			at := len(c.buckets)
			count := uint64(0)
			for _, v := range s.hist[:numBuckets] {
				c.buckets = append(c.buckets, v)
				count += v
			}
			fd.hists = append(fd.hists, metricdata.HistogramDataPoint[float64]{
				Attributes: s.attrs, StartTime: s.start, Time: now, Count: count, Bounds: f.bounds.floats,
				BucketCounts: c.buckets[at:len(c.buckets):len(c.buckets)], Sum: float64(s.hist[sumWord]) / f.bounds.sumDiv,
			})
		case f.gauge:
			fd.gauges = append(fd.gauges, metricdata.DataPoint[int64]{Attributes: s.attrs, StartTime: s.start, Time: now, Value: s.value})
		default:
			fd.sums = append(fd.sums, metricdata.DataPoint[float64]{Attributes: s.attrs, StartTime: s.start, Time: now, Value: float64(s.count)})
		}
		sc.add(false, f.seriesPerSet())
	}
}

// checkNamed verifies a named family: its first label names the resource.
func (f *family) checkNamed() error {
	if len(f.cat.Labels) == 0 || f.cat.Labels[0].Code || f.cat.Labels[0].Values != nil {
		return fmt.Errorf("%w: %s does not start with the name of a resource", errCatalog, f.cat.Name)
	}
	return nil
}
