// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package feed

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math/rand/v2"
	"net"
	"slices"
	"sync"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/frame"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/faultlog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// The waits of a relay that no replica feeds (target): it tries every replica
// it knows, one after another, and all of them again after a wait that doubles
// from the first bound to the second.
const (
	minRetry = 250 * time.Millisecond
	maxRetry = 5 * time.Second
)

// Settings are the settings of a relay that decide on its feed. A reload
// changes them.
type Settings struct {
	// Peers are the addresses of the replicas to ask, in any order. One of them may
	// lead to several replicas, and to another one each time.
	Peers []string
	// Clusters are those to serve of the ones that the relay may, none for all of
	// them.
	Clusters []string
}

// FollowerConfig configures a Follower.
type FollowerConfig struct {
	// Mirror takes the state.
	Mirror *controlstore.Mirror
	// BinaryVersion is the product version of this binary.
	BinaryVersion string
	// Dial opens a connection of class ruralz-feed to the replica at an address, and
	// returns which one answered.
	Dial func(ctx context.Context, address string) (net.Conn, controlstore.ServerID, error)
	// Settings returns the settings now.
	Settings func() Settings
	// Applied is told of every step of the state, once the Mirror and Status have
	// it, with the content that the state names no longer.
	Applied func(released []controlstore.Digest)
	// Clock times the waits and the age of the state.
	Clock  clock.Clock
	Logger *slog.Logger
	// Random returns a number in [0, 1), for the order of the replicas and the
	// waits; nil is the one of math/rand.
	Random func() float64
}

// Follower keeps a Mirror up to date from whichever replica gives this relay a
// feed. Its methods are safe for concurrent use.
type Follower struct {
	cfg     FollowerConfig
	binary  controlstore.Version
	started time.Time

	mu sync.Mutex
	// peer is the address at which a replica feeds this relay, and feeder which one
	// does; both "" while none does.
	peer   string
	feeder controlstore.ServerID
	// said is why each address that was asked last gave no feed, and logged what
	// the log has of that, of each replica that answered there.
	said   map[string]string
	logged map[asked]string
	// heard is when the replicas last heard from a leader as far as this relay
	// can be sure, and bound from which age on that is stale; both zero before
	// the first beat that tells it.
	heard time.Time
	bound time.Duration
	// wholes counts the whole states, by their reason.
	wholes map[WholeReason]int64
	// again ends the feed under way, or the wait for the next one.
	again context.CancelFunc

	// sight is the token of what the relay could see of the state that it has,
	// "" before the first one. Only Run uses it, and doubt: whether the
	// deployment lost the history of that state.
	sight string
	doubt doubt
}

// asked is a replica at an address, or that address alone, with no server ID,
// where none answered.
type asked struct {
	address string
	id      controlstore.ServerID
}

// NewFollower returns a Follower, which does nothing until Run.
func NewFollower(cfg FollowerConfig) (*Follower, error) {
	v, err := controlstore.ParseVersion(cfg.BinaryVersion)
	if err != nil {
		return nil, err
	}
	if cfg.Random == nil {
		cfg.Random = rand.Float64
	}
	if cfg.Applied == nil {
		cfg.Applied = func([]controlstore.Digest) {}
	}
	return &Follower{
		cfg: cfg, binary: v, started: cfg.Clock.Now(), said: map[string]string{}, logged: map[asked]string{}, wholes: map[WholeReason]int64{},
	}, nil
}

// Status is what an operator has to know of the feed of a relay.
type Status struct {
	// Peer is the address at which a replica feeds the relay, and ServerID which
	// one does; both "" while none does.
	Peer     string
	ServerID controlstore.ServerID
	// Said is why the relay got no feed when it asked last, by address. It is
	// empty while a replica feeds it.
	Said map[string]string
}

// Status returns the state of the feed.
func (f *Follower) Status() Status {
	f.mu.Lock()
	defer f.mu.Unlock()
	return Status{Peer: f.peer, ServerID: f.feeder, Said: maps.Clone(f.said)}
}

