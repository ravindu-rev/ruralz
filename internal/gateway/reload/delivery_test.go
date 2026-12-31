// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package reload

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/pipeline"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/gateway/compile"
	"github.com/ravindu-rev/ruralz/internal/gateway/lkg"
	"github.com/ravindu-rev/ruralz/internal/gateway/rollout"
	"github.com/ravindu-rev/ruralz/internal/gateway/source"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// Tests of a Control-mode Node's activation: deliveries, their answers,
// Last-Known-Good at the promoted digest, and the hourly re-hash.

// Rollout IDs of the tests.
const (
	rolloutOne = "01J9ZK3M7Q8R2T4V6X8Y0A1B2C"
	rolloutTwo = "01J9ZK3M7Q8R2T4V6X8Y0A1B2D"
)

// control is the Control-mode half of a rig: a Verify that accepts any
// signed objects whose assignment names the Revision, unless refused names
// its key, and the digests Mismatch received.
type control struct {
	rollouts *rollout.Tracker

	mu         sync.Mutex
	refused    map[string]bool
	promoted   []bool
	mismatches []revision.Digest
}

func (c *control) verify(d revision.Digest, rec *lkg.Record, promoted bool) (signed.Assignment, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.promoted = append(c.promoted, promoted)
	var a signed.Assignment
	switch {
	case rec == nil:
		return a, errcode.Errorf("RZ-CFG-033", "Revision %s holds no signatures", d.Short())
	case c.refused[rec.Assignment.KeyID]:
		return a, errcode.Errorf("RZ-CFG-033", "key %s was removed", rec.Assignment.KeyID)
	}
	if err := json.Unmarshal(rec.Assignment.Payload, &a); err != nil {
		return a, errcode.Wrap("RZ-CFG-033", err)
	}
	return a, nil
}

func (c *control) mismatch(d revision.Digest) {
	c.mu.Lock()
	c.mismatches = append(c.mismatches, d)
	c.mu.Unlock()
}

func (c *control) mismatched() []revision.Digest {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.mismatches)
}

// withControl makes the rig's Node a Control-mode one.
func withControl(c *control) rigOption {
	return func(r *rig) {
		c.rollouts = rollout.New(1)
		r.cfg.Control = &Control{Verify: c.verify, Rollouts: c.rollouts, Mismatch: c.mismatch}
	}
}

// signedBy returns a signed object of v.
func signedBy(t *testing.T, key string, v any) signed.Envelope {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return signed.Envelope{Payload: b, KeyID: key, Signature: []byte("signed by " + key)}
}

// recordFor returns the signed objects of an assignment of content to
// Rollout id, signed by key.
func recordFor(t *testing.T, content, id, key string) *lkg.Record {
	t.Helper()
	d := rev(content).Digest
	return &lkg.Record{
		Revision:             signedBy(t, key, map[string]string{"digest": d.String()}),
		Assignment:           signedBy(t, key, signed.Assignment{Cluster: "edge", Environment: "prod", Digest: d.String(), RolloutID: id, StoreEpoch: signed.Time{Time: epoch()}, AssignmentSeq: 1}),
		AssignmentAcceptedAt: epoch(),
	}
}

// promotionOf returns a promotion of content signed by key.
func promotionOf(t *testing.T, content, key string) *lkg.PromotionRecord {
	t.Helper()
	return &lkg.PromotionRecord{Signed: signedBy(t, key, signed.Promotion{Cluster: "edge", PromotedDigest: rev(content).Digest.String(), StoreEpoch: signed.Time{Time: epoch()}, PromotionSeq: 1}), AcceptedAt: epoch()}
}

// answers collects a delivery's outcomes.
type answers struct {
	t  *testing.T
	ch chan source.Outcome
}

// next returns the delivery's outcome.
func (a answers) next() source.Outcome {
	a.t.Helper()
	select {
	case o := <-a.ch:
		return o
	case <-time.After(bound):
		a.t.Fatal("the delivery was not answered")
		return source.Outcome{}
	}
}

// none fails the test when another outcome arrived.
func (a answers) none() {
	a.t.Helper()
	select {
	case o := <-a.ch:
		a.t.Errorf("a second outcome %+v", o)
	default:
	}
}

// delivery returns a load that delivers content for Rollout id with
// signatures by key.
func delivery(t *testing.T, content, id, key string) (source.Load, answers) {
	t.Helper()
	rec := recordFor(t, content, id, key)
	var a signed.Assignment
	if err := json.Unmarshal(rec.Assignment.Payload, &a); err != nil {
		t.Fatal(err)
	}
	out := answers{t: t, ch: make(chan source.Outcome, 4)}
	return source.Load{Trigger: source.TriggerDelivery, Verified: true, Verify: time.Millisecond, Spent: 2 * time.Millisecond, Delivery: &source.Delivery{
		Digest: rev(content).Digest, Content: []byte(content), Assignment: a, Record: rec, Done: func(o source.Outcome) { out.ch <- o },
	}}, out
}

