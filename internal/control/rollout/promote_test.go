// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rollout

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/backup"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/ulid"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// chain starts a world with the Environment "staging" of one Cluster "st"
// and the Environment "prod" of the Clusters given, which promotes from it,
// three Nodes in each.
func chain(t *testing.T, approved bool, clusters ...string) *world {
	t.Helper()
	w := newWorld(t)
	w.environment("staging", nil)
	w.environment("prod", after("staging", approved))
	w.cluster("st", "staging", nil)
	w.join("st", 3)
	for _, c := range clusters {
		w.cluster(c, "prod", nil)
		w.join(c, 3)
	}
	return w
}

// both builds a change for the Environments of a chain, a Revision each.
func (w *world) both(ref string) (staging, prod controlstore.Digest) {
	w.t.Helper()
	return w.build("staging", commit(ref), "staging "+ref), w.build("prod", commit(ref), "prod "+ref)
}

// newest returns the newest promotion of Environment prod.
func (w *world) newest() fleet.Promotion {
	w.t.Helper()
	all := w.promotions("prod")
	if len(all) == 0 {
		w.t.Fatalf("Environment prod has no promotion\n%s", w.describe())
	}
	return all[len(all)-1]
}

// TestPromotionOfTheNewestBuild promotes the newest build that succeeded
// where nothing asks for more: a failed one neither promotes nor holds back
// the one before it.
func TestPromotionOfTheNewestBuild(t *testing.T) {
	w := newWorld(t)
	w.environment("dev", nil)
	w.cluster("eu", "dev", nil)
	w.join("eu", 3)
	w.build("dev", commit("a"), "content a")
	b := w.build("dev", commit("b"), "content b")
	w.propose(nil, w.attempt(fleet.Build{Environment: "dev", Source: commit("c"), Code: "RZ-CFG-001"}))
	w.until("complete", 2*time.Minute, w.is("eu", b, fleet.RolloutComplete))
	w.pass(time.Minute)
	if ps := w.promotions("dev"); len(ps) != 1 || ps[0].Digest != b || ps[0].State != fleet.PromotionComplete || len(ps[0].Approvals) != 0 || ps[0].Needs != 0 {
		t.Errorf("the promotions are %+v, want only the one of the newest build", ps)
	}
	if n := len(w.rollouts("eu")); n != 1 {
		t.Errorf("%d Rollouts ran, want 1", n)
	}
	for _, want := range []string{": queued, commit b of", ": queued to running", ": running to complete"} {
		if got := w.entries("to Environment dev" + want); len(got) != 1 || got[0].Action != audit.ActionRolloutChanged || got[0].Actor.Kind != audit.ActorSystem {
			t.Errorf("the audit log holds %q %d times", want, len(got))
		}
	}
}

// TestPromotionMovesACommit promotes a change to the next Environment once
// every Cluster of promotion.from completed it, as the Revision built there
// from the same commit.
func TestPromotionMovesACommit(t *testing.T) {
	w := chain(t, false, "eu")
	w.cluster("st2", "staging", nil)
	slow := w.join("st2", 1)[0]
	staging, prod := w.both("a")
	slow.on[staging] = fault{delay: 40 * time.Second}
	w.until("complete in the first Cluster", time.Minute, w.is("st", staging, fleet.RolloutComplete))
	w.pass(20 * time.Second)
	if w.is("st2", staging, fleet.RolloutComplete)() || len(w.promotions("prod")) != 0 || len(w.rollouts("eu")) != 0 {
		t.Fatalf("the change promoted before every Cluster of staging completed it\n%s", w.describe())
	}
	w.until("complete in prod", 5*time.Minute, w.is("eu", prod, fleet.RolloutComplete))
	if staging == prod {
		t.Fatal("both Environments built the same Revision, so the test shows nothing")
	}
	if p := w.newest(); p.Source.Ref != "a" || p.Digest != prod {
		t.Errorf("the promotion is %+v, want commit a as %s", p, prod)
	}
}

// TestChangeNotBuiltForTheTarget promotes nothing where the change that
// completed the source has no build that succeeded, however old the ones
// that have.
func TestChangeNotBuiltForTheTarget(t *testing.T) {
	w := chain(t, false, "eu")
	_, a := w.both("a")
	w.until("complete", 5*time.Minute, w.is("eu", a, fleet.RolloutComplete))
	b := w.build("staging", commit("b"), "staging b")
	w.propose(nil, w.attempt(fleet.Build{Environment: "prod", Source: commit("b"), Code: "RZ-CFG-004"}))
	w.until("complete in staging", 5*time.Minute, w.is("st", b, fleet.RolloutComplete))
	w.pass(time.Minute)
	if n := len(w.promotions("prod")); n != 1 || w.last("eu").Digest != a {
		t.Errorf("%d promotions of prod and Revision %s there, want nothing new", n, w.last("eu").Digest)
	}
}

// TestRequiredApproval holds a promotion until enough others approved it:
// one for a change whose authorship is verified, two distinct ones without,
// and never an author.
func TestRequiredApproval(t *testing.T) {
	unverified := func(ref string) fleet.Source {
		s := commit(ref)
		s.Authors[0].Verified = false
		return s
	}
	pushed := func(ref string) fleet.Source {
		return fleet.Source{Kind: fleet.SourcePush, Name: "prod", Ref: ref, Time: start(), Authors: []fleet.Author{{User: "alice", Verified: true}}}
	}
	for name, test := range map[string]struct {
		source    fleet.Source
		approvers []string
		needs     int
	}{
		"verified author": {commit("a"), []string{"bob"}, 1},
		"unverified":      {unverified("a"), []string{"bob", "carol"}, 2},
		"no author":       {fleet.Source{Kind: fleet.SourceGit, Name: "r", Ref: "a", Time: start()}, []string{"bob", "carol"}, 2},
		"pushed":          {pushed("a"), []string{"bob"}, 1},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.environment("prod", after("", true))
			w.cluster("eu", "prod", nil)
			w.join("eu", 3)
			d := w.build("prod", test.source, "content a")
			w.until("awaiting approval", time.Minute, w.moved("prod", fleet.PromotionAwaitingApproval))
			p := w.newest()
			if p.Needs != test.needs {
				t.Fatalf("the promotion needs %d approvals, want %d", p.Needs, test.needs)
			}
			if len(test.source.Authors) > 0 {
				if _, err := w.e.ApprovePromotion(t.Context(), p.ID, d, operator("alice")); codeOf(err) != access.CodeDenied {
					t.Errorf("an author approves: %v", err)
				}
				refused := w.entries(p.ID + " to Environment prod: approval refused")
				if len(refused) != 1 || refused[0].Result != audit.ResultFailure || refused[0].Actor.Name != "alice" || refused[0].Source != "192.0.2.1" {
					t.Errorf("the refusal is audited as %+v", refused)
				}
			}
			if _, err := w.e.ApprovePromotion(t.Context(), p.ID, digest("another"), operator("bob")); codeOf(err) != CodeTransition {
				t.Errorf("a promotion of another Revision than the one shown is approved: %v", err)
			}
			for i, user := range test.approvers {
				w.pass(30 * time.Second)
				if got := w.newest(); got.State != fleet.PromotionAwaitingApproval || len(w.rollouts("eu")) != 0 {
					t.Fatalf("with %d approvals the promotion is %s", i, got.State)
				}
				for range 2 {
					// Approving twice counts once.
					got, err := w.e.ApprovePromotion(t.Context(), p.ID, d, operator(user))
					if i+1 == test.needs && err != nil && codeOf(err) == CodeTransition {
						continue
					}
					if err != nil || len(got.Approvals) != i+1 {
						t.Fatalf("approval %d gives %+v, %v", i+1, got, err)
					}
				}
			}
			w.until("complete", 2*time.Minute, w.is("eu", d, fleet.RolloutComplete))
			w.until("ended", time.Minute, w.moved("prod", fleet.PromotionComplete))
			if got := w.newest(); len(got.Approvals) != test.needs || got.ID != p.ID {
				t.Errorf("the promotion is %+v", got)
			}
			if got := w.entries("approved by bob, 1 of "); len(got) != 1 || got[0].Actor.Name != "bob" || !slices.Equal(got[0].Digests, []string{d.String()}) {
				t.Errorf("the approval is audited as %+v", got)
			}
		})
	}
}

