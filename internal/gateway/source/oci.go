// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package source

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/pipeline"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/gateway/lkg"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/signing"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// The OCI poll interval, RURALZ_OCI_POLL_INTERVAL (target values of
// docs/operations/01-deployment-topologies.md "T1 and T2"): each wait is
// drawn uniformly from half to one and a half intervals, and after a
// failed poll waits follow full-jitter backoff from one interval,
// doubling to OCIBackoffIntervals intervals.
const (
	DefaultOCIPollInterval = 60 * time.Second
	MinOCIPollInterval     = 10 * time.Second
	MaxOCIPollInterval     = time.Hour
	OCIBackoffIntervals    = 10
)

// ociStatusSource is the NodeStatus source of oci_sequence_mark_invalid.
const ociStatusSource = "oci-source"

// ErrMarkRefused reports an OCI pull refused because the sequence mark is
// invalid or names another Environment than the trust policy: nothing is
// pulled until it is repaired.
var ErrMarkRefused = errors.New("source: the OCI sequence mark refuses every pull")

// Status raises and clears degraded reasons (telemetry.Runtime).
type Status interface {
	SetDegraded(r catalog.Reason, source string, on bool)
}

// MarkReader reads the Node's OCI sequence mark: lkg.Store, which answers
// the higher of lkg/sequence.json and the mark held since an activation,
// so a pull never binds against a mark that trails the active Revision.
type MarkReader interface {
	Mark() (lkg.Mark, bool, error)
}

// Canonical re-enters canonical content (pipeline.Pipeline).
type Canonical interface {
	FromCanonical(ctx context.Context, req pipeline.CanonicalRequest) (*pipeline.Result, error)
}

// OCIConfig configures an OCI source.
type OCIConfig struct {
	// Reference is the oci:// reference of RURALZ_CONFIG: a tag polled, or
	// a digest pinned. Required.
	Reference signing.Reference
	// Repository reaches Reference's repository through the Node's
	// registry credentials and egress rules. Required.
	Repository *signing.Repository
	// Verifier checks signatures under the OCI Revision trust policy; nil
	// when its mode is off, which the caller raises
	// revision_signature_off for.
	Verifier *signing.SigstoreVerifier
	// Environment is the trust policy's Environment.
	Environment string
	// Marks reads the sequence mark; required with a Verifier.
	Marks MarkReader
	// Pipeline re-enters the pulled content; required.
	Pipeline Canonical
	// MaxContentBytes bounds the Revision's content: the pipeline's
	// MaxSourceBytes; zero means signing.MaxArtifactBytes.
	MaxContentBytes int64
	// Sink receives every Load Run makes, on Run's goroutine; it must not
	// block. Required for Run.
	Sink func(Load)
	// Status receives oci_sequence_mark_invalid; nil reports none.
	Status Status
	// Clock times polls and the load deadline; nil means clock.Real().
	Clock clock.Clock
	// Rand draws the poll jitter; nil means the math/rand/v2 runtime
	// source.
	Rand rand.Source
	// Logger receives poll failures; nil discards them.
	Logger *slog.Logger
	// Interval is RURALZ_OCI_POLL_INTERVAL; zero means
	// DefaultOCIPollInterval.
	Interval time.Duration
	// Deadline bounds re-entering the content; zero means
	// DefaultDeadline.
	Deadline time.Duration
}

// OCI is the configuration source of OCI file mode
// (docs/architecture/03-data-plane.md "Sources, Last-Known-Good and
// Drain"): it polls a tag with jitter, or fetches a pinned digest until
// it delivers it, pulls the manifest a tag names by digest, checks its
// layout and signatures and binds the signed Environment and sequence
// above the mark the Node keeps (MarkReader, signing.PullRevision), then
// re-enters the Revision's canonical content through the pipeline. A
// manifest refused for its layout, content or signature is delivered as
// a rejected Load and not pulled again until the tag moves; a registry
// that cannot answer is reported once per failure streak and retried with
// backoff. OCI implements the activation loader's Source.
type OCI struct {
	cfg      OCIConfig
	clk      clock.Clock
	log      *slog.Logger
	interval time.Duration
	deadline time.Duration
	name     string

	running  atomic.Bool
	hup      chan struct{} // cap 1: a Reload waiting for Run
	stop     chan struct{}
	stopOnce sync.Once

	pullMu sync.Mutex // one pull at a time

	mu        sync.Mutex
	delivered revision.Digest // the manifest last delivered with a Revision
	refused   revision.Digest // the manifest last refused, until the tag moves
	pending   *Load           // the boot pull AdminPort made, which Load returns
	content   []byte          // the content of the last Revision delivered
	failures  int             // consecutive failed polls
	markBad   bool            // oci_sequence_mark_invalid is raised

	randMu sync.Mutex
	rng    *rand.Rand
}

