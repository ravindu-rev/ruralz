// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package raft

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// lan carries the connections between the replicas of a cluster, each known
// by its address. One that is unplugged vanishes without a word, as a host
// that loses its power does: nothing of its connections arrives, their end
// neither, and nobody answers a dial to it or from it.
type lan struct {
	mu sync.Mutex
	// deaf replicas answer no dial, and gone ones are unplugged as well.
	deaf, gone map[string]bool
	// unanswered counts the dials from a replica to a deaf one.
	unanswered map[string]int
	open       []net.Conn
	down       chan struct{}
	carriers   sync.WaitGroup
}

func newLAN() *lan {
	return &lan{deaf: map[string]bool{}, gone: map[string]bool{}, unanswered: map[string]int{}, down: make(chan struct{})}
}

// dialer returns the Config.Dial of the replica at address from.
func (l *lan) dialer(from string) func(ctx context.Context, network, to string) (net.Conn, error) {
	return func(ctx context.Context, network, to string) (net.Conn, error) {
		if l.ignores(from, to) {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-l.down:
				return nil, net.ErrClosed
			}
		}
		far, err := (&net.Dialer{}).DialContext(ctx, network, to)
		if err != nil {
			return nil, err
		}
		near, cable := net.Pipe()
		l.mu.Lock()
		defer l.mu.Unlock()
		select {
		case <-l.down:
			_, _ = far.Close(), near.Close()
			return nil, net.ErrClosed
		default:
		}
		l.open = append(l.open, far, cable)
		l.carriers.Go(func() { l.carry(far, cable, from, to) })
		l.carriers.Go(func() { l.carry(cable, far, from, to) })
		return near, nil
	}
}

// ignores reports whether nobody answers a dial.
func (l *lan) ignores(from, to string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.deaf[to] {
		l.unanswered[from]++
	}
	return l.deaf[to] || l.gone[from]
}

// lost reports whether nothing passes between two replicas any more.
func (l *lan) lost(a, b string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.gone[a] || l.gone[b]
}

// carry brings what comes out of src to dst, its end included, until the
// replica at either end, a or b, is unplugged.
func (l *lan) carry(dst, src net.Conn, a, b string) {
	buf := make([]byte, 32<<10)
	for {
		n, err := src.Read(buf)
		lost := l.lost(a, b)
		if !lost && n > 0 {
			if _, werr := dst.Write(buf[:n]); err == nil {
				err = werr
			}
		}
		if err == nil {
			continue
		}
		if !l.lost(a, b) {
			_, _ = dst.Close(), src.Close()
		}
		return
	}
}

// ignore has nobody answer a dial to address any more.
func (l *lan) ignore(address string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.deaf[address] = true
}

// unplug takes the replica at address off the network.
func (l *lan) unplug(address string) {
	l.ignore(address)
	l.mu.Lock()
	defer l.mu.Unlock()
	l.gone[address] = true
}

// waiting reports whether a dial from address hangs.
func (l *lan) waiting(address string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.unanswered[address] > 0
}

// close ends the network and every connection on it.
func (l *lan) close() {
	l.mu.Lock()
	close(l.down)
	for _, c := range l.open {
		_ = c.Close()
	}
	l.mu.Unlock()
	l.carriers.Wait()
}

// TestTransferPassesOverLostVoter: raft hands leadership to the first of the
// voters whose replication is equally far along, also when that one is gone. The
// leader then names the other one, however it lost the first.
func TestTransferPassesOverLostVoter(t *testing.T) {
	for how, lose := range map[string]func(*lan, *replica){
		"stopped":  func(_ *lan, r *replica) { r.stop() },
		"vanished": func(network *lan, r *replica) { network.unplug(r.addr) },
	} {
		t.Run(how, func(t *testing.T) {
			c, network := newGroup(t), newLAN()
			c.tweak = func(cfg *Config) { cfg.Dial = network.dialer(cfg.Address) }
			first := c.bootstrap()
			c.leader()
			rs := []*replica{first, c.join("r2"), c.join("r3")}
			t.Cleanup(network.close)
			// handOver returns who leads after r. On a busy machine r can win the next
			// election again, and then hands over once more.
			handOver := func(r *replica) (next *replica) {
				ctx := boundedCtx(t)
				waitFor(t, "the leadership to leave "+string(r.id), func() bool {
					if err := r.store.TransferLeadership(ctx, r.id); err != nil && !errors.Is(err, controlstore.ErrNoLeader) {
						t.Fatal(err)
					}
					next = c.leader()
					return next != r
				})
				return next
			}
			l := handOver(first)
			// Nothing is written once the first voter is gone.
			res := c.propose(controlstore.Proposal{Ops: []controlstore.Op{controlstore.Put{Bucket: "x", Key: "y"}}})
			c.applied(res.Index, rs...)
			lose(network, first)
			handOver(l)
		})
	}
}

