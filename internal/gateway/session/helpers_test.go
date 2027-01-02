// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package session

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/config/canonical"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/gateway/enrollment"
	"github.com/ravindu-rev/ruralz/internal/gateway/lkg"
	"github.com/ravindu-rev/ruralz/internal/gateway/reload"
	"github.com/ravindu-rev/ruralz/internal/gateway/rollout"
	"github.com/ravindu-rev/ruralz/internal/gateway/source"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
	"github.com/ravindu-rev/ruralz/internal/nodedir"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockcontrol"
)

// Tests of a Control-mode Node's session over its real Store, Enroller and
// client, against a scripted Ruralz Control on loopback TLS.

const (
	testCluster     = "prod-eu-west"
	testEnvironment = "prod"
	testVersion     = "0.2.0"
	// maxContent is the source size limit of the test Node.
	maxContent = 1 << 20
	// bound is the real-time limit of a wait for something the session
	// does; a passing test never needs it.
	bound = 30 * time.Second
)

func start() time.Time { return time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC) }

// levels are the schema levels of the test Node.
func levels() map[string]uint32 { return map[string]uint32{"ruralz/v1alpha1": 2} }

// logBuffer is a log buffer goroutines share.
type logBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// count returns how many records at level hold text.
func (l *logBuffer) count(level, text string) int {
	n := 0
	for line := range strings.Lines(l.String()) {
		if strings.Contains(line, "level="+level) && strings.Contains(line, text) {
			n++
		}
	}
	return n
}

// counter is an emit.Counter.
type counter struct{ n atomic.Uint64 }

func (c *counter) Add(_ emit.Stripe, n uint64) { c.n.Add(n) }

// status is an emit.NodeStatus.
type status struct {
	mu sync.Mutex
	on map[catalog.Reason]bool
	// changes are the values of the reason detached, in order.
	changes []bool
}

func (s *status) SetDegraded(r catalog.Reason, source string, on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if source == "" {
		panic("a reason without a source")
	}
	if s.on == nil {
		s.on = map[catalog.Reason]bool{}
	}
	if s.on[r] != on {
		s.on[r] = on
		s.changes = append(s.changes, on)
	}
}

func (*status) SetCleartextHops(catalog.Hop, int) {}

func (s *status) detached() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.on[catalog.ReasonDetached]
}

// loader is a Loader that activates what it is offered, unless outcome or
// hold says otherwise. It answers under its lock, as reload.Loader does.
type loader struct {
	mu      sync.Mutex
	state   reload.State
	outcome func(d *source.Delivery) source.Outcome
	hold    bool
	// offered, promoted and answered report each call.
	offered  chan source.Load
	promoted chan promotion
	answered chan struct{}
}

// promotion is one Promote call.
type promotion struct {
	digest revision.Digest
	record *lkg.PromotionRecord
}

func newLoader() *loader {
	return &loader{offered: make(chan source.Load, 64), promoted: make(chan promotion, 64), answered: make(chan struct{}, 64)}
}

func (l *loader) Offer(ld source.Load) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.offered <- ld
	if l.hold {
		return
	}
	o := source.Outcome{Active: true}
	if l.outcome != nil {
		o = l.outcome(ld.Delivery)
	}
	l.finish(ld, o)
}

// finish answers a delivery with o; the caller holds mu.
func (l *loader) finish(ld source.Load, o source.Outcome) {
	d := ld.Delivery
	if o.Active {
		l.state.Active = revision.Revision{Digest: d.Digest, Content: d.Content}
		l.state.Record, l.state.Assignment = d.Record, d.Assignment
	}
	d.Done(o)
}

// answer answers a delivery the loader held.
func (l *loader) answer(ld source.Load, o source.Outcome) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.finish(ld, o)
}

func (l *loader) Promote(d revision.Digest, p *lkg.PromotionRecord) { l.promoted <- promotion{d, p} }

func (l *loader) SourceAnswered() { l.answered <- struct{}{} }

func (l *loader) State() reload.State {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.state
}

// set changes the loader's state or behavior.
func (l *loader) set(f func(l *loader)) {
	l.mu.Lock()
	defer l.mu.Unlock()
	f(l)
}

// rig is a Node's session and the Ruralz Control it dials.
type rig struct {
	t       testing.TB
	clk     *clocktest.Fake
	srv     *mockcontrol.Server
	dir     *nodedir.Dir
	lock    *nodedir.Lock
	token   string
	log     *logBuffer
	store   *enrollment.Store
	loader  *loader
	tracker *rollout.Tracker
	status  *status
	ready   atomic.Bool
	// jitter is what the backoff draws, in thousandths.
	jitter              atomic.Int64
	reconnected, failed counter

	cfg    Config
	s      *Session
	served chan struct{}
	cancel context.CancelFunc
	// fault receives the panic of Serve, which fails a test that does not
	// take it.
	fault chan *goroutine.Fault
}

