// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package reload

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/ravindu-rev/ruralz/internal/adminapi"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/gateway/compile"
	"github.com/ravindu-rev/ruralz/internal/gateway/readiness"
	"github.com/ravindu-rev/ruralz/internal/gateway/source"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// rejection is why a load did not activate: the findings of the step that
// failed, in the order of sortFindings, and for a fault the error and stack to
// log.
type rejection struct {
	// digest is the rejected Revision's, zero when the load failed before
	// one.
	digest revision.Digest
	diags  diag.List
	err    error
	stack  []byte
	// reloadAt is when the source is loaded again after a load past the
	// compile deadline, zero after any other.
	reloadAt time.Time
	// passing marks findings the Revision does not reproduce for a reason
	// their codes alone do not tell, such as a Plugin or policy artifact
	// whose registry did not answer (compile.ErrTransient) or a pinned file
	// the relay did not answer for (pipeline.Result.Unanswered).
	passing bool
}

// code returns the code of the first error, the rejection's code.
func (r rejection) code() string {
	if c := r.diags.FirstErrorCode(); c != "" {
		return c
	}
	return codeFault
}

// message returns the message of the first error, whose code is code.
func (r rejection) message() string {
	d, _ := r.diags.FirstError()
	return d.Message
}

// transient reports a rejection whose every error is transient in the
// validation gate (docs/operations/02-zero-downtime-upgrades-and-hot-reload.md
// "Validation gate", last column): a secretRef that does not resolve
// (RZ-CFG-026) or a State Store URL this Node refuses (RZ-CFG-042),
// values only this Node resolves; a port that cannot be bound
// (RZ-CFG-039); the compile deadline (RZ-CFG-044); and what the compile
// found to depend on the moment (passing), such as Plugin and policy
// artifacts and pinned images whose registry did not answer, and pinned
// files the relay did not answer for (RZ-CFG-028, RZ-CFG-054, RZ-CFG-063),
// while a digest mismatch or a signature that does not pass stays refused.
// In file
// mode such a load is retried until it activates or the source changes; in
// Control mode the Nack names its class and Ruralz Control retries.
func (r rejection) transient() bool {
	if r.passing {
		return true
	}
	errs := 0
	for _, d := range r.diags {
		if d.Severity == diag.SeverityWarning {
			continue
		}
		errs++
		switch d.Code {
		case codeSecret, codeStoreURL, codeBind, codeDeadline:
		default:
			return false
		}
	}
	return errs > 0
}

// sortFindings sorts the findings of a rejection as diagnostics, those of a
// signature that does not pass first. The first error gives the rejection its
// code, and Ruralz Control audits a failed signature by the code of the Nack.
func sortFindings(ds diag.List) {
	ds.Sort()
	slices.SortStableFunc(ds, func(a, b diag.Diagnostic) int {
		switch {
		case a.SignatureFailed == b.SignatureFailed:
			return 0
		case a.SignatureFailed:
			return -1
		}
		return 1
	})
}

// findingsRejection rejects digest with ds, sorted.
func findingsRejection(digest revision.Digest, ds diag.List) rejection {
	ds = append(diag.List(nil), ds...)
	sortFindings(ds)
	return rejection{digest: digest, diags: ds}
}

// withWarnings adds to r, the rejection of a step after the digest, the
// warnings the configuration pipeline reported for c's load, sorted with
// the step's findings, so the record of a rejected load holds every
// diagnostic of the load (docs/architecture/03-data-plane.md
// "Activation"). Their code is never the rejection's, and they make no
// rejection transient.
func withWarnings(c *candidate, r rejection) rejection {
	if c == nil || c.res == nil {
		return r
	}
	var ds diag.List
	for _, d := range c.res.Diagnostics {
		if d.Severity == diag.SeverityWarning {
			ds = append(ds, d)
		}
	}
	if len(ds) == 0 {
		return r
	}
	ds = append(ds, r.diags...)
	sortFindings(ds)
	r.diags = ds
	return r
}

// deadlineRejection is the transient RZ-CFG-044 of a Revision not ready
// to publish at the compile deadline, which the load or the activation met
// with err. It names no resource; its message names the Policies whose Filters
// the compile was still building, such as those whose Plugins take long to
// start.
func deadlineRejection(digest revision.Digest, deadline time.Duration, err error) rejection {
	building := ""
	var b *compile.BuildingError
	if errors.As(err, &b) {
		building = ": it was still building the Filters of " + b.Policies
	}
	return rejection{digest: digest, diags: diag.List{{
		Code: codeDeadline, Severity: diag.SeverityError,
		Message: fmt.Sprintf("the Revision was not ready to publish within the compile deadline of %v%s; the active Revision keeps serving", deadline, building),
	}}}
}

// faultRejection is the RZ-CFG-045 of a panic, or an error without an RZ
// code, while the Node validated, compiled or activated a Revision; it
// names no resource, and the fault is logged with its stack.
func faultRejection(digest revision.Digest, err error, stack []byte) rejection {
	return rejection{digest: digest, err: err, stack: stack, diags: diag.List{{
		Code: codeFault, Severity: diag.SeverityError,
		Message: "an internal fault while validating, compiling or activating the Revision; the active Revision keeps serving",
	}}}
}

