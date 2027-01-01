// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"encoding/hex"

	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/faultlog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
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
	// listener and trace name the request in the log.
	listener string
	trace    [16]byte
}

// outlast leaves to g, which goes on past the request, what bounds the request.
func (st *state) outlast(g snapshot.Goodbye) {
	r := &remains{h: st.h, snap: st.snap, stripe: st.stripe, shared: st.shared, listener: st.listenerName, trace: st.decision.TraceID}
	r.rec.Cancel = g.Cut
	if !st.h.snaps.PinLeg(r.snap, r.stripe, &r.rec) {
		// The time of everything on the snapshot is over.
		g.Cut()
		return
	}
	st.shared, st.unitKept = false, true
	go r.wait(g)
}

// wait gives everything back once g is over. A fault there is logged like one of the
// request (recoverFault), whose client has its answer.
func (r *remains) wait(g snapshot.Goodbye) {
	defer goroutine.Catch(func(f goroutine.Fault) {
		r.h.log.Error("request handling panic recovered", append([]any{
			catalog.KeyListener, r.listener, catalog.KeyTraceID, hex.EncodeToString(r.trace[:]),
		}, faultlog.Attrs(f)...)...)
	})
	defer r.release()
	<-g.Done()
}

// release gives everything back. It waits for the ending protocol to be done with the
// pin, so it never runs on a goroutine that ends the goodbye.
func (r *remains) release() {
	defer r.h.units.Release(1)
	if r.shared {
		defer r.h.units.LeaveLongLived()
	}
	r.h.snaps.Unpin(r.snap, r.stripe, &r.rec)
}
