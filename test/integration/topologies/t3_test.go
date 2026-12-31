// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration && linux

package topologies_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/testkit/faultproxy"
	"github.com/ravindu-rev/ruralz/internal/testkit/topology"
)

// The Environments of the scenarios, and the Cluster of T3.
const (
	prod    = "prod"
	staging = "staging"
	euWest  = "prod-eu-west"
)

// TestT3 is a Cluster of Nodes managed by Ruralz Control
// (docs/operations/01-deployment-topologies.md "T3: Cluster of Nodes
// managed by Ruralz Control"): three replicas and three Nodes, a redis State
// Store, a Git repository and an OCI registry, brought up in the documented
// order and taken through Rollouts, the loss of the leader and an outage of
// Ruralz Control while clients send requests.
func TestT3(t *testing.T) {
	set, ok := scenario(t, 14*time.Minute)
	if !ok {
		return
	}
	r := newRig(t, set, 3*time.Hour)
	cell := r.network(t, "cell")
	up := r.upstream(t, cell, "shop")
	f := newForge(t, r, cell.Addr())
	g := newRegistry(t, r, cell)
	d := newDeployment(t, r, "control", cell, f.settings(t, "shop.git")+g.settings(t))
	repo := f.repository(d, "shop.git", "main")

	key := r.Canary()
	release := func(version string) release { return release{upstream: up.Addr(), key: key, version: version} }
	var (
		nodes    []*topology.Node
		operator *person
		first    string // the first Revision
		served   string // the Revision the Cluster runs
		control  string // the one address that these Nodes dial
	)
	// balancer starts an L4 balancer over the replicas, and returns it with the
	// address at which a Node dials it.
	balancer := func(t *testing.T, port int) (*faultproxy.Proxy, string) {
		t.Helper()
		addrs := make([]string, 0, len(d.replicas))
		for _, c := range d.replicas {
			addrs = append(addrs, c.StreamAddr())
		}
		b, err := cell.StartBalancer(port, addrs[0], addrs[1:]...)
		if err != nil {
			t.Fatal(err)
		}
		return b, net.JoinHostPort(cell.Addr(), strconv.Itoa(port))
	}
	newNode := func(t *testing.T, control, token string) *topology.Node {
		t.Helper()
		return d.node(t, place{
			cluster: euWest, net: cell, store: "cell", control: control, token: token,
			env: []string{"GOMEMLIMIT=11981MiB"}, // what its Plugins and buffers may take
		})
	}

	step(t, "bootstrap", func(t *testing.T) {
		step(t, "1 State Store", func(*testing.T) { r.StartStateStore("cell", topology.StateStoreOptions{}) })
		step(t, "2 first replica", d.first)
		step(t, "3 first administrators and anchor set", func(t *testing.T) {
			d.administrators(t)
			d.anchor(t)
		})
		step(t, "4 more replicas", func(t *testing.T) {
			d.join(t)
			d.join(t)
			d.voters(t, 3)
			_, control = balancer(t, topology.PortStream)
		})
		step(t, "5 Environments and Clusters", func(t *testing.T) {
			v := release("1")
			v.plugin = g.plugin(t)
			commit := repo.push(t, "The shop", map[string]string{
				"bundle/ruralz.yaml":        v.bundle(),
				"control/environments.yaml": environment(prod, "{}"),
				"control/clusters.yaml":     cluster(euWest, prod, withCanary),
			})
			first = d.revision(t, prod, commit)
		})
		step(t, "6 and 7 Enrollment token and Node start", func(t *testing.T) {
			for range 3 {
				nodes = append(nodes, newNode(t, control, ""))
			}
		})
		step(t, "8 first delivery", func(t *testing.T) {
			r.serves(t, realTime, first, nodes...)
			r.answers(t, key, "1", nodes...)
			r.lastKnownGood(t, brisk, first, nodes...)
			served = first
			r.blocks(t, key, nodes...) // its Plugin came through Ruralz Control
			list := d.admin.runs(t, "node", "list", "--cluster", euWest)
			for _, n := range nodes {
				contains(t, "ruralz node list", list, nodeID(t, n))
			}
			if got := strings.Count(list, "connected  "+topology.DisplayRevision(first)); got != 3 {
				t.Errorf("ruralz node list shows %d Nodes that run %s:\n%s", got, topology.DisplayRevision(first), list)
			}
		})
	})

	step(t, "an operator of the Environment", func(t *testing.T) {
		operator = d.person(t, "olivia", in(prod, access.RoleOperator))
	})

	step(t, "a limit of the whole Cluster", func(t *testing.T) {
		admitted := 0
		for _, n := range nodes {
			admitted += r.admits(t, n, limitedPath, key, sharedLimit/2)
		}
		// At once: the burst, which is the limit, and the request that
		// the time of one makes room for.
		if admitted != sharedLimit+1 {
			t.Errorf("three Nodes admit %d of %d requests at once, want the limit they share, %d and one", admitted, 3*sharedLimit/2, sharedLimit)
		}
	})

	step(t, "no Node count yet", func(t *testing.T) {
		// Each Node says that it derives its ceilings without a count,
		// and admits a hundredth of a limit, one request at least, while
		// the State Store is away.
		r.degrades(t, realTime, []string{nodeCountUnknown}, nodes...)
		r.store(t, true, nodes...)
		r.failsOpen(t, key, 1, nodes...)
		r.store(t, false, nodes...)
		r.counts(t, key, nodes...)
		r.degrades(t, realTime, []string{nodeCountUnknown}, nodes...)
	})

	step(t, "a commit rolls out", func(t *testing.T) {
		l := r.startLoad(t, key, nodes...)
		d.knows(t, brisk, euWest, nodes...)
		commit := repo.push(t, "Release 2", map[string]string{"bundle/ruralz.yaml": release("2").bundle()})
		next := d.revision(t, prod, commit)
		o := d.reaches(t, realTime, euWest, next, canary)
		followed := operator.follows(t, o.ID)

		// One Node of three is the canary; the others wait for it.
		r.until(t, brisk, "the canary serves "+next, func() error {
			if on := r.running(t, next, nodes...); len(on) != 1 {
				return fmt.Errorf("%d Nodes serve it", len(on))
			}
			return nil
		})
		contains(t, "ruralz rollout status during the canary", operator.runs(t, "rollout", "status", euWest), o.ID, topology.DisplayRevision(next), "canary")
		list := operator.runs(t, "node", "list", "--cluster", euWest)
		if on, before := strings.Count(list, topology.DisplayRevision(next)+" "), strings.Count(list, "connected  "+topology.DisplayRevision(served)); on > 1 || before < 2 {
			t.Errorf("ruralz node list during the canary shows %d Nodes on %s and %d on %s:\n%s", on, topology.DisplayRevision(next), before, topology.DisplayRevision(served), list)
		}

		o = d.reaches(t, brisk, euWest, next, complete)
		if o.Nodes != 3 || o.Batches < 2 || o.Dispatched != o.Batches {
			t.Errorf("the Rollout ended as %+v, want 3 Nodes in a canary and further batches", o)
		}
		l.stop(t)
		r.serves(t, realTime, next, nodes...)
		r.answers(t, key, "2", nodes...)
		r.lastKnownGood(t, brisk, next, nodes...)
		served = next
		if res := followed(); res.Code != 0 {
			t.Errorf("ruralz rollout status --wait: %v; want exit code 0", res)
		} else {
			contains(t, "ruralz rollout status --wait", res.Stdout, complete)
		}
		var status struct {
			State string `json:"state"`
		}
		out := operator.runs(t, "rollout", "status", o.ID, "--output", "json")
		if err := json.Unmarshal([]byte(out), &status); err != nil || status.State != complete {
			t.Errorf("ruralz rollout status --output json = %s, %v", out, err)
		}
	})

	step(t, "the leader dies during a Rollout", func(t *testing.T) {
		l := r.startLoad(t, key, nodes...)
		commit := repo.push(t, "Release 3", map[string]string{"bundle/ruralz.yaml": release("3").bundle()})
		next := d.revision(t, prod, commit)
		d.reaches(t, brisk, euWest, next, canary)
		dead := d.voters(t, 3)
		if err := dead.Kill(); err != nil {
			t.Fatal(err)
		}
		if leader := d.voters(t, 3); leader == dead {
			t.Errorf("%s leads after it was killed", leader.Name())
		}
		d.reaches(t, brisk, euWest, next, complete)
		l.stop(t)
		r.serves(t, realTime, next, nodes...)
		served = next
		d.serve(t, dead)
		d.voters(t, 3)
	})

	step(t, "ruralz rollout rollback", func(t *testing.T) {
		l := r.startLoad(t, key, nodes...)
		commit := repo.push(t, "Release 4", map[string]string{"bundle/ruralz.yaml": release("4").bundle()})
		next := d.revision(t, prod, commit)
		o := d.reaches(t, brisk, euWest, next, canary)
		r.oneServes(t, realTime, next, nodes...)
		operator.runs(t, "rollout", "rollback", o.ID)
		o = d.reaches(t, brisk, euWest, next, rolledBack)
		if o.Previous != served {
			t.Errorf("the Rollout returned the Cluster to %s, want %s", o.Previous, served)
		}
		l.stop(t)
		r.serves(t, realTime, served, nodes...)
		r.answers(t, key, "3", nodes...)
		contains(t, "ruralz rollout status after the rollback", operator.runs(t, "rollout", "status", o.ID), rolledBack)
	})

	step(t, "the Node count", func(t *testing.T) {
		// It counts a Node that stayed connected for ten minutes.
		d.publishes(t, 3, nodes...)
		r.degrades(t, realTime, nil, nodes...)
		// Three Nodes admit up to twice the limit between them while they
		// cannot ask the State Store.
		r.store(t, true, nodes...)
		r.failsOpen(t, key, 2*sharedLimit/3, nodes...)
		r.degrades(t, realTime, []string{breakerOpen}, nodes...)
		r.store(t, false, nodes...)
		r.counts(t, key, nodes...)
		r.degrades(t, realTime, nil, nodes...)
	})

	step(t, "an outage of Ruralz Control", func(t *testing.T) {
		l := r.startLoad(t, key, nodes...)
		token := d.nodeToken(t, euWest) // for a Node that is about to be added
		for _, c := range d.replicas {
			ends(t, func() (int, error) { return c.Stop(t.Context()) })
		}

		// P3: every Node keeps serving, ready, and says that it is
		// detached.
		r.degrades(t, fast, []string{detached, revocationGap}, nodes...)
		for _, n := range nodes {
			m, err := metrics(t.Context(), n)
			if err != nil {
				t.Fatal(err)
			}
			if v, err := gauge(m, detachedSeconds); err != nil || v <= 0 {
				t.Errorf("%s has %s %v, %v", n.Name(), detachedSeconds, v, err)
			}
		}
		r.serves(t, realTime, served, nodes...)

		// A restarted Node waits 5 s for a delivery, then boots its
		// Last-Known-Good, with the Node count it held.
		restarted := nodes[0]
		l.over(t, nodes[1])
		ends(t, func() (int, error) { return restarted.Stop(t.Context()) })
		r.bootsDetached(t, served, restarted)
		r.answers(t, key, "3", restarted)
		r.degrades(t, realTime, []string{detached, lkgBoot, revocationGap}, restarted)
		l.over(t, nodes...)

		// A new Node, in the place of one whose machine goes, has nothing
		// to boot: it stays not ready. It dials a balancer of its own, which
		// lets no one through yet.
		gone := nodes[2]
		nodes = nodes[:2]
		l.over(t, nodes...)
		ends(t, func() (int, error) { return gone.Stop(t.Context()) })
		path, addr := balancer(t, topology.PortStream+10000)
		goes(t, true, path)
		added := newNode(t, addr, token)
		notReady := func() error { return unconfigured(t, added) }
		r.until(t, realTime, added.Name()+" says that it has no Revision", notReady)
		r.stays(t, 2*time.Minute, added.Name()+" has no Revision", notReady)

		// The State Store goes too: the last Node count bounds what each
		// Node admits, and nothing else changes.
		r.store(t, true, nodes...)
		r.failsOpen(t, key, 2*sharedLimit/3, nodes...)
		r.degrades(t, realTime, []string{detached, revocationGap, breakerOpen}, nodes[1])
		r.serves(t, realTime, served, nodes...)
		r.answers(t, key, "3", nodes...)
		r.store(t, false, nodes...)
		r.counts(t, key, nodes...)
		r.degrades(t, realTime, []string{detached, revocationGap}, nodes[1])
		r.serves(t, realTime, served, nodes...)
		if got := r.admits(t, nodes[1], limitedPath, key, 10); got != 0 {
			t.Errorf("the State Store came back without what it counted: %d requests past the limit are admitted", got)
		}

		// A commit of the outage, which also has the Cluster take
		// each Revision at once from now on.
		commit := repo.commit(t, nil, "Release 5", map[string]string{
			"bundle/ruralz.yaml":    release("5").bundle(),
			"control/clusters.yaml": cluster(euWest, prod, atOnce),
		})

		// The replicas return, and everyone catches up.
		d.serve(t, d.replicas...)
		d.voters(t, 3)
		d.security.runs(t, "node", "revoke", nodeID(t, gone)) // or a Rollout waits for it
		// The count drops to the two that stayed once the replicas have been
		// back for five minutes, which start over with each report that comes
		// late on a busy machine. The new Node would count ten minutes after it
		// connected, and so could hide the drop: it connects afterwards.
		d.publishes(t, 2, nodes...)
		goes(t, false, path)
		r.attached(t, brisk, added)
		nodes = append(nodes, added)
		next := d.revision(t, prod, commit)
		d.reaches(t, fast, euWest, next, complete)
		r.serves(t, realTime, next, nodes...)
		r.answers(t, key, "5", nodes...)
		r.degrades(t, brisk, nil, nodes[:2]...)
		served = next
		l.stop(t)
	})

	step(t, "a memory State Store on several Nodes", func(t *testing.T) {
		v := release("6")
		v.driver = "memory"
		next := d.revision(t, prod, repo.push(t, "Release 6, without the State Store", map[string]string{"bundle/ruralz.yaml": v.bundle()}))
		d.reaches(t, brisk, euWest, next, complete)
		r.serves(t, realTime, next, nodes...)
		r.degrades(t, brisk, []string{memoryMultiNode}, nodes...)
		// Every Node counts for itself, up to the ceiling that the three
		// Nodes, all counted by now, leave it.
		d.publishes(t, 3, nodes...)
		r.atMinute(t, func() {
			for _, n := range nodes {
				if got, want := r.admits(t, n, burstPath, key, 2*sharedLimit), 2*sharedLimit/3; got != want {
					t.Errorf("%s admits %d requests of a limit of %d on its own, want its ceiling %d", n.Name(), got, sharedLimit, want)
				}
			}
		})
	})

	step(t, "a revert of a complete Rollout", func(t *testing.T) {
		// It asks for a code of the operator's authenticator.
		id := strings.TrimSpace(operator.ruralz(t, command{
			args: []string{"rollout", "start", "--cluster", euWest, "--revision", served}, typed: []topology.Answer{operator.typesCode()},
		}).Stdout)
		// The Cluster had a Rollout of this Revision before, and that is
		// all a replica knows which has not heard of the new one yet.
		r.until(t, brisk, "the Rollout "+id+", which ruralz rollout start printed, is the newest and complete", func() error {
			list, err := d.rollouts(t.Context(), euWest)
			if err == nil && (len(list) == 0 || list[0].ID != id || list[0].Digest != served || list[0].State != complete) {
				err = fmt.Errorf("the Rollouts are %+v", list)
			}
			return err
		})
		r.serves(t, realTime, served, nodes...)
		r.degrades(t, brisk, nil, nodes...)
	})

	step(t, "ruralz node revoke", func(t *testing.T) {
		// It ends the Control Stream of a Node, and no request.
		revoked := nodes[2]
		id := nodeID(t, revoked)
		contains(t, "ruralz node revoke", d.security.runs(t, "node", "revoke", id), "node "+id+" of Cluster "+euWest+" is revoked since")
		r.degrades(t, fast, []string{detached, revocationGap}, revoked)
		r.answers(t, key, "5", revoked)
		contains(t, "ruralz node list after the revocation", d.security.runs(t, "node", "list"), id+"  "+euWest+"  revoked")
	})

	step(t, "the first replica leaves", func(t *testing.T) {
		ends(t, func() (int, error) { return d.replicas[0].Stop(t.Context()) })
		if leader := d.voters(t, 3); leader == d.replicas[0] {
			t.Error("a stopped replica leads")
		}
	})
}