// Freshness returns the fencing state of this relay and the age of its state:
// how long ago at most a replica heard from a leader when it sent that state.
func (f *Follower) Freshness() (controlstore.Freshness, time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	heard := f.heard
	if heard.IsZero() {
		heard = f.started
	}
	age := max(f.cfg.Clock.Since(heard), 0)
	return controlstore.FreshnessOf(false, age, f.bound), age
}

// StaleAfter returns the bound for staleness that the last beat told, zero before
// one did.
func (f *Follower) StaleAfter() time.Duration {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.bound
}

// Wholes returns how often this relay took the whole state for a reason.
func (f *Follower) Wholes(r WholeReason) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.wholes[r]
}

// Restart opens the feed anew, so that changed settings apply.
func (f *Follower) Restart() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.again != nil {
		f.again()
	}
}

// Run keeps the Mirror up to date until ctx ends. It returns the cause of ctx,
// or a *controlstore.HaltError when this relay must not go on: its deployment
// removed it, or sends what this binary cannot read.
func (f *Follower) Run(ctx context.Context) error {
	last := ""
	for ctx.Err() == nil {
		round, again := context.WithCancel(ctx)
		f.mu.Lock()
		f.again = again
		f.mu.Unlock()
		fedBy, err := f.round(round, last)
		again()
		if err != nil {
			return err
		}
		last = fedBy
	}
	return context.Cause(ctx)
}

// round asks the replicas until one that gave a feed for a while gives it no
// longer, or ctx ends, and returns the address of that one. avoid is the address
// to ask last: the feed from there just ended.
func (f *Follower) round(ctx context.Context, avoid string) (string, error) {
	for wait := minRetry; ; wait = min(2*wait, maxRetry) {
		for _, address := range f.peers(avoid) {
			began := f.cfg.Clock.Now()
			id, err := f.follow(ctx, address)
			f.weigh(asked{address: address, id: id}, err)
			fed := f.ended(ctx, asked{address: address, id: id}, err)
			var halt *controlstore.HaltError
			if errors.As(err, &halt) {
				return "", halt
			}
			if ctx.Err() != nil {
				return address, nil //nolint:nilerr // the caller tells of the end of ctx.
			}
			if fed && f.cfg.Clock.Since(began) >= maxRetry {
				return address, nil
			}
		}
		if f.cfg.Clock.Sleep(ctx, wait/2+time.Duration(f.cfg.Random()*float64(wait/2))) != nil {
			return avoid, nil //nolint:nilerr // the caller tells of the end of ctx.
		}
	}
}

// weigh counts for the history of the relay's state what asking once came to. Where
// no replica answered, that says something only of the one that advertises the
// address: another address may lead to any.
func (f *Follower) weigh(who asked, err error) {
	switch {
	case who.id == "":
		f.cfg.Mirror.View(func(v controlstore.View) {
			for _, m := range v.Members() {
				if m.Address == who.address {
					f.doubt.otherwise(m.ServerID)
				}
			}
		})
	case errors.Is(err, errOutlived):
		f.doubt.again(who, f.cfg.Clock.Now())
	default:
		f.doubt.otherwise(who.id)
	}
}

// peers returns the addresses to ask in the order of chance, so that the relays
// of a deployment spread over its replicas, and avoid last.
func (f *Follower) peers(avoid string) []string {
	out := slices.Clone(f.cfg.Settings().Peers)
	slices.Sort(out)
	out = slices.Compact(out)
	for i := len(out) - 1; i > 0; i-- {
		j := min(int(f.cfg.Random()*float64(i+1)), i)
		out[i], out[j] = out[j], out[i]
	}
	if i := slices.Index(out, avoid); i >= 0 {
		out = append(slices.Delete(out, i, i+1), avoid)
	}
	f.doubt.keep(out)
	f.mu.Lock()
	defer f.mu.Unlock()
	maps.DeleteFunc(f.said, func(address, _ string) bool { return !slices.Contains(out, address) })
	maps.DeleteFunc(f.logged, func(who asked, _ string) bool { return !slices.Contains(out, who.address) })
	return out
}

