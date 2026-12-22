// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package definition

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/controlstoretest"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// rig is an Applier over an in-memory Control Store.
type rig struct {
	*Applier
	clk   *clocktest.Fake
	store *controlstoretest.Store
	off   []fleet.SourceKind
}

func newRig(t *testing.T) *rig {
	t.Helper()
	clk := clocktest.New(time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC))
	r := &rig{clk: clk, store: controlstoretest.New(clk)}
	r.Applier = New(Options{Store: r.store, Clock: clk, Active: func(k fleet.SourceKind) bool { return !slices.Contains(r.off, k) }})
	return r
}

// at is the definitions of a commit by a verified author.
func at(commit string, s Set) Change {
	const url = "https://git.example/shop"
	return Change{
		Set: s, Actor: audit.Actor{Kind: audit.ActorGit, Name: url},
		Source: fleet.Source{Kind: fleet.SourceGit, Name: url, Ref: commit, Authors: []fleet.Author{{User: "alice", Verified: true}}},
	}
}

// must applies a change that must not fail.
func (r *rig) must(t *testing.T, c Change) fleet.Definitions {
	t.Helper()
	d, err := r.Apply(t.Context(), c)
	if err != nil {
		t.Fatalf("Apply at %s: %v", c.Source.Ref, err)
	}
	r.view(t, func(v controlstore.View) error {
		if kept, _, err := fleet.DefinitionsOf(v, c.Source.Kind); err != nil || kept.Source.Ref != d.Source.Ref || kept.InForce != d.InForce || kept.Promotion != d.Promotion || kept.Code != d.Code {
			t.Errorf("Apply returned %+v and recorded %+v, %v", d, kept, err)
		}
		return nil
	})
	return d
}

func (r *rig) view(t *testing.T, fn func(controlstore.View) error) {
	t.Helper()
	var failed error
	if err := errors.Join(r.store.View(func(v controlstore.View) { failed = fn(v) })); err != nil {
		t.Fatal(err)
	}
	if failed != nil {
		t.Fatal(failed)
	}
}

// inForce returns the definitions in force.
func (r *rig) inForce(t *testing.T) Set {
	t.Helper()
	s, err := r.read(fleet.SourceGit)
	if err != nil {
		t.Fatal(err)
	}
	return s.all
}

// promotions returns every promotion, oldest first.
func (r *rig) promotions(t *testing.T) []fleet.Promotion {
	t.Helper()
	var out []fleet.Promotion
	r.view(t, func(v controlstore.View) (err error) {
		out, err = fleet.Promotions(v, func(fleet.Promotion) bool { return true })
		return err
	})
	return out
}