// running returns the Nodes that serve the Revision digest now.
func (r *rig) running(t *testing.T, digest string, nodes ...*topology.Node) []*topology.Node {
	t.Helper()
	return slices.DeleteFunc(slices.Clone(nodes), func(n *topology.Node) bool {
		doc, status, err := n.Readyz(t.Context())
		return err != nil || status != http.StatusOK || doc.Revision != topology.DisplayRevision(digest)
	})
}

// follows runs ruralz rollout status --wait beside the test, and returns a
// function that waits for its end.
func (p *person) follows(t *testing.T, id string) func() topology.CommandResult {
	t.Helper()
	from := p.d.serving()
	type ended struct {
		res topology.CommandResult
		err error
	}
	done := make(chan ended, 1)
	ctx, cancel := context.WithTimeout(context.Background(), waitLimit)
	go func() {
		res, err := p.d.r.Ruralz(ctx, topology.Command{Args: []string{
			"rollout", "status", id, "--wait", "--control", from.API(), "--token-file", p.tokenFile, "--ca-file", from.CAFile(),
		}})
		done <- ended{res, err}
	}()
	t.Cleanup(cancel)
	return func() topology.CommandResult {
		t.Helper()
		e := <-done
		if e.err != nil {
			t.Fatal(e.err)
		}
		return e.res
	}
}
