// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package listener

import (
	"slices"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// TestListenerWithoutMetrics checks that a listener compiled without handles gets one for
// whatever may be counted under its name, devices and the messages of an event source
// included.
func TestListenerWithoutMetrics(t *testing.T) {
	m := metricsOf(httpListener("web", 0))
	for _, h := range []any{m.Requests, m.GatewayDuration, m.RequestBody, m.ResponseBody, m.Active, m.TLSHandshake, m.Source.Holds, m.Source.Held, m.Source.Paused, m.Source.HoldExpiries} {
		if h == nil {
			t.Errorf("a handle is missing of %+v", m)
		}
	}
	if slices.Contains(m.Source.Messages[:], emit.Counter(nil)) || slices.Contains(m.Devices.Messages[:], emit.Counter(nil)) {
		t.Errorf("a result of messages has no handle in %+v", m)
	}
}
