// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package session

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/gateway/enrollment"
	"github.com/ravindu-rev/ruralz/internal/gateway/lkg"
	"github.com/ravindu-rev/ruralz/internal/gateway/reload"
	"github.com/ravindu-rev/ruralz/internal/gateway/rollout"
	"github.com/ravindu-rev/ruralz/internal/gateway/source"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// Bounds of the Node's side, every one a target
// (docs/architecture/04-control-plane-and-gitops.md "Heartbeat and
// backpressure" and "The Node's side").
const (
	// BootWait is how long a starting Node waits for the Control Stream to
	// deliver before it boots Last-Known-Good (foundation pack section 8.2,
	// Boot order).
	BootWait = 5 * time.Second
	// goodbyeWait is how long Stop waits for Ruralz Control to take the
	// draining Heartbeat, under the second a Drain gives its source.
	goodbyeWait = 800 * time.Millisecond
	// maxRetryAfter caps a Reconnect's retry_after, so no message keeps a
	// Node away for long.
	maxRetryAfter = 5 * time.Minute
	// minInterval and maxInterval bound the heartbeat interval a
	// HeartbeatReply asks for.
	minInterval = time.Second
	maxInterval = 5 * time.Minute
	// enrollTimeout bounds one Enroll call, and renewTimeout the wait for a
	// RenewResponse.
	enrollTimeout = 30 * time.Second
	renewTimeout  = 60 * time.Second
	// answers bounds the messages waiting to be sent on a stream: one Ack
	// or Nack per configuration message and revocation update in flight.
	answers = 16
	// updates bounds the revocation updates waiting to be applied; Ruralz
	// Control sends one at a time.
	updates = 4
	// maxOwed bounds the mismatched digests waiting to be reported: the
	// active and the Last-Known-Good Revision, twice over.
	maxOwed = 4
	// maxServedKeyBytes bounds the revoked keys one Heartbeat names, half
	// of what a message holds.
	maxServedKeyBytes = controlstream.MaxMessageBytes / 2
)

// statusSource is the NodeStatus source of the reason detached.
const statusSource = "control_stream"

// Errors.
var (
	// ErrConfig reports an unusable Config.
	ErrConfig = errors.New("session: invalid configuration")
	// ErrRunning reports a second Serve.
	ErrRunning = errors.New("session: the session is already served")
)

// Enroller redeems the Node's Enrollment credential and saves the identity
// it buys; *enrollment.Enroller implements it.
type Enroller interface {
	Enroll(ctx context.Context) error
}

// Loader activates what a Session delivers; *reload.Loader implements it.
type Loader interface {
	Offer(ld source.Load)
	Promote(d revision.Digest, p *lkg.PromotionRecord)
	SourceAnswered()
	State() reload.State
}

// Revocations holds the revocation entries of the Node's Cluster
// (docs/architecture/08-security-and-identity.md "Revocation"). Its
// methods are safe for concurrent use.
type Revocations interface {
	// Sequence returns the highest sequence up to which the Node holds
	// every entry, zero for none.
	Sequence() uint64
	// Apply verifies the entries and the high-water mark of a
	// RevocationUpdate with the online keys of the accepted anchor set by
	// ID, saves them and enforces them. The Node acknowledges the update
	// once Apply returns nil.
	Apply(entries []signed.Envelope, mark signed.Envelope, keys map[string]*ecdsa.PublicKey) error
	// RevokedKeysServed returns the issuer and kid of each revoked IdP key
	// that its issuer's JWKS still serves.
	RevokedKeysServed() iter.Seq2[string, string]
}

// Metrics are the counters of ruralz_node_control_stream_reconnects_total
// by result; a nil one records nothing.
type Metrics struct {
	// Reconnected counts the streams established after an earlier one
	// ended or an attempt failed.
	Reconnected emit.Counter
	// Failed counts the attempts that established none.
	Failed emit.Counter
}

