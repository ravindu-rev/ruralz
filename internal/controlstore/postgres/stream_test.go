// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// serveWith has the replicas of the deployment serve forwarded connections with
// fn.
func (d *deployment) serveWith(fn func(r *replica, c *controlstore.PeerConn)) {
	d.tweak = func(r *replica, cfg *Config) {
		cfg.ForwardHandler = func(_ context.Context, c *controlstore.PeerConn) { fn(r, c) }
	}
}

// dial opens a connection to the leader while time passes.
func (r *replica) dial() (net.Conn, error) {
	r.d.t.Helper()
	var c net.Conn
	var err error
	r.d.do("the leader dialed", time.Minute, func() { c, err = r.DialLeader(context.Background()) })
	if c != nil {
		r.d.t.Cleanup(func() { _ = c.Close() })
	}
	return c, err
}

// pattern returns n bytes that differ from place to place.
func pattern(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i * 31 >> 3)
	}
	return b
}

// TestDialLeader: a follower's connection to the leader carries bytes both ways
// in order, far more than its window, says who it comes from, and ends in
// order.
func TestDialLeader(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		request, response := pattern(3<<20), pattern(5 << 20)[7:]
		got := make(chan []byte, 1)
		d.serveWith(func(r *replica, c *controlstore.PeerConn) {
			if r.id != "a" || c.Class != controlstore.ClassForward || c.Peer != (controlstore.PeerIdentity{Role: controlstore.RoleReplica, ServerID: "b"}) {
				t.Errorf("replica %s serves a %v connection of %+v", r.id, c.Class, c.Peer)
			}
			b := make([]byte, len(request))
			if _, err := io.ReadFull(c, b); err != nil {
				t.Errorf("read the request: %v", err)
			}
			got <- b
			if _, err := c.Write(response); err != nil {
				t.Errorf("write the response: %v", err)
			}
		})
		a, b := d.start("a"), d.start("b")
		if _, err := a.dial(); !errors.Is(err, controlstore.ErrInvalid) {
			t.Errorf("DialLeader on the leader = %v, want ErrInvalid", err)
		}
		began := d.clk.Now()
		c, err := b.dial()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.Write(request); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(<-got, request) {
			t.Error("the leader read another request than the follower wrote")
		}
		if b, err := io.ReadAll(c); err != nil || !bytes.Equal(b, response) {
			t.Errorf("the follower read %d bytes, %v, want the %d of the response and its end", len(b), err, len(response))
		}
		if d.clk.Now() != began {
			t.Errorf("the request took %s", d.clk.Since(began))
		}
		synctest.Wait()
		for _, r := range []*replica{a, b} {
			r.office.mu.Lock()
			if n := len(r.office.streams); n != 0 {
				t.Errorf("replica %s keeps %d connections", r.id, n)
			}
			r.office.mu.Unlock()
		}
	})
}

// TestStreamWindow: who writes more than 256 KiB that the other side does not
// read waits, and goes on once it does.
func TestStreamWindow(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		read := make(chan int)
		d.serveWith(func(_ *replica, c *controlstore.PeerConn) {
			for n := range read {
				if _, err := io.CopyN(io.Discard, c, int64(n)); err != nil {
					t.Errorf("read: %v", err)
				}
			}
		})
		d.start("a")
		b := d.start("b")
		c, err := b.dial()
		if err != nil {
			t.Fatal(err)
		}
		const total = 1 << 20
		wrote := make(chan error, 1)
		go func() {
			_, err := c.Write(pattern(total))
			wrote <- err
		}()
		d.pass(time.Minute)
		if len(wrote) > 0 {
			t.Error("the write ended although nobody read")
		}
		d.db.mu.Lock()
		inMail := 0
		for _, l := range d.db.mail {
			inMail += len(l.Body)
		}
		d.db.mu.Unlock()
		if inMail != 0 {
			t.Errorf("%d bytes wait in the database", inMail)
		}
		for range 4 {
			read <- total / 4
			synctest.Wait()
		}
		close(read)
		if err := <-wrote; err != nil {
			t.Errorf("Write = %v", err)
		}
	})
}

