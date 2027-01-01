// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package raft is the default Control Store driver (ADR-0006): embedded
// hashicorp/raft with the raft-boltdb/v2 log and stable store on bbolt, a
// file snapshot store keeping two snapshots, the controlstore.Machine as
// the state machine, a digest-addressed content store, and the 8092 peer
// layer over mutual TLS. It is the only package that imports
// hashicorp/raft (depguard), and ruralzd never links it (depgate).
//
// # Data directory
//
//	raft/raft.db     bbolt log and stable store, with the persisted commit index
//	snapshots/       state-machine snapshots, never content objects
//	content/sha256/  content objects by digest
//
// # Time
//
// hashicorp/raft runs its heartbeats, elections and leader contact on the
// real clock, so freshness, peer contact and the 8092 byte budget read the
// real clock too. Every other time the store keeps (entry times, the
// finalize soak, the audit retention, the status-report cadence, the
// leadership transfer bound) runs on Config.Clock, which tests replace.
package raft

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hashicorp/go-hclog"
	hraft "github.com/hashicorp/raft"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/contentdir"
	"github.com/ravindu-rev/ruralz/internal/controlstore/peernet"
	"github.com/ravindu-rev/ruralz/internal/controlstore/upkeep"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// snapshotsKept is how many state-machine snapshots a replica keeps: two
// (docs/operations/03-capacity-planning.md "Ruralz Control sizing").
const snapshotsKept = 2

// Config configures one replica.
type Config struct {
	// DataDir holds the Control Store (RURALZ_DATA_DIR).
	DataDir string
	// ServerID is this replica's server ID, which its peer certificate
	// names.
	ServerID controlstore.ServerID
	// Address is the peer address other replicas dial, HOST:PORT on 8092.
	Address string
	// Listener is the bound 8092 listener; the store closes it.
	Listener net.Listener
	// Dial opens the TCP connections to other replicas' 8092, of every
	// class; nil is a net.Dialer. A test that cuts a replica off from the
	// others replaces it.
	Dial func(ctx context.Context, network, address string) (net.Conn, error)
	// TLS supplies the peer certificate and peer CA pool.
	TLS peernet.TLSSource
	// Bootstrap starts a single-voter cluster on an empty Control Store:
	// the first ruralz control serve. A directory join or restore wrote
	// never bootstraps.
	Bootstrap bool
	// Peers are addresses to report to while no leader is known, such as
	// the peer ruralz control join dialed.
	Peers []string
	// BinaryVersion is this binary's product version.
	BinaryVersion string
	// Clock runs the store's own times; nil is clock.Real().
	Clock clock.Clock
	// Logger receives the store's and raft's records; nil discards.
	Logger *slog.Logger
	// AuditRetention prunes sealed audit segments older than it once a
	// backup holds them; zero is DefaultAuditRetention. SetAuditRetention
	// changes it while the store runs.
	AuditRetention time.Duration
	// TimedSoak, when positive, finalizes an upgrade without an operator
	// once the finalize conditions have held without a break for it,
	// committing the entry TimedFinalizeAudit returns with the version
	// advance. SetTimedSoak changes it while the store runs; a positive
	// soak needs TimedFinalizeAudit.
	TimedSoak          time.Duration
	TimedFinalizeAudit func(controlstore.FinalizeStatus) []byte
	// ConfigDigest, when set, returns the digest of the process
	// configuration this replica applies, which its status reports carry
	// so the leader sees replicas that disagree.
	ConfigDigest func() string
	// HeartbeatTimeout, ElectionTimeout, LeaderLeaseTimeout and
	// CommitTimeout override hashicorp/raft's defaults (1000 ms, 1000 ms,
	// 500 ms and 50 ms) when positive.
	HeartbeatTimeout   time.Duration
	ElectionTimeout    time.Duration
	LeaderLeaseTimeout time.Duration
	CommitTimeout      time.Duration
	// ForwardHandler and JoinHandler serve the write-forwarding and Join
	// classes; a connection of a class without one closes.
	ForwardHandler controlstore.Handler
	JoinHandler    controlstore.Handler
	// RelayHandlers serve the classes that a regional relay may open. Without
	// them 8092 admits no relay.
	RelayHandlers map[controlstore.Class]controlstore.Handler
	// StatusHandler serves, on the leader, the status-forwarding requests
	// of kinds other than the store's own replica reports, which
	// followers send with SendStatus; nil refuses them.
	StatusHandler controlstore.StatusHandler
	// KeepChanges and ClusterOf are the options of controlstore.NewMachine of
	// these names: what the replica remembers for the relays that it feeds.
	KeepChanges int
	ClusterOf   func(bucket string, value []byte) string
	// beforeInitVersion, set only by tests, runs before a new store's first
	// leader proposes the Control Store version.
	beforeInitVersion func()
	// peerClock, set only by tests, times the waits for other replicas in
	// place of the wall clock.
	peerClock clock.Clock
	// OnHalt is told once when the replica halts, so the process exports
	// it and stops before serving.
	OnHalt func(*controlstore.HaltError)
}