// TestChangeWhereverItIsRead takes a change that completed promotion.from
// for the same change in the next Environment by its kind and ref alone: a
// commit read from another repository, a source tree another user pushed and
// equal objects of another namespace each promote. Whoever pushed the tree
// to either Environment is its author in both.
func TestChangeWhereverItIsRead(t *testing.T) {
	of := func(kind fleet.SourceKind, name, ref, user string) fleet.Source {
		return fleet.Source{Kind: kind, Name: name, Ref: ref, Time: start(), Authors: []fleet.Author{{User: user, Verified: true}}}
	}
	for name, test := range map[string]struct {
		staging, prod fleet.Source
		promotes      bool
		// authors may not approve the change in prod.
		authors []string
	}{
		"commit of a mirror": {
			of(fleet.SourceGit, "https://git.example/config", "a", "alice"), of(fleet.SourceGit, "https://mirror.example/config", "a", "alice"), true, []string{"alice"},
		},
		"tree two users pushed": {
			of(fleet.SourcePush, "user alice", "sha256:a", "alice"), of(fleet.SourcePush, "user bob", "sha256:a", "bob"), true, []string{"alice", "bob"},
		},
		"equal objects of two namespaces": {
			of(fleet.SourceCRD, "shop-staging", "sha256:a", ""), of(fleet.SourceCRD, "shop-prod", "sha256:a", ""), true, nil,
		},
		"another commit": {
			of(fleet.SourceGit, "https://git.example/config", "a", "alice"), of(fleet.SourceGit, "https://git.example/config", "b", "alice"), false, nil,
		},
		"another kind of source": {
			of(fleet.SourceCRD, "shop", "sha256:a", ""), of(fleet.SourcePush, "shop", "sha256:a", "alice"), false, nil,
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := chain(t, true, "eu")
			w.build("staging", test.staging, "staging a")
			d := w.build("prod", test.prod, "prod a")
			if !test.promotes {
				w.until("complete in staging", 5*time.Minute, w.moved("staging", fleet.PromotionComplete))
				w.pass(time.Minute)
				if ps := w.promotions("prod"); len(ps) != 0 {
					t.Errorf("another change than the one that completed staging promotes: %+v", ps)
				}
				return
			}
			w.until("awaiting approval", 5*time.Minute, w.moved("prod", fleet.PromotionAwaitingApproval))
			p := w.newest()
			for _, user := range test.authors {
				if _, err := w.e.ApprovePromotion(t.Context(), p.ID, d, operator(user)); codeOf(err) != access.CodeDenied {
					t.Errorf("%s, an author, approves: %v", user, err)
				}
			}
			for _, user := range []string{"carol", "dave"} {
				if w.newest().State == fleet.PromotionAwaitingApproval {
					if _, err := w.e.ApprovePromotion(t.Context(), p.ID, d, operator(user)); err != nil {
						t.Fatalf("%s, no author, may not approve: %v", user, err)
					}
				}
			}
			w.until("complete", 5*time.Minute, w.is("eu", d, fleet.RolloutComplete))
		})
	}
}

// TestNewerChangeReplacesAnUnapprovedOne replaces a promotion that did not
// start, so an approval of the older one is refused.
func TestNewerChangeReplacesAnUnapprovedOne(t *testing.T) {
	w := newWorld(t)
	w.environment("prod", after("", true))
	w.cluster("eu", "prod", nil)
	w.join("eu", 3)
	a := w.build("prod", commit("a"), "content a")
	w.until("awaiting approval", time.Minute, w.moved("prod", fleet.PromotionAwaitingApproval))
	old := w.newest()
	b := w.build("prod", commit("b"), "content b")
	w.until("replaced", time.Minute, func() bool { return len(w.promotions("prod")) == 2 })
	ps := w.promotions("prod")
	if ps[0].State != fleet.PromotionReplaced || !strings.Contains(ps[0].Reason, ps[1].ID) || ps[1].Digest != b || ps[1].State != fleet.PromotionAwaitingApproval {
		t.Fatalf("the promotions are %+v", ps)
	}
	if _, err := w.e.ApprovePromotion(t.Context(), old.ID, a, operator("bob")); codeOf(err) != CodeTransition {
		t.Errorf("a replaced promotion is approved: %v", err)
	}
	if _, err := w.e.ApprovePromotion(t.Context(), ps[1].ID, b, operator("bob")); err != nil {
		t.Fatal(err)
	}
	w.until("complete", 2*time.Minute, w.is("eu", b, fleet.RolloutComplete))
	if n := len(w.rollouts("eu")); n != 1 {
		t.Errorf("%d Rollouts ran, want only the approved one", n)
	}
}

