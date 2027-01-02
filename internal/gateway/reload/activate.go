// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package reload

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/pipeline"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/gateway/compile"
	"github.com/ravindu-rev/ruralz/internal/gateway/lkg"
	"github.com/ravindu-rev/ruralz/internal/gateway/readiness"
	"github.com/ravindu-rev/ruralz/internal/gateway/retire"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/source"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/faultlog"
	"github.com/ravindu-rev/ruralz/internal/nodedir"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/signing"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Stages of ruralz_config_activation_duration_seconds.
const (
	stageVerify  = "verify"
	stageCompile = "compile"
	stageSwap    = "swap"
	stageTotal   = "total"
)

// candidate is one Revision the configuration pipeline accepted, on its
// way to activation.
type candidate struct {
	// res is the pipeline's run; res.Validated holds the Revision.
	res    *pipeline.Result
	origin Origin
	digest revision.Digest
	// trigger is why a source load ran.
	trigger source.Trigger
	// spent is the gate time the load and verification used, which counts
	// against the compile deadline; verify is the verification's part.
	spent, verify time.Duration
	// deadline is when the job that takes it through the gate must be ready
	// to publish it, one instant for every step: the compile deadline from
	// the job's start, less what was spent before.
	deadline time.Time
	// verified is set for canonical content, whose digest was checked; a
	// watched directory is unsigned and has no verify stage.
	verified bool
	// attempt counts the retries made after transient rejections; due is
	// when the next may run.
	attempt int
	due     time.Time
	// counted is set once its rejection counted.
	counted bool
	// seqMark is the OCI sequence mark its signature bound, held once it
	// activates and written to lkg/sequence.json before its candidate;
	// nil for a watched directory and without OCI signatures.
	seqMark *lkg.Mark
	// delivery is what the Control Stream delivered, nil for any other
	// Revision, and answered is set once its Done was called. record holds
	// the signed objects of a Revision Ruralz Control assigned, without a
	// promotion, and assignment is the content of its assignment.
	delivery   *source.Delivery
	answered   bool
	record     *lkg.Record
	assignment signed.Assignment
}

// candidateOf returns the candidate of a source load that holds a
// Revision.
func candidateOf(ld source.Load) *candidate {
	c := &candidate{
		res: ld.Result, origin: OriginSource, digest: ld.Result.Validated.Revision.Digest,
		trigger: ld.Trigger, spent: ld.Spent, verified: ld.Verified, verify: ld.Verify, seqMark: ld.Mark,
	}
	return c
}

// routes returns the Revision's Route count.
func (c *candidate) routes() int {
	if c.res == nil || c.res.Validated == nil || c.res.Validated.Bundle == nil {
		return 0
	}
	return len(c.res.Validated.Bundle.Routes())
}

// sizeClass is the size_class label of a Revision with n Routes.
func sizeClass(n int) string {
	switch {
	case n <= 1000:
		return "le1000"
	case n <= 10000:
		return "le10000"
	default:
		return "gt10000"
	}
}

