// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration && linux

package topologies_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"slices"
	"syscall"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/controlstoretest/postgresserver"
	"github.com/ravindu-rev/ruralz/internal/testkit/faultproxy"
	"github.com/ravindu-rev/ruralz/internal/testkit/promtext"
	"github.com/ravindu-rev/ruralz/internal/testkit/topology"
)

// envDatabase hands the run of a scenario in its namespaces the Unix socket of
// its PostgreSQL server, which runs outside of them: PostgreSQL does not run as
// the root that the scenario is there.
const envDatabase = "RURALZ_TOPOLOGIES_DATABASE"

// TestRegionalRelay is a Region of T9 whose Nodes dial a regional relay
// (docs/operations/01-deployment-topologies.md "A second Region on VMs"), behind a
// home Region with its Control Store in Raft.
func TestRegionalRelay(t *testing.T) { secondRegion(t, false) }

// TestRegionalRelayOnPostgres is TestRegionalRelay behind a home Region with its
// Control Store in PostgreSQL, whose replicas open port 8092 for relays alone.
func TestRegionalRelayOnPostgres(t *testing.T) { secondRegion(t, true) }

// secondRegion has two networks without a route to one another: the home Region's
// replicas are in one, and in the other are the relay, its Nodes, their State Store
// and their Upstream. What joins them are two addresses in the second one, as
// balancers that pass TCP through have them: one leads to port 8092 of the replicas,
// for the relay, and one to their port 8091, the second address of the Nodes. The
// forge and the registry are in a third network, which the replicas and the relay
// reach and the Nodes do not.
func secondRegion(t *testing.T, onDatabase bool) {
	set, ok := previewed(t, controlstore.RelayMilestone(), 12*time.Minute, func() []string {
		if !onDatabase {
			return nil
		}
		s := postgresserver.Start(t, postgresserver.Process, postgresserver.Options{})
		return []string{envDatabase + "=" + s.Socket()}
	})
	if !ok {
		return
	}
	r := newRig(t, set, time.Hour)
	home, region, tools := r.network(t, "home"), r.network(t, "region"), r.network(t, "tools")
	up := r.upstream(t, region, "shop")
	f, g := newForge(t, r, tools.Addr()), newRegistry(t, r, tools)
	settings := f.settings(t, "shop.git") + g.settings(t)
	replicas := 3
	if onDatabase {
		settings += r.database(t, home, os.Getenv(envDatabase))
		replicas = 2
	}
	d := newDeployment(t, r, "home", home, settings)
	d.tools = tools
	repo := f.repository(d, "shop.git", "main")
	image := g.plugin(t)

	key, lost := r.Canary(), r.Canary()
	// releases commits a release and returns its Revision.
	releases := func(t *testing.T, version, plan string) string {
		t.Helper()
		v := release{upstream: up.Addr(), key: key, second: lost, version: version, plugin: image}
		return d.revision(t, prod, repo.push(t, "Release "+version, map[string]string{
			"bundle/ruralz.yaml":        v.bundle(),
			"control/environments.yaml": environment(prod, "{}"),
			"control/clusters.yaml":     cluster(euWest, prod, plan),
		}))
	}

	var (
		relay *topology.Replica
		nodes []*topology.Node
		// peers and streams lead to ports 8092 and 8091 of the replicas.
		peers, streams *faultproxy.Proxy
	)
	// through waits until both Nodes have their Control Stream with one of by.
	through := func(t *testing.T, factor time.Duration, what string, by ...*topology.Replica) {
		t.Helper()
		r.until(t, factor, "both Nodes have their Control Stream with "+what, func() error {
			var connected float64
			for _, c := range by {
				m, err := metrics(t.Context(), c)
				if err != nil {
					return err
				}
				connected += m.Sum("ruralz_control_connected_nodes", promtext.L("cluster", euWest))
			}
			if connected != float64(len(nodes)) {
				return fmt.Errorf("it is %v of them", connected)
			}
			return nil
		})
		r.attached(t, factor, nodes...)
	}

	step(t, "the home Region", func(t *testing.T) {
		if onDatabase {
			d.first(t)
			d.administrators(t)
			d.anchor(t)
			d.serve(t, d.replica(t, true)) // without a join
			d.voters(t, replicas)
		} else {
			d.bootstrap(t, replicas)
		}
		balancer := func(port int, addr func(*topology.Replica) string) *faultproxy.Proxy {
			t.Helper()
			var addrs []string
			for _, c := range d.replicas {
				addrs = append(addrs, addr(c))
			}
			b, err := region.StartBalancer(port, addrs[0], addrs[1:]...)
			if err != nil {
				t.Fatal(err)
			}
			return b
		}
		peers = balancer(topology.PortPeer, (*topology.Replica).PeerAddr)
		streams = balancer(topology.PortStream, (*topology.Replica).StreamAddr)
		r.StartStateStore("cell", topology.StateStoreOptions{})
	})

	first := ""
	step(t, "a relay joins for a Cluster", func(t *testing.T) {
		first = releases(t, "1", atOnce)
		h, err := region.AddHost("relay")
		if err != nil {
			t.Fatal(err)
		}
		if err := h.Reach(tools); err != nil {
			t.Fatal(err)
		}
		if relay, err = r.AddReplica(topology.ReplicaOptions{Host: h, Config: []byte("relay:\n  peers: [" + peers.Addr() + "]\n" + g.reached())}); err != nil {
			t.Fatal(err)
		}
		var minted struct {
			Token string `json:"token"`
		}
		d.do(t, call{
			method: http.MethodPost, path: "/api/v1/replicas", as: d.admin, want: http.StatusCreated,
			in:     map[string]any{"role": "relay", "clusters": []string{euWest}},
			issues: map[string]string{"token": "a relay's join token"}, //nolint:gosec // G101: it says what the answer issues.
		}, &minted)
		token := r.file(t, "region/join-token", []byte(minted.Token+"\n"))
		res := d.on(t, relay, 0, "control", "join", "--data-dir", relay.DataDir(), "--peer", peers.Addr(), "--advertise", relay.StreamAddr(), "--join-token-file", token)
		id := d.relay(t).ServerID
		contains(t, "ruralz control join", res.Stdout, "joined as relay "+id+" for Cluster "+euWest+" through "+peers.Addr())

		if err := relay.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := relay.WaitReady(t.Context()); err != nil {
			t.Fatal(err)
		}
		d.feeds(t)
		// It has the port of its Nodes and its admin port, and no other one.
		for port, open := range map[int]bool{
			topology.PortAPI: false, topology.PortStream: true, topology.PortPeer: false, topology.PortControlAdmin: true,
		} {
			conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", relay.Host().Port(port))
			if err == nil {
				_ = conn.Close()
			}
			if open && err != nil || !open && !errors.Is(err, syscall.ECONNREFUSED) {
				t.Errorf("port %d of the relay: %v, want it open: %t", port, err, open)
			}
		}
	})

	step(t, "Nodes enroll through it", func(t *testing.T) {
		for range 2 {
			nodes = append(nodes, d.node(t, place{
				cluster: euWest, net: region, store: "cell", control: relay.StreamAddr() + "," + streams.Addr(),
				env: []string{"GOMEMLIMIT=11981MiB"},
			}))
		}
		r.serves(t, realTime, first, nodes...)
		r.answers(t, key, "1", nodes...)
		r.counts(t, key, nodes...)
		through(t, realTime, "the relay", relay)
		d.knows(t, realTime, euWest, nodes...)
		// Their Plugin came through the relay, which fetched it itself.
		r.blocks(t, key, nodes...)
		m, err := metrics(t.Context(), relay)
		if err != nil {
			t.Fatal(err)
		}
		for _, kind := range []string{"manifest", "blob"} {
			if m.Sum("ruralz_control_relay_fetches_total", promtext.L("kind", kind, "result", "fetched")) == 0 {
				t.Errorf("the relay fetched no %s from the registry", kind)
			}
		}

		node, replica := nodes[0].Host(), d.replicas[0].Host()
		for _, c := range []struct {
			name   string
			from   *topology.Host
			to     string
			joined bool
		}{
			{"a Node to the relay", node, relay.StreamAddr(), true},
			{"a Node to its second address", node, streams.Addr(), true},
			{"a Node to port 8091 of a replica", node, replica.Port(topology.PortStream), false},
			{"a Node to the registry", node, g.Host(), false},
			{"the relay to what it dials", relay.Host(), peers.Addr(), true},
			{"the relay to port 8092 of a replica", relay.Host(), replica.Port(topology.PortPeer), false},
			{"the relay to the registry", relay.Host(), g.Host(), true},
			{"a replica to the relay", replica, relay.StreamAddr(), false},
		} {
			conn, err := c.from.Dial(t.Context(), c.to)
			if err == nil {
				_ = conn.Close()
			}
			if c.joined && err != nil || !c.joined && !errors.Is(err, syscall.ENETUNREACH) {
				t.Errorf("%s: %v, want it joined: %t", c.name, err, c.joined)
			}
		}
	})

	step(t, "a Rollout through it", func(t *testing.T) {
		l := r.startLoad(t, key, nodes...)
		second := releases(t, "2", withCanary)
		d.reaches(t, realTime, euWest, second, canary)
		if o := d.reaches(t, brisk, euWest, second, complete); o.Previous != first || o.Nodes != 2 || o.Batches != 2 {
			t.Errorf("the Rollout ended as %+v, want one from %s in two batches of a Node each", o, first)
		}
		l.stop(t)
		r.serves(t, realTime, second, nodes...)
		r.answers(t, key, "2", nodes...)
	})

	step(t, "a revocation through it", func(t *testing.T) {
		r.answers(t, lost, "2", nodes...)
		d.revokes(t, lost, euWest)
		r.revoked(t, lost, nodes...)
	})

	step(t, "the replica that feeds it dies", func(t *testing.T) {
		dead := d.feeds(t)
		if err := dead.Kill(); err != nil {
			t.Fatal(err)
		}
		r.until(t, realTime, "another replica leads", func() error {
			if d.voters(t, replicas) == dead {
				return errors.New("the others have not missed it yet")
			}
			return nil
		})
		third := releases(t, "3", atOnce)
		r.serves(t, realTime, third, nodes...)
		r.answers(t, key, "3", nodes...)
		if c := d.feeds(t); c == dead {
			t.Errorf("%s, which is dead, feeds the relay", c.Name())
		}
		d.serve(t, dead)
	})

	step(t, "the relay restarts", func(t *testing.T) {
		ends(t, func() (int, error) { return relay.Stop(t.Context()) })
		through(t, fast, "the home Region", d.replicas...)
		if err := relay.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := relay.WaitReady(t.Context()); err != nil {
			t.Fatal(err)
		}
		through(t, fast, "the relay again", relay)
		fourth := releases(t, "4", atOnce)
		r.serves(t, realTime, fourth, nodes...)
		r.answers(t, key, "4", nodes...)
	})

	step(t, "the relay is removed", func(t *testing.T) {
		d.do(t, call{
			method: http.MethodDelete, path: "/api/v1/replicas/" + d.relay(t).ServerID, as: d.admin, stepUp: true, want: http.StatusNoContent,
		}, nil)
		// Its process ends by itself, and no start of it serves again.
		exits := func(want int) {
			t.Helper()
			p := relay.Process()
			r.until(t, realTime, "the relay has ended", func() error {
				if p.State() == nil {
					return errors.New("it runs")
				}
				return nil
			})
			stdout, stderr := p.Output()
			if code := p.State().ExitCode(); code != want {
				t.Errorf("the relay exits with %d, want %d: %s%s", code, want, stdout, stderr)
			}
		}
		exits(1)
		if err := relay.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		exits(2)
		through(t, fast, "the home Region", d.replicas...)
		fifth := releases(t, "5", atOnce)
		r.serves(t, realTime, fifth, nodes...)
		r.answers(t, key, "5", nodes...)
	})

	step(t, "the home Region stops", func(t *testing.T) {
		for _, c := range d.replicas {
			ends(t, func() (int, error) { return c.Stop(t.Context()) })
		}
		r.answers(t, key, "5", nodes...)
	})
}