// TestClustersInOrder brings a change to the Clusters of an Environment one
// after the other in lexical order, each once the one before completed.
func TestClustersInOrder(t *testing.T) {
	w := chain(t, false, "us", "ap", "eu")
	_, d := w.both("a")
	var order []string
	w.until("complete", 10*time.Minute, func() bool {
		active := 0
		for _, c := range []string{"ap", "eu", "us"} {
			r := w.last(c)
			if r.Digest != d {
				continue
			}
			if !slices.Contains(order, c) {
				order = append(order, c)
			}
			if !r.State.Terminal() {
				active++
			}
		}
		if active > 1 {
			t.Fatalf("%d Clusters roll out at once\n%s", active, w.describe())
		}
		p := w.promotions("prod")
		return len(p) > 0 && p[len(p)-1].State == fleet.PromotionComplete
	})
	if !slices.Equal(order, []string{"ap", "eu", "us"}) {
		t.Errorf("the Clusters took the change in the order %v", order)
	}
	for _, c := range order {
		if w.running(c, d) != 3 {
			t.Errorf("%d of 3 Nodes of Cluster %s run the change", w.running(c, d), c)
		}
	}
}

// TestStoppedPromotion leaves an Environment mixed when a Cluster rolls a
// change back, says so, and goes on once an operator retries it, under
// requireApproval after new approval by somebody else.
func TestStoppedPromotion(t *testing.T) {
	for _, approved := range []bool{false, true} {
		t.Run(fmt.Sprintf("requireApproval %t", approved), func(t *testing.T) {
			w := chain(t, approved, "ap", "eu", "us")
			approve := func(user string) {
				t.Helper()
				if !approved {
					return
				}
				w.until("awaiting approval", 5*time.Minute, w.moved("prod", fleet.PromotionAwaitingApproval))
				p := w.newest()
				if _, err := w.e.ApprovePromotion(t.Context(), p.ID, p.Digest, operator(user)); err != nil {
					t.Fatal(err)
				}
			}
			_, a := w.both("a")
			approve("bob")
			w.until("complete", 10*time.Minute, w.moved("prod", fleet.PromotionComplete))
			_, b := w.both("b")
			for _, n := range w.of("eu") {
				n.on[b] = fault{nack: "RZ-CFG-045", claims: true}
			}
			w.compiler.codes[b] = []string{"RZ-CFG-045"}
			approve("bob")
			w.until("stopped", 10*time.Minute, w.moved("prod", fleet.PromotionStopped))
			w.pass(2 * time.Minute)
			p := w.newest()
			if want := "rollout " + w.last("eu").ID + " of Cluster eu is rolled-back"; !strings.Contains(p.Reason, want) {
				t.Errorf("the promotion stopped for %q, want %q", p.Reason, want)
			}
			for c, d := range map[string]controlstore.Digest{"ap": b, "eu": a, "us": a} {
				if w.running(c, d) != 3 || w.promotedDigest(c) != d {
					t.Errorf("Cluster %s runs something else than the mixed Environment says", c)
				}
			}
			drifts, err := w.e.Drift(t.Context())
			if err != nil || len(drifts) != 0 {
				t.Errorf("a mixed Environment shows as Drift: %+v, %v", drifts, err)
			}

			// The Nodes of eu are mended; the change goes on where it stopped.
			for _, n := range w.of("eu") {
				delete(n.on, b)
			}
			w.compiler.codes[b] = nil
			got, err := w.e.RetryPromotion(t.Context(), p.ID, operator("omar"))
			if err != nil {
				t.Fatal(err)
			}
			if approved {
				if got.State != fleet.PromotionAwaitingApproval || len(got.Approvals) != 0 || got.Needs != 1 {
					t.Errorf("the retried promotion is %+v, want new approval", got)
				}
				if _, err := w.e.ApprovePromotion(t.Context(), p.ID, b, operator("omar")); codeOf(err) != access.CodeDenied {
					t.Errorf("who retried the promotion approves it: %v", err)
				}
				approve("bob")
			}
			w.until("complete", 10*time.Minute, w.moved("prod", fleet.PromotionComplete))
			for _, c := range []string{"ap", "eu", "us"} {
				if w.running(c, b) != 3 {
					t.Errorf("%d of 3 Nodes of Cluster %s run the change", w.running(c, b), c)
				}
			}
			if n := len(w.rollouts("ap")); n != 2 {
				t.Errorf("the Cluster that had the change ran %d Rollouts, want 2", n)
			}
			if _, err := w.e.RetryPromotion(t.Context(), p.ID, operator("omar")); codeOf(err) != CodeTransition {
				t.Errorf("a complete promotion is retried: %v", err)
			}
			if got := w.entries("retried by omar"); len(got) != 1 || got[0].Actor.Name != "omar" {
				t.Errorf("the retry is audited as %+v", got)
			}
		})
	}
}

// TestNewerChangeAfterAStop brings a newer change to every Cluster of a
// mixed Environment, and refuses to retry the stopped one from then on.
func TestNewerChangeAfterAStop(t *testing.T) {
	w := chain(t, false, "ap", "eu")
	_, a := w.both("a")
	w.until("complete", 10*time.Minute, w.moved("prod", fleet.PromotionComplete))
	_, b := w.both("b")
	for _, n := range w.of("eu") {
		n.on[b] = fault{nack: "RZ-CFG-045", claims: true}
	}
	w.compiler.codes[b] = []string{"RZ-CFG-045"}
	w.until("stopped", 10*time.Minute, w.moved("prod", fleet.PromotionStopped))
	stopped := w.newest()
	_, c := w.both("c")
	w.until("complete", 10*time.Minute, func() bool { return w.newest().Digest == c && w.newest().State == fleet.PromotionComplete })
	if w.running("ap", c) != 3 || w.running("eu", c) != 3 {
		t.Errorf("%d and %d Nodes run the newer change", w.running("ap", c), w.running("eu", c))
	}
	if r := w.last("eu"); r.Previous != a {
		t.Errorf("the Rollout in the Cluster left behind replaces %s, want %s", r.Previous, a)
	}
	if _, err := w.e.RetryPromotion(t.Context(), stopped.ID, operator("omar")); codeOf(err) != CodeTransition {
		t.Errorf("a promotion a newer change followed is retried: %v", err)
	}
}