// ended notes why there is no feed from a replica, and returns whether there was
// one until then. It logs the same of a replica once, however often the relay asks
// it again.
func (f *Follower) ended(ctx context.Context, who asked, err error) (fed bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fed = f.peer != ""
	f.peer, f.feeder = "", ""
	if ctx.Err() != nil {
		return fed
	}
	f.said[who.address] = err.Error()
	what := cause(err)
	if f.logged[who] == what {
		return fed
	}
	f.logged[who] = what
	attrs := []any{catalog.KeyAddress, who.address, catalog.KeyServerID, string(who.id)}
	if fault := faultlog.Of(err); fault != nil {
		f.cfg.Logger.ErrorContext(ctx, "relay feed panic recovered", append(attrs, fault...)...)
		return fed
	}
	f.cfg.Logger.WarnContext(ctx, "no relay feed", append(attrs, catalog.KeyReason, err.Error())...)
	return fed
}

// cause returns what stays the same of an error when the same happens again: not
// the age that a stale replica tells, or the port that a broken connection had.
func cause(err error) string {
	var refused *refusedError
	if errors.As(err, &refused) {
		return string(refused.reason)
	}
	var broken *net.OpError
	if errors.As(err, &broken) {
		return broken.Op + ": " + broken.Err.Error()
	}
	return err.Error()
}

// refusedError is the refusal of a replica.
type refusedError struct {
	reason refusalReason
	err    error
}

// Error says what the replica said.
func (e *refusedError) Error() string { return e.err.Error() }

// Unwrap returns the refusal without its reason.
func (e *refusedError) Unwrap() error { return e.err }

// unseen is the token of a relay whose state no longer fits what it is sent. No
// Sight has it, so the relay gets the whole state.
const unseen = "none"

// follow takes the feed of the replica that answers at address until it ends, and
// returns which one that was and why it ended. A panic of this is an end like any
// other: the relay still has its state, and asks again.
func (f *Follower) follow(ctx context.Context, address string) (id controlstore.ServerID, err error) {
	err = goroutine.Try(func() error {
		conn, answered, err := f.cfg.Dial(ctx, address)
		if err != nil {
			return err
		}
		id = answered
		return f.take(ctx, conn, asked{address: address, id: id})
	})
	if err != nil && id != "" {
		err = fmt.Errorf("replica %s: %w", id, err)
	}
	return id, err
}

// take takes the feed of a replica from conn until it ends, and returns why.
func (f *Follower) take(ctx context.Context, conn net.Conn, from asked) error {
	beating, ctx := goroutine.NewGroup(ctx)
	defer beating.Stop()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	// The alives end with the connection, however the feed does.
	defer func() {
		stop()
		_ = conn.Close()
	}()
	h := f.hello()
	if err := frame.WriteHeader(conn, h); err != nil {
		return err
	}
	t := taking{f: f, from: from, lost: h.Lost, pulse: newPulse(f.cfg.Clock, f.StaleAfter)}
	beating.Go(func() { t.pulse.run(ctx, conn) })
	br := bufio.NewReaderSize(conn, fullMessage)
	for {
		m, err := readMessage(br, f.binary)
		if err != nil {
			return err
		}
		if err := t.take(m); err != nil {
			return err
		}
	}
}

// hello returns what this relay says first.
func (f *Follower) hello() hello {
	h := hello{Clusters: f.cfg.Settings().Clusters, BinaryVersion: f.cfg.BinaryVersion}
	if at := f.cfg.Mirror.Position(); at != (controlstore.Position{}) {
		h.At, h.Sight, h.Lost = &at, f.sight, f.doubt.lost()
	}
	return h
}

// taking is one feed on the side of the relay.
type taking struct {
	f    *Follower
	from asked
	// lost is true when the relay said that it takes an older state than its
	// own.
	lost  bool
	pulse *pulse
	// open is true while a batch is under way: whole and items are what came of
	// it.
	open  bool
	whole WholeReason
	items []controlstore.Item
	// complete is true once the relay has all that the replica sent before.
	complete bool
}