// activate runs the activation of c, off the request path, in the order
// of docs/architecture/03-data-plane.md "Activation": compile (gate steps
// 7, 9 and 10), ready every Part (step 11, listeners bound), publish the
// snapshot with one atomic pointer store, switch the Node to it, commit
// the Parts, report readiness, write the candidate under lkg/ and let the
// retirer retire the previous snapshot. Everything up to the swap runs
// under what remains of the compile deadline after the load. It reports
// whether c activated; a rejection is handled here. A panic, or an error
// without an RZ code, is recovered at this boundary, logged with its
// stack, and rejects c with RZ-CFG-045; an activation Stop abandons
// before its swap ends quietly.
func (l *Loader) activate(ctx context.Context, c *candidate) (ok bool) {
	l.mark()
	if r, refused := l.markRefusal(c); refused {
		l.reject(ctx, c, r)
		return false
	}
	start := l.clk.Now()
	actx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	timer := l.clk.AfterFuncAt(c.deadline, func() { cancel(errDeadline) })
	defer timer.Stop()
	var (
		cmp       Compiled
		sws       []Switch
		published bool
	)
	defer goroutine.Catch(func(f goroutine.Fault) {
		abortAll(sws)
		if cmp != nil && !published {
			cmp.Discard()
		}
		l.reject(ctx, c, withWarnings(c, faultRejection(c.digest, f.Err(), f.Stack)))
		ok = false
	})

	// Steps 7, 9 and 10.
	l.mu.Lock()
	deferred := l.deferred
	l.mu.Unlock()
	cmp, ds, err := l.cfg.Compiler.Compile(actx, compile.Input{
		Validated: c.res.Validated, Files: c.res.Files, Previous: l.cfg.Holder.Active(),
	})
	if cmp == nil && err == nil && len(ds) == 0 {
		err = errors.New("reload: the compiler returned neither a snapshot nor a finding")
	}
	if err != nil || len(ds) > 0 {
		if cmp != nil {
			cmp.Discard()
		}
		l.failed(ctx, actx, c, ds, err)
		return false
	}
	compiled := l.clk.Now()

	// A handover successor's held switches give way to the new ones.
	if deferred {
		l.mu.Lock()
		held := l.held
		l.held = nil
		l.mu.Unlock()
		abortAll(held)
	}
	// Step 11 and the other Parts.
	for _, p := range l.cfg.Parts {
		sw, perr := p.Prepare(actx, cmp)
		if perr != nil {
			abortAll(sws)
			cmp.Discard()
			l.failed(ctx, actx, c, nil, perr)
			return false
		}
		sws = append(sws, sw)
	}
	if cause := context.Cause(actx); cause != nil {
		abortAll(sws)
		cmp.Discard()
		l.failed(ctx, actx, c, nil, cause)
		return false
	}

	// Step 4 of Activation: one atomic pointer store.
	snap, owed := cmp.Snapshot(), l.needsOf(c, cmp)
	var held []Switch
	if deferred {
		held = sws
	}
	prev, err := l.publish(c, snap, owed, held, &published)
	if err != nil {
		if snap.Binding != nil {
			snap.Binding.Release()
		}
		abortAll(sws)
		cmp.Discard()
		if !errors.Is(err, errStopped) {
			l.unpublished(ctx, c, err)
		}
		return false
	}
	cmp.Activate()

	var unbound []readiness.Issue
	if !deferred {
		unbound = commitAll(ctx, l, sws)
	}
	swapped := l.clk.Now()

	// Readiness: secrets and listeners first, then the Revision, so
	// /readyz never reads ready between two updates. A handover
	// successor's listeners stay not listening until Listen.
	l.cfg.Readiness.SetSecrets()
	if !deferred {
		l.cfg.Readiness.SetListeners(unbound...)
	}
	l.cfg.Readiness.SetRevision(c.digest)
	l.syncStatus(ctx)

	l.recordActivation(ctx, c, prev, start, compiled, swapped, cmp)
	// Step 5: the Ack, which means active, not durable.
	l.mu.Lock()
	c.answerLocked(source.Outcome{Active: true})
	l.mu.Unlock()
	// Step 6: the candidate, which file mode promotes to Last-Known-Good.
	l.writeLKG(ctx)
	return true
}