// Store is one replica's Control Store on Raft. Its Keeper does what no
// driver does its own way.
type Store struct {
	*upkeep.Keeper

	cfg     Config
	id      controlstore.ServerID
	binary  controlstore.Version
	clk     clock.Clock
	rclk    clock.Clock
	log     *slog.Logger
	machine *controlstore.Machine
	content *contentdir.Dir
	logs    *commitLog
	snaps   *hraft.FileSnapshotStore
	net     *peernet.Net
	nt      *raftTransport
	r       *hraft.Raft
	ready   chan struct{}
	started time.Time

	ctx    context.Context
	cancel context.CancelFunc
	// wg is the store's goroutines, which Run watches.
	wg goroutine.Group
	// futures counts the raft calls under way, whose futures drain waits for.
	futures sync.WaitGroup

	fetchCh  chan struct{}
	reportCh chan struct{}
	truncCh  chan struct{}
	haltCh   chan struct{}

	mu          sync.Mutex
	lead        *leadState
	leadGen     uint64
	leadChanged chan struct{}
	leaderUntil time.Time
	halted      *controlstore.HaltError
	closed      bool
	// drained is set once no raft call starts any more.
	drained bool
	// steppedDown is set once the replica tried to hand leadership over for a
	// stop.
	steppedDown atomic.Bool

	// beforeBarrier, set only by tests, runs when this replica becomes
	// raft leader, before its Barrier.
	beforeBarrier atomic.Pointer[func()]
	// afterStepDown, set only by tests, gets the result of the leadership
	// transfer of a stopping leader.
	afterStepDown atomic.Pointer[func(error)]
	// beforeTransfer, set only by tests, runs before each leadership
	// transfer attempt; an error it returns fails the attempt.
	beforeTransfer atomic.Pointer[func() error]
}

// leadState is the published leadership of one term.
type leadState struct {
	term    uint64
	barrier uint64
	lost    chan struct{}
}

// Compile-time check of the contract.
var _ controlstore.Replica = (*Store)(nil)

// validate checks the configuration.
func (c *Config) validate() (controlstore.Version, error) {
	switch {
	case c.DataDir == "":
		return controlstore.Version{}, fmt.Errorf("%w: a data directory", controlstore.ErrInvalid)
	case c.Address == "":
		return controlstore.Version{}, fmt.Errorf("%w: a peer address", controlstore.ErrInvalid)
	case c.Listener == nil:
		return controlstore.Version{}, fmt.Errorf("%w: an 8092 listener", controlstore.ErrInvalid)
	case c.TLS == nil:
		return controlstore.Version{}, fmt.Errorf("%w: peer TLS credentials", controlstore.ErrInvalid)
	}
	if err := upkeep.CheckSettings(c.AuditRetention, c.TimedSoak, c.TimedFinalizeAudit); err != nil {
		return controlstore.Version{}, err
	}
	if err := c.ServerID.Validate(); err != nil {
		return controlstore.Version{}, err
	}
	if _, _, err := net.SplitHostPort(c.Address); err != nil {
		return controlstore.Version{}, fmt.Errorf("%w: peer address %q: %w", controlstore.ErrInvalid, c.Address, err)
	}
	return controlstore.ParseVersion(c.BinaryVersion)
}