// TestNewerChangeWaitsForTheRunningPromotion queues a change behind the
// promotion under way instead of overtaking it in the Clusters left.
func TestNewerChangeWaitsForTheRunningPromotion(t *testing.T) {
	w := newWorld(t)
	w.environment("prod", nil)
	for _, c := range []string{"ap", "eu"} {
		w.cluster(c, "prod", baked(50, 2*time.Minute))
		w.join(c, 4)
	}
	first := w.build("prod", commit("first"), "content first") // at once: they serve nothing yet
	w.until("the first one complete", time.Minute, w.is("eu", first, fleet.RolloutComplete))
	w.until("its promotion complete", time.Minute, w.moved("prod", fleet.PromotionComplete))
	a := w.build("prod", commit("a"), "content a")
	w.until("canary", time.Minute, w.is("ap", a, fleet.RolloutCanary))
	w.build("prod", commit("b"), "content b")
	c := w.build("prod", commit("c"), "content c")
	w.pass(30 * time.Second)
	ps := w.promotions("prod")
	if len(ps) != 3 || ps[1].State != fleet.PromotionRunning || ps[2].State != fleet.PromotionQueued || ps[2].Digest != c {
		t.Fatalf("the promotions are %+v", ps)
	}
	w.until("complete in the last Cluster", 20*time.Minute, w.is("eu", a, fleet.RolloutComplete))
	w.until("the newer one complete", 20*time.Minute, w.is("eu", c, fleet.RolloutComplete))
	if ra, re := w.rollouts("ap"), w.rollouts("eu"); len(ra) != 3 || len(re) != 3 || re[1].Digest != a {
		t.Errorf("the Clusters ran %d and %d Rollouts, want both changes in both", len(ra), len(re))
	}
}

// TestRevisionServedAlready completes the promotion of a change that built
// what every Cluster serves, without a Rollout or an approval, and starts
// none in the one Cluster that serves it.
func TestRevisionServedAlready(t *testing.T) {
	w := newWorld(t)
	w.environment("prod", nil)
	w.cluster("ap", "prod", nil)
	w.join("ap", 2)
	a := w.build("prod", commit("a"), "content a")
	w.until("complete", time.Minute, w.moved("prod", fleet.PromotionComplete))
	w.environment("prod", after("", true))
	w.build("prod", commit("b"), "content a")
	w.until("two promotions", time.Minute, func() bool { return len(w.promotions("prod")) == 2 })
	if p := w.newest(); p.State != fleet.PromotionComplete || p.Source.Ref != "b" || p.Digest != a || !strings.Contains(p.Reason, "serves its Revision already") {
		t.Errorf("the promotion is %+v", p)
	}
	w.pass(time.Minute)
	if n := len(w.rollouts("ap")); n != 1 {
		t.Errorf("%d Rollouts ran, want 1", n)
	}
	// Going back to what one of two Clusters serves starts only the other.
	w.environment("prod", nil)
	w.cluster("eu", "prod", nil)
	w.join("eu", 2)
	w.until("complete in the new Cluster", time.Minute, w.is("eu", a, fleet.RolloutComplete))
	w.pass(time.Minute)
	if na, ne := len(w.rollouts("ap")), len(w.rollouts("eu")); na != 1 || ne != 1 {
		t.Errorf("the Clusters ran %d and %d Rollouts, want one each", na, ne)
	}
}

// TestNewClusterTakesWhatTheEnvironmentRuns brings the change an
// Environment promoted last to the Clusters it gains, one at a time, and
// tries each once.
func TestNewClusterTakesWhatTheEnvironmentRuns(t *testing.T) {
	w := newWorld(t)
	w.environment("prod", nil)
	w.cluster("ap", "prod", nil)
	w.join("ap", 2)
	a := w.build("prod", commit("a"), "content a")
	w.until("complete", time.Minute, w.moved("prod", fleet.PromotionComplete))
	w.cluster("eu", "prod", nil)
	w.cluster("us", "prod", nil)
	for _, n := range w.join("eu", 2) {
		n.on[a] = fault{nack: "RZ-CFG-045", claims: true}
	}
	w.compiler.codes[a] = []string{"RZ-CFG-045"}
	w.join("us", 2)
	w.until("complete in the last Cluster", 10*time.Minute, w.is("us", a, fleet.RolloutComplete))
	w.pass(5 * time.Minute)
	eu := w.rollouts("eu")
	if len(eu) != 1 || eu[0].State != fleet.RolloutRolledBack || w.running("eu", a) != 0 {
		t.Errorf("the Cluster that refuses the change ran %+v, want one Rollout", eu)
	}
	if p := w.promotions("prod"); len(p) != 1 || p[0].State != fleet.PromotionComplete {
		t.Errorf("the promotion of the change is %+v", p)
	}
}

// TestEnvironmentWithoutClusters keeps a promotion queued, saying why,
// until the Environment has a Cluster.
func TestEnvironmentWithoutClusters(t *testing.T) {
	w := newWorld(t)
	w.environment("prod", nil)
	a := w.build("prod", commit("a"), "content a")
	w.pass(time.Minute)
	if p := w.newest(); p.State != fleet.PromotionQueued || p.Reason != "Environment prod has no Cluster" {
		t.Fatalf("the promotion is %+v", p)
	}
	w.cluster("eu", "prod", nil)
	w.join("eu", 2)
	w.until("complete", time.Minute, w.is("eu", a, fleet.RolloutComplete))
}

// TestDeletedEnvironment ends the promotions of an Environment that is not
// defined anymore.
func TestDeletedEnvironment(t *testing.T) {
	for state, want := range map[fleet.PromotionState]fleet.PromotionState{
		fleet.PromotionAwaitingApproval: fleet.PromotionReplaced,
		fleet.PromotionRunning:          fleet.PromotionStopped,
	} {
		t.Run(string(state), func(t *testing.T) {
			w := newWorld(t)
			w.environment("prod", after("", state == fleet.PromotionAwaitingApproval))
			w.cluster("eu", "prod", baked(50, time.Hour))
			w.join("eu", 2)
			w.build("prod", commit("a"), "content a")
			w.until("there", time.Minute, w.moved("prod", state))
			w.propose(nil, controlstore.Delete{Bucket: fleet.BucketEnvironments, Key: "prod"})
			w.pass(30 * time.Second)
			if p := w.newest(); p.State != want || !strings.Contains(p.Reason, "not defined anymore") {
				t.Errorf("the promotion is %+v, want %s", p, want)
			}
		})
	}
}

// TestGateAddedWhileQueued holds a promotion to the gates its Environment
// has when it starts, not only to those of when it was recorded.
func TestGateAddedWhileQueued(t *testing.T) {
	w := newWorld(t)
	w.environment("prod", nil)
	a := w.build("prod", commit("a"), "content a")
	w.until("queued", time.Minute, w.moved("prod", fleet.PromotionQueued))
	w.environment("prod", after("", true))
	w.cluster("eu", "prod", nil)
	w.join("eu", 2)
	w.until("awaiting approval", time.Minute, w.moved("prod", fleet.PromotionAwaitingApproval))
	if p := w.newest(); p.Needs != 1 {
		t.Fatalf("the promotion is %+v", p)
	}
	// A source it never went through is the other gate.
	w.environment("staging", nil)
	w.environment("prod", after("staging", true))
	if _, err := w.e.ApprovePromotion(t.Context(), w.newest().ID, a, operator("bob")); err != nil {
		t.Fatal(err)
	}
	w.pass(30 * time.Second)
	p := w.newest()
	if p.State != fleet.PromotionQueued || !strings.HasPrefix(p.Reason, "RZ-CP-005: commit a of") || len(w.rollouts("eu")) != 0 {
		t.Errorf("the promotion is %+v", p)
	}
}