// controlRig returns a Control-mode rig that booted content "A" from a
// delivery.
func controlRig(t *testing.T, opts ...rigOption) (*rig, *control) {
	t.Helper()
	c := &control{refused: map[string]bool{}}
	ld, out := delivery(t, "A", rolloutOne, "k1")
	ld.Trigger = source.TriggerBoot
	r := newRig(t, append([]rigOption{withControl(c), withSource(ld)}, opts...)...)
	r.start()
	r.booted()
	if o := out.next(); !o.Active || r.active() != rev("A").Digest {
		t.Fatalf("the boot delivery ended %+v with %s active", o, r.active().Short())
	}
	return r, c
}

// TestDeliveryActivates: a delivery goes through the pipeline and the same
// swap as any Revision, is answered as active before it is durable, and
// becomes the candidate with its signed objects, not Last-Known-Good.
func TestDeliveryActivates(t *testing.T) {
	r, c := controlRig(t)
	ld, out := delivery(t, "B", rolloutTwo, "k2")
	var before revision.Digest
	done := ld.Delivery.Done
	ld.Delivery.Done = func(o source.Outcome) {
		before, _, _ = r.store.Pointers()
		done(o)
	}
	r.l.Offer(ld)
	if o := out.next(); o != (source.Outcome{Active: true}) {
		t.Fatalf("outcome %+v, want active", o)
	}
	if before != rev("A").Digest {
		t.Errorf("candidate.json named %s when the delivery was answered, want the Ack before the write", before.Short())
	}
	r.waitActive("B")
	waitFor(t, "the candidate", func() bool {
		cand, _, _ := r.store.Pointers()
		return cand == rev("B").Digest
	})
	cand, last := r.store.Records()
	if !cand.Equal(recordFor(t, "B", rolloutTwo, "k2")) || last != nil {
		t.Errorf("records %+v and %+v, want the delivery's as the candidate alone", cand, last)
	}
	if reqs := r.canon.requests(); len(reqs) != 2 || string(reqs[1].Content) != "B" {
		t.Errorf("pipeline requests %v, want the delivered content", reqs)
	}
	s := r.l.State()
	if s.Active.Digest != rev("B").Digest || string(s.Active.Content) != "B" || s.Record.SigningKeyID() != "k2" ||
		s.Assignment.RolloutID != rolloutTwo || !s.LastKnownGood.IsZero() || s.LastKnownGoodRecord != nil {
		t.Errorf("State() = %+v", s)
	}
	r.holder.Active().Rollout.Observe(0, 500, true)
	want := map[string]rollout.Counts{rolloutOne: {}, rolloutTwo: {Requests: 1, ServerErrors: 1, Rejections: 1}}
	if got := c.rollouts.Counts(); got[rolloutOne] != want[rolloutOne] || got[rolloutTwo] != want[rolloutTwo] || len(got) != 2 {
		t.Errorf("Counts() = %+v, want %+v", got, want)
	}
	if d := r.metrics.stage("verify/le1000"); len(d) != 2 || d[1] != time.Millisecond {
		t.Errorf("verify stage %v, want the session's verification", d)
	}
	if log := r.logs.find("revision activated"); len(log) != 2 || log[1].attrs["rollout"] != rolloutTwo || log[1].attrs["trigger"] != "delivery" {
		t.Errorf("activation records %+v", log)
	}
	out.none()
}

