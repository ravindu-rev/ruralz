// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package revocation keeps the signed revocation feeds of Ruralz Control
// (docs/architecture/08-security-and-identity.md "Revocation",
// docs/architecture/04-control-plane-and-gitops.md "Control Stream").
//
// # A feed
//
// Each Cluster has one feed: signed entries whose sequences follow each
// other without a gap, and a head that names the last sequence and holds
// the high-water mark signed with it. Both are records of the Control
// Store, written in one entry with their audit entry. An entry whose
// work is done is replaced, at its original sequence, by a signed collected
// item that covers every neighbor whose work is done too, so a feed never
// has an unsigned gap and holds at most a few records more than live
// entries. A collection that Nodes must act on, of an entry that would not
// end by itself, also takes a removed item at a sequence of its own.
//
// The sequences of a feed begin above its storeEpoch in Unix milliseconds,
// and a new storeEpoch moves them past its own. Whatever sequence a Node
// brings from a deployment that a restore retired, or from a Cluster that
// was deleted, is thus below the feed's horizon, and the Node is sent the
// whole feed.
//
// # Who does what
//
// Every replica holds a copy of the feeds in memory, from which it answers
// the Control Stream servers as fleet.Revocations. The leader writes: the
// entries operators add, the certificates of revoked Nodes, collections,
// tombstones, and every entry signed anew after the online key or the
// storeEpoch changed. It also signs a high-water mark every 10 seconds,
// which never enters the log: followers fetch the marks with a
// status-forwarding message.
package revocation

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/revocation"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/telemetry/aggregate"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// component names this package's work in logs.
const component = "revocations"

// Codes this package raises
// (docs/architecture/04-control-plane-and-gitops.md "API summary").
const (
	// CodeUnavailable is RZ-CP-020: this replica has not read the feeds
	// yet, or a record of one cannot be read.
	CodeUnavailable = "RZ-CP-020"
	// CodeCap is RZ-CP-022: the Cluster's feed is at its entry cap.
	CodeCap = "RZ-CP-022"
)

// Limits of a feed (docs/architecture/08-security-and-identity.md
// "Revocation").
const (
	// Cap is the most entries a Cluster's feed holds (target).
	Cap = revocation.MaxEntries
	// ReservedKeys is how many of them only key entries may use (target),
	// so a leaked IdP key can be revoked whatever filled the feed.
	ReservedKeys = 1000
	// MaxReason bounds the reason an operator gives, in bytes (target).
	MaxReason = 1024
)

// Timings of a feed (docs/architecture/08-security-and-identity.md
// "Revocation").
const (
	// MarkInterval is how often the leader signs a high-water mark
	// (target).
	MarkInterval = 10 * time.Second
	// FetchInterval is how often a follower fetches the leader's marks
	// (target), at the cadence of its status reports.
	FetchInterval = 5 * time.Second
	// KeyUnseen is how long no Node may have seen a revoked IdP key in its
	// issuer's JWKS before the key's entry is collected: the 6-hour clamp
	// of the JWKS refresh and the maximum token lifetime, 30 hours
	// (target).
	KeyUnseen = 6*time.Hour + revocation.MaxTokenLifetime
	// ackGrace is how long a connected Node may take to acknowledge a key entry
	// before it counts as one that cannot tell whether the key is served
	// (target). Each new stream of a Node begins without an acknowledgment.
	ackGrace = time.Minute
	// passInterval is how often the leader looks for entries to collect.
	passInterval = time.Minute
	// expiryMargin is how long after its end an entry is collected, so a
	// Node whose clock runs behind the leader's still gets it.
	expiryMargin = time.Minute
	// credentialAge is the least age at which an API key or auth.basic
	// entry is collected (target), so that one made while a Revision that
	// holds its credential is being built outlives the build.
	credentialAge = time.Hour
	// tombstoneAge is the least age of the tombstones that let an API key
	// entry go (target): a revert that began before them shows by then.
	tombstoneAge = time.Minute
	// removedAge is how long a removed item stays in the feed before it is
	// collected itself (target), and maxRemoved how many stay at most
	// (target). A Node that has not seen one by then is sent the whole
	// feed.
	removedAge = 24 * time.Hour
	maxRemoved = 1000
)

// Store is what the feeds need of the Control Store.
type Store interface {
	View(fn func(controlstore.View)) error
	Changed() <-chan struct{}
	Propose(ctx context.Context, p controlstore.Proposal) (controlstore.Result, error)
	Content(ctx context.Context, d controlstore.Digest) (controlstore.Object, error)
}

// Options configure a Service.
type Options struct {
	Store Store
	// ServerID names this replica in the audit entries of what the leader
	// does by itself.
	ServerID string
	// Signer returns the active online key's signer, or RZ-CP-014.
	Signer func() (signed.Signer, error)
	// NodeCA returns the CA that issues Node certificates, whose entries
	// name it as their issuer.
	NodeCA func() (*x509.Certificate, error)
	// SendStatus delivers a status-forwarding message to the leader and
	// returns its answer; nil fetches no marks.
	SendStatus func(ctx context.Context, kind string, payload json.RawMessage) (json.RawMessage, error)
	// Live returns what Nodes report. Nil, or while it returns nil, no
	// entry whose collection waits for a Node's word is collected.
	Live func() fleet.Live
	// Meter exports the leader's gauges; nil exports none.
	Meter *aggregate.Registry
	// Clock times marks, expiry and collection; nil is clock.Real().
	Clock clock.Clock
	// Logger receives state changes and failures; nil discards them.
	Logger *slog.Logger
}