// TestIdleStreamStaysOpen: a connection on which nothing is written stays open
// while both replicas live.
func TestIdleStreamStaysOpen(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		d.serveWith(func(_ *replica, c *controlstore.PeerConn) { _, _ = io.Copy(c, c) })
		d.start("a")
		b := d.start("b")
		c, err := b.dial()
		if err != nil {
			t.Fatal(err)
		}
		d.pass(time.Hour)
		if _, err := c.Write([]byte("still there")); err != nil {
			t.Fatal(err)
		}
		got := make([]byte, 11)
		if _, err := io.ReadFull(c, got); err != nil || string(got) != "still there" {
			t.Errorf("after an hour the leader answers %q, %v", got, err)
		}
	})
}

// TestBrokenStream: what breaks a connection shows as an error on both of its
// ends, and never as its end: a cut-off answer does not look complete.
func TestBrokenStream(t *testing.T) {
	type ends struct {
		d    *deployment
		a, b *replica
		// more has the leader write another byte.
		more chan struct{}
	}
	for name, tc := range map[string]struct {
		breaks func(e ends)
		within time.Duration
		says   string
	}{
		"the leader vanishes": {
			breaks: func(e ends) { e.a.crash() }, within: controlstore.SilenceLimit, says: controlstore.ErrSilent.Error(),
		},
		"the leader stops": {breaks: func(e ends) { e.a.stop() }, says: controlstore.ErrClosed.Error()},
		"a letter is lost": {
			breaks: func(e ends) {
				// The next letter to the follower goes missing.
				e.a.db.once("post", faultBroken)
				e.more <- struct{}{}
				synctest.Wait()
				e.more <- struct{}{}
			},
			says: errLetterLost.Error(),
		},
		"the database is away": {
			breaks: func(e ends) { e.d.db.stop(); e.d.t.Cleanup(e.d.db.serve) }, within: controlstore.SilenceLimit, says: controlstore.ErrSilent.Error(),
		},
	} {
		t.Run(name, func(t *testing.T) {
			bubble(t, func(t *testing.T, d *deployment) {
				served, more := make(chan error, 1), make(chan struct{})
				defer close(more)
				d.serveWith(func(_ *replica, c *controlstore.PeerConn) {
					_, _ = c.Write([]byte("the first half"))
					go func() {
						for range more {
							_, _ = c.Write([]byte("x"))
						}
					}()
					_, err := io.Copy(io.Discard, c)
					served <- err
				})
				a, b := d.start("a"), d.start("b")
				c, err := b.dial()
				if err != nil {
					t.Fatal(err)
				}
				half := make([]byte, 14)
				if _, err := io.ReadFull(c, half); err != nil {
					t.Fatal(err)
				}
				began := d.clk.Now()
				tc.breaks(ends{d: d, a: a, b: b, more: more})
				var rest []byte
				d.do("the connection over", time.Minute, func() { rest, err = io.ReadAll(c) })
				if err == nil || !strings.Contains(err.Error(), tc.says) || len(rest) != 0 {
					t.Errorf("the follower read %q, %v, want an error that says %q", rest, err, tc.says)
				}
				if took := d.clk.Since(began); took > tc.within {
					t.Errorf("the follower learned it after %s, want within %s", took, tc.within)
				}
				if _, err := c.Write([]byte("x")); err == nil || !strings.Contains(err.Error(), tc.says) {
					t.Errorf("Write on the broken connection = %v, want an error that says %q", err, tc.says)
				}
				d.until("over for the leader", time.Minute, func() bool { return len(served) == 1 })
				if err := <-served; err == nil {
					t.Error("the leader took the broken connection for one that ended")
				}
			})
		})
	}
}