// TestRevertHoldsAPromotion waits with RZ-CP-009 while a Rollout an operator
// started is active in the next Cluster.
func TestRevertHoldsAPromotion(t *testing.T) {
	w, a := servedWorld(t, 4, nil)
	b := w.build("prod", commit("b"), "content b")
	w.until("complete", time.Minute, w.is("eu", b, fleet.RolloutComplete))
	w.cluster("eu", "prod", baked(25, 5*time.Minute))
	r, err := w.e.StartRollout(t.Context(), "eu", a, operator("omar"))
	if err != nil {
		t.Fatal(err)
	}
	w.until("canary", time.Minute, w.is("eu", a, fleet.RolloutCanary))
	c := w.build("prod", commit("c"), "content c")
	w.pass(time.Minute)
	if p := w.newest(); p.State != fleet.PromotionRunning || p.Reason != "RZ-CP-009: Cluster eu has the active Rollout "+r.ID {
		t.Errorf("the promotion is %+v", p)
	}
	w.until("complete", 20*time.Minute, w.is("eu", c, fleet.RolloutComplete))
	if rs := w.rollouts("eu"); len(rs) != 4 || rs[1].ID != r.ID || rs[1].State != fleet.RolloutComplete {
		t.Errorf("the Rollouts are %+v", rs)
	}
}

// TestBranchSetBack promotes a change again when its source returned to it:
// the build is newer than the promotion before.
func TestBranchSetBack(t *testing.T) {
	w := newWorld(t)
	w.environment("prod", nil)
	w.cluster("eu", "prod", nil)
	w.join("eu", 2)
	a := w.build("prod", commit("a"), "content a")
	w.until("complete", time.Minute, w.is("eu", a, fleet.RolloutComplete))
	b := w.build("prod", commit("b"), "content b")
	w.until("complete", time.Minute, w.is("eu", b, fleet.RolloutComplete))
	w.pass(time.Minute)
	if n := len(w.promotions("prod")); n != 2 {
		t.Fatalf("%d promotions ran, want 2", n)
	}
	w.build("prod", commit("a"), "content a")
	w.until("complete again", time.Minute, w.is("eu", a, fleet.RolloutComplete))
	w.pass(time.Minute)
	if n := len(w.promotions("prod")); n != 3 {
		t.Errorf("%d promotions ran, want 3", n)
	}
}

// TestPromotionWaitsForTheRestoreHold records what Git asks for during a
// restore hold and delivers it once the hold is confirmed.
func TestPromotionWaitsForTheRestoreHold(t *testing.T) {
	w, a := servedWorld(t, 3, nil)
	w.put(backup.BucketRecovery, backup.KeyHold, backup.Hold{Since: w.now(), Reason: backup.HoldReasonRestore})
	b := w.build("prod", commit("b"), "content b")
	w.pass(5 * time.Minute)
	if p := w.newest(); p.Digest != b || p.State != fleet.PromotionQueued || len(w.rollouts("eu")) != 1 || w.running("eu", a) != 3 {
		t.Fatalf("in the hold the promotion is %+v and %d Rollouts ran", p, len(w.rollouts("eu")))
	}
	w.propose(nil, controlstore.Delete{Bucket: backup.BucketRecovery, Key: backup.KeyHold})
	w.until("complete", time.Minute, w.is("eu", b, fleet.RolloutComplete))
}

// definitions records a definitions promotion as the Git builder does.
func (w *world) definitions(s fleet.Source, changes ...fleet.DefinitionChange) fleet.Promotion {
	w.t.Helper()
	w.builds++
	p := fleet.Promotion{
		ID: fmt.Sprintf("0%025d", w.builds), Kind: fleet.PromotionDefinitions, Source: s, State: fleet.PromotionAwaitingApproval,
		Needs: s.ApprovalsNeeded(), Changes: changes, At: w.now(), UpdatedAt: w.now(),
	}
	w.put(fleet.BucketPromotions, p.ID, p)
	return p
}

// TestDefinitionsPromotion applies definition changes that relax a gate only
// once an approver approved them, audits each, and has the commit that
// relaxed it promote under the gate before.
func TestDefinitionsPromotion(t *testing.T) {
	w := newWorld(t)
	w.environment("prod", after("", true))
	w.cluster("eu", "prod", nil)
	w.cluster("old", "prod", nil)
	w.join("eu", 2)
	s := commit("a")
	p := w.definitions(s,
		fleet.DefinitionChange{Kind: v1alpha1.KindEnvironment, Name: "prod", Environment: &v1alpha1.EnvironmentSpec{}, Relaxes: []string{"/spec/promotion/requireApproval"}},
		fleet.DefinitionChange{Kind: v1alpha1.KindCluster, Name: "old"},
	)
	d := w.build("prod", s, "content a")
	w.until("awaiting approval", time.Minute, w.moved("prod", fleet.PromotionAwaitingApproval))
	if _, err := w.e.ApprovePromotion(t.Context(), p.ID, controlstore.Digest{}, operator("alice")); codeOf(err) != access.CodeDenied {
		t.Errorf("the author of the definitions approves them: %v", err)
	}
	if _, err := w.e.ApprovePromotion(t.Context(), p.ID, d, operator("bob")); codeOf(err) != CodeTransition {
		t.Errorf("definitions are approved as a Revision: %v", err)
	}
	got, err := w.e.ApprovePromotion(t.Context(), p.ID, controlstore.Digest{}, operator("bob"))
	if err != nil || got.State != fleet.PromotionComplete {
		t.Fatalf("the approved definitions are %+v, %v", got, err)
	}
	w.view(func(v controlstore.View) {
		env, _, ok, err := fleet.Get[fleet.Environment](v, fleet.BucketEnvironments, "prod")
		if err != nil || !ok || env.RequiresApproval() {
			t.Errorf("the Environment is %+v, %t, %v", env, ok, err)
		}
		if _, ok := v.Record(fleet.BucketClusters, "old"); ok {
			t.Error("the deleted Cluster is still defined")
		}
	})
	for _, want := range []string{"Environment prod: applied, relaxing /spec/promotion/requireApproval", "Cluster old: deleted"} {
		if e := w.entries(want); len(e) != 1 || e[0].Action != audit.ActionDefinitionChanged || e[0].Actor.Name != "bob" {
			t.Errorf("the audit log holds %q as %+v", want, e)
		}
	}
	// The gate it relaxed still holds the commit itself.
	w.pass(time.Minute)
	if q := w.newest(); q.State != fleet.PromotionAwaitingApproval || len(w.rollouts("eu")) != 0 {
		t.Fatalf("the commit that relaxed its own gate is %s", q.State)
	}
	if _, err := w.e.ApprovePromotion(t.Context(), w.newest().ID, d, operator("bob")); err != nil {
		t.Fatal(err)
	}
	w.until("complete", time.Minute, w.is("eu", d, fleet.RolloutComplete))
	// The next one promotes under the relaxed definition.
	b := w.build("prod", commit("b"), "content b")
	w.until("complete", time.Minute, w.is("eu", b, fleet.RolloutComplete))
}

