// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package reload

import (
	"context"
	"fmt"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/pipeline"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/gateway/lkg"
	"github.com/ravindu-rev/ruralz/internal/gateway/rollout"
	"github.com/ravindu-rev/ruralz/internal/gateway/source"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/faultlog"
	"github.com/ravindu-rev/ruralz/internal/nodedir"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// RehashInterval is how often a Control-mode Node re-hashes its active and
// Last-Known-Good canonical forms (target of
// docs/architecture/04-control-plane-and-gitops.md "Drift detection").
const RehashInterval = time.Hour

// codeDigest is a canonical form that does not hash to its digest.
const codeDigest = "RZ-CFG-027"

// maxDetailFindings is how many findings a rejected delivery's detail
// holds; the Node's own records carry every one.
const maxDetailFindings = 50

// Control is what the activation of a Control-mode Node needs beside its
// source, which then delivers Revisions Ruralz Control assigned
// (source.Delivery).
type Control struct {
	// Verify checks the signed objects lkg/ keeps beside a Revision before
	// the Node boots it, its promotion too when promoted, and returns the
	// assignment that delivered it (enrollment.Store.VerifyStored). A
	// refusal carries its RZ code. Required.
	Verify func(d revision.Digest, rec *lkg.Record, promoted bool) (signed.Assignment, error)
	// Rollouts counts what each published snapshot answers by rolloutId.
	// Required.
	Rollouts *rollout.Tracker
	// Mismatch receives the digest of an active or Last-Known-Good form
	// that no longer hashes to it; it must not block. Required.
	Mismatch func(d revision.Digest)
	// Interval is how often the re-hash runs; zero means RehashInterval.
	Interval time.Duration
}

// check reports a Control that misses a part.
func (c *Control) check() error {
	missing := ""
	switch {
	case c == nil:
		return nil
	case c.Verify == nil:
		missing = "Control.Verify"
	case c.Rollouts == nil:
		missing = "Control.Rollouts"
	case c.Mismatch == nil:
		missing = "Control.Mismatch"
	case c.Interval < 0:
		return fmt.Errorf("%w: negative Control.Interval", ErrConfig)
	}
	if missing != "" {
		return fmt.Errorf("%w: %s is required", ErrConfig, missing)
	}
	return nil
}

// controlState is a Control-mode Node's part of the Loader's state,
// guarded by Loader.mu: the signed objects behind the active Revision, the
// newest promotion and what lkg/ holds of both.
type controlState struct {
	// record holds the signed objects that delivered the active Revision,
	// without a promotion, and assignment is the content of its
	// assignment; handle counts its snapshot's requests.
	record     *lkg.Record
	assignment signed.Assignment
	handle     *rollout.Handle
	// promoted is the digest the newest accepted promotion names.
	promoted  revision.Digest
	promotion *lkg.PromotionRecord
	// candidateRecord and lkgRecord are the Records candidate.json and
	// lkg.json hold, as this process read or wrote them.
	candidateRecord, lkgRecord *lkg.Record
	// damaged is set while a file of lkg/ that names the active Revision
	// holds other bytes, and corrupt while the active canonical form in
	// memory does, which the Node never writes.
	damaged, corrupt bool
	// answered is set once Ruralz Control answered on the Control Stream.
	answered bool
	// rehashDue is when the re-hash runs next, zero in file mode.
	rehashDue time.Time
}

// State is what a Control-mode Node reports of its Revisions in Hello and
// Heartbeat, and the base a Delta patches. Its contents are shared and
// read-only.
type State struct {
	// Active is the active Revision, zero before the first activation,
	// Record the signed objects that delivered it and Assignment the
	// content of its assignment.
	Active     revision.Revision
	Record     *lkg.Record
	Assignment signed.Assignment
	// LastKnownGood is the digest lkg.json names, zero without one, and
	// LastKnownGoodRecord its signed objects.
	LastKnownGood       revision.Digest
	LastKnownGoodRecord *lkg.Record
}

// State returns the Node's Revisions.
func (l *Loader) State() State {
	l.mu.Lock()
	defer l.mu.Unlock()
	return State{
		Active: l.active, Record: l.record, Assignment: l.assignment,
		LastKnownGood: l.lkgPointer, LastKnownGoodRecord: l.lkgRecord,
	}
}

// Promote takes the newest promotion Ruralz Control signed, which it
// repeats on every Snapshot, Delta and HeartbeatReply: Revision d is
// Last-Known-Good once it is active, whichever came first
// (docs/architecture/04-control-plane-and-gitops.md "Control Stream").
func (l *Loader) Promote(d revision.Digest, p *lkg.PromotionRecord) {
	if p == nil {
		return
	}
	l.mu.Lock()
	l.promoted, l.promotion = d, p
	owed := l.lkgOwedLocked()
	l.mu.Unlock()
	if owed {
		l.wake()
	}
}

// SourceAnswered ends lkg_boot: Ruralz Control answered on the Control
// Stream, so the Node serves what it is assigned, or is about to receive
// it.
func (l *Loader) SourceAnswered() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.answered = true
	l.setLKGBootLocked(false)
}

