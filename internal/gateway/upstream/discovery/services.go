// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package discovery

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/faultlog"
	"github.com/ravindu-rev/ruralz/internal/kube"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// SliceReader reads and follows the EndpointSlices of Services through the
// Kubernetes API; *kube.EndpointSlices implements it.
type SliceReader interface {
	// Namespace returns the Node's own namespace.
	Namespace() string
	// List returns the EndpointSlices of a Service and the state a Follow
	// continues from.
	List(ctx context.Context, namespace, service string) (s []kube.EndpointSlice, state string, more bool, err error)
	// Follow keeps o informed of the EndpointSlices until ctx ends.
	Follow(ctx context.Context, namespace, service string, from kube.Start, backoff func(failures int) time.Duration, o kube.SliceObserver)
}

// errNoReader is the reason of Services built without a reader or a reason.
var errNoReader = errors.New("no Kubernetes API client")

// ServicesOptions configures Services.
type ServicesOptions struct {
	// Slices reads the EndpointSlices; nil means there is none, and
	// Unavailable tells why, such as a Node outside a Kubernetes Pod: every
	// source then stays without an answer, with that reason.
	Slices      SliceReader
	Unavailable error
	// Clock schedules refreshes; nil means clock.Real().
	Clock clock.Clock
	// Rand draws the backoff; it must be safe for concurrent use. nil means
	// the math/rand/v2 global source.
	Rand rand.Source
	// Log has the stack of a list or a watch that panicked; nil logs nothing.
	Log *slog.Logger
}

// Services holds the EndpointSlice watches of the Node's kubernetes
// discovery: one for each namespace and Service, whatever the number of
// Upstreams and snapshots that use it. A watch starts with the first
// source that names its Service and ends with the last one closed, so a Hot
// Reload that keeps a Service keeps its watch.
type Services struct {
	slices SliceReader
	reason error // why slices is nil
	clk    clock.Clock
	rnd    rand.Source
	log    *slog.Logger
	wake   chan struct{}

	mu      sync.Mutex
	watches map[serviceName]*serviceWatch
	// silentErr is the error of the last first list, made at silent, when
	// the API server did not answer it in time; nil when it answered.
	silent    time.Time
	silentErr error
}

// serviceName names one Service.
type serviceName struct{ namespace, name string }

// String returns namespace/name.
func (n serviceName) String() string { return n.namespace + "/" + n.name }

// NewServices returns Services that follow nothing yet; Run does.
func NewServices(o ServicesOptions) *Services {
	s := &Services{
		slices: o.Slices, reason: o.Unavailable, clk: o.Clock, rnd: o.Rand, log: logger(o.Log),
		wake: make(chan struct{}, 1), watches: map[serviceName]*serviceWatch{},
	}
	if s.slices == nil && s.reason == nil {
		s.reason = errNoReader
	}
	if s.clk == nil {
		s.clk = clock.Real()
	}
	if s.rnd == nil {
		s.rnd = globalSource{}
	}
	return s
}

// Run follows every Service in use, on one goroutine each, until ctx ends;
// it returns once they have stopped. Without Slices it returns at once.
func (s *Services) Run(ctx context.Context) {
	if s.slices == nil {
		return
	}
	follows, ctx := goroutine.NewGroup(ctx)
	defer follows.Stop()
	runs := map[*serviceWatch]context.CancelFunc{}
	for {
		s.sync(ctx, follows, runs)
		select {
		case <-ctx.Done():
			return
		case <-s.wake:
		}
	}
}

// sync starts the watches that are ready and stops those no source uses.
func (s *Services) sync(ctx context.Context, follows *goroutine.Group, runs map[*serviceWatch]context.CancelFunc) {
	s.mu.Lock()
	keep := make(map[*serviceWatch]bool, len(s.watches))
	for _, w := range s.watches {
		if w.isReady() {
			keep[w] = true
		}
	}
	s.mu.Unlock()
	for w := range keep {
		if runs[w] != nil {
			continue
		}
		wctx, stop := context.WithCancel(ctx)
		runs[w] = stop
		follows.Go(func() { w.run(wctx) })
	}
	for w, stop := range runs {
		if !keep[w] {
			stop()
			delete(runs, w)
		}
	}
}