// Config configures a Session.
type Config struct {
	// Addresses are where the streams are opened; required.
	Addresses *Addresses
	// Store holds the Node's identity; required.
	Store *enrollment.Store
	// Enroller enrolls the Node; required.
	Enroller Enroller
	// Ready reports whether /readyz answers 200; required.
	Ready func() bool
	// Rollouts holds the counts each Heartbeat reports; required.
	Rollouts *rollout.Tracker
	// Count receives each published Node count, a 0 included; nil drops it.
	Count func(n uint32)
	// Revocations takes the revocation updates; nil acknowledges none and
	// reports sequence 0.
	Revocations Revocations
	// Version is the Node's product version and SchemaLevels the highest
	// schema level it serves per apiVersion; required.
	Version      string
	SchemaLevels map[string]uint32
	// MaxContent is the most bytes of content a Revision holds: the Node's
	// source size limit. Required.
	MaxContent int64
	// Status raises and clears the reason detached; nil reports nothing.
	Status emit.NodeStatus
	// Metrics count the redials.
	Metrics Metrics
	// Clock times everything; nil means clock.Real().
	Clock clock.Clock
	// Rand returns a number in [0, 1) for the redial jitter; nil uses
	// math/rand/v2.
	Rand func() float64
	// Logger receives the Session's records; nil discards them.
	Logger *slog.Logger
	// BootWait overrides BootWait when positive.
	BootWait time.Duration
}

// check reports a Config that misses a part.
func (c *Config) check() error {
	missing := ""
	switch {
	case c.Addresses == nil:
		missing = "Addresses"
	case c.Store == nil:
		missing = "Store"
	case c.Enroller == nil:
		missing = "Enroller"
	case c.Ready == nil:
		missing = "Ready"
	case c.Rollouts == nil:
		missing = "Rollouts"
	case c.Version == "":
		missing = "Version"
	case len(c.SchemaLevels) == 0:
		missing = "SchemaLevels"
	case c.MaxContent <= 0:
		missing = "MaxContent"
	}
	if missing != "" {
		return fmt.Errorf("%w: %s is required", ErrConfig, missing)
	}
	return nil
}

// Session is the configuration source of a Control-mode Node
// (reload.Source). Its methods are safe for concurrent use.
type Session struct {
	cfg    Config
	clk    clock.Clock
	log    *slog.Logger
	loader Loader

	started, stopped, ended chan struct{}
	startOnce, stopOnce     sync.Once
	// redial cuts the wait before the next dial short, and enrollNow the
	// wait before the next Enrollment; work wakes the delivery worker. Each
	// has room for one. redial and enrollNow are written under mu beside
	// the state that makes them due, and emptied by whoever reads it, so a
	// wake-up never outlives its reason.
	redial, enrollNow, work chan struct{}
	revoked                 chan *revocation

	mu sync.Mutex
	// cancel ends everything Serve runs, and serving is its goroutines; both
	// are nil before Serve.
	cancel  context.CancelFunc
	serving *goroutine.Group
	// stream is the open stream, nil between two.
	stream *stream
	// attached is set while a stream is established; since is when the Node
	// was last attached, or began to dial, zero while attached.
	attached bool
	since    time.Time
	// waiting is set during the boot wait, which a first delivery or
	// bootTimer ends and whose end waited reports: detached is no degraded
	// state yet.
	waiting   bool
	waited    chan struct{}
	bootTimer clock.Timer
	// retrying is set once a stream ended or an attempt failed.
	retrying bool
	// want is why the Node enrolls, wantNone when it need not.
	want want
	// bootOver is set once the loader's boot stopped waiting for a load;
	// until then the first delivery waits in first.
	bootOver bool
	first    *source.Load
	// trust and config are the messages waiting for the worker, the latest
	// of each.
	trust, config *message
	// lastNonce is the nonce of the last configuration message received.
	lastNonce []byte
	// failed is the last Revision this Node rejected with a code that is
	// transient until it reproduces.
	failed failure
	// owed holds the digests whose re-hash mismatched, until a Nack reports
	// them.
	owed []revision.Digest
}

// Compile-time checks of the contracts.
var (
	_ reload.Source = (*Session)(nil)
	_ Dialer        = (*controlstream.Client)(nil)
	_ Enroller      = (*enrollment.Enroller)(nil)
	_ Loader        = (*reload.Loader)(nil)
)

