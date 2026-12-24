// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package harness

import (
	"context"
	"errors"
	"io"
	"strconv"
	"sync"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/secret"
	"github.com/ravindu-rev/ruralz/internal/statestore"
)

// Clock is the host clock of a harness. The time the guest reads through
// clock_now and WASI's clock_time_get starts where NewClock or Set puts it
// and moves with the base clock, on which the host's call deadlines,
// instantiation limit, State Store timeouts and latency run: ruralz plugin
// test passes clock.Real(), so a limit case meets the deadline a Node
// enforces, and Ruralz's suites pass a manually advanced clock, so a limit
// fires only when the test advances it
// (docs/engineering/03-testing-and-quality-strategy.md "Hermetic rule
// scope"). The host measures the time a call ran before it parked on the
// guest time, so it moves with the base too.
type Clock struct {
	mu   sync.Mutex
	base clock.Clock
	// shift is the guest time minus the base time.
	shift time.Duration
}

// NewClock returns a Clock reading now, moving with base.
func NewClock(now time.Time, base clock.Clock) *Clock {
	return &Clock{base: base, shift: now.Sub(base.Now())}
}

// Set moves the time the guest reads to t; the base and its timers stay.
func (c *Clock) Set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.shift = t.Sub(c.base.Now())
}

// offset returns the guest time minus the base time.
func (c *Clock) offset() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.shift
}

// Now implements clock.Clock: the guest time.
func (c *Clock) Now() time.Time { return c.base.Now().Add(c.offset()) }

// Since implements clock.Clock against Now.
func (c *Clock) Since(t time.Time) time.Duration { return c.Now().Sub(t) }

// NewTimer implements clock.Clock on the base.
func (c *Clock) NewTimer(d time.Duration) clock.Timer { return c.base.NewTimer(d) }

// AfterFunc implements clock.Clock on the base.
func (c *Clock) AfterFunc(d time.Duration, f func()) clock.Timer { return c.base.AfterFunc(d, f) }

// NewTimerAt implements clock.Clock: the timer fires when the guest time
// reaches t, on the base.
func (c *Clock) NewTimerAt(t time.Time) clock.Timer { return c.base.NewTimerAt(t.Add(-c.offset())) }

// AfterFuncAt implements clock.Clock: f runs when the guest time reaches
// t, on the base.
func (c *Clock) AfterFuncAt(t time.Time, f func()) clock.Timer {
	return c.base.AfterFuncAt(t.Add(-c.offset()), f)
}

// Sleep implements clock.Clock on the base.
func (c *Clock) Sleep(ctx context.Context, d time.Duration) error { return c.base.Sleep(ctx, d) }

var _ clock.Clock = (*Clock)(nil)

// Random is the host random source of a harness: a deterministic stream
// from its seed, or the error Fail set, which the host meets as a fault
// of its random source.
type Random struct {
	mu   sync.Mutex
	next byte
	err  error
}

// NewRandom returns a Random whose stream starts at seed and counts up.
func NewRandom(seed byte) *Random { return &Random{next: seed} }

// Fail makes every later read fail with err; nil restores the stream.
func (r *Random) Fail(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.err = err
}

// Read implements io.Reader.
func (r *Random) Read(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err != nil {
		return 0, r.err
	}
	for i := range p {
		p[i] = r.next
		r.next++
	}
	return len(p), nil
}

var _ io.Reader = (*Random)(nil)

// StateStore is the State Store of a harness: the rzplg: keys of plugin
// State Store calls in memory, each increment's key expiring its ttl
// after it is created on the harness Clock, failures injected per call,
// and a latency of its blocking calls, measured against each call's State
// Store timeout as a Node's State client does.
type StateStore struct {
	mu      sync.Mutex
	clk     *Clock
	values  map[string]int64
	expires map[string]time.Time
	fail    []*statestore.Error
	delay   time.Duration
	// Calls counts the blocking calls; Writes the post-commit writes.
	Calls, Writes int
}

// NewStateStore returns an empty StateStore on clk.
func NewStateStore(clk *Clock) *StateStore {
	return &StateStore{clk: clk, values: map[string]int64{}, expires: map[string]time.Time{}}
}

// FailNext makes the next calls fail, one error each, in order:
// statestore.ErrTimeout, ErrFailed and ErrBreakerOpen are what a Node's
// State client reports, which the guest reads as ERR_UNAVAILABLE.
func (s *StateStore) FailNext(errs ...*statestore.Error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fail = append(s.fail, errs...)
}

// Delay makes every later blocking call take d on the harness Clock's
// base before it answers, as a slow State Store does: the guest stays
// parked that long, its call deadline stopped
// (docs/architecture/05-wasm-plugin-system.md "Contract"). A call whose
// State Store timeout is shorter fails with statestore.ErrTimeout once
// that timeout passes. 0 answers at once.
func (s *StateStore) Delay(d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.delay = d
}