// TestCommitThatDropsAnExternalGate: once the dropped gate is approved, the
// commit that dropped it still rolls out behind it, and the next one does
// not. The plan beside the gate goes with it, as the Cluster's settings are
// one change.
func TestCommitThatDropsAnExternalGate(t *testing.T) {
	w, m, _ := gatedWorld(t, gated(5*time.Minute, time.Minute, "latency"), func(string, time.Time) (float64, error) { return 0.5, nil })
	s := commit("b")
	after := v1alpha1.ClusterSpec{Environment: "prod", Rollout: baked(50, 5*time.Minute)}
	p := w.definitions(s, fleet.DefinitionChange{Kind: v1alpha1.KindCluster, Name: "eu", Cluster: &after, Relaxes: []string{"spec.rollout.gates[latency]"}})
	if _, err := w.e.ApprovePromotion(t.Context(), p.ID, controlstore.Digest{}, operator("bob")); err != nil {
		t.Fatal(err)
	}
	b := w.build("prod", s, "content b")
	w.until("canary", time.Minute, w.is("eu", b, fleet.RolloutCanary))
	if r := w.last("eu"); r.Spec == nil || len(r.Spec.Gates) != 1 || w.reach(r) != 6 {
		t.Errorf("the commit that dropped its external gate rolls out to %d of 60 Nodes under %+v", w.reach(r), r.Spec)
	}
	w.until("complete", time.Hour, w.is("eu", b, fleet.RolloutComplete))
	asked := len(m.asked["query_latency"])
	if g := w.last("eu").Gates; asked == 0 || len(g) == 0 || len(g[0].External) != 1 {
		t.Errorf("the external gate was asked %d times and decided %+v", asked, g)
	}
	c := w.build("prod", commit("c"), "content c")
	w.until("canary", time.Minute, w.is("eu", c, fleet.RolloutCanary))
	if r := w.last("eu"); len(r.Spec.Gates) != 0 || w.reach(r) != 30 {
		t.Errorf("the next commit rolls out to %d of 60 Nodes under %+v, want 30 without a gate", w.reach(r), r.Spec)
	}
	w.until("complete", time.Hour, w.is("eu", c, fleet.RolloutComplete))
	if n := len(m.asked["query_latency"]); n != asked {
		t.Errorf("the dropped gate was asked %d times more", n-asked)
	}
	if e := w.entries("Cluster eu: applied, relaxing spec.rollout.gates[latency]"); len(e) != 1 || e[0].Actor.Name != "bob" {
		t.Errorf("the approval is audited as %+v", e)
	}
}

// TestDefinitionsOfANewerCommit replaces definitions that await approval
// once the same source asks for others.
func TestDefinitionsOfANewerCommit(t *testing.T) {
	w := newWorld(t)
	env := func(name string) fleet.DefinitionChange {
		return fleet.DefinitionChange{Kind: v1alpha1.KindEnvironment, Name: name, Environment: &v1alpha1.EnvironmentSpec{}}
	}
	first := w.definitions(commit("a"), env("one"))
	other := commit("x")
	other.Name = "https://git.example/other"
	apart := w.definitions(other, env("two"))
	second := w.definitions(commit("b"), env("three"))
	w.pass(10 * time.Second)
	state := map[string]fleet.PromotionState{}
	for _, p := range w.promotions("") {
		state[p.ID] = p.State
	}
	if state[first.ID] != fleet.PromotionReplaced || state[apart.ID] != fleet.PromotionAwaitingApproval || state[second.ID] != fleet.PromotionAwaitingApproval {
		t.Errorf("the promotions are %v", state)
	}
	if got, err := w.e.RejectPromotion(t.Context(), second.ID, controlstore.Digest{}, "not now", operator("bob")); err != nil || got.State != fleet.PromotionRejected {
		t.Errorf("rejecting definitions gives %+v, %v", got, err)
	}
}

// TestInvalidDefinitions answers an approval of definitions that cannot be
// applied with RZ-CP-025 and applies none of them.
func TestInvalidDefinitions(t *testing.T) {
	w := newWorld(t)
	p := w.definitions(commit("a"),
		fleet.DefinitionChange{Kind: v1alpha1.KindEnvironment, Name: "one", Environment: &v1alpha1.EnvironmentSpec{}},
		fleet.DefinitionChange{Kind: v1alpha1.KindRoute, Name: "two"},
	)
	w.pass(10 * time.Second)
	if _, err := w.e.ApprovePromotion(t.Context(), p.ID, controlstore.Digest{}, operator("bob")); codeOf(err) != access.CodeInvalid {
		t.Errorf("invalid definitions are approved: %v", err)
	}
	w.view(func(v controlstore.View) {
		if _, ok := v.Record(fleet.BucketEnvironments, "one"); ok {
			t.Error("half of the definitions were applied")
		}
	})
	if got := w.promotions(""); got[0].State != fleet.PromotionAwaitingApproval || len(got[0].Approvals) != 0 {
		t.Errorf("the promotion is %+v", got[0])
	}
}