// TestLeaderVanishes: when the leader's host vanishes, what the other
// replicas wait for on it is over 10 s later, long before TCP gives up. A
// status request is then answered by the new leader, also when that is the
// replica which asked, a forwarded request ends on both sides, and one whose
// connection never opened reaches the new leader.
func TestLeaderVanishes(t *testing.T) {
	const held = "held"
	c := newGroup(t)
	// The leader stays the same until it is unplugged.
	c.patience = time.Second
	air, network := clocktest.New(testStart), newLAN()
	var mu sync.Mutex
	var old controlstore.ServerID
	leads := func(id controlstore.ServerID) bool {
		mu.Lock()
		defer mu.Unlock()
		return id == old
	}
	// The old leader keeps what it is asked, and names who asked. What its
	// side of the forwarded requests ends with goes to served.
	asked, served := make(chan string, 4), make(chan error, 2)
	c.tweak = func(cfg *Config) {
		self := cfg.ServerID
		cfg.peerClock, cfg.Dial = air, network.dialer(cfg.Address)
		cfg.StatusHandler = func(ctx context.Context, from controlstore.PeerIdentity, _ string, _ json.RawMessage) (json.RawMessage, error) {
			if leads(self) {
				asked <- "status of " + string(from.ServerID)
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return json.Marshal(string(self) + " answers " + string(from.ServerID))
		}
		cfg.ForwardHandler = func(_ context.Context, pc *controlstore.PeerConn) {
			if !leads(self) {
				_, _ = io.WriteString(pc, string(self))
				return
			}
			request := make([]byte, len(held))
			if _, err := io.ReadFull(pc, request); err != nil {
				served <- err
				return
			}
			asked <- "request of " + string(pc.Peer.ServerID)
			_, err := pc.Read(request)
			served <- err
		}
	}
	rs := []*replica{c.bootstrap()}
	c.leader()
	rs = append(rs, c.join("r2"), c.join("r3"))
	t.Cleanup(network.close)
	l := c.leader()
	mu.Lock()
	old = l.id
	mu.Unlock()

	// Both followers wait for the leader: for a status, for the answer to a
	// forwarded request, and for a connection.
	type waits struct {
		status, answer, dial func() error
		said                 json.RawMessage
		conn                 net.Conn
	}
	followers := others(rs, l)
	waiting := map[*replica]*waits{}
	want := map[string]bool{}
	for _, f := range followers {
		w := &waits{}
		waiting[f] = w
		w.status = under(t, func(ctx context.Context) (err error) {
			w.said, err = f.store.SendStatus(ctx, "ack", nil)
			return err
		})
		conn, err := f.store.DialLeader(boundedCtx(t))
		must(t, err)
		_, err = io.WriteString(conn, held)
		must(t, err)
		w.answer = under(t, func(context.Context) error {
			_, err := conn.Read(make([]byte, 1))
			return err
		})
		want["status of "+string(f.id)], want["request of "+string(f.id)] = true, true
	}
	for range len(want) {
		select {
		case who := <-asked:
			delete(want, who)
		case <-boundedCtx(t).Done():
			t.Fatalf("the leader was never asked for the %v", want)
		}
	}
	network.ignore(l.addr)
	for _, f := range followers {
		w := waiting[f]
		w.dial = under(t, func(ctx context.Context) (err error) {
			w.conn, err = f.store.DialLeader(ctx)
			return err
		})
		waitFor(t, "the dial of "+string(f.id), func() bool { return network.waiting(f.addr) })
	}

	network.unplug(l.addr)
	var next *replica
	waitFor(t, "another leader that both followers know", func() bool {
		next = nil
		for _, f := range followers {
			if f.store.leadership() != nil {
				next = f
			}
		}
		if next == nil {
			return false
		}
		for _, f := range followers {
			if id, _ := f.store.Leader(); id != next.id {
				return false
			}
		}
		return true
	})
	air.Advance(controlstore.SilenceLimit)

	for _, f := range followers {
		w := waiting[f]
		says, _ := json.Marshal(string(next.id) + " answers " + string(f.id))
		if err := w.status(); err != nil || string(w.said) != string(says) {
			t.Errorf("the status of %s is answered %s, %v, want %s", f.id, w.said, err, says)
		}
		if err := w.answer(); !errors.Is(err, controlstore.ErrSilent) {
			t.Errorf("the forwarded request of %s ends with %v, want %v", f.id, err, controlstore.ErrSilent)
		}
		err := w.dial()
		if f == next {
			if !errors.Is(err, controlstore.ErrInvalid) {
				t.Errorf("the new leader dials itself: %v", err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s dials no leader: %v", f.id, err)
			continue
		}
		if who, err := io.ReadAll(w.conn); err != nil || string(who) != string(next.id) {
			t.Errorf("%s dialed %q, %v, want %s", f.id, who, err, next.id)
		}
	}
	for range followers {
		select {
		case err := <-served:
			if !errors.Is(err, controlstore.ErrSilent) {
				t.Errorf("the old leader's side of a forwarded request ends with %v, want %v", err, controlstore.ErrSilent)
			}
		case <-boundedCtx(t).Done():
			t.Fatal("the old leader still serves a forwarded request")
		}
	}
}
