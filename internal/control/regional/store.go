// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package regional

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/contentdir"
	"github.com/ravindu-rev/ruralz/internal/controlstore/feed"
	"github.com/ravindu-rev/ruralz/internal/controlstore/peernet"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// The pauses between two rounds over the replicas for one thing (target), which
// double from the first bound to the second, as those of the feed do.
const (
	minRetry = 250 * time.Millisecond
	maxRetry = 5 * time.Second
)

// strangersNamed is how many replicas at most are on the books that the relay
// took without knowing them (target).
const strangersNamed = 64

// StoreConfig configures a Store.
type StoreConfig struct {
	// ServerID names this relay, and BinaryVersion is the product version of its
	// binary.
	ServerID      controlstore.ServerID
	BinaryVersion string
	// Dir is the data directory of the relay. The Store keeps there the content
	// that it fetched, and what it knows of the deployment.
	Dir string
	// JoinPeer is the address that the join named, "" for none. The relay asks
	// there beside the replicas that it knows, unless its settings name others.
	JoinPeer string
	// Settings returns relay.peers[] and relay.clusters[] of the process
	// configuration as they are now, and ConfigDigest the digest of all of it.
	Settings     func() feed.Settings
	ConfigDigest func() string
	// TLS supplies the relay's peer certificate and the peer CA.
	TLS peernet.TLSSource
	// Dial opens the TCP connections to replicas; nil is a net.Dialer.
	Dial func(ctx context.Context, network, address string) (net.Conn, error)
	// Clock times the reports and judges certificates; nil is the real one.
	// PeerClock times the waits for replicas and the age of the state, as the
	// replicas time their contact with a leader; nil is the real one.
	Clock, PeerClock clock.Clock
	Logger           *slog.Logger
	// OnHalt is told once when the relay must not go on.
	OnHalt func(*controlstore.HaltError)
	// OnRecord is told when the relay has its record, and whenever that changed: it may
	// serve other Clusters then. It does not block. nil is told nothing.
	OnRecord func()
	// OnWhole is told of each whole state, such as the one of other Clusters that
	// follows on a change of the settings. It does not block. nil is told nothing.
	OnWhole func()
	// Random returns a number in [0, 1), for the order of the replicas and the
	// waits; nil is the one of math/rand.
	Random func() float64
}

// Store is the Control Store of a relay as the services for Nodes read it: the
// state of its Clusters, which a replica feeds it and which lives in memory
// alone, and the content that the state names, which it fetches and keeps on
// disk. Of the deployment itself a file keeps how far its state was and which
// replicas it has and had.
//
// The relay leads nothing, so a call that only a leader serves fails with
// RZ-CP-004, and what the relay has to say goes to the leader through a replica.
// Which one answers at an address is chance, so nothing here rests on two
// connections reaching the same one. Its methods are safe for concurrent use.
type Store struct {
	neverLeads
	cfg      StoreConfig
	memory   *memory
	mirror   *controlstore.Mirror
	content  *contentdir.Dir
	net      *peernet.Net
	follower *feed.Follower
	// requests and reads are the slots of what the relay has under way.
	requests, reads chan struct{}
	// ready is closed with the first whole state. fetch and report wake the
	// loops of these names.
	ready         chan struct{}
	fetch, report chan struct{}
	// reported is the replica that fed the relay when it reported last, lost counts
	// the lost histories by the first whole state, whole the whole states that OnWhole
	// heard of, and record is the modify index of the relay's record. Only the
	// follower's goroutine uses them.
	reported    controlstore.ServerID
	lost, whole int64
	record      uint64

	ctx    context.Context
	cancel context.CancelFunc

	mu     sync.Mutex
	halted *controlstore.HaltError
	// stepped is when the relay had the last step of its state, zero before the
	// first one, and step is closed and replaced with each.
	stepped time.Time
	step    chan struct{}
	// strangers are the replicas that the relay took since then without knowing
	// them.
	strangers map[controlstore.ServerID]bool
}

// The Store serves everything that a replica's does.
var _ controlstore.Replica = (*Store)(nil)

