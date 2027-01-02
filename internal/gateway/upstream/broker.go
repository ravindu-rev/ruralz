// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package upstream

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/secret"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// codeUnresolved is a secret that the snapshot does not hold, or one whose value
// does not fit its use.
const codeUnresolved = "RZ-CFG-026"

// maxUnconfirmed is how many messages to one Upstream may wait for their
// confirmation on a Node (docs/architecture/07-multi-protocol.md "Connections to
// brokers").
const maxUnconfirmed = 1024

// RefusedError is a broker Upstream whose client takes no settings such as those
// of the Revision.
type RefusedError struct {
	// Upstream is its name.
	Upstream string
	// Err carries the code.
	Err error
}

// Error returns "upstream <name>: <coded error>".
func (e *RefusedError) Error() string { return "upstream " + e.Upstream + ": " + e.Err.Error() }

// Unwrap returns the coded error.
func (e *RefusedError) Unwrap() error { return e.Err }

// broker is what the runtime of a kafka, nats or mqtt Upstream has in the place
// of Endpoints, health and pools, which a broker's client sees to itself
// (docs/architecture/07-multi-protocol.md "Connections to brokers"): the clients,
// and the messages that wait for their confirmation.
type broker struct {
	rt *runtime
	// unconfirmed counts the messages that have a place (enter), those of every
	// snapshot and client of the Upstream together.
	unconfirmed atomic.Int64
	refusals    *refusals
	panics      *panics

	// mu guards the fields below and those of the links and their clients. Only the
	// locks of the Node's status and of Manager.ends are taken while it is held, and
	// nothing of a client is called.
	mu    sync.Mutex
	links map[string]*link
	// serving is the link of the active snapshot, nil while there is none. It is
	// its state that the Upstream reports.
	serving     *link
	unreachable bool
	// open counts the clients that are not closed yet, consumers included.
	open int
}

// newBroker returns the broker of rt, which no snapshot publishes to yet.
func newBroker(rt *runtime) *broker {
	return &broker{rt: rt, refusals: newRefusals(rt.m, rt.name), panics: newPanics(rt.m, rt.name), links: map[string]*link{}}
}

// link is where the messages of every snapshot go whose settings of an Upstream
// are equal (brokerSettings.key): the client that takes them, and beside it,
// once a secret has a new value, the one that takes its place.
type link struct {
	b   *broker
	set *brokerSettings
	// renewing is held while a client is opened, one at a time, and taken before
	// b.mu.
	renewing sync.Mutex
	// holders are what the snapshots lend the clients, oldest first. lender is the
	// last of them, and stays when that snapshot was the last one, as long as a
	// client is not closed.
	holders []*access
	lender  *access
	// cur takes the messages. next is connected with new secrets beside it.
	cur, next *brokerClient
	// clients counts those of the link that are not closed yet.
	clients int
}

// brokerClient is one client of a link.
type brokerClient struct {
	l    *link
	pub  messaging.Publisher
	with material

	state messaging.State
	// users counts the messages that it has, or is about to get. Once it takes no
	// more (retired) and the last of them has ended, idle is closed.
	users   int
	retired bool
	idle    chan struct{}
	// by is when it is closed at the latest, whatever it still has.
	by time.Time
}

// use gives u, which a snapshot compiles from c with the settings st, what its uses need:
// a link to publish through, a way for event sources, or both, which have nothing in
// common but the addresses. Nothing is opened yet. Manager.mu is held.
func (b *broker) use(u *Upstream, st *settings, c *Config, secrets secret.Store) error {
	if st.broker.publishes() && !c.ReadOnly {
		if err := b.join(u, st, secrets); err != nil {
			return err
		}
	}
	if c.Read {
		return b.read(u, st, secrets)
	}
	return nil
}

// join adds u, compiled for a snapshot with the settings st, to the snapshots that
// publish through the link of these settings, and follows the secrets from here on.
// Nothing is opened yet (link.renew). Manager.mu is held.
func (b *broker) join(u *Upstream, st *settings, secrets secret.Store) error {
	a, err := b.rt.m.lend(st, secrets, u.handles.Credential)
	if err != nil {
		return err
	}
	b.mu.Lock()
	l := b.links[st.broker.key]
	if l == nil {
		l = &link{b: b, set: st.broker}
		b.links[st.broker.key] = l
	}
	l.holders = append(l.holders, a)
	l.lender = a
	b.mu.Unlock()
	u.link, u.lent = l, a
	a.follow(b.rt, func() error { return l.rotated(a) })
	return nil
}

