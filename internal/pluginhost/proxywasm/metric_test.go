// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package proxywasm

import (
	"strconv"
	"strings"
	"testing"
)

// define returns the number of a metric that has to be definable.
func define(t *testing.T, m *Metrics, kind uint32, name string) uint32 {
	t.Helper()
	id, st := m.Define(kind, []byte(name))
	if st != StatusOK || id == 0 {
		t.Fatalf("Define(%d, %q) = %d, %d, want a number and OK", kind, name, id, st)
	}
	return id
}

// TestMetricsDefine gives one metric one number, and two types under one name two.
func TestMetricsDefine(t *testing.T) {
	var m Metrics
	counter := define(t, &m, MetricCounter, "n")
	if again := define(t, &m, MetricCounter, "n"); again != counter {
		t.Errorf("a second definition has the number %d, want %d", again, counter)
	}
	if gauge := define(t, &m, MetricGauge, "n"); gauge == counter {
		t.Errorf("a gauge has the number %d of the counter of its name", gauge)
	}
	if _, st := m.Define(MetricHistogram+1, []byte("n")); st != StatusBadArgument {
		t.Errorf("Define() of an unknown type = %d, want a bad argument", st)
	}
	if _, st := m.Define(MetricCounter, make([]byte, metricNameBytes+1)); st != StatusBadArgument {
		t.Errorf("Define() of a name past the limit = %d, want a bad argument", st)
	}
}

// TestMetricsDefinitionsLimit refuses the metric past the limit, and none that is
// there.
func TestMetricsDefinitionsLimit(t *testing.T) {
	var m Metrics
	for i := range MetricDefinitions {
		define(t, &m, MetricCounter, strconv.Itoa(i))
	}
	if _, st := m.Define(MetricCounter, []byte("one more")); st != StatusBadArgument {
		t.Errorf("Define() past the limit = %d, want a bad argument", st)
	}
	define(t, &m, MetricCounter, "0")
}

// TestMetricsCounter adds to a counter, which never goes down.
func TestMetricsCounter(t *testing.T) {
	var m Metrics
	id := define(t, &m, MetricCounter, "n")
	if name, counted, st := m.Increment(id, 3); name != "n" || counted != 3 || st != StatusOK {
		t.Errorf("Increment(3) = %q, %d, %d, want n, 3, OK", name, counted, st)
	}
	for _, delta := range []int64{0, -1} {
		if _, counted, st := m.Increment(id, delta); counted != 0 || st != StatusBadArgument {
			t.Errorf("Increment(%d) of a counter = %d, %d, want a bad argument", delta, counted, st)
		}
	}
	if name, counted, st := m.Record(id, 4); name != "n" || counted != 4 || st != StatusOK {
		t.Errorf("Record(4) = %q, %d, %d, want n, 4, OK", name, counted, st)
	}
	if v, st := m.Get(id); v != 7 || st != StatusOK {
		t.Errorf("Get() = %d, %d, want 7, OK", v, st)
	}
}

// TestMetricsGauge moves a gauge both ways, and none of it counts.
func TestMetricsGauge(t *testing.T) {
	var m Metrics
	id := define(t, &m, MetricGauge, "g")
	if _, counted, st := m.Record(id, 5); counted != 0 || st != StatusOK {
		t.Errorf("Record() of a gauge = %d, %d, want 0, OK", counted, st)
	}
	if _, counted, st := m.Increment(id, -2); counted != 0 || st != StatusOK {
		t.Errorf("Increment() of a gauge = %d, %d, want 0, OK", counted, st)
	}
	if v, _ := m.Get(id); v != 3 {
		t.Errorf("Get() = %d, want 3", v)
	}
}

// TestMetricsHistogram takes the values of a histogram and gives none back.
func TestMetricsHistogram(t *testing.T) {
	var m Metrics
	id := define(t, &m, MetricHistogram, "h")
	if _, counted, st := m.Record(id, 5); counted != 0 || st != StatusOK {
		t.Errorf("Record() of a histogram = %d, %d, want 0, OK", counted, st)
	}
	if _, _, st := m.Increment(id, 1); st != StatusBadArgument {
		t.Errorf("Increment() of a histogram = %d, want a bad argument", st)
	}
	if _, st := m.Get(id); st != StatusBadArgument {
		t.Errorf("Get() of a histogram = %d, want a bad argument", st)
	}
}

// TestMetricsUnknownNumber finds no metric for a number that none has.
func TestMetricsUnknownNumber(t *testing.T) {
	var m Metrics
	define(t, &m, MetricCounter, "n")
	for _, id := range []uint32{0, 2, 1 << 31} {
		_, _, inc := m.Increment(id, 1)
		_, _, rec := m.Record(id, 1)
		_, get := m.Get(id)
		if inc != StatusNotFound || rec != StatusNotFound || get != StatusNotFound {
			t.Errorf("the number %d answers %d, %d and %d, want not found", id, inc, rec, get)
		}
	}
}

// TestEventName turns the name of a filter's counter into one that the Node
// exports.
func TestEventName(t *testing.T) {
	for name, want := range map[string]string{
		"requests":                             "requests",
		"waf_filter.tx.Total":                  "waf_filter_tx_total",
		"0count":                               "m_0count",
		"_count":                               "m__count",
		"-":                                    "m__",
		"":                                     "m_",
		strings.Repeat("a", 40):                strings.Repeat("a", 32),
		strings.Repeat("9", 40):                "m_" + strings.Repeat("9", 30),
		"waf_filter.tx.interruptions_ruleid=1": "waf_filter_tx_interruptions_rule",
	} {
		if got := EventName(name); got != want {
			t.Errorf("EventName(%q) = %q, want %q", name, got, want)
		}
	}
}