// publish makes snap, compiled from c, the active snapshot, and sets published
// as soon as it is. It returns the Revision that was active, and the error of the
// retirer or errStopped when snap is not published. owed is what a restart needs
// for the Revision, and held the switches that a handover successor commits
// later.
func (l *Loader) publish(c *candidate, snap *snapshot.Snapshot, owed needs, held []Switch, published *bool) (prev revision.Revision, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.stopped {
		return revision.Revision{}, errStopped
	}
	if l.cfg.Meter != nil && snap.Metrics != nil {
		snap.Binding = l.cfg.Meter.Bind(snap.Metrics)
	}
	if l.cfg.Control != nil {
		snap.Rollout = l.cfg.Control.Rollouts.Handle(c.assignment.RolloutID)
	}
	if _, err := l.cfg.Holder.Publish(snap); err != nil {
		return revision.Revision{}, err
	}
	*published = true
	prev = l.active
	l.active, l.origin, l.needs = c.res.Validated.Revision, c.origin, owed
	l.seqMark, l.seqWritten = c.seqMark, false
	if c.seqMark != nil {
		l.cfg.LKG.Hold(*c.seqMark)
	}
	if l.next != nil && l.next.digest == c.digest && l.next.delivery == nil {
		l.next = nil
	}
	if held != nil {
		l.held = held
	}
	l.servedLocked(c, snap.Rollout)
	l.setLKGBootLocked(c.origin == OriginLastKnownGood && !l.answered)
	l.setHeaderLimitCappedLocked(snap.Gateway.Limits.HeaderLimitCapped)
	return prev, nil
}

// failed rejects c after an activation step failed with findings ds or
// error err, unless Stop abandoned it: an error past the deadline is
// RZ-CFG-044, one with an RZ code a finding of that code, any other a
// fault (RZ-CFG-045). The rejection also holds the warnings of c's load
// (withWarnings).
func (l *Loader) failed(ctx, actx context.Context, c *candidate, ds diag.List, err error) {
	cause := context.Cause(actx)
	var r rejection
	switch {
	case errors.Is(cause, errStopped) || l.isStopped():
		return
	case len(ds) > 0:
		r = findingsRejection(c.digest, ds)
		r.passing = errors.Is(err, compile.ErrTransient)
	case errors.Is(cause, errDeadline):
		r = deadlineRejection(c.digest, l.deadline, err)
	case errors.Is(err, context.Canceled) && ctx.Err() != nil:
		// The loop is ending.
		return
	case errors.As(err, new(*source.PanicError)):
		var pe *source.PanicError
		errors.As(err, &pe)
		r = faultRejection(c.digest, pe, pe.Stack)
	default:
		if code, ok := errcode.CodeOf(err); ok && code != codeFault {
			r = findingsRejection(c.digest, diag.List{{
				Code: code, Severity: diag.SeverityError, Resource: gatewayOf(c), Message: err.Error(),
			}})
		} else {
			r = faultRejection(c.digest, err, nil)
		}
	}
	l.reject(ctx, c, withWarnings(c, r))
}

// unpublished handles a Publish the retirer refused: closed by the Drain,
// it ends activations for good; at its retirement bound, c waits again.
func (l *Loader) unpublished(ctx context.Context, c *candidate, err error) {
	switch {
	case errors.Is(err, retire.ErrClosed):
		l.mu.Lock()
		l.closed = true
		l.mu.Unlock()
	case errors.Is(err, retire.ErrBusy):
		l.mu.Lock()
		if l.next == nil && !l.stopped {
			l.next = c
		}
		l.mu.Unlock()
	default:
		l.reject(ctx, c, withWarnings(c, faultRejection(c.digest, err, nil)))
	}
}

// commitAll commits sws after the swap and returns the listeners left
// unbound: a commit failing with RZ-CFG-039. Every failure is logged.
func commitAll(ctx context.Context, l *Loader, sws []Switch) []readiness.Issue {
	var unbound []readiness.Issue
	for _, sw := range sws {
		if err := sw.Commit(ctx); err != nil {
			code, _ := errcode.CodeOf(err)
			l.log.WarnContext(ctx, "an activated Revision's part did not switch", catalog.KeyCode, code, catalog.KeyError, err.Error())
			if code == codeBind {
				unbound = append(unbound, readiness.Issue{Code: code, Detail: err.Error()})
			}
		}
	}
	return unbound
}

