// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package relay

import (
	"errors"
	"fmt"

	"github.com/ravindu-rev/ruralz/internal/signing"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// kindNames are the kind label values, in the order of the kinds.
func kindNames() []string { return catalog.RelayKinds() }

// metrics are the relay's series (docs/architecture/10-observability.md
// "Control plane observability").
type metrics struct {
	// requests and fetches hold a counter per kind and result.
	requests, fetches []map[string]emit.Counter
}

// newMetrics resolves the handles and exports the size of c.
func newMetrics(reg Meter, c *cache) (metrics, error) {
	resolve := func(name string, results []string) ([]map[string]emit.Counter, error) {
		var out []map[string]emit.Counter
		for _, k := range kindNames() {
			by := make(map[string]emit.Counter, len(results))
			for _, res := range results {
				h, err := reg.Counter(name, k, res)
				if err != nil {
					return nil, fmt.Errorf("relay: %w", err)
				}
				by[res] = h
			}
			out = append(out, by)
		}
		return out, nil
	}
	var m metrics
	var err error
	if m.requests, err = resolve(catalog.ControlRelayRequestsTotal, catalog.RelayRequestResults()); err != nil {
		return metrics{}, err
	}
	if m.fetches, err = resolve(catalog.ControlRelayFetchesTotal, catalog.RelayFetchResults()); err != nil {
		return metrics{}, err
	}
	if err := reg.GaugeFunc(catalog.ControlRelayCacheBytes, nil, c.bytes); err != nil {
		return metrics{}, fmt.Errorf("relay: %w", err)
	}
	return m, nil
}

// fetched counts one registry request by its result.
func (m metrics) fetched(k kind, err error) {
	result := "unavailable"
	switch {
	case err == nil:
		result = "fetched"
	case errors.Is(err, errNotAllowed), errors.Is(err, signing.ErrDenied):
		result = "denied"
	case errors.Is(err, signing.ErrNotFound):
		result = "not_found"
	case errors.Is(err, signing.ErrMismatch), errors.Is(err, signing.ErrTooLarge):
		result = "invalid"
	}
	m.fetches[k][result].Add(0, 1)
}

// served counts one request of a Node by the HTTP status it got.
func (m metrics) served(k kind, status int) {
	result := "failed"
	switch {
	case status < 400:
		result = "served"
	case status < 500:
		result = "refused"
	}
	m.requests[k][result].Add(0, 1)
}