// OpenStore opens the Control Store of a relay, which asks the replicas for its
// state from then on.
func OpenStore(cfg StoreConfig) (*Store, error) {
	if cfg.Clock == nil {
		cfg.Clock = clock.Real()
	}
	if cfg.PeerClock == nil {
		cfg.PeerClock = clock.Real()
	}
	kept := &memory{dir: cfg.Dir, relay: cfg.ServerID, clk: cfg.Clock, log: cfg.Logger}
	s := &Store{
		cfg: cfg, memory: kept, mirror: controlstore.NewMirror(kept.recall()),
		requests: make(chan struct{}, maxRequests), reads: make(chan struct{}, maxReads),
		ready: make(chan struct{}), fetch: make(chan struct{}, 1), report: make(chan struct{}, 1),
		step: make(chan struct{}), strangers: map[controlstore.ServerID]bool{},
	}
	var err error
	if s.content, err = contentdir.Open(filepath.Join(cfg.Dir, contentDir), s.named); err != nil {
		return nil, err
	}
	s.net = peernet.New(peernet.Config{
		Dial: cfg.Dial, TLS: cfg.TLS, Clock: cfg.Clock, PeerClock: cfg.PeerClock, Logger: cfg.Logger,
		AnyReplica: true, Authorize: s.authorize, Changed: s.nextStep,
	})
	if s.follower, err = feed.NewFollower(feed.FollowerConfig{
		Mirror: s.mirror, BinaryVersion: cfg.BinaryVersion, Settings: s.settings, Applied: s.applied,
		Clock: cfg.PeerClock, Logger: cfg.Logger, Random: cfg.Random,
		Dial: func(ctx context.Context, address string) (net.Conn, controlstore.ServerID, error) {
			conn, peer, err := s.net.Dial(ctx, address, controlstore.ClassFeed)
			return conn, peer.ServerID, err
		},
	}); err != nil {
		return nil, err
	}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	s.net.Start()
	s.net.Go(s.follow)
	s.net.Go(s.fetchLoop)
	s.net.Go(s.reportLoop)
	return s, nil
}

// named reports whether the state names an object.
func (s *Store) named(d controlstore.Digest) bool {
	named := false
	s.mirror.View(func(v controlstore.View) { named = v.Referenced(d) })
	return named
}

// settings returns the settings of the feed: without relay.peers[] the address
// that the join named and those of the replicas that the relay knows.
func (s *Store) settings() feed.Settings {
	set := s.cfg.Settings()
	if len(set.Peers) > 0 {
		return set
	}
	if s.cfg.JoinPeer != "" {
		set.Peers = []string{s.cfg.JoinPeer}
	}
	s.mirror.View(func(v controlstore.View) {
		for _, m := range v.Members() {
			if !slices.Contains(set.Peers, m.Address) {
				set.Peers = append(set.Peers, m.Address)
			}
		}
	})
	return set
}

// authorize refuses a replica that the deployment removed, however old what the
// relay knows is, and one that it does not know. Only a relay that never knew any,
// or that heard nothing for so long that all of them may be others by now, takes
// one that it does not know by the word of the peer CA alone.
func (s *Store) authorize(p controlstore.PeerIdentity, address string) error {
	var refused error
	var known bool
	s.mirror.View(func(v controlstore.View) {
		_, pending := v.PendingMember(p.ServerID)
		refused, known = v.RefusesPeer(p), pending || v.IsMember(p.ServerID) || v.Revoked(p.ServerID)
	})
	if known || refused != nil && !s.outdated() {
		return refused
	}
	s.stranger(p.ServerID, address)
	return nil
}

// outdated reports whether the relay heard nothing of its deployment for
// controlstore.RebalanceAfter, neither a change nor that there is none.
func (s *Store) outdated() bool {
	f, _ := s.follower.Freshness()
	s.mu.Lock()
	defer s.mu.Unlock()
	return f == controlstore.Rebalancing && s.cfg.PeerClock.Since(s.stepped) >= controlstore.RebalanceAfter
}