// TestPromotionWritesLastKnownGood: Last-Known-Good follows the promoted
// digest whenever it is the active one, whichever came first.
func TestPromotionWritesLastKnownGood(t *testing.T) {
	r, _ := controlRig(t)
	names := func(content, assignKey, promoteKey string) func() bool {
		return func() bool {
			_, last, _ := r.store.Pointers()
			_, rec := r.store.Records()
			return last == rev(content).Digest && rec.SigningKeyID() == assignKey && rec.Promotion.Signed.KeyID == promoteKey
		}
	}
	// A promotion of a Revision the Node does not run waits for it.
	r.l.Promote(rev("B").Digest, promotionOf(t, "B", "k1"))
	r.idle()
	if _, last, _ := r.store.Pointers(); !last.IsZero() {
		t.Fatalf("lkg.json names %s before its Revision activated", last.Short())
	}
	ld, out := delivery(t, "B", rolloutTwo, "k1")
	r.l.Offer(ld)
	out.next()
	waitFor(t, "B as Last-Known-Good", names("B", "k1", "k1"))
	r.idle()
	if s := r.l.State(); s.LastKnownGood != rev("B").Digest || s.LastKnownGoodRecord.SigningKeyID() != "k1" || r.metrics.revisionInfo("lkg") != rev("B").Digest.Short() {
		t.Errorf("State() = %+v, want B as Last-Known-Good", s)
	}
	// A canary leaves it alone until its own promotion.
	ld, out = delivery(t, "C", rolloutOne, "k1")
	r.l.Offer(ld)
	out.next()
	waitFor(t, "the canary candidate", func() bool { cand, _, _ := r.store.Pointers(); return cand == rev("C").Digest })
	r.idle()
	if !names("B", "k1", "k1")() {
		t.Error("the canary became Last-Known-Good without its promotion")
	}
	// The promotion of B, signed again after a key rotation, replaces the
	// old signature while C serves.
	r.l.Promote(rev("B").Digest, promotionOf(t, "B", "k2"))
	waitFor(t, "B's newer promotion", names("B", "k1", "k2"))
	if cand, _, _ := r.store.Pointers(); cand != rev("C").Digest {
		t.Errorf("candidate.json names %s, want C kept", cand.Short())
	}
	r.l.Promote(rev("C").Digest, promotionOf(t, "C", "k2"))
	waitFor(t, "C as Last-Known-Good", names("C", "k1", "k2"))
	r.idle()
	r.l.Promote(rev("C").Digest, nil)
	if s := r.l.State(); s.LastKnownGood != rev("C").Digest {
		t.Errorf("a missing promotion changed Last-Known-Good to %s", s.LastKnownGood.Short())
	}
}

// TestRedeliveredActiveRevision: a delivery of the Revision the Node
// serves activates nothing, counts nothing and is answered as active; its
// signed objects replace the older ones on disk and it starts the counts
// of its Rollout.
func TestRedeliveredActiveRevision(t *testing.T) {
	r, c := controlRig(t)
	r.l.Promote(rev("A").Digest, promotionOf(t, "A", "k1"))
	waitFor(t, "Last-Known-Good", func() bool { _, last, _ := r.store.Pointers(); return !last.IsZero() })
	r.holder.Active().Rollout.Observe(0, 200, false)
	ld, out := delivery(t, "A", rolloutTwo, "k2")
	r.l.Offer(ld)
	if o := out.next(); !o.Active {
		t.Fatalf("outcome %+v, want active", o)
	}
	waitFor(t, "the newer signatures under lkg/", func() bool {
		cand, last := r.store.Records()
		return cand.SigningKeyID() == "k2" && last.SigningKeyID() == "k2" && last.Promotion.Signed.KeyID == "k1"
	})
	r.idle()
	if n := r.metrics.activations(); n != 1 || len(r.comp.calls()) != 1 || len(r.canon.requests()) != 1 {
		t.Errorf("%d activations, %d compiles, %d pipeline runs; want the boot's alone", n, len(r.comp.calls()), len(r.canon.requests()))
	}
	r.holder.Active().Rollout.Observe(0, 200, false)
	got := c.rollouts.Counts()
	if got[rolloutOne] != (rollout.Counts{Requests: 1}) || got[rolloutTwo] != (rollout.Counts{Requests: 1}) {
		t.Errorf("Counts() = %+v, want one request for each Rollout", got)
	}
	if s := r.l.State(); s.Record.SigningKeyID() != "k2" || s.Assignment.RolloutID != rolloutTwo {
		t.Errorf("State() = %+v, want the new signed objects", s)
	}
	out.none()
}

