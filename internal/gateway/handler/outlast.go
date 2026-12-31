// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// remains is what a request leaves to the goodbye of its Upstream
// (snapshot.Call.Outlast): its in-flight unit, with its place in the share of
// long-lived operations when shared is set, and a pin of its snapshot, through which the
// ending protocol cuts the goodbye.
type remains struct {
	h      *Handler
	snap   *snapshot.Snapshot
	stripe emit.Stripe
	rec    snapshot.PinnedRequest
	shared bool
}

// outlast leaves to g, which goes on past the request, what bounds the request.
func (st *state) outlast(g snapshot.Goodbye) {
	r := &remains{h: st.h, snap: st.snap, stripe: st.stripe, shared: st.shared}
	r.rec.Cancel = g.Cut
	if !st.h.snaps.PinLeg(r.snap, r.stripe, &r.rec) {
		// The time of everything on the snapshot is over.
		g.Cut()
		return
	}
	st.shared, st.unitKept = false, true
	go func() {
		<-g.Done()
		r.release()
	}()
}

// release gives everything back. It waits for the ending protocol to be done with the
// pin, so it never runs on a goroutine that ends the goodbye.
func (r *remains) release() {
	r.h.snaps.Unpin(r.snap, r.stripe, &r.rec)
	if r.shared {
		r.h.units.LeaveLongLived()
	}
	r.h.units.Release(1)
}