// deliveredCandidate returns the candidate of a load Ruralz Control
// delivered; the pipeline has not run yet.
func deliveredCandidate(ld source.Load) *candidate {
	d := ld.Delivery
	return &candidate{
		origin: OriginSource, digest: d.Digest, trigger: ld.Trigger, spent: ld.Spent,
		verified: true, verify: ld.Verify, delivery: d,
		record: d.Record.WithPromotion(nil), assignment: d.Assignment,
	}
}

// answerLocked reports what became of a delivery, once; the caller holds
// Loader.mu.
func (c *candidate) answerLocked(o source.Outcome) {
	if c == nil || c.delivery == nil || c.answered {
		return
	}
	c.answered = true
	if c.delivery.Done != nil {
		c.delivery.Done(o)
	}
}

// pendLocked makes c, nil for none, the pending Revision; a delivery it
// replaces ends unanswered.
func (l *Loader) pendLocked(c *candidate) {
	if prev := l.next; prev != c {
		prev.answerLocked(source.Outcome{})
	}
	l.next = c
}

// deliver takes a delivery as the pending Revision, replacing an earlier
// one: Ruralz Control sends one configuration message at a time, so a new
// one supersedes what it sent before.
func (l *Loader) deliver(ld source.Load) {
	c := deliveredCandidate(ld)
	l.mu.Lock()
	if l.stopped || l.closed {
		c.answerLocked(source.Outcome{})
	} else {
		l.pendLocked(c)
	}
	l.mu.Unlock()
	l.wake()
}

// run is the job of a pending Revision: a delivery first goes through the
// configuration pipeline. A delivery the job neither activated nor
// rejected, as one Stop abandoned, ends unanswered, unless it waits again.
func (l *Loader) run(ctx context.Context, c *candidate) bool {
	defer l.settle(c)
	c.deadline = l.clk.Now().Add(l.deadline - c.spent)
	if c.delivery != nil && c.res == nil {
		l.mark()
		if !l.validate(ctx, c, pipeline.CanonicalRequest{Content: c.delivery.Content, Name: c.digest.String(), Pinned: l.cfg.Pinned}) {
			return false
		}
	}
	return l.activate(ctx, c)
}

// settle ends a delivery whose job returned.
func (l *Loader) settle(c *candidate) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.next != c {
		c.answerLocked(source.Outcome{})
	}
}

// renewLocked takes a delivery of the Revision the Node serves already, as
// a new Rollout, a new storeEpoch, a signature by another key, or the
// reconciliation of a mismatched re-hash sends: the Node keeps its
// snapshot, holds the new signed objects beside it, which lkg/ is then
// owed, and takes the verified content for its active canonical form.
func (l *Loader) renewLocked(c *candidate) {
	d := c.delivery
	l.active.Content = d.Content
	l.record, l.assignment = c.record, c.assignment
	l.corrupt = false
	l.cfg.Control.Rollouts.Assign(l.handle, c.assignment.RolloutID)
	c.answerLocked(source.Outcome{Active: true})
}

