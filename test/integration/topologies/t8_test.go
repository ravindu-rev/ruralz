// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration && linux

package topologies_test

import (
	"fmt"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/adminapi"
	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/testkit/gitserver"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockup"
	"github.com/ravindu-rev/ruralz/internal/testkit/topology"
)

// TestT8 is staging and production under one Ruralz Control
// (docs/operations/01-deployment-topologies.md "T7 and T8: per-team and
// multi-cluster"): a commit reaches the prod Cluster only once its staging
// Revision was complete, and once approvers who did not author it approve
// it.
func TestT8(t *testing.T) {
	const (
		stagingCell  = "staging-eu-west"
		environments = "control/environments.yaml"
		clusters     = "control/clusters.yaml"
		bundle       = "bundle/ruralz.yaml"
	)
	set, ok := scenario(t, 10*time.Minute)
	if !ok {
		return
	}
	r := newRig(t, set, 4*time.Hour)
	cell := r.network(t, "cell")
	f := newForge(t, r, cell.Addr())
	d := newDeployment(t, r, "control", cell, f.settings(t, "shop.git"))
	repo := f.repository(d, "shop.git", "main")
	shop := release{upstream: r.upstream(t, cell, "shop").Addr(), key: r.Canary()}
	// files are what a release changes: the Bundle and, once prod has an
	// overlay, that overlay, which has prod's Nodes name the release "V in
	// prod".
	overlay := false
	files := func(v release) map[string]string {
		changed := map[string]string{bundle: v.bundle()}
		if overlay {
			changed["bundle/overlays/prod/release.yaml"] = `apiVersion: ruralz/v1beta1
kind: Policy
metadata: {name: release}
spec:
  config:
    response:
      set: [{name: x-release, value: "` + v.version + ` in prod"}]
`
		}
		return changed
	}
	version := func(v string) release {
		next := shop
		next.version = v
		return next
	}
	var (
		dev          *author // who signs their commits, and
		amir         *person // their account, that of an approver
		bea, cleo    *person // two more approvers
		stage, live  *topology.Node
		inProd, last string // the Revision prod runs, and its version
	)
	// approves runs ruralz rollout approve for the promotion of digest to
	// prod.
	approves := func(t *testing.T, p *person, digest string, want int) topology.CommandResult {
		t.Helper()
		return p.ruralz(t, command{args: []string{"rollout", "approve", "--env", prod, "--digest", digest}, typed: []topology.Answer{p.typesCode()}, want: want})
	}
	// keeps checks for as long as passes that the promotion of digest did
	// not start, and that the prod Cluster runs what it ran.
	keeps := func(t *testing.T, passes time.Duration, digest, state string) {
		t.Helper()
		r.stays(t, passes, "prod runs "+last+" without "+digest, func() error {
			promotions, err := d.promotions(t.Context(), prod, digest)
			if err != nil {
				return err
			}
			rollouts, err := d.rollouts(t.Context(), euWest)
			if err != nil {
				return err
			}
			if state == "" && len(promotions) > 0 || state != "" && (len(promotions) != 1 || promotions[0].State != state) {
				return fmt.Errorf("its promotions are %+v, want state %q", promotions, state)
			}
			for _, o := range rollouts {
				if o.Digest == digest {
					return fmt.Errorf("its Rollout is %+v", o)
				}
			}
			if doc, status, err := live.Readyz(t.Context()); err != nil || inProd != "" && (status != http.StatusOK || doc.Revision != topology.DisplayRevision(inProd)) {
				return fmt.Errorf("the prod Node answers %d %+v, %w", status, doc, err)
			}
			return nil
		})
	}
	// passes takes a commit of the developer through staging while clients
	// send requests, and returns its Revisions there and in prod, where it
	// waits for one approval.
	passes := func(t *testing.T, v string) (staged, next string) {
		t.Helper()
		l := r.startLoad(t, shop.key, stage, live)
		d.knows(t, brisk, stagingCell, stage)
		commit := repo.pushAs(t, dev, "Release "+v, files(version(v)))
		staged, next = d.revision(t, staging, commit), d.revision(t, prod, commit)
		d.reaches(t, realTime, stagingCell, staged, canary)
		func() { // its gate is open: with the clock held, it stays so
			defer r.pace.at(held)()
			list, err := d.promotions(t.Context(), prod, next)
			if o, _ := d.rollouts(t.Context(), stagingCell); err != nil || len(o) == 0 || o[0].State == canary && len(list) > 0 {
				t.Errorf("prod has the promotions %+v, %v while the Rollout in staging is %+v", list, err, o)
			}
		}()
		d.reaches(t, brisk, stagingCell, staged, complete)
		if p := d.promotes(t, prod, next, awaitingApproval); p.Needs != 1 {
			t.Errorf("a signed commit waits as %+v, want for one approval", p)
		}
		l.stop(t)
		r.serves(t, realTime, staged, stage)
		r.answers(t, shop.key, v, stage)
		return staged, next
	}
	// delivers waits until prod runs the approved Revision digest.
	delivers := func(t *testing.T, digest, version string) {
		t.Helper()
		d.reaches(t, brisk, euWest, digest, complete)
		r.serves(t, realTime, digest, live)
		r.answers(t, shop.key, version, live)
		inProd, last = digest, version
	}

	step(t, "the first release", func(t *testing.T) {
		d.bootstrap(t, 1)
		// A token carries no role its issuer lacks, and no role includes
		// approver, so an admin who is one issues those of approvers.
		lead := d.invite(t, call{as: d.admin, stepUp: true}, "lead", everywhere(access.RoleAdmin), everywhere(access.RoleApprover))
		for name, p := range map[string]**person{"amir": &amir, "bea": &bea, "cleo": &cleo} {
			*p = d.invite(t, call{as: d.admin, stepUp: true}, name, in(prod, access.RoleApprover), in(prod, access.RoleViewer))
			d.token(t, lead, *p)
		}
		d.refused(t, call{method: http.MethodPost, path: "/api/v1/access/tokens", as: d.admin, stepUp: true, in: map[string]string{"user": "bea"}}, "RZ-CP-007")
		key := gitserver.NewSigningKey(t)
		dev = &author{name: "Amir <amir@example.com>", key: key}
		d.do(t, call{
			method: http.MethodPost, path: "/api/v1/access/users/amir/signing-keys", as: d.admin, stepUp: true,
			in: map[string]string{"publicKey": key.Public()}, want: http.StatusCreated,
		}, nil)

		start := files(version("1"))
		start[environments] = environment(staging, "{}") + environment(prod, "{promotion: {from: staging, requireApproval: true}}")
		start[clusters] = cluster(stagingCell, staging, withCanary) + cluster(euWest, prod, atOnce)
		commit := repo.push(t, "The shop", start)
		first := d.revision(t, staging, commit)
		// The Environments differ in nothing yet: their Revisions are one.
		if next := d.revision(t, prod, commit); next != first {
			t.Errorf("one commit without an overlay builds to %s in staging and %s in prod", first, next)
		}
		// A Cluster without a Node completes a Rollout at once.
		d.reaches(t, brisk, stagingCell, first, complete)
		stage = d.node(t, place{cluster: stagingCell, net: cell})
		live = d.node(t, place{cluster: euWest, net: cell})
		r.serves(t, realTime, first, stage)
		r.answers(t, shop.key, "1", stage)

		// Nobody signed the commit, so prod waits for two approvers.
		if p := d.promotes(t, prod, first, awaitingApproval); p.Needs != 2 {
			t.Errorf("an unsigned commit waits as %+v, want for two approvals", p)
		}
		waits := func() error {
			doc, status, err := live.Readyz(t.Context())
			if err == nil && (status != http.StatusServiceUnavailable || len(doc.Reasons) != 1 || doc.Reasons[0].Reason != adminapi.ReasonNoRevision) {
				err = fmt.Errorf("it answers %d %+v", status, doc)
			}
			return err
		}
		r.until(t, realTime, "the prod Node has no Revision", waits)
		contains(t, "ruralz rollout approve", approves(t, bea, first, 0).Stdout, awaitingApproval, "1 of 2 approvals")
		keeps(t, time.Minute, first, awaitingApproval)
		if err := waits(); err != nil {
			t.Errorf("one approval of two changed the prod Node: %v", err)
		}
		approves(t, cleo, first, 0)
		delivers(t, first, "1")
	})

	step(t, "a commit reaches prod through staging and an approver", func(t *testing.T) {
		staged, next := passes(t, "2")
		if staged != next {
			t.Errorf("one commit without an overlay builds to %s in staging and %s in prod", staged, next)
		}
		keeps(t, 2*time.Minute, next, awaitingApproval)
		// Its author may not approve it, nor anyone without a code.
		contains(t, "ruralz rollout approve by the author", approves(t, amir, next, 2).Stderr, "RZ-CP-007")
		contains(t, "ruralz rollout approve without a code", bea.ruralz(t, command{args: []string{"rollout", "approve", "--env", prod, "--digest", next}, want: 2}).Stderr, "TOTP")
		used := topology.Answer{Prompt: codePrompt, Type: func() (string, error) { return bea.used, nil }}
		contains(t, "ruralz rollout approve with a code used before", bea.ruralz(t, command{
			args: []string{"rollout", "approve", "--env", prod, "--digest", next}, typed: []topology.Answer{used}, want: 2,
		}).Stderr, "RZ-CP-007")
		keeps(t, 30*time.Second, next, awaitingApproval)
		// On a terminal, an approver approves what the command shows.
		res := bea.ruralz(t, command{args: []string{"rollout", "approve", "--env", prod}, typed: []topology.Answer{bea.typesCode()}})
		contains(t, "ruralz rollout approve on a terminal", res.Stderr, next, "amir", euWest)
		delivers(t, next, "2")
	})

	step(t, "each Environment renders the commit with its overlay", func(t *testing.T) {
		overlay = true
		staged, next := passes(t, "3")
		if staged == next {
			t.Errorf("staging and prod render an overlay of prod alike, to %s", next)
		}
		approves(t, bea, next, 0)
		delivers(t, next, "3 in prod")
	})

	step(t, "a release that fails in staging", func(t *testing.T) {
		down, err := r.StartMockUpstream(mockup.Config{Name: "down", Listen: cell.Addr() + ":0", LogSize: 1 << 18, Behavior: mockup.Behavior{Status: http.StatusInternalServerError}})
		if err != nil {
			t.Fatal(err)
		}
		v := version("4")
		v.upstream = down.Addr()
		l := r.startLoad(t, shop.key, stage, live)
		commit := repo.pushAs(t, dev, "Release 4, whose Upstream fails", files(v))
		staged, next := d.revision(t, staging, commit), d.revision(t, prod, commit)
		o := d.reaches(t, brisk, stagingCell, staged, rolledBack)
		if o.Reason == "" {
			t.Errorf("the Rollout ended as %+v, without a reason", o)
		}
		l.end(t)
		r.answers(t, shop.key, "3", stage)
		// Its prod Revision exists, and nobody can have it delivered.
		keeps(t, 3*time.Minute, next, "")
		contains(t, "ruralz rollout approve of a release that failed", bea.ruralz(t, command{
			args: []string{"rollout", "approve", "--env", prod, "--digest", next}, want: 2,
		}).Stderr, "no promotion to Environment prod awaits approval")
		r.answers(t, shop.key, last, live)
	})

	step(t, "a release that an approver rejects", func(t *testing.T) {
		_, next := passes(t, "5")
		res := cleo.ruralz(t, command{args: []string{"rollout", "reject", "--env", prod, "--reason", "not before the weekend"}, typed: []topology.Answer{yes()}})
		contains(t, "ruralz rollout reject", res.Stdout, rejected, "not before the weekend")
		keeps(t, 2*time.Minute, next, rejected)
		r.answers(t, shop.key, last, live)
	})

	step(t, "the next release", func(t *testing.T) {
		_, next := passes(t, "6")
		approves(t, cleo, next, 0)
		delivers(t, next, "6 in prod")
	})

	step(t, "ruralz bundle push past the approvers", func(t *testing.T) {
		editor := d.person(t, "ed", in(prod, access.RoleEditor))
		dir := filepath.Dir(r.file(t, "people/ed/bundle/ruralz.yaml", []byte(version("pushed").bundle())))
		res := editor.ruralz(t, command{args: []string{"bundle", "push", dir, "--env", prod}, want: 2})
		contains(t, "ruralz bundle push to an Environment that requires approval", res.Stderr, "RZ-CP-005")
		r.answers(t, shop.key, last, live)
	})
}
