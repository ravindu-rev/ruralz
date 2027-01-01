// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package session

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/gateway/enrollment"
	controlv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// Bounds of the way between the two addresses of RURALZ_CONFIG, every one a
// target (docs/architecture/04-control-plane-and-gitops.md "A second
// address").
const (
	// turnAfter is how long the first address fails the Node before the Node
	// turns to the second, and turnSpread what it waits longer at most, by
	// chance, so the Nodes of a Region do not arrive there together.
	turnAfter  = 5 * time.Minute
	turnSpread = 2 * time.Minute
	// askEvery is the longest wait of a Node at the second address before it
	// asks the first whether it serves again, and half of it the shortest. It
	// doubles with every return that fails, up to maxAskEvery.
	askEvery    = 2 * time.Minute
	maxAskEvery = 30 * time.Minute
	// askTimeout bounds one question.
	askTimeout = 20 * time.Second
)

// The places of an address in RURALZ_CONFIG.
const (
	first = iota
	second
	maxAddresses
)

// Dialer reaches Ruralz Control at one address; *controlstream.Client
// implements it.
type Dialer interface {
	// Open opens a stream.
	Open(ctx context.Context, hello *controlv1.Hello) (controlstream.ClientStream, error)
	// Serves returns nil when Ruralz Control there would keep a stream of
	// the Node now.
	Serves(ctx context.Context) error
}

// Address is one address of RURALZ_CONFIG.
type Address struct {
	// HostPort is its HOST:PORT.
	HostPort string
	// Client reaches Ruralz Control there.
	Client Dialer
}

// AddressesConfig configures Addresses.
type AddressesConfig struct {
	// List holds the first address and, when RURALZ_CONFIG names one, the
	// second. Required.
	List []Address
	// Enrolled reports whether the Node holds an identity; required.
	Enrolled func() bool
	// Clock times everything; nil means clock.Real().
	Clock clock.Clock
	// Rand returns a number in [0, 1) for the random part of a wait; nil uses
	// math/rand/v2.
	Rand func() float64
	// Logger receives the turn to the second address; nil discards it.
	Logger *slog.Logger
}

// Addresses are the addresses of RURALZ_CONFIG and which of them the Node
// uses: the first, and the second while the first serves it no Control
// Stream. The Node goes back once the first says that it serves again. Its
// methods are safe for concurrent use.
type Addresses struct {
	list     []Address
	enrolled func() bool
	clk      clock.Clock
	log      *slog.Logger

	mu     sync.Mutex
	jitter controlstream.Backoff
	// at is the address of the last attempt to reach Ruralz Control: a
	// stream, or the Enroll of a Node that has no identity to open one with.
	// stay sends the next attempt there again, and up is when the stream of
	// this one was established, zero without one.
	at   int
	stay bool
	up   time.Time
	// since is when the first address began to fail the Node, zero while it
	// serves it, and due when the Node turns to the second; turned is set once
	// it did.
	since, due time.Time
	turned     bool
	// back sends the next attempt to the first address, and returning is set
	// during that attempt of a Node that had turned.
	back, returning bool
	// ask is when a Node at the second address asks the first, and every the
	// longest wait before the next question.
	ask   time.Time
	every time.Duration
}

// NewAddresses returns the addresses of a Node that reached none yet.
func NewAddresses(cfg AddressesConfig) (*Addresses, error) {
	if len(cfg.List) == 0 || len(cfg.List) > maxAddresses || cfg.Enrolled == nil {
		return nil, fmt.Errorf("%w: it needs one address or two, and Enrolled", ErrConfig)
	}
	for _, a := range cfg.List {
		if a.HostPort == "" || a.Client == nil {
			return nil, fmt.Errorf("%w: an address needs its HostPort and its Client", ErrConfig)
		}
	}
	a := &Addresses{list: cfg.List, enrolled: cfg.Enrolled, clk: cfg.Clock, log: cfg.Logger, jitter: controlstream.Backoff{Rand: cfg.Rand}, every: askEvery}
	if a.clk == nil {
		a.clk = clock.Real()
	}
	if a.log == nil {
		a.log = slog.New(slog.DiscardHandler)
	}
	return a, nil
}

// Address returns the address the Node uses: the one of its stream, or of
// its last attempt to reach Ruralz Control.
func (a *Addresses) Address() string { return a.list[a.current()].HostPort }

// current returns the place of the address the Node uses.
func (a *Addresses) current() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.at
}

// next begins an attempt to reach Ruralz Control and returns the place of the
// address it goes to: the first, until it has failed the Node for long enough;
// then the one that served the Node last, or else the two in turn.
func (a *Addresses) next(ctx context.Context) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.clk.Now()
	switch {
	case a.since.IsZero(), a.back, now.Before(a.due):
		a.at = first
	case !a.stay:
		a.at = second - a.at
	}
	a.returning, a.back, a.up = a.back && a.turned, false, time.Time{}
	if a.at == second && !a.turned {
		a.turned = true
		a.log.WarnContext(ctx, "the Node turns to the second address of RURALZ_CONFIG: the first serves it no Control Stream",
			catalog.KeyAddress, a.list[second].HostPort, "absent", now.Sub(a.since).String())
	}
	return a.at
}

// established notes that the stream of the attempt is established.
func (a *Addresses) established() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.up = a.clk.Now()
}

// outcome is what an attempt says about its address.
type outcome uint8

