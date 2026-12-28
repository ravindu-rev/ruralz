// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration && linux

package topologies_test

import (
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/testkit/topology"
)

// team is one of the teams that share a Ruralz Control: its Environment and
// Cluster, where its Bundle lies, and the Node that serves it.
type team struct {
	d            *deployment
	env, cluster string
	repo         *repository
	// file is the path of its Bundle in the repository.
	file string
	// release is what it releases, at the version it released last.
	release release
	node    *topology.Node
	// served is the Revision its Cluster runs.
	served string
}

// pushes commits the Bundle of a release and returns the commit.
func (m *team) pushes(t *testing.T, v release) string {
	t.Helper()
	return m.repo.push(t, "Release "+v.version+" of "+m.env, map[string]string{m.file: v.bundle()})
}

// releases takes the next version from a commit to the team's Node.
func (m *team) releases(t *testing.T, version string) {
	t.Helper()
	m.release.version = version
	next := m.d.revision(t, m.env, m.pushes(t, m.release))
	m.d.reaches(t, brisk, m.cluster, next, complete)
	m.d.r.serves(t, realTime, next, m.node)
	m.d.r.answers(t, m.release.key, version, m.node)
	m.served = next
}

// history is what Ruralz Control did for a team.
type history struct {
	builds   []built
	rollouts []rollout
}

func (m *team) history(t *testing.T) history {
	t.Helper()
	builds, err := m.d.builds(t.Context(), m.env)
	if err != nil {
		t.Fatal(err)
	}
	rollouts, err := m.d.rollouts(t.Context(), m.cluster)
	if err != nil {
		t.Fatal(err)
	}
	return history{builds, rollouts}
}

// untouched checks that nothing was built or rolled out for the team since
// was, and that its Node serves what it served.
func (m *team) untouched(t *testing.T, was history) {
	t.Helper()
	if is := m.history(t); !slices.Equal(is.builds, was.builds) || !slices.Equal(is.rollouts, was.rollouts) {
		t.Errorf("the commit of the other team changed Environment %s from %+v to %+v", m.env, was, is)
	}
	m.d.r.serves(t, held, m.served, m.node)
	m.d.r.answers(t, m.release.key, m.release.version, m.node)
}