// TestStreamOutlivesAHalt: what a replica asked of the leader before it halted is
// still answered, until the replica shuts down, so whoever had it forward its own
// removal learns what came of it.
func TestStreamOutlivesAHalt(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		halted := make(chan struct{})
		d.serveWith(func(r *replica, c *controlstore.PeerConn) {
			id := make([]byte, 1)
			if _, err := io.ReadFull(c, id); err != nil {
				t.Errorf("read the request: %v", err)
				return
			}
			if err := r.RemoveVoter(context.Background(), controlstore.ServerID(id), []byte("removed")); err != nil {
				t.Errorf("RemoveVoter = %v", err)
			}
			<-halted
			_, _ = io.WriteString(c, "removed")
		})
		_, b, _ := d.three()
		c, err := b.dial()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(c, "b"); err != nil {
			t.Fatal(err)
		}
		d.until("halted", time.Minute, func() bool { return b.Halted() != nil })
		if _, err := b.dial(); !errors.Is(err, controlstore.ErrHalted) {
			t.Errorf("DialLeader of a replica that halted = %v, want ErrHalted", err)
		}
		close(halted)
		if got, err := io.ReadAll(c); err != nil || string(got) != "removed" {
			t.Errorf("the replica that halted reads %q, %v, want the answer and its end", got, err)
		}
	})
}

// TestStreamOverrun: a replica that sends more than its window, or takes back
// credit, loses its connection.
func TestStreamOverrun(t *testing.T) {
	for name, letters := range map[string]func(s *stranger, to *replica, id string){
		"too many bytes": func(s *stranger, to *replica, id string) {
			for i := range 6 {
				s.write(to, "b", envelope{Type: letterData, ID: id, Seq: uint64(2 + i)}, strings.Repeat("x", streamChunk))
			}
		},
		"more credit than the window": func(s *stranger, to *replica, id string) {
			s.write(to, "b", envelope{Type: letterCredit, ID: id, Seq: 2, Credit: 1}, "")
		},
		"negative credit": func(s *stranger, to *replica, id string) {
			s.write(to, "b", envelope{Type: letterCredit, ID: id, Seq: 2, Credit: -1}, "")
		},
	} {
		t.Run(name, func(t *testing.T) {
			bubble(t, func(t *testing.T, d *deployment) {
				release := make(chan struct{})
				d.serveWith(func(_ *replica, _ *controlstore.PeerConn) { <-release })
				a := d.start("a")
				d.start("b")
				s := d.stranger()
				s.write(a, "b", envelope{Type: letterOpen, ID: "c", Seq: 1}, "")
				if e, _, ok := s.read(); !ok || e.Type != letterAccept {
					t.Fatalf("the leader answers %+v", e)
				}
				letters(s, a, "c")
				for {
					e, _, ok := s.read()
					if !ok {
						t.Error("the connection is still open")
					}
					if !ok || e.Type == letterReset && e.Detail == errOverrun.Error() {
						break
					}
				}
				close(release)
			})
		})
	}
}

// TestStreamLimit: a follower dials no connection past those that it may have,
// and the leader refuses the next one past those that it may serve, whichever
// follower it comes from. Either says so, and has room again once one ends.
func TestStreamLimit(t *testing.T) {
	for name, tc := range map[string]struct {
		// others are the connections that another follower has, and asked is how
		// often the leader is asked for one.
		others, asked int
	}{
		"of a follower": {others: 0, asked: testStreams},
		"of the leader": {others: 3, asked: testStreams + 1},
	} {
		t.Run(name, func(t *testing.T) {
			bubble(t, func(t *testing.T, d *deployment) {
				d.serveWith(func(_ *replica, c *controlstore.PeerConn) { _, _ = io.Copy(io.Discard, c) })
				_, b, c := d.three()
				var open []net.Conn
				for i := range testStreams {
					r := b
					if i < tc.others {
						r = c
					}
					conn, err := r.dial()
					if err != nil {
						t.Fatal(err)
					}
					open = append(open, conn)
				}
				if _, err := b.dial(); !errors.Is(err, controlstore.ErrNoLeader) || !strings.Contains(err.Error(), "4 connections between the replicas are open") {
					t.Errorf("DialLeader past the limit = %v, want RZ-CP-004 that says so", err)
				}
				asked := 0
				for _, l := range d.letters() {
					if l.Type == letterOpen {
						asked++
					}
				}
				if asked != tc.asked {
					t.Errorf("the leader was asked for %d connections, want %d", asked, tc.asked)
				}
				_ = open[0].Close()
				synctest.Wait()
				if _, err := b.dial(); err != nil {
					t.Errorf("DialLeader once a connection ended = %v", err)
				}
			})
		})
	}
}

