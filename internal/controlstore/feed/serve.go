// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package feed

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/frame"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// leaderWait is how long a replica waits for the leader to say how far it is
// (target), while its relay, which hears nothing meanwhile, still waits for it.
const leaderWait = controlstore.SilenceLimit / 2

// Source is the replica whose state a Server gives to relays. Every
// controlstore.Replica is one.
type Source interface {
	View(fn func(controlstore.View)) error
	Changed() <-chan struct{}
	Freshness() (controlstore.Freshness, time.Duration)
	StaleAfter() time.Duration
	// SendStatus asks the leader, this replica itself while it leads.
	SendStatus(ctx context.Context, kind string, payload json.RawMessage) (json.RawMessage, error)
}

// Sight is what one relay may see of the state.
type Sight interface {
	// Token is another one whenever what the relay may see is something else:
	// the changes that it gets then do not complete what it has. It is never "".
	Token() string
	// Clusters are those that the relay serves, none once its record has no more of
	// those that it wants to serve. A whole state names them.
	Clusters() []string
	// Whole calls add for the parts of v that the relay may see, and possibly
	// more, which Pass holds back. It runs inside a View, so it is quick.
	Whole(v controlstore.View, add func(controlstore.Item))
	// Wants reports whether a part may be one that the relay sees, by its name
	// alone. It is as quick.
	Wants(p controlstore.Part) bool
	// Pass returns what the relay gets of an item, and false when it may not
	// know of it. before is the Cluster of the record that was there before
	// (controlstore.Change).
	Pass(it controlstore.Item, before string) (controlstore.Item, bool, error)
}

// ServerConfig configures a Server.
type ServerConfig struct {
	Source Source
	// Admit refuses the relay id while it has no state, when its settings name
	// clusters and its record in v lacks one of them. Its error is told to the
	// relay, which is then not ready. A relay that has a state is never asked: when
	// its record changes, it goes on with what Look has it see.
	Admit func(v controlstore.View, id controlstore.ServerID, clusters []string) error
	// Look returns what the relay id may see in v when it serves those of clusters
	// that its record has, or all of its record when it names none. It may return
	// before, what it returned last for this feed, when that still holds. Its error
	// is told to the relay.
	Look func(v controlstore.View, id controlstore.ServerID, clusters []string, before Sight) (Sight, error)
	// Clock times the beats and the wait for the leader.
	Clock  clock.Clock
	Logger *slog.Logger
}

// Server gives relays the state of their Clusters. Its methods are safe for
// concurrent use.
type Server struct {
	cfg ServerConfig

	mu sync.Mutex
	// feeds are the feeds under way, the newest of each relay. Each ends with
	// its connection.
	feeds map[controlstore.ServerID]*giving
}

// NewServer returns a Server.
func NewServer(cfg ServerConfig) *Server {
	return &Server{cfg: cfg, feeds: map[controlstore.ServerID]*giving{}}
}

// Relays returns how many relays this replica feeds.
func (s *Server) Relays() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return int64(len(s.feeds))
}

// Serve is the controlstore.Handler of class ruralz-feed. A relay has one feed
// here: a newer one ends the one before, whose relay cannot be there any more.
func (s *Server) Serve(ctx context.Context, pc *controlstore.PeerConn) {
	log := s.cfg.Logger.With(slog.String(catalog.KeyServerID, string(pc.Peer.ServerID)))
	br := bufio.NewReader(pc)
	var h hello
	var first alive
	err := frame.ReadHeader(br, &h)
	if err == nil {
		err = frame.ReadHeader(br, &first)
	}
	if err != nil {
		log.DebugContext(ctx, "a relay feed without a beginning", slog.String(catalog.KeyError, err.Error()))
		return
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	reading, ctx := goroutine.NewGroup(ctx)
	defer reading.Stop()
	// A write may wait for the relay, so the end of ctx closes the connection.
	stop := context.AfterFunc(ctx, func() { _ = pc.Close() })
	// What reads the alives ends with the connection, however the feed does.
	defer func() {
		stop()
		_ = pc.Close()
	}()
	g := &giving{s: s, conn: pc, relay: pc.Peer, clusters: h.Clusters, end: cancel}
	if h.At != nil {
		g.at, g.token, g.lost = *h.At, h.Sight, h.Lost
	}
	g.alive.Store(first.Number)
	defer s.begin(g)()
	reading.Go(func() {
		defer cancel()
		for {
			var a alive
			if frame.ReadHeader(br, &a) != nil {
				return
			}
			g.alive.Store(a.Number)
		}
	})
	log.InfoContext(ctx, "relay feed opened", slog.String(catalog.KeyVersion, h.BinaryVersion))
	err = g.run(ctx)
	log.InfoContext(ctx, "relay feed ended", slog.String(catalog.KeyReason, err.Error()))
}

// begin registers the newest feed of a relay and ends the one before. The
// function that it returns forgets it.
func (s *Server) begin(g *giving) (end func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if old := s.feeds[g.relay.ServerID]; old != nil {
		old.end()
	}
	s.feeds[g.relay.ServerID] = g
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.feeds[g.relay.ServerID] == g {
			delete(s.feeds, g.relay.ServerID)
		}
	}
}