// poke makes Run look at the watches again.
func (s *Services) poke() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// acquire returns the watch of a Service for one more source; the empty
// namespace is the Node's own.
func (s *Services) acquire(n serviceName) *serviceWatch {
	s.mu.Lock()
	defer s.mu.Unlock()
	w := s.watches[n]
	if w == nil {
		w = &serviceWatch{hub: s, name: n, changed: make(chan struct{})}
		if s.slices == nil {
			w.st = serviceState{version: 1, failures: 1, err: s.reason}
		}
		s.watches[n] = w
	}
	w.refs++
	return w
}

// release drops one source's use of w; the last one ends the watch.
func (s *Services) release(w *serviceWatch) {
	s.mu.Lock()
	w.refs--
	last := w.refs == 0
	if last && s.watches[w.name] == w {
		delete(s.watches, w.name)
	}
	s.mu.Unlock()
	if last {
		s.poke()
	}
}

// namespace returns the Node's namespace, "" when it is not known.
func (s *Services) namespace() string {
	if s.slices == nil {
		return ""
	}
	return s.slices.Namespace()
}

// silence returns the error of an API server that did not answer a first
// list within the last kube.RequestTimeout: the next ones fail at once,
// so a Node with many Services does not wait for each before it starts.
func (s *Services) silence() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.silentErr == nil || s.clk.Since(s.silent) >= kube.RequestTimeout {
		return nil
	}
	return s.silentErr
}

// answered records how the first list of a Service went.
func (s *Services) answered(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.silentErr = nil
	if errors.Is(err, kube.ErrTimeout) {
		s.silent, s.silentErr = s.clk.Now(), err
	}
}

// serviceState is what the Node knows of one Service.
type serviceState struct {
	// version grows with every change of the state, edition with those that
	// change the Endpoints it gives.
	version, edition uint64
	// answered is set once a list answered: slices are the EndpointSlices
	// then and since, in name order and within the bounds of package kube;
	// more reports that the Service has others.
	answered bool
	slices   []kube.EndpointSlice
	more     bool
	// missing counts the answers in a row that named no EndpointSlice; gone
	// reports that NotFoundLimit repeated it, so it is accepted.
	missing int
	gone    bool
	// at is when the API server last told anything.
	at time.Time
	// failures counts the failed lists and watches in a row, err being the
	// last one's reason; nil while the watch follows the Service.
	failures int
	err      error
}

// usable reports whether the state decides the Endpoints: the Service has
// EndpointSlices, or it is accepted that it has none.
func (st *serviceState) usable() bool { return st.answered && (len(st.slices) > 0 || st.gone) }

// serviceWatch follows the EndpointSlices of one Service for every source
// that uses it. It implements kube.SliceObserver.
type serviceWatch struct {
	hub  *Services
	name serviceName
	refs int // guarded by hub.mu

	// first is held during the first list, which the first source's Refresh
	// makes before the watch runs.
	first sync.Mutex

	mu    sync.Mutex
	ready bool // run may follow the Service: its first list is over
	st    serviceState
	// changed is closed and replaced when st changes.
	changed chan struct{}
	// start is where the next Follow begins. recheck ends that Follow, so
	// that the Service is listed again; nil when it needs no other list.
	start    kube.Start
	endRound context.CancelFunc
	recheck  clock.Timer
	// listed is when the last list answered; shrunk is set once an
	// EndpointSlice went or shrank, or one over the bounds changed, while
	// the Service has more than are kept.
	listed time.Time
	shrunk bool
}

var _ kube.SliceObserver = (*serviceWatch)(nil)

func (w *serviceWatch) isReady() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.ready
}

// begin lets run follow the Service.
func (w *serviceWatch) begin() {
	w.mu.Lock()
	was := w.ready
	w.ready = true
	w.mu.Unlock()
	if !was {
		w.hub.poke()
	}
}

