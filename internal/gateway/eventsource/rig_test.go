// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package eventsource

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress/ingresstest"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/retire"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

const (
	// orders is the source of a rig, and topic what its messages have.
	orders = "orders"
	topic  = "orders/created"
	// patience is how long a test waits for something that has to happen; only one that
	// fails waits so long.
	patience = 30 * time.Second
)

// kinds are the brokers that differ in what a source may do with a message.
func kinds() map[string]ingresstest.Kind {
	return map[string]ingresstest.Kind{"kafka": ingresstest.Kafka, "nats": ingresstest.JetStream, "mqtt": ingresstest.MQTT}
}

// eachKind runs f for each kind of broker.
func eachKind(t *testing.T, f func(t *testing.T, kind ingresstest.Kind)) {
	t.Helper()
	for _, name := range slices.Sorted(maps.Keys(kinds())) {
		t.Run(name, func(t *testing.T) { f(t, kinds()[name]) })
	}
}

// rig is an Engine whose broker, Runner and dead letters are in memory. Its tests run one
// after the other, so that each can check that it leaves no goroutine behind.
type rig struct {
	t       *testing.T
	kind    ingresstest.Kind
	clk     *clocktest.Fake
	snaps   *retire.Holder
	broker  *ingresstest.Broker
	runner  *ingresstest.Runner
	letters *post
	budget  *body.Budget
	status  *status
	log     *logbook
	way     *way
	draw    *draw
	engine  *Engine
	// stop ends the Run of the engine, and returns the fault of the Node with which that ended
	// before. broke is set once the test has seen the fault that it made (breaks).
	stop  func() *goroutine.Fault
	broke bool
	// opens makes the consumers, which the broker does unless a test says otherwise.
	opens atomic.Pointer[ingress.Open]

	// source is the source as the next Revision has it, and limits are its limits.
	source snapshot.EventSource
	limits snapshot.Limits

	mu      sync.Mutex
	metrics []*meter
	// ran are the attempts whose Revision had a place for the message.
	ran []ingress.Arrival
}

// newRig returns a rig whose Engine has no source yet, for a Kafka with two partitions.
// change, when not nil, changes what the Engine gets.
func newRig(t *testing.T, kind ingresstest.Kind, change func(*Config)) *rig {
	t.Helper()
	r := &rig{
		t: t, kind: kind, clk: clocktest.New(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)), broker: ingresstest.NewBroker(t, kind, 2),
		runner: ingresstest.NewRunner(), status: &status{}, log: &logbook{}, draw: &draw{}, budget: body.NewBudget(64<<20, nil),
		source: snapshot.EventSource{
			Name: orders, Upstream: "events", Protocol: v1alpha1.UpstreamProtocolMQTT, Topics: []string{topic}, Group: "ruralz", Attempts: 3,
			OnPoison: v1alpha1.EventPoisonActionPause, DeadLetters: "rejected", MaxInFlight: 1,
		},
		limits: snapshot.Limits{MaxRequestBodyBytes: 10 << 20, MaxRequestHeaderBytes: 64 << 10, MaxBufferedBytes: 64 << 20},
	}
	r.way = newWay(r.clk, "a")
	switch kind {
	case ingresstest.Kafka:
		r.source.Protocol, r.source.MaxInFlight = v1alpha1.UpstreamProtocolKafka, 0
		r.source.Start, r.source.MaxFetchBytes = v1alpha1.EventStartEarliest, 1<<20
	case ingresstest.JetStream:
		r.source.Protocol, r.source.Start, r.source.Stream = v1alpha1.UpstreamProtocolNATS, v1alpha1.EventStartEarliest, "ORDERS"
	case ingresstest.MQTT:
	}
	r.source.Brokers = r.way
	r.snaps = retire.New(retire.Config{Clock: r.clk, Stripes: 2})
	r.letters = &post{r: r}
	r.letters.answer(func(*ingress.Letter) ingress.LetterEnding { return ingress.LetterEnding{Result: ingress.LetterSent} })
	r.answer(func(*ingress.Arrival) ingress.Ending { return ok() })
	open := ingress.Open(r.broker.Open)
	r.opens.Store(&open)
	opens := ingress.Open(func(s ingress.Subscription) (ingress.Consumer, error) { return (*r.opens.Load())(s) })
	c := Config{
		Snapshots: r.snaps, Runner: pinning{r}, Letters: r.letters, Budget: r.budget, Status: r.status, Clock: r.clk, Rand: r.draw,
		Log: slog.New(slog.NewJSONHandler(r.log, nil)),
		Consumers: map[v1alpha1.UpstreamProtocol]ingress.Open{
			v1alpha1.UpstreamProtocolKafka: opens, v1alpha1.UpstreamProtocolNATS: opens, v1alpha1.UpstreamProtocolMQTT: opens,
		},
	}
	if change != nil {
		change(&c)
	}
	r.engine = New(c)
	ctx, cancel := context.WithCancel(context.Background())
	ended := goroutinetest.Run(t, "the Run of the Engine", func() { _ = r.engine.Run(ctx) })
	r.stop = sync.OnceValue(func() *goroutine.Fault {
		cancel()
		return ended()
	})
	t.Cleanup(r.end)
	return r
}

