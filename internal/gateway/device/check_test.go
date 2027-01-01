// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package device

import (
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/handler/handlertest"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/mqtt/packet"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// current is a Node with one snapshot.
type current struct{ s *snapshot.Snapshot }

func (c current) Active() *snapshot.Snapshot { return c.s }

// keeps is a Policy that keeps every device.
type keeps struct{}

func (keeps) Keeps(*filter.Grant, time.Time) filter.Standing { return filter.Kept }

// TestCheckAllocatesNothing: the look at a sign-in, which comes with every packet, takes no memory.
func TestCheckAllocatesNothing(t *testing.T) {
	snap := &snapshot.Snapshot{ConsumerDigests: map[string]snapshot.Digest{"sensor": {1}}}
	for _, name := range []string{"public", "meters", "devices"} {
		snap.Listeners = append(snap.Listeners, &snapshot.Listener{Name: name, MQTT: &snapshot.ListenerMQTT{Keeper: keeps{}, Digest: snapshot.Digest{2}}})
	}
	rec := handlertest.NewConn("devices", "192.0.2.7:50123")
	rec.MetricsV, rec.MQTTV = &emit.ListenerMetrics{}, snap.Listeners[2].MQTT
	l := newLink(&Server{o: Options{Snapshots: current{snap}, Clock: clocktest.New(time.Unix(0, 0))}}, rec)
	l.who = Verdict{Device: &ingress.Device{Identity: &filter.Identity{Consumer: &expr.Consumer{Name: "sensor"}}}, Consumer: snapshot.Digest{1}}
	if got := l.Check(); got != packet.Success {
		t.Fatalf("Check() = %s, want that the device goes on", got)
	}
	if n := testing.AllocsPerRun(100, func() { l.Check() }); n != 0 {
		t.Errorf("Check allocates %v times, want never", n)
	}
}