// snapshot returns the state and a channel closed at its next change.
func (w *serviceWatch) snapshot() (serviceState, <-chan struct{}) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.st, w.changed
}

// load lists the Service unless something is known of it already, a
// failure included, so that the sources compiled together cost one list
// and a Service whose watch retries costs none. The watch starts from what
// the list returned. A list that panics is one that failed.
func (w *serviceWatch) load(ctx context.Context) {
	if w.hub.slices == nil {
		return
	}
	w.first.Lock()
	defer w.first.Unlock()
	if st, _ := w.snapshot(); st.version > 0 {
		return
	}
	defer w.begin()
	if err := w.hub.silence(); err != nil {
		w.Failed(err)
		w.from(kube.Start{Failures: 1})
		return
	}
	var (
		s     []kube.EndpointSlice
		state string
		more  bool
	)
	err := w.try(ctx, func() (err error) {
		s, state, more, err = w.hub.slices.List(ctx, w.name.namespace, w.name.name)
		return err
	})
	if ctx.Err() != nil {
		return
	}
	w.hub.answered(err)
	if err != nil {
		w.Failed(err)
		w.from(kube.Start{Failures: 1})
		return
	}
	w.Listed(s, more)
	w.from(kube.Start{State: state})
}

// try makes the request f, whose panic is the error of a request that failed
// (docs/architecture/03-data-plane.md "Goroutines"), and logs the panic.
func (w *serviceWatch) try(ctx context.Context, f func() error) error {
	err := goroutine.Try(f)
	if stack := faultlog.Of(err); stack != nil {
		err = fmt.Errorf("the EndpointSlices of Service %s: %w", w.name, err)
		w.hub.log.ErrorContext(ctx, msgPanic, append([]any{catalog.KeyError, err}, stack...)...)
	}
	return err
}

// from sets where the first Follow begins.
func (w *serviceWatch) from(s kube.Start) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.start = s
}

// run follows the Service until ctx ends.
func (w *serviceWatch) run(ctx context.Context) {
	for ctx.Err() == nil {
		w.follow(ctx)
	}
}

// follow follows the Service until ctx ends or the answer needs another list
// (recheckLocked), which the next Follow makes. One that panics has failed, as
// a watch that broke off has: what is known of the Service stays, and the next
// Follow, which lists it again, waits for the backoff.
func (w *serviceWatch) follow(ctx context.Context) {
	ctx, end := context.WithCancel(ctx)
	defer end()
	start := w.startRound(end)
	defer w.stopRound()
	err := w.try(ctx, func() error {
		w.hub.slices.Follow(ctx, w.name.namespace, w.name.name, start, w.backoff, w)
		return nil
	})
	if err != nil {
		w.Failed(err)
		st, _ := w.snapshot()
		_ = w.hub.clk.Sleep(ctx, w.backoff(st.failures))
	}
}

// startRound returns where the Follow begins that end ends.
func (w *serviceWatch) startRound(end context.CancelFunc) kube.Start {
	w.mu.Lock()
	defer w.mu.Unlock()
	start := w.start
	w.start = kube.Start{Latest: true}
	w.endRound = end
	if start.State != "" {
		// What the first list found may need another; a Follow that
		// begins with a list schedules by its answer.
		w.recheckLocked()
	}
	return start
}

// stopRound is called once a Follow is over.
func (w *serviceWatch) stopRound() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.stopRecheckLocked()
	w.endRound = nil
}

// backoff is the full-jitter delay after the n-th failure in a row.
func (w *serviceWatch) backoff(n int) time.Duration { return Backoff(w.hub.rnd, n) }

// Listed implements kube.SliceObserver.
func (w *serviceWatch) Listed(s []kube.EndpointSlice, more bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.st.answered = true
	w.st.slices, w.st.more = s, more
	w.listed, w.shrunk = w.hub.clk.Now(), false
	switch {
	case len(s) > 0:
		w.st.missing, w.st.gone = 0, false
	case !w.st.gone:
		w.st.missing++
		w.st.gone = w.st.missing >= NotFoundLimit
	}
	w.st.edition++
	w.goodLocked()
}