// TestRejectedDelivery: a rejected delivery is answered once with the
// code of its first error, its class and its findings, errors first; the
// Node keeps its Revision and never retries.
func TestRejectedDelivery(t *testing.T) {
	warned := result("B")
	warned.Diagnostics = diag.List{{Code: "RZ-CFG-025", Severity: diag.SeverityWarning, Message: "a warning"}}
	for _, tc := range []struct {
		name  string
		setup func(r *rig)
		want  source.Outcome
	}{
		{name: "the pipeline refuses it", setup: func(r *rig) {
			r.canon.results = map[string]*pipeline.Result{"B": failedResult(diag.List{finding("RZ-CFG-024", 3, "a newer level"), finding("RZ-CFG-010", 5, "a dangling reference")})}
		}, want: source.Outcome{Code: "RZ-CFG-024", Detail: "ruralz.yaml:3:1 error RZ-CFG-024: a newer level\nruralz.yaml:5:1 error RZ-CFG-010: a dangling reference"}},
		{name: "a finding of the compile, before the warnings", setup: func(r *rig) {
			r.canon.results = map[string]*pipeline.Result{"B": warned}
			r.comp.script(rev("B").Digest, findings(finding("RZ-CFG-040", 9, "not served")))
		}, want: source.Outcome{Code: "RZ-CFG-040", Detail: "ruralz.yaml:9:1 error RZ-CFG-040: not served\n- warning RZ-CFG-025: a warning"}},
		{name: "a value only this Node resolves", setup: func(r *rig) {
			r.comp.script(rev("B").Digest, findings(finding("RZ-CFG-026", 9, "unset")))
		}, want: source.Outcome{Code: "RZ-CFG-026", Transient: true, Detail: "ruralz.yaml:9:1 error RZ-CFG-026: unset"}},
		{name: "a Plugin registry outage", setup: func(r *rig) {
			r.comp.script(rev("B").Digest, func(context.Context, compile.Input) (Compiled, diag.List, error) {
				return nil, diag.List{finding("RZ-CFG-028", 9, "unavailable")}, compile.ErrTransient
			})
		}, want: source.Outcome{Code: "RZ-CFG-028", Transient: true, Detail: "ruralz.yaml:9:1 error RZ-CFG-028: unavailable"}},
		{name: "an outage beside a refused config", setup: func(r *rig) {
			r.comp.script(rev("B").Digest, findings(finding("RZ-CFG-026", 2, "unset"), finding("RZ-CFG-040", 9, "not served")))
		}, want: source.Outcome{Code: "RZ-CFG-026", Detail: "ruralz.yaml:2:1 error RZ-CFG-026: unset\nruralz.yaml:9:1 error RZ-CFG-040: not served"}},
		{name: "an artifact's signature beside another finding", setup: func(r *rig) {
			unsigned := finding("RZ-CFG-054", 9, "no valid signature")
			unsigned.SignatureFailed = true
			r.comp.script(rev("B").Digest, findings(finding("RZ-CFG-028", 2, "an artifact of another kind"), unsigned))
		}, want: source.Outcome{
			Code: "RZ-CFG-054", Detail: "ruralz.yaml:9:1 error RZ-CFG-054: no valid signature\nruralz.yaml:2:1 error RZ-CFG-028: an artifact of another kind", SignatureFailed: true,
		}},
		{name: "a port that cannot be bound", setup: func(r *rig) {
			r.parts[0].set(func(p *fakePart) { p.prepareErr = bindError("port 8080 is in use") })
		}, want: source.Outcome{Code: "RZ-CFG-039", Transient: true, Detail: "- error RZ-CFG-039 Gateway/edge: RZ-CFG-039: port 8080 is in use"}},
		{name: "a panic of the compiler", setup: func(r *rig) {
			r.comp.script(rev("B").Digest, func(context.Context, compile.Input) (Compiled, diag.List, error) { panic("a fault") })
		}, want: source.Outcome{Code: "RZ-CFG-045", Transient: true, Detail: "- error RZ-CFG-045: an internal fault while validating, compiling or activating the Revision; the active Revision keeps serving"}},
		{
			name: "a fault of the pipeline", setup: func(r *rig) { r.canon.errs = map[string]error{"B": errors.New("unexpected")} },
			want: source.Outcome{Code: "RZ-CFG-045", Transient: true, Detail: "- error RZ-CFG-045: an internal fault while validating, compiling or activating the Revision; the active Revision keeps serving"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, _ := controlRig(t)
			r.canon.mu.Lock()
			tc.setup(r)
			r.canon.mu.Unlock()
			ld, out := delivery(t, "B", rolloutTwo, "k1")
			r.l.Offer(ld)
			if o := out.next(); o != tc.want {
				t.Errorf("outcome %+v, want %+v", o, tc.want)
			}
			r.idle()
			if r.active() != rev("A").Digest || r.l.Snapshots().Pending != nil {
				t.Errorf("active %s with a pending Revision, want A kept and no retry", r.active().Short())
			}
			if lr := r.l.Snapshots().LastRejected; lr == nil || lr.Code != tc.want.Code || lr.Digest == nil || *lr.Digest != rev("B").Digest.String() ||
				lr.Message == "" || lr.RetryAt != nil {
				t.Errorf("lastRejected %+v, want the delivery's digest and no retry, which is Ruralz Control's", lr)
			}
			if cand, _, _ := r.store.Pointers(); cand != rev("A").Digest {
				t.Errorf("candidate.json names %s, want A", cand.Short())
			}
			out.none()
		})
	}
}

// TestDeliveryDeadline: a delivery not ready to publish at the compile
// deadline, its verification counted, is a transient RZ-CFG-044.
func TestDeliveryDeadline(t *testing.T) {
	r, _ := controlRig(t)
	r.comp.script(rev("B").Digest, func(ctx context.Context, _ compile.Input) (Compiled, diag.List, error) {
		<-ctx.Done()
		return nil, nil, ctx.Err()
	})
	ld, out := delivery(t, "B", rolloutTwo, "k1")
	r.l.Offer(ld)
	r.armed(CompileDeadline - 2*time.Millisecond)
	r.clk.Advance(CompileDeadline - 2*time.Millisecond)
	if o := out.next(); o.Code != "RZ-CFG-044" || !o.Transient || o.Active {
		t.Errorf("outcome %+v, want a transient RZ-CFG-044", o)
	}
}