// abortAll aborts every switch.
func abortAll(sws []Switch) {
	for _, sw := range sws {
		sw.Abort()
	}
}

// recordActivation counts, times and logs an activation.
func (l *Loader) recordActivation(ctx context.Context, c *candidate, prev revision.Revision, start, compiled, swapped time.Time, cmp Compiled) {
	class := sizeClass(c.routes())
	l.metrics.Activated.Add(0, 1)
	record := func(stage string, d time.Duration) {
		l.metrics.ActivationDuration(stage, class).Record(0, uint64(max(d, 0)))
	}
	if c.verified {
		record(stageVerify, c.verify)
	}
	record(stageCompile, c.spent-c.verify+compiled.Sub(start))
	record(stageSwap, swapped.Sub(compiled))
	record(stageTotal, c.spent+swapped.Sub(start))
	l.metrics.RevisionInfo("active", c.digest.Short())
	if s := cmp.Snapshot(); s != nil {
		l.metrics.EngineMemory.Set(s.EngineMemoryBytes)
		l.metrics.EngineEntities.Set(int64(s.EngineEntities))
	}

	attrs := []any{
		catalog.KeyRevision, c.digest.Short(), "digest", c.digest.String(), "origin", c.origin.String(),
		"routes", c.routes(), "duration", (c.spent + swapped.Sub(start)).String(),
	}
	if id := c.assignment.RolloutID; id != "" {
		attrs = append(attrs, "rollout", id)
	}
	if !prev.Digest.IsZero() {
		attrs = append(attrs, "previous", prev.Digest.Short())
	}
	if c.trigger != source.TriggerNone {
		attrs = append(attrs, "trigger", c.trigger.String())
	}
	l.log.InfoContext(ctx, "revision activated", attrs...)
	if c.origin == OriginLastKnownGood {
		l.log.WarnContext(ctx, "serving Last-Known-Good: no source answered", catalog.KeyRevision, c.digest.Short(),
			catalog.KeyReason, catalog.ReasonLKGBoot.String())
	}
	for _, w := range cmp.Warnings() {
		wa := []any{catalog.KeyRevision, c.digest.Short(), "warning", w.Message}
		if w.Resource != nil {
			wa = append(wa, catalog.KeyResourceKind, w.Resource.Kind, catalog.KeyResourceName, w.Resource.Name)
		}
		l.log.WarnContext(ctx, "activated revision compile warning", wa...)
	}
	var warnings diag.List
	for _, d := range c.res.Diagnostics {
		if d.Severity == diag.SeverityWarning {
			warnings = append(warnings, d)
		}
	}
	if len(warnings) > 0 {
		l.log.WarnContext(ctx, "activated revision has warnings", catalog.KeyRevision, c.digest.Short(),
			"diagnostics", len(warnings), "findings", head(warnings, maxLoggedDiagnostics))
		for _, d := range warnings[min(len(warnings), maxLoggedDiagnostics):] {
			l.log.DebugContext(ctx, "activated revision warning", catalog.KeyRevision, c.digest.Short(), "finding", d)
		}
	}
	l.checkFileLimit(ctx, cmp.UpstreamConnections())
}

// setLKGBootLocked raises lkg_boot while the active Revision is
// Last-Known-Good and clears it once a source Revision activates, a source
// load renders the active Revision or, in Control mode, Ruralz Control
// answers on the Control Stream.
func (l *Loader) setLKGBootLocked(on bool) {
	if l.lkgBoot == on {
		return
	}
	l.lkgBoot = on
	if l.cfg.Status != nil {
		l.cfg.Status.SetDegraded(catalog.ReasonLKGBoot, statusSource, on)
	}
}