// TestRejectedPromotion ends a promotion that did not start for good: only
// a newer change promotes after it.
func TestRejectedPromotion(t *testing.T) {
	w := newWorld(t)
	w.environment("prod", after("", true))
	w.cluster("eu", "prod", nil)
	w.join("eu", 2)
	a := w.build("prod", commit("a"), "content a")
	w.until("awaiting approval", time.Minute, w.moved("prod", fleet.PromotionAwaitingApproval))
	p := w.newest()
	if _, err := w.e.RejectPromotion(t.Context(), p.ID, digest("another"), "", operator("bob")); codeOf(err) != CodeTransition {
		t.Errorf("a promotion of another Revision is rejected: %v", err)
	}
	if _, err := w.e.RejectPromotion(t.Context(), "none", a, "", operator("bob")); !errors.Is(err, access.ErrNotFound) {
		t.Errorf("a promotion that does not exist is rejected: %v", err)
	}
	got, err := w.e.RejectPromotion(t.Context(), p.ID, a, "wrong upstream", operator("bob"))
	if err != nil || got.State != fleet.PromotionRejected || got.Reason != "rejected by bob, wrong upstream" {
		t.Fatalf("the rejected promotion is %+v, %v", got, err)
	}
	if e := w.entries("rejected by bob, wrong upstream"); len(e) != 1 || e[0].Actor.Name != "bob" {
		t.Errorf("the rejection is audited as %+v", e)
	}
	w.pass(time.Minute)
	if n := len(w.promotions("prod")); n != 1 || len(w.rollouts("eu")) != 0 {
		t.Errorf("%d promotions after the rejection", n)
	}
	if _, err := w.e.ApprovePromotion(t.Context(), p.ID, a, operator("bob")); codeOf(err) != CodeTransition {
		t.Errorf("a rejected promotion is approved: %v", err)
	}
	if _, err := w.e.RejectPromotion(t.Context(), p.ID, a, "", operator("bob")); codeOf(err) != CodeTransition {
		t.Errorf("a rejected promotion is rejected again: %v", err)
	}
	w.build("prod", commit("b"), "content b")
	w.until("awaiting approval", time.Minute, w.moved("prod", fleet.PromotionAwaitingApproval))
}

// TestSkewedPromotionGivesWay stops a promotion that Nodes cannot serve once
// a newer change that they can is ready, instead of holding it back.
func TestSkewedPromotionGivesWay(t *testing.T) {
	w, _ := servedWorld(t, 3, nil)
	w.buildWith("prod", commit("b"), "content b", fleet.RevisionMeta{Levels: levels(2)})
	w.pass(time.Minute)
	if p := w.newest(); p.State != fleet.PromotionRunning {
		t.Fatalf("the promotion is %+v", p)
	}
	c := w.build("prod", commit("c"), "content c")
	w.until("complete", 2*time.Minute, w.is("eu", c, fleet.RolloutComplete))
	ps := w.promotions("prod")
	if p := ps[len(ps)-2]; p.State != fleet.PromotionStopped || !strings.HasPrefix(p.Reason, "RZ-CFG-024: ") {
		t.Errorf("the promotion Nodes cannot serve is %+v", p)
	}
}

// TestSkewIsNotKnownYet starts no Rollout of a Revision that needs a higher
// schema level than its Cluster runs before a new leader heard from the Nodes,
// each of which may be one that cannot read it. A Revision that needs no more
// than the Cluster runs waits for none of them.
func TestSkewIsNotKnownYet(t *testing.T) {
	const waits = "Cluster eu: its Nodes have not all reported which schema levels they serve"
	t.Run("Nodes that serve less", func(t *testing.T) {
		w, _ := servedWorld(t, 3, nil)
		b := w.buildWith("prod", commit("b"), "content b", fleet.RevisionMeta{Levels: levels(2)})
		w.pass(time.Minute)
		for range 3 {
			w.elect()
			w.term.Pass(t.Context()) // before a Node sent its next heartbeat
			if p := w.newest(); p.State != fleet.PromotionRunning || p.Reason != waits {
				t.Errorf("under a new leader the promotion is %s: %s, want %s", p.State, p.Reason, waits)
			}
			w.pass(time.Minute)
			if p := w.newest(); p.State != fleet.PromotionRunning || !strings.HasPrefix(p.Reason, "RZ-CFG-024: ") {
				t.Errorf("once the Nodes reported, the promotion is %s: %s", p.State, p.Reason)
			}
		}
		if slices.ContainsFunc(w.rollouts("eu"), func(r fleet.Rollout) bool { return r.Digest == b }) {
			t.Errorf("a Rollout started that no Node can serve:\n%s", w.describe())
		}
		c := w.build("prod", commit("c"), "content c")
		w.until("complete", 2*time.Minute, w.is("eu", c, fleet.RolloutComplete))
	})
	t.Run("Nodes that serve it", func(t *testing.T) {
		w, _ := servedWorld(t, 3, nil)
		for _, n := range w.of("eu") {
			n.status.SchemaLevels = levels(2)
		}
		w.elect()
		b := w.buildWith("prod", commit("b"), "content b", fleet.RevisionMeta{Levels: levels(2)})
		w.until("complete", 2*time.Minute, w.is("eu", b, fleet.RolloutComplete))
	})
	t.Run("a Node that is gone", func(t *testing.T) {
		w, _ := servedWorld(t, 3, nil)
		for _, n := range w.of("eu") {
			n.status.SchemaLevels = levels(2)
		}
		w.of("eu")[2].drop(time.Time{})
		w.pass(time.Minute)
		w.elect()
		b := w.buildWith("prod", commit("b"), "content b", fleet.RevisionMeta{Levels: levels(2)})
		w.pass(ReconnectGrace - 20*time.Second)
		if p := w.newest(); p.Digest != b || p.Reason != waits || w.last("eu").Digest == b {
			t.Errorf("within the grace the promotion is %+v", p)
		}
		w.until("complete", 2*time.Minute, w.is("eu", b, fleet.RolloutComplete))
	})
	t.Run("a Revision that needs no more", func(t *testing.T) {
		w, _ := servedWorld(t, 3, nil)
		w.of("eu")[2].drop(time.Time{})
		w.pass(time.Minute)
		w.elect()
		b := w.build("prod", commit("b"), "content b")
		w.tick()
		if r := w.last("eu"); r.Digest != b {
			t.Errorf("no Rollout started of a Revision that every Node reads:\n%s", w.describe())
		}
	})
	t.Run("a Cluster that joins from another Environment", func(t *testing.T) {
		w, _ := servedWorld(t, 3, nil)
		for _, n := range w.of("eu") {
			n.status.SchemaLevels = levels(2)
		}
		b := w.buildWith("prod", commit("b"), "content b", fleet.RevisionMeta{Levels: levels(2)})
		w.until("complete", 2*time.Minute, w.is("eu", b, fleet.RolloutComplete))
		w.environment("dev", nil)
		w.cluster("us", "dev", nil)
		w.join("us", 2)
		dev := w.build("dev", commit("a"), "dev a")
		w.until("complete in its first Environment", 2*time.Minute, w.is("us", dev, fleet.RolloutComplete))
		w.cluster("us", "prod", nil)
		w.elect()
		w.term.Pass(t.Context())
		w.pass(time.Minute)
		if r := w.last("us"); r.Digest != dev {
			t.Errorf("a Cluster whose Nodes cannot read what its new Environment runs has the Rollout %+v", r)
		}
		for _, n := range w.of("us") {
			n.status.SchemaLevels = levels(2)
		}
		w.until("complete in the other one", 2*time.Minute, w.is("us", b, fleet.RolloutComplete))
	})
	t.Run("a revert", func(t *testing.T) {
		w, _, _, _ := history(t, 3)
		for _, n := range w.of("eu") {
			n.status.SchemaLevels = levels(2)
		}
		d := w.buildWith("prod", commit("d"), "content d", fleet.RevisionMeta{Levels: levels(2)})
		w.until("complete", 5*time.Minute, w.is("eu", d, fleet.RolloutComplete))
		e := w.build("prod", commit("e"), "content e")
		w.until("complete", 5*time.Minute, w.is("eu", e, fleet.RolloutComplete))
		w.elect()
		w.term.Pass(t.Context())
		if _, err := w.e.StartRollout(t.Context(), "eu", d, operator("omar")); codeOf(err) != CodeTransition || !strings.Contains(err.Error(), waits) {
			t.Errorf("a revert to a Revision whose Nodes have not reported = %v, want %s: %s", err, CodeTransition, waits)
		}
		w.pass(time.Minute)
		if _, err := w.e.StartRollout(t.Context(), "eu", d, operator("omar")); err != nil {
			t.Errorf("a revert once the Nodes reported = %v", err)
		}
	})
}