// pipelineFunc is a pipeline of canonical content.
type pipelineFunc func(ctx context.Context, req pipeline.CanonicalRequest) (*pipeline.Result, error)

// FromCanonical calls f.
func (f pipelineFunc) FromCanonical(ctx context.Context, req pipeline.CanonicalRequest) (*pipeline.Result, error) {
	return f(ctx, req)
}

// TestDeadlineCoversEveryStep: the steps of the gate share one compile
// deadline, so what passes between the validation and the compile counts
// against it too, for a delivery as for Last-Known-Good.
func TestDeadlineCoversEveryStep(t *testing.T) {
	slow := func(r *rig) {
		clk := &clocktest.Held{Fake: r.clk}
		r.cfg.Clock = clk
		r.cfg.Pipeline = pipelineFunc(func(ctx context.Context, req pipeline.CanonicalRequest) (*pipeline.Result, error) {
			if string(req.Content) == "B" {
				// The next reading is that of how long the validation took.
				clk.Hold(1, CompileDeadline)
			}
			return r.canon.FromCanonical(ctx, req)
		})
		r.comp.script(rev("B").Digest, func(ctx context.Context, _ compile.Input) (Compiled, diag.List, error) {
			<-ctx.Done()
			return nil, nil, ctx.Err()
		})
	}
	t.Run("a delivery", func(t *testing.T) {
		r, _ := controlRig(t, slow)
		ld, out := delivery(t, "B", rolloutTwo, "k1")
		r.l.Offer(ld)
		if o := out.next(); o.Code != "RZ-CFG-044" || !o.Transient || o.Active {
			t.Errorf("outcome %+v, want a transient RZ-CFG-044", o)
		}
	})
	t.Run("Last-Known-Good", func(t *testing.T) {
		r := newRig(t, withSource(unavailable()), slow)
		r.writeLKG("B")
		r.start()
		r.booted()
		if n := r.metrics.rejections("RZ-CFG-044"); n != 1 || !r.active().IsZero() {
			t.Errorf("%d rejections and %s active, want one and nothing", n, r.active().Short())
		}
	})
}

// TestReplacedDelivery: from a handover's accepted until its Drain the
// holder activates nothing; the latest delivery waits, and the one it
// replaces ends without an answer to send.
func TestReplacedDelivery(t *testing.T) {
	r, _ := controlRig(t)
	if _, err := r.l.Hold(t.Context()); err != nil {
		t.Fatal(err)
	}
	first, dropped := delivery(t, "B", rolloutTwo, "k1")
	second, out := delivery(t, "C", rolloutTwo, "k1")
	r.l.Offer(first)
	r.l.Offer(second)
	if o := dropped.next(); o != (source.Outcome{}) {
		t.Errorf("the replaced delivery ended %+v, want neither active nor rejected", o)
	}
	out.none()
	r.l.Release()
	if o := out.next(); !o.Active || r.active() != rev("C").Digest {
		t.Errorf("outcome %+v with %s active, want C", o, r.active().Short())
	}
	dropped.none()
}

// TestStopEndsDeliveries: a Drain, and the end of the loop, end every
// delivery without an answer: pending, in flight and late.
func TestStopEndsDeliveries(t *testing.T) {
	t.Run("in flight and pending", func(t *testing.T) {
		r, _ := controlRig(t)
		release := make(chan struct{})
		r.comp.script(rev("B").Digest, func(ctx context.Context, _ compile.Input) (Compiled, diag.List, error) {
			close(release)
			<-ctx.Done()
			return nil, nil, ctx.Err()
		})
		running, one := delivery(t, "B", rolloutTwo, "k1")
		r.l.Offer(running)
		<-release
		pending, two := delivery(t, "C", rolloutTwo, "k1")
		r.l.Offer(pending)
		r.l.Stop()
		late, three := delivery(t, "D", rolloutTwo, "k1")
		r.l.Offer(late)
		for i, a := range []answers{one, two, three} {
			if o := a.next(); o != (source.Outcome{}) {
				t.Errorf("delivery %d ended %+v, want no answer", i+1, o)
			}
			a.none()
		}
		if r.active() != rev("A").Digest {
			t.Errorf("%s activated after Stop", r.active().Short())
		}
	})
	t.Run("the loop ends", func(t *testing.T) {
		r, _ := controlRig(t)
		if _, err := r.l.Hold(t.Context()); err != nil {
			t.Fatal(err)
		}
		pending, out := delivery(t, "B", rolloutTwo, "k1")
		r.l.Offer(pending)
		r.stop()
		if o := out.next(); o != (source.Outcome{}) {
			t.Errorf("the pending delivery ended %+v, want no answer", o)
		}
		late, out := delivery(t, "C", rolloutTwo, "k1")
		r.l.Offer(late)
		if o := out.next(); o != (source.Outcome{}) {
			t.Errorf("the late delivery ended %+v, want no answer", o)
		}
	})
}

