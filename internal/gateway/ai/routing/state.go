// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package routing

import (
	"math/rand/v2"
	"reflect"
	"slices"
	"sync"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Options configure a State. Zero values take the defaults.
type Options struct {
	// Clock says when a cooldown is over and how old a time to first token is; nil
	// means clock.Real().
	Clock clock.Clock
	// Rand draws the first candidate of the strategies weighted and latency; it
	// must be safe for concurrent use. nil means the math/rand/v2 runtime
	// generator.
	Rand rand.Source
}

// State is what a Node knows of the candidates of its AIModels, for the lifetime of
// the Node.
type State struct {
	clk  clock.Clock
	rand rand.Source

	// mu guards entries and the users of each entry. It is never held while the
	// lock of an entry is.
	mu      sync.Mutex
	entries map[name][]*entry
}

// New returns the State of a Node that has seen no request.
func New(o Options) *State {
	if o.Clock == nil {
		o.Clock = clock.Real()
	}
	return &State{clk: o.Clock, rand: o.Rand, entries: map[name][]*entry{}}
}

// name names a candidate across Revisions.
type name struct{ aimodel, candidate string }

// target is what an entry has learned about: the account of a provider and the
// model there. Whatever else a Revision changes of a candidate leaves its entry
// alone.
type target struct {
	provider    string
	dialect     v1alpha1.AIDialect
	baseURL     string
	credentials *v1alpha1.AICredentials
	model       string
}

// targetOf returns the target of the candidate.
func targetOf(c *modelcall.Candidate) target {
	p := c.Provider
	return target{p.Name, p.Spec.Dialect, p.Spec.BaseURL, p.Spec.Credentials, c.Model}
}

// entry is what the Node knows of one candidate.
type entry struct {
	name   name
	target target
	// users is how often open Sets name the candidate.
	users int

	mu sync.Mutex
	// until is when the candidate has cooled down, zero for one that never had to.
	until time.Time
	// whole and streamed are the times to the first token of the answers that came
	// as one document, which a provider sends once the model has written all of it,
	// and of those that came as a stream. A request is compared with those of its own
	// kind.
	whole, streamed average
}

// cool keeps requests off the candidate until the time end, or longer where an
// earlier failure asked for that.
func (e *entry) cool(end time.Time) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if end.After(e.until) {
		e.until = end
	}
}

// rest returns how long the candidate is still to be left alone at the time now, which
// is nothing or less for one that is not.
func (e *entry) rest(now time.Time) time.Duration {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.until.Sub(now)
}

// cooling reports whether the candidate is to be left alone at the time now.
func (e *entry) cooling(now time.Time) bool { return e.rest(now) > 0 }

// answered takes the time to first token of an answer that came at the time now.
func (e *entry) answered(stream bool, d time.Duration, now time.Time) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.times(stream).add(d, now)
}

// hung takes an attempt that its deadline has ended at the time now, after d without a
// first token. It counts only where d is longer than the average, for all it says is
// that the token would have taken longer still.
func (e *entry) hung(stream bool, d time.Duration, now time.Time) {
	e.mu.Lock()
	defer e.mu.Unlock()
	times := e.times(stream)
	if mean, known := times.value(); known && d > mean {
		times.add(d, now)
	}
}

// firstToken returns the average time to first token, and false for a candidate
// that has not answered a request of the kind yet.
func (e *entry) firstToken(stream bool) (time.Duration, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.times(stream).value()
}

// times returns the average for requests of the kind. e.mu is held.
func (e *entry) times(stream bool) *average {
	if stream {
		return &e.streamed
	}
	return &e.whole
}

// Set is the part of a State that one snapshot names. The compiler of the snapshot
// makes it and its Routers, on one goroutine, and Close belongs to the snapshot.
type Set struct {
	state *State
	// entries are those of the Routers, one for each candidate of each, under
	// State.mu.
	entries []*entry
}

// NewSet returns the Set of a snapshot that names no AIModel yet.
func (s *State) NewSet() *Set { return &Set{state: s} }

// Router returns the Router of the AIModel for the requests of one ai Upstream. A
// rate limit or a spend cap for which the provider names no time cools a candidate
// for openDuration, which is circuitBreaker.openDuration of the Upstream. With 0 it
// does not cool then, just as the breaker lets a probe through at once.
func (s *Set) Router(m *modelcall.Model, openDuration time.Duration) modelcall.Router {
	r := &router{state: s.state, model: m, openDuration: openDuration}
	s.state.mu.Lock()
	defer s.state.mu.Unlock()
	for _, c := range m.Candidates {
		e := s.state.take(name{m.Name, c.Name}, targetOf(c))
		s.entries, r.entries = append(s.entries, e), append(r.entries, e)
	}
	return r
}

// Close lets go of what the snapshot names, once no request uses its Routers any
// more: the State drops what no other open Set names. Only the first Close counts.
// It never fails.
func (s *Set) Close() error {
	s.state.mu.Lock()
	defer s.state.mu.Unlock()
	for _, e := range s.entries {
		s.state.drop(e)
	}
	s.entries = nil
	return nil
}

// take returns the entry for the target of the candidate, a new one where there is
// none, with one user more. s.mu is held.
func (s *State) take(n name, t target) *entry {
	for _, e := range s.entries[n] {
		if reflect.DeepEqual(e.target, t) {
			e.users++
			return e
		}
	}
	e := &entry{name: n, target: t, users: 1}
	s.entries[n] = append(s.entries[n], e)
	return e
}

// drop takes a user off e, and forgets e after the last one. s.mu is held.
func (s *State) drop(e *entry) {
	if e.users--; e.users > 0 {
		return
	}
	left := slices.DeleteFunc(s.entries[e.name], func(o *entry) bool { return o == e })
	if len(left) == 0 {
		delete(s.entries, e.name)
		return
	}
	s.entries[e.name] = left
}