// setHeaderLimitCappedLocked raises header_limit_capped while the active
// Revision's limits.maxRequestHeaderBytes exceeds the 256 KiB process
// ceiling, which caps it (docs/architecture/03-data-plane.md "Listeners
// and protocols"), and clears it once a Revision within the ceiling
// activates.
func (l *Loader) setHeaderLimitCappedLocked(on bool) {
	if l.headerCapped == on {
		return
	}
	l.headerCapped = on
	if l.cfg.Status != nil {
		l.cfg.Status.SetDegraded(catalog.ReasonHeaderLimitCapped, statusSource, on)
	}
}

// syncStatus sends STATUS= after a readiness change.
func (l *Loader) syncStatus(ctx context.Context) {
	if l.cfg.Notifier == nil {
		return
	}
	if err := l.cfg.Notifier.SyncStatus(ctx); err != nil {
		l.log.DebugContext(ctx, "STATUS= not sent", catalog.KeyError, err.Error())
	}
}

// isStopped reports whether Stop ran.
func (l *Loader) isStopped() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.stopped
}

// lock returns the data-directory lock the process holds, nil otherwise.
func (l *Loader) lock() *nodedir.Lock {
	if l.cfg.Lock == nil {
		return nil
	}
	return l.cfg.Lock()
}

// lkgOwedLocked reports whether lkg/ does not name the active Revision
// yet, or the artifact cache may lack what a restart needs for it: a failed
// write to retry, or a handover successor that took the lock.
func (l *Loader) lkgOwedLocked() bool {
	if l.cfg.Control != nil {
		return l.deliveryOwedLocked()
	}
	d := l.active.Digest
	return !d.IsZero() && (l.lkgCandidate != d || l.lkgPointer != d || (l.seqMark != nil && !l.seqWritten) || !l.needs.empty())
}

// writeLKG writes what lkg/ owes the active Revision when the process
// holds the lock: its OCI sequence mark first, then the Revision as the
// candidate and, in file mode, Last-Known-Good, so the candidate never
// names a Revision above the mark on disk and a Node restarted after a
// failed mark write cannot accept a sequence the candidate's Revision
// outranks. What a restart needs beside the Revision is in the artifact cache
// before a file names it, so a restart needs no fetch (keep). A failed write
// retries after lkg.RetryDelay, a failed mark or a failed write of the
// cache leaving the candidate unwritten; the Store raises lkg_write_failed
// meanwhile. Without the lock nothing is written, and nothing is owed
// until it is held.
func (l *Loader) writeLKG(ctx context.Context) {
	lock := l.lock()
	if l.cfg.Control != nil && lock != nil {
		l.writeDelivered(ctx, lock)
		return
	}
	l.mu.Lock()
	rev, stopped, mark, markDone := l.active, l.stopped, l.seqMark, l.seqWritten
	l.mu.Unlock()
	if lock == nil || stopped || rev.Digest.IsZero() {
		return
	}
	err := l.tryWrite(func() error {
		if mark != nil && !markDone {
			if err := l.cfg.LKG.WriteMark(lock, *mark); err != nil {
				return err
			}
			l.mu.Lock()
			if l.seqMark == mark {
				l.seqWritten = true
			}
			l.mu.Unlock()
		}
		if err := l.keep(ctx); err != nil {
			return err
		}
		return l.cfg.LKG.Write(lock, rev, true)
	})
	l.wroteLKG(ctx, rev.Digest, err, func() {
		l.lkgCandidate, l.lkgPointer = rev.Digest, rev.Digest
		l.metrics.RevisionInfo("lkg", rev.Digest.Short())
	})
}

// tryWrite runs write, one write of what lkg/ owes. A panic of it is a failed
// write, which the Node does without until the next one.
func (l *Loader) tryWrite(write func() error) error {
	err := goroutine.Try(write)
	if _, ok := errors.AsType[goroutine.Fault](err); ok {
		l.cfg.LKG.WriteFailed()
	}
	return err
}