// breaks waits for the fault of the Node that the test made with goroutinetest, and checks
// that the Run of the Engine ended with it.
func (r *rig) breaks() {
	r.t.Helper()
	select {
	case <-r.engine.work.Faulted():
	case <-time.After(patience):
		r.t.Fatal("waited in vain for a fault of the Node")
	}
	r.broke = true
	goroutinetest.Check(r.t, r.stop())
}

// run returns a rig whose source takes messages.
func run(t *testing.T, kind ingresstest.Kind, change func(src *snapshot.EventSource)) *rig {
	t.Helper()
	r := newRig(t, kind, nil)
	r.activate(change)
	r.await("the source to take messages", r.broker.Taking)
	return r
}

// activate publishes a Revision whose source is the one of the Revision before, as change
// leaves it when that is not nil.
func (r *rig) activate(change func(src *snapshot.EventSource)) {
	r.t.Helper()
	if change != nil {
		change(&r.source)
	}
	r.publish(r.source)
}

// publish publishes a Revision with these sources.
func (r *rig) publish(sources ...snapshot.EventSource) {
	r.t.Helper()
	snap := &snapshot.Snapshot{EventSources: map[string]*snapshot.EventSource{}, Gateway: snapshot.Gateway{Limits: r.limits}}
	for _, src := range sources {
		m := &meter{}
		src.Topics, src.Metrics = slices.Clone(src.Topics), m.handles()
		snap.EventSources[src.Name] = &src
		r.mu.Lock()
		r.metrics = append(r.metrics, m)
		r.mu.Unlock()
	}
	if err := r.snaps.WaitActivate(r.t.Context()); err != nil {
		r.t.Fatal(err)
	}
	if _, err := r.snaps.Publish(snap); err != nil {
		r.t.Fatal(err)
	}
	r.engine.Refresh()
}

// orders returns the source of the rig.
func (r *rig) orders() *source {
	r.engine.mu.Lock()
	defer r.engine.mu.Unlock()
	return r.engine.sources[orders]
}

// closing returns the consumers of s that are on their way out.
func (s *source) closing() (out []*consumer) {
	s.e.mu.Lock()
	defer s.e.mu.Unlock()
	for c := range s.e.closing {
		if c.s == s {
			out = append(out, c)
		}
	}
	return out
}

// await waits until cond holds.
func (r *rig) await(what string, cond func() bool) {
	r.t.Helper()
	for over := time.After(patience); !cond(); {
		select {
		case <-over:
			r.t.Fatalf("waited in vain for %s\n%s", what, stacks())
		case <-time.After(time.Millisecond):
		}
	}
}

// waits returns once a message or a source waits for d from now.
func (r *rig) waits(d time.Duration) {
	r.t.Helper()
	ctx, cancel := context.WithTimeout(r.t.Context(), patience)
	defer cancel()
	if err := r.clk.BlockUntilAwaited(ctx, r.clk.Now().Add(d)); err != nil {
		r.t.Fatalf("nothing waits for %v", d)
	}
}

// endsIn returns once something is to end in d from now, whoever waits for it.
func (r *rig) endsIn(d time.Duration) {
	r.t.Helper()
	ctx, cancel := context.WithTimeout(r.t.Context(), patience)
	defer cancel()
	if err := r.clk.BlockUntilDue(ctx, r.clk.Now().Add(d)); err != nil {
		r.t.Fatalf("nothing ends in %v", d)
	}
}

// due is waits, and then lets that time pass.
func (r *rig) due(d time.Duration) {
	r.t.Helper()
	r.waits(d)
	r.clk.Advance(d)
}

