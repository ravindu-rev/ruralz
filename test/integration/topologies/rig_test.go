// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration && linux

package topologies_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/testkit/binaries"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockup"
	"github.com/ravindu-rev/ruralz/internal/testkit/promtext"
	"github.com/ravindu-rev/ruralz/internal/testkit/topology"
)

// waitLimit bounds each wait in real time, far above what one takes.
const waitLimit = 2 * time.Minute

// How fast a scenario runs the clock, in seconds of the clock per second of
// real time. A step waits brisk while requests, whose number a gate counts,
// run on real time, and fast where only timers have to pass: heartbeats,
// three of which a Node may miss, still have the time to travel.
const (
	held     = 0
	realTime = 1
	brisk    = 10
	fast     = 20
)

// clockTick is the real time between two moves of the clock.
const clockTick = 50 * time.Millisecond

// rig is what a scenario runs on: the topology, whose clock runs as time
// does, and faster while the scenario waits. With release binaries it is
// time itself, which nothing hurries.
type rig struct {
	*topology.Topology
	pace *pacer
	// nodes are the Nodes added so far.
	nodes []*topology.Node
}

// newRig returns the rig of a scenario whose controllable clock starts
// behind real time by behind, more than the scenario moves it ahead.
func newRig(t *testing.T, set binaries.Set, behind time.Duration) *rig {
	t.Helper()
	topo := topology.New(t, topology.Config{
		Binary: set.Ruralzd, CLI: set.Ruralz, TestClock: set.TestClock, ClockBehind: behind,
		Digest: func([]byte) (string, error) { return "", errors.New("every Node here has a source") },
	})
	r := &rig{Topology: topo, pace: &pacer{topo: topo, factor: realTime, done: make(chan struct{})}}
	ctx, cancel := context.WithCancel(context.Background())
	go r.pace.run(ctx, t)
	t.Cleanup(func() { // before the teardown, which moves the clock itself
		cancel()
		<-r.pace.done
	})
	return r
}

// Now returns the time that the processes of the scenario read.
func (r *rig) Now() time.Time {
	if !r.TestClock() {
		return time.Now()
	}
	return r.Topology.Now()
}

// network adds a network, which nothing joins to the others but what the
// test puts between them.
func (r *rig) network(t *testing.T, name string) *topology.Network {
	t.Helper()
	n, err := r.AddNetwork(name)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// pacer moves the topology's clock.
type pacer struct {
	topo *topology.Topology
	done chan struct{}
	// mu is held while the clock moves.
	mu     sync.Mutex
	factor time.Duration
}

func (p *pacer) run(ctx context.Context, t *testing.T) {
	defer close(p.done)
	tick := time.NewTicker(clockTick)
	defer tick.Stop()
	for last := time.Now(); ; {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		// A test process that waited for a CPU does not make up for it:
		// the processes under test waited too.
		now := time.Now()
		elapsed := min(now.Sub(last), 2*clockTick)
		last = now
		if err := p.move(ctx, elapsed); err != nil && ctx.Err() == nil {
			t.Errorf("the clock stopped: %v", err)
			return
		}
	}
}

func (p *pacer) move(ctx context.Context, elapsed time.Duration) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.factor == held || p.topo.Now().IsZero() {
		return nil
	}
	return p.topo.Advance(ctx, p.factor*elapsed)
}

// at runs the clock factor times as fast as real time, or holds it, until
// the function it returns is called.
func (p *pacer) at(factor time.Duration) (restore func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	old := p.factor
	p.factor = factor
	return func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.factor = old
	}
}

// until runs the clock at factor until the check what passes, which
// otherwise says what is missing.
func (r *rig) until(t *testing.T, factor time.Duration, what string, check func() error) {
	t.Helper()
	defer r.pace.at(factor)()
	tick := time.NewTicker(clockTick)
	defer tick.Stop()
	for end := time.Now().Add(waitLimit); ; <-tick.C {
		err := check()
		if err == nil {
			return
		}
		if time.Now().After(end) {
			t.Fatalf("not after %s: %s: %v", waitLimit, what, err)
		}
	}
}

