// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package stream is Ruralz Control's side of the Control Stream on 8091
// (docs/adr/0007-control-stream-protocol.md,
// docs/architecture/04-control-plane-and-gitops.md "Control Stream"): it
// enrolls Nodes with one-time tokens, holds one stream per Node, on which
// it delivers the Node's assignment, trust and revocations and hears its
// ACKs, NACKs and heartbeats, renews and revokes Node certificates, and
// gathers what every Node reports on the leader.
//
// Every replica runs a Service. Its streams read the replica's own Control
// Store and keep every retry, timeout and window themselves, so a Node is
// served while there is no leader; what only a leader may do, such as
// consuming a token, goes to it by status forwarding.
// Nothing here decides which Revision a Node runs: a stream derives that
// from the Cluster's fleet.Delivery, committed by the Rollout engine.
package stream

import (
	"context"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	controlv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/nodecert"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/telemetry/aggregate"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/ulid"
)

// Store is what the Control Stream needs of a replica's Control Store.
type Store interface {
	ServerID() controlstore.ServerID
	View(fn func(controlstore.View)) error
	Changed() <-chan struct{}
	Propose(ctx context.Context, p controlstore.Proposal) (controlstore.Result, error)
	Content(ctx context.Context, d controlstore.Digest) (controlstore.Object, error)
	// SendStatus asks the leader; on the leader it is answered here.
	SendStatus(ctx context.Context, kind string, payload json.RawMessage) (json.RawMessage, error)
	// Freshness and MayServe are the fencing of a stale replica.
	Freshness() (controlstore.Freshness, time.Duration)
	MayServe(a controlstore.Assignment, nodeHasActive bool) bool
}

// Authority issues Node certificates and names the CAs.
type Authority interface {
	CA(kind string) (*x509.Certificate, error)
	Pool(kind string) (*x509.CertPool, error)
	IssueNode(csrDER []byte, id nodecert.Identity) (*x509.Certificate, error)
}

// Limits are the enrollment limits of process configuration.
type Limits interface {
	NodeCap(cluster string) int
	MintingQuota(cluster string) int
}

// Options configure a Service.
type Options struct {
	Store Store
	CA    Authority
	// Limits returns the limits as they are now, so a Reload applies.
	Limits func() Limits
	Clock  clock.Clock
	Logger *slog.Logger
	Meter  *aggregate.Registry
	// Tracer starts the server spans of the RPCs; nil for none.
	Tracer Tracer
	// Revocations is the replica's revocation feed; nil delivers none.
	Revocations fleet.Revocations
	// OnRetired is called once with the verified retirement record a Node's
	// Hello presented that names this deployment, before the streams end;
	// nil is not called. It may block: it runs on the stream's goroutine and
	// holds no lock.
	OnRetired func(record signed.Envelope)
	// Accounts verifies Kubernetes service account tokens; nil admits none.
	Accounts Accounts
	// Relay says that the service runs on a regional relay, whose reports show the
	// leader what each Node signed itself.
	Relay bool
	// Rand spreads the retries, between 0 and 1; nil is crypto/rand.
	Rand func() float64
}

// Service is a replica's Control Stream server, and its view of the
// Nodes: it implements controlstream.Handler and fleet.Live.
type Service struct {
	o   Options
	clk clock.Clock
	log *slog.Logger
	met *meters

	// instance names this start of the replica to the leader, and
	// leaderTerm is the term the leader last answered with, which only the
	// reporting goroutine touches.
	instance   string
	leaderTerm string

	local    *local
	states   states
	contents *contents
	// sources limits Enroll, opens the new streams, forwards the requests
	// this replica has with the leader, verifications the service account
	// tokens it verifies, and snapshots and deltas what it sends at once.
	sources                 *enrollLimits
	opens                   *openLimits
	forwards, verifications chan struct{}
	snapshots, deltas       *gate

	// term is what this replica keeps while it leads, nil while it does
	// not.
	term atomic.Pointer[term]

	mu sync.Mutex
	// streams holds every stream whose handler runs, those still opening
	// included.
	streams map[*session]struct{}
	// draining and retired end the service, and rebalancing sends the Nodes
	// of a replica that is stale for too long to another one.
	draining, retired, rebalancing atomic.Bool
	// defined names the Clusters the replica's metrics cover; the watcher
	// alone replaces it.
	defined atomic.Pointer[map[string]struct{}]
	// revoked counts the changes of the revocation feed, and freshened how
	// often the replica became fresh again.
	revoked, freshened atomic.Uint64
	// kept is closed once Options.OnRetired has kept the record that retired
	// the service, or at once for one that needs no keeping, as Retire's; from
	// then on presented may hold a record for the leader.
	kept      chan struct{}
	presented chan presented
}

var (
	_ controlstream.Handler = (*Service)(nil)
	_ fleet.Live            = (*Service)(nil)
)