// Open opens the Control Store in cfg.DataDir and starts the replica: it
// restores the newest snapshot, applies the committed entries after it
// (Ready closes then) and joins the Raft cluster. A state this binary
// must not serve is a *controlstore.HaltError.
func Open(cfg Config) (*Store, error) {
	binary, err := cfg.validate()
	if err != nil {
		_ = cfg.Listener.Close()
		return nil, err
	}
	if cfg.Clock == nil {
		cfg.Clock = clock.Real()
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	s := &Store{
		cfg: cfg, id: cfg.ServerID, binary: binary, clk: cfg.Clock, rclk: clock.Real(),
		log:     cfg.Logger.With(slog.String(catalog.KeyComponent, "controlstore")),
		machine: controlstore.NewMachine(binary, controlstore.KeepChanges(cfg.KeepChanges), controlstore.ClusterOf(cfg.ClusterOf)),
		ready:   make(chan struct{}),
		fetchCh: make(chan struct{}, 1), reportCh: make(chan struct{}, 1), truncCh: make(chan struct{}, 1), haltCh: make(chan struct{}, 1),
		leadChanged: make(chan struct{}),
	}
	s.Keeper = upkeep.New(upkeep.Config{
		Machine: s.machine, Clock: s.clk, Logger: s.log, Check: s.check, CheckLeader: s.checkLeader, Commit: s.propose,
		Admit: s.admit, StatusHandler: cfg.StatusHandler,
		AuditRetention: cfg.AuditRetention, TimedSoak: cfg.TimedSoak, TimedFinalizeAudit: cfg.TimedFinalizeAudit,
	})
	s.started = s.rclk.Now()
	s.ctx, s.cancel = context.WithCancel(context.Background())
	if err := s.open(); err != nil {
		s.cancel()
		s.closeStores()
		_ = cfg.Listener.Close()
		return nil, err
	}
	s.wg.Go(func() { s.net.Run(s.ctx) })
	s.wg.Go(s.haltLoop)
	s.wg.Go(s.leadershipLoop)
	s.wg.Go(s.fetchLoop)
	s.wg.Go(s.reportLoop)
	s.wg.Go(s.truncateLoop)
	if s.haltErr() == nil {
		close(s.ready)
	}
	return s, nil
}

// open builds the stores, this replica's side of 8092 and raft.
func (s *Store) open() error {
	dir := s.cfg.DataDir
	for _, d := range []string{dir, filepath.Join(dir, "raft"), filepath.Join(dir, "snapshots")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return fmt.Errorf("controlstore: data directory: %w", err)
		}
	}
	rlog := newRaftLogger(s.cfg.Logger)
	var err error
	if s.content, err = contentdir.Open(filepath.Join(dir, "content"), s.referenced); err != nil {
		return err
	}
	if s.logs, err = openLog(filepath.Join(dir, "raft", "raft.db")); err != nil {
		return err
	}
	if s.snaps, err = hraft.NewFileSnapshotStoreWithLogger(filepath.Join(dir, "snapshots"), snapshotsKept, rlog); err != nil {
		return fmt.Errorf("controlstore: snapshot store: %w", err)
	}
	rc := s.raftConfig(rlog)
	if err := s.loadLocal(); err != nil {
		return s.errOpen(err)
	}
	peerClock := s.rclk
	if s.cfg.peerClock != nil {
		peerClock = s.cfg.peerClock
	}
	layer := newStreamLayer(s.cfg.Address)
	s.net = s.newNet(layer, peerClock)
	s.nt = newRaftTransport(layer, peerClock, rc.ElectionTimeout, s.log, rlog)
	existing, err := hraft.HasExistingState(s.logs, s.logs, s.snaps)
	if err != nil {
		return fmt.Errorf("controlstore: read raft state: %w", err)
	}
	f := &fsm{s: s}
	if !existing && s.cfg.Bootstrap {
		cfgs := hraft.Configuration{Servers: []hraft.Server{{Suffrage: hraft.Voter, ID: hraft.ServerID(s.id), Address: hraft.ServerAddress(s.cfg.Address)}}}
		if err := hraft.BootstrapCluster(rc, s.logs, s.logs, s.snaps, s.nt, cfgs); err != nil {
			return fmt.Errorf("controlstore: bootstrap: %w", err)
		}
	}
	r, err := hraft.NewRaft(rc, f, s.logs, s.logs, s.snaps, s.nt)
	if err != nil {
		return s.errOpen(fmt.Errorf("controlstore: start raft: %w", err))
	}
	s.r = r
	if err := s.machine.CheckRun(s.newestSnapshot()); err != nil {
		var h *controlstore.HaltError
		if errors.As(err, &h) {
			s.haltWith(h)
		}
		return err
	}
	// Only now may peers reach the handlers, which use raft.
	s.net.Start()
	return nil
}