// unanswered is the boot load of a Control Stream that did not answer.
func unanswered() source.Load {
	return source.Load{Err: source.ErrUnavailable, Trigger: source.TriggerBoot, Start: epoch()}
}

// TestControlBootsLastKnownGood: without a Control Stream the Node boots
// Last-Known-Good with its promotion verified, keeps its signed objects
// and its Rollout, and stays under lkg_boot until Ruralz Control answers.
func TestControlBootsLastKnownGood(t *testing.T) {
	c := &control{refused: map[string]bool{}}
	r := newRig(t, withControl(c), withSource(unanswered()))
	rec := recordFor(t, "L", rolloutOne, "k1").WithPromotion(promotionOf(t, "L", "k1"))
	if err := r.store.WriteDelivered(r.lock, rev("L"), rec, true); err != nil {
		t.Fatal(err)
	}
	r.start()
	r.booted()
	if r.active() != rev("L").Digest || !r.status.raised(catalog.ReasonLKGBoot.String()) {
		t.Fatalf("active %s, lkg_boot %v", r.active().Short(), r.status.raised("lkg_boot"))
	}
	if !slices.Equal(c.promoted, []bool{true}) {
		t.Errorf("Verify saw promoted = %v, want the promotion checked once", c.promoted)
	}
	s := r.l.State()
	if !s.Record.Equal(rec.WithPromotion(nil)) || s.Assignment.RolloutID != rolloutOne || !s.LastKnownGoodRecord.Equal(rec) {
		t.Errorf("State() = %+v, want the stored signed objects", s)
	}
	r.holder.Active().Rollout.Observe(0, 200, false)
	if got := c.rollouts.Counts(); got[rolloutOne].Requests != 1 {
		t.Errorf("Counts() = %+v, want the stored assignment's Rollout", got)
	}
	r.l.SourceAnswered()
	if r.status.raised(catalog.ReasonLKGBoot.String()) {
		t.Error("lkg_boot stays raised after Ruralz Control answered")
	}
}

// TestControlStateBeforeTheBoot: a restarted Node dials before its boot
// ended, so its first Hello and Heartbeat already name Last-Known-Good and
// who signed it.
func TestControlStateBeforeTheBoot(t *testing.T) {
	r := newRig(t)
	rec := recordFor(t, "L", rolloutOne, "k1").WithPromotion(promotionOf(t, "L", "k1"))
	if err := r.store.WriteDelivered(r.lock, rev("L"), rec, true); err != nil {
		t.Fatal(err)
	}
	restarted := newRigOn(t, r.dir, r.lock, withControl(&control{}), withSource(unanswered()))
	s := restarted.l.State()
	if s.LastKnownGood != rev("L").Digest || !s.LastKnownGoodRecord.Equal(rec) || !s.Active.Digest.IsZero() {
		t.Errorf("State() before Run = %+v, want Last-Known-Good %s and nothing active", s, rev("L").Digest.Short())
	}
}

// TestSourceAnsweredDuringTheBoot: a stream that comes up while the Node
// boots Last-Known-Good leaves no lkg_boot behind.
func TestSourceAnsweredDuringTheBoot(t *testing.T) {
	c := &control{refused: map[string]bool{}}
	r := newRig(t, withControl(c), withSource(unanswered()))
	if err := r.store.WriteDelivered(r.lock, rev("L"), recordFor(t, "L", rolloutOne, "k1").WithPromotion(promotionOf(t, "L", "k1")), true); err != nil {
		t.Fatal(err)
	}
	r.comp.script(rev("L").Digest, func(_ context.Context, in compile.Input) (Compiled, diag.List, error) {
		r.l.SourceAnswered()
		return r.comp.make(in), nil, nil
	})
	r.start()
	r.booted()
	if r.active() != rev("L").Digest || r.status.raised(catalog.ReasonLKGBoot.String()) {
		t.Errorf("active %s, lkg_boot %v; want L without lkg_boot", r.active().Short(), r.status.raised("lkg_boot"))
	}
}