// New returns the Control Stream service of a replica. It serves once Run
// runs.
func New(o Options) (*Service, error) {
	if o.Store == nil || o.CA == nil || o.Limits == nil || o.Clock == nil || o.Logger == nil || o.Meter == nil {
		return nil, errors.New("stream: Options lack a dependency")
	}
	if o.Rand == nil {
		o.Rand = randomFraction
	}
	id, err := ulid.New(o.Clock.Now(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("stream: %w", err)
	}
	s := &Service{
		o: o, clk: o.Clock, log: o.Logger, instance: id.String(),
		local: newLocal(o.Clock, o.Relay), contents: newContents(o.Store, o.Clock, o.Logger),
		sources: newEnrollLimits(o.Clock), opens: newOpenLimits(o.Clock),
		forwards: make(chan struct{}, maxForwards), verifications: make(chan struct{}, maxVerifications),
		snapshots: newGate(maxSnapshots, maxSnapshotBytes), deltas: newGate(0, maxDeltaBytes),
		streams: map[*session]struct{}{}, kept: make(chan struct{}), presented: make(chan presented, 1),
	}
	if s.met, err = newMeters(o.Meter, s); err != nil {
		return nil, err
	}
	return s, nil
}

// Retire has the service start retired, without a call of Options.OnRetired,
// and has the leader commit record: the retirement record that the replica
// keeps in its data directory since a Node presented it, already verified to
// name this deployment. It comes before Run and before the handler serves.
func (s *Service) Retire(record signed.Envelope) {
	select {
	case s.presented <- presented{Record: record}:
	default: // One is on its way already.
	}
	s.retire(nil)
}

// randomFraction returns a random number in [0, 1).
func randomFraction() float64 {
	const precision = 1 << 53
	n, err := rand.Int(rand.Reader, big.NewInt(precision))
	if err != nil {
		return 0
	}
	return float64(n.Int64()) / precision
}

// Handler returns the path prefix of the Control Stream service on 8091 and
// its handler.
func (s *Service) Handler() (string, http.Handler) {
	if s.o.Tracer == nil {
		return controlstream.NewHandler(s)
	}
	return controlstream.NewHandler(traced{s: s, t: s.o.Tracer})
}

// Status returns what the leader does with the kinds that this service forwards.
// A regional relay runs the service too, so it sends each of them, and the leader
// takes of it what relayed.go says.
func (s *Service) Status() map[string]controlstore.StatusKind {
	return map[string]controlstore.StatusKind{
		kindEnroll:  {Answer: s.leading((*term).enroll), Relays: true},
		kindRenew:   {Answer: s.leading((*term).renew), Relays: true},
		kindReport:  {Answer: s.leading((*term).report), Relays: true},
		kindRetired: {Answer: s.leading((*term).retired), Relays: true},
	}
}

// leading returns the handler that answers with the current term, or that
// this replica does not lead: a refusal travels in the answer, since an
// error of the handler would reach the caller without its code.
func (s *Service) leading(fn func(*term, context.Context, controlstore.PeerIdentity, json.RawMessage) (any, error)) func(context.Context, controlstore.PeerIdentity, json.RawMessage) (json.RawMessage, error) {
	return func(ctx context.Context, from controlstore.PeerIdentity, payload json.RawMessage) (json.RawMessage, error) {
		t := s.term.Load()
		if t == nil {
			return json.Marshal(refusal{Code: controlstream.CodeNoLeader, Detail: "the replica does not lead yet"})
		}
		a, err := fn(t, ctx, from, payload)
		if err != nil {
			return nil, err
		}
		return json.Marshal(a)
	}
}

// Run runs what every replica does beside its streams until ctx ends: it
// loads their content, wakes them when what they act on changes, and
// reports them to the leader. A panic of one ends them all and goes on in Run.
func (s *Service) Run(ctx context.Context) {
	began := s.clk.Now()
	loops, ctx := goroutine.NewGroup(ctx)
	for _, fn := range []func(context.Context){s.contents.run, s.watch, s.pulse, s.forwardRetirement} {
		loops.Go(func() { fn(ctx) })
	}
	loops.Go(func() { s.report(ctx, began) })
	loops.Wait()
}

// Lead runs what the leader does until its term, ctx, ends.
func (s *Service) Lead(ctx context.Context) {
	t, err := newTerm(s)
	if err != nil {
		s.log.ErrorContext(ctx, "the Control Stream does not lead", slog.String(catalog.KeyError, err.Error()))
		return
	}
	s.setTerm(t)
	defer s.setTerm(nil)
	t.lead(ctx)
}

// setTerm starts or ends a term. Whoever waits for a change of a Node's
// status looks again, as the statuses are now read from elsewhere.
func (s *Service) setTerm(t *term) {
	old := s.term.Swap(t)
	s.local.announce()
	if old != nil {
		old.table.announce()
	}
}

// Drain ends every stream with a Reconnect, as the replica stops, and lets
// no new one open (docs/architecture/04-control-plane-and-gitops.md
// "Heartbeat and backpressure"). It does not wait for them.
func (s *Service) Drain() {
	s.mu.Lock()
	s.draining.Store(true)
	s.mu.Unlock()
	err := s.reconnect(controlv1.ReconnectReason_RECONNECT_REASON_DRAIN)
	for _, x := range s.all() {
		x.end(err)
	}
}

// watch wakes the streams when what they act on changes in the Control
// Store or in the revocation feed.
func (s *Service) watch(ctx context.Context) {
	var fed <-chan struct{}
	if r := s.o.Revocations; r != nil {
		fed = r.Changed()
		// A stream may have read the feed before that.
		s.feed()
	}
	for {
		changed := s.o.Store.Changed()
		s.survey(ctx)
		for again := false; !again; {
			select {
			case <-changed:
				again = true
			case <-fed:
				fed = s.o.Revocations.Changed()
				s.feed()
			case <-ctx.Done():
				return
			}
		}
	}
}

// feed has every stream look at the revocation feed again.
func (s *Service) feed() {
	s.revoked.Add(1)
	s.wake()
}

// wake wakes every stream.
func (s *Service) wake() {
	for _, x := range s.local.sessions() {
		x.wake()
	}
}

// survey reads what every stream acts on from one view, wakes the ones for
// which something changed, and ends those whose Node is no longer admitted
// without waiting for them, so a revoked Node loses its stream even while
// it takes nothing from it.
func (s *Service) survey(ctx context.Context) {
	sessions := s.local.sessions()
	live, plans := map[string]bool{}, map[controlstore.Digest]bool{}
	gone := false
	if err := s.o.Store.View(func(v controlstore.View) {
		var err error
		if gone, err = Retired(v); err != nil {
			s.log.ErrorContext(ctx, "the retirement record does not read", slog.String(catalog.KeyError, err.Error()))
		}
		if gone {
			return
		}
		defined := definedIn(v)
		s.defined.Store(&defined)
		if t := s.term.Load(); t != nil {
			t.prepare(defined)
		}
		clusters := map[string]*clusterState{}
		for _, x := range sessions {
			cs, ok := clusters[x.peer.Cluster]
			if !ok {
				if cs, err = s.states.of(v, x.peer.Cluster); err != nil {
					// The streams read it themselves and say so.
					x.wake()
					continue
				}
				clusters[x.peer.Cluster], live[x.peer.Cluster] = cs, true
				plans[cs.delivery.Plan] = true
			}
			k := watchKeyOf(v, cs, x.peer.Cluster, x.peer.NodeID)
			if k == x.watched {
				continue
			}
			if k.admit != x.watched.admit {
				if _, err := Admit(v, x.peer); err != nil {
					x.end(err)
				}
			}
			x.watched = k
			x.wake()
		}
	}); err != nil {
		return
	}
	if gone {
		s.retire(nil)
		return
	}
	s.states.keep(live)
	s.contents.keepPlans(plans)
}

// pulse checks every tickInterval what announces no change: whether the
// replica is fresh.
func (s *Service) pulse(ctx context.Context) {
	tick := s.clk.NewTimer(tickInterval)
	defer tick.Stop()
	was := controlstore.Fresh
	for {
		now, _ := s.o.Store.Freshness()
		if now != was {
			if now == controlstore.Fresh {
				s.freshened.Add(1)
			}
			was = now
			s.rebalancing.Store(now == controlstore.Rebalancing)
			s.wake()
		}
		select {
		case <-tick.C():
			tick.Reset(tickInterval)
		case <-ctx.Done():
			return
		}
	}
}

// Node returns a Node's status.
func (s *Service) Node(id string) (fleet.NodeStatus, bool) {
	if t := s.term.Load(); t != nil {
		return t.table.status(id)
	}
	return s.local.node(id)
}

// Nodes returns the statuses of a Cluster's Nodes, or with an empty name of
// every Node, sorted by node.id.
func (s *Service) Nodes(cluster string) []fleet.NodeStatus {
	if t := s.term.Load(); t != nil {
		return t.table.list(cluster)
	}
	return s.local.list(cluster)
}

// Steady returns the last time Nodes of a Cluster may have been on their way from
// one replica or regional relay to another, now on a replica that does not lead,
// which cannot tell.
func (s *Service) Steady(cluster string) time.Time {
	if t := s.term.Load(); t != nil {
		return t.table.steadySince(cluster)
	}
	return s.clk.Now()
}

// Changed returns a channel closed at the next change of any status.
func (s *Service) Changed() <-chan struct{} {
	if t := s.term.Load(); t != nil {
		return t.table.changes()
	}
	return s.local.changes()
}