// servedLocked records the signed objects of the Revision c activated and
// counts for its Rollout from now on.
func (l *Loader) servedLocked(c *candidate, h *rollout.Handle) {
	if l.cfg.Control == nil {
		return
	}
	l.record, l.assignment, l.handle = c.record, c.assignment, h
	l.corrupt, l.damaged = false, false
	l.cfg.Control.Rollouts.Activate(h)
}

// outcomeOf returns what a Nack of the rejection r carries. A fault counts
// as transient here: only the same Revision failing with it again shows
// that it reproduces (internal/gateway/session).
func outcomeOf(r rejection) source.Outcome {
	code := r.code()
	first, _ := r.diags.FirstError()
	return source.Outcome{
		Code: code, Transient: r.transient() || code == codeFault, Detail: detailOf(r.diags), SignatureFailed: first.SignatureFailed,
	}
}

// detailOf writes the errors of ds, then its warnings, one per line.
func detailOf(ds diag.List) string {
	var out []byte
	n := 0
	for _, errs := range []bool{true, false} {
		for _, d := range ds {
			if (d.Severity != diag.SeverityWarning) != errs || n == maxDetailFindings {
				continue
			}
			if n > 0 {
				out = append(out, '\n')
			}
			out = d.AppendText(out)
			n++
		}
	}
	return string(out)
}

// deliveryOwedLocked is lkgOwedLocked for a Control-mode Node: lkg/ does
// not hold the active Revision with its signed objects as the candidate,
// or as Last-Known-Good although Ruralz Control promoted it, or lkg.json
// holds an older signature of the promotion of its Revision, or a file
// that names the active Revision is damaged, or the artifact cache may lack
// what a restart needs for that Revision. A damaged active form is never
// written.
func (l *Loader) deliveryOwedLocked() bool {
	return l.activeOwedLocked() || l.promotionOwedLocked()
}

// activeOwedLocked reports whether the active Revision must be written.
func (l *Loader) activeOwedLocked() bool {
	d := l.active.Digest
	if d.IsZero() || l.corrupt {
		return false
	}
	if l.damaged || l.lkgCandidate != d || !l.record.Equal(l.candidateRecord) || !l.needs.empty() {
		return true
	}
	return l.promotedLocked() && (l.lkgPointer != d || !l.record.WithPromotion(l.promotion).Equal(l.lkgRecord))
}

// promotedLocked reports whether the active Revision is the promoted one.
func (l *Loader) promotedLocked() bool { return l.promotion != nil && l.promoted == l.active.Digest }

// promotionOwedLocked reports whether lkg.json, whose Revision is not the
// active one, holds an older signature of its promotion.
func (l *Loader) promotionOwedLocked() bool {
	return l.promotion != nil && !l.promotedLocked() && l.lkgRecord != nil && l.promoted == l.lkgPointer &&
		!l.lkgRecord.WithPromotion(l.promotion).Equal(l.lkgRecord)
}

// writeDelivered writes what lkg/ owes a Control-mode Node through lock:
// the active Revision with its signed objects as the candidate, and as
// Last-Known-Good too once Ruralz Control promoted it, or only the newer
// promotion of the Revision lkg.json names. The active form is hashed
// first: one damaged in memory never reaches the disk. What a restart needs
// beside it is in the artifact cache before a file of lkg/ names it (keep).
func (l *Loader) writeDelivered(ctx context.Context, lock *nodedir.Lock) {
	l.mu.Lock()
	rev, rec, promotion, stopped := l.active, l.record, l.promotion, l.stopped
	active, promoted := l.activeOwedLocked(), l.promotedLocked()
	resigned, last := l.promotionOwedLocked(), l.lkgPointer
	l.mu.Unlock()
	if stopped || rec == nil && active {
		return
	}
	var err error
	switch {
	case active && revision.Sum(rev.Content) != rev.Digest:
		l.mu.Lock()
		l.corrupt = l.corrupt || l.active.Digest == rev.Digest
		l.mu.Unlock()
		l.mismatched(ctx, rev.Digest, "the active Revision in memory")
		return
	case active:
		err = l.tryWrite(func() error {
			if err := l.keep(ctx); err != nil {
				return err
			}
			held := rec
			if promoted {
				held = rec.WithPromotion(promotion)
			}
			return l.cfg.LKG.WriteDelivered(lock, rev, held, promoted)
		})
	case resigned:
		err = l.tryWrite(func() error { return l.cfg.LKG.UpdatePromotion(lock, last, promotion) })
	default:
		return
	}
	l.wroteLKG(ctx, rev.Digest, err, func() {
		if active {
			l.lkgCandidate, l.candidateRecord, l.damaged = rev.Digest, rec, false
		}
		switch {
		case active && promoted:
			l.lkgPointer, l.lkgRecord = rev.Digest, rec.WithPromotion(promotion)
			l.metrics.RevisionInfo("lkg", rev.Digest.Short())
		case resigned:
			l.lkgRecord = l.lkgRecord.WithPromotion(promotion)
		}
	})
}