// stranger says of a replica that the relay does not know that it takes it, once
// until the next step of its state.
func (s *Store) stranger(id controlstore.ServerID, address string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.strangers[id] {
		return
	}
	if len(s.strangers) >= strangersNamed {
		clear(s.strangers)
	}
	s.strangers[id] = true
	why := "it knows no replica yet"
	if s.mirror.Position() != (controlstore.Position{}) {
		why = fmt.Sprintf("it heard nothing of its deployment for more than %s", controlstore.RebalanceAfter)
	}
	s.cfg.Logger.Warn("the relay takes a replica that it does not know", slog.String(catalog.KeyServerID, string(id)),
		slog.String(catalog.KeyAddress, address), slog.String(catalog.KeyReason, why))
}

// nextStep returns a channel that the next step of the state closes, once all that
// authorize goes by follows it.
func (s *Store) nextStep() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.step
}

// follow keeps the state up to date until the Store ends or has to halt.
func (s *Store) follow() {
	var halt *controlstore.HaltError
	if errors.As(s.follower.Run(s.ctx), &halt) {
		s.halt(halt)
	}
}

// halt stops the Store for good.
func (s *Store) halt(h *controlstore.HaltError) {
	s.mu.Lock()
	first := s.halted == nil
	if first {
		s.halted = h
	}
	s.mu.Unlock()
	if !first {
		return
	}
	s.cancel()
	s.cfg.Logger.Error("the relay halts", slog.String(catalog.KeyError, h.Error()))
	if s.cfg.OnHalt != nil {
		s.cfg.OnHalt(h)
	}
}

// applied follows a step of the state: the file says what the relay knows then,
// the content that the state names no longer goes, a replica that began to feed the
// relay brings a report at once, and OnRecord hears of another record of the relay, as
// OnWhole does of a whole state.
//
// Services remember records by the index at which each one changed, which means
// nothing any more once the deployment lost the history of the state that they
// read. The relay then halts, and serves from the state that there is when it
// starts again.
func (s *Store) applied(released []controlstore.Digest) {
	s.memory.keep(s.mirror, false)
	s.stepTaken()
	lost := s.follower.Wholes(feed.WholeLost)
	select {
	case <-s.ready:
		if lost != s.lost {
			s.halt(&controlstore.HaltError{Reason: controlstore.HaltHistory, Err: errors.New("the deployment lost a part of the history that this relay served from: start the relay again")})
			return
		}
		s.content.Release(released)
	default:
		// What an earlier run of the relay left on disk.
		s.content.Sweep()
		s.lost = lost
		close(s.ready)
	}
	wake(s.fetch)
	if feeder := s.follower.Status().ServerID; feeder != s.reported {
		s.reported = feeder
		wake(s.report)
	}
	var record uint64
	s.mirror.View(func(v controlstore.View) { record = modified(v, controlstore.BucketRelays, string(s.cfg.ServerID)) })
	if record != s.record {
		s.record = record
		if s.cfg.OnRecord != nil {
			s.cfg.OnRecord()
		}
	}
	var whole int64
	for _, reason := range feed.WholeReasons() {
		whole += s.follower.Wholes(reason)
	}
	if whole != s.whole {
		s.whole = whole
		if s.cfg.OnWhole != nil {
			s.cfg.OnWhole()
		}
	}
}

// stepTaken has what goes by the last step of the state follow a new one.
func (s *Store) stepTaken() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stepped = s.cfg.PeerClock.Now()
	clear(s.strangers)
	close(s.step)
	s.step = make(chan struct{})
}

// wake wakes a loop without blocking.
func wake(c chan struct{}) {
	select {
	case c <- struct{}{}:
	default:
	}
}

// check returns why the Store serves nothing, or nil.
func (s *Store) check() error {
	s.mu.Lock()
	halted := s.halted
	s.mu.Unlock()
	switch {
	case halted != nil:
		return fmt.Errorf("%w: %w", controlstore.ErrHalted, halted)
	case s.ctx.Err() != nil:
		return controlstore.ErrClosed
	default:
		return nil
	}
}

// Run watches the goroutines of the Store until ctx ends: a panic of one goes on in
// Run, whose caller stops the relay. They end with Shutdown, not with ctx. One try
// of the feed that panics is none of them: it is a try that failed.
func (s *Store) Run(ctx context.Context) { s.net.Run(ctx) }

// ServerID returns the server ID of the relay.
func (s *Store) ServerID() controlstore.ServerID { return s.cfg.ServerID }