// giving is one feed on the side of the replica.
type giving struct {
	s        *Server
	conn     io.Writer
	relay    controlstore.PeerIdentity
	clusters []string
	end      context.CancelFunc

	// at is up to where the relay has the state, zero when it never had one, and
	// token that of the Sight it was made with, "" while it has none. Before
	// answered is true the relay does not know whether its state is the one of
	// this replica.
	at       controlstore.Position
	token    string
	sight    Sight
	answered bool
	// lost is true while the relay takes an older state than that, and older
	// once the leader is behind it too, so that it gets one.
	lost  bool
	older bool

	// alive is the number of the last alive that the relay sent.
	alive   atomic.Uint64
	version *controlstore.Version
	// heard is when this replica last heard from a leader, as of before it read
	// the state that it sent last: of what came later the relay knows nothing
	// yet. due is when the next beat goes.
	heard time.Time
	due   time.Time
}

// run sends the state, its changes and the beats until ctx ends or the relay
// gets no more, and returns why.
func (g *giving) run(ctx context.Context) error {
	for {
		changed := g.s.cfg.Source.Changed()
		if err := g.update(ctx); err != nil {
			return err
		}
		if err := g.beat(); err != nil {
			return err
		}
		timer := g.s.cfg.Clock.NewTimerAt(g.due)
		select {
		case <-ctx.Done():
			timer.Stop()
			return errors.New("the connection ended")
		case <-changed:
			timer.Stop()
		case <-timer.C():
		}
	}
}

// candidate is a part of the state that Pass has still to look at.
type candidate struct {
	item   controlstore.Item
	before string
}

// reading is what one look at the state gave.
type reading struct {
	at    controlstore.Position
	whole WholeReason
	parts []candidate
}

// update sends what the relay lacks of the state now. The state is read at once
// and sent afterwards, so nobody else waits for the relay.
func (g *giving) update(ctx context.Context) error {
	heard, err := g.fresh()
	if err != nil {
		return err
	}
	g.heard = heard
	r, refused := g.look()
	if refused != nil && refused.Reason == refusedBehind {
		refused.Leader = g.leader(ctx)
		if g.lost && outlived(g.at, refused.Leader) {
			g.older = true
			r, refused = g.look()
		}
	}
	if refused != nil {
		return g.refuse(*refused)
	}
	if g.answered && r.whole == "" && r.at == g.at {
		return nil
	}
	if err := g.send(r); err != nil {
		return err
	}
	g.at, g.token, g.answered, g.lost, g.older = r.at, g.sight.Token(), true, false, false
	if r.whole != "" {
		// Only the next beat tells the relay how fresh the state is.
		g.due = time.Time{}
	}
	return nil
}

// look reads what the relay lacks, or why it gets nothing.
func (g *giving) look() (r reading, refused *refusal) {
	if err := g.s.cfg.Source.View(func(v controlstore.View) { r, refused = g.read(v) }); err != nil {
		return reading{}, &refusal{Reason: refusedStale, Detail: err.Error()}
	}
	return r, refused
}

// leader returns how far the leader is, nil when it does not say.
func (g *giving) leader(ctx context.Context) *controlstore.Position {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	timer := g.s.cfg.Clock.AfterFunc(leaderWait, cancel)
	defer timer.Stop()
	payload, err := g.s.cfg.Source.SendStatus(ctx, controlstore.StatusPosition, nil)
	if err != nil {
		return nil
	}
	var p controlstore.Position
	if json.Unmarshal(payload, &p) != nil || p == (controlstore.Position{}) {
		return nil
	}
	return &p
}