// take does what one message says.
func (t *taking) take(m message) error {
	switch {
	case m.Beat != nil:
		t.beat(*m.Beat)
		return nil
	case m.Batch != nil:
		return t.batch(*m.Batch)
	default:
		return t.refused(*m.Refusal)
	}
}

// beat notes how fresh the state is. While a batch is under way the relay does
// not have that state yet, so the beat tells it nothing, and neither does one
// that returns no alive of this connection.
func (t *taking) beat(b beat) {
	if !t.complete {
		return
	}
	sent, ok := t.pulse.returned(b.Alive)
	if !ok {
		return
	}
	f := t.f
	f.mu.Lock()
	defer f.mu.Unlock()
	if heard := sent.Add(-max(b.Age, 0)); heard.After(f.heard) {
		f.heard = heard
	}
	f.bound = b.Bound
}

// batch collects a batch and applies it with its last message, all of it or
// nothing.
func (t *taking) batch(b batch) error {
	items, err := b.items()
	if err != nil {
		return err
	}
	if !t.open {
		t.open, t.whole, t.items, t.complete = true, b.Whole, nil, false
	}
	t.items = append(t.items, items...)
	if b.At == nil {
		return nil
	}
	f := t.f
	had := f.cfg.Mirror.Position()
	if f.sight != "" {
		// Unless the state takes all of this, what the replica sent does not
		// follow on what this relay has, and only the whole state does.
		f.sight = unseen
	}
	var released []controlstore.Digest
	if t.whole != "" {
		released, err = f.cfg.Mirror.Load(*b.At, t.items, t.whole == WholeLost && t.lost)
	} else {
		released, err = f.cfg.Mirror.Apply(*b.At, t.items)
	}
	if err != nil {
		return err
	}
	f.sight = b.Sight
	f.doubt.denied()
	f.fedBy(t.from, t.whole)
	t.log(had, *b.At)
	t.open, t.items, t.complete = false, nil, true
	f.cfg.Applied(released)
	return nil
}

// fedBy notes that a replica completed the state of this relay, all of it for a
// reason or the changes alone.
func (f *Follower) fedBy(from asked, whole WholeReason) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if whole != "" {
		f.wholes[whole]++
	}
	if f.peer == "" {
		f.peer, f.feeder = from.address, from.id
		clear(f.said)
		clear(f.logged)
	}
}

// log tells an operator of a whole state, and above all of one in which the
// deployment lost what it had committed.
func (t *taking) log(had, got controlstore.Position) {
	log := t.f.cfg.Logger.With(slog.String(catalog.KeyAddress, t.from.address), slog.String(catalog.KeyServerID, string(t.from.id)))
	switch t.whole {
	case "":
	case WholeLost:
		log.Error("the deployment lost a part of its history, and this relay lets go of it: what was revoked there holds no longer", slog.String(catalog.KeyReason,
			fmt.Sprintf("the state at index %d of storeEpoch %d takes the place of the one at index %d of another history", got.Index, got.Epoch, had.Index)))
	default:
		log.Info("whole state taken", slog.String(catalog.KeyReason, string(t.whole)), slog.Int(catalog.KeyCount, len(t.items)))
	}
}

// refused ends the feed. What a replica says that is no older than this relay
// counts at once: it has the history of the relay's state, and when it does not
// know the relay any more, the deployment removed that. Of one that is behind,
// only the word of the leader counts.
func (t *taking) refused(r refusal) error {
	f := t.f
	err := &refusedError{reason: r.Reason, err: fmt.Errorf("refused: %s", r.Detail)}
	at := f.cfg.Mirror.Position()
	switch {
	case at == controlstore.Position{}:
	case !r.At.Before(at):
		f.doubt.denied()
		if r.Reason == refusedUnknown {
			return &controlstore.HaltError{Reason: controlstore.HaltRemoved, Err: errors.New(r.Detail)}
		}
	case r.Reason != refusedBehind || r.Leader == nil:
	case !r.Leader.Before(at):
		f.doubt.denied()
	case outlived(at, r.Leader):
		err.err = fmt.Errorf("refused, and %w: %s", errOutlived, r.Detail)
	}
	return err
}