// pinning is the ingress.Runner of a rig. Like that of a Node it takes the Revision before
// anything else, so before the attempt is one that has begun: a Revision that the test
// activates after that is none of this attempt.
type pinning struct{ r *rig }

// pinned is the key of the Revision in the context of an attempt.
type pinned struct{}

// Run implements ingress.Runner.
func (p pinning) Run(ctx context.Context, a *ingress.Arrival) ingress.Ending {
	return p.r.runner.Run(context.WithValue(ctx, pinned{}, p.r.snaps.Active()), a)
}

// answer has f answer every attempt, unless its Revision has no place for the message.
func (r *rig) answer(f func(a *ingress.Arrival) ingress.Ending) {
	r.answerWith(func(_ context.Context, a *ingress.Arrival) ingress.Ending { return f(a) })
}

func (r *rig) answerWith(f func(ctx context.Context, a *ingress.Arrival) ingress.Ending) {
	r.runner.Answer(func(ctx context.Context, a *ingress.Arrival) ingress.Ending {
		if snap, _ := ctx.Value(pinned{}).(*snapshot.Snapshot); snap == nil || !a.Fits(snap) {
			return ingress.Ending{Superseded: true}
		}
		r.mu.Lock()
		r.ran = append(r.ran, *a)
		r.mu.Unlock()
		return f(ctx, a)
	})
}

// script has the attempts of every message end one after the other as these, the last of
// which goes on.
func (r *rig) script(endings ...ingress.Ending) {
	var mu sync.Mutex
	n := 0
	r.answer(func(*ingress.Arrival) ingress.Ending {
		mu.Lock()
		defer mu.Unlock()
		e := endings[min(n, len(endings)-1)]
		n++
		return e
	})
}

// block has every attempt from now on wait until it gets its ending from the channel. One
// that is cut off ends before.
func (r *rig) block() chan<- ingress.Ending {
	c := make(chan ingress.Ending)
	r.answerWith(func(ctx context.Context, _ *ingress.Arrival) ingress.Ending {
		select {
		case e := <-c:
			return e
		case <-ctx.Done():
			return ingress.Ending{}
		}
	})
	return c
}

// send stores a message with this value, in partition 0 of a Kafka.
func (r *rig) send(value string) { r.sendTo(0, value) }

func (r *rig) sendTo(partition int, value string) {
	r.broker.Publish(partition, ingress.Message{Topic: topic, Value: []byte(value)})
}

// confirmed waits until the broker has no message that nobody has confirmed.
func (r *rig) confirmed() {
	r.t.Helper()
	r.await("every message to be confirmed", func() bool { return len(r.broker.Unconfirmed()) == 0 })
}

// attempts returns the numbers that the attempts of the message with this value had.
func (r *rig) attempts(value string) (numbers []int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, a := range r.ran {
		if string(a.Value) == value {
			numbers = append(numbers, a.Attempt)
		}
	}
	return numbers
}

// total returns what of adds up to over the Revisions so far.
func (r *rig) total(of func(m *meter) int64) (n int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, m := range r.metrics {
		n += of(m)
	}
	return n
}

// The sums of the metrics.
func (r *rig) ends(result int) int64 {
	return r.total(func(m *meter) int64 { return m.messages[result].Load() })
}
func (r *rig) holds() int64  { return r.total(func(m *meter) int64 { return m.holds.Load() }) }
func (r *rig) held() int64   { return r.total(func(m *meter) int64 { return m.held.Load() }) }
func (r *rig) paused() int64 { return r.total(func(m *meter) int64 { return m.paused.Load() }) }
func (r *rig) expiries() int64 {
	return r.total(func(m *meter) int64 { return m.expiries.Load() })
}

// lags has the Engine measure, and returns what the source then has as its lag in each
// Revision so far, and nothing where it has no series.
func (r *rig) lags() (all []string) {
	r.engine.Measure()
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, m := range r.metrics {
		all = append(all, m.lag.String())
	}
	return all
}

// end drains the Engine, and checks that nothing is left of its sources and that there was
// no fault of the Node but one that the test made.
func (r *rig) end() {
	r.engine.End()
	ctx, cancel := context.WithTimeout(context.Background(), patience)
	defer cancel()
	err := r.engine.Wait(ctx)
	if f := r.stop(); f != nil && !r.broke {
		r.t.Errorf("a fault of the Node: %v", f)
	}
	if err != nil {
		r.t.Error(err)
		return
	}
	r.check()
}