// newNet returns this replica's side of 8092, on which layer has the
// connections of raft.
func (s *Store) newNet(layer *streamLayer, peerClock clock.Clock) *peernet.Net {
	layer.net = peernet.New(peernet.Config{
		Listener: s.cfg.Listener, Dial: s.cfg.Dial, TLS: s.cfg.TLS, Clock: s.clk, PeerClock: peerClock, Logger: s.log,
		Authorize: s.authorizePeer, Changed: s.machine.Changed,
		Handlers: peernet.Handlers{
			controlstore.RoleReplica: {
				controlstore.ClassRaft:    layer.serve,
				controlstore.ClassContent: s.serveContent,
				controlstore.ClassStatus:  s.serveStatus,
				controlstore.ClassForward: s.cfg.ForwardHandler,
				controlstore.ClassJoin:    s.cfg.JoinHandler,
			},
			controlstore.RoleRelay: s.cfg.RelayHandlers,
			"":                     {controlstore.ClassJoin: s.cfg.JoinHandler},
		},
	})
	return layer.net
}

// loadLocal loads the Control Store before raft starts: the newest
// readable snapshot, then the committed entries after it up to the
// persisted commit index, so a replica serves its committed state, and
// is ready, before any leader contact, quorum or not. raft then starts
// without restoring the snapshot itself and scans every configuration
// entry after it; the entries it delivers again are skipped by index. An
// entry, snapshot or state this binary must not run halts.
func (s *Store) loadLocal() error {
	list, err := s.snaps.List()
	if err != nil {
		return fmt.Errorf("controlstore: list snapshots: %w", err)
	}
	for i, meta := range list {
		snap, err := s.readLocalSnapshot(meta.ID)
		if err == nil {
			s.machine.Restore(snap)
			break
		}
		var h *controlstore.HaltError
		if errors.As(err, &h) {
			s.haltWith(h)
			return h
		}
		s.log.Error("local snapshot unreadable", slog.String(catalog.KeyError, err.Error()))
		if i == len(list)-1 {
			return fmt.Errorf("controlstore: no local snapshot is readable: %w", err)
		}
	}
	upto, err := s.logs.committed()
	if err != nil {
		return fmt.Errorf("controlstore: read the commit index: %w", err)
	}
	for idx := s.machine.Index() + 1; idx <= upto; idx++ {
		var l hraft.Log
		if err := s.logs.GetLog(idx, &l); err != nil {
			return fmt.Errorf("controlstore: read committed entry %d: %w", idx, err)
		}
		if err := s.applyLocal(&l); err != nil {
			return err
		}
	}
	s.logs.noteApplied(s.machine.Index())
	return nil
}

// readLocalSnapshot decodes one local snapshot.
func (s *Store) readLocalSnapshot(id string) (*controlstore.Snapshot, error) {
	_, rc, err := s.snaps.Open(id)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rc.Close() }()
	return controlstore.ReadSnapshot(rc, s.binary)
}