// wroteLKG records how a write of d under lkg/ ended: done runs under
// Loader.mu after one that succeeded, and a failed one is due again after
// lkg.RetryDelay. One that Stop abandoned is neither.
func (l *Loader) wroteLKG(ctx context.Context, d revision.Digest, err error, done func()) {
	now := l.clk.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	switch {
	case err == nil:
		done()
		l.lkgFailures, l.lkgDue = 0, time.Time{}
		l.log.DebugContext(ctx, "Last-Known-Good written", catalog.KeyRevision, d.Short())
	case errors.Is(err, lkg.ErrNotHolder), errors.Is(err, nodedir.ErrReleased), errors.Is(err, errStopped):
	default:
		l.lkgFailures++
		wait := lkg.RetryDelay(l.lkgFailures)
		l.lkgDue = now.Add(wait)
		l.log.WarnContext(ctx, "Last-Known-Good write failed", append([]any{
			catalog.KeyRevision, d.Short(),
			catalog.KeyError, err.Error(), catalog.KeyReason, catalog.ReasonLKGWriteFailed.String(), "retry_in", wait.String(),
		}, faultlog.Of(err)...)...)
	}
}

// initPointers reads the digests lkg/ names at start, and again once a
// handover successor took the lock.
func (l *Loader) initPointers(ctx context.Context) {
	cand, last, err := l.cfg.LKG.Pointers()
	if err != nil {
		l.log.WarnContext(ctx, "Last-Known-Good pointers unreadable", catalog.KeyError, err.Error())
	}
	var candRecord, lastRecord *lkg.Record
	if l.cfg.Control != nil {
		candRecord, lastRecord = l.cfg.LKG.Records()
	}
	l.mu.Lock()
	l.lkgCandidate, l.lkgPointer = cand, last
	l.candidateRecord, l.lkgRecord = candRecord, lastRecord
	if l.promotion == nil && lastRecord != nil && lastRecord.Promotion != nil {
		l.promoted, l.promotion = last, lastRecord.Promotion
	}
	l.mu.Unlock()
	if !last.IsZero() {
		l.metrics.RevisionInfo("lkg", last.Short())
	}
}

// markRefusal refuses, with RZ-CFG-033, a candidate whose OCI sequence
// the mark the Node holds no longer admits: a pull bound against an
// older mark while another Revision activated
// (docs/architecture/08-security-and-identity.md "Signed Revisions and
// Plugin artifacts"). The held mark rises only in activate and in plan,
// which never run at once, so the check holds until c swaps.
func (l *Loader) markRefusal(c *candidate) (rejection, bool) {
	m := c.seqMark
	if m == nil {
		return rejection{}, false
	}
	held, ok := l.cfg.LKG.Held()
	if !ok || held.Admits(m.Sequence, m.Manifest) {
		return rejection{}, false
	}
	msg := fmt.Sprintf("OCI Revision sequence %d of manifest %s is below the high-water mark %d of manifest %s the Node holds",
		m.Sequence, m.Manifest.Short(), held.Sequence, held.Manifest.Short())
	if m.Sequence == held.Sequence {
		msg = fmt.Sprintf("OCI Revision sequence %d of manifest %s equals the high-water mark the Node holds for manifest %s",
			m.Sequence, m.Manifest.Short(), held.Manifest.Short())
	}
	return findingsRejection(c.digest, diag.List{{
		Code: signing.CodeSignature, Severity: diag.SeverityError, Resource: gatewayOf(c), Message: msg,
		Hint: "re-push the Revision with ruralz bundle push to give it a new sequence",
	}}), true
}

// gatewayOf returns the Gateway resource of c's Revision, the resource an
// activation-wide finding names: a listener or the admin port.
func gatewayOf(c *candidate) *diag.ResourceID {
	if c == nil || c.res == nil || c.res.Validated == nil || c.res.Validated.Bundle == nil {
		return nil
	}
	for _, r := range c.res.Validated.Bundle.Resources() {
		if r.Kind == v1alpha1.KindGateway {
			return r.ResourceID()
		}
	}
	return nil
}