// leave takes back what a snapshot lent the clients of l. Without another
// snapshot the link ends: its clients are closed once their messages are
// confirmed, and at until at the latest. Else they go by the secrets of the
// newest snapshot that is left.
func (l *link) leave(a *access, until time.Time) {
	a.unfollow()
	lent, outlived := l.letGo(a, until)
	if !lent {
		// The clients still read the certificates and the tokens of the last
		// snapshot until they are closed (closed).
		a.close()
	}
	if outlived {
		_ = l.renew()
	}
}

// letGo is leave but for what a holds: lent says that a client still reads that, and
// outlived that a was of the newest snapshot, and there are others.
func (l *link) letGo(a *access, until time.Time) (lent, outlived bool) {
	b := l.b
	b.mu.Lock()
	defer b.mu.Unlock()
	l.holders = slices.DeleteFunc(l.holders, func(h *access) bool { return h == a })
	last, newest := len(l.holders) == 0, l.lender == a
	switch {
	case last:
		if b.links[l.set.key] == l {
			delete(b.links, l.set.key)
		}
		if b.serving == l {
			b.serving = nil
		}
		l.cur.retireLocked(until)
		l.next.retireLocked(until)
		b.reportLocked()
	case newest:
		l.lender = l.holders[len(l.holders)-1]
	}
	return last && l.clients > 0, newest && !last
}

// rotated is told that a secret or a certificate of the snapshot that lent a has
// a new value. Secrets belong to a snapshot, so only what the newest one says
// counts.
func (l *link) rotated(a *access) error {
	l.b.mu.Lock()
	newest := len(l.holders) > 0 && l.lender == a
	l.b.mu.Unlock()
	if !newest {
		return nil
	}
	return l.renew()
}

// renew opens the first client of l, or one beside it when the secrets have other
// values than those that it was opened with. A further value takes the place of the
// second one. The error is one of a value that no broker could take, and changes
// nothing.
func (l *link) renew() error {
	l.renewing.Lock()
	defer l.renewing.Unlock()
	b := l.b
	b.mu.Lock()
	a, cur, next := l.lender, l.cur, l.next
	left := len(l.holders) == 0
	b.mu.Unlock()
	if left {
		return nil
	}
	with, err := a.material()
	if err != nil {
		return err
	}
	switch {
	case cur != nil && cur.with.equal(&with):
		// The value that it has came back.
		l.keep()
		return nil
	case next != nil && next.with.equal(&with):
		return nil
	}
	c, err := l.open(with)
	if err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	switch {
	case len(l.holders) == 0:
		// The last snapshot has left meanwhile.
		c.retireLocked(time.Time{})
	case l.cur == nil:
		l.cur = c
	default:
		l.next.retireLocked(time.Time{})
		l.next = c
	}
	l.settleLocked()
	return nil
}

// keep has the client that takes the messages go on without one beside it.
func (l *link) keep() {
	l.b.mu.Lock()
	defer l.b.mu.Unlock()
	l.next.retireLocked(time.Time{})
	l.next = nil
}

// open opens a client of l that signs in with the values of with.
func (l *link) open(with material) (*brokerClient, error) {
	b, m := l.b, l.b.rt.m
	c := &brokerClient{l: l, with: with, idle: make(chan struct{})}
	p := l.set.producer
	p.Connection = m.connection(&l.set.way, &with, l)
	p.OnState, p.OnRecover = c.onState, b.panicked
	b.mu.Lock()
	b.open++
	l.clients++
	b.mu.Unlock()
	m.ends.opened()
	defer func() {
		if c.pub == nil {
			l.closed()
		}
	}()
	pub, err := l.set.open(p)
	if err != nil {
		code := codeSchema
		if len(l.set.secrets) > 0 {
			code = codeUnresolved
		}
		if _, coded := errcode.CodeOf(err); coded {
			return nil, err
		}
		return nil, errcode.Wrap(code, fmt.Errorf("the client of protocol %s: %w", l.set.protocol, err))
	}
	c.pub = pub
	return c, nil
}