// reject handles a rejected load: it records lastRejected, counts the
// load once in ruralz_config_activations_total with the code of its first
// error and writes one warn record with the number of diagnostics and up
// to ten of them, the rest at debug one per record, each finding in its
// one-line JSON form (diag.Diagnostic.MarshalJSON), so the records carry
// every diagnostic losslessly; it logs a fault with its stack. A
// source load whose every failure is transient is retried with
// full-jitter backoff, unless a newer load replaced it, and a delivery of
// the Control Stream is answered instead, since Ruralz Control retries it;
// while no Revision is active, the reasons of /readyz name the unresolved
// secretRef values and unbound listeners of such a boot load, and nothing
// for one that is not retried. c is nil for a load that failed before it
// had a Revision.
func (l *Loader) reject(ctx context.Context, c *candidate, r rejection) {
	now := l.clk.Now()
	code := r.code()
	transient := r.transient()
	first, noActive, retryIn := l.recordRejection(c, r, transient, now)
	delivered := c != nil && c.delivery != nil

	attrs := []any{catalog.KeyCode, code, "diagnostics", len(r.diags)}
	if !r.digest.IsZero() {
		attrs = append(attrs, catalog.KeyRevision, r.digest.Short(), "digest", r.digest.String())
	}
	if c != nil {
		attrs = append(attrs, "origin", c.origin.String())
		if c.attempt > 0 && !first {
			attrs = append(attrs, "attempt", c.attempt)
		}
	}
	if retryIn > 0 {
		attrs = append(attrs, "retry_in", retryIn.String())
	}
	if r.err != nil {
		attrs = append(attrs, catalog.KeyError, r.err.Error())
	}
	if r.stack != nil {
		l.log.ErrorContext(ctx, "fault while activating a revision", catalog.KeyCode, code, catalog.KeyError, errText(r.err),
			catalog.KeyStack, string(r.stack))
	} else if r.err != nil && code == codeFault {
		l.log.ErrorContext(ctx, "fault while activating a revision", catalog.KeyCode, code, catalog.KeyError, r.err.Error())
	}
	if first {
		l.metrics.Rejected.Inc(0, code)
		l.log.WarnContext(ctx, "revision rejected", append(attrs, "findings", head(r.diags, maxLoggedDiagnostics))...)
		for _, d := range r.diags[min(len(r.diags), maxLoggedDiagnostics):] {
			l.log.DebugContext(ctx, "revision rejected: finding", catalog.KeyCode, d.Code, "finding", d)
		}
	} else {
		l.log.InfoContext(ctx, "revision retry rejected", append(attrs, "findings", head(r.diags, maxLoggedDiagnostics))...)
	}

	if noActive && (c == nil || c.origin == OriginSource) {
		var secrets, listeners []readiness.Issue
		if transient && (retryIn > 0 || delivered) {
			secrets, listeners = bootIssues(r.diags)
		}
		l.mu.Lock()
		l.bootIssues = true
		l.mu.Unlock()
		l.cfg.Readiness.SetSecrets(secrets...)
		l.cfg.Readiness.SetListeners(listeners...)
		l.syncStatus(ctx)
	}
}

// recordRejection makes r, the rejection of c at now, lastRejected and answers
// a delivery. A transient one of the source is tried again retryIn later. first
// reports whether it is the first rejection of the load, and noActive whether no
// Revision is active.
func (l *Loader) recordRejection(c *candidate, r rejection, transient bool, now time.Time) (first, noActive bool, retryIn time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	first = c == nil || !c.counted
	if c != nil {
		c.counted = true
	}
	c.answerLocked(outcomeOf(r))
	if transient && c != nil && c.origin == OriginSource && c.delivery == nil && l.next == nil && !l.stopped {
		c.attempt++
		retryIn = l.backoffLocked(c.attempt)
		c.due = now.Add(retryIn)
		l.next = c
	}
	l.lastRejected = l.rejectedLocked(r, now)
	return first, l.active.Digest.IsZero(), retryIn
}

// rejectedLocked returns lastRejected for r, rejected at now. The Node tries
// the load again when its Revision waits as the next one, for its retry or
// since the source rendered it once more meanwhile, and when it loads the
// source again after the compile deadline.
func (l *Loader) rejectedLocked(r rejection, now time.Time) *adminapi.Rejection {
	rej := &adminapi.Rejection{Code: r.code(), Message: r.message(), At: stamp(now)}
	if !r.digest.IsZero() {
		d := r.digest.String()
		rej.Digest = &d
	}
	retryAt := r.reloadAt
	if n := l.next; n != nil && n.digest == r.digest {
		retryAt = now.Add(max(0, n.due.Sub(now)))
	}
	if !retryAt.IsZero() {
		at := stamp(retryAt)
		rej.RetryAt = &at
	}
	return rej
}