// newRig returns a Node that holds the lock of a new data directory and an
// Enrollment token, and whose session does not run yet.
func newRig(t testing.TB) *rig {
	t.Helper()
	clk := clocktest.New(start())
	r := &rig{
		t: t, clk: clk, log: &logBuffer{}, loader: newLoader(), tracker: rollout.New(1), status: &status{},
		srv: mockcontrol.Serve(t, mockcontrol.NewAuthority(t, clk, testCluster, testEnvironment)),
	}
	r.jitter.Store(500)
	r.ready.Store(true)
	r.token = r.srv.TokenFile(t)
	dir, err := nodedir.Open(filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	if r.lock, err = dir.TryLock(); errors.Is(err, errors.ErrUnsupported) {
		t.Skipf("flock unsupported: %v", err)
	} else if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.lock.Release() })
	r.dir = dir
	r.store = r.newStore()
	r.cfg = Config{
		Store: r.store, Enroller: r.newEnroller(r.store), Ready: r.ready.Load, Rollouts: r.tracker, Version: testVersion, SchemaLevels: levels(),
		MaxContent: maxContent, Status: r.status, Metrics: Metrics{Reconnected: &r.reconnected, Failed: &r.failed}, Clock: clk,
		Rand: r.random, Logger: r.logger(),
	}
	r.dialsTo(r.srv)
	return r
}

// random is what the session draws for the random part of its waits.
func (r *rig) random() float64 { return float64(r.jitter.Load()) / 1000 }

// dialsTo makes the Node dial Ruralz Control at srvs, the addresses of its
// RURALZ_CONFIG in their order. Call it before the session is made.
func (r *rig) dialsTo(srvs ...*mockcontrol.Server) {
	r.t.Helper()
	list := make([]Address, len(srvs))
	for i, srv := range srvs {
		c, err := controlstream.NewClient(controlstream.ClientOptions{Address: srv.Address, ServerCAs: r.store.ServerCAs, Certificate: r.store.Certificate, Cluster: r.store.Cluster, Clock: r.clk})
		if err != nil {
			r.t.Fatal(err)
		}
		list[i] = Address{HostPort: srv.Address, Client: c}
	}
	r.reaches(list...)
}

// reaches makes the Node dial Ruralz Control at the addresses of list.
func (r *rig) reaches(list ...Address) {
	r.t.Helper()
	a, err := NewAddresses(AddressesConfig{
		List: list, Enrolled: func() bool { return r.store.Current() != nil }, Clock: r.clk, Rand: r.random, Logger: r.logger(),
	})
	if err != nil {
		r.t.Fatal(err)
	}
	r.cfg.Addresses = a
}