// closed is called once for each client of l that is closed, or that was never
// opened. The last one gives back what the last snapshot lent, and may be the last
// of a runtime that no snapshot has any more.
func (l *link) closed() {
	b := l.b
	defer b.rt.m.ends.closed()
	b.mu.Lock()
	b.open--
	l.clients--
	var lent *access
	if l.clients == 0 && len(l.holders) == 0 {
		lent = l.lender
	}
	b.mu.Unlock()
	if lent != nil {
		lent.close()
	}
	b.rt.m.dropBroker(b.rt)
}

// onState implements messaging.Connection.OnState. The client may hold a lock of
// its own, so nothing of it is called here, and a client that lost its place is
// closed elsewhere.
func (c *brokerClient) onState(s messaging.State) {
	quiet, beside := c.settle(s)
	if rt := c.l.b.rt; !quiet {
		rt.m.sayState(rt.name, s, beside)
	}
}

// settle records that c has the state s. quiet says that nobody wants to hear of it, and
// beside that another client takes the messages.
func (c *brokerClient) settle(s messaging.State) (quiet, beside bool) {
	l := c.l
	l.b.mu.Lock()
	defer l.b.mu.Unlock()
	c.state = s
	quiet, beside = c.retired, l.cur != nil && l.cur != c
	l.settleLocked()
	return quiet, beside
}

// settleLocked gives the messages to the client with the new secrets once it is
// connected, or as soon as the other one is not
// (docs/architecture/07-multi-protocol.md "Signing in to brokers"), and reports
// what the Upstream has then. b.mu is held.
func (l *link) settleLocked() {
	if n := l.next; n != nil && (n.state.Connected || !l.cur.state.Connected) {
		old := l.cur
		l.cur, l.next = n, nil
		old.retireLocked(time.Time{})
	}
	l.b.reportLocked()
}

// reportLocked raises broker_unreachable while the client that takes the messages
// has no connection, and clears it once it has one or there is none to speak of.
// While its first try to connect is under way, what was true of the client before
// it stays. b.mu is held.
func (b *broker) reportLocked() {
	on := b.unreachable
	switch l := b.serving; {
	case l == nil || l.cur == nil || l.cur.state.Connected:
		on = false
	case l.cur.state.Err != nil:
		on = true
	}
	if on == b.unreachable {
		return
	}
	b.unreachable = on
	b.rt.m.setDegraded(catalog.ReasonBrokerUnreachable, b.rt.name, on)
	if m := b.rt.metrics.Load(); m != nil {
		setGauge(m.Degraded[emit.UpDegradedBrokerUnreachable], on)
	}
}

// take returns the client that takes the messages now, for one of them, until
// done.
func (l *link) take() *brokerClient {
	l.b.mu.Lock()
	defer l.b.mu.Unlock()
	l.cur.users++
	return l.cur
}

// done says that the message for which take returned c has ended.
func (c *brokerClient) done() {
	b := c.l.b
	b.mu.Lock()
	defer b.mu.Unlock()
	c.users--
	c.restLocked()
}

// restLocked closes idle once c takes no more messages and has none left. b.mu is
// held.
func (c *brokerClient) restLocked() {
	if c.users > 0 || !c.retired {
		return
	}
	select {
	case <-c.idle:
	default:
		close(c.idle)
	}
}

// retireLocked takes no further message on c: Run closes it once those that it has
// have ended, and at until at the latest, which is the grace period from now on when
// it is zero. b.mu is held; c may be nil.
func (c *brokerClient) retireLocked(until time.Time) {
	if c == nil || c.retired {
		return
	}
	m := c.l.b.rt.m
	if until.IsZero() {
		until = m.clk.Now().Add(m.grace)
	}
	c.retired, c.by = true, until
	c.restLocked()
	m.ends.add(c)
	m.poke()
}

// activate makes u, which a newly activated snapshot has compiled, the one whose
// link and gauges the Upstream has from now on.
func (b *broker) activate(u *Upstream) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.rt.metrics.Store(u.metrics)
	b.serving = u.link
	b.reportLocked()
	setGauge(u.metrics.Degraded[emit.UpDegradedBrokerUnreachable], b.unreachable)
	publish(u.metrics.Unconfirmed, &b.unconfirmed)
}

// silence ends what b writes on the gauges of its Upstream, and of the status of the
// Node, once an Upstream of another kind has the name.
func (b *broker) silence() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.serving = nil
	b.reportLocked()
	b.rt.metrics.Store(nil)
}