// bootIssues returns the readiness issues of a retried boot load, the
// reasons docs/architecture/03-data-plane.md "Admin endpoints" defines
// for /readyz: each unresolved secretRef (secrets_unresolved, RZ-CFG-026)
// and each unbound listener (listeners_unbound, RZ-CFG-039). A State
// Store URL this Node refuses (RZ-CFG-042) is retried but names no
// reason. Their details are the findings' messages, which never hold a
// secret value.
func bootIssues(ds diag.List) (secrets, listeners []readiness.Issue) {
	for _, d := range ds {
		switch d.Code {
		case codeSecret:
			secrets = append(secrets, readiness.Issue{Code: d.Code, Detail: d.Message})
		case codeBind:
			listeners = append(listeners, readiness.Issue{Code: d.Code, Detail: d.Message})
		}
	}
	return secrets, listeners
}

// head returns a copy of the first n diagnostics, which a log record
// writes in their JSON form; the copy keeps the queued record's value
// from sharing ds.
func head(ds diag.List, n int) diag.List {
	return slices.Clone(ds[:min(len(ds), n)])
}

// errText returns err's text, "" for nil.
func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// Offer takes one load of the source: the Sink of the source Watcher. A
// source that cannot be read is logged and changes nothing. A load that
// failed is rejected; one past the compile deadline is loaded again after
// a full-jitter backoff. Any other Revision becomes the latest pending
// Revision, replacing any earlier one and its retries; plan compares it
// with the active Revision once no activation runs, so a load that
// renders the Revision active before an activation in flight still
// replaces it (rendersActiveLocked). Offers after Stop are ignored. A
// delivery's Done always hears what became of it.
func (l *Loader) Offer(ld source.Load) {
	ctx := context.Background()
	if ld.Delivery != nil {
		l.deliver(ld)
		return
	}
	if l.isStopped() {
		return
	}
	switch {
	case ld.Unavailable():
		l.log.WarnContext(ctx, "configuration source cannot be read; the active Revision keeps serving",
			catalog.KeyError, errText(ld.Err), "trigger", ld.Trigger.String())
		return
	case ld.Err != nil:
		l.loadFailed(ctx, ld)
		return
	}
	l.mu.Lock()
	l.reloadDue, l.reloadAttempt = time.Time{}, 0
	l.mu.Unlock()
	res := ld.Result
	if res.HasErrors() || res.Validated == nil {
		r := findingsRejection(revision.Digest{}, res.Diagnostics)
		if !res.HasErrors() {
			r = faultRejection(revision.Digest{}, errors.New("reload: the pipeline returned no Revision and no error"), nil)
		}
		l.reject(ctx, nil, r)
		return
	}
	c := candidateOf(ld)
	l.mu.Lock()
	l.pendLocked(c)
	l.mu.Unlock()
	l.wake()
}

// rendersActiveLocked takes a pending source Revision equal to the active
// one: it activates nothing and counts nothing, ends lkg_boot and logs at
// debug. A signed OCI sequence above the mark the Node holds becomes the
// active Revision's mark, held and owed to lkg/sequence.json, so a
// re-push of the active Revision refuses the sequences below it too. A
// delivery renews the signed objects beside the active Revision and is
// answered as active (renewLocked).
func (l *Loader) rendersActiveLocked(ctx context.Context, c *candidate) {
	if c.origin != OriginSource {
		return
	}
	l.setLKGBootLocked(false)
	if c.delivery != nil {
		l.renewLocked(c)
	}
	if m := c.seqMark; m != nil {
		if held, ok := l.cfg.LKG.Held(); !ok || m.Sequence > held.Sequence {
			l.cfg.LKG.Hold(*m)
			l.seqMark, l.seqWritten = m, false
		}
	}
	l.log.DebugContext(ctx, "configuration source renders the active revision", catalog.KeyRevision, c.digest.Short(),
		"trigger", c.trigger.String())
}

// reloadLater has the source loaded again after a full-jitter backoff, and
// returns when.
func (l *Loader) reloadLater() time.Time {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.reloadAttempt++
	l.reloadDue = l.clk.Now().Add(l.backoffLocked(l.reloadAttempt))
	return l.reloadDue
}

// loadFailed rejects a load that has no result: one past the compile
// deadline (RZ-CFG-044), retried by loading the source again after a
// full-jitter backoff, or a fault (RZ-CFG-045).
func (l *Loader) loadFailed(ctx context.Context, ld source.Load) {
	var pe *source.PanicError
	switch {
	case errors.Is(ld.Err, source.ErrDeadline):
		r := deadlineRejection(revision.Digest{}, l.deadline, ld.Err)
		r.reloadAt = l.reloadLater()
		l.reject(ctx, nil, r)
		l.wake()
	case errors.As(ld.Err, &pe):
		l.reject(ctx, nil, faultRejection(revision.Digest{}, pe, pe.Stack))
	default:
		l.reject(ctx, nil, faultRejection(revision.Digest{}, ld.Err, nil))
	}
}
