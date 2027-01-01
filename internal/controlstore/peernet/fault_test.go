// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package peernet

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/controlstoretest/peertest"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
)

// connectionPanicked is the message of the record that tells of the panic of one
// connection.
const connectionPanicked = "8092 connection panicked"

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

// TestNetFault: a panic in one of the goroutines that serve no single connection
// goes on in Run, or, when nobody runs the Net, in Close. Either way every
// connection ends.
func TestNetFault(t *testing.T) {
	for name, reach := range map[string]func(t *testing.T, f *netFixture, p *trap){
		"accept loop": func(t *testing.T, f *netFixture, p *trap) {
			p.set.Store(true)
			c, err := (&net.Dialer{}).DialContext(peertest.Context(t), "tcp", f.addr)
			must(t, err)
			t.Cleanup(func() { _ = c.Close() })
		},
		"watch of the peers": func(_ *testing.T, f *netFixture, p *trap) {
			p.set.Store(true)
			f.refuse("another")
		},
		"what Go runs": func(_ *testing.T, f *netFixture, _ *trap) { f.net.Go(goroutinetest.Panic) },
	} {
		for _, watched := range []bool{true, false} {
			t.Run(name+map[bool]string{true: ", watched", false: ", unwatched"}[watched], func(t *testing.T) {
				f, p := newIdleFixture(t), &trap{}
				f.net.cfg.Listener = trapListener{f.net.cfg.Listener, p}
				changes := f.net.cfg.Changed
				f.net.cfg.Changed = func() <-chan struct{} { p.use(); return changes() }
				f.net.Start()
				cert := f.pki.Replica(t, "r2")
				open, err := f.client(&cert, false, string(controlstore.ClassStatus))
				must(t, err)
				f.served()
				reach(t, f, p)
				if watched {
					goroutinetest.Check(t, goroutinetest.Run(t, "Run", func() { f.net.Run(t.Context()) })())
				} else {
					peertest.WaitFor(t, "the panic", func() bool {
						select {
						case <-f.net.wg.Faulted():
							return true
						default:
							return false
						}
					})
				}
				fault := goroutinetest.Run(t, "Close", f.net.Close)()
				if watched && fault != nil {
					t.Errorf("the panic that Run ended with goes on in Close too: %v", fault)
				} else if !watched {
					goroutinetest.Check(t, fault)
				}
				if !refused(open, nil) {
					t.Error("a connection outlasts the Net")
				}
			})
		}
	}
}

// TestConnectionFault: a panic in the service of an 8092 connection closes that
// connection, logged once, and the next one is served.
func TestConnectionFault(t *testing.T) {
	f := newIdleFixture(t)
	close(f.release)
	log, records := goroutinetest.NewLog()
	f.net.log = log
	p := &trap{}
	serve := f.net.cfg.Handlers[controlstore.RoleReplica][controlstore.ClassStatus]
	f.net.cfg.Handlers[controlstore.RoleReplica][controlstore.ClassStatus] = func(ctx context.Context, pc *controlstore.PeerConn) {
		p.use()
		serve(ctx, pc)
	}
	f.net.Start()
	cert := f.pki.Replica(t, "r2")
	p.set.Store(true)
	if !refused(f.client(&cert, false, string(controlstore.ClassStatus))) {
		t.Error("the connection whose service panicked stays open")
	}
	peertest.WaitFor(t, "the record of the panic", func() bool { return len(records.Records(connectionPanicked)) > 0 })
	records.Fault(t, connectionPanicked, "address=127.0.0.1:")
	if _, err := f.client(&cert, false, string(controlstore.ClassStatus)); err != nil {
		t.Fatal(err)
	}
	f.served()
	peertest.WaitFor(t, "the Net to forget both connections", func() bool { return f.open() == 0 })
	goroutinetest.Within(t, "Close", f.net.Close)
}

// TestCertificateFault: a panic as a connection ends with the certificate of its
// peer ends nothing else, and the connection is closed.
func TestCertificateFault(t *testing.T) {
	f := newIdleFixture(t)
	_, records := goroutinetest.NewLog()
	f.net.log = goroutinetest.Logger(slog.NewTextHandler(records, nil), "8092 connection closed: the certificate of the peer ended")
	f.net.Start()
	cert := f.pki.Replica(t, "r2")
	c, err := f.client(&cert, false, string(controlstore.ClassStatus))
	must(t, err)
	pc := f.served()
	f.clock.Advance(pc.Certificate.NotAfter.Sub(f.clock.Now()))
	if !refused(c, nil) {
		t.Error("the connection outlasts the certificate")
	}
	peertest.WaitFor(t, "the record of the panic", func() bool { return len(records.Records(connectionPanicked)) > 0 })
	records.Fault(t, connectionPanicked, "address=127.0.0.1:")
	goroutinetest.Within(t, "Close", f.net.Close)
}

// TestPatienceFault: a panic of what times the wait for another replica closes the
// connection, which would wait for ever, and is logged.
func TestPatienceFault(t *testing.T) {
	r := newPatienceRig(t)
	log, records := goroutinetest.NewLog()
	r.net.log = log
	clk := goroutinetest.NewClock(r.air)
	waits := under(t, func(ctx context.Context) error {
		tc, _, err := r.net.dial(ctx, silentAddress, controlstore.ClassContent)
		if err != nil {
			return err
		}
		defer r.net.release(tc)
		pc := r.net.awaited(tc)
		pc.clk = clk
		_, err = pc.Read(make([]byte, 1))
		return err
	})
	p := r.answer()
	r.awaited(p.wire)
	must(t, r.air.BlockUntilDue(peertest.Context(t), r.air.Now().Add(silenceLimit)))
	clk.Break()
	r.air.Advance(silenceLimit)
	if err := waits(); err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("the read ended with %v, want that of a closed connection", err)
	}
	records.Fault(t, connectionPanicked)
}

// TestLimiterFault: a Raft write that panics while it waits for its peer's budget
// holds up nobody after it.
func TestLimiterFault(t *testing.T) {
	fake := clocktest.New(testStart)
	clk := goroutinetest.NewClock(fake)
	l := newBudget(clk, 1000)
	must(t, l.wait(t.Context(), 1000, false))
	waits := goroutinetest.Run(t, "the Raft write", func() { _ = l.wait(t.Context(), 500, true) })
	armed(t, fake)
	clk.Break()
	fake.Advance(time.Second)
	goroutinetest.Check(t, waits())
	goroutinetest.Within(t, "the next content write", func() { must(t, l.wait(t.Context(), 1000, false)) })
}