// applyLocal applies one committed entry of the startup replay.
func (s *Store) applyLocal(l *hraft.Log) error {
	switch l.Type {
	case hraft.LogCommand:
		res, err := s.machine.Apply(l.Index, l.Data)
		if err != nil {
			var h *controlstore.HaltError
			if errors.As(err, &h) {
				s.haltWith(h)
			}
			return err
		}
		s.content.Release(res.Released)
	case hraft.LogConfiguration:
		s.machine.SetConfiguration(l.Index, members(hraft.DecodeConfiguration(l.Data)))
	default:
		// No-op and barrier entries never reach the state machine.
	}
	return nil
}

// members converts a raft configuration.
func members(c hraft.Configuration) []controlstore.Member {
	out := make([]controlstore.Member, 0, len(c.Servers))
	for _, srv := range c.Servers {
		out = append(out, controlstore.Member{ServerID: controlstore.ServerID(srv.ID), Address: string(srv.Address), Voter: srv.Suffrage == hraft.Voter})
	}
	return out
}

// errOpen is the error a failed Open returns: the halt, when one stopped
// it.
func (s *Store) errOpen(err error) error {
	if h := s.haltErr(); h != nil {
		return h
	}
	return err
}

// raftConfig returns the hashicorp/raft configuration: its defaults, the
// timing overrides and no legacy telemetry. The store restores the
// snapshot and replays the committed entries itself (loadLocal), so raft
// restores no snapshot at start and runs no replay of its own.
func (s *Store) raftConfig(rlog hclog.Logger) *hraft.Config {
	rc := hraft.DefaultConfig()
	rc.LocalID = hraft.ServerID(s.id)
	rc.Logger = rlog
	rc.NoLegacyTelemetry = true
	rc.NoSnapshotRestoreOnStart = true
	for _, o := range []struct {
		v   time.Duration
		dst *time.Duration
	}{
		{s.cfg.HeartbeatTimeout, &rc.HeartbeatTimeout},
		{s.cfg.ElectionTimeout, &rc.ElectionTimeout},
		{s.cfg.LeaderLeaseTimeout, &rc.LeaderLeaseTimeout},
		{s.cfg.CommitTimeout, &rc.CommitTimeout},
	} {
		if o.v > 0 {
			*o.dst = o.v
		}
	}
	return rc
}

// newestSnapshot returns the index of the newest local snapshot, zero
// without one.
func (s *Store) newestSnapshot() uint64 {
	if s.snaps == nil {
		return 0
	}
	list, err := s.snaps.List()
	if err != nil || len(list) == 0 {
		return 0
	}
	return list[0].Index
}

// closeStores closes the bbolt file and 8092 after a failed Open.
func (s *Store) closeStores() {
	if s.r != nil {
		_ = s.r.Shutdown().Error()
	}
	if s.nt != nil {
		_ = s.nt.Close()
	}
	if s.net != nil {
		s.net.Close()
	}
	if s.logs != nil {
		_ = s.logs.Close()
	}
}

// Run watches the goroutines of the store until ctx ends: a panic of one goes on
// in Run, whose caller stops the replica. They end with Shutdown, not with ctx.
// hashicorp/raft starts goroutines of its own, which call the state machine and
// the logs; a panic there ends the process.
func (s *Store) Run(ctx context.Context) { s.wg.Watch(ctx) }

// ServerID returns this replica's server ID.
func (s *Store) ServerID() controlstore.ServerID { return s.id }

// Ready is closed once the Control Store loaded.
func (s *Store) Ready() <-chan struct{} { return s.ready }

// Waiting returns "": the Control Store loads from this replica's own disk.
func (s *Store) Waiting() string { return "" }

// WriteQuorum returns how many of voters voters a write needs, a majority.
func (s *Store) WriteQuorum(voters int) int { return voters/2 + 1 }

