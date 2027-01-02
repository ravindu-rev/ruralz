// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

// Package postgres is the Control Store driver that keeps everything in a
// PostgreSQL database, in the schema ruralz
// (docs/architecture/04-control-plane-and-gitops.md "Backup, restore and
// postgres", ADR-0006): the log and the snapshots of controlstore.Machine, the
// content objects, the lease of the leader, and what the replicas tell each
// other. It is the only package that imports jackc/pgx (depguard).
//
// # Log and lease
//
// The leader appends entries to an ordered log, and every replica applies
// them, in order, to its own Machine. One row holds the lease: its holder, its
// term and when it expires, all by the database's clock, and where the log
// ends. An append is one transaction that checks the term and the end of the
// log on that row, which stays locked until it commits, so an entry of a
// leader that lost the lease never commits. A leader that could not renew
// stops, by its own monotonic clock, before the lease can expire.
//
// # A database that goes back
//
// Each entry carries the digest of the whole log up to it. A replica keeps how
// far it applied the log, and that digest, in its data directory, before
// anybody sees what it applied. One that finds the database behind that, or
// with another history, halts.
//
// # Letters
//
// What replicas tell each other passes through a table too, sealed under keys
// that derive from the key-encryption key, which every replica holds: nobody
// reads it there, and nobody else speaks for a replica. So port 8092 is for
// regional relays alone, which reach neither the database nor that key.
//
// # Time
//
// The lease, the polls and the waits for the database run on the real clock.
// Every other time the store keeps (entry times, the finalize soak, the audit
// retention, the status-report cadence) runs on Config.Clock, which tests
// replace.
package postgres

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/contentdir"
	"github.com/ravindu-rev/ruralz/internal/controlstore/peernet"
	"github.com/ravindu-rev/ruralz/internal/controlstore/upkeep"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/faultlog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/ulid"
)

// DefaultLease is how long the lease lasts without a renewal: 10 s (target),
// renewed every 2 s (docs/architecture/04-control-plane-and-gitops.md
// "Leadership on PostgreSQL"). It is this driver's election timeout.
const DefaultLease = 10 * time.Second

// pollInterval is how often a replica looks at the database without a
// notification (target): what a lost one costs.
const pollInterval = 2 * time.Second

// callTimeout bounds one short transaction (target), so a connection that
// went dead is given up long before the lease ends.
const callTimeout = 3 * time.Second

// Config configures one replica.
type Config struct {
	// DataDir holds the replica's own files (RURALZ_DATA_DIR): how far it
	// applied the log, and the content objects it serves.
	DataDir string
	// ServerID is this replica's server ID.
	ServerID controlstore.ServerID
	// Address is the replica's advertised address, HOST:PORT.
	Address string
	// URL returns the connection string of the database, which every new
	// connection reads again, so a changed password needs no restart.
	URL func() (string, error)
	// BinaryVersion is this binary's product version.
	BinaryVersion string
	// Clock runs the store's own times; nil is clock.Real().
	Clock clock.Clock
	// Logger receives the store's records; nil discards.
	Logger *slog.Logger
	// AuditRetention, TimedSoak, TimedFinalizeAudit and ConfigDigest are as
	// under the raft driver.
	AuditRetention     time.Duration
	TimedSoak          time.Duration
	TimedFinalizeAudit func(controlstore.FinalizeStatus) []byte
	ConfigDigest       func() string
	// JoinAudit returns the audit entry of a replica that becomes a member, or
	// one at another address, which commits with that; an error keeps the
	// replica out, and nil writes no entries. The replica that begins a
	// deployment joins nobody.
	JoinAudit func(controlstore.Member) ([]byte, error)
	// ForwardHandler serves, on the leader, the connections that followers
	// open with DialLeader; nil refuses them.
	ForwardHandler controlstore.Handler
	// MaxStreams is how many connections of DialLeader are open on this
	// replica at a time, those that it dialed and those that it serves. Past
	// that a follower dials no more, and the leader refuses the next one.
	MaxStreams int
	// StatusHandler serves, on the leader, the status requests that followers
	// send with SendStatus; nil refuses them.
	StatusHandler controlstore.StatusHandler
	// Listener is the bound 8092 listener, which only regional relays use; the
	// store closes it. Nil opens no 8092.
	Listener net.Listener
	// TLS supplies the peer certificate and the peer CA pool of 8092.
	TLS peernet.TLSSource
	// JoinHandler serves the Join class, and RelayHandlers the classes that a
	// relay may open; a connection of a class without one closes.
	JoinHandler   controlstore.Handler
	RelayHandlers map[controlstore.Class]controlstore.Handler
	// KeepChanges and ClusterOf are the options of controlstore.NewMachine of
	// these names: what the replica remembers for the relays that it feeds.
	KeepChanges int
	ClusterOf   func(bucket string, value []byte) string
	// KEK is the key-encryption key (keyEncryptionKeyFile), and PreviousKEK,
	// when set, the one that it replaces (previousKeyEncryptionKeyFile). The
	// replicas seal what they tell each other under keys that derive from them.
	KEK, PreviousKEK KEK
	// Check, when set, inspects the committed state once it is loaded and
	// again before this replica leads, and returns why the replica has to
	// halt, or nil.
	Check func(controlstore.View) *controlstore.HaltError
	// ObserveCommit, when set, is told how long each transaction took that
	// added entries to the log.
	ObserveCommit func(time.Duration)
	// Lease overrides DefaultLease when positive; the renewals keep their
	// proportion to it.
	Lease time.Duration
	// OnHalt is told once when the replica halts, so the process exports it
	// and stops before serving.
	OnHalt func(*controlstore.HaltError)

	// tables, set only by tests, stands in for the database.
	tables tables
	// waits, set only by tests, times the lease, the polls and the waits in
	// place of the real clock.
	waits clock.Clock
	// jitter, set only by tests, replaces the random part of a wait.
	jitter func(time.Duration) time.Duration
	// migrations, set only by tests, replaces the schema's migrations.
	migrations []migration
}