// rehash is the job a Control-mode Node runs every Control.Interval: it
// hashes the active canonical form in memory and the forms lkg/ names, and
// reports each digest that no longer matches, which the Nack of RZ-CFG-027
// without a nonce carries. A file of the active Revision is written again
// from memory at once; a damaged active form waits for the Snapshot that
// reconciles it. A panic of the reading of lkg/ is a failed reading.
func (l *Loader) rehash(ctx context.Context) {
	l.mu.Lock()
	rev := l.active
	l.mu.Unlock()
	memory := !rev.Digest.IsZero() && revision.Sum(rev.Content) != rev.Digest
	var files []revision.Digest
	err := goroutine.Try(func() (err error) {
		files, err = l.cfg.LKG.Rehash()
		return err
	})
	if err != nil {
		l.log.WarnContext(ctx, "Last-Known-Good files could not all be re-hashed",
			append([]any{catalog.KeyError, err.Error()}, faultlog.Of(err)...)...)
	}
	var bad []revision.Digest
	if memory {
		bad = append(bad, rev.Digest)
	}
	l.mu.Lock()
	if l.active.Digest == rev.Digest {
		l.corrupt = l.corrupt || memory
	}
	for _, d := range files {
		if d == l.active.Digest {
			l.damaged = true
		}
		if !memory || d != rev.Digest {
			bad = append(bad, d)
		}
	}
	l.mu.Unlock()
	for i, d := range bad {
		what := "a Revision under lkg/"
		if memory && i == 0 {
			what = "the active Revision in memory"
		}
		l.mismatched(ctx, d, what)
	}
	if len(bad) == 0 {
		l.log.DebugContext(ctx, "active and Last-Known-Good forms hash to their digests")
	}
}

// mismatched reports a canonical form that no longer hashes to d.
func (l *Loader) mismatched(ctx context.Context, d revision.Digest, what string) {
	l.log.WarnContext(ctx, "a canonical form no longer hashes to its digest", catalog.KeyCode, codeDigest,
		catalog.KeyRevision, d.Short(), "digest", d.String(), "form", what)
	l.cfg.Control.Mismatch(d)
}

// verifyStored checks the signatures of a Revision read from lkg/ and
// records the signed objects in c.
func (l *Loader) verifyStored(c *candidate, rec *lkg.Record) error {
	a, err := l.cfg.Control.Verify(c.digest, rec, c.origin == OriginLastKnownGood)
	if err != nil {
		return err
	}
	c.record, c.assignment = rec.WithPromotion(nil), a
	return nil
}

// successorEntry reads the candidate of digest d with its signed objects,
// which only candidate.json holds; it fails when the holder replaced it
// meanwhile, since the holder then asks for the newer one.
func (l *Loader) successorEntry(d revision.Digest) (lkg.Entry, error) {
	e, err := l.cfg.LKG.Candidate()
	if err != nil {
		return e, err
	}
	if e.Digest != d {
		return e, fmt.Errorf("reload: candidate.json names %s, not %s", e.Digest.Short(), d.Short())
	}
	return e, nil
}

// rehashEvery returns the re-hash interval.
func (l *Loader) rehashEvery() time.Duration {
	if d := l.cfg.Control.Interval; d > 0 {
		return d
	}
	return RehashInterval
}
