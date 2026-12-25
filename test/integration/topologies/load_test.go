// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration && linux

package topologies_test

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/testkit/loadgen"
	"github.com/ravindu-rev/ruralz/internal/testkit/topology"
)

// loadRate is how many requests a second the clients of a Cluster send,
// enough for every gate of a Rollout, whose window passes brisk, to count
// the 200 requests it needs on one Node of three.
const loadRate = 180

// load is what the clients of a Cluster send while a scenario changes it:
// each request to the next Node in turn, as a balancer in front of them
// spreads their connections.
type load struct {
	r      *rig
	cancel context.CancelFunc
	gen    *loadgen.Generator
	key    string
	nodes  atomic.Pointer[[]loadgen.Target]
	next   atomic.Uint64
	// made are the targets to close, one for each host it was sent to.
	made map[*topology.Host]*loadgen.HTTPTarget
}

// startLoad sends requests for the orders of the Consumer with key to the
// nodes until the load is stopped.
func (r *rig) startLoad(t *testing.T, key string, nodes ...*topology.Node) *load {
	t.Helper()
	return r.startLoadAt(t, key, hosts(nodes)...)
}

// startLoadAt is startLoad for the Nodes on hosts.
func (r *rig) startLoadAt(t *testing.T, key string, hosts ...*topology.Host) *load {
	t.Helper()
	l := &load{r: r, key: key, made: map[*topology.Host]*loadgen.HTTPTarget{}}
	l.overHosts(t, hosts...)
	ctx, cancel := context.WithCancel(context.Background())
	gen, err := loadgen.Start(ctx, l, loadgen.Config{Rate: loadRate})
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	l.cancel, l.gen = cancel, gen
	t.Cleanup(func() { // after a failure; stop has done it otherwise
		cancel()
		_, _ = gen.Wait()
	})
	return l
}

// Do sends one request, at any time but while the clock leaps.
func (l *load) Do(ctx context.Context) loadgen.Response {
	l.r.sends.RLock()
	defer l.r.sends.RUnlock()
	nodes := *l.nodes.Load()
	return nodes[l.next.Add(1)%uint64(len(nodes))].Do(ctx)
}

// over changes the Nodes that the balancer sends to, as its health checks
// do before a Node stops and after it is ready.
func (l *load) over(t *testing.T, nodes ...*topology.Node) {
	t.Helper()
	l.overHosts(t, hosts(nodes)...)
}

func (l *load) overHosts(t *testing.T, hosts ...*topology.Host) {
	t.Helper()
	list := make([]loadgen.Target, 0, len(hosts))
	for _, h := range hosts {
		target := l.made[h]
		if target == nil {
			var err error
			target, err = loadgen.NewHTTP(loadgen.HTTPConfig{
				URL: "http://" + h.Port(httpPort) + ordersPath, Header: http.Header{"X-Api-Key": {l.key}}, Connections: 32,
			})
			if err != nil {
				t.Fatal(err)
			}
			l.made[h] = target
		}
		list = append(list, target)
	}
	l.nodes.Store(&list)
}

// hosts returns the host of each Node.
func hosts(nodes []*topology.Node) []*topology.Host {
	list := make([]*topology.Host, 0, len(nodes))
	for _, n := range nodes {
		list = append(list, n.Host())
	}
	return list
}

// end ends the load and returns how its requests ended.
func (l *load) end(t *testing.T) loadgen.Stats {
	t.Helper()
	l.cancel()
	stats, err := l.gen.Wait()
	if err != nil && !errors.Is(err, context.Canceled) {
		t.Errorf("the load ended with %v", err)
	}
	for _, target := range l.made {
		_ = target.Close()
	}
	if stats.Outcomes[loadgen.Success] == 0 {
		t.Error("the load sent no request that succeeded")
	}
	return stats
}

// stop ends the load and fails the test unless every request succeeded.
func (l *load) stop(t *testing.T) {
	t.Helper()
	stats := l.end(t)
	for o, n := range stats.Outcomes {
		if o := loadgen.Outcome(o); n > 0 && o != loadgen.Success && o != loadgen.Canceled {
			t.Errorf("%d of %d requests ended with %s: statuses %v, codes %v", n, stats.Offered, o, stats.Statuses, stats.Codes)
		}
	}
}