// relay returns the regional relay that the deployment has on record, which has
// to be one for the Cluster euWest and the only one.
func (d *deployment) relay(t *testing.T) member {
	t.Helper()
	list, err := d.members(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	list = slices.DeleteFunc(list, func(m member) bool { return m.Membership != "relay" })
	if len(list) != 1 || !slices.Equal(list[0].Clusters, []string{euWest}) {
		t.Fatalf("the relays on record are %+v, want one for %s", list, euWest)
	}
	return list[0]
}

// feeds waits until one replica of those that run feeds the relay, and returns it.
func (d *deployment) feeds(t *testing.T) *topology.Replica {
	t.Helper()
	var by []*topology.Replica
	d.r.until(t, realTime, "one replica feeds the relay", func() error {
		by = nil
		for _, c := range d.replicas {
			if c.Process().State() != nil {
				continue
			}
			m, err := metrics(t.Context(), c)
			if err != nil {
				return err
			}
			if feeds, err := gauge(m, "ruralz_control_feed_relays"); err != nil || feeds > 1 {
				return fmt.Errorf("%s has %v feeds, %w", c.Name(), feeds, err)
			} else if feeds == 1 {
				by = append(by, c)
			}
		}
		if len(by) != 1 {
			return fmt.Errorf("%d replicas do", len(by))
		}
		return nil
	})
	return by[0]
}

// database has the replicas in the network n keep their Control Store in the
// PostgreSQL server at socket, which they reach at an address of their network,
// and returns this part of their process configuration.
func (r *rig) database(t *testing.T, n *topology.Network, socket string) string {
	t.Helper()
	addr := net.JoinHostPort(n.Addr(), "5432")
	front, err := postgresserver.NewFront(addr)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan struct{})
	go func() {
		defer close(served)
		front.Serve(ctx, ln, socket)
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		cancel()
		<-served
	})
	r.Secret("the password of the database", postgresserver.Owner().Password)
	url := front.URL(r.file(t, "database/ca.pem", front.CA))
	return "controlStore:\n  driver: postgres\n  postgres:\n    urlFile: " + r.file(t, "database/url", []byte(url+"\n")) + "\n"
}