// NewOCI returns an OCI source; Run starts it.
func NewOCI(cfg OCIConfig) (*OCI, error) {
	switch {
	case cfg.Repository == nil:
		return nil, fmt.Errorf("%w: Repository is required", ErrConfig)
	case cfg.Pipeline == nil:
		return nil, fmt.Errorf("%w: Pipeline is required", ErrConfig)
	case cfg.Reference.Tag == "" && cfg.Reference.Digest.IsZero():
		return nil, fmt.Errorf("%w: the reference names no tag and no digest", ErrConfig)
	case cfg.Verifier != nil && cfg.Marks == nil:
		return nil, fmt.Errorf("%w: Marks is required with a Verifier", ErrConfig)
	case cfg.Interval < 0 || cfg.Deadline < 0:
		return nil, fmt.Errorf("%w: negative interval or deadline", ErrConfig)
	}
	o := &OCI{
		cfg: cfg, clk: cfg.Clock, log: cfg.Logger, interval: cfg.Interval, deadline: cfg.Deadline,
		name: "oci://" + cfg.Reference.String(), hup: make(chan struct{}, 1), stop: make(chan struct{}),
	}
	if o.clk == nil {
		o.clk = clock.Real()
	}
	if o.log == nil {
		o.log = slog.New(slog.DiscardHandler)
	}
	if o.interval == 0 {
		o.interval = DefaultOCIPollInterval
	}
	if o.deadline == 0 {
		o.deadline = DefaultDeadline
	}
	src := cfg.Rand
	if src == nil {
		src = runtimeSource{}
	}
	o.rng = rand.New(src) //nolint:gosec // G404: jitter of poll waits, not a secret.
	return o, nil
}

// runtimeSource is the math/rand/v2 runtime source.
type runtimeSource struct{}

// Uint64 implements rand.Source.
func (runtimeSource) Uint64() uint64 { return rand.Uint64() } //nolint:gosec // G404: jitter of poll waits, not a secret.

// Name returns the source's name: the oci:// reference.
func (o *OCI) Name() string { return o.name }

// Reload polls at once, delivering the Revision the reference names even
// when it was delivered before, as SIGHUP and a deadline retry ask.
func (o *OCI) Reload() {
	select {
	case o.hup <- struct{}{}:
	default:
	}
}

// Stop ends Run for good.
func (o *OCI) Stop() { o.stopOnce.Do(func() { close(o.stop) }) }

// stopped reports whether Stop was called.
func (o *OCI) stopped() bool {
	select {
	case <-o.stop:
		return true
	default:
		return false
	}
}

// AdminPort pulls the Revision the Node boots, keeps the Load for the boot
// to take (Load), and returns the Gateway admin.port its canonical content
// holds, whether or not it validates: the port a Node binds before its
// first activation.
func (o *OCI) AdminPort(ctx context.Context) (int, bool) {
	ld, ok := o.poll(ctx, TriggerBoot, true)
	if !ok {
		return 0, false
	}
	o.mu.Lock()
	o.pending = &ld
	content := o.content
	o.mu.Unlock()
	if ld.Result == nil || content == nil {
		return 0, false
	}
	return lkg.AdminPort(content)
}

// Load pulls the Revision the reference names once, outside Run, as a
// boot does: the Load AdminPort kept, when it did, else a new pull.
func (o *OCI) Load(ctx context.Context) Load {
	o.mu.Lock()
	p := o.pending
	o.pending = nil
	o.mu.Unlock()
	if p != nil {
		return *p
	}
	ld, _ := o.poll(ctx, TriggerBoot, true)
	return ld
}

// Run polls until ctx ends or Stop is called: a tag every interval drawn
// uniformly from half to one and a half intervals, a pinned digest only
// until a pull delivered it, and after a failed poll with full-jitter
// backoff. A Reload polls at once.
func (o *OCI) Run(ctx context.Context) error {
	if !o.running.CompareAndSwap(false, true) {
		return ErrRunning
	}
	defer o.running.Store(false)
	for {
		if o.stopped() || ctx.Err() != nil {
			return nil
		}
		var (
			t  clock.Timer
			tc <-chan time.Time
		)
		if wait, ok := o.nextWait(); ok {
			t = o.clk.NewTimer(wait)
			tc = t.C()
		}
		select {
		case <-ctx.Done():
			stopTimer(t)
			return nil
		case <-o.stop:
			stopTimer(t)
			return nil
		case <-o.hup:
			stopTimer(t)
			if ld, ok := o.poll(ctx, TriggerReload, true); ok {
				o.deliver(ld)
			}
		case <-tc:
			if ld, ok := o.poll(ctx, TriggerNone, false); ok {
				o.deliver(ld)
			}
		}
	}
}