// end takes a promotion to a state as the Rollout engine does, applying its
// changes when it completes.
func (r *rig) end(t *testing.T, p fleet.Promotion, state fleet.PromotionState) {
	t.Helper()
	var ops []controlstore.Op
	if state == fleet.PromotionComplete {
		var err error
		if ops, err = fleet.DefinitionOps(p.Changes, p.Source, r.clk.Now()); err != nil {
			t.Fatal(err)
		}
	}
	p.State = state
	op, err := fleet.Put(fleet.BucketPromotions, p.ID, p, controlstore.Cond{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.store.Propose(t.Context(), controlstore.Proposal{Ops: append(ops, op)}); err != nil {
		t.Fatal(err)
	}
}

// audits returns the audit log as "action result target" lines. Each kind
// of source is the actor of what it did, named by where it reads.
func (r *rig) audits(t *testing.T) []string {
	t.Helper()
	var out []string
	r.view(t, func(v controlstore.View) error {
		for _, e := range v.AuditEntries() {
			var a audit.Entry
			if err := json.Unmarshal(e.Data, &a); err != nil {
				return err
			}
			by := audit.Actor{Kind: audit.ActorGit, Name: "https://git.example/shop"}
			if strings.Contains(a.Target, objects) && !strings.Contains(a.Target, "replaced at commit") {
				by = audit.Actor{Kind: audit.ActorKubernetes, Name: objects}
			}
			if a.Actor != by {
				t.Errorf("%s is by %+v, want %+v", a.Target, a.Actor, by)
			}
			out = append(out, a.Action+" "+a.Result+" "+a.Target)
		}
		return nil
	})
	return out
}

// objects names the CRD source of Environments and Clusters.
const objects = "the Environment and Cluster objects"

// built records a build of an Environment as its definition now has it,
// changed by change.
func (r *rig) built(t *testing.T, name, id string, change func(*fleet.Build)) {
	t.Helper()
	b := fleet.Build{ID: id, Environment: name, Source: fleet.Source{Kind: fleet.SourceGit}, Digest: controlstore.Sum([]byte("r" + id))}
	r.view(t, func(v controlstore.View) error {
		e, _, _, err := fleet.Get[fleet.Environment](v, fleet.BucketEnvironments, name)
		if err != nil {
			return err
		}
		b.Inputs, err = e.Inputs().Digest()
		return err
	})
	if change != nil {
		change(&b)
	}
	op, err := fleet.Put(fleet.BucketBuilds, fleet.Key(name, id), b, controlstore.Cond{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.store.Propose(t.Context(), controlstore.Proposal{Ops: []controlstore.Op{op}}); err != nil {
		t.Fatal(err)
	}
}

// authors returns the users that changed what builds of an Environment
// read, as its record keeps them.
func (r *rig) authors(t *testing.T, name string) string {
	t.Helper()
	var out []string
	r.view(t, func(v controlstore.View) error {
		e, _, _, err := fleet.Get[fleet.Environment](v, fleet.BucketEnvironments, name)
		for _, a := range e.Authors {
			out = append(out, a.User+a.Name)
		}
		return err
	})
	return strings.Join(out, " ")
}

// TestApply applies a source's definitions in one audited entry, writes
// nothing when nothing changed and follows the source to each change.
func TestApply(t *testing.T) {
	r := newRig(t)
	d := r.must(t, at("c1", fleetOf()))
	if d.InForce != "c1" || d.Code != "" || d.Promotion != "" || r.store.Proposals != 1 {
		t.Errorf("the first definitions stand as %+v after %d entries", d, r.store.Proposals)
	}
	want := []string{
		"definition.changed success Environment dev at commit c1", "definition.changed success Environment prod at commit c1", "definition.changed success Environment staging at commit c1",
		"definition.changed success Cluster dev-1 at commit c1", "definition.changed success Cluster prod-1 at commit c1", "definition.changed success Cluster staging-1 at commit c1",
	}
	if a := r.audits(t); !slices.Equal(a, want) {
		t.Errorf("the audit log is %q", a)
	}
	r.view(t, func(v controlstore.View) error {
		e, _, ok, err := fleet.Get[fleet.Environment](v, fleet.BucketEnvironments, "prod")
		if err != nil || !ok || e.Name != "prod" || !e.RequiresApproval() || e.From() != "staging" || e.Source.Ref != "c1" || e.Source.Authors != nil || !e.At.Equal(r.clk.Now()) {
			t.Errorf("prod is %+v, %v", e, err)
		}
		return nil
	})
	r.clk.Advance(time.Minute)
	if again := r.must(t, at("c1", fleetOf())); !again.At.Equal(d.At) || r.store.Proposals != 1 {
		t.Errorf("the same commit again took %d entries", r.store.Proposals-1)
	}
	// A commit that changes no definition only moves the record on.
	if d = r.must(t, at("c2", fleetOf())); d.InForce != "c2" || r.store.Proposals != 2 || len(r.audits(t)) != len(want) {
		t.Errorf("a commit without a change = %+v after %d entries", d, r.store.Proposals)
	}
	r.must(t, at("c3", with(fleetOf(), func(s Set) { delete(s.Clusters, "dev-1"); delete(s.Environments, "dev") })))
	if s := r.inForce(t); len(s.Environments) != 2 || len(s.Clusters) != 2 {
		t.Errorf("in force after the deletion: %+v", s)
	}
	if a := r.audits(t); a[len(a)-2] != "definition.changed success Cluster dev-1 deleted at commit c3" || a[len(a)-1] != "definition.changed success Environment dev deleted at commit c3" {
		t.Errorf("the audit log ends with %q", a[len(a)-2:])
	}
}

// dropApproval drops prod's approval and changes staging.
func dropApproval(s Set) {
	s.Environments["prod"] = env("staging", false)
	e := s.Environments["staging"]
	e.Overlay = "pre"
	s.Environments["staging"] = e
}

// TestApprove holds what relaxes a gate until it is approved, and applies
// the rest of the commit at once.
func TestApprove(t *testing.T) {
	r := newRig(t)
	r.must(t, at("c1", fleetOf()))
	relaxed := with(fleetOf(), dropApproval)
	c := at("c2", relaxed)
	c.Source.Authors = append(c.Source.Authors, fleet.Author{Name: "Mallory", Email: "m@example.com"})
	d := r.must(t, c)
	ps := r.promotions(t)
	if len(ps) != 1 || d.Promotion != ps[0].ID || d.InForce != "c1" {
		t.Fatalf("the definitions stand as %+v, the promotions are %+v", d, ps)
	}
	p := ps[0]
	if p.Kind != fleet.PromotionDefinitions || p.State != fleet.PromotionAwaitingApproval || p.Needs != 2 || p.Source.Ref != "c2" || len(p.Source.Authors) != 2 || p.Environment != "" || text(p.Changes) != "+prod[spec.promotion.requireApproval]" {
		t.Errorf("the promotion is %+v", p)
	}
	if s := r.inForce(t); !approval(s.Environments["prod"]) || s.Environments["staging"].Overlay != "pre" {
		t.Errorf("in force before the approval: %+v", s.Environments)
	}
	if a := r.audits(t); a[len(a)-1] != "rollout.changed success Promotion "+p.ID+" of 1 definitions at commit c2 waits for approval" {
		t.Errorf("the audit log ends with %q", a[len(a)-1])
	}
	n := r.store.Proposals
	if r.must(t, c); r.store.Proposals != n || len(r.promotions(t)) != 1 {
		t.Error("the same commit queued its promotion again")
	}
	r.end(t, p, fleet.PromotionComplete)
	c.Source.Authors = nil // nothing is new since the commit in force.
	if d = r.must(t, c); d.InForce != "c2" || d.Promotion != "" || !d.Held.IsZero() || len(d.Source.Authors) != 2 || approval(r.inForce(t).Environments["prod"]) || len(r.promotions(t)) != 1 {
		t.Errorf("after the approval the definitions stand as %+v", d)
	}
}

// TestReplace replaces what waits for approval at every newer commit, and
// queues a rejected change again only then.
func TestReplace(t *testing.T) {
	r := newRig(t)
	r.must(t, at("c1", fleetOf()))
	relaxed := with(fleetOf(), dropApproval)
	r.must(t, at("c2", relaxed))
	d := r.must(t, at("c3", relaxed))
	ps := r.promotions(t)
	if len(ps) != 2 || ps[0].State != fleet.PromotionReplaced || ps[0].Reason != "replaced by promotion "+ps[1].ID || ps[1].State != fleet.PromotionAwaitingApproval || ps[1].Source.Ref != "c3" || d.Promotion != ps[1].ID {
		t.Fatalf("at the next commit: %+v, %+v", d, ps)
	}
	if a := r.audits(t); a[len(a)-1] != "rollout.changed success Promotion "+ps[0].ID+" of definitions at commit c2 replaced by promotion "+ps[1].ID {
		t.Errorf("the audit log ends with %q", a[len(a)-1])
	}
	r.end(t, ps[1], fleet.PromotionRejected)
	if d = r.must(t, at("c3", relaxed)); len(r.promotions(t)) != 2 || d.InForce != "c1" || d.Promotion != ps[1].ID {
		t.Errorf("a rejected change was queued again at its own commit: %+v", d)
	}
	if r.must(t, at("c4", relaxed)); len(r.promotions(t)) != 3 {
		t.Error("a rejected change is not queued again at a newer commit")
	}
	// A commit that takes the change back withdraws it.
	d = r.must(t, at("c5", fleetOf()))
	if ps = r.promotions(t); ps[2].State != fleet.PromotionReplaced || ps[2].Reason != "replaced at commit c5" || d.InForce != "c5" || d.Promotion != "" {
		t.Errorf("after the change was taken back: %+v, %+v", d, ps[2])
	}
	// Revision promotions, and those of another source, are left alone.
	r.must(t, at("c6", relaxed))
	other := fleet.Promotion{ID: "7ZZZZZZZZZZZZZZZZZZZZZZZZY", Kind: fleet.PromotionRevision, State: fleet.PromotionAwaitingApproval}
	crd := fleet.Promotion{ID: "7ZZZZZZZZZZZZZZZZZZZZZZZZZ", Kind: fleet.PromotionDefinitions, Source: fleet.Source{Kind: fleet.SourceCRD}, State: fleet.PromotionAwaitingApproval}
	r.end(t, other, other.State)
	r.end(t, crd, crd.State)
	r.must(t, at("c7", fleetOf()))
	if ps = r.promotions(t); ps[4].State != fleet.PromotionAwaitingApproval || ps[5].State != fleet.PromotionAwaitingApproval || ps[3].State != fleet.PromotionReplaced {
		t.Errorf("the promotions are %+v", ps[3:])
	}
}

// raceStore lets an approver act right before an entry commits.
type raceStore struct {
	*controlstoretest.Store
	before func()
}

func (s *raceStore) Propose(ctx context.Context, p controlstore.Proposal) (controlstore.Result, error) {
	if fn := s.before; fn != nil {
		s.before = nil
		fn()
	}
	return s.Store.Propose(ctx, p)
}

// TestApprovedMeanwhile keeps an approval made while a newer commit was
// about to replace the promotion.
func TestApprovedMeanwhile(t *testing.T) {
	r := newRig(t)
	r.must(t, at("c1", fleetOf()))
	relaxed := with(fleetOf(), dropApproval)
	r.must(t, at("c2", relaxed))
	race := &raceStore{Store: r.store, before: func() { r.end(t, r.promotions(t)[0], fleet.PromotionComplete) }}
	r.o.Store = race
	d := r.must(t, at("c3", relaxed))
	if ps := r.promotions(t); len(ps) != 1 || ps[0].State != fleet.PromotionComplete || d.InForce != "c3" || approval(r.inForce(t).Environments["prod"]) {
		t.Errorf("the definitions stand as %+v, the promotions are %+v", d, ps)
	}
	race.before = func() { r.store.SetLeading(false) }
	if _, err := r.Apply(t.Context(), at("c4", fleetOf())); !errors.Is(err, controlstore.ErrNoLeader) {
		t.Errorf("Apply off the leader = %v, want ErrNoLeader", err)
	}
}

// TestFindings applies nothing of definitions with an error, says why, and
// leaves what waits for approval.
func TestFindings(t *testing.T) {
	r := newRig(t)
	r.must(t, at("c1", fleetOf()))
	r.must(t, at("c2", with(fleetOf(), dropApproval)))
	bad := at("c3", Set{})
	bad.Findings = diag.List{
		{Code: "RZ-CFG-013", Severity: diag.SeverityWarning, Message: "a warning"},
		{Code: "RZ-CFG-009", Severity: diag.SeverityError, Location: diag.Location{File: "control/clusters.yaml", Line: 4, Column: 1}, Message: "missing"},
	}
	d := r.must(t, bad)
	if d.Code != "RZ-CFG-009" || !strings.Contains(string(d.Diagnostics), `"control/clusters.yaml"`) || d.InForce != "c1" || d.Source.Ref != "c3" {
		t.Errorf("the definitions stand as %+v", d)
	}
	if s := r.inForce(t); len(s.Environments) != 3 || r.promotions(t)[0].State != fleet.PromotionAwaitingApproval {
		t.Errorf("a commit with an error changed the definitions or what waits: %+v", s)
	}
	if a := r.audits(t); a[len(a)-1] != "definition.changed failure Definitions at commit c3: RZ-CFG-009" {
		t.Errorf("the audit log ends with %q", a[len(a)-1])
	}
	n := r.store.Proposals
	if r.must(t, bad); r.store.Proposals != n {
		t.Error("the same findings were recorded again")
	}
	// Warnings are kept and apply the definitions.
	good := at("c4", fleetOf())
	good.Findings = bad.Findings[:1]
	if d = r.must(t, good); d.Code != "" || !strings.Contains(string(d.Diagnostics), "a warning") || d.InForce != "c4" {
		t.Errorf("definitions with a warning stand as %+v", d)
	}
}

// TestInputAuthors keeps who changed an Environment's overlay or variables
// until its source records a Revision that read them: they are authors of
// that Revision, and may not approve it.
func TestInputAuthors(t *testing.T) {
	r := newRig(t)
	by := func(commit, user string, change func(Set)) Change {
		c := at(commit, with(fleetOf(), change))
		c.Source.Authors = []fleet.Author{{User: user, Verified: true}}
		return c
	}
	variable := func(name, value string) func(Set) {
		return func(s Set) {
			e := s.Environments[name]
			e.Variables = map[string]string{"A": value}
			s.Environments[name] = e
		}
	}
	authors := func(name string) string { t.Helper(); return r.authors(t, name) }
	r.must(t, by("c1", "alice", func(Set) {}))
	if got := authors("prod"); got != "alice" {
		t.Errorf("a new Environment is by %q, want its author", got)
	}
	r.must(t, by("c2", "mallory", variable("prod", "2")))
	if got := authors("prod") + ", " + authors("staging"); got != "mallory alice, alice" {
		t.Errorf("before a build: %q, want everyone who changed each", got)
	}
	r.built(t, "prod", "1", func(b *fleet.Build) { b.Code, b.Digest = "RZ-CFG-006", controlstore.Digest{} })
	r.must(t, by("c3", "bob", variable("prod", "3")))
	if got := authors("prod"); got != "bob mallory alice" {
		t.Errorf("after a failed build: %q, want everyone", got)
	}
	r.built(t, "prod", "2", func(b *fleet.Build) { b.Source.Kind = fleet.SourcePush })
	r.must(t, by("c3a", "frank", variable("prod", "3a")))
	if got := authors("prod"); got != "frank bob mallory alice" {
		t.Errorf("after a push: %q, want everyone, as the source has yet to build", got)
	}
	r.built(t, "prod", "3", func(b *fleet.Build) { b.Inputs = controlstore.Sum([]byte("what it was before")) })
	r.must(t, by("c3b", "grace", variable("prod", "3b")))
	if got := authors("prod"); got != "grace frank bob mallory alice" {
		t.Errorf("after a build that began before the change: %q, want everyone", got)
	}
	r.built(t, "prod", "4", nil)
	r.must(t, by("c4", "carol", variable("prod", "4")))
	if got := authors("prod"); got != "carol" {
		t.Errorf("after a Revision: %q, want the author of the change since", got)
	}
	// A change of a gate alone keeps those of the variables, and what waits
	// for approval says who else changed them.
	d := r.must(t, by("c5", "dave", func(s Set) {
		dropApproval(s)
		variable("prod", "4")(s)
	}))
	ps := r.promotions(t)
	if len(ps) != 1 || ps[0].ID != d.Promotion || len(ps[0].Changes) != 1 || ps[0].Changes[0].Rebuilds || len(ps[0].Changes[0].Authors) != 1 || ps[0].Changes[0].Authors[0].User != "carol" {
		t.Fatalf("the promotions are %+v", ps)
	}
	if got := authors("staging"); got != "dave alice" {
		t.Errorf("a new overlay: %q, want its author and those of the variables no Revision has", got)
	}
	r.end(t, ps[0], fleet.PromotionRejected)
	r.built(t, "prod", "5", nil)
	if again := r.must(t, by("c5", "dave", func(s Set) {
		dropApproval(s)
		variable("prod", "4")(s)
	})); again.Promotion != d.Promotion || len(r.promotions(t)) != 1 {
		t.Errorf("a build queued a rejected change again: %+v", r.promotions(t))
	}
}

// TestOverlayPositions keeps where each Environment names its overlay as the
// newest change that applied writes it: lines that move are no change of the
// definition, so nobody is an author of them and no audit entry says so.
func TestOverlayPositions(t *testing.T) {
	r := newRig(t)
	set := func(line int, change func(Set)) Set {
		return with(fleetOf(), func(s Set) {
			prod := s.Environments["prod"]
			prod.Overlay = "production"
			s.Environments["prod"], s.OverlaysAt["prod"] = prod, fleet.Position{File: "control/environments.yaml", Line: line, Column: 12}
			change(s)
		})
	}
	same := func(Set) {}
	record := func() fleet.Environment {
		t.Helper()
		var e fleet.Environment
		r.view(t, func(v controlstore.View) (err error) {
			e, _, _, err = fleet.Get[fleet.Environment](v, fleet.BucketEnvironments, "prod")
			return err
		})
		return e
	}
	named := func(what string, line int, ref string) {
		t.Helper()
		e := record()
		if e.OverlayAt == nil || *e.OverlayAt != (fleet.Position{File: "control/environments.yaml", Line: line, Column: 12}) || e.Source.Ref != ref {
			t.Errorf("%s: the record is %+v at %+v, want line %d and %s", what, e, e.OverlayAt, line, ref)
		}
	}
	r.must(t, at("c1", set(6, same)))
	named("new", 6, "c1")
	entries := len(r.audits(t))

	r.clk.Advance(time.Minute)
	moved := at("c2", set(9, same))
	moved.Source.Authors = []fleet.Author{{User: "bob", Verified: true}}
	if d := r.must(t, moved); d.InForce != "c2" || d.Promotion != "" {
		t.Errorf("lines that moved = %+v", d)
	}
	named("moved", 9, "c1")
	if e := record(); len(e.Authors) != 1 || e.Authors[0].User != "alice" || !e.At.Equal(r.clk.Now().Add(-time.Minute)) {
		t.Errorf("lines that moved made the record %+v, want it by alice a minute ago", e)
	}
	if a := r.audits(t); len(a) != entries {
		t.Errorf("lines that moved are audited: %q", a[entries:])
	}
	proposals := r.store.Proposals
	if r.must(t, moved); r.store.Proposals != proposals {
		t.Error("the same positions are written again")
	}

	// Once a Revision is recorded, whoever changed the inputs before is an
	// author of the next one no more, wherever the lines go.
	r.built(t, "prod", "1", nil)
	r.must(t, at("c3", set(10, same)))
	if named("moved after a Revision", 10, "c1"); len(record().Authors) != 0 {
		t.Errorf("the record is by %+v, want nobody", record().Authors)
	}

	// A change that waits keeps the record as it is until the approval, and
	// carries the position it then has.
	d := r.must(t, at("c4", set(12, func(s Set) {
		e := env("staging", false)
		e.Overlay = "production"
		s.Environments["prod"] = e
	})))
	named("a change that waits", 10, "c1")
	ps := r.promotions(t)
	if len(ps) != 1 || ps[0].ID != d.Promotion {
		t.Fatalf("the promotions are %+v", ps)
	}
	r.end(t, ps[0], fleet.PromotionComplete)
	named("approved", 12, "c4")

	// Naming the overlay or not is a change, also where the spec does not
	// tell: an empty name selects no overlay, while none selects the one of
	// the Environment's name.
	r = newRig(t)
	r.must(t, at("c1", fleetOf()))
	r.must(t, at("c2", with(fleetOf(), func(s Set) { s.OverlaysAt["dev"] = fleet.Position{File: "control/dev.yaml", Line: 6, Column: 12} })))
	if a := r.audits(t); a[len(a)-1] != "definition.changed success Environment dev at commit c2" {
		t.Errorf("an empty overlay is audited as %q", a[len(a)-1])
	}
	r.must(t, at("c3", fleetOf()))
	if a := r.audits(t); a[len(a)-1] != "definition.changed success Environment dev at commit c3" {
		t.Errorf("an empty overlay removed is audited as %q", a[len(a)-1])
	}
}

// TestSources keeps the definitions of each kind of source apart while both
// run: neither takes over, deletes or breaks what the other defines.
func TestSources(t *testing.T) {
	r := newRig(t)
	r.must(t, at("c1", fleetOf()))
	d := r.must(t, crd("sha256:1", Set{Environments: envs{"prod": env("", false)}, Clusters: clusters{"dev-1": in("dev")}}))
	if d.Code != "RZ-CFG-008" || !strings.Contains(string(d.Diagnostics), `Environment \"prod\" is defined by the git source too`) || !strings.Contains(string(d.Diagnostics), `Cluster \"dev-1\" is defined by the git source too`) {
		t.Errorf("names of the other source = %+v", d)
	}
	r.must(t, crd("sha256:2", Set{Environments: envs{"edge": env("dev", false)}, Clusters: clusters{"edge-1": in("edge"), "dev-2": in("dev")}}))
	if s := r.inForce(t); len(s.Environments) != 4 || len(s.Clusters) != 5 {
		t.Errorf("in force from both sources: %+v", s)
	}
	// Neither source deletes what the other defines, and none breaks it.
	if d = r.must(t, at("c2", with(fleetOf(), func(s Set) { delete(s.Clusters, "dev-1"); delete(s.Environments, "dev") }))); d.Code != "RZ-CFG-009" || !strings.Contains(string(d.Diagnostics), `Cluster \"dev-2\" of another source names Environment \"dev\", which this one no longer defines`) {
		t.Errorf("deleting what the other source names = %+v", d)
	}
	// A cycle through both is told in the words of ruralz config validate.
	if d = r.must(t, at("c3", with(fleetOf(), func(s Set) { s.Environments["dev"] = env("edge", false) }))); d.Code != "RZ-CFG-022" ||
		!strings.Contains(string(d.Diagnostics), `"message":"promotion cycle: dev -> edge -> dev"`) || !strings.Contains(string(d.Diagnostics), `"message":"promotion cycle: edge -> dev -> edge"`) {
		t.Errorf("a cycle across sources = %+v", d)
	}
	if d = r.must(t, at("c4", fleetOf())); d.Code != "" || len(r.inForce(t).Clusters) != 5 {
		t.Errorf("Git's definitions stand as %+v", d)
	}
}

// crd is the definitions of an object set, as package crd would read it.
func crd(ref string, s Set) Change {
	c := at(ref, s)
	c.Source = fleet.Source{Kind: fleet.SourceCRD, Ref: ref, Authors: []fleet.Author{{Name: "kubectl"}}}
	c.Actor = audit.Actor{Kind: audit.ActorKubernetes, Name: objects}
	return c
}

// TestStoppedSource leaves in force what a source that no longer runs
// defined. The one that runs takes over each definition it makes too, equal
// or not, behind the gates in force, and deletes none of the others. What
// the stopped one has waiting for approval is withdrawn.
func TestStoppedSource(t *testing.T) {
	kinds := func(r *rig) string {
		var out []string
		r.view(t, func(v controlstore.View) error {
			environments, err := fleet.List[fleet.Environment](v, fleet.BucketEnvironments, "")
			if err != nil {
				return err
			}
			all, err := fleet.List[fleet.Cluster](v, fleet.BucketClusters, "")
			for _, e := range environments {
				out = append(out, e.Name+"="+string(e.Source.Kind))
			}
			for _, c := range all {
				out = append(out, c.Name+"="+string(c.Source.Kind))
			}
			return err
		})
		return strings.Join(out, " ")
	}
	edge := func(change func(Set)) Set {
		return with(Set{
			Environments: envs{"edge": env("", true), "lab": env("", false)}, Clusters: clusters{"edge-1": in("edge"), "lab-1": in("lab")},
		}, change)
	}
	r := newRig(t)
	r.must(t, at("c1", fleetOf()))
	r.must(t, crd("sha256:1", edge(func(Set) {})))
	r.must(t, crd("sha256:2", edge(func(s Set) { s.Environments["edge"] = env("", false) })))
	r.off = []fleet.SourceKind{fleet.SourceCRD}

	// Taken over as it is: no gate is relaxed, and nobody asked.
	git := func(change func(Set)) Set {
		return with(fleetOf(), func(s Set) { s.Environments["edge"] = env("", true); change(s) })
	}
	before := len(r.audits(t))
	if d := r.must(t, at("c2", git(func(Set) {}))); d.InForce != "c2" || d.Promotion != "" {
		t.Errorf("the definitions stand as %+v", d)
	}
	if ps := r.promotions(t); len(ps) != 1 || ps[0].State != fleet.PromotionReplaced || ps[0].Reason != "replaced at commit c2" {
		t.Errorf("what the stopped source had waiting is %+v", ps)
	}
	if a := r.audits(t)[before:]; len(a) != 2 || a[0] != "definition.changed success Environment edge at commit c2" || !strings.HasPrefix(a[1], "rollout.changed success Promotion ") {
		t.Errorf("the audit log ends with %q", a)
	}
	if got := kinds(r); got != "dev=git edge=git lab=crd prod=git staging=git dev-1=git edge-1=crd lab-1=crd prod-1=git staging-1=git" {
		t.Errorf("the definitions are of %s", got)
	}
	if got := r.authors(t, "edge"); got != "kubectl" {
		t.Errorf("edge, taken over as it was, is by %q, want who made it so", got)
	}

	// Behind the gate in force, whoever defined it.
	d := r.must(t, at("c3", git(func(s Set) { s.Environments["lab"] = env("", false); s.Clusters["edge-1"] = in("lab") })))
	if ps := r.promotions(t); d.InForce != "c2" || len(ps) != 2 || text(ps[1].Changes) != "+edge-1[spec.environment]" || ps[1].Source.Kind != fleet.SourceGit {
		t.Errorf("a Cluster that moves as it is taken over = %+v, %+v", d, ps)
	}
	if got := kinds(r); !strings.Contains(got, "lab=git") || !strings.Contains(got, "edge-1=crd") {
		t.Errorf("until the approval the definitions are of %s", got)
	}
	r.end(t, r.promotions(t)[1], fleet.PromotionComplete)
	if got := kinds(r); !strings.Contains(got, "edge-1=git") {
		t.Errorf("after the approval the definitions are of %s", got)
	}

	// What Git took over it deletes, and what it did not take over keeps its
	// references.
	moved := func(s Set) { s.Environments["lab"] = env("", false); s.Clusters["edge-1"] = in("lab") }
	if d = r.must(t, at("c4", git(func(s Set) { moved(s); delete(s.Environments, "edge") }))); d.Promotion == "" {
		t.Errorf("deleting an Environment with a gate = %+v", d)
	}
	if d = r.must(t, at("c5", git(func(s Set) { s.Clusters["edge-1"] = in("dev") }))); d.Code != "RZ-CFG-009" || !strings.Contains(string(d.Diagnostics), `Cluster \"lab-1\" of another source names Environment \"lab\", which this one no longer defines`) {
		t.Errorf("deleting what a stopped source names = %+v", d)
	}
	if d = r.must(t, at("c6", git(func(s Set) { moved(s); delete(s.Clusters, "edge-1") }))); d.InForce != "c6" {
		t.Errorf("deleting a Cluster taken over = %+v", d)
	}
	if got := kinds(r); got != "dev=git edge=git lab=git prod=git staging=git dev-1=git lab-1=crd prod-1=git staging-1=git" {
		t.Errorf("in the end the definitions are of %s", got)
	}

	// The other way round.
	r.off = []fleet.SourceKind{fleet.SourceGit}
	lab := fleet.DefinitionChange{Kind: v1alpha1.KindEnvironment, Name: "lab", Environment: &v1alpha1.EnvironmentSpec{Overlay: "bench"}}
	if err := r.Define(t.Context(), crd("sha256:3", Set{}).Source, []fleet.DefinitionChange{lab}, nil); err != nil {
		t.Fatal(err)
	}
	if got := kinds(r); !strings.Contains(got, "lab=crd") || !strings.Contains(got, "edge=git") {
		t.Errorf("once Git no longer runs the definitions are of %s", got)
	}
}

// TestDefine applies the changes a reader of Kubernetes objects found, as
// it does a commit's, and records how the objects' set stands.
func TestDefine(t *testing.T) {
	environment := func(name string, spec v1alpha1.EnvironmentSpec) fleet.DefinitionChange {
		return fleet.DefinitionChange{Kind: v1alpha1.KindEnvironment, Name: name, Environment: &spec}
	}
	cluster := func(name, environment string) fleet.DefinitionChange {
		return fleet.DefinitionChange{Kind: v1alpha1.KindCluster, Name: name, Cluster: &v1alpha1.ClusterSpec{Environment: environment}}
	}
	gone := func(kind v1alpha1.Kind, name string) fleet.DefinitionChange {
		return fleet.DefinitionChange{Kind: kind, Name: name}
	}
	r := newRig(t)
	define := func(ref, by string, findings diag.List, changes ...fleet.DefinitionChange) fleet.Definitions {
		t.Helper()
		source := fleet.Source{Kind: fleet.SourceCRD, Ref: ref, Authors: []fleet.Author{{Name: by}}}
		if err := r.Define(t.Context(), source, changes, findings); err != nil {
			t.Fatalf("Define at %s: %v", ref, err)
		}
		var d fleet.Definitions
		r.view(t, func(v controlstore.View) (err error) {
			d, _, err = fleet.DefinitionsOf(v, fleet.SourceCRD)
			return err
		})
		return d
	}
	by := func(s fleet.Source) string {
		var out []string
		for _, a := range s.Authors {
			out = append(out, a.Name)
		}
		return strings.Join(out, " ")
	}
	r.must(t, at("c1", fleetOf()))
	before := len(r.audits(t))
	d := define("sha256:1", "kubectl", nil, environment("edge", env("dev", true)), cluster("edge-1", "edge"), environment("lab", env("", false)))
	if d.InForce != "sha256:1" || d.Promotion != "" || d.Code != "" {
		t.Errorf("new definitions stand as %+v", d)
	}
	if a, want := r.audits(t)[before:], []string{
		"definition.changed success Environment edge at object set sha256:1 of " + objects,
		"definition.changed success Environment lab at object set sha256:1 of " + objects,
		"definition.changed success Cluster edge-1 at object set sha256:1 of " + objects,
	}; !slices.Equal(a, want) {
		t.Errorf("the audit log is\n%s\nwant\n%s", strings.Join(a, "\n"), strings.Join(want, "\n"))
	}
	if s := r.inForce(t); len(s.Environments) != 5 || len(s.Clusters) != 4 {
		t.Errorf("in force from both sources: %+v", s)
	}

	// What relaxes a gate waits, and the rest applies.
	open := environment("edge", env("dev", false))
	d = define("sha256:2", "argocd", nil, open, cluster("lab-1", "lab"))
	ps := r.promotions(t)
	if len(ps) != 1 || d.Promotion != ps[0].ID || d.InForce != "sha256:1" || text(ps[0].Changes) != "+edge[spec.promotion.requireApproval]" || ps[0].Needs != 2 || by(ps[0].Source) != "argocd" {
		t.Fatalf("what relaxes a gate stands as %+v, %+v", d, ps)
	}
	if s := r.inForce(t); !approval(s.Environments["edge"]) || s.Clusters["lab-1"].Environment != "lab" {
		t.Errorf("until the approval %+v is in force", s)
	}

	// The set is asked for again, by a new leader or once the rest applied:
	// it waits as it does, and a rejected change is asked for no more.
	proposals := r.store.Proposals
	if define("sha256:2", "argocd", nil, open); r.store.Proposals != proposals {
		t.Error("the same set was written again")
	}
	r.end(t, ps[0], fleet.PromotionRejected)
	proposals = r.store.Proposals
	if d = define("sha256:2", "argocd", nil, open); r.store.Proposals != proposals || d.InForce != "sha256:1" {
		t.Errorf("a rejected change of the same set = %+v", d)
	}

	// The next set is by whoever changed anything since the one in force.
	d = define("sha256:3", "kubectl", nil, open)
	if ps = r.promotions(t); len(ps) != 2 || by(ps[1].Source) != "kubectl argocd" || by(d.Source) != "kubectl argocd" {
		t.Errorf("a rejected change in the next set = %+v by %q", ps, by(d.Source))
	}

	// An error keeps all of it from applying, what waits included.
	bad := diag.List{{Code: "RZ-CFG-009", Severity: diag.SeverityError, Resource: &diag.ResourceID{Kind: "Cluster", Name: "lab-1"}, Path: diag.Path{diag.Field("spec"), diag.Field("environment")}, Message: "Environment \"lap\" not found"}}
	d = define("sha256:4", "helm", bad)
	if d.Code != "RZ-CFG-009" || d.InForce != "sha256:1" || !strings.Contains(string(d.Diagnostics), `"name":"lab-1"`) || by(d.Source) != "helm kubectl argocd" {
		t.Errorf("a set with an error stands as %+v", d)
	}
	if a := r.audits(t); a[len(a)-1] != "definition.changed failure Definitions at object set sha256:4 of "+objects+": RZ-CFG-009" || r.promotions(t)[1].State != fleet.PromotionAwaitingApproval {
		t.Errorf("the audit log ends with %q, what waits is %+v", a[len(a)-1], r.promotions(t)[1])
	}
	// Its own findings are recorded as well.
	large := env("", false)
	large.Variables["BIG"] = strings.Repeat("x", maxRecordBytes)
	if d = define("sha256:5", "helm", nil, environment("lab", large)); d.Code != "RZ-CFG-001" || !strings.Contains(string(d.Diagnostics), `"name":"lab"`) {
		t.Errorf("a definition over the limit stands as %.400s", fmt.Sprintf("%+v", d))
	}

	// A set that changes nothing withdraws what waits.
	d = define("sha256:6", "helm", nil)
	if ps = r.promotions(t); d.InForce != "sha256:6" || d.Promotion != "" || ps[1].State != fleet.PromotionReplaced || ps[1].Reason != "replaced at object set sha256:6 of "+objects {
		t.Errorf("a set without a change = %+v, %+v", d, ps[1])
	}
	// Deletions, which name nobody.
	if d = define("sha256:7", "", nil, gone(v1alpha1.KindCluster, "lab-1"), gone(v1alpha1.KindEnvironment, "lab")); d.InForce != "sha256:7" {
		t.Errorf("deletions stand as %+v", d)
	}
	if s := r.inForce(t); len(s.Environments) != 4 || len(s.Clusters) != 4 {
		t.Errorf("after the deletions %+v is in force", s)
	}

	r.store.SetLeading(false)
	if err := r.Define(t.Context(), fleet.Source{Kind: fleet.SourceCRD, Ref: "sha256:8"}, []fleet.DefinitionChange{open}, nil); !errors.Is(err, controlstore.ErrNoLeader) {
		t.Errorf("Define off the leader = %v, want ErrNoLeader", err)
	}
}

// TestLimits applies any number of definitions in entries of a bounded
// size, and refuses one that no record holds.
func TestLimits(t *testing.T) {
	r := newRig(t)
	many := func(environment string) Set {
		s := Set{Environments: envs{"dev": env("", false), "prod": env("", true)}, Clusters: clusters{}}
		for i := range 2000 {
			s.Clusters[fmt.Sprintf("cluster-%04d", i)] = v1alpha1.ClusterSpec{Environment: environment, Region: strings.Repeat("r", 200)}
		}
		return s
	}
	d := r.must(t, at("c1", many("dev")))
	if d.InForce != "c1" || len(r.inForce(t).Clusters) != 2000 || r.store.Proposals < 2 || len(r.audits(t)) != 2002 {
		t.Errorf("2,000 Clusters stand as %+v after %d entries, %d in force", d, r.store.Proposals, len(r.inForce(t).Clusters))
	}
	if d = r.must(t, at("c2", many("prod"))); d.Code != "RZ-CFG-001" || !strings.Contains(string(d.Diagnostics), "the 2000 changes that wait for approval hold more than 256 KiB of JSON") || len(r.promotions(t)) != 0 {
		t.Errorf("moving 2,000 Clusters = %+v", d)
	}
	large := many("dev")
	e := env("", false)
	e.Variables["BIG"] = strings.Repeat("x", maxRecordBytes)
	large.Environments["dev"] = e
	if d = r.must(t, at("c3", large)); d.Code != "RZ-CFG-001" || !strings.Contains(string(d.Diagnostics), "the definition holds more than 256 KiB of JSON") {
		t.Errorf("an Environment over the limit = %.300s", fmt.Sprint(d))
	}
}