// Ready is closed once the relay has the first whole state.
func (s *Store) Ready() <-chan struct{} { return s.ready }

// Halted returns the *controlstore.HaltError that stopped the relay, or nil.
func (s *Store) Halted() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.halted == nil {
		return nil
	}
	return s.halted
}

// Waiting says, before the relay has a state, what it got for an answer at each
// address at which it asked for one. Afterwards it says why the relay serves no
// Cluster, "" for one that does.
func (s *Store) Waiting() string {
	if s.loaded() {
		return s.servesNone()
	}
	said := s.follower.Status().Said
	if len(said) == 0 {
		return "the relay asks the replicas for the state of its Clusters"
	}
	answers := make([]string, 0, len(said))
	for _, address := range slices.Sorted(maps.Keys(said)) {
		answers = append(answers, "at "+address+": "+said[address])
	}
	return "no replica gives the relay the state of its Clusters; " + strings.Join(answers, "; ")
}

// servesNone says why the relay serves no Cluster, as once its record lacks all that
// its settings name, "" for one that serves any.
func (s *Store) servesNone() string {
	named := s.cfg.Settings().Clusters
	var why error
	s.mirror.View(func(v controlstore.View) {
		if len(Clusters(v, s.cfg.ServerID, named)) == 0 {
			why = Admits(v, s.cfg.ServerID, named)
		}
	})
	if why == nil {
		return ""
	}
	return why.Error()
}

// loaded reports whether the relay has a state.
func (s *Store) loaded() bool {
	select {
	case <-s.ready:
		return true
	default:
		return false
	}
}

// View runs fn on the state.
func (s *Store) View(fn func(controlstore.View)) error {
	if err := s.check(); err != nil {
		return err
	}
	if !s.loaded() {
		return controlstore.ErrLoading
	}
	s.mirror.View(fn)
	return nil
}

// Changed returns a channel closed once the state changes.
func (s *Store) Changed() <-chan struct{} { return s.mirror.Changed() }

// Feed returns who feeds the relay, and what the others said.
func (s *Store) Feed() feed.Status { return s.follower.Status() }

// Wholes returns how often the relay took the whole state for a reason.
func (s *Store) Wholes(r feed.WholeReason) int64 { return s.follower.Wholes(r) }

// Restart opens the feed anew, so that changed settings apply.
func (s *Store) Restart() { s.follower.Restart() }

// Freshness returns the fencing state of the relay and the age of its state.
func (s *Store) Freshness() (controlstore.Freshness, time.Duration) { return s.follower.Freshness() }

// StaleAfter returns the bound for staleness that the replica told which feeds
// the relay, zero before one did.
func (s *Store) StaleAfter() time.Duration { return s.follower.StaleAfter() }

// LeaderContactAgeSeconds is ruralz_control_leader_contact_age_seconds: the age
// of the relay's state.
func (s *Store) LeaderContactAgeSeconds() int64 {
	_, age := s.Freshness()
	return int64(age / time.Second)
}

// MayServe reports whether the relay may send a Node the assignment a now, by
// the rules for a replica. Content that is not there yet starts a fetch.
func (s *Store) MayServe(a controlstore.Assignment, nodeHasActive bool) bool {
	var accepted, latest bool
	if err := s.View(func(v controlstore.View) { accepted, latest = v.Accepted(a), v.Latest(a) }); err != nil || !accepted {
		return false
	}
	if !s.content.Has(a.Digest) {
		wake(s.fetch)
		return false
	}
	f, _ := s.Freshness()
	return controlstore.MayServeAssignment(f, latest, nodeHasActive)
}

// HasContent reports whether an object is stored here.
func (s *Store) HasContent(d controlstore.Digest) bool { return s.content.Has(d) }

// Content returns an object that the state names, and fetches one that is not
// here yet.
func (s *Store) Content(ctx context.Context, d controlstore.Digest) (controlstore.Object, error) {
	if err := s.check(); err != nil {
		return controlstore.Object{}, err
	}
	o, err := s.content.Get(d)
	if err == nil || !errors.Is(err, controlstore.ErrNotFound) {
		return o, err
	}
	if err := s.fetchObject(ctx, d); err != nil {
		return controlstore.Object{}, err
	}
	return s.content.Get(d)
}