// logger returns a logger to r.log.
func (r *rig) logger() *slog.Logger {
	return slog.New(slog.NewTextHandler(r.log, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

// newStore returns a Store over the Node's data directory, as each process
// that serves the Node has one.
func (r *rig) newStore() *enrollment.Store {
	r.t.Helper()
	s, err := enrollment.NewStore(enrollment.Config{Dir: r.dir, Lock: func() *nodedir.Lock { return r.lock }, Clock: r.clk, Logger: r.logger()})
	if err != nil {
		r.t.Fatal(err)
	}
	return s
}

// newEnroller returns an Enroller of store that redeems the token file at the
// address the Node uses.
func (r *rig) newEnroller(store *enrollment.Store) *enrollment.Enroller {
	r.t.Helper()
	e, err := enrollment.NewEnroller(enrollment.EnrollerConfig{
		Store: store, Credentials: enrollment.TokenFile{Path: r.token}, Version: testVersion, SchemaLevels: levels(), Clock: r.clk, Logger: r.logger(),
		Dial: func(cred enrollment.Credential) (enrollment.Caller, error) {
			return r.cfg.Addresses.Caller(func(address string) (enrollment.Caller, error) {
				return controlstream.NewClient(controlstream.ClientOptions{
					Address: address, ServerCAs: func() []string { return []string{cred.ServerCA} }, Cluster: func() string { return cred.Cluster }, Clock: r.clk,
				})
			}), nil
		},
	})
	if err != nil {
		r.t.Fatal(err)
	}
	return e
}

// enrollFunc is an Enroller of one function.
type enrollFunc func(ctx context.Context) error

func (f enrollFunc) Enroll(ctx context.Context) error { return f(ctx) }

// enroll enrolls the Node before its session runs.
func (r *rig) enroll() *enrollment.Identity {
	r.t.Helper()
	if err := r.cfg.Enroller.Enroll(r.t.Context()); err != nil {
		r.t.Fatal(err)
	}
	return r.store.Current()
}

// wants reports whether the Node has to enroll, without taking the wake-up
// of the loop that does.
func (r *rig) wants() bool {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	return r.s.want != wantNone
}

// newToken writes a new token to the token file.
func (r *rig) newToken() {
	r.t.Helper()
	mockcontrol.WriteToken(r.t, r.token, r.srv.Token(r.t))
}

// serve makes the session of r.cfg and serves it until the test ends; it
// does not dial before start or run.
func (r *rig) serve() {
	r.t.Helper()
	s, err := New(r.cfg)
	if err != nil {
		r.t.Fatal(err)
	}
	s.Attach(r.loader)
	ctx, cancel := context.WithCancel(r.t.Context())
	r.s, r.cancel, r.served, r.fault = s, cancel, make(chan struct{}), make(chan *goroutine.Fault, 1)
	go func() {
		defer close(r.served)
		f := goroutinetest.Caught(func() {
			if err := s.Serve(ctx); err != nil {
				r.t.Errorf("Serve() = %v", err)
			}
		})
		if f != nil {
			r.fault <- f
		}
	}()
	r.t.Cleanup(func() {
		cancel()
		r.wait("Serve to return", r.served)
		select {
		case f := <-r.fault:
			r.t.Errorf("Serve ended with a %v", f)
		default:
		}
	})
}

// run hands the loader every delivery, as the loader does once its boot
// ended.
func (r *rig) run() {
	r.t.Helper()
	ctx, cancel := context.WithCancel(r.t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := r.s.Run(ctx); err != nil {
			r.t.Errorf("Run() = %v", err)
		}
	}()
	r.t.Cleanup(func() {
		cancel()
		r.wait("Run to return", done)
	})
}

// start serves an enrolled Node's session past its boot.
func (r *rig) start() {
	r.t.Helper()
	if r.store.Current() == nil {
		r.enroll()
	}
	r.serve()
	r.s.Start()
	r.run()
}

// attach accepts the Node's next stream and answers its first Heartbeat,
// which attaches the Node.
func (r *rig) attach() *mockcontrol.Stream {
	r.t.Helper()
	return r.attachTo(r.srv)
}

// attachTo is attach at the address of srv.
func (r *rig) attachTo(srv *mockcontrol.Server) *mockcontrol.Stream {
	r.t.Helper()
	st := srv.Accept(r.t)
	st.Heartbeat(r.t)
	st.Reply(r.t, nil, -1, 0)
	get(r, "the Node to be attached", r.loader.answered)
	return st
}

// offer returns the next load the loader got.
func (r *rig) offer() source.Load {
	r.t.Helper()
	return get(r, "a delivery", r.loader.offered)
}

// get returns the next value of ch, bounded in real time.
func get[T any](r *rig, what string, ch <-chan T) T {
	r.t.Helper()
	t := time.NewTimer(bound)
	defer t.Stop()
	select {
	case v := <-ch:
		return v
	case <-t.C:
		r.t.Fatalf("timed out waiting for %s; the log:\n%s", what, r.log)
	}
	panic("unreachable")
}

// wait waits until ch is closed.
func (r *rig) wait(what string, ch <-chan struct{}) {
	r.t.Helper()
	get(r, what, ch)
}

// eventually waits until ok holds.
func (r *rig) eventually(what string, ok func() bool) {
	r.t.Helper()
	for deadline := time.Now().Add(bound); !ok(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			r.t.Fatalf("timed out waiting for %s; the log:\n%s", what, r.log)
		}
	}
}

// due waits until a timer of the session is due in d.
func (r *rig) due(d time.Duration) {
	r.t.Helper()
	ctx, cancel := context.WithTimeout(r.t.Context(), bound)
	defer cancel()
	if err := r.clk.BlockUntilDue(ctx, r.clk.Now().Add(d)); err != nil {
		r.t.Fatalf("no timer is due in %v; the log:\n%s", d, r.log)
	}
}

// pass waits until a timer of the session is due in d and lets d pass.
func (r *rig) pass(d time.Duration) {
	r.t.Helper()
	r.due(d)
	r.clk.Advance(d)
}

// beat makes the Node send a Heartbeat, the last after everything it sent
// before, and returns it.
func (r *rig) beat(st *mockcontrol.Stream) {
	r.t.Helper()
	r.pass(controlstream.HeartbeatInterval)
	st.Heartbeat(r.t)
}

// quiet checks that the Node sent no answer: the Heartbeat that follows is
// the next thing it sends.
func (r *rig) quiet(st *mockcontrol.Stream) {
	r.t.Helper()
	r.beat(st)
	st.Quiet(r.t)
}

// document returns a canonical document of one Upstream per name, each at
// rev.
func document(rev string, names ...string) []byte {
	names = slices.Clone(names)
	slices.Sort(names)
	forms := make([]string, len(names))
	for i, n := range names {
		forms[i] = `{"kind":"Upstream","metadata":{"name":"` + n + `"},"spec":{"endpoints":[{"address":"` + n + "-" + rev + `:80"}]}}`
	}
	return []byte(`{"format":"` + canonical.Format + `","resources":[` + strings.Join(forms, ",") + `]}`)
}