// Store is one replica's Control Store on PostgreSQL. Its Keeper does what no
// driver does its own way.
type Store struct {
	*upkeep.Keeper

	cfg    Config
	id     controlstore.ServerID
	binary controlstore.Version
	keys   keyring
	// process is the ID of this process, which names its mailbox, and
	// processID the same before it is text.
	process   string
	processID ulid.ULID
	clk       clock.Clock
	rclk      clock.Clock
	log       *slog.Logger
	db        tables
	machine   *controlstore.Machine
	content   *contentdir.Dir
	office    *office
	// net is this replica's side of 8092, nil without a listener.
	net *peernet.Net
	// unlock frees the data directory; locked says that no other process can
	// use it, and so the server ID.
	unlock func()
	locked bool

	// read is closed once the replica applied the log that the database held
	// when it started, and ready once it is a member too. The loop closes them.
	read   chan struct{}
	ready  chan struct{}
	ctx    context.Context
	cancel context.CancelFunc
	// releasing is the context in which a stopping replica gives up the
	// lease, and skipRelease ends it.
	releasing   context.Context
	skipRelease context.CancelFunc
	// wg is the store's goroutines, which Run watches.
	wg goroutine.Group
	// stopped is closed once the loop ended.
	stopped chan struct{}

	proposals chan *proposal
	handovers chan *handover
	// wakeCh has the loop look at the database now; fetchCh, reportCh and
	// snapshotCh wake the loops of these names.
	wakeCh     chan struct{}
	fetchCh    chan struct{}
	reportCh   chan struct{}
	snapshotCh chan struct{}
	// bulk bounds the transactions that carry content and snapshots.
	bulk chan struct{}

	// stateMu guards the state machine together with how far it got, so a
	// snapshot is taken at one position. Only the loop changes applied.
	stateMu sync.Mutex
	applied applied

	// store is the ID of the deployment, mark the marker on disk, and highest
	// the highest term the replica has seen. Only the loop uses them, and
	// Open.
	store   string
	mark    marker
	hasMark bool
	highest uint64

	// passedOn is until when this replica leaves the lease, which it gave up
	// for another one, to the others. renewals is the count of renewals at
	// which it last saw the lease, and renewalSeen when it first saw that one.
	// Only the loop uses them.
	passedOn    time.Time
	renewals    int64
	renewalSeen time.Time

	// members serializes the changes of the deployment's replicas.
	members sync.Mutex

	// newest is the index of the newest snapshot in the database, and logged
	// counts the bytes of the entries applied since the replica learned of it.
	newest atomic.Uint64
	logged atomic.Int64

	mu          sync.Mutex
	lead        *term
	leadChanged chan struct{}
	// taking says that the loop has asked for the lease and does not lead by
	// it yet. Its end closes leadChanged, whatever came of it.
	taking bool
	// seen is the lease as the loop last read it, at seenAt.
	seen   leaseRow
	seenAt time.Time
	// seenChanged is closed and replaced when another process holds the
	// lease, or none, and looked after each look at the database.
	seenChanged chan struct{}
	looked      chan struct{}
	// contact is when a leader last renewed its lease, as far as this
	// replica knows.
	contact time.Time
	halted  *controlstore.HaltError
	closed  bool
	waiting string
}