// passes lets time pass on the clock.
func (r *rig) passes(t *testing.T, d time.Duration) {
	t.Helper()
	start := r.Now()
	r.until(t, fast, d.String()+" have passed", func() error {
		if passed := r.Now().Sub(start); passed < d {
			return fmt.Errorf("%s did", passed)
		}
		return nil
	})
}

// skips moves the clock on by d, a minute at a time, each of which leaves the
// requests under way the real time they take: none meets a timeout of the
// Bundle.
func (r *rig) skips(t *testing.T, d time.Duration) {
	t.Helper()
	defer r.pace.at(held)()
	tick := time.NewTicker(clockTick)
	defer tick.Stop()
	for ; d > 0; d -= time.Minute {
		if err := r.Advance(t.Context(), min(d, time.Minute)); err != nil {
			t.Fatal(err)
		}
		if d > time.Minute {
			<-tick.C
		}
	}
}

// leaps moves the clock on by d at once, for a time so long that nothing
// under way lives through it.
func (r *rig) leaps(t *testing.T, d time.Duration) {
	t.Helper()
	defer r.pace.at(held)()
	if err := r.Advance(t.Context(), d); err != nil {
		t.Fatal(err)
	}
}

// catchesUp has the clock show real time. What ruralz itself stamps, as when
// it restores a backup, is real time, and no replica may find that in its
// future; and ruralz takes the certificates of a replica that starts now,
// which it could not were they issued ahead of real time. So a clock that is
// behind runs, and one that the steps before took too far, as on a slow
// machine, stands still until real time is there.
func (r *rig) catchesUp(t *testing.T) {
	t.Helper()
	behind := time.Since(r.Now())
	t.Logf("the clock is %s behind real time", behind.Round(time.Second))
	if behind < 0 {
		r.until(t, held, "real time has caught up with the clock", func() error {
			if ahead := time.Until(r.Now()); ahead > 0 {
				return fmt.Errorf("the clock is %s ahead", ahead)
			}
			return nil
		})
		return
	}
	r.until(t, fast, "the clock has caught up with real time", func() error {
		if behind := time.Since(r.Now()); behind > 0 {
			return fmt.Errorf("it is %s behind", behind)
		}
		return nil
	})
}

// answer is what a server answered.
type answer struct {
	status int
	header http.Header
	body   []byte
}

// get requests a URL as a client of a Node does, with the API key key
// unless it is "".
func (r *rig) get(ctx context.Context, url, key string) (answer, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, http.NoBody)
	if err != nil {
		return answer{}, err
	}
	if key != "" {
		req.Header.Set("X-API-Key", key)
	}
	resp, err := r.HTTPClient().Do(req)
	if err != nil {
		return answer{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	return answer{status: resp.StatusCode, header: resp.Header, body: b}, err
}

// adminPort is the admin port of a server, asked with its operator token.
type adminPort interface {
	Admin(ctx context.Context, path string) (topology.AdminResponse, error)
}

// metrics returns what a server's /metrics exports, which is up to a second
// old on the clock: while that stands, no change shows.
func metrics(ctx context.Context, s adminPort) (promtext.Set, error) {
	resp, err := s.Admin(ctx, "/metrics")
	if err != nil {
		return promtext.Set{}, err
	}
	return promtext.Parse(bytes.NewReader(resp.Body))
}

// upstream starts the Upstream that a Bundle routes to, at the harness's
// address in the network of its Nodes.
func (r *rig) upstream(t *testing.T, n *topology.Network, name string) *mockup.Server {
	t.Helper()
	// The teardown searches every request it logged for an API key.
	up, err := r.StartMockUpstream(mockup.Config{Name: name, Listen: n.Addr() + ":0", LogSize: 1 << 18, Behavior: mockup.Behavior{Body: []byte(name)}})
	if err != nil {
		t.Fatal(err)
	}
	return up
}
