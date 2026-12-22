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

// audits returns the audit log as "action result target" lines.
func (r *rig) audits(t *testing.T) []string {
	t.Helper()
	var out []string
	r.view(t, func(v controlstore.View) error {
		for _, e := range v.AuditEntries() {
			var a audit.Entry
			if err := json.Unmarshal(e.Data, &a); err != nil {
				return err
			}
			if a.Actor.Kind != audit.ActorGit || a.Actor.Name != "https://git.example/shop" {
				t.Errorf("%s is by %+v", a.Target, a.Actor)
			}
			out = append(out, a.Action+" "+a.Result+" "+a.Target)
		}
		return nil
	})
	return out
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
// until a Revision is recorded for it: they are authors of that Revision, and
// may not approve it.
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
	authors := func(name string) string {
		t.Helper()
		var out []string
		r.view(t, func(v controlstore.View) error {
			e, _, _, err := fleet.Get[fleet.Environment](v, fleet.BucketEnvironments, name)
			for _, a := range e.Authors {
				out = append(out, a.User)
			}
			return err
		})
		return strings.Join(out, " ")
	}
	build := func(name string, b fleet.Build) {
		t.Helper()
		op, err := fleet.Put(fleet.BucketBuilds, fleet.Key(name, b.ID), b, controlstore.Cond{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.store.Propose(t.Context(), controlstore.Proposal{Ops: []controlstore.Op{op}}); err != nil {
			t.Fatal(err)
		}
	}
	r.must(t, by("c1", "alice", func(Set) {}))
	if got := authors("prod"); got != "alice" {
		t.Errorf("a new Environment is by %q, want its author", got)
	}
	r.must(t, by("c2", "mallory", variable("prod", "2")))
	if got := authors("prod") + ", " + authors("staging"); got != "mallory alice, alice" {
		t.Errorf("before a build: %q, want everyone who changed each", got)
	}
	build("prod", fleet.Build{ID: "1", Code: "RZ-CFG-006"})
	r.must(t, by("c3", "bob", variable("prod", "3")))
	if got := authors("prod"); got != "bob mallory alice" {
		t.Errorf("after a failed build: %q, want everyone", got)
	}
	build("prod", fleet.Build{ID: "2", Digest: controlstore.Sum([]byte("r"))})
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
	build("prod", fleet.Build{ID: "3", Digest: controlstore.Sum([]byte("r2"))})
	if again := r.must(t, by("c5", "dave", func(s Set) {
		dropApproval(s)
		variable("prod", "4")(s)
	})); again.Promotion != d.Promotion || len(r.promotions(t)) != 1 {
		t.Errorf("a build queued a rejected change again: %+v", r.promotions(t))
	}
}

// TestSources keeps the definitions of each kind of source apart while both
// run, and hands them over when one no longer does.
func TestSources(t *testing.T) {
	r := newRig(t)
	r.must(t, at("c1", fleetOf()))
	crd := func(ref string, s Set) Change {
		c := at(ref, s)
		c.Source.Kind, c.Source.Name = fleet.SourceCRD, "ruralz-system"
		return c
	}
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
	if d = r.must(t, at("c3", with(fleetOf(), func(s Set) { s.Environments["dev"] = env("edge", false) }))); d.Code != "RZ-CFG-022" {
		t.Errorf("a cycle across sources = %+v", d)
	}
	if d = r.must(t, at("c4", fleetOf())); d.Code != "" || len(r.inForce(t).Clusters) != 5 {
		t.Errorf("Git's definitions stand as %+v", d)
	}
	// Once the CRD source is off, what it defined is Git's.
	r.off = []fleet.SourceKind{fleet.SourceCRD}
	if d = r.must(t, at("c5", with(fleetOf(), func(s Set) { s.Clusters["dev-2"] = in("dev") }))); d.InForce != "c4" || d.Promotion == "" {
		t.Errorf("after the CRD source went off: %+v", d)
	}
	if s := r.inForce(t); len(s.Clusters) != 5 {
		t.Errorf("a Cluster behind a gate went without an approval: %+v", s.Clusters)
	}
	r.end(t, r.promotions(t)[0], fleet.PromotionComplete)
	if d = r.must(t, at("c5", with(fleetOf(), func(s Set) { s.Clusters["dev-2"] = in("dev") }))); d.InForce != "c5" || len(r.inForce(t).Environments) != 3 || len(r.inForce(t).Clusters) != 4 {
		t.Errorf("Git's definitions stand as %+v, in force %+v", d, r.inForce(t))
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
