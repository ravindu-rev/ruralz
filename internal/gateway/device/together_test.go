// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package device_test

import (
	"context"
	"fmt"
	"net/http"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/gateway/device/devicetest"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/mqtt/packet"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
)

// TestTogether has devices connect, publish, take over each other's connections and go, while Revisions change
// their listeners and Consumers and the Node begins to drain. The race detector sees to the rest, and the rig
// that nothing is left of any of them.
func TestTogether(t *testing.T) {
	alone(t, func(t *testing.T, r *rig) {
		r.runner.Answer(func(_ context.Context, a *ingress.Arrival) ingress.Ending {
			if !a.Fits(r.now.Load()) {
				return ingress.Ending{Superseded: true}
			}
			return ingress.Ending{Status: http.StatusOK}
		})
		// Each Revision changes one listener or one Consumer.
		revisions := make([]*snapshot.Snapshot, 0, 4)
		for i := range cap(revisions) {
			if i%2 == 0 {
				r.plan.consumers["sensor"] = digest(fmt.Sprint(i))
			} else {
				r.plan.listener(second, func(m *snapshot.ListenerMQTT) { m.Digest = digest(fmt.Sprint(i)) })
			}
			revisions = append(revisions, r.make())
		}
		var busy sync.WaitGroup
		var came atomic.Int32
		for i := range 8 {
			busy.Go(func() {
				v := []packet.Version{v5, v311}[i%2]
				for n := range 12 {
					came.Add(1)
					d := r.dial(v, []string{first, second}[(i+n)%2])
					signedIn := d.SignIn(devicetest.As([]string{"sensor", "probe"}[n%2], ""), devicetest.Named(fmt.Sprint(i/2)), devicetest.Will("gone", ""))
					if signedIn == "CONNACK 0x00" {
						for id := range 3 {
							d.Publish(uint16(id+1), "t", "x")
						}
					}
					if n%3 == 0 {
						d.Leave()
					} else {
						d.Vanish()
					}
				}
			})
		}
		// Two thirds of the devices come while Revisions do, and the others to a Node that drains.
		for i := 0; came.Load() < 64; i++ {
			r.now.Store(revisions[i%len(revisions)])
			r.srv.Revised()
			runtime.Gosched()
		}
		r.srv.Drain()
		r.streams.Drain(time.Second)
		r.clk.Advance(time.Second)
		if err := r.srv.Shutdown(t.Context()); err != nil {
			t.Errorf("Shutdown() = %v", err)
		}
		busy.Wait()
	})
}