const (
	// failed is an address that kept no stream of the Node.
	failed outcome = iota
	// served is one that kept a stream for a heartbeat interval, or whose
	// Ruralz Control refused the Node itself, which every other address would.
	served
	// left is one whose stream the Node ended before that.
	left
)

// refusesNode reports whether Ruralz Control refused the Node itself: its
// Enrollment credential, its node.id or its identity.
func refusesNode(err error) bool {
	switch code, _ := errcode.CodeOf(err); code {
	case controlstream.CodeToken, controlstream.CodeNodeTaken, controlstream.CodeIdentity:
		return true
	}
	return false
}

// outcome returns what a stream that ended, or that did not open, says about
// its address. One that Ruralz Control ended early with a Reconnect kept no
// stream: it drains, sheds or is stale, and the next attempt there may meet a
// replica that is not.
func (e ending) outcome() outcome {
	switch {
	case e.established && e.lasted >= controlstream.HeartbeatInterval:
		return served
	case e.left:
		return left
	case refusesNode(e.err):
		return served
	}
	return failed
}

// ended ends the attempt with what it says about its address.
func (a *Addresses) ended(o outcome) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.up, a.stay = time.Time{}, o != failed
	if a.at == second || len(a.list) == 1 {
		return
	}
	switch o {
	case served:
		a.since, a.due, a.turned, a.back, a.every = time.Time{}, time.Time{}, false, false, askEvery
	case failed:
		now := a.clk.Now()
		if a.since.IsZero() {
			a.since = now
			a.due = now.Add(turnAfter + a.jitter.Jitter(turnSpread))
		}
		if a.returning {
			a.every = min(2*a.every, maxAskEvery)
		}
		a.askLater(now)
	case left:
	}
}

// askLater sets when the Node asks the first address next, which it knows not
// to serve it now. The caller holds mu.
func (a *Addresses) askLater(now time.Time) {
	half := a.every / 2
	a.ask = now.Add(half + a.jitter.Jitter(half))
}

// wait returns how long to wait before the next attempt: d, by the rules of
// one address, but not past the time the Node turns to the second, and not at
// all after a return that failed, as the second served the Node until then.
func (a *Addresses) wait(d time.Duration) time.Duration {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.since.IsZero() || a.stay {
		return d
	}
	if until := a.due.Sub(a.clk.Now()); until > 0 {
		return min(d, until)
	}
	if a.returning {
		return 0
	}
	return d
}

// question returns when a Node at the second address asks the first.
func (a *Addresses) question() time.Time {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.ask
}

// answered takes the first address's answer, whether it serves again: the
// next attempt then goes there.
func (a *Addresses) answered(serves bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.back = serves
	a.askLater(a.clk.Now())
}

// repaired takes the operator's word, a SIGHUP, that what kept the Node away
// from the first address is fixed: the next attempt goes there, and a return
// that fails waits no longer than the first one did.
func (a *Addresses) repaired() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.since.IsZero() {
		a.back, a.every = true, askEvery
	}
}

// Absence is what a Node knows of a first address that does not serve it. A
// lock holder hands it to its successor in a Zero-Downtime Upgrade.
type Absence struct {
	// Address is the first address of RURALZ_CONFIG.
	Address string
	// For is how long it has failed the Node.
	For time.Duration
	// Second is set while the Node uses the second address.
	Second bool
}

// Absence returns the absence of the first address, false while it serves the
// Node.
func (a *Addresses) Absence() (Absence, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.clk.Now()
	lasts := a.at == first && !a.up.IsZero() && now.Sub(a.up) >= controlstream.HeartbeatInterval
	if a.since.IsZero() || lasts {
		return Absence{}, false
	}
	return Absence{Address: a.list[first].HostPort, For: now.Sub(a.since), Second: a.at == second}, true
}

// Adopt goes on with the absence that the lock holder before this process
// found, when both have the same first address. Call it before the Node
// dials.
func (a *Addresses) Adopt(x Absence) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.list) == 1 || x.Address != a.list[first].HostPort {
		return
	}
	now := a.clk.Now()
	a.since = now.Add(-x.For)
	a.due = a.since.Add(turnAfter + a.jitter.Jitter(turnSpread))
	a.askLater(now)
	if x.Second {
		a.at, a.stay, a.due = second, true, now
	}
}

// Caller returns a caller of Enroll at the address the Node uses, for which
// dial returns a client. A Node without an identity opens no stream, so each
// of its calls is an attempt to reach Ruralz Control.
func (a *Addresses) Caller(dial func(address string) (enrollment.Caller, error)) enrollment.Caller {
	return caller{a: a, dial: dial}
}

// caller is an enrollment.Caller over Addresses.
type caller struct {
	a    *Addresses
	dial func(address string) (enrollment.Caller, error)
}

// Enroll redeems a credential.
func (c caller) Enroll(ctx context.Context, req *controlv1.EnrollRequest) (*controlv1.EnrollResponse, error) {
	if c.a.enrolled() {
		return c.enroll(ctx, c.a.current(), req)
	}
	resp, err := c.enroll(ctx, c.a.next(ctx), req)
	if err == nil || refusesNode(err) {
		c.a.ended(served)
	} else {
		c.a.ended(failed)
	}
	return resp, err
}

// enroll redeems a credential at the address in the place at.
func (c caller) enroll(ctx context.Context, at int, req *controlv1.EnrollRequest) (*controlv1.EnrollResponse, error) {
	client, err := c.dial(c.a.list[at].HostPort)
	if err != nil {
		return nil, err
	}
	return client.Enroll(ctx, req)
}
