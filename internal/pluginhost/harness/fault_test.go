// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package harness

import (
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
	ht "github.com/ravindu-rev/ruralz/internal/pluginhost/pluginhosttest"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestHostFault checks a panic on a goroutine of the host, that of the timer of a filter:
// it goes on in Close, on the goroutine of the command that runs the Plugin
// (docs/architecture/03-data-plane.md "Goroutines").
func TestHostFault(t *testing.T) {
	const setPeriod, period = "proxy_set_tick_period_milliseconds", 100 * time.Millisecond
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	base := clocktest.New(start)
	clk := goroutinetest.NewClock(base)
	g := ht.NewFilter("0.2.1", setPeriod)
	g.On("proxy_on_configure", nil, g.Drop(setPeriod, int(period.Milliseconds())), ht.I32Const(1))
	g.On("proxy_on_tick", nil)
	g.On("proxy_on_request_headers", nil, ht.I32Const(0))
	p, err := Load(t.Context(), Options{
		Clock: NewClock(start, clk), Binary: g.Encode(),
		Spec: v1alpha1.PluginSpec{
			ABI: v1alpha1.PluginABIProxyWasm, Phases: []v1alpha1.Phase{v1alpha1.PhaseOnRequestHeaders},
			Capabilities: []v1alpha1.Capability{v1alpha1.CapabilityClockRead},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := base.BlockUntilDue(t.Context(), start.Add(period)); err != nil {
		t.Fatal(err)
	}
	clk.BreakWait()
	base.Advance(period) // The timer of the tick after this one breaks.
	for deadline := time.After(10 * time.Second); clk.Broken(); {
		select {
		case <-deadline:
			t.Fatal("no timer follows the tick")
		case <-time.After(time.Millisecond):
		}
	}
	goroutinetest.Check(t, goroutinetest.Caught(p.Close))
}