// Halted returns the halt that stopped this replica, or nil.
func (s *Store) Halted() error {
	if h := s.haltErr(); h != nil {
		return h
	}
	return nil
}

// haltErr returns the halt, typed.
func (s *Store) haltErr() *controlstore.HaltError {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.halted
}

// haltWith stops the replica before it serves anything more: raft shuts
// down, no snapshot is taken past the entry, every call fails with
// ErrHalted, and OnHalt is told once.
func (s *Store) haltWith(h *controlstore.HaltError) {
	s.mu.Lock()
	if s.halted != nil {
		s.mu.Unlock()
		return
	}
	s.halted = h
	s.mu.Unlock()
	s.log.Error("control store halted", slog.String(catalog.KeyReason, h.Reason), slog.String(catalog.KeyError, h.Error()))
	if s.cfg.OnHalt != nil {
		s.cfg.OnHalt(h)
	}
	signal(s.haltCh)
}

// haltLoop shuts raft down once the replica halts; the FSM goroutine that
// halts cannot, as raft's shutdown waits for it, and so does drain.
func (s *Store) haltLoop() {
	select {
	case <-s.haltCh:
		s.drain()
		_ = s.r.Shutdown().Error()
	case <-s.ctx.Done():
	}
}

// check reports a halted or closed store.
func (s *Store) check() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case s.halted != nil:
		return fmt.Errorf("%w: %w", controlstore.ErrHalted, s.halted)
	case s.closed:
		return controlstore.ErrClosed
	default:
		return nil
	}
}

// View runs fn on the committed state.
func (s *Store) View(fn func(controlstore.View)) error {
	if err := s.check(); err != nil {
		return err
	}
	s.machine.View(fn)
	return nil
}

// Changed returns a channel closed once the next index applies.
func (s *Store) Changed() <-chan struct{} { return s.machine.Changed() }

// referenced reports whether committed state references d.
func (s *Store) referenced(d controlstore.Digest) bool {
	var ok bool
	s.machine.View(func(v controlstore.View) { ok = v.Referenced(d) })
	return ok
}

// authorizePeer is what the committed state says of a peer.
func (s *Store) authorizePeer(p controlstore.PeerIdentity, _ string) error {
	var err error
	s.machine.View(func(v controlstore.View) { err = v.RefusesPeer(p) })
	return err
}