// replicas returns the addresses at which to ask for something now: the one of
// the feed first, where a replica answers, and then the others.
func (s *Store) replicas() []string {
	all := slices.Clone(s.settings().Peers)
	peer := s.follower.Status().Peer
	if peer == "" {
		return all
	}
	return append([]string{peer}, slices.DeleteFunc(all, func(address string) bool { return address == peer })...)
}

// rounds calls try with one address after another until that is the end of it,
// and over all of them again after a pause: another replica may answer there then,
// or the same one have what it lacked. No round begins once ctx ended or
// controlstore.SilenceLimit passed, and none without an address.
func (s *Store) rounds(ctx context.Context, try func(address string) (over bool)) {
	began := s.cfg.PeerClock.Now()
	for wait := minRetry; ; wait = min(2*wait, maxRetry) {
		addresses := s.replicas()
		for _, address := range addresses {
			if try(address) || ctx.Err() != nil {
				return
			}
		}
		if len(addresses) == 0 || s.cfg.PeerClock.Since(began)+wait > controlstore.SilenceLimit || s.cfg.PeerClock.Sleep(ctx, wait) != nil {
			return
		}
	}
}

// fetchObject fetches an object that the state names into the content directory,
// from the first replica that gives it. A replica fetches one that it lacks
// itself, and one that does not know of it yet may do so a moment later.
func (s *Store) fetchObject(ctx context.Context, d controlstore.Digest) error {
	err := errors.New("the relay knows no replica")
	s.rounds(ctx, func(address string) bool {
		if !s.named(d) {
			err = errors.New("the state does not name it")
			return true
		}
		err = s.fetchFrom(ctx, address, d)
		return err == nil
	})
	if err != nil {
		return fmt.Errorf("%w: no replica gives the relay %s: %w", controlstore.ErrNotFound, d, err)
	}
	return nil
}

// fetchFrom fetches an object from whichever replica answers at address.
func (s *Store) fetchFrom(ctx context.Context, address string, d controlstore.Digest) error {
	select {
	case s.reads <- struct{}{}:
		defer func() { <-s.reads }()
	case <-ctx.Done():
		return ctx.Err()
	case <-s.ctx.Done():
		return controlstore.ErrClosed
	}
	if err := s.net.Fetch(ctx, address, d, func(h controlstore.ObjectHeader, r io.Reader) error { return s.content.Write(d, h, r) }); err != nil {
		return err
	}
	if !s.named(d) {
		// The state let go of it meanwhile.
		s.content.Remove(d)
	}
	return nil
}

// fetchLoop fetches the content that the state names and the relay lacks, after
// every step of the state and with every report: an assignment is served once its
// content is here. What no replica gives it asks for again, after the pauses of
// rounds.
func (s *Store) fetchLoop() {
	wait := minRetry
	again := s.cfg.PeerClock.NewTimer(wait)
	again.Stop()
	defer again.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-s.fetch:
			wait = minRetry
		case <-again.C():
			wait = min(2*wait, maxRetry)
		}
		again.Stop()
		if !s.fetchMissing() {
			again.Reset(wait)
		}
	}
}

// fetchMissing asks at every address for each object that the relay lacks, until
// one gives it, and returns whether the relay has all of them then. An address
// where no replica answers is not asked for the objects after that.
func (s *Store) fetchMissing() (all bool) {
	var refs []controlstore.Digest
	s.mirror.View(func(v controlstore.View) { refs = v.References() })
	addresses := s.replicas()
	all = true
	for _, d := range s.content.Missing(refs) {
		got := false
		for i := 0; i < len(addresses) && !got; {
			err := s.fetchFrom(s.ctx, addresses[i], d)
			if s.ctx.Err() != nil {
				return false
			}
			if got = err == nil; got {
				break
			}
			s.cfg.Logger.Debug("content fetch failed", slog.String(catalog.KeyAddress, addresses[i]), slog.String(catalog.KeyError, err.Error()))
			if unopened(err) {
				addresses = slices.Delete(addresses, i, i+1)
			} else {
				i++
			}
		}
		all = all && got
	}
	return all
}

