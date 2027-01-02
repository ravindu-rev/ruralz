// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package feed

import (
	"context"
	"io"
	"slices"
	"sync"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/frame"
)

// How often a relay sends its alives (target): as often as its replica sends
// beats, within these limits.
const (
	// firstAlives is the time between two alives while no beat has told the
	// bound for staleness yet.
	firstAlives = 125 * time.Millisecond
	// leastAlives is the shortest time between two.
	leastAlives = 10 * time.Millisecond
	// mostAlives is the longest: a quarter of the time after which a replica
	// gives a silent relay up.
	mostAlives = controlstore.SilenceLimit / 4
)

// alivesKept is for how many alives a relay remembers when it sent them (target):
// more than are ever under way on a connection that is not given up.
const alivesKept = 1024

// pulse is the relay's side of the alives of one connection, and how the relay
// knows the age of its state. A beat that arrives does not say how long it was
// under way: it may have waited in the network, or in the relay itself. So the
// age counts from when the relay sent the alive that the beat returns, which was
// before the replica told the age. So it is never too low, and too high by at most
// the way of that alive and the time between two of them.
type pulse struct {
	clk clock.Clock
	// every returns the time between two alives.
	every func() time.Duration

	mu sync.Mutex
	// sent is when the relay sent its alives: first is the number of the one at
	// 0, which is the last one that a beat returned, and no later one is
	// missing.
	first uint64
	sent  []time.Time
}

// newPulse returns the pulse of a new connection, where bound returns the bound
// for staleness, zero while the relay does not know it.
func newPulse(clk clock.Clock, bound func() time.Duration) *pulse {
	return &pulse{clk: clk, first: 1, every: func() time.Duration {
		if b := bound(); b > 0 {
			return min(max(b/beatsPerBound, leastAlives), mostAlives)
		}
		return firstAlives
	}}
}

// run sends alives to w until ctx ends or w fails. The first one goes at once, so
// that the first beat has one to return.
func (p *pulse) run(ctx context.Context, w io.Writer) {
	for frame.WriteHeader(w, alive{Number: p.next()}) == nil {
		if p.clk.Sleep(ctx, p.every()) != nil {
			return
		}
	}
}

// next counts an alive that the relay is about to send, and returns its number.
func (p *pulse) next() uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.sent) == alivesKept {
		p.sent = slices.Delete(p.sent, 0, 1)
		p.first++
	}
	p.sent = append(p.sent, p.clk.Now())
	return p.first + uint64(len(p.sent)) - 1
}

// returned returns when the relay sent the alive that a beat returns. It returns
// false for one that the relay did not send on this connection, and for one from
// before the last that came back.
func (p *pulse) returned(number uint64) (sent time.Time, ok bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if number < p.first || number-p.first >= uint64(len(p.sent)) {
		return time.Time{}, false
	}
	p.sent = slices.Delete(p.sent, 0, int(number-p.first)) //nolint:gosec // G115: less than the length of sent.
	p.first = number
	return p.sent[0], true
}