// applied is how far a replica applied the log.
type applied struct {
	position
	// term is the term that wrote the last applied entry, and termID its ID.
	term   uint64
	termID string
}

// Compile-time check of the contract.
var _ controlstore.Replica = (*Store)(nil)

// validate checks the configuration.
func (c *Config) validate() (controlstore.Version, error) {
	switch {
	case c.DataDir == "":
		return controlstore.Version{}, fmt.Errorf("%w: a data directory", controlstore.ErrInvalid)
	case c.Address == "":
		return controlstore.Version{}, fmt.Errorf("%w: an advertised address", controlstore.ErrInvalid)
	case c.URL == nil && c.tables == nil:
		return controlstore.Version{}, fmt.Errorf("%w: the connection string of the database", controlstore.ErrInvalid)
	case c.KEK == nil:
		return controlstore.Version{}, fmt.Errorf("%w: a key-encryption key", controlstore.ErrInvalid)
	case c.Lease < 0:
		return controlstore.Version{}, fmt.Errorf("%w: a negative lease", controlstore.ErrInvalid)
	case c.MaxStreams < 1:
		return controlstore.Version{}, fmt.Errorf("%w: room for no connection between the replicas", controlstore.ErrInvalid)
	case c.Listener != nil && c.TLS == nil:
		return controlstore.Version{}, fmt.Errorf("%w: peer TLS credentials for 8092", controlstore.ErrInvalid)
	}
	if err := upkeep.CheckSettings(c.AuditRetention, c.TimedSoak, c.TimedFinalizeAudit); err != nil {
		return controlstore.Version{}, err
	}
	if err := c.ServerID.Validate(); err != nil {
		return controlstore.Version{}, err
	}
	if _, _, err := net.SplitHostPort(c.Address); err != nil {
		return controlstore.Version{}, fmt.Errorf("%w: advertised address %q: %w", controlstore.ErrInvalid, c.Address, err)
	}
	return controlstore.ParseVersion(c.BinaryVersion)
}

// Open starts the replica. It returns before the Control Store is loaded: it
// waits for the database as long as that takes, and Waiting says why. What it
// finds then may halt it. Ready closes once the newest snapshot and the entries
// after it are applied and the replica is a member of the deployment, which a
// new one becomes once the leader took it in, or once it leads itself: nobody
// serves what it forwards before. An error of Open is one that no wait
// resolves: a connection string it must not use, or a data directory another
// process uses.
func Open(cfg Config) (*Store, error) {
	s, err := start(cfg)
	if err != nil && cfg.Listener != nil {
		_ = cfg.Listener.Close()
	}
	return s, err
}