// check checks that the sources, all of which have ended, have given back what they had.
func (r *rig) check() {
	r.t.Helper()
	r.await("the last goroutine to end", func() bool { return !working(stacks()) })
	if used := r.budget.Used(); used != 0 {
		r.t.Errorf("%d bytes of the buffer budget are taken", used)
	}
	if n := r.way.lent(); n != 0 {
		r.t.Errorf("%d leases are not released", n)
	}
	if n := len(r.broker.Consumers()); n != 0 {
		r.t.Errorf("%d consumers are open", n)
	}
	if down := r.status.down(); len(down) != 0 {
		r.t.Errorf("the Node is degraded by %v", down)
	}
	if lags := r.lags(); strings.Join(lags, "") != "" {
		r.t.Errorf("the sources have the lags %q", lags)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, m := range r.metrics {
		if held, paused := m.held.Load(), m.paused.Load(); held != 0 || paused != 0 {
			r.t.Errorf("source %d has %d held messages and %d paused partitions", i, held, paused)
		}
	}
	if n := r.clk.Pending(); n != 0 {
		r.t.Errorf("%d timers are armed", n)
	}
}

// working reports whether a goroutine of an Engine is among the stacks. Its Run is none: the
// one of another rig may go on.
func working(stacks string) bool {
	return slices.ContainsFunc(strings.Split(stacks, "\n\n"), func(stack string) bool {
		return !strings.Contains(stack, pkg+".(*Engine).Run(") &&
			slices.ContainsFunc([]string{"(*Engine)", "(*source)", "(*consumer)", "(*message)"}, func(s string) bool { return strings.Contains(stack, pkg+"."+s) })
	})
}

// stacks returns the stacks of all goroutines.
func stacks() string {
	buf := make([]byte, 1<<20)
	return string(buf[:runtime.Stack(buf, true)])
}

// Endings of attempts.
func ok() ingress.Ending { return ingress.Ending{Status: http.StatusOK, Reached: true} }

func broken() ingress.Ending { return ingress.Ending{Status: http.StatusBadGateway, Reached: true} }

func refused() ingress.Ending {
	return ingress.Ending{Status: http.StatusUnprocessableEntity, Reached: true}
}

func full() ingress.Ending {
	return ingress.Ending{Status: http.StatusServiceUnavailable, Code: "RZ-RT-005"}
}

// draw is a rand.Source that always draws the same, after so many faults.
type draw struct {
	v      atomic.Uint64
	faults atomic.Int64
}

func (d *draw) Uint64() uint64 {
	if d.faults.Add(-1) >= 0 {
		panic(errors.New("no randomness"))
	}
	return d.v.Load()
}

// meter has the metrics of a source in one Revision.
type meter struct {
	messages                      [emit.NumIngressResults]atomic.Int64
	holds, held, paused, expiries atomic.Int64
	lag                           maybe
}

func (m *meter) handles() *emit.EventSourceMetrics {
	h := &emit.EventSourceMetrics{
		Holds: number{&m.holds}, Held: number{&m.held}.gauge(), Paused: number{&m.paused}.gauge(), HoldExpiries: number{&m.expiries}, Lag: &m.lag,
	}
	for i := range h.Messages {
		h.Messages[i] = number{&m.messages[i]}
	}
	return h
}

// number is an emit.Counter, and with gauge an emit.Gauge.
type number struct{ v *atomic.Int64 }

func (n number) Add(_ emit.Stripe, d uint64) { n.v.Add(int64(d)) } //nolint:gosec // G115: a test counts a few messages.
func (n number) gauge() emit.Gauge           { return level(n) }

type level struct{ v *atomic.Int64 }

func (l level) Add(_ emit.Stripe, d int64) { l.v.Add(d) }
func (l level) Set(v int64)                { l.v.Store(v) }

// maybe is an emit.OptionalGauge.
type maybe struct{ v atomic.Pointer[int64] }

func (m *maybe) Set(v int64) { m.v.Store(&v) }
func (m *maybe) Clear()      { m.v.Store(nil) }

func (m *maybe) String() string {
	if v := m.v.Load(); v != nil {
		return strconv.FormatInt(*v, 10)
	}
	return ""
}

// status is an emit.NodeStatus that keeps event_source_down.
type status struct {
	mu      sync.Mutex
	sources map[string]bool
	changes []bool
}

func (s *status) SetDegraded(r catalog.Reason, source string, on bool) {
	if r != catalog.ReasonEventSourceDown {
		panic(r.String())
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sources == nil {
		s.sources = map[string]bool{}
	}
	if s.sources[source] = on; !on {
		delete(s.sources, source)
	}
	s.changes = append(s.changes, on)
}

func (*status) SetCleartextHops(catalog.Hop, int) {}

// down returns the sources that are down.
func (s *status) down() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Sorted(maps.Keys(s.sources))
}

// logbook takes the lines of a JSON log.
type logbook struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logbook) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

