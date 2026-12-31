// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package conversion

import (
	"fmt"
	"time"

	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// Meter resolves the series of a metric registry.
type Meter interface {
	Counter(name string, values ...string) (emit.Counter, error)
	Histogram(name string, values ...string) (emit.Histogram, error)
}

// result is what became of a request, in the order of
// catalog.CRDConversionResults.
type result int

const (
	resultConverted result = iota
	resultRefused
	resultBusy
	resultFailed
	numResults
)

// Metrics are the series of the webhook (docs/architecture/10-observability.md
// "Control plane observability"). A nil Metrics records nothing.
type Metrics struct {
	conversions [numResults]emit.Counter
	duration    emit.Histogram
}

// NewMetrics resolves the series of the webhook.
func NewMetrics(m Meter) (*Metrics, error) {
	out := &Metrics{}
	var err error
	for i, name := range catalog.CRDConversionResults() {
		if out.conversions[i], err = m.Counter(catalog.ControlCRDConversionsTotal, name); err != nil {
			return nil, fmt.Errorf("conversion: %w", err)
		}
	}
	if out.duration, err = m.Histogram(catalog.ControlCRDConversionDurationSeconds); err != nil {
		return nil, fmt.Errorf("conversion: %w", err)
	}
	return out, nil
}

// answered records a request that got its answer after took.
func (m *Metrics) answered(r result, took time.Duration) {
	if m == nil {
		return
	}
	m.conversions[r].Add(0, 1)
	m.duration.Record(0, uint64(max(took, 0)))
}