// stopTimer stops t when it is set.
func stopTimer(t clock.Timer) {
	if t != nil {
		t.Stop()
	}
}

// nextWait returns the wait before the next poll; false when nothing is
// due: a pinned digest delivered. The first failure of a streak waits up
// to one interval, each further one up to twice the wait before, at most
// OCIBackoffIntervals intervals.
func (o *OCI) nextWait() (time.Duration, bool) {
	o.mu.Lock()
	failures, delivered := o.failures, o.delivered
	o.mu.Unlock()
	if !o.cfg.Reference.Digest.IsZero() && !delivered.IsZero() && failures == 0 {
		return 0, false
	}
	if failures > 0 {
		ceiling := time.Duration(OCIBackoffIntervals) * o.interval
		if failures < 8 && o.interval<<(failures-1) < ceiling {
			ceiling = o.interval << (failures - 1)
		}
		return time.Duration(o.jitter() * float64(ceiling)), true
	}
	return o.interval/2 + time.Duration(o.jitter()*float64(o.interval)), true
}

// jitter draws from [0, 1).
func (o *OCI) jitter() float64 {
	o.randMu.Lock()
	defer o.randMu.Unlock()
	return o.rng.Float64()
}

// deliver hands ld to the Sink.
func (o *OCI) deliver(ld Load) {
	if o.cfg.Sink != nil && !o.stopped() {
		o.cfg.Sink(ld)
	}
}

// poll pulls the Revision the reference names and returns the Load to
// deliver, false when there is none: the tag still names the manifest
// last delivered or refused (unless force), or a failure of a streak
// already reported. A failure ends a poll as an unavailable source,
// reported on the first failure of a streak and on every forced poll.
func (o *OCI) poll(ctx context.Context, trig Trigger, force bool) (Load, bool) {
	o.pullMu.Lock()
	defer o.pullMu.Unlock()
	start := o.clk.Now()
	mark, err := o.readMark()
	if err != nil {
		return o.failed(ctx, trig, start, force, err)
	}
	m, err := o.resolve(ctx)
	if err != nil {
		return o.failed(ctx, trig, start, force, err)
	}
	o.mu.Lock()
	same := !force && (m.Digest == o.delivered || m.Digest == o.refused)
	o.mu.Unlock()
	if same {
		o.succeeded()
		return Load{}, false
	}
	pulled, err := signing.PullRevision(ctx, o.cfg.Repository, m, signing.PullOptions{
		Verifier: o.cfg.Verifier, Environment: o.cfg.Environment,
		Mark:            signing.Mark{Sequence: mark.Sequence, Manifest: mark.Manifest},
		MaxContentBytes: o.cfg.MaxContentBytes,
	})
	if err != nil {
		if code, ok := errcode.CodeOf(err); ok {
			o.mu.Lock()
			o.refused = m.Digest
			o.mu.Unlock()
			o.succeeded()
			o.log.WarnContext(ctx, "OCI Revision refused; the tag is pulled again once it names another manifest",
				catalog.KeyPath, o.name, "manifest", m.Digest.Short(), catalog.KeyCode, code)
			return o.refusal(trig, start, code, err), true
		}
		return o.failed(ctx, trig, start, force, err)
	}
	verify := o.clk.Since(start)
	ld := o.enter(ctx, trig, start, pulled)
	ld.Verified, ld.Verify = true, verify
	if pulled.Binding != nil {
		ld.Mark = &lkg.Mark{Environment: pulled.Binding.Environment, Sequence: pulled.Binding.Sequence, Manifest: m.Digest}
	}
	o.mu.Lock()
	o.delivered, o.refused, o.content = m.Digest, revision.Digest{}, pulled.Content
	o.mu.Unlock()
	o.succeeded()
	return ld, true
}

