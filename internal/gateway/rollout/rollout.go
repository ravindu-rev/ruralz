// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package rollout counts what a Control-mode Node answered for each
// Rollout: the requests, 5xx answers and Policy rejections since it
// activated the Rollout's Revision, which every Heartbeat reports by
// rolloutId and Rollout gates read
// (docs/architecture/04-control-plane-and-gitops.md "Control Stream" and
// "Rollout plan, batches and gates"). Each published snapshot holds a
// Handle, so a request counts for the Rollout whose Revision answered it,
// however long it runs. Counting allocates nothing and takes no lock.
package rollout

import (
	"sync"
	"sync/atomic"

	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// Counts are a Rollout's cumulative counts on this Node.
type Counts struct {
	// Requests counts the requests answered.
	Requests uint64
	// ServerErrors counts the answers with a 5xx status.
	ServerErrors uint64
	// Rejections counts the requests a Policy rejected.
	Rejections uint64
}

// cell holds one stripe's counts, padded to a 64-byte cache line, so
// requests on different cores never share one.
type cell struct {
	requests, serverErrors, rejections atomic.Uint64
	_                                  [5]uint64
}

// counters are the counts of one Rollout, one cell per stripe.
type counters struct {
	id    string
	cells []cell
}

// sum adds the stripes up.
func (c *counters) sum() Counts {
	var n Counts
	for i := range c.cells {
		n.Requests += c.cells[i].requests.Load()
		n.ServerErrors += c.cells[i].serverErrors.Load()
		n.Rejections += c.cells[i].rejections.Load()
	}
	return n
}

// Handle is what a published snapshot counts its requests with. A nil
// Handle, a file-mode snapshot's, counts nothing.
type Handle struct {
	cur atomic.Pointer[counters]
}

// Observe counts one finished request: its status, 0 for a client that
// left before any answer, which counts nothing, and whether a Policy
// rejected it.
func (h *Handle) Observe(s emit.Stripe, status int, rejected bool) {
	if h == nil || status == 0 {
		return
	}
	c := h.cur.Load()
	if c == nil {
		return
	}
	cl := &c.cells[int(s)%len(c.cells)]
	cl.requests.Add(1)
	if status >= 500 {
		cl.serverErrors.Add(1)
	}
	if rejected {
		cl.rejections.Add(1)
	}
}

// Tracker keeps the counts a Heartbeat reports: those of the Rollout the
// Node serves and of the one before it. Its methods are safe for
// concurrent use.
type Tracker struct {
	stripes int

	mu        sync.Mutex
	cur, prev *counters
}

// New returns a Tracker whose counters have stripes cells each, the Node's
// metric stripes (emit.Meter); less than one counts as one.
func New(stripes int) *Tracker { return &Tracker{stripes: max(stripes, 1)} }

// Handle returns the Handle of a snapshot about to be published for
// Rollout id, "" for an assignment without one, which counts nothing. The
// Tracker reports the Rollout once Activate follows the publication. A
// Rollout the Tracker still counts goes on from its counts, so no count of
// one rolloutId ever falls.
func (t *Tracker) Handle(id string) *Handle {
	h := &Handle{}
	t.mu.Lock()
	defer t.mu.Unlock()
	h.cur.Store(t.of(id))
	return h
}

// of returns the counters of Rollout id, nil for ""; the caller holds mu.
func (t *Tracker) of(id string) *counters {
	switch {
	case id == "":
		return nil
	case t.cur != nil && t.cur.id == id:
		return t.cur
	case t.prev != nil && t.prev.id == id:
		return t.prev
	}
	return &counters{id: id, cells: make([]cell, t.stripes)}
}

// Activate records that the Node serves h's snapshot now: its Rollout is
// reported from here on beside the one served before.
func (t *Tracker) Activate(h *Handle) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.serve(h.cur.Load())
}

// Assign counts the requests h's snapshot finishes from now on for Rollout
// id: Ruralz Control assigned the Revision the Node serves again, by
// another Rollout. The Rollout h counts for already goes on.
func (t *Tracker) Assign(h *Handle, id string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if c := h.cur.Load(); (c == nil && id == "") || (c != nil && c.id == id) {
		return
	}
	c := t.of(id)
	h.cur.Store(c)
	t.serve(c)
}

// serve makes c the Rollout the Node serves; the caller holds mu.
func (t *Tracker) serve(c *counters) {
	if c == t.cur {
		return
	}
	if t.cur != nil {
		t.prev = t.cur
	}
	if c == t.prev {
		t.prev = nil
	}
	t.cur = c
}

// Counts returns the counts of the Rollout the Node serves and of the one
// before it, by rolloutId.
func (t *Tracker) Counts() map[string]Counts {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make(map[string]Counts, 2)
	for _, c := range []*counters{t.prev, t.cur} {
		if c != nil {
			out[c.id] = c.sum()
		}
	}
	return out
}