// TestControlBootRefusesUnverified: a stored Revision whose signatures do
// not verify, or that has none, boots nothing.
func TestControlBootRefusesUnverified(t *testing.T) {
	for _, tc := range []struct {
		name  string
		write func(t *testing.T, r *rig)
	}{
		{name: "a removed key", write: func(t *testing.T, r *rig) {
			if err := r.store.WriteDelivered(r.lock, rev("L"), recordFor(t, "L", rolloutOne, "gone").WithPromotion(promotionOf(t, "L", "gone")), true); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "a Revision of file mode", write: func(_ *testing.T, r *rig) { r.writeLKG("L") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &control{refused: map[string]bool{"gone": true}}
			r := newRig(t, withControl(c), withSource(unanswered()))
			tc.write(t, r)
			r.start()
			r.booted()
			if !r.active().IsZero() || r.ready.Ready() {
				t.Errorf("active %s, want nothing booted and the Node not ready", r.active().Short())
			}
			if lr := r.l.Snapshots().LastRejected; lr == nil || lr.Code != "RZ-CFG-033" {
				t.Errorf("lastRejected %+v, want RZ-CFG-033", lr)
			}
			if len(r.canon.requests()) != 0 {
				t.Error("unverified content reached the pipeline")
			}
		})
	}
}

// TestControlBootRejectedDelivery: a boot delivery the Node rejects is
// answered, and Last-Known-Good serves; without one, /readyz names what a
// transient rejection waits for, since Ruralz Control retries it.
func TestControlBootRejectedDelivery(t *testing.T) {
	for _, tc := range []struct {
		name    string
		stored  string
		code    string
		active  string
		reasons []string
	}{
		{name: "with Last-Known-Good", stored: "L", code: "RZ-CFG-026", active: "L"},
		{name: "the same Revision stored", stored: "B", code: "RZ-CFG-026", reasons: []string{"no_revision/", "secrets_unresolved/RZ-CFG-026"}},
		{name: "a transient rejection", code: "RZ-CFG-026", reasons: []string{"no_revision/", "secrets_unresolved/RZ-CFG-026"}},
		{name: "a deterministic rejection", code: "RZ-CFG-040", reasons: []string{"no_revision/"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ld, out := delivery(t, "B", rolloutTwo, "k1")
			r := newRig(t, withControl(&control{}), withSource(ld))
			r.comp.script(rev("B").Digest, findings(finding(tc.code, 4, "refused")))
			if tc.stored != "" {
				if err := r.store.WriteDelivered(r.lock, rev(tc.stored), recordFor(t, tc.stored, rolloutOne, "k1").WithPromotion(promotionOf(t, tc.stored, "k1")), true); err != nil {
					t.Fatal(err)
				}
			}
			r.start()
			r.booted()
			if o := out.next(); o.Code != tc.code || o.Active {
				t.Errorf("outcome %+v, want %s", o, tc.code)
			}
			want := revision.Digest{}
			if tc.active != "" {
				want = rev(tc.active).Digest
			}
			if r.active() != want {
				t.Errorf("active %s, want %s", r.active().Short(), want.Short())
			}
			got := r.reasons()
			slices.Sort(got)
			if !slices.Equal(got, tc.reasons) {
				t.Errorf("reasons %v, want %v", got, tc.reasons)
			}
			out.none()
		})
	}
}

// TestControlSuccessorBoot: a handover successor boots the holder's
// candidate with its signatures verified, no promotion asked, and reloads
// a newer candidate with the signatures candidate.json holds beside it.
func TestControlSuccessorBoot(t *testing.T) {
	c := &control{refused: map[string]bool{}}
	r := newRig(t, withControl(c), withSuccessorBoot())
	if err := r.store.WriteDelivered(r.lock, rev("A"), recordFor(t, "A", rolloutOne, "k1"), false); err != nil {
		t.Fatal(err)
	}
	r.held.Store(false)
	r.start()
	r.booted()
	if r.active() != rev("A").Digest || r.l.State().Record.SigningKeyID() != "k1" {
		t.Fatalf("active %s", r.active().Short())
	}
	if err := r.store.WriteDelivered(r.lock, rev("B"), recordFor(t, "B", rolloutTwo, "k2"), false); err != nil {
		t.Fatal(err)
	}
	if err := r.l.Reload(t.Context(), rev("B").Digest); err != nil {
		t.Fatal(err)
	}
	if s := r.l.State(); s.Active.Digest != rev("B").Digest || s.Record.SigningKeyID() != "k2" || s.Assignment.RolloutID != rolloutTwo {
		t.Errorf("State() = %+v, want the newer candidate's", s)
	}
	if !slices.Equal(c.promoted, []bool{false, false}) {
		t.Errorf("Verify saw promoted = %v, want no promotion asked of a candidate", c.promoted)
	}
	if err := r.l.Reload(t.Context(), rev("C").Digest); err == nil || !strings.Contains(err.Error(), "candidate.json names") {
		t.Errorf("Reload of a Revision candidate.json does not name = %v", err)
	}
	// Once it holds the lock, the promotion of what it serves is written.
	r.held.Store(true)
	r.l.TookLock()
	r.l.Promote(rev("B").Digest, promotionOf(t, "B", "k2"))
	waitFor(t, "B as Last-Known-Good", func() bool { _, last, _ := r.store.Pointers(); return last == rev("B").Digest })
}

// TestRehash: every interval the Node hashes its active form in memory
// and the forms lkg/ names, and reports each digest that does not match.
func TestRehash(t *testing.T) {
	// tick runs one re-hash.
	tick := func(r *rig) {
		r.t.Helper()
		r.idle()
		ran := func() int {
			return len(r.logs.find("no longer hashes to its digest")) + len(r.logs.find("forms hash to their digests"))
		}
		before := ran()
		r.armed(RehashInterval)
		r.clk.Advance(RehashInterval)
		waitFor(r.t, "the re-hash", func() bool { return ran() > before })
		r.idle()
	}
	t.Run("intact", func(t *testing.T) {
		r, c := controlRig(t)
		tick(r)
		if got := c.mismatched(); len(got) != 0 {
			t.Errorf("mismatches %v, want none", got)
		}
	})
	t.Run("a tampered file of the active Revision", func(t *testing.T) {
		r, c := controlRig(t)
		path := r.store.Path(lkg.ContentName(rev("A").Digest))
		if err := os.WriteFile(path, []byte("tampered"), 0o600); err != nil {
			t.Fatal(err)
		}
		tick(r)
		if got := c.mismatched(); !slices.Equal(got, []revision.Digest{rev("A").Digest}) {
			t.Errorf("mismatches %v, want the active Revision's once", got)
		}
		waitFor(t, "the file written again", func() bool {
			b, err := os.ReadFile(path) //nolint:gosec // the test's own file.
			return err == nil && string(b) == "A"
		})
	})
	t.Run("a tampered Last-Known-Good of another Revision", func(t *testing.T) {
		r, c := controlRig(t)
		r.l.Promote(rev("A").Digest, promotionOf(t, "A", "k1"))
		waitFor(t, "Last-Known-Good", func() bool { _, last, _ := r.store.Pointers(); return !last.IsZero() })
		ld, out := delivery(t, "B", rolloutTwo, "k1")
		r.l.Offer(ld)
		out.next()
		r.idle()
		if err := os.Remove(r.store.Path(lkg.ContentName(rev("A").Digest))); err != nil {
			t.Fatal(err)
		}
		tick(r)
		if got := c.mismatched(); !slices.Equal(got, []revision.Digest{rev("A").Digest}) {
			t.Errorf("mismatches %v, want Last-Known-Good's", got)
		}
	})
	t.Run("a damaged active form in memory", func(t *testing.T) {
		r, c := controlRig(t)
		content := r.l.State().Active.Content
		content[0] = 'X'
		tick(r)
		if got := c.mismatched(); !slices.Equal(got, []revision.Digest{rev("A").Digest}) {
			t.Errorf("mismatches %v, want the active Revision's", got)
		}
		// Nothing writes the damaged form, whatever becomes owed.
		r.l.Promote(rev("A").Digest, promotionOf(t, "A", "k1"))
		r.idle()
		if _, last, _ := r.store.Pointers(); !last.IsZero() {
			t.Error("the damaged form was written as Last-Known-Good")
		}
		// The Snapshot that reconciles it restores the form.
		ld, out := delivery(t, "A", rolloutOne, "k1")
		r.l.Offer(ld)
		if o := out.next(); !o.Active {
			t.Errorf("outcome %+v", o)
		}
		if got := r.l.State().Active.Content; !bytes.Equal(got, []byte("A")) {
			t.Errorf("active content %q, want it restored", got)
		}
		waitFor(t, "Last-Known-Good", func() bool { _, last, _ := r.store.Pointers(); return last == rev("A").Digest })
	})
	t.Run("a form damaged since the last re-hash is never written", func(t *testing.T) {
		r, c := controlRig(t)
		r.l.State().Active.Content[0] = 'X'
		r.l.Promote(rev("A").Digest, promotionOf(t, "A", "k1"))
		waitFor(t, "the mismatch", func() bool { return len(c.mismatched()) == 1 })
		r.idle()
		if _, last, _ := r.store.Pointers(); !last.IsZero() {
			t.Error("the damaged form was written as Last-Known-Good")
		}
	})
}

// TestControlConfig covers the parts a Control needs.
func TestControlConfig(t *testing.T) {
	c := &control{}
	full := Control{Verify: c.verify, Rollouts: rollout.New(1), Mismatch: c.mismatch}
	for _, tc := range []struct {
		name string
		edit func(c *Control)
	}{
		{name: "Verify", edit: func(c *Control) { c.Verify = nil }},
		{name: "Rollouts", edit: func(c *Control) { c.Rollouts = nil }},
		{name: "Mismatch", edit: func(c *Control) { c.Mismatch = nil }},
		{name: "Interval", edit: func(c *Control) { c.Interval = -1 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			ctl := full
			tc.edit(&ctl)
			r.cfg.Control = &ctl
			if _, err := New(r.cfg); !errors.Is(err, ErrConfig) || !strings.Contains(err.Error(), tc.name) {
				t.Errorf("New() = %v, want ErrConfig naming %s", err, tc.name)
			}
		})
	}
}