// enter gives a message one of the places that the Upstream has on this Node, until
// exit; false when all of them are taken (RZ-UP-012).
func (b *broker) enter() bool {
	for {
		n := b.unconfirmed.Load()
		if n >= maxUnconfirmed {
			return false
		}
		if b.unconfirmed.CompareAndSwap(n, n+1) {
			b.count()
			return true
		}
	}
}

// exit gives the place back.
func (b *broker) exit() {
	b.unconfirmed.Add(-1)
	b.count()
}

// count writes ruralz_upstream_unconfirmed_messages.
func (b *broker) count() {
	if m := b.rt.metrics.Load(); m != nil {
		publish(m.Unconfirmed, &b.unconfirmed)
	}
}

// openBrokers opens the clients that the snapshot s needs, each in the background,
// so that they can be connected by the time it serves. Every Upstream whose
// settings no client takes is a RefusedError of its own.
func (s *Set) openBrokers() error {
	var errs []error
	for _, u := range s.sorted() {
		if u.link == nil {
			continue
		}
		if err := u.link.renew(); err != nil {
			errs = append(errs, &RefusedError{Upstream: u.name, Err: err})
		}
	}
	return errors.Join(errs...)
}

// leaveBrokers takes back what s lent the clients of brokers. Those that no other
// snapshot shares have until the grace period of s is over, which began when
// another snapshot took its place.
func (s *Set) leaveBrokers(replaced time.Time) {
	var until time.Time
	if !replaced.IsZero() {
		until = replaced.Add(s.m.grace)
	}
	for _, u := range s.sorted() {
		if u.broker == nil {
			continue
		}
		if u.link != nil {
			u.link.leave(u.lent, until)
		}
		if u.sources != nil {
			u.sources.leave()
		}
		s.m.dropBroker(u.rt)
	}
	s.m.sweep()
}

// addOpen adds d to the clients that are not closed yet.
func (b *broker) addOpen(d int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.open += d
}

// dropBroker forgets the runtime of a broker Upstream that no snapshot has any
// more, once the last of its clients is closed: until then its messages and
// connections count, also for a snapshot that has the Upstream again.
func (m *Manager) dropBroker(rt *runtime) {
	m.mu.Lock()
	rt.mu.Lock()
	rt.broker.mu.Lock()
	drop := rt.refs == 0 && rt.broker.open == 0 && !rt.closed
	rt.broker.mu.Unlock()
	if drop {
		rt.closed = true
		delete(m.runtimes, rt.key())
	}
	rt.mu.Unlock()
	m.mu.Unlock()
	if drop {
		rt.broker.refusals.Flush()
		rt.broker.panics.Flush()
	}
}

// node returns the node.id.
func (m *Manager) node() string {
	if m.nodeID == nil {
		return ""
	}
	return m.nodeID()
}

// BrokerStatus is what a Node has to say about the message brokers of an
// Upstream.
type BrokerStatus struct {
	// NoClient is set where nothing publishes to the Upstream, which only event
	// sources read, so that it has no connection of its own. The rest is zero then.
	NoClient bool
	// State is that of the client that takes the messages. Kind and Reason say why
	// it has no connection, and are empty before its first try has ended.
	Connected    bool
	Kind, Reason string
	// Unconfirmed counts the messages that wait for their confirmation.
	Unconfirmed int64
}

// status returns what /debug/upstreams tells.
func (b *broker) status() *BrokerStatus {
	st := &BrokerStatus{Unconfirmed: b.unconfirmed.Load()}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.serving == nil || b.serving.cur == nil {
		// The messages to an Upstream that is only read by now still wait for their
		// confirmations.
		st.NoClient = len(b.links) == 0 && st.Unconfirmed == 0
		return st
	}
	s := b.serving.cur.state
	st.Connected = s.Connected
	if e := s.Err; !s.Connected && e != nil {
		st.Kind, st.Reason = e.Kind.String(), e.Reason.String()
	}
	return st
}

// runtimeKey is how the Manager finds a runtime. An Upstream whose protocol
// changes from or to that of a broker has two for a while, one for the older
// snapshots, since they have next to nothing in common.
type runtimeKey struct {
	name   string
	broker bool
}

func (k runtimeKey) compare(o runtimeKey) int {
	if c := cmp.Compare(k.name, o.name); c != 0 || k.broker == o.broker {
		return c
	}
	if o.broker {
		return -1
	}
	return 1
}