// signal makes a coalescing wake-up.
func signal(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// Shutdown steps down, unless the replica did, then stops raft, 8092 and the
// background work and closes the stores. A panic, also one that Run did not hear
// of, goes on once all of them stopped.
func (s *Store) Shutdown(ctx context.Context) (err error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.mu.Unlock()
	defer func() { err = s.stop() }()
	if err := s.StepDown(ctx); err != nil {
		s.log.WarnContext(ctx, "leadership transfer at shutdown failed", slog.String(catalog.KeyError, err.Error()))
	}
	return nil
}

// stop stops what Open started and closes the stores.
func (s *Store) stop() (err error) {
	s.cancel()
	s.drain()
	err = s.r.Shutdown().Error()
	// The state machine stopped: persist what it applied, so a restart
	// applies it again before any leader contact.
	if perr := s.logs.persistApplied(s.machine.Index()); err == nil {
		err = perr
	}
	_ = s.nt.Close()
	// A panic goes on once the log is closed, which nothing uses by then.
	defer s.wg.Wait()
	defer func() {
		<-s.wg.Done()
		if cerr := s.logs.Close(); err == nil {
			err = cerr
		}
	}()
	s.net.Close()
	return err
}

// wait makes a call of raft and waits for its future or ctx. The goroutine
// reading the future ends when it resolves, and drain waits for it. Its panic goes
// on in wait, or, once ctx ended and nobody waits, in Run.
func (s *Store) wait(ctx context.Context, call func() hraft.Future) error {
	s.mu.Lock()
	if s.drained {
		s.mu.Unlock()
		return hraft.ErrRaftShutdown
	}
	s.futures.Add(1)
	s.mu.Unlock()
	done := make(chan error)
	s.wg.Go(func() {
		defer s.futures.Done()
		err := goroutine.Try(func() error { return call().Error() })
		select {
		case done <- err:
		case <-ctx.Done():
			if f, ok := errors.AsType[goroutine.Fault](err); ok {
				f.Raise()
			}
		}
	})
	select {
	case err := <-done:
		if f, ok := errors.AsType[goroutine.Fault](err); ok {
			f.Raise()
		}
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// drain refuses further raft calls and waits for the futures of the ones
// under way. It comes before raft's shutdown, at which the loop of the
// state machine ends without the committed entries still queued for it:
// nobody would then resolve their futures. A running raft resolves every
// future, at the latest when a leader without a quorum steps down after its
// lease.
func (s *Store) drain() {
	s.mu.Lock()
	s.drained = true
	s.mu.Unlock()
	s.futures.Wait()
}

// fsm adapts the Machine to raft.FSM and raft.ConfigurationStore.
type fsm struct{ s *Store }

// Compile-time checks of the contracts.
var (
	_ hraft.FSM                = (*fsm)(nil)
	_ hraft.ConfigurationStore = (*fsm)(nil)
)

// applyResponse is what an applied entry returns to its proposer.
type applyResponse struct {
	res controlstore.Result
	err error
}

// Apply applies one committed command. An entry the startup replay
// already applied is skipped by its index; after a halt nothing more
// applies, so the state never moves past the entry that halted it.
func (f *fsm) Apply(l *hraft.Log) any {
	if h := f.s.haltErr(); h != nil {
		return &applyResponse{err: h}
	}
	if l.Index <= f.s.machine.Index() {
		return &applyResponse{res: controlstore.Result{Index: l.Index}}
	}
	res, err := f.s.machine.Apply(l.Index, l.Data)
	if err != nil {
		var h *controlstore.HaltError
		if errors.As(err, &h) {
			f.s.haltWith(h)
		}
		return &applyResponse{err: err}
	}
	f.s.logs.noteApplied(l.Index)
	f.s.content.Release(res.Released)
	if res.Advanced {
		signal(f.s.truncCh)
	}
	if res.Rejected == nil {
		signal(f.s.fetchCh)
	}
	return &applyResponse{res: res}
}

// StoreConfiguration mirrors a committed configuration entry, skipping
// one the startup replay already applied, so the mirror never moves back.
func (f *fsm) StoreConfiguration(index uint64, c hraft.Configuration) {
	if index <= f.s.machine.Index() {
		return
	}
	f.s.machine.SetConfiguration(index, members(c))
	f.s.logs.noteApplied(index)
}

// Snapshot copies the state; a halted replica takes none.
func (f *fsm) Snapshot() (hraft.FSMSnapshot, error) {
	if h := f.s.haltErr(); h != nil {
		return nil, h
	}
	return &fsmSnapshot{snap: f.s.machine.Snapshot()}, nil
}

// Restore replaces the state with the leader's InstallSnapshot, then
// fetches the content it references.
func (f *fsm) Restore(rc io.ReadCloser) error {
	defer func() { _ = rc.Close() }()
	snap, err := controlstore.ReadSnapshot(rc, f.s.binary)
	if err != nil {
		var h *controlstore.HaltError
		if errors.As(err, &h) {
			f.s.haltWith(h)
		}
		return err
	}
	f.s.machine.Restore(snap)
	f.s.logs.noteApplied(snap.Index())
	signal(f.s.fetchCh)
	return nil
}

// fsmSnapshot writes one snapshot to raft's sink.
type fsmSnapshot struct{ snap *controlstore.Snapshot }

// Persist writes the snapshot.
func (f *fsmSnapshot) Persist(sink hraft.SnapshotSink) error {
	if _, err := f.snap.WriteTo(sink); err != nil {
		_ = sink.Cancel()
		return err
	}
	return sink.Close()
}

// Release has nothing to free: the snapshot shares immutable values.
func (*fsmSnapshot) Release() {}