// Changed implements kube.SliceObserver.
func (w *serviceWatch) Changed(s kube.EndpointSlice) {
	w.mu.Lock()
	defer w.mu.Unlock()
	i, held := w.findLocked(s.Name)
	switch {
	case w.st.more && !held && i == len(w.st.slices):
		// One of those over the bounds: which ones fit is the next list's
		// to tell.
		w.shrunk = true
	default:
		list := slices.Clone(w.st.slices)
		if held {
			w.shrunk = w.shrunk || w.st.more && len(s.Endpoints) < len(list[i].Endpoints)
			list[i] = s
		} else {
			list = slices.Insert(list, i, s)
		}
		var over bool
		w.st.slices, over = kube.TrimSlices(list)
		w.st.more = w.st.more || over
		w.st.missing, w.st.gone = 0, false
		w.st.edition++
	}
	w.goodLocked()
}

// Deleted implements kube.SliceObserver.
func (w *serviceWatch) Deleted(name string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if i, held := w.findLocked(name); held {
		w.st.slices = slices.Delete(slices.Clone(w.st.slices), i, i+1)
		w.shrunk = w.shrunk || w.st.more
		if len(w.st.slices) == 0 {
			w.st.missing, w.st.gone = 1, false
		}
		w.st.edition++
	}
	w.goodLocked()
}

// Current implements kube.SliceObserver.
func (w *serviceWatch) Current() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.goodLocked()
}

// Failed implements kube.SliceObserver. An answer without an EndpointSlice
// that is not accepted yet must be repeated from the start.
func (w *serviceWatch) Failed(err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.st.failures++
	w.st.err = err
	if !w.st.gone {
		w.st.missing = 0
	}
	w.stopRecheckLocked()
	w.tellLocked()
}

// findLocked returns where name is, or belongs, in the EndpointSlices.
func (w *serviceWatch) findLocked(name string) (int, bool) {
	return slices.BinarySearchFunc(w.st.slices, name, func(s kube.EndpointSlice, n string) int { return strings.Compare(s.Name, n) })
}

// goodLocked records that the API server answered. w.mu is held.
func (w *serviceWatch) goodLocked() {
	w.st.at = w.hub.clk.Now()
	w.st.failures, w.st.err = 0, nil
	w.recheckLocked()
	w.tellLocked()
}

// tellLocked wakes the sources. w.mu is held.
func (w *serviceWatch) tellLocked() {
	w.st.version++
	close(w.changed)
	w.changed = make(chan struct{})
}

// recheckLocked schedules the list the answer needs, by ending the Follow
// in progress: an answer without an EndpointSlice is repeated after the
// failure backoff until it is accepted, as NXDOMAIN is, while the watch
// already shows one that appears; and a Service with more EndpointSlices
// than are kept is listed again once some may fit, at most every
// RefreshInterval. w.mu is held.
func (w *serviceWatch) recheckLocked() {
	w.stopRecheckLocked()
	end := w.endRound
	if end == nil || w.st.err != nil || !w.st.answered {
		return
	}
	switch {
	case !w.st.usable():
		w.recheck = w.hub.clk.AfterFunc(w.backoff(max(w.st.missing, 1)), end)
	case w.shrunk:
		w.recheck = w.hub.clk.AfterFuncAt(w.listed.Add(RefreshInterval), end)
	}
}

// stopRecheckLocked cancels a scheduled list. w.mu is held.
func (w *serviceWatch) stopRecheckLocked() {
	if w.recheck != nil {
		w.recheck.Stop()
		w.recheck = nil
	}
}

// describe returns why st gives a source nothing, or not all: the last
// failure, or the missing EndpointSlices; nil when it follows the Service.
func (w *serviceWatch) describe(st *serviceState) error {
	switch {
	case st.err != nil:
		return fmt.Errorf("discovery: %w", st.err)
	case st.answered && len(st.slices) == 0:
		return fmt.Errorf("discovery: Service %s has no EndpointSlice", w.name)
	default:
		return nil
	}
}