// read reads from v what the relay lacks, or why it gets nothing.
func (g *giving) read(v controlstore.View) (reading, *refusal) {
	r := reading{at: v.Position()}
	refuse := func(reason refusalReason, detail string) (reading, *refusal) {
		return reading{}, &refusal{Reason: reason, Detail: detail, At: r.at}
	}
	version, known := v.Version()
	if !known {
		return refuse(refusedStale, "this replica has no state yet")
	}
	g.version = &version
	if err := v.RefusesPeer(g.relay); err != nil {
		return refuse(refusedUnknown, err.Error())
	}
	if !g.answered && g.token == "" {
		if err := g.s.cfg.Admit(v, g.relay.ServerID, g.clusters); err != nil {
			return refuse(refusedClusters, err.Error())
		}
	}
	sight, err := g.s.cfg.Look(v, g.relay.ServerID, g.clusters, g.sight)
	if err != nil {
		return refuse(refusedClusters, err.Error())
	}
	g.sight = sight
	add := func(it controlstore.Item, before string) {
		r.parts = append(r.parts, candidate{item: it, before: before})
	}
	switch {
	case g.at == controlstore.Position{}:
		r.whole = WholeStart
	case r.at.Before(g.at) && g.older && r.at.Epoch == g.at.Epoch:
		r.whole = WholeLost
	case r.at.Before(g.at):
		return refuse(refusedBehind, fmt.Sprintf("this replica is at index %d of storeEpoch %d, behind the relay at %d of %d", r.at.Index, r.at.Epoch, g.at.Index, g.at.Epoch))
	case v.OtherHistory(g.at):
		r.whole = WholeLost
	case g.token == "":
		r.whole = WholeStart
	case r.at.Epoch != g.at.Epoch:
		r.whole = WholeEpoch
	case sight.Token() != g.token:
		r.whole = WholeSight
	default:
		changes, ok := v.ChangesAfter(g.at)
		if !ok {
			r.whole = WholeForgotten
			break
		}
		for _, c := range changes {
			if !sight.Wants(c.Part) {
				continue
			}
			if it, ok := v.Item(c.Part); ok {
				add(it, c.Before)
			}
		}
	}
	if r.whole != "" {
		sight.Whole(v, func(it controlstore.Item) { add(it, "") })
	}
	return r, nil
}

// send sends what one look at the state gave, in as many messages as it takes.
func (g *giving) send(r reading) error {
	m := message{Version: g.version, Batch: &batch{Whole: r.whole}}
	size := 0
	if r.whole != "" {
		scope, err := encode(controlstore.Item{Scope: append([]string{}, g.sight.Clusters()...)})
		if err != nil {
			return err
		}
		m.Batch.Items, size = []json.RawMessage{scope}, len(scope)
	}
	for _, c := range r.parts {
		it, ok, err := g.sight.Pass(c.item, c.before)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		raw, err := encode(it)
		if err != nil {
			return err
		}
		if size > 0 && size+len(raw) > fullMessage {
			if err := m.write(g.conn); err != nil {
				return err
			}
			if err := g.beat(); err != nil {
				return err
			}
			m.Batch, size = &batch{}, 0
		}
		m.Batch.Items = append(m.Batch.Items, raw)
		size += len(raw)
	}
	m.Batch.At, m.Batch.Sight = &r.at, g.sight.Token()
	return m.write(g.conn)
}

// encode returns an item as a message carries it.
func encode(it controlstore.Item) (json.RawMessage, error) {
	raw, err := json.Marshal(it)
	if err != nil {
		return nil, fmt.Errorf("controlstore: encode an item of the relay feed: %w", err)
	}
	return raw, nil
}

// fresh returns when this replica last heard from a leader. One that is stale
// itself ends the feed: it could not tell the relay what the deployment did
// meanwhile.
func (g *giving) fresh() (heard time.Time, err error) {
	// The clock first, so that what passes until the store answers never makes
	// the state look fresher than it is.
	now := g.s.cfg.Clock.Now()
	f, age := g.s.cfg.Source.Freshness()
	if f == controlstore.Fresh {
		return now.Add(-age), nil
	}
	stale := refusal{Reason: refusedStale, Detail: fmt.Sprintf("this replica has not heard from a leader for %s", age)}
	_ = g.s.cfg.Source.View(func(v controlstore.View) { stale.At = v.Position() })
	return time.Time{}, g.refuse(stale)
}

// beat sends a beat when one is due. Between the messages of a batch it tells
// the relay no more than that this replica lives.
func (g *giving) beat() error {
	// The number first: the relay counts the age from when it sent that alive,
	// so it must not have sent it after now.
	number := g.alive.Load()
	now := g.s.cfg.Clock.Now()
	if now.Before(g.due) {
		return nil
	}
	if _, err := g.fresh(); err != nil {
		return err
	}
	bound := g.s.cfg.Source.StaleAfter()
	g.due = now.Add(bound / beatsPerBound)
	return message{Version: g.version, Beat: &beat{Age: now.Sub(g.heard), Bound: bound, Alive: number}}.write(g.conn)
}

// refuse tells the relay why it gets no more.
func (g *giving) refuse(r refusal) error {
	if err := (message{Refusal: &r}).write(g.conn); err != nil {
		return err
	}
	return fmt.Errorf("%s: %s", r.Reason, r.Detail)
}