// start is Open, which closes the listener of 8092 when it fails.
func start(cfg Config) (*Store, error) {
	binary, err := cfg.validate()
	if err != nil {
		return nil, err
	}
	if cfg.Clock == nil {
		cfg.Clock = clock.Real()
	}
	if cfg.waits == nil {
		cfg.waits = clock.Real()
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	if cfg.Lease == 0 {
		cfg.Lease = DefaultLease
	}
	if cfg.jitter == nil {
		cfg.jitter = randomPart
	}
	if cfg.migrations == nil {
		cfg.migrations = migrations()
	}
	s := &Store{
		cfg: cfg, id: cfg.ServerID, binary: binary, keys: keyring{cfg.KEK}, clk: cfg.Clock, rclk: cfg.waits,
		log:     cfg.Logger.With(slog.String(catalog.KeyComponent, "controlstore")),
		machine: controlstore.NewMachine(binary, controlstore.KeepChanges(cfg.KeepChanges), controlstore.ClusterOf(cfg.ClusterOf)),
		read:    make(chan struct{}), ready: make(chan struct{}),
		proposals: make(chan *proposal, queuedProposals), handovers: make(chan *handover),
		wakeCh: make(chan struct{}, 1), fetchCh: make(chan struct{}, 1), reportCh: make(chan struct{}, 1), snapshotCh: make(chan struct{}, 1),
		bulk: make(chan struct{}, bulkConnections), stopped: make(chan struct{}),
		leadChanged: make(chan struct{}), seenChanged: make(chan struct{}), looked: make(chan struct{}),
		contact: cfg.waits.Now(), renewalSeen: cfg.waits.Now(), waiting: "the database was not asked yet",
	}
	if cfg.PreviousKEK != nil {
		s.keys = append(s.keys, cfg.PreviousKEK)
	}
	s.Keeper = upkeep.New(upkeep.Config{
		Machine: s.machine, Clock: s.clk, Logger: s.log, Check: s.check, CheckLeader: s.checkLeader, Commit: s.propose,
		Admit: s.admit, StatusHandler: cfg.StatusHandler,
		AuditRetention: cfg.AuditRetention, TimedSoak: cfg.TimedSoak, TimedFinalizeAudit: cfg.TimedFinalizeAudit,
	})
	if s.unlock, s.locked, err = lockDir(cfg.DataDir); err != nil {
		return nil, err
	}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	if err := s.open(); err != nil {
		s.cancel()
		s.unlock()
		return nil, err
	}
	s.releasing, s.skipRelease = context.WithCancel(context.Background())
	s.wg.Go(s.run)
	s.wg.Go(s.office.run)
	s.wg.Go(s.fetchLoop)
	s.wg.Go(s.reportLoop)
	if cfg.Listener != nil {
		s.net = s.newNet()
		s.wg.Go(func() { s.net.Run(s.ctx) })
		s.net.Start()
	}
	return s, nil
}

// newNet returns this replica's side of 8092. Replicas speak through the
// database, so no certificate of one opens a class here.
func (s *Store) newNet() *peernet.Net {
	return peernet.New(peernet.Config{
		Listener: s.cfg.Listener, TLS: s.cfg.TLS, Clock: s.clk, PeerClock: s.rclk, Logger: s.log,
		Authorize: s.authorizePeer, Changed: s.machine.Changed,
		Handlers: peernet.Handlers{
			controlstore.RoleRelay: s.cfg.RelayHandlers,
			"":                     {controlstore.ClassJoin: s.cfg.JoinHandler},
		},
	})
}

// authorizePeer is what the committed state says of a peer. Nobody is admitted
// before it is loaded.
func (s *Store) authorizePeer(p controlstore.PeerIdentity, _ string) error {
	refused := s.check()
	if refused == nil {
		s.machine.View(func(v controlstore.View) { refused = v.RefusesPeer(p) })
	}
	return refused
}

// open reads the data directory and prepares the connections.
func (s *Store) open() error {
	var err error
	if s.mark, s.hasMark, err = readMarker(s.cfg.DataDir); err != nil {
		return err
	}
	s.highest = s.mark.Highest
	// The marker holds this ID before the process writes its first letter.
	if s.processID, err = ulid.After(s.mark.Process, s.clk.Now(), nil); err != nil {
		return fmt.Errorf("controlstore: the ID of the process: %w", err)
	}
	s.process = s.processID.String()
	seals, err := newSealer(s.keys, s.id, s.process)
	if err != nil {
		return err
	}
	s.office = newOffice(s, seals)
	if s.content, err = contentdir.Open(filepath.Join(s.cfg.DataDir, contentDir), s.referenced); err != nil {
		return err
	}
	if s.db = s.cfg.tables; s.db != nil {
		return nil
	}
	db, err := openDatabase(s.ctx, s.cfg.URL, s.cfg.migrations, s.rclk, func(f goroutine.Fault) {
		// What it panicked with may hold the connection string.
		s.log.Error("database connection panic recovered", faultlog.Attrs(f)...)
	})
	if err != nil {
		return err
	}
	s.db = db
	return nil
}

// Run watches the goroutines of the store until ctx ends: a panic of one goes on
// in Run, whose caller stops the replica. They end with Shutdown, not with ctx.
// pgx starts goroutines of its own, and a panic there ends the process, but one
// of what it calls here to open a connection is a connection that did not open.
func (s *Store) Run(ctx context.Context) { s.wg.Watch(ctx) }

// ServerID returns this replica's server ID.
func (s *Store) ServerID() controlstore.ServerID { return s.id }

// Ready is closed once the Control Store loaded and the replica is a member.
func (s *Store) Ready() <-chan struct{} { return s.ready }

// loaded reports whether Ready is closed.
func (s *Store) loaded() bool { return isClosed(s.ready) }

// isClosed reports whether ch is closed.
func isClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// enter closes ready once the replica read the log and is a member. Only the
// loop calls it.
func (s *Store) enter() {
	if s.loaded() || !isClosed(s.read) {
		return
	}
	var member bool
	s.machine.View(func(v controlstore.View) { member = v.IsMember(s.id) })
	if member {
		close(s.ready)
	}
}

// Waiting says why the replica is not ready yet, in words for an operator that
// hold no part of the connection string, or "" once it is.
func (s *Store) Waiting() string {
	if s.loaded() {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return cmp.Or(s.waiting, "no leader has taken this replica in yet")
}

// WriteQuorum returns 1: a write needs the leader and the database, and no
// other replica.
func (s *Store) WriteQuorum(int) int { return 1 }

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

// haltWith stops the replica before it serves anything more: it leads no
// longer, every call fails with ErrHalted, and OnHalt is told once.
func (s *Store) haltWith(h *controlstore.HaltError) {
	s.mu.Lock()
	if s.halted != nil {
		s.mu.Unlock()
		return
	}
	s.halted = h
	s.leadChangedLocked()
	s.mu.Unlock()
	s.endTerm()
	s.log.Error("control store halted", slog.String(catalog.KeyReason, h.Reason), slog.String(catalog.KeyError, h.Error()))
	if s.cfg.OnHalt != nil {
		s.cfg.OnHalt(h)
	}
	signal(s.wakeCh)
}

// haltOf halts the replica when err is a *controlstore.HaltError, and reports
// whether it is one.
func (s *Store) haltOf(err error) bool {
	var h *controlstore.HaltError
	if !errors.As(err, &h) {
		return false
	}
	s.haltWith(h)
	return true
}

// check reports a store that is halted, closed or not ready yet.
func (s *Store) check() error {
	s.mu.Lock()
	halted, closed := s.halted, s.closed
	s.mu.Unlock()
	switch {
	case halted != nil:
		return fmt.Errorf("%w: %w", controlstore.ErrHalted, halted)
	case closed:
		return controlstore.ErrClosed
	case !s.loaded():
		return controlstore.ErrLoading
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

// signal makes a coalescing wake-up.
func signal(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// bounded returns ctx with an end d from now, by the clock of the waits.
func (s *Store) bounded(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	return boundedBy(ctx, s.rclk, d)
}

// boundedBy returns ctx with an end d from now by clk, whose cause is
// errTookTooLong.
func boundedBy(ctx context.Context, clk clock.Clock, d time.Duration) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancelCause(ctx)
	timer := clk.AfterFunc(d, func() { cancel(errTookTooLong) })
	return ctx, func() {
		timer.Stop()
		cancel(nil)
	}
}

// errTookTooLong ends a call that took longer than its bound.
var errTookTooLong = errors.New("the database did not answer in time")

// Shutdown gives up the lease when this replica still leads, so another one
// takes it at once, then stops the background work and closes the connections.
// What is not given up by the end of ctx expires. A panic, also one that Run did
// not hear of, goes on once all of that is done.
func (s *Store) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.mu.Unlock()
	stop := context.AfterFunc(ctx, s.skipRelease)
	defer stop()
	defer s.wg.Wait()
	defer func() {
		defer s.unlock()
		<-s.wg.Done()
		s.skipRelease()
		s.db.close()
	}()
	if s.net != nil {
		defer s.net.Close()
	}
	defer s.cancel()
	s.endTerm()
	return nil
}
