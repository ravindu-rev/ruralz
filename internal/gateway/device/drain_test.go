// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package device_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/gateway/device"
	"github.com/ravindu-rev/ruralz/internal/gateway/device/devicetest"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/mqtt/packet"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// unavailable is the CONNACK of a Node that takes no device, with its code.
func unavailable(v packet.Version, code string) string {
	if v == v311 {
		return "CONNACK 0x03"
	}
	if code != "" {
		return "CONNACK 0x88 " + code
	}
	return "CONNACK 0x88"
}

// TestDrain covers docs/operations/02-zero-downtime-upgrades-and-hot-reload.md "Drain timeline defaults" for
// devices: each connection hears of the Drain at a time of its own within the jitter window, and a device that
// connects meanwhile goes to another Node.
func TestDrain(t *testing.T) {
	each(t, "", func(t *testing.T, r *rig, v packet.Version) {
		const window = 10 * time.Second
		devices := make([]*devicetest.Device, 8)
		for i := range devices {
			devices[i] = r.open(v, devicetest.Named(fmt.Sprint(i)))
		}
		r.srv.Drain()
		r.streams.Drain(window)
		late := r.dial(v, first)
		late.Connect(devicetest.As("sensor", ""), devicetest.Named("late"))
		r.hears(late, unavailable(v, "RZ-RT-016"), devicetest.Closed)

		open := func() (n int64) {
			for _, g := range r.counts.Connections {
				n += g.Value()
			}
			return n
		}
		times := 0
		for range int(window / time.Second) {
			before := open()
			r.pass(time.Second)
			if open() < before {
				times++
			}
		}
		if times < 3 {
			t.Errorf("the devices heard of the Drain in %d of its seconds, so not spread over them", times)
		}
		if n := open(); n != 0 {
			t.Errorf("%d devices are connected behind the window", n)
		}
		for _, d := range devices {
			r.hears(d, "DISCONNECT 0x8B", devicetest.Closed)
		}
		if n := r.counts.Disconnects[emit.DisconnectShutdown].Value(); n != int64(len(devices)) {
			t.Errorf("%d connections are counted at the shutdown, want %d", n, len(devices))
		}
	})
}

// TestDrainWithMessagesAtWork: the messages that run have their answers before the device hears of the Drain, and
// one that it sends meanwhile does not run here.
func TestDrainWithMessagesAtWork(t *testing.T) {
	each(t, "", func(t *testing.T, r *rig, v packet.Version) {
		end := r.hold()
		d := r.open(v)
		d.Publish(1, "slow", "")
		synctest.Wait()
		r.streams.Drain(0)
		d.Publish(2, "late", "")
		synctest.Wait()
		end(ingress.Ending{Status: http.StatusOK})
		r.hears(d, "PUBACK 1 0x00", "DISCONNECT 0x8B", devicetest.Closed)
		r.counted(emit.DisconnectShutdown)
		if got := r.topics(); len(got) != 1 {
			t.Errorf("the messages %q ran, want the first alone", got)
		}
	})
}

// TestDrainDuringSignIn: a device whose Policy decides while the Node begins to drain is not taken any more.
func TestDrainDuringSignIn(t *testing.T) {
	each(t, "", func(_ *testing.T, r *rig, v packet.Version) {
		r.gate = func(_ context.Context, a *device.Applicant) device.Verdict {
			r.srv.Drain()
			return r.taken(a.UserName)
		}
		d := r.dial(v, first)
		d.Connect(devicetest.As("sensor", ""))
		r.hears(d, unavailable(v, "RZ-RT-016"), devicetest.Closed)
	})
}

// TestShutdown: Shutdown waits for the messages that run, and tells every device. One that comes then is closed
// before it says anything.
func TestShutdown(t *testing.T) {
	each(t, "", func(t *testing.T, r *rig, v packet.Version) {
		end := r.hold()
		idle, busy := r.open(v, devicetest.Named("idle")), r.open(v, devicetest.Named("busy"))
		busy.Publish(1, "slow", "")
		synctest.Wait()
		done := make(chan error, 1)
		go func() { done <- r.srv.Shutdown(t.Context()) }()
		r.hears(idle, "DISCONNECT 0x8B", devicetest.Closed)
		synctest.Wait()
		select {
		case err := <-done:
			t.Errorf("Shutdown() = %v while a message runs", err)
		default:
		}
		end(ingress.Ending{Status: http.StatusOK})
		r.hears(busy, "PUBACK 1 0x00", "DISCONNECT 0x8B", devicetest.Closed)
		if err := <-done; err != nil {
			t.Errorf("Shutdown() = %v", err)
		}
		late := r.dial(v, first)
		late.Connect(devicetest.As("sensor", ""))
		r.hears(late, devicetest.Closed)
	})
}

// TestShutdownDuringSignIn: the Policy does not go on for a connection that has to end.
func TestShutdownDuringSignIn(t *testing.T) {
	each(t, "", func(t *testing.T, r *rig, v packet.Version) {
		r.gate = func(ctx context.Context, _ *device.Applicant) device.Verdict {
			<-ctx.Done()
			return device.Verdict{}
		}
		d := r.dial(v, first)
		d.Connect(devicetest.As("sensor", ""))
		synctest.Wait()
		if err := r.srv.Shutdown(t.Context()); err != nil {
			t.Errorf("Shutdown() = %v", err)
		}
		r.hears(d, unavailable(v, ""), devicetest.Closed)
	})
}

// TestShutdownDeadline: what is open when the time of Shutdown is over ends with the context of Serve, without a
// word, and nothing of it is left.
func TestShutdownDeadline(t *testing.T) {
	each(t, "", func(t *testing.T, r *rig, v packet.Version) {
		_ = r.hold()
		d := r.open(v, devicetest.Will("gone", ""))
		d.Publish(1, "slow", "x")
		synctest.Wait()
		ctx, over := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- r.srv.Shutdown(ctx) }()
		synctest.Wait()
		over()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Errorf("Shutdown() = %v, want that its time is over", err)
		}
		r.cut()
		r.hears(d, devicetest.Closed)
		r.counted(emit.DisconnectShutdown)
		if got := r.topics(); len(got) != 1 {
			t.Errorf("the messages %q ran, want no Will Message", got)
		}
	})
}
