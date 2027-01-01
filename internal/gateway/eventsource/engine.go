// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package eventsource

import (
	"context"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/retire"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Config is what an Engine has of its Node. Every field is required unless it says
// otherwise.
type Config struct {
	// Snapshots has the active snapshot, and with it the sources.
	Snapshots *retire.Holder
	// Runner runs the messages as requests, and Letters publishes those that are poison.
	Runner  ingress.Runner
	Letters ingress.Letters
	// Consumers open the clients that read from the brokers of each protocol.
	Consumers map[v1alpha1.UpstreamProtocol]ingress.Open
	// Budget is the buffer budget of the Node, which the messages take their memory from.
	Budget *body.Budget
	// Status takes the degraded reason event_source_down.
	Status emit.NodeStatus
	Clock  clock.Clock
	// Rand spreads the pauses and is safe for concurrent use; nil is the source of the
	// Go runtime.
	Rand rand.Source
	// Log takes what the sources have to say; nil drops it.
	Log *slog.Logger
	// Grace is how long the messages have that are at work in a consumer which a Hot
	// Reload ends: as long as the requests of a snapshot that closes. Zero is
	// retire.DefaultGrace.
	Grace time.Duration
	// Between is the pause after an attempt that failed, whatever its answer asks for. Zero
	// is the pace of docs/architecture/07-multi-protocol.md "How a message ends", which only
	// a Node departs from whose sources take the messages of ruralz test run.
	Between time.Duration
}

// Engine keeps the event sources of the active Revision. Its methods are safe for
// concurrent use and none but Run and Wait waits for anything.
type Engine struct {
	c Config
	// work has the goroutine of each source and one for each consumer on its way out. It
	// hears of the faults that end none of these alone.
	work goroutine.Group

	mu sync.Mutex
	// revised is closed once another Revision is active.
	revised chan struct{}
	// sources are those of the active Revision, and those that still have a consumer on
	// its way out.
	sources map[string]*source
	// closing has the consumers on their way out, each with what ends the context of its
	// messages.
	closing map[*consumer]context.CancelFunc
	// draining is set by Drain, and late by End, which the timer end calls in time. left is
	// closed once no source is there any more after Drain.
	draining, late bool
	end            clock.Timer
	left           chan struct{}

	waiting waiting
}

// New returns an Engine without a source, which Refresh gives it.
func New(c Config) *Engine {
	if c.Log == nil {
		c.Log = slog.New(slog.DiscardHandler)
	}
	if c.Grace <= 0 {
		c.Grace = retire.DefaultGrace
	}
	return &Engine{
		c: c, revised: make(chan struct{}), sources: map[string]*source{}, closing: map[*consumer]context.CancelFunc{}, left: make(chan struct{}),
	}
}

// Run watches the goroutines of the sources until ctx ends. A fault that has no message, no
// consumer and no look at a source to end with is one of the Node, and goes on in Run: a
// Drain follows, in which the sources end as in any other
// (docs/architecture/03-data-plane.md "Faults").
func (e *Engine) Run(ctx context.Context) error {
	e.work.Watch(ctx)
	return nil
}

// Refresh is told that another snapshot is active, and brings the sources in line with
// it.
func (e *Engine) Refresh() {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.draining {
		return
	}
	close(e.revised)
	e.revised = make(chan struct{})
	for _, s := range e.sources {
		s.look(true)
	}
	snap := e.c.Snapshots.Active()
	if snap == nil {
		return
	}
	for name, src := range snap.EventSources {
		if e.sources[name] == nil {
			// Its goroutine begins with a look.
			s := newSource(e, src)
			e.sources[name] = s
			e.work.Go(s.run)
		}
	}
}

// Drain begins the end of every source, for a Drain with the deadline by
// (docs/architecture/07-multi-protocol.md "Limits of an event source"). They take no
// further message, all of them at once, but for what an MQTT broker still has for them. The
// messages that are at work have until ingress.LeaveTime before by, in which the consumers
// say goodbye to their brokers.
func (e *Engine) Drain(by time.Time) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.draining {
		return
	}
	e.drainLocked()
	if len(e.sources) > 0 {
		e.end = e.c.Clock.AfterFuncAt(by.Add(-ingress.LeaveTime), e.End)
	}
}

// End cuts off the messages that are still at work, as Drain does in time. A Drain that
// comes to its end before its deadline calls it.
func (e *Engine) End() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.drainLocked()
	e.late = true
	for _, cut := range e.closing {
		cut()
	}
}

// drainLocked has every source end. e.mu is held.
func (e *Engine) drainLocked() {
	if e.draining {
		return
	}
	e.draining = true
	for _, s := range e.sources {
		s.look(true)
	}
	e.restLocked()
}

// Wait returns once Drain has ended every source with its goroutines, or with an error once
// ctx has ended.
func (e *Engine) Wait(ctx context.Context) error {
	select {
	case <-e.left:
	default:
		select {
		case <-e.left:
		case <-ctx.Done():
			return e.notEnded(ctx.Err())
		}
	}
	if err := e.work.WaitContext(ctx); err != nil {
		return e.notEnded(err)
	}
	return nil
}

// notEnded is why Wait did not wait for the last source.
func (e *Engine) notEnded(err error) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	return fmt.Errorf("eventsource: %d sources have not ended: %w", len(e.sources), err)
}

// revision returns a channel that is closed once another Revision is active.
func (e *Engine) revision() <-chan struct{} {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.revised
}

// isDraining reports whether no source may have a consumer any more.
func (e *Engine) isDraining() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.draining
}

// forget removes s, which has nothing left, and reports whether it did: a Revision that
// has come meanwhile may have the source again.
func (e *Engine) forget(s *source) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if snap := e.c.Snapshots.Active(); !e.draining && snap != nil && snap.EventSources[s.name] != nil {
		return false
	}
	e.removeLocked(s)
	return true
}

// remove removes s, which has nothing left after a fault, whatever the active Revision has.
func (e *Engine) remove(s *source) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.removeLocked(s)
}

// removeLocked is the end of s. e.mu is held.
func (e *Engine) removeLocked(s *source) {
	delete(e.sources, s.name)
	e.restLocked()
}

// restLocked closes left once it is time. e.mu is held.
func (e *Engine) restLocked() {
	if !e.draining || len(e.sources) > 0 {
		return
	}
	if e.end != nil {
		e.end.Stop()
	}
	select {
	case <-e.left:
	default:
		close(e.left)
	}
}

// close closes the client of c. Its messages that are at work have until then, or until End
// where that comes first or then is zero, and are cut off after that.
func (e *Engine) close(c *consumer, then time.Time) {
	ctx, cut := context.WithCancel(context.Background())
	defer cut()
	if !then.IsZero() {
		t := e.c.Clock.AfterFuncAt(then, cut)
		defer t.Stop()
	}
	e.mu.Lock()
	e.closing[c] = cut
	if e.late {
		cut()
	}
	e.mu.Unlock()
	defer func() {
		e.mu.Lock()
		defer e.mu.Unlock()
		delete(e.closing, c)
	}()
	c.client.Close(ctx)
}

// pause returns the pause after try n of something that fails, from 1.
func (e *Engine) pause(p messaging.Pace, n int) time.Duration {
	if e.c.Rand == nil {
		return p.Pause(n, rand.Uint64()) //nolint:gosec // G404: a pause needs a uniform draw, not an unpredictable one.
	}
	return p.Pause(n, e.c.Rand.Uint64())
}