// TestT7 is a Ruralz Control that two teams share
// (docs/operations/01-deployment-topologies.md "T7 and T8: per-team and
// multi-cluster"): the repository with control/ holds the default Bundle,
// that of the first team, and the second team's lies in a directory of a
// repository of its own, bound to its Environment. Each team has a Cluster,
// its own pace and its own people.
func TestT7(t *testing.T) {
	set, ok := scenario(t, 10*time.Minute)
	if !ok {
		return
	}
	r := newRig(t, set, 2*time.Hour)
	cell := r.network(t, "cell")
	f := newForge(t, r, cell.Addr())
	d := newDeployment(t, r, "control", cell, f.settings(t, "platform.git",
		binding{environment: "payments", repository: "payments.git", branch: "release", directory: "deploy/gateway"}))
	platform := f.repository(d, "platform.git", "main")
	shop := &team{
		d: d, env: "shop", cluster: "shop-eu-west", repo: platform, file: "bundle/ruralz.yaml",
		release: release{upstream: r.upstream(t, cell, "shop").Addr(), key: r.Canary(), version: "1"},
	}
	payments := &team{
		d: d, env: "payments", cluster: "payments-eu-west", repo: f.repository(d, "payments.git", "release"), file: "deploy/gateway/ruralz.yaml",
		release: release{upstream: r.upstream(t, cell, "payments").Addr(), key: r.Canary(), version: "1"},
	}
	teams := []*team{shop, payments}
	clusters := func(payments string) string {
		return cluster("shop-eu-west", "shop", atOnce) + cluster("payments-eu-west", "payments", payments)
	}

	step(t, "two Bundles, two Clusters", func(t *testing.T) {
		d.bootstrap(t, 1)
		commits := map[*team]string{payments: payments.pushes(t, payments.release)}
		commits[shop] = platform.push(t, "The platform", map[string]string{
			shop.file:                   shop.release.bundle(),
			"control/environments.yaml": environment("shop", "{}") + environment("payments", "{}"),
			"control/clusters.yaml":     clusters(atOnce),
		})
		for _, m := range teams {
			m.served = d.revision(t, m.env, commits[m])
			m.node = d.node(t, place{cluster: m.cluster, net: cell})
		}
		for _, m := range teams {
			// Its first Rollout ends here, so that a later step finds
			// in its history only what the commits since then did.
			d.reaches(t, brisk, m.cluster, m.served, complete)
			r.serves(t, realTime, m.served, m.node)
			r.answers(t, m.release.key, "1", m.node)
			// The one commit it has is that of its own Bundle.
			if h := m.history(t); len(h.builds) != 1 || h.builds[0].Source.Ref != commits[m] {
				t.Errorf("Environment %s has the builds %+v, want one, of %s", m.env, h.builds, commits[m])
			}
		}
		// Neither team's Node knows the Consumer of the other.
		r.refuses(t, payments.release.key, "RZ-AUTH-002", shop.node)
		r.refuses(t, shop.release.key, "RZ-AUTH-002", payments.node)
	})

	step(t, "a commit rolls out to the Cluster of its team", func(t *testing.T) {
		was := payments.history(t)
		shop.releases(t, "2")
		payments.untouched(t, was)
		was = shop.history(t)
		payments.releases(t, "2")
		shop.untouched(t, was)
	})

	step(t, "a broken commit stops its team alone", func(t *testing.T) {
		for i, m := range teams {
			other := teams[1-i]
			b := d.build(t, m.env, m.repo.push(t, "A Route to an Upstream that is gone", map[string]string{m.file: m.release.broken()}))
			if b.Code != brokenCode {
				t.Errorf("the broken commit of %s builds as %+v, want %s", m.env, b, brokenCode)
			}
			was := m.history(t)
			other.releases(t, fmt.Sprint(3+i))
			m.untouched(t, was)
			m.releases(t, fmt.Sprint(3+i)) // the fix
		}
	})

	step(t, "ruralz bundle push", func(t *testing.T) {
		editor := d.person(t, "pia", in(payments.env, access.RoleEditor))
		pushes := func(bundle, env string, want int) topology.CommandResult {
			t.Helper()
			dir := filepath.Dir(r.file(t, "people/pia/bundle/ruralz.yaml", []byte(bundle)))
			return editor.ruralz(t, command{args: []string{"bundle", "push", dir, "--env", env}, want: want})
		}
		v := payments.release
		v.version = "pushed"
		was := shop.history(t)
		printed := strings.Fields(pushes(v.bundle(), payments.env, 0).Stdout)
		if len(printed) != 2 || printed[0] != topology.DisplayRevision(printed[1]) {
			t.Fatalf("ruralz bundle push printed %q, want a Revision and its digest", printed)
		}
		d.reaches(t, brisk, payments.cluster, printed[1], complete)
		r.serves(t, realTime, printed[1], payments.node)
		r.answers(t, v.key, "pushed", payments.node)
		payments.served, payments.release = printed[1], v
		shop.untouched(t, was)

		// A Bundle the command finds invalid is not sent, and one that
		// only the online checks of Ruralz Control refuse changes
		// nothing either: this registry is not on its allowlist.
		rollouts := payments.history(t).rollouts
		contains(t, "ruralz bundle push of an invalid Bundle", pushes(v.broken(), payments.env, 1).Stderr, brokenCode)
		v.version, v.plugin = "with a Plugin", "registry.example.com/acme/block:1.0.0@sha256:"+strings.Repeat("0", 64)
		contains(t, "ruralz bundle push of a Bundle with a Plugin of another registry", pushes(v.bundle(), payments.env, 1).Stderr, "RZ-CFG-028")
		if is := payments.history(t).rollouts; !slices.Equal(is, rollouts) {
			t.Errorf("an invalid Bundle was rolled out: %+v", is)
		}
		// Nor does the editor of one team push to the other.
		contains(t, "ruralz bundle push to the other team", pushes(payments.release.bundle(), shop.env, 2).Stderr, "RZ-CP-007")
		shop.untouched(t, was)

		// The next commit returns the Cluster to what Git holds.
		payments.releases(t, "5")
	})

	step(t, "an operator acts for one team", func(t *testing.T) {
		mine := d.person(t, "petra", in(payments.env, access.RoleOperator))
		other := d.person(t, "sam", in(shop.env, access.RoleOperator))
		// The payments team takes its next releases with a canary; the
		// shop's Bundle is what it was, and so is its Revision.
		platform.push(t, "A canary for payments", map[string]string{"control/clusters.yaml": clusters("{strategy: canary, canary: {percent: 10, bake: 30m}}")})
		r.until(t, realTime, "the plan of "+payments.cluster+" is a canary", func() error {
			var c struct {
				Spec struct {
					Rollout struct {
						Strategy string `json:"strategy"`
					} `json:"rollout"`
				} `json:"spec"`
			}
			_, err := d.ask(t.Context(), call{method: http.MethodGet, path: "/api/v1/clusters/" + payments.cluster, as: d.admin}, &c)
			if err == nil && c.Spec.Rollout.Strategy != canary {
				err = fmt.Errorf("it is %+v", c)
			}
			return err
		})
		v := payments.release
		v.version = "6"
		next := d.revision(t, payments.env, payments.pushes(t, v))
		o := d.reaches(t, realTime, payments.cluster, next, canary)
		r.oneServes(t, realTime, next, payments.node)

		denied := func(args ...string) {
			t.Helper()
			res := other.ruralz(t, command{args: args, want: 2})
			contains(t, strings.Join(args, " "), res.Stderr, "RZ-CP-007")
		}
		denied("rollout", "status", o.ID)
		denied("rollout", "pause", o.ID)
		denied("rollout", "rollback", o.ID)
		if o = d.reaches(t, realTime, payments.cluster, next, canary); o.Reason != "" {
			t.Errorf("a refused operator changed the Rollout to %+v", o)
		}
		contains(t, "ruralz rollout pause", mine.runs(t, "rollout", "pause", o.ID), "rollout "+o.ID+" paused")
		contains(t, "ruralz rollout resume", mine.runs(t, "rollout", "resume", o.ID), "rollout "+o.ID+" "+canary)
		mine.runs(t, "rollout", "rollback", o.ID)
		d.reaches(t, brisk, payments.cluster, next, rolledBack)
		r.serves(t, realTime, payments.served, payments.node)
		r.answers(t, payments.release.key, "5", payments.node)

		// A start asks for a code first, whoever asks.
		before := shop.history(t)
		res := mine.ruralz(t, command{
			args: []string{"rollout", "start", "--cluster", shop.cluster, "--revision", before.rollouts[1].Digest}, typed: []topology.Answer{mine.typesCode()}, want: 2,
		})
		contains(t, "ruralz rollout start in the other team's Cluster", res.Stderr, "RZ-CP-007")
		shop.untouched(t, before)

		// Each sees the Nodes of their own team.
		for _, who := range []struct {
			*person
			sees, not *team
		}{{mine, payments, shop}, {other, shop, payments}} {
			list := who.runs(t, "node", "list")
			contains(t, "ruralz node list of "+who.name, list, nodeID(t, who.sees.node))
			if strings.Contains(list, nodeID(t, who.not.node)) {
				t.Errorf("ruralz node list shows %s the Node of the other team:\n%s", who.name, list)
			}
		}
	})
}