// unopened reports whether err is that of a connection that did not open, so that
// another replica can be asked the same.
func unopened(err error) bool {
	var dial *peernet.DialError
	return errors.As(err, &dial)
}

// SendStatus has the leader answer a request of this relay, through whichever
// replica takes it. While none feeds the relay, or without a leader, it is
// RZ-CP-004.
func (s *Store) SendStatus(ctx context.Context, kind string, payload json.RawMessage) (json.RawMessage, error) {
	if err := controlstore.ForwardedKind(kind); err != nil {
		return nil, err
	}
	resp, err := s.ask(ctx, controlstore.StatusRequest{Kind: kind, Payload: payload})
	if err != nil {
		return nil, err
	}
	return resp.Answer()
}

// ask sends a request to a replica. Where the connection does not open another one
// gets it; what one replica may have passed on already goes to no other.
func (s *Store) ask(ctx context.Context, req controlstore.StatusRequest) (controlstore.StatusResponse, error) {
	if err := s.check(); err != nil {
		return controlstore.StatusResponse{}, err
	}
	failed := func(format string, args ...any) (controlstore.StatusResponse, error) {
		return controlstore.StatusResponse{}, controlstore.Errorf(controlstore.ErrNoLeader, format, args...)
	}
	waiting, cancel := s.net.Patient(ctx)
	defer cancel()
	select {
	case s.requests <- struct{}{}:
		defer func() { <-s.requests }()
	case <-waiting.Done():
		return failed("the relay has %d requests under way: %w", maxRequests, context.Cause(waiting))
	case <-s.ctx.Done():
		return controlstore.StatusResponse{}, controlstore.ErrClosed
	}
	asking, stop := s.net.Patient(ctx)
	defer stop()
	unfed := errors.New("no replica feeds this relay")
	resp, err := controlstore.StatusResponse{}, unfed
	s.rounds(asking, func(address string) bool {
		if s.follower.Status().Peer == "" {
			err = unfed
			return true
		}
		resp, err = s.net.Ask(asking, address, req)
		return !unopened(err)
	})
	if err != nil {
		return failed("%w", err)
	}
	return resp, nil
}

// reportLoop reports the release and the progress of the relay to the leader
// every controlstore.ReportInterval, and at once when another replica feeds the
// relay. A leader that refuses the release halts the relay.
func (s *Store) reportLoop() {
	t := s.cfg.Clock.NewTimer(controlstore.ReportInterval)
	defer t.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-t.C():
			t.Reset(controlstore.ReportInterval)
		case <-s.report:
		}
		s.reportOnce()
		s.memory.keep(s.mirror, false)
		wake(s.fetch)
	}
}

// reportOnce sends one report.
func (s *Store) reportOnce() {
	st := controlstore.ReplicaStatus{ServerID: s.cfg.ServerID, BinaryVersion: s.cfg.BinaryVersion, AppliedIndex: s.mirror.Position().Index}
	if s.cfg.ConfigDigest != nil {
		st.ConfigDigest = s.cfg.ConfigDigest()
	}
	resp, err := s.ask(s.ctx, controlstore.StatusRequest{Kind: controlstore.StatusReplica, Replica: &st})
	switch {
	case err != nil:
		s.cfg.Logger.DebugContext(s.ctx, "status report not delivered", slog.String(catalog.KeyError, err.Error()))
	case resp.Code == controlstore.CodeFinalize:
		s.halt(&controlstore.HaltError{Reason: controlstore.HaltReport, Err: fmt.Errorf("%s: %s", resp.Code, resp.Detail)})
	case !resp.Accepted:
		s.cfg.Logger.DebugContext(s.ctx, "status report refused", slog.String(catalog.KeyReason, cmp.Or(resp.Code, "no code")+": "+resp.Detail))
	}
}

// Shutdown ends the connections of the relay, waits for what runs, and keeps what
// the relay knows. A panic that Run did not hear of goes on once all of that is
// done.
func (s *Store) Shutdown(context.Context) error {
	s.cancel()
	defer s.memory.keep(s.mirror, true)
	s.net.Close()
	return nil
}