// TestSkewFoundLate discards the pending Rollout of a Cluster whose Nodes were
// all away, once they come back and serve a lower schema level than its
// Revision needs. Its promotion waits in its place, so a newer change goes
// past it, and it starts again once the Nodes were upgraded.
func TestSkewFoundLate(t *testing.T) {
	late := func(t *testing.T) (*world, controlstore.Digest, fleet.Rollout) {
		t.Helper()
		w, _ := servedWorld(t, 3, nil)
		for _, n := range w.of("eu") {
			n.drop(w.now().Add(2 * ReconnectGrace))
		}
		w.pass(ReconnectGrace + time.Minute)
		b := w.buildWith("prod", commit("b"), "content b", fleet.RevisionMeta{Levels: levels(2)})
		w.pass(time.Minute)
		r := w.last("eu")
		if r.Digest != b || r.State != fleet.RolloutPending {
			t.Fatalf("with no Node connected the Rollout is %+v", r)
		}
		return w, b, r
	}
	gone := func(w *world, id string) func() bool {
		return func() bool {
			return !slices.ContainsFunc(w.rollouts("eu"), func(r fleet.Rollout) bool { return r.ID == id })
		}
	}
	t.Run("a newer change", func(t *testing.T) {
		w, b, r := late(t)
		w.until("discarded", 2*ReconnectGrace, gone(w, r.ID))
		if e := w.entries("discarded, 3 Nodes serve a lower schema level"); len(e) != 1 {
			t.Errorf("the discarded Rollout is audited as %+v", e)
		}
		w.pass(time.Minute)
		if p := w.newest(); p.Digest != b || p.State != fleet.PromotionRunning || !strings.HasPrefix(p.Reason, "RZ-CFG-024: ") {
			t.Errorf("its promotion is %+v", p)
		}
		c := w.build("prod", commit("c"), "content c")
		w.until("complete", 2*time.Minute, w.is("eu", c, fleet.RolloutComplete))
		ps := w.promotions("prod")
		if p := ps[len(ps)-2]; p.Digest != b || p.State != fleet.PromotionStopped {
			t.Errorf("the promotion that the newer change went past is %+v", p)
		}
	})
	t.Run("the Nodes upgraded", func(t *testing.T) {
		w, b, r := late(t)
		w.until("discarded", 2*ReconnectGrace, gone(w, r.ID))
		for _, n := range w.of("eu") {
			n.status.SchemaLevels = levels(2)
		}
		w.until("complete", 5*time.Minute, w.is("eu", b, fleet.RolloutComplete))
		if p := w.newest(); p.State != fleet.PromotionComplete {
			t.Errorf("its promotion is %+v", p)
		}
	})
}

// TestDeletedRevision promotes nothing whose Revision was deleted since its
// build, nor an older change in its place, and stops the promotion of one
// that is under way: neither a wait nor a retry brings it back.
func TestDeletedRevision(t *testing.T) {
	w, a := servedWorld(t, 3, nil)
	gone := controlstore.Sum([]byte("deleted"))
	w.propose(nil, w.attempt(fleet.Build{Environment: "prod", Source: commit("b"), Digest: gone}))
	w.pass(time.Minute)
	if p := w.newest(); p.Digest != a || p.State != fleet.PromotionComplete {
		t.Errorf("the newest promotion is %+v, want that of the Revision that is recorded", p)
	}

	at, err := ulid.New(w.now(), rand.NewChaCha8([32]byte{}))
	if err != nil {
		t.Fatal(err)
	}
	id := at.String()
	w.put(fleet.BucketPromotions, id, fleet.Promotion{
		ID: id, Kind: fleet.PromotionRevision, Environment: "prod", Source: commit("b"), Digest: gone,
		State: fleet.PromotionRunning, At: w.now(), StartedAt: w.now(), UpdatedAt: w.now(),
	})
	w.until("stopped", 10*time.Second, w.moved("prod", fleet.PromotionStopped))
	if p := w.newest(); p.ID != id || !strings.HasSuffix(p.Reason, "is not recorded anymore") {
		t.Errorf("the promotion under way is %+v", p)
	}
	if n := len(w.rollouts("eu")); n != 1 {
		t.Errorf("%d Rollouts, want none of the deleted Revision", n)
	}
	c := w.build("prod", commit("c"), "content c")
	w.until("complete", time.Minute, w.is("eu", c, fleet.RolloutComplete))
}

// TestClusterMovedToAnotherEnvironment gives a Cluster that joined another
// Environment that Environment's Revision, with none to return to: the one
// it ran belongs to the Environment it left.
func TestClusterMovedToAnotherEnvironment(t *testing.T) {
	w := newWorld(t)
	w.environment("dev", nil)
	w.environment("prod", nil)
	w.cluster("eu", "dev", nil)
	w.cluster("us", "prod", nil)
	w.join("eu", 2)
	w.join("us", 2)
	dev := w.build("dev", commit("a"), "dev a")
	prod := w.build("prod", commit("a"), "prod a")
	w.until("both complete", 2*time.Minute, func() bool {
		return w.is("eu", dev, fleet.RolloutComplete)() && w.is("us", prod, fleet.RolloutComplete)()
	})
	w.cluster("eu", "prod", nil)
	w.until("moved", 2*time.Minute, w.is("eu", prod, fleet.RolloutComplete))
	if r := w.last("eu"); !r.Previous.IsZero() || r.Environment != "prod" {
		t.Errorf("the Rollout is %+v, want one of prod without a previous Revision", r)
	}
	if n := w.running("eu", prod); n != 2 {
		t.Errorf("%d of 2 Nodes run the Revision", n)
	}
}