// TestPingWithoutRoom: a ping that finds no room in the outbox, as when
// thousands of connections send theirs at once, goes out a little later, so the
// connections of a busy replica stay open.
func TestPingWithoutRoom(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		d.serveWith(func(_ *replica, c *controlstore.PeerConn) { _, _ = io.Copy(c, c) })
		a, b := d.start("a"), d.start("b")
		c, err := b.dial()
		if err != nil {
			t.Fatal(err)
		}
		opened := d.clk.Now()
		at := func(since time.Duration) { d.pass(opened.Add(since).Sub(d.clk.Now())) }
		for i := range 2 {
			due := time.Duration(i+1) * pingInterval
			at(due - time.Millisecond)
			held := make(chan struct{})
			a.db.faulty(func(op string) fault {
				if op == "post" {
					<-held
				}
				return faultNone
			})
			// The writer takes what one transaction does, and then the rest waits.
			for range 2 {
				for a.office.trySend(outgoing{to: "nobody", envelope: envelope{Type: letterPing}}) {
				}
				synctest.Wait()
			}
			at(due + time.Millisecond)
			close(held)
		}
		at(3 * pingInterval)
		if _, err := c.Write([]byte("still there")); err != nil {
			t.Fatal(err)
		}
		got := make([]byte, 11)
		if _, err := io.ReadFull(c, got); err != nil || string(got) != "still there" {
			t.Errorf("the leader answers %q, %v", got, err)
		}
	})
}

// TestDialTheNextLeader: a follower that dials a leader which vanished reaches
// the one that leads by then, and gets RZ-CP-004 when nobody leads.
func TestDialTheNextLeader(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		d.serveWith(func(r *replica, c *controlstore.PeerConn) { _, _ = c.Write([]byte(r.id)) })
		a, b, c := d.three()
		d.pass(time.Second)
		// The first follower to look takes the expired lease.
		b.db.refuse("take")
		a.crash()
		conn, err := b.dial()
		if err != nil {
			t.Fatalf("DialLeader = %v", err)
		}
		if got, err := io.ReadAll(conn); err != nil || string(got) != "c" {
			t.Errorf("replica %q answers, %v, want c", got, err)
		}
		c.crash()
		if _, err := b.dial(); !errors.Is(err, controlstore.ErrNoLeader) {
			t.Errorf("DialLeader without a leader = %v, want RZ-CP-004", err)
		}
	})
}

// TestDialWithoutAHandler: a leader that serves no forwarded connections refuses
// them at once.
func TestDialWithoutAHandler(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		d.start("a")
		b := d.start("b")
		began := d.clk.Now()
		if _, err := b.dial(); !errors.Is(err, controlstore.ErrNoLeader) || !strings.Contains(err.Error(), "does not lead") {
			t.Errorf("DialLeader = %v, want a refusal", err)
		}
		if d.clk.Now() != began {
			t.Errorf("the refusal took %s", d.clk.Since(began))
		}
	})
}

// TestSmallWritesShareLetters: many small writes of one connection that wait for
// a transaction go out together in the next one.
func TestSmallWritesShareLetters(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		d.serveWith(func(_ *replica, c *controlstore.PeerConn) { _, _ = io.Copy(io.Discard, c) })
		d.start("a")
		b := d.start("b")
		c, err := b.dial()
		if err != nil {
			t.Fatal(err)
		}
		var mu sync.Mutex
		posts, held := 0, make(chan struct{})
		b.db.faulty(func(op string) fault {
			if op == "post" {
				mu.Lock()
				posts++
				mu.Unlock()
				<-held
			}
			return faultNone
		})
		go func() {
			for range 1000 {
				if _, err := c.Write(make([]byte, 100)); err != nil {
					t.Errorf("Write = %v", err)
				}
			}
		}()
		synctest.Wait()
		close(held)
		synctest.Wait()
		mu.Lock()
		defer mu.Unlock()
		if posts > 3 {
			t.Errorf("1000 writes of 100 bytes took %d transactions, want the first's and a few for all others", posts)
		}
	})
}