// Service is one replica's revocation feeds.
type Service struct {
	o   Options
	log *slog.Logger

	// limit and reserved are Cap and ReservedKeys, and maxOps is the size of
	// a proposal's ops; only tests lower them.
	limit, reserved, maxOps int

	// feeds is the copy by Cluster; neither the map nor a feed changes once
	// it is stored. loaded is set once the first copy is.
	feeds  atomic.Pointer[map[string]*feed]
	loaded atomic.Bool
	// holdings are the credentials the recorded Revisions hold.
	holdings holdings

	// syncMu serializes the replacement of feeds, and guards known: the
	// newest mark of each Cluster this replica signed or fetched, which its
	// copy may not have reached yet.
	syncMu sync.Mutex
	known  map[string]mark

	// mu guards changed, closed and replaced at the next entry or mark, and
	// issued, the issue time of the last mark signed here for each Cluster.
	mu      sync.Mutex
	changed chan struct{}
	issued  map[string]time.Time

	// writing holds a token while a write of this replica is under way: the
	// leader's writes follow each other, each on the copy the one before it
	// left.
	writing chan struct{}

	// leading is set while this replica leads, and entries and served are
	// its gauges.
	leading atomic.Bool
	entries atomic.Int64
	served  atomic.Int64
}

var _ fleet.Revocations = (*Service)(nil)

// New returns the feeds of a replica. The caller runs Run while the
// replica runs and Lead while it leads, and answers StatusMarks with
// Marks.
func New(o Options) (*Service, error) {
	if o.Clock == nil {
		o.Clock = clock.Real()
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	if o.Live == nil {
		o.Live = func() fleet.Live { return nil }
	}
	s := &Service{
		o: o, log: o.Logger.With(slog.String(catalog.KeyComponent, component)), limit: Cap, reserved: ReservedKeys, maxOps: maxOps,
		known: map[string]mark{}, changed: make(chan struct{}), issued: map[string]time.Time{}, writing: make(chan struct{}, 1),
	}
	s.feeds.Store(&map[string]*feed{})
	if o.Meter != nil {
		if err := o.Meter.GaugeFunc(catalog.ControlRevocationEntries, nil, s.entries.Load); err != nil {
			return nil, fmt.Errorf("revocation: %w", err)
		}
		if err := o.Meter.GaugeFunc(catalog.ControlRevokedKeysServed, nil, s.served.Load); err != nil {
			return nil, fmt.Errorf("revocation: %w", err)
		}
	}
	return s, nil
}

// Run keeps the copy, the credentials of the recorded Revisions and, on a
// follower, the leader's marks current until ctx is done. A panic of one loop
// ends the others, and goes on in Run.
func (s *Service) Run(ctx context.Context) {
	loops, ctx := goroutine.NewGroup(ctx)
	loops.Go(func() { s.loop(ctx, 0, 0, s.follow) })
	loops.Go(func() { s.loop(ctx, holdingsSpacing, holdingsRetry, s.readHoldings) })
	if s.o.SendStatus != nil {
		loops.Go(func() { s.fetchLoop(ctx) })
	}
	loops.Wait()
}

// loop calls step at once, again after each change of the Control Store or
// of the feeds, at most once per spacing, and after idle at the latest when
// that is above zero. A step that returns true has more to do and is called
// again at once.
func (s *Service) loop(ctx context.Context, spacing, idle time.Duration, step func(context.Context) bool) {
	for {
		store, feeds := s.o.Store.Changed(), s.Changed()
		began := s.o.Clock.Now()
		more := step(ctx)
		if ctx.Err() != nil {
			return
		}
		if more {
			continue
		}
		if !s.pause(ctx, idle, store, feeds) {
			return
		}
		if spacing > 0 {
			if t := s.o.Clock.NewTimerAt(began.Add(spacing)); !wait(ctx, t.C()) {
				t.Stop()
				return
			}
		}
	}
}

// pause waits until one of two channels is closed or idle passed, and
// reports false once ctx is done.
func (s *Service) pause(ctx context.Context, idle time.Duration, a, b <-chan struct{}) bool {
	var due <-chan time.Time
	if idle > 0 {
		t := s.o.Clock.NewTimer(idle)
		defer t.Stop()
		due = t.C()
	}
	select {
	case <-ctx.Done():
		return false
	case <-a:
	case <-b:
	case <-due:
	}
	return true
}

// wait waits for a timer and reports false once ctx is done.
func wait(ctx context.Context, due <-chan time.Time) bool {
	select {
	case <-ctx.Done():
		return false
	case <-due:
		return true
	}
}

// Changed returns a channel closed at the next entry or mark.
func (s *Service) Changed() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.changed
}

// notify wakes who waits on Changed.
func (s *Service) notify() {
	s.mu.Lock()
	defer s.mu.Unlock()
	close(s.changed)
	s.changed = make(chan struct{})
}

// Since returns the signed entries that a Node of a Cluster lacks which
// holds every entry up to seq, in sequence order, and the newest signed
// high-water mark; false before the Cluster has one. The first entry may
// lie at or before seq, when a run of collected sequences reaches past it.
// A Node below the feed's horizon is sent the whole feed. The entries are
// shared: the caller does not change them.
func (s *Service) Since(cluster string, seq uint64) ([]signed.Envelope, signed.Envelope, bool) {
	f := (*s.feeds.Load())[cluster]
	if f == nil || f.err != nil {
		return nil, signed.Envelope{}, false
	}
	return f.since(seq), f.mark.env, true
}

// Signs reports whether a committed entry or mark still names the online
// key keyID, so that a rotation does not retire the key before the feeds
// are signed anew. Before the first copy it reports true.
func (s *Service) Signs(keyID string) bool {
	if !s.loaded.Load() {
		return true
	}
	for _, f := range *s.feeds.Load() {
		if f.err != nil || f.signers[keyID] > 0 || f.head.Mark.KeyID == keyID {
			return true
		}
	}
	return false
}