// has reports whether text is anywhere in the log.
func (b *logbook) has(text string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.Contains(b.buf.String(), text)
}

// lines returns the lines with the message msg.
func (b *logbook) lines(t *testing.T, msg string) (out []map[string]any) {
	t.Helper()
	b.mu.Lock()
	text := b.buf.String()
	b.mu.Unlock()
	for line := range strings.Lines(text) {
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatal(err)
		}
		if m["msg"] == msg {
			out = append(out, m)
		}
	}
	return out
}

// post is an ingress.Letters that answers as it is told.
type post struct {
	r *rig

	mu    sync.Mutex
	how   func(l *ingress.Letter) ingress.LetterEnding
	tries []ingress.Letter
}

// answer has f answer every letter.
func (p *post) answer(f func(l *ingress.Letter) ingress.LetterEnding) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.how = f
}

// Send implements ingress.Letters.
func (p *post) Send(_ context.Context, l *ingress.Letter) ingress.LetterEnding {
	p.mu.Lock()
	p.tries = append(p.tries, *l)
	how := p.how
	p.mu.Unlock()
	snap := p.r.snaps.Active()
	if snap == nil || !l.Fits(snap) || snap.EventSources[l.Listener].OnPoison != v1alpha1.EventPoisonActionDeadLetter {
		return ingress.LetterEnding{Result: ingress.LetterSuperseded}
	}
	return how(l)
}

// sent returns the tries so far to publish a letter.
func (p *post) sent() []ingress.Letter {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.tries)
}

// way is a snapshot.BrokerWay. A Revision with another way to the brokers has another one.
type way struct {
	clk  clock.Clock
	name string

	mu sync.Mutex
	// secret is the value that new leases sign in with, and fail why there is none.
	secret string
	fail   error
	leases map[*lease]struct{}
}

func newWay(clk clock.Clock, name string) *way {
	return &way{clk: clk, name: name, secret: "one", leases: map[*lease]struct{}{}}
}

type lease struct {
	w       *way
	secret  string
	changed func()
}

// Lease implements snapshot.BrokerWay.
func (w *way) Lease(changed func()) (snapshot.BrokerLease, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.fail != nil {
		return nil, w.fail
	}
	l := &lease{w: w, secret: w.secret, changed: changed}
	w.leases[l] = struct{}{}
	return l, nil
}

// Keep implements snapshot.BrokerWay.
func (w *way) Keep(b snapshot.BrokerLease) bool {
	l := b.(*lease)
	w.mu.Lock()
	defer w.mu.Unlock()
	_, mine := w.leases[l]
	return mine && l.secret == w.secret
}

// Connection implements snapshot.BrokerLease.
func (l *lease) Connection() messaging.Connection {
	return messaging.Connection{Addresses: []string{l.w.name}, Node: l.secret, Clock: l.w.clk}
}

// Release implements snapshot.BrokerLease.
func (l *lease) Release() {
	l.w.mu.Lock()
	defer l.w.mu.Unlock()
	if _, ok := l.w.leases[l]; !ok {
		panic(fmt.Sprintf("a lease of %s was released twice", l.w.name))
	}
	delete(l.w.leases, l)
}

// rotate gives the secret another value.
func (w *way) rotate(secret string) {
	w.mu.Lock()
	w.secret = secret
	tell := slices.Collect(maps.Keys(w.leases))
	w.mu.Unlock()
	for _, l := range tell {
		if l.secret != secret {
			l.changed()
		}
	}
}

// refuse has every lease fail with cause, or none any more with nil.
func (w *way) refuse(cause error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.fail = cause
}

func (w *way) lent() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.leases)
}

var errBadSecret = errors.New("the secret has no value that a broker could take")
