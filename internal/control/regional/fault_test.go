// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package regional

import (
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/feed"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
)

// TestStoreFault has each loop of a relay's store panic: that goes on in Run, or in
// Shutdown where nobody runs Run, and only once. By then the store has ended, and
// its file says how far the relay was, which it knows when it starts again.
func TestStoreFault(t *testing.T) {
	for name, tt := range map[string]struct {
		// place is the function that panics, and reach has the loop come there.
		place string
		reach func(r *region, h *home)
	}{
		"the reports": {place: "(*Store).reportOnce(", reach: func(*region, *home) { pass(controlstore.ReportInterval) }},
		"the content": {place: "(*Store).fetchLoop(", reach: func(r *region, _ *home) { r.revision("prod", "two") }},
		"the feed": {place: "(*Follower).peers(", reach: func(_ *region, h *home) {
			// Once the replica is stale the relay asks anew, after a wait.
			h.lose()
			pass(2 * bound)
		}},
	} {
		for how, watched := range map[string]bool{"goes on in Run": true, "goes on in Shutdown": false} {
			t.Run(name+" "+how, func(t *testing.T) {
				bubble(t, func(t *testing.T) {
					var breaks atomic.Pointer[func()]
					used := func() {
						if use := breaks.Load(); use != nil {
							(*use)()
						}
					}
					r, dir := newRegion(t), t.TempDir()
					h := r.open(homeA)
					rel := r.relay(relayEU, dir, func(c *StoreConfig) {
						settings := c.Settings
						c.Settings = func() feed.Settings { used(); return settings() }
						c.ConfigDigest = func() string { used(); return "" }
						c.PeerClock = goroutinetest.OnUse(clock.Real(), used)
					}, homeA)
					r.loads(rel)
					ran := func() *goroutine.Fault { return nil }
					if watched {
						ran = goroutinetest.Run(t, "Run", func() { rel.Run(t.Context()) })
					}
					use := goroutinetest.PanicIn(tt.place)
					breaks.Store(&use)
					tt.reach(r, h)
					synctest.Wait()
					at := rel.mirror.Position()
					if watched {
						goroutinetest.Check(t, ran())
					}
					stopped := goroutinetest.Run(t, "Shutdown", func() { _ = rel.Shutdown(t.Context()) })()
					if watched && stopped != nil {
						t.Errorf("the panic went on in Shutdown too: %v", stopped)
					} else if !watched {
						goroutinetest.Check(t, stopped)
					}
					if err := rel.View(func(controlstore.View) {}); err == nil {
						t.Error("the store still serves")
					}
					again := r.relay(relayEU, dir, nil)
					if got := again.mirror.Position(); got != at || at == (controlstore.Position{}) {
						t.Errorf("the relay that starts again knows of a state at %+v, want %+v", got, at)
					}
				})
			})
		}
	}
}