// readMark reads the sequence mark, the absent mark without a Verifier: a
// mark that is invalid, or names another Environment than the trust
// policy, refuses every pull and raises oci_sequence_mark_invalid.
func (o *OCI) readMark() (lkg.Mark, error) {
	if o.cfg.Verifier == nil {
		return lkg.Mark{}, nil
	}
	m, ok, err := o.cfg.Marks.Mark()
	switch {
	case err != nil:
		o.setMarkBad(true)
		return lkg.Mark{}, fmt.Errorf("%w: %w", ErrMarkRefused, err)
	case ok && m.Environment != o.cfg.Environment:
		o.setMarkBad(true)
		return lkg.Mark{}, fmt.Errorf("%w: lkg/%s names Environment %q, the trust policy %q",
			ErrMarkRefused, lkg.SequenceFile, m.Environment, o.cfg.Environment)
	}
	o.setMarkBad(false)
	return m, nil
}

// setMarkBad raises or clears oci_sequence_mark_invalid.
func (o *OCI) setMarkBad(on bool) {
	o.mu.Lock()
	changed := o.markBad != on
	o.markBad = on
	o.mu.Unlock()
	if changed && o.cfg.Status != nil {
		o.cfg.Status.SetDegraded(catalog.ReasonOCISequenceMarkInvalid, ociStatusSource, on)
	}
}

// resolve returns the manifest the reference names: its pinned digest, or
// what its tag resolves to.
func (o *OCI) resolve(ctx context.Context) (signing.Descriptor, error) {
	if !o.cfg.Reference.Digest.IsZero() {
		return signing.Descriptor{MediaType: signing.MediaTypeImageManifest, Digest: o.cfg.Reference.Digest}, nil
	}
	return o.cfg.Repository.Resolve(ctx, o.cfg.Reference.Tag)
}

// enter re-enters pulled through the pipeline under the deadline,
// recovering a panic as a *PanicError.
func (o *OCI) enter(ctx context.Context, trig Trigger, start time.Time, pulled *signing.PulledRevision) (ld Load) {
	ld = Load{Trigger: trig, Start: start}
	lctx, cancel := context.WithCancelCause(ctx)
	timer := o.clk.AfterFunc(o.deadline, func() { cancel(ErrDeadline) })
	defer func() {
		timer.Stop()
		cancel(nil)
		ld.Spent = o.clk.Since(start)
	}()
	defer goroutine.Catch(func(f goroutine.Fault) { ld.Result, ld.Err = nil, &PanicError{Value: f.Value, Stack: f.Stack} })
	res, err := o.cfg.Pipeline.FromCanonical(lctx, pipeline.CanonicalRequest{
		Content: pulled.Content, Digest: pulled.Revision, Name: o.name, Pinned: pulled.Pinned(),
	})
	switch {
	case err == nil && res == nil:
		ld.Err = errors.New("source: the pipeline returned neither a result nor an error")
	case err == nil:
		ld.Result = res
	case errors.Is(context.Cause(lctx), ErrDeadline):
		ld.Err = fmt.Errorf("%w after %v", ErrDeadline, o.deadline)
	default:
		ld.Err = err
	}
	return ld
}

// refusal is the Load of a manifest refused with code: a stopped result
// whose one finding the activation loader rejects, counts and logs.
func (o *OCI) refusal(trig Trigger, start time.Time, code string, err error) Load {
	files := &tree.FileTable{}
	files.Add(tree.File{Path: o.name, Role: tree.RoleCanonical})
	res := &pipeline.Result{Files: files, Stopped: true, Diagnostics: diag.List{{
		Code: code, Severity: diag.SeverityError, Location: diag.Location{File: o.name}, Message: err.Error(),
	}}}
	return Load{Result: res, Trigger: trig, Start: start, Spent: o.clk.Since(start), Verified: true}
}

// failed ends a poll that could not pull: a Load of an unavailable source
// on the first failure of a streak and on a forced poll, nothing else.
func (o *OCI) failed(ctx context.Context, trig Trigger, start time.Time, force bool, err error) (Load, bool) {
	o.mu.Lock()
	o.failures++
	first := o.failures == 1
	o.mu.Unlock()
	if !first && !force {
		o.log.DebugContext(ctx, "OCI poll failed again", catalog.KeyPath, o.name, catalog.KeyError, err.Error())
		return Load{}, false
	}
	if trig == TriggerNone {
		trig = TriggerReplaced
	}
	return Load{Err: unavailable(err), Trigger: trig, Start: start, Spent: o.clk.Since(start)}, true
}

// succeeded ends a failure streak.
func (o *OCI) succeeded() {
	o.mu.Lock()
	o.failures = 0
	o.mu.Unlock()
}