// New returns a Session; Attach and Serve start it.
func New(cfg Config) (*Session, error) {
	if err := cfg.check(); err != nil {
		return nil, err
	}
	s := &Session{
		cfg: cfg, clk: cfg.Clock, log: cfg.Logger,
		started: make(chan struct{}), stopped: make(chan struct{}), ended: make(chan struct{}),
		redial: make(chan struct{}, 1), enrollNow: make(chan struct{}, 1), work: make(chan struct{}, 1),
		revoked: make(chan *revocation, updates),
		waited:  make(chan struct{}),
	}
	if s.clk == nil {
		s.clk = clock.Real()
	}
	if s.log == nil {
		s.log = slog.New(slog.DiscardHandler)
	}
	if s.cfg.BootWait <= 0 {
		s.cfg.BootWait = BootWait
	}
	return s, nil
}

// Attach sets the loader the Session delivers to, which needs the Session
// as its Source. Call it before Serve.
func (s *Session) Attach(l Loader) { s.loader = l }

// Serve runs the Session's goroutines until ctx ends or Stop, once Start
// let it dial. A second Serve returns ErrRunning. A panic of a goroutine ends
// the others and goes on in Serve: the Session is no source any more.
func (s *Session) Serve(ctx context.Context) error {
	if s.loader == nil {
		return fmt.Errorf("%w: no loader is attached", ErrConfig)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	serving, ctx := goroutine.NewGroup(ctx)
	if !s.begin(serving, cancel) {
		return ErrRunning
	}
	defer close(s.ended)
	defer s.endWait()
	// Stop leaves an Enrollment on its way until the goodbye wait passed:
	// its one-time token may be spent already.
	defer serving.Wait()
	select {
	case <-s.started:
	case <-s.stopped:
		return nil
	case <-ctx.Done():
		return nil
	}
	serving.Go(func() { s.deliveries(ctx) })
	serving.Go(func() { s.revocations(ctx) })
	serving.Go(func() { s.enrollments(ctx) })
	s.dial(ctx)
	return nil
}

// begin notes what Serve runs, and reports false when it ran before.
func (s *Session) begin(serving *goroutine.Group, cancel context.CancelFunc) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cancel != nil {
		return false
	}
	s.serving, s.cancel = serving, cancel
	return true
}

// Start lets the Session dial, and starts the boot wait: the process holds
// the data directory lock. Later calls do nothing.
func (s *Session) Start() {
	s.startOnce.Do(func() {
		s.startWait()
		close(s.started)
	})
}

// startWait starts the boot wait.
func (s *Session) startWait() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.since, s.bootTimer = s.clk.Now(), s.clk.AfterFunc(s.cfg.BootWait, s.endBoot)
	s.waiting = true
}

// endBoot ends the boot wait of a Node no delivery came for. It is the callback
// of bootTimer, whose panic ends Serve as one of its goroutines does.
func (s *Session) endBoot() {
	defer goroutine.Catch(s.fault)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.endBootLocked()
}

// fault makes f a fault of what Serve runs.
func (s *Session) fault(f goroutine.Fault) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.serving != nil {
		s.serving.Fail(f)
	}
}

// endBootLocked ends the boot wait, if it runs: a Node without a stream is
// detached from now on. The caller holds mu.
func (s *Session) endBootLocked() {
	if s.endWaitLocked() && !s.attached && !s.stopping() {
		s.degradedLocked(true)
	}
}

// endWait ends the boot wait of a Session that is no longer served.
func (s *Session) endWait() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.endWaitLocked()
}

// endWaitLocked ends the boot wait, and reports whether it ran.
func (s *Session) endWaitLocked() bool {
	if !s.waiting {
		return false
	}
	s.waiting = false
	s.bootTimer.Stop()
	close(s.waited)
	return true
}

// degradedLocked raises or clears the reason detached; the caller holds mu,
// so the reason never lags behind the state.
func (s *Session) degradedLocked(on bool) {
	if s.cfg.Status != nil {
		s.cfg.Status.SetDegraded(catalog.ReasonDetached, statusSource, on)
	}
}

// stopping reports whether Stop was called.
func (s *Session) stopping() bool { return closed(s.stopped) }

