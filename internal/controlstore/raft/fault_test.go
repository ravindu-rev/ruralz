// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package raft

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/go-hclog"
	hraft "github.com/hashicorp/raft"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/contentdir"
	"github.com/ravindu-rev/ruralz/internal/controlstore/controlstoretest/peertest"
	"github.com/ravindu-rev/ruralz/internal/goroutine/faultlog"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
)

// trap is a fake that panics, once, at its first use after it was set.
type trap struct{ set atomic.Bool }

func (p *trap) use() {
	if p.set.CompareAndSwap(true, false) {
		goroutinetest.Panic()
	}
}

// trapListener is a listener whose Accept uses the trap once it has a connection.
type trapListener struct {
	net.Listener
	*trap
}

func (l trapListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	l.use()
	return c, err
}

// reopens checks that the replica, which stopped, left a directory that it starts
// from again, with the record of before.
func (r *replica) reopens(t *testing.T) {
	t.Helper()
	if err := r.restart(); err != nil {
		t.Fatalf("the store does not open again: %v", err)
	}
	var kept bool
	must(t, r.store.View(func(v controlstore.View) { _, kept = v.Record("a", "b") }))
	if !kept {
		t.Error("the store lost a committed record")
	}
}

// kept is a proposal whose record reopens looks for.
func kept() controlstore.Proposal {
	return controlstore.Proposal{Ops: []controlstore.Op{controlstore.Put{Bucket: "a", Key: "b", Value: []byte("1")}}}
}

// TestStoreFault: a panic in one of the store's own goroutines goes on in Run, or,
// when nobody runs it, in Shutdown. Either way the store stops as it always does.
func TestStoreFault(t *testing.T) {
	for _, tc := range []struct {
		name string
		// fake gives the trap to a part of the configuration, and reach has the
		// goroutine that uses it do so.
		fake  func(cfg *Config, p *trap)
		reach func(t *testing.T, c *cluster, r *replica)
	}{
		{
			name: "status report", fake: func(cfg *Config, p *trap) {
				cfg.ConfigDigest = func() string { p.use(); return "" }
			},
			reach: func(_ *testing.T, c *cluster, _ *replica) { c.fake.Advance(controlstore.ReportInterval) },
		},
		{
			name: "accept loop", fake: func(*Config, *trap) {},
			reach: func(t *testing.T, _ *cluster, r *replica) {
				conn, err := (&net.Dialer{}).DialContext(boundedCtx(t), "tcp", r.addr)
				must(t, err)
				t.Cleanup(func() { _ = conn.Close() })
			},
		},
	} {
		for _, watched := range []bool{true, false} {
			t.Run(tc.name+map[bool]string{true: ", watched", false: ", unwatched"}[watched], func(t *testing.T) {
				c, p := newCluster(t), &trap{}
				c.tweak = func(cfg *Config) { tc.fake(cfg, p) }
				r := c.startOn("r1", trapListener{listen(t, ""), p}, true)
				c.leader()
				c.propose(kept())
				p.set.Store(true)
				tc.reach(t, c, r)
				if watched {
					goroutinetest.Check(t, goroutinetest.Run(t, "Run", func() { r.store.Run(t.Context()) })())
				} else {
					waitFor(t, "the panic", func() bool {
						select {
						case <-r.store.wg.Faulted():
							return true
						default:
							return false
						}
					})
				}
				fault := goroutinetest.Run(t, "Shutdown", r.stop)()
				if watched && fault != nil {
					t.Errorf("the panic that Run ended with goes on in Shutdown too: %v", fault)
				} else if !watched {
					goroutinetest.Check(t, fault)
				}
				r.store = nil
				r.reopens(t)
			})
		}
	}
}

// TestTermFault: a panic as a term begins, before the store has done all that its
// leader does first, goes on in Run, and ends the leadership with the store.
func TestTermFault(t *testing.T) {
	c := newCluster(t)
	c.tweak = func(cfg *Config) { cfg.beforeInitVersion = goroutinetest.Panic }
	r := c.bootstrap()
	goroutinetest.Check(t, goroutinetest.Run(t, "Run", func() { r.store.Run(t.Context()) })())
	lead := r.store.leadership()
	goroutinetest.Within(t, "Shutdown", r.stop)
	if lead == nil {
		t.Fatal("no leadership was published")
	}
	select {
	case <-lead.lost:
	default:
		t.Error("the leadership outlasts the store")
	}
}

