// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package proxywasm

import "sync"

// The types of a metric.
const (
	MetricCounter uint32 = iota
	MetricGauge
	MetricHistogram
)

// MetricDefinitions is the most metrics that the filters of one pool define
// (docs/architecture/05-wasm-plugin-system.md "proxy-wasm adapter", Limits; a
// target).
const MetricDefinitions = 1_000

// metricNameBytes is the longest name that a filter gives a metric.
const metricNameBytes = 1 << 10

// Metrics are the metrics that the instances of one pool define. The zero value is
// empty and ready for use by several goroutines.
type Metrics struct {
	mu   sync.Mutex
	list []metric
	ids  map[metricKey]uint32
}

// metricKey names a metric: two types under one name are two metrics.
type metricKey struct {
	kind uint32
	name string
}

// metric is a metric and what it holds: the total of a counter or the value of a
// gauge. What a histogram records nobody reads.
type metric struct {
	kind  uint32
	name  string
	value uint64
}

// Define returns the number of the metric of a type and a name, the same one for
// every instance that defines it. A type that is none, a name longer than 1 KiB
// and a metric past MetricDefinitions are StatusBadArgument.
func (m *Metrics) Define(kind uint32, name []byte) (id uint32, status int32) {
	if kind > MetricHistogram || len(name) > metricNameBytes {
		return 0, StatusBadArgument
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	k := metricKey{kind: kind, name: string(name)}
	if id, ok := m.ids[k]; ok {
		return id, StatusOK
	}
	if len(m.list) >= MetricDefinitions {
		return 0, StatusBadArgument
	}
	if m.ids == nil {
		m.ids = map[metricKey]uint32{}
	}
	m.list = append(m.list, metric{kind: k.kind, name: k.name})
	id = uint32(len(m.list)) //nolint:gosec // G115: MetricDefinitions bounds the list.
	m.ids[k] = id
	return id, StatusOK
}

// at returns the metric of a number. Callers hold m.mu.
func (m *Metrics) at(id uint32) *metric {
	if id == 0 || int64(id) > int64(len(m.list)) {
		return nil
	}
	return &m.list[id-1]
}

// Increment changes a counter or a gauge by delta. A counter only grows, so a
// delta that is not above 0 is StatusBadArgument for it, and so is any for a
// histogram; a number that no metric has is StatusNotFound. counted is what the
// change adds to the counter called name, 0 for another metric.
func (m *Metrics) Increment(id uint32, delta int64) (name string, counted uint64, status int32) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t := m.at(id)
	switch {
	case t == nil:
		return "", 0, StatusNotFound
	case t.kind == MetricGauge:
		t.value += uint64(delta) //nolint:gosec // G115: a gauge moves both ways in two's complement.
		return t.name, 0, StatusOK
	case t.kind == MetricCounter && delta > 0:
		t.value += uint64(delta)
		return t.name, uint64(delta), StatusOK
	default:
		return "", 0, StatusBadArgument
	}
}

// Record sets a gauge, adds to a counter and gives a histogram one value. A number
// that no metric has is StatusNotFound. counted is what it adds to the counter
// called name, 0 for another metric.
func (m *Metrics) Record(id uint32, value uint64) (name string, counted uint64, status int32) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t := m.at(id)
	switch {
	case t == nil:
		return "", 0, StatusNotFound
	case t.kind == MetricCounter:
		t.value += value
		return t.name, value, StatusOK
	case t.kind == MetricGauge:
		t.value = value
	default:
	}
	return t.name, 0, StatusOK
}

// Get returns the total of a counter or the value of a gauge. A histogram has none:
// StatusBadArgument. A number that no metric has is StatusNotFound.
func (m *Metrics) Get(id uint32) (value uint64, status int32) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t := m.at(id)
	switch {
	case t == nil:
		return 0, StatusNotFound
	case t.kind == MetricHistogram:
		return 0, StatusBadArgument
	default:
		return t.value, StatusOK
	}
}

// eventNameBytes is the longest name of a guest event
// (docs/architecture/05-wasm-plugin-system.md "Host Function rules", Metrics).
const eventNameBytes = 32

// EventName returns the guest event under which a Node counts the counter that a
// filter calls name: letters in lower case, "_" for whatever else is no letter or
// digit, "m_" before a name that does not start with a letter, and no more than 32
// bytes. Counters of one event add up.
func EventName(name string) string {
	b := make([]byte, 0, eventNameBytes)
	for i := 0; i < len(name) && len(b) < eventNameBytes; i++ {
		c := name[i]
		switch {
		case 'A' <= c && c <= 'Z':
			c += 'a' - 'A'
		case 'a' <= c && c <= 'z':
		case '0' <= c && c <= '9':
		default:
			c = '_'
		}
		if i == 0 && (c < 'a' || c > 'z') {
			b = append(b, 'm', '_')
		}
		b = append(b, c)
	}
	if len(b) == 0 {
		return "m_"
	}
	return string(b)
}