// closed reports whether ch is closed.
func closed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// notify wakes the reader of a channel with room for one.
func notify(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// drain takes back a wake-up nobody read.
func drain(ch chan struct{}) {
	select {
	case <-ch:
	default:
	}
}

// Run hands the loader every delivery from now on, until ctx ends or Stop.
// The loader calls it once its boot attempt ended, and in a successor once
// that took the lock, which then starts to dial.
func (s *Session) Run(ctx context.Context) error {
	if !closed(s.started) {
		if err := s.cfg.Store.Load(); err != nil {
			s.log.ErrorContext(ctx, "the Node identity could not be read again after the handover", catalog.KeyError, err.Error())
		}
		s.Start()
	}
	if ld := s.takeFirst(); ld != nil {
		s.loader.Offer(*ld)
	}
	select {
	case <-ctx.Done():
	case <-s.stopped:
	}
	return nil
}

// takeFirst ends the loader's boot and returns the delivery that waits for
// it, if any.
func (s *Session) takeFirst() *source.Load {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.bootOver = true
	ld := s.first
	s.first = nil
	return ld
}

// Load returns the first verified delivery, which it waits for until the
// boot wait ends, and source.ErrUnavailable without one: the Node then
// boots Last-Known-Good.
func (s *Session) Load(ctx context.Context) source.Load {
	start := s.clk.Now()
	err := s.awaitFirst(ctx)
	if ld := s.takeFirst(); ld != nil {
		return *ld
	}
	if err == nil {
		err = errors.New("the Control Stream delivered no Revision within the boot wait")
	}
	return source.Load{
		Trigger: source.TriggerBoot, Start: start, Spent: s.clk.Since(start),
		Err: fmt.Errorf("%w: %w", source.ErrUnavailable, err),
	}
}

// awaitFirst waits for the first delivery or the end of the boot wait.
func (s *Session) awaitFirst(ctx context.Context) error {
	if !closed(s.started) {
		return errors.New("the process does not hold the data directory lock")
	}
	select {
	case <-s.waited:
	case <-s.stopped:
		return errors.New("the Node drains")
	case <-ctx.Done():
		return ctx.Err()
	}
	return nil
}

// AdminPort returns the spec.adminPort of the first delivery, which it
// waits for as Load does, false without one. The delivery stays for Load.
func (s *Session) AdminPort(ctx context.Context) (int, bool) {
	if err := s.awaitFirst(ctx); err != nil {
		return 0, false
	}
	s.mu.Lock()
	ld := s.first
	s.mu.Unlock()
	if ld == nil {
		return 0, false
	}
	return lkg.AdminPort(ld.Delivery.Content)
}

// offer hands a verified delivery to the loader, or keeps it for the boot
// that waits for one. The first ends the boot wait.
func (s *Session) offer(ld source.Load) {
	if !s.keep(&ld) {
		s.loader.Offer(ld)
	}
}

// keep ends the boot wait and keeps ld for the boot, or reports that no boot
// waits for a load any more.
func (s *Session) keep(ld *source.Load) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	boots := !s.bootOver
	if boots {
		s.first = ld
	}
	s.endBootLocked()
	return boots
}

// Reload dials the first address at once when the Node is detached, and
// offers its Enrollment credential again when it has to enroll: a SIGHUP says
// that what kept it away is fixed. A Node with a stream at the second address
// asks the first at once whether it serves again.
func (s *Session) Reload() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cfg.Addresses.repaired()
	if !s.attached {
		notify(s.redial)
	}
	if s.stream != nil {
		notify(s.stream.ask)
	}
	notify(s.enrollNow)
}

// Stop ends the stream and the Session for good: a Drain begins, or the
// process hands over. The stream's last message is a Heartbeat that says
// the Node drains. It returns within a second, once every goroutine of
// Serve ended.
func (s *Session) Stop() {
	s.stopOnce.Do(func() { close(s.stopped) })
	s.mu.Lock()
	cancel := s.cancel
	s.mu.Unlock()
	if cancel == nil {
		return
	}
	t := s.clk.NewTimer(goodbyeWait)
	defer t.Stop()
	select {
	case <-s.ended:
		return
	case <-t.C():
	}
	cancel()
	<-s.ended
}

// Mismatch reports that the canonical form of Revision d no longer hashes
// to it (reload.Control.Mismatch): a Nack without a nonce, on this stream
// or the next.
func (s *Session) Mismatch(d revision.Digest) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.owed) == maxOwed || slices.Contains(s.owed, d) {
		return
	}
	s.owed = append(s.owed, d)
	if s.stream != nil {
		notify(s.stream.owed)
	}
}

// DetachedSeconds returns how long the Node has been without the Control
// Stream, zero while it is attached (ruralz_node_detached_seconds).
func (s *Session) DetachedSeconds() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.since.IsZero() {
		return 0
	}
	return int64(s.clk.Since(s.since) / time.Second)
}