// TestCallFault: a panic in a call of raft goes on in the one that waits for it,
// and the store goes on; once nobody waits any more it goes on in Run.
func TestCallFault(t *testing.T) {
	c := newCluster(t)
	r := c.bootstrap()
	c.leader()
	s := r.store
	waits := goroutinetest.Run(t, "the call", func() {
		_ = s.wait(t.Context(), func() hraft.Future { goroutinetest.Panic(); return nil })
	})
	goroutinetest.Check(t, waits())
	c.propose(kept())

	ctx, leave := context.WithCancel(t.Context())
	begun, hold := make(chan struct{}), make(chan struct{})
	left := under(t, func(context.Context) error {
		return s.wait(ctx, func() hraft.Future {
			close(begun)
			<-hold
			goroutinetest.Panic()
			return nil
		})
	})
	<-begun
	leave()
	if err := left(); !errors.Is(err, context.Canceled) {
		t.Errorf("a call that nobody waits for any more ended with %v", err)
	}
	close(hold)
	goroutinetest.Check(t, goroutinetest.Run(t, "Run", func() { s.Run(t.Context()) })())
	goroutinetest.Within(t, "Shutdown", r.stop)
	r.reopens(t)
}

// TestHandOverFault: a panic in the leadership transfer of a stopping leader goes
// on in Shutdown once the store stopped.
func TestHandOverFault(t *testing.T) {
	c := newCluster(t)
	r := c.bootstrap()
	c.leader()
	c.propose(kept())
	s := r.store
	s.machine.SetConfiguration(s.machine.Index(), []controlstore.Member{
		{ServerID: r.id, Address: r.addr, Voter: true}, {ServerID: "r2", Address: silentAddress, Voter: true},
	})
	fails := func() error { goroutinetest.Panic(); return nil }
	s.beforeTransfer.Store(&fails)
	goroutinetest.Check(t, goroutinetest.Run(t, "Shutdown", r.stop)())
	r.store = nil
	r.reopens(t)
}

// TestPushFault: a panic in the push of an object to one voter goes on in the
// call that stores it, which ends the pushes to the others first.
func TestPushFault(t *testing.T) {
	content, err := contentdir.Open(t.TempDir(), func(controlstore.Digest) bool { return true })
	must(t, err)
	var dials, ended atomic.Int32
	second := make(chan struct{})
	log := slog.New(slog.DiscardHandler)
	s := &Store{id: "here", content: content, log: log, ctx: t.Context(), machine: controlstore.NewMachine(controlstore.Version{Major: 0, Minor: 2})}
	s.net = netTo(t, peertest.NewPKI(t), clocktest.New(testStart), log, func(ctx context.Context) (net.Conn, error) {
		if dials.Add(1) == 1 {
			<-second
			goroutinetest.Panic()
		}
		close(second)
		<-ctx.Done()
		ended.Add(1)
		return nil, ctx.Err()
	})
	s.machine.SetConfiguration(1, []controlstore.Member{
		{ServerID: "here", Address: "here.example:8092", Voter: true},
		{ServerID: "there", Address: silentAddress, Voter: true},
		{ServerID: "elsewhere", Address: silentAddress, Voter: true},
	})
	goroutinetest.Check(t, goroutinetest.Run(t, "PutContent", func() {
		_ = s.PutContent(boundedCtx(t), object(controlstore.KindRevision, "a"))
	})())
	if ended.Load() != 1 {
		t.Error("the push to the other voter goes on")
	}
}

// TestTakeoverFault: a panic while the leader asks a voter to take over fails that
// attempt at once, and is logged.
func TestTakeoverFault(t *testing.T) {
	log, records := goroutinetest.NewLog()
	air := clocktest.New(testStart)
	layer := newStreamLayer("here.example:8092")
	layer.net = netTo(t, peertest.NewPKI(t), air, log, func(context.Context) (net.Conn, error) {
		goroutinetest.Panic()
		return nil, nil
	})
	peers := newRaftTransport(layer, air, time.Second, log, hclog.NewNullLogger())
	t.Cleanup(func() { _ = peers.Close() })
	result := under(t, func(context.Context) error {
		return peers.TimeoutNow("there", silentAddress, &hraft.TimeoutNowRequest{}, &hraft.TimeoutNowResponse{})
	})
	if err := result(); faultlog.Of(err) == nil {
		t.Errorf("the request ends with %v, want the panic", err)
	}
	waitFor(t, "the record of the panic", func() bool { return len(records.Records("leadership transfer panic recovered")) > 0 })
	records.Fault(t, "leadership transfer panic recovered", "server_id=there")
}
