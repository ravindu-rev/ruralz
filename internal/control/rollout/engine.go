// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rollout

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/faultlog"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/telemetry/aggregate"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// Cadence of the leader's passes, every one a target
// (docs/architecture/04-control-plane-and-gitops.md "Rollout plan, batches
// and gates" and "Heartbeat and backpressure").
const (
	// passEvery is the least time between two passes, and so between two
	// commits of a Rollout's ACK bitmaps.
	passEvery = 250 * time.Millisecond
	// sweepEvery is how often a pass also sweeps for Drift, Node counts,
	// key rotation and records past their retention: the cadence followers
	// forward their heartbeat aggregates at.
	sweepEvery = 5 * time.Second
	// retryAfter is how long a pass that failed waits for the next one.
	retryAfter = time.Second
)

const (
	// maxSteps bounds the steps one pass takes with a Rollout; what is
	// left waits for the next pass.
	maxSteps = 8
	// maxTries bounds how often one pass starts over on committed state
	// that changed under it.
	maxTries = 4
)

// Store is what the engine needs of the Control Store.
type Store interface {
	Propose(ctx context.Context, p controlstore.Proposal) (controlstore.Result, error)
	View(fn func(controlstore.View)) error
	Changed() <-chan struct{}
	Content(ctx context.Context, d controlstore.Digest) (controlstore.Object, error)
}

// Keys is what the engine needs of the online keys' custody
// (keys.Custodian).
type Keys interface {
	Signer() (signed.Signer, error)
	Pending() (string, error)
	Activate(ctx context.Context, keyID string, audit []byte) error
	Retired() ([]string, error)
	Retire(ctx context.Context, keyID string, audit []byte) error
}

// Options configure an Engine.
type Options struct {
	// Store is the Control Store, and Keys the custody of its online keys.
	Store Store
	Keys  Keys
	// Live is what the Nodes report; nil when nothing serves the Control
	// Stream, and then no Node ever reports.
	Live fleet.Live
	// Compiler reproduces NACKs and compares the Revisions of a revert.
	Compiler Compiler
	// Prometheus returns the metrics.prometheus settings in force, which a
	// reload of the process configuration may change; nil for none.
	Prometheus func() Prometheus
	// Newest returns the version of the newest Ruralz Control binary among
	// the replicas, which a Node may be one minor version behind; nil takes
	// the Control Store version.
	Newest func() controlstore.Version
	// Signs reports whether a signature another part committed, such as a
	// revocation entry's, names an online key, which then does not retire;
	// nil for none.
	Signs func(keyID string) bool
	// Replica is this replica's server ID, the actor of what the engine
	// does by itself.
	Replica string
	// Meter exports the leader's Rollout and Drift metrics; nil exports
	// none. Whoever runs the engine starts its families for each term before
	// Lead (aggregate.Registry.Lead).
	Meter *aggregate.Registry
	// Tracer records the span of every batch once it ended; nil records
	// none.
	Tracer Tracer
	// Clock times everything; nil is clock.Real().
	Clock clock.Clock
	// Entropy is the random part of the IDs the engine makes; nil is
	// crypto/rand.
	Entropy io.Reader
	// Logger receives what the engine does; nil discards.
	Logger *slog.Logger
}

// Engine is the Rollout engine of one replica: Lead runs it while the
// replica leads, and the operator actions run in between its passes.
type Engine struct {
	o     Options
	log   *slog.Logger
	met   *meter
	live  fleet.Live
	query querier

	// turn is held by whoever works on the term: a pass or an action.
	turn chan struct{}
	// term is the term under way, nil while this replica does not lead.
	term *Term
	// kick asks for a pass, as an ended background job does.
	kick chan struct{}
	// compared are the diffs of Revisions an operator or approver was shown.
	compared comparisons
	// notes are what the last pass noted about each active Rollout.
	notes atomic.Pointer[map[string]Note]
}