// wait waits out the delay, or the calls' State Store timeout when that is
// shorter, on the harness Clock's base, reporting whether the calls are
// answered: false when the timeout passed first or ctx ended.
func (s *StateStore) wait(ctx context.Context, calls []*statestore.Call) bool {
	s.mu.Lock()
	d := s.delay
	s.mu.Unlock()
	answered := true
	for _, c := range calls {
		if c.Timeout > 0 && c.Timeout < d {
			d, answered = c.Timeout, false
		}
	}
	if d > 0 && s.clk.Sleep(ctx, d) != nil {
		return false
	}
	return answered
}

// Value returns the integer of key, the full rzplg: key, and whether it
// is live.
func (s *StateStore) Value(key string) (int64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expire(key)
	v, ok := s.values[key]
	return v, ok
}

// expire drops key when it expired.
func (s *StateStore) expire(key string) {
	if at, ok := s.expires[key]; ok && !s.clk.Now().Before(at) {
		delete(s.values, key)
		delete(s.expires, key)
	}
}

// set sets key, a full rzplg: key, to n without an expiry.
func (s *StateStore) set(key string, n int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.values[key] = n
	delete(s.expires, key)
}

// incr adds delta to key, giving a new key ttl.
func (s *StateStore) incr(key string, delta int64, ttl time.Duration) int64 {
	s.expire(key)
	v, ok := s.values[key]
	if !ok && ttl > 0 {
		s.expires[key] = s.clk.Now().Add(ttl)
	}
	v += delta
	s.values[key] = v
	return v
}

// answer answers one blocking call, or fails it with the next injected
// error.
func (s *StateStore) answer(c *statestore.Call) {
	s.Calls++
	c.Done = true
	if len(s.fail) > 0 {
		c.Err, s.fail = s.fail[0], s.fail[1:]
		return
	}
	switch c.Kind {
	case statestore.OpPluginGet:
		s.expire(c.Plugin.Key)
		if v, ok := s.values[c.Plugin.Key]; ok {
			c.Plugin.Found, c.Plugin.Value = true, []byte(strconv.FormatInt(v, 10))
		}
	case statestore.OpPluginIncr:
		c.Plugin.N = s.incr(c.Plugin.Key, c.Plugin.Delta, c.Plugin.TTL)
	default:
		c.Err = statestore.ErrUnsupported
	}
}

// Consume implements statestore.Store.
func (s *StateStore) Consume(ctx context.Context, _ *statestore.RequestBudget, calls []*statestore.Call) int {
	s.blocking(ctx, calls)
	return max(len(calls), 1)
}

// Read implements statestore.Store.
func (s *StateStore) Read(ctx context.Context, _ *statestore.RequestBudget, calls []*statestore.Call) {
	s.blocking(ctx, calls)
}

// blocking answers blocking calls after the delay, or fails them with
// statestore.ErrTimeout when their State Store timeout passes or ctx ends
// first.
func (s *StateStore) blocking(ctx context.Context, calls []*statestore.Call) {
	waited := s.wait(ctx, calls)
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range calls {
		if !waited {
			s.Calls++
			c.Done, c.Err = true, statestore.ErrTimeout
			continue
		}
		s.answer(c)
	}
}

// Write implements statestore.Store: an onLog increment applies at once.
func (s *StateStore) Write(_ context.Context, batch []*statestore.Write) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, w := range batch {
		s.Writes++
		if w.Kind == statestore.OpPluginIncr {
			s.incr(w.Plugin.Key, w.Plugin.Delta, w.Plugin.TTL)
		}
		w.Applied = true
	}
}

// Enqueue implements statestore.Enqueuer: the post-commit write applies
// at once.
func (s *StateStore) Enqueue(_ statestore.WriteClass, w *statestore.Write) bool {
	s.Write(context.Background(), []*statestore.Write{w})
	return true
}

// AdmitStoreBytes implements statestore.Store.
func (*StateStore) AdmitStoreBytes(statestore.CacheKey, int) bool { return true }

// Supports implements statestore.Store: the commands of every driver.
func (*StateStore) Supports(statestore.Capability) bool { return true }

// RoundTrips implements statestore.Store: every call is one round trip.
func (*StateStore) RoundTrips() bool { return true }

var (
	_ statestore.Store    = (*StateStore)(nil)
	_ statestore.Enqueuer = (*StateStore)(nil)
)

// secrets is the resolved secret table of a harness.
type secrets map[secret.Ref][]byte

// Get implements secret.Store.
func (s secrets) Get(r secret.Ref) (secret.Value, bool) {
	b, ok := s[r]
	if !ok {
		return secret.Value{}, false
	}
	return secret.NewValue(b), true
}

// Watch implements secret.Store: a harness never rotates.
func (secrets) Watch(secret.Ref, func(secret.Value) error) func() { return func() {} }

// errNoRequest reports a Phase call on an ended request.
var errNoRequest = errors.New("harness: the request has ended")