// New returns an Engine.
func New(o Options) (*Engine, error) {
	if o.Store == nil || o.Keys == nil || o.Compiler == nil {
		return nil, errors.New("rollout: a Store, Keys and a Compiler are required")
	}
	if o.Clock == nil {
		o.Clock = clock.Real()
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	if o.Live == nil {
		o.Live = silent{}
	}
	if o.Prometheus == nil {
		o.Prometheus = func() Prometheus { return Prometheus{} }
	}
	met, err := newMeter(o.Meter)
	if err != nil {
		return nil, err
	}
	return &Engine{
		o: o, log: o.Logger, met: met, live: o.Live, query: &client{settings: o.Prometheus, timeout: queryTimeout},
		turn: make(chan struct{}, 1), kick: make(chan struct{}, 1),
		compared: comparisons{turn: make(chan struct{}, 1), known: map[replacement]Impact{}},
	}, nil
}

// silent is a fleet.Live no Node reports to.
type silent struct{}

// Node reports no Node.
func (silent) Node(string) (fleet.NodeStatus, bool) { return fleet.NodeStatus{}, false }

// Nodes returns no Node.
func (silent) Nodes(string) []fleet.NodeStatus { return nil }

// Steady returns the zero time: nothing was ever disturbed.
func (silent) Steady(string) time.Time { return time.Time{} }

// Changed returns a channel nothing closes.
func (silent) Changed() <-chan struct{} { return nil }

// take waits for the turn to work on the term.
func (e *Engine) take(ctx context.Context) error {
	select {
	case e.turn <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// give passes the turn on.
func (e *Engine) give() { <-e.turn }

// wake asks the loop for a pass.
func (e *Engine) wake() {
	select {
	case e.kick <- struct{}{}:
	default:
	}
}

// Lead runs the engine for one term of this replica's leadership, until ctx
// ends: a pass after every change of committed state or of what Nodes
// report, at most one in passEvery, and one when time alone may change an
// answer. Every pass works from committed state, so a new leader goes on
// where the last one stopped, and a pass that failed is only repeated. A
// panic of a pass or of a background job goes on in Lead once both ended.
func (e *Engine) Lead(ctx context.Context) {
	beside, ctx := goroutine.NewGroup(ctx)
	defer beside.Stop()
	t := e.begin(func(work func(context.Context)) { beside.Go(func() { work(ctx) }) })
	defer t.End()
	for {
		stored, reported := e.o.Store.Changed(), e.live.Changed()
		started := e.o.Clock.Now()
		next := t.Pass(ctx)
		if !e.idle(ctx, started, next, stored, reported) {
			return
		}
	}
}

// idle waits until the next pass is due and reports whether ctx still runs:
// passEvery after the last one started, and then for a change, an ended
// job or next.
func (e *Engine) idle(ctx context.Context, started, next time.Time, stored, reported <-chan struct{}) bool {
	timer := e.o.Clock.NewTimerAt(started.Add(passEvery))
	select {
	case <-ctx.Done():
		timer.Stop()
		return false
	case <-timer.C():
	}
	timer.ResetAt(next)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-stored:
	case <-reported:
	case <-e.kick:
	case <-timer.C():
	}
	return true
}

// Begin starts a term and returns it for a caller that runs its passes
// itself, one after the other on its own goroutine, as a simulation does;
// Lead runs a term with its passes. The background work of such a term
// runs inside its passes.
func (e *Engine) Begin() *Term { return e.begin(nil) }

// begin starts a term whose background work spawn runs, or its passes
// without one.
func (e *Engine) begin(spawn func(func(context.Context))) *Term {
	e.turn <- struct{}{}
	defer e.give()
	t := &Term{
		e: e, began: e.o.Clock.Now(), st: newCommitted(),
		tracked: map[string]*tracked{}, plans: map[controlstore.Digest]fleet.Plan{}, metas: map[string]heldMeta{},
		verdicts: map[controlstore.Digest]*verdict{}, probes: map[string]*probe{}, traffic: map[string]*traffic{},
		rising: map[string]rise{}, logged: map[string]string{},
		jobs: jobs{spawn: spawn, wake: e.wake},
	}
	e.term = t
	return t
}

// Term is one term of a replica's leadership: what the engine remembers
// from pass to pass. A new leader starts without any of it, so nothing here
// decides alone what a Rollout does.
type Term struct {
	e     *Engine
	began time.Time
	st    *committed
	jobs  jobs

	// now, due, signer, key, unsigned, statuses, touched and notes belong
	// to the pass under way: its time, when the next pass is due, the online
	// key, or why none signs, what the Nodes of each Cluster report, the
	// Clusters an op of a promotion touched, and what the active Rollouts
	// wait for.
	now      time.Time
	due      time.Time
	signer   signed.Signer
	key      string
	unsigned error
	statuses map[string][]Node
	touched  []string
	notes    map[string]Note

	// swept is when the last sweep ran.
	swept    time.Time
	tracked  map[string]*tracked
	plans    map[controlstore.Digest]fleet.Plan
	metas    map[string]heldMeta
	verdicts map[controlstore.Digest]*verdict
	probes   map[string]*probe
	traffic  map[string]*traffic
	rising   map[string]rise
	// checking reports that a NACK is being reproduced, and querying how
	// many queries of external gates run.
	checking bool
	querying int
	// logged is the last failure logged per subject.
	logged map[string]string
	over   bool
}

// Note is what a pass noted about an active Rollout that waits.
type Note struct {
	// Code is the RZ code and Waiting the text of what it waits for, empty
	// when nothing holds it back.
	Code    string
	Waiting string
	// External are the last values of the external gates in the window
	// under way.
	External []fleet.GateValue
}

// End ends the term: operator actions are refused with RZ-CP-004 until the
// next begins.
func (t *Term) End() {
	e := t.e
	e.turn <- struct{}{}
	defer e.give()
	if t.over {
		return
	}
	t.over = true
	if e.term == t {
		e.term = nil
		e.notes.Store(nil)
	}
}

// Pass runs the engine once and returns when the next pass is due at the
// latest.
func (t *Term) Pass(ctx context.Context) time.Time {
	if err := t.e.take(ctx); err != nil {
		return time.Time{}
	}
	defer t.e.give()
	t.start()
	if t.over {
		return t.due
	}
	t.jobs.collect()
	t.run(ctx)
	notes := t.notes
	t.e.notes.Store(&notes)
	return t.due
}

// start opens a pass or an action.
func (t *Term) start() {
	t.now = t.e.o.Clock.Now().UTC()
	t.due = t.now.Add(sweepEvery)
	t.statuses = map[string][]Node{}
	t.touched = nil
	t.notes = map[string]Note{}
}

// at asks for a pass at a time, the earliest asked for winning.
func (t *Term) at(when time.Time) {
	if !when.IsZero() && when.Before(t.due) {
		t.due = when
	}
}

// load brings the term's copy of committed state up to date.
func (t *Term) load() error {
	var failed error
	if err := t.e.o.Store.View(func(v controlstore.View) { failed = t.st.load(v) }); err != nil {
		return err
	}
	return failed
}

// open readies the online key for the pass: without one, what needs a
// signature waits with RZ-CP-014.
func (t *Term) open() {
	t.signer, t.key = nil, ""
	if t.signer, t.unsigned = t.e.o.Keys.Signer(); t.unsigned != nil {
		return
	}
	t.key, t.unsigned = signed.KeyID(t.signer.Public())
}

// run is one pass: every Cluster is served what it should be and its
// Rollout moved on, every Environment's promotion too, and, every
// sweepEvery, the sweeps run.
func (t *Term) run(ctx context.Context) {
	if err := t.load(); err != nil {
		t.failed(ctx, "the Control Store", err)
		return
	}
	t.open()
	sweep := t.swept.IsZero() || !t.now.Before(t.swept.Add(sweepEvery))
	if sweep {
		t.swept = t.now
		t.gather()
		t.try(ctx, "the key rotation", t.rotate)
	} else {
		t.at(t.swept.Add(sweepEvery))
	}
	for _, c := range t.st.known() {
		t.try(ctx, "Cluster "+c, func(ctx context.Context) error { return t.tend(ctx, c) })
	}
	for _, env := range t.promoting() {
		t.try(ctx, "Environment "+env, func(ctx context.Context) error { return t.promote(ctx, env) })
	}
	t.try(ctx, "the definitions", t.supersede)
	for _, c := range t.touched {
		t.try(ctx, "Cluster "+c, func(ctx context.Context) error { return t.tend(ctx, c) })
	}
	if sweep {
		t.sweep(ctx)
	}
}

// sweep does what no Rollout waits for.
func (t *Term) sweep(ctx context.Context) {
	for _, c := range t.st.known() {
		t.serveTraffic(c)
		t.try(ctx, "the Drift of Cluster "+c, func(ctx context.Context) error { return t.drift(ctx, c) })
		t.try(ctx, "the Node count of Cluster "+c, func(ctx context.Context) error { return t.count(ctx, c) })
	}
	t.try(ctx, "the retention", t.retain)
	t.try(ctx, "the metrics", t.measure)
	t.forget()
}

// try runs one part of a pass, starting over when committed state changed
// under it, and logs its failure, which the next pass repeats.
func (t *Term) try(ctx context.Context, what string, fn func(context.Context) error) {
	var err error
	for range maxTries {
		if ctx.Err() != nil {
			return
		}
		if err = fn(ctx); !errors.Is(err, controlstore.ErrRejected) {
			break
		}
		if lerr := t.load(); lerr != nil {
			err = lerr
			break
		}
	}
	t.failed(ctx, what, err)
}

// failed logs why a part of a pass failed, once until the reason changes,
// and asks for another pass soon.
func (t *Term) failed(ctx context.Context, what string, err error) {
	if err == nil {
		delete(t.logged, what)
		return
	}
	t.at(t.now.Add(retryAfter))
	if ctx.Err() != nil || t.logged[what] == err.Error() {
		return
	}
	t.logged[what] = err.Error()
	t.e.log.WarnContext(ctx, "rollout pass failed", slog.String(catalog.KeyReason, what), slog.String(catalog.KeyError, err.Error()))
}

// act runs an operator's action on the term between two passes, on
// committed state as it is now, starting over when that changed under it.
// RZ-CP-004 while this replica does not lead.
func (e *Engine) act(ctx context.Context, fn func(context.Context, *Term) error) error {
	if err := e.take(ctx); err != nil {
		return err
	}
	defer e.give()
	t := e.term
	if t == nil {
		return controlstore.Errorf(controlstore.ErrNoLeader, "this replica does not lead")
	}
	var err error
	for range maxTries {
		t.start()
		if err = t.load(); err != nil {
			return err
		}
		t.open()
		if err = fn(ctx, t); !errors.Is(err, controlstore.ErrRejected) {
			break
		}
	}
	e.wake()
	return err
}

// look runs fn, which changes nothing, on the term between two passes, on
// committed state and reports as they are now. RZ-CP-004 while this replica
// does not lead.
func (e *Engine) look(ctx context.Context, fn func(context.Context, *Term) error) error {
	if err := e.take(ctx); err != nil {
		return err
	}
	defer e.give()
	t := e.term
	if t == nil {
		return controlstore.Errorf(controlstore.ErrNoLeader, "this replica does not lead")
	}
	t.start()
	if err := t.load(); err != nil {
		return err
	}
	return fn(ctx, t)
}

// errPanicked is what a background job gives that panicked.
var errPanicked = errors.New("rollout: the check panicked")

// attempt runs what a background job finds out. A panic of it is logged
// without its value, which may hold a credential, and is a failure like
// another, after which the job runs again.
func (e *Engine) attempt(ctx context.Context, fn func() error) error {
	err := goroutine.Try(fn)
	if fault := faultlog.Of(err); fault != nil {
		e.log.ErrorContext(ctx, "rollout check panic recovered", fault...)
		return errPanicked
	}
	return err
}

// jobs runs the slow work of a term beside its passes: compiling a
// Revision again, or a query to the metrics store.
type jobs struct {
	// spawn runs work on a goroutine the term's owner cancels and waits
	// for; nil runs it inside the pass.
	spawn func(func(context.Context))
	wake  func()

	mu   sync.Mutex
	done []func()
}

// start runs work, which returns what notes its result in the term: inside
// the pass, whose context is ctx, without spawn, else beside it, the result
// noted by the next pass.
func (j *jobs) start(ctx context.Context, work func(context.Context) func()) {
	if j.spawn == nil {
		work(ctx)()
		return
	}
	j.spawn(func(ctx context.Context) {
		note := work(ctx)
		j.mu.Lock()
		j.done = append(j.done, note)
		j.mu.Unlock()
		j.wake()
	})
}

// collect notes the results of the work that ended.
func (j *jobs) collect() {
	j.mu.Lock()
	done := j.done
	j.done = nil
	j.mu.Unlock()
	for _, note := range done {
		note()
	}
}

// tend brings one Cluster forward: it signs again what the Cluster is
// served where that is due, and moves its Rollout on. In the restore hold
// nothing is delivered.
func (t *Term) tend(ctx context.Context, cluster string) error {
	if t.st.recovery.Hold != nil {
		if h := t.st.active(cluster); h != nil {
			t.notes[h.rec.ID] = Note{Waiting: "the restore hold: nothing is delivered until an admin confirms it"}
		}
		return nil
	}
	err := t.align(ctx, cluster)
	switch {
	case err != nil:
	case t.undecided(cluster):
		if h := t.st.active(cluster); h != nil {
			t.notes[h.rec.ID] = Note{Waiting: "the Cluster's Nodes have not all reported what they run"}
		}
	default:
		err = t.advance(ctx, cluster)
	}
	if h := t.st.active(cluster); h != nil && isUnsigned(err) {
		n := t.notes[h.rec.ID]
		n.Code, n.Waiting = CodeUnsigned, err.Error()
		t.notes[h.rec.ID] = n
	}
	return err
}

// describeNodes returns "1 Node" or "n Nodes".
func describeNodes(n int) string {
	if n == 1 {
		return "1 Node"
	}
	return fmt.Sprintf("%d Nodes", n)
}
