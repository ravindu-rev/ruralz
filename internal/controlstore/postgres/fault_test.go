// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
)

// trap is what the fakes of one replica call at each of their uses: its
// database, its clocks, its key-encryption key and its handlers. Once a test has
// set it, the next use in the function that the test names panics.
type trap struct {
	// log is what the replica logs.
	log *goroutinetest.Log

	mu  sync.Mutex
	use func()
	// refused is the kind of transaction that the database refuses, if any.
	refused string
}

// set names the function, as a stack shows it, such as "(*Store).renew(".
func (p *trap) set(place string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.use = goroutinetest.PanicIn(place)
}

// refuse has the database refuse the transactions of the kind op.
func (p *trap) refuse(op string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.refused = op
}

// used is what the fakes call.
func (p *trap) used() {
	p.mu.Lock()
	use := p.use
	p.mu.Unlock()
	if use != nil {
		use()
	}
}

// fate is what becomes of a transaction of the kind op.
func (p *trap) fate(op string) fault {
	p.used()
	p.mu.Lock()
	defer p.mu.Unlock()
	if op == p.refused {
		return faultRefused
	}
	return faultNone
}

// trapKEK is a key-encryption key with a trap.
type trapKEK struct {
	testKEK
	p *trap
}

// Derive implements KEK.
func (k trapKEK) Derive(purpose string, salt []byte) ([]byte, error) {
	k.p.used()
	return k.testKEK.Derive(purpose, salt)
}

// trapped gives the replicas a, b and c fakes with a trap each, which it returns.
// They echo what a connection carries, and answer status requests. served gets how
// each connection ended for the leader.
func (d *deployment) trapped() (traps map[controlstore.ServerID]*trap, served chan error) {
	traps, served = map[controlstore.ServerID]*trap{"a": {}, "b": {}, "c": {}}, make(chan error, 2*testStreams)
	d.tweak = func(r *replica, cfg *Config) {
		p := traps[r.id]
		cfg.Logger, p.log = goroutinetest.NewLog()
		cfg.Clock, cfg.waits = goroutinetest.OnUse(d.clk, p.used), goroutinetest.OnUse(d.clk, p.used)
		cfg.KEK = trapKEK{testKEK: testKEK("the key of the deployment"), p: p}
		cfg.ConfigDigest = func() string {
			p.used()
			return ""
		}
		cfg.StatusHandler = func(ctx context.Context, from controlstore.PeerIdentity, kind string, payload json.RawMessage) (json.RawMessage, error) {
			p.used()
			return echoStatus(r)(ctx, from, kind, payload)
		}
		cfg.ForwardHandler = func(_ context.Context, c *controlstore.PeerConn) {
			word := make([]byte, len(hello))
			for {
				if _, err := io.ReadFull(c, word); err != nil {
					served <- err
					return
				}
				p.used()
				_, _ = c.Write(word)
			}
		}
		r.db.faulty(p.fate)
	}
	return traps, served
}

// hello is what these tests have a connection echo.
const hello = "hello"

// talk has the leader echo a word on a connection to it while time passes.
func (r *replica) talk(c net.Conn) error {
	r.d.t.Helper()
	var err error
	r.d.do("the connection echoes", time.Minute, func() {
		if _, err = c.Write([]byte(hello)); err == nil {
			_, err = io.ReadFull(c, make([]byte, len(hello)))
		}
	})
	return err
}

// runs has Run watch the replica. It returns what Run panicked with by then, nil
// while it did not.
func (r *replica) runs() func() *goroutine.Fault {
	s := r.Store
	var fault atomic.Pointer[goroutine.Fault]
	go func() { fault.Store(goroutinetest.Caught(func() { s.Run(r.d.t.Context()) })) }()
	return func() *goroutine.Fault {
		synctest.Wait()
		return fault.Load()
	}
}

// ends shuts the replica down while time passes, and returns what Shutdown
// panicked with, or nil.
func (r *replica) ends() (fault *goroutine.Fault) {
	r.d.t.Helper()
	s := r.Store
	r.d.do("replica "+string(r.id)+" stopped", time.Minute, func() {
		fault = goroutinetest.Caught(func() { _ = s.Shutdown(context.Background()) })
	})
	r.Store = nil
	return fault
}

// startsAgain checks that nothing of the replica, which stopped, still holds its
// data directory.
func (r *replica) startsAgain() {
	r.d.t.Helper()
	r.open()
	r.joined()
}

// openStreams returns how many connections the replica has open.
func (r *replica) openStreams() int {
	r.office.mu.Lock()
	defer r.office.mu.Unlock()
	return len(r.office.streams)
}

// TestStoreFault: a panic in a goroutine of the store, or in the callback of a
// timer, goes on in Run, or in Shutdown where nobody runs Run, and only once. By
// then the replica holds nothing any more: another one leads at once, and it
// starts again in its data directory.
func TestStoreFault(t *testing.T) {
	// commits has the leader add an entry that references an object.
	commits := func(t *testing.T, d *deployment, _ *replica, _ *trap) {
		t.Helper()
		d.leader().mustPropose(plan("r1", object(controlstore.KindPlan, "nodes")))
	}
	for name, tc := range map[string]struct {
		// leads says that the panic is one of the replica that leads.
		leads bool
		place string
		// act has it come to the panic, for which else the time has to pass.
		act func(t *testing.T, d *deployment, r *replica, p *trap)
	}{
		"a look at the log": {place: "(*Store).applyNew("},
		"a renewal":         {leads: true, place: "(*Store).renew("},
		"an entry": {leads: true, place: "(*Store).write(", act: func(t *testing.T, _ *deployment, r *replica, _ *trap) {
			if _, err := r.propose(audit("x")); !errors.Is(err, controlstore.ErrClosed) {
				t.Errorf("Propose = %v, want ErrClosed", err)
			}
		}},
		"the end of the lease": {leads: true, place: "(*Store).expired(", act: func(_ *testing.T, _ *deployment, _ *replica, p *trap) {
			p.refuse("renew")
		}},
		"a fetch of content": {place: "(*Store).fetchLoop(", act: commits},
		"a status report":    {place: "(*Store).reportOnce("},
		"a snapshot": {leads: true, place: "(*Store).takeSnapshot(", act: func(_ *testing.T, _ *deployment, r *replica, _ *trap) {
			r.logged.Store(snapshotBytes)
			signal(r.snapshotCh)
		}},
		"the removal of old letters": {leads: true, place: "(*Store).dropOldMail("},
		"the removal of old content": {leads: true, place: "(*Store).sweepContent("},
		"the audit retention":        {leads: true, place: "(*Keeper).auditLoop(", act: commits},
		"a letter on its way out":    {place: "(*office).post("},
		"an announcement":            {leads: true, place: "(*office).announce(", act: commits},
		"a look at the mailbox":      {place: "(*office).take("},
		"a mailbox that opens": {place: "(*office).openMailbox(", act: func(_ *testing.T, _ *deployment, r *replica, _ *trap) {
			// The connection of the one that is open breaks.
			r.db.cutOff(errors.New("no route to the database"))
			r.db.cutOff(nil)
		}},
	} {
		for how, watched := range map[string]bool{"goes on in Run": true, "goes on in Shutdown": false} {
			t.Run(name+" "+how, func(t *testing.T) {
				bubble(t, func(t *testing.T, d *deployment) {
					traps, _ := d.trapped()
					r, b, _ := d.three()
					if !tc.leads {
						r = b
					}
					ran := func() *goroutine.Fault { return nil }
					if watched {
						ran = r.runs()
					}
					traps[r.id].set(tc.place)
					if tc.act != nil {
						tc.act(t, d, r, traps[r.id])
					}
					d.until("a panic in "+tc.place, 2*contentInterval, func() bool { return isClosed(r.wg.Faulted()) })
					began := d.clk.Now()
					ended := ran()
					stopped := r.ends()
					if watched {
						goroutinetest.Check(t, ended)
						if stopped != nil {
							t.Errorf("the panic went on in Shutdown too: %v", stopped)
						}
					} else {
						goroutinetest.Check(t, stopped)
					}
					d.await().mustPropose(audit("after"))
					if took := d.clk.Since(began); took != 0 {
						t.Errorf("another replica leads after %s, want it to at once\n%s", took, d.describe())
					}
					r.startsAgain()
				})
			})
		}
	}
}

// TestHandOverFault: who hands the leadership over hears at once that the store
// panicked over it, and another replica leads.
func TestHandOverFault(t *testing.T) {
	for name, hand := range map[string]func(r *replica) error{
		"a transfer":  func(r *replica) error { return r.TransferLeadership(context.Background(), r.id) },
		"a step down": func(r *replica) error { return r.StepDown(context.Background()) },
	} {
		t.Run(name, func(t *testing.T) {
			bubble(t, func(t *testing.T, d *deployment) {
				traps, _ := d.trapped()
				a, _, _ := d.three()
				ran := a.runs()
				traps[a.id].set("(*Store).giveUp(")
				began := d.clk.Now()
				var err error
				d.do("the call over", time.Minute, func() { err = hand(a) })
				if !errors.Is(err, controlstore.ErrNoLeader) || !errors.Is(err, controlstore.ErrClosed) {
					t.Errorf("the call = %v, want RZ-CP-004 that the store closed", err)
				}
				goroutinetest.Check(t, ran())
				if l := d.leader(); l == nil || l == a || d.clk.Now() != began {
					t.Errorf("after %s no other replica leads\n%s", d.clk.Since(began), d.describe())
				}
			})
		})
	}
}

// TestClaimFault: while a replica takes the lease, calls wait for what comes of
// it, and they end at once when that is a panic.
func TestClaimFault(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		traps, _ := d.trapped()
		a, b := d.start("a"), d.start("b")
		ran := b.runs()
		traps[b.id].set("(*access).take(")
		a.stop()
		goroutinetest.Check(t, ran())
		began := d.clk.Now()
		if _, err := b.sendStatus("acks", "1"); !errors.Is(err, controlstore.ErrNoLeader) {
			t.Errorf("SendStatus = %v, want RZ-CP-004", err)
		}
		if _, err := b.dial(); !errors.Is(err, controlstore.ErrNoLeader) {
			t.Errorf("DialLeader = %v, want RZ-CP-004", err)
		}
		if _, err := b.propose(audit("x")); !errors.Is(err, controlstore.ErrNoLeader) {
			t.Errorf("Propose = %v, want RZ-CP-004", err)
		}
		if took := d.clk.Since(began); took != 0 {
			t.Errorf("the calls took %s", took)
		}
	})
}

// TestShutdownFault: a panic in one step of the stop goes on in Shutdown after
// the others, so nothing of the replica is left.
func TestShutdownFault(t *testing.T) {
	for name, tc := range map[string]struct {
		leads bool
		place string
	}{
		"the release of the lease":     {leads: true, place: "(*Store).giveUp("},
		"the last letters":             {place: "(*office).post("},
		"the removal of its letters":   {place: "(*office).dropMail("},
		"the end of the connections":   {place: "(*access).close("},
		"the end of a term":            {leads: true, place: "(*Store).leadsNoLonger("},
		"the end of an open stream":    {place: "(*stream).unwatch("},
		"the leader's end of a stream": {leads: true, place: "(*stream).unwatch("},
	} {
		t.Run(name, func(t *testing.T) {
			bubble(t, func(t *testing.T, d *deployment) {
				traps, _ := d.trapped()
				r, b, _ := d.three()
				conn, err := b.dial()
				if err != nil {
					t.Fatal(err)
				}
				if !tc.leads {
					r = b
				}
				traps[r.id].set(tc.place)
				if fault := r.ends(); strings.HasPrefix(tc.place, "(*stream).") {
					// What ends a stream is the fault of the stream alone.
					if fault != nil {
						t.Errorf("Shutdown panicked: %v", fault)
					}
					traps[r.id].log.Fault(t, "connection between replicas panicked")
				} else {
					goroutinetest.Check(t, fault)
				}
				if _, err := conn.Write([]byte(hello)); err == nil {
					t.Error("the connection outlived the replica")
				}
				r.startsAgain()
				d.await().mustPropose(audit("after"))
			})
		})
	}
}

// TestConnectionFault: a panic in a goroutine of a connection between replicas,
// or in the callback of one of its timers, ends that connection: both of its ends
// read that the replica had an internal error, and never that it ended in order.
// The replica logs it once, and its other connection goes on.
func TestConnectionFault(t *testing.T) {
	for name, tc := range map[string]struct {
		// dials says that the panic is one of the replica that dialed, and not of
		// the leader.
		dials bool
		place string
		// idle says that the panic needs no use of the connection, and so it may be
		// either of the two that ends.
		idle bool
	}{
		"its handler":                      {place: "(*office).serveOpen("},
		"what comes to the leader":         {place: "(*stream).take("},
		"what comes to the other replica":  {dials: true, place: "(*stream).take("},
		"a sign of life of the leader":     {place: "(*stream).sayAlive(", idle: true},
		"a sign of life of the other":      {dials: true, place: "(*stream).sayAlive(", idle: true},
		"the leader's wait for a sign":     {place: "(*stream).patience(", idle: true},
		"the other replica's wait for one": {dials: true, place: "(*stream).patience(", idle: true},
	} {
		t.Run(name, func(t *testing.T) {
			bubble(t, func(t *testing.T, d *deployment) {
				traps, served := d.trapped()
				a, b := d.start("a"), d.start("b")
				ran := []func() *goroutine.Fault{a.runs(), b.runs()}
				var conns []net.Conn
				for range 2 {
					c, err := b.dial()
					if err != nil {
						t.Fatal(err)
					}
					if err := b.talk(c); err != nil {
						t.Fatal(err)
					}
					conns = append(conns, c)
				}
				at, other := a, b
				if tc.dials {
					at, other = b, a
				}
				traps[at.id].set(tc.place)
				if tc.idle {
					d.pass(2 * controlstore.SilenceLimit)
				}
				began := d.clk.Now()
				broke := 0
				for _, c := range conns {
					if err := b.talk(c); err != nil {
						broke++
						if !strings.Contains(err.Error(), errPanicked.Error()) {
							t.Errorf("the connection ended with %v, want %v", err, errPanicked)
						}
					}
				}
				if broke != 1 || d.clk.Now() != began {
					t.Errorf("%d of the 2 connections broke, after %s, want one, at once", broke, d.clk.Since(began))
				}
				traps[at.id].log.Fault(t, "connection between replicas panicked", "server_id="+string(other.id))
				if got := traps[other.id].log.Records("connection between replicas panicked"); len(got) != 0 {
					t.Errorf("replica %s logs %q", other.id, got)
				}
				if tc.place != "(*office).serveOpen(" {
					if err := <-served; !strings.Contains(err.Error(), errPanicked.Error()) {
						t.Errorf("the leader read %v, want %v", err, errPanicked)
					}
				}
				for _, r := range []*replica{a, b} {
					if n := r.openStreams(); n != 1 {
						t.Errorf("replica %s keeps %d connections, want the one that works", r.id, n)
					}
				}
				for _, fault := range ran {
					if f := fault(); f != nil {
						t.Errorf("Run panicked: %v", f)
					}
				}
			})
		})
	}
}

// brokenEnd is the office's end of a stream, which panics over what is read from
// it or written to it.
type brokenEnd struct {
	net.Conn
	read, write bool
}

// Read implements net.Conn.
func (b brokenEnd) Read(p []byte) (int, error) {
	n, err := b.Conn.Read(p)
	if b.read {
		goroutinetest.Panic()
	}
	return n, err
}

// Write implements net.Conn.
func (b brokenEnd) Write(p []byte) (int, error) {
	if b.write {
		goroutinetest.Panic()
	}
	return b.Conn.Write(p)
}

// TestConnectionLoopFault: a panic in one of the two loops that carry the bytes of
// a connection ends the connection, and the loop of the other direction too.
func TestConnectionLoopFault(t *testing.T) {
	for name, tc := range map[string]struct {
		end brokenEnd
		use func(c *stream)
	}{
		"what it sends": {end: brokenEnd{read: true}, use: func(c *stream) { _, _ = c.outer.Write([]byte(hello)) }},
		"what it receives": {end: brokenEnd{write: true}, use: func(c *stream) {
			c.receive(envelope{Type: letterData, Seq: 1}, []byte(hello))
		}},
	} {
		t.Run(name, func(t *testing.T) {
			bubble(t, func(t *testing.T, d *deployment) {
				traps, _ := d.trapped()
				a, b := d.start("a"), d.start("b")
				ran := b.runs()
				c, err := b.office.newStream(a.id, a.process, 0, newID(), 1)
				if err != nil {
					t.Fatal(err)
				}
				tc.end.Conn = c.inner
				c.inner = tc.end
				if !c.start() {
					t.Fatal("the connection does not start")
				}
				tc.use(c)
				synctest.Wait()
				if _, err := (streamConn{Conn: c.outer, c: c}).Read(make([]byte, 1)); !errors.Is(err, errPanicked) {
					t.Errorf("Read = %v, want %v", err, errPanicked)
				}
				if n := b.openStreams(); n != 0 {
					t.Errorf("the replica keeps %d connections", n)
				}
				traps[b.id].log.Fault(t, "connection between replicas panicked", "server_id=a")
				if f := ran(); f != nil {
					t.Errorf("Run panicked: %v", f)
				}
			})
		})
	}
}

// TestLetterFault: a letter whose delivery panics is dropped, and the one behind
// it arrives. The log tells who wrote it.
func TestLetterFault(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		traps, _ := d.trapped()
		a, b := d.start("a"), d.start("b")
		ran := a.runs()
		s := d.stranger()
		ask := func(id string) letter {
			return s.seal(a, b.id, envelope{Type: letterAsk, ID: id}, `{"kind":"acks","payload":1}`)
		}
		traps[a.id].set("(*opener).open(")
		s.post(ask("first"), ask("second"))
		if e, payload, ok := s.read(); !ok || e.ID != "second" || !strings.Contains(payload, "b to a: acks 1") {
			t.Errorf("the answer is %+v %s, %v, want the one to the second letter", e, payload, ok)
		}
		if e, _, ok := s.read(); ok {
			t.Errorf("one letter more came: %+v", e)
		}
		traps[a.id].log.Fault(t, "letter panic recovered", "server_id=b", "kek_id="+testKEK("the key of the deployment").ID())
		if f := ran(); f != nil {
			t.Errorf("Run panicked: %v", f)
		}
	})
}

// TestStatusRequestFault: a status request whose handler panics is answered at
// once, and gives its place back: as many as the leader serves at once may panic,
// and the next one is served.
func TestStatusRequestFault(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		traps, _ := d.trapped()
		a, b := d.start("a"), d.start("b")
		ran := a.runs()
		began := d.clk.Now()
		const message = "status request panic recovered"
		for i := range servedAsks {
			traps[a.id].set("(*Keeper).serveStatus(")
			if _, err := b.sendStatus("acks", "1"); !errors.Is(err, controlstore.ErrNoLeader) || !strings.Contains(err.Error(), errPanicked.Error()) {
				t.Fatalf("SendStatus = %v, want RZ-CP-004 that says %q", err, errPanicked)
			}
			if i == 0 {
				traps[a.id].log.Fault(t, message, "server_id=b")
			}
		}
		if got, err := b.sendStatus("acks", "1"); err != nil || got != "b to a: acks 1" {
			t.Errorf("the next SendStatus = %q, %v", got, err)
		}
		if took := d.clk.Since(began); took != 0 {
			t.Errorf("the requests took %s", took)
		}
		if n := len(traps[a.id].log.Records(message)); n != servedAsks {
			t.Errorf("the log tells of %d panics, want %d", n, servedAsks)
		}
		if f := ran(); f != nil {
			t.Errorf("Run panicked: %v", f)
		}
	})
}

// TestSnapshotFault: a panic while a snapshot is written goes on in the function
// that ends its reading, and what was read until then does not look complete.
func TestSnapshotFault(t *testing.T) {
	body, end := encoded(nil)
	if b, err := io.ReadAll(body); !errors.Is(err, errCutShort) || len(b) != 0 {
		t.Errorf("the snapshot reads %d bytes, %v, want %v", len(b), err, errCutShort)
	}
	if fault := goroutinetest.Caught(end); fault == nil || !strings.Contains(string(fault.Stack), "(*Snapshot).WriteTo(") {
		t.Errorf("the end of the reading raises %v, want the panic of the writing", fault)
	}
}

// secretURL is the connection string of these tests.
const secretURL = "postgresql://someone:s3cret@127.0.0.1:1/store" //nolint:gosec // G101: a password of no database.

// brokenURL returns the function that returns the connection string, whose uses
// panic with it once each of the two pools has read it, before the first connection.
func brokenURL() func() (string, error) {
	var uses atomic.Int64
	return func() (string, error) {
		if uses.Add(1) > 2 {
			panic("cannot use " + secretURL)
		}
		return secretURL, nil
	}
}

// TestOpeningFault: a panic while a connection to the database opens, on a
// goroutine of pgx, is a connection that did not open. Its error names no part of
// the connection string, and who opened the database hears of the panic.
func TestOpeningFault(t *testing.T) {
	withoutEnvironment(t)
	heard := make(chan goroutine.Fault, 2)
	d, err := openDatabase(t.Context(), brokenURL(), migrations(), clocktest.New(testStart), func(f goroutine.Fault) { heard <- f })
	if err != nil {
		t.Fatal(err)
	}
	defer d.close()
	for name, call := range map[string]func() error{
		"a short transaction": func() error { return second(d.observe(t.Context(), 0)) },
		"a bulk transaction":  func() error { return second(d.content(t.Context(), chainStart("x"))) },
	} {
		err := call()
		if !errors.Is(err, errOpenPanicked) || errors.Is(err, errOutcomeUnknown) {
			t.Errorf("%s = %v, want %v, and that it changed nothing", name, err, errOpenPanicked)
		}
		wantNoPart(t, err, "someone", "s3cret", "127.0.0.1")
		select {
		case f := <-heard:
			if f.Type() != "string" || !strings.Contains(string(f.Stack), "(*database).configure(") {
				t.Errorf("%s: a panic of %s with the stack\n%s", name, f.Type(), f.Stack)
			}
		default:
			t.Errorf("%s: nobody heard of the panic", name)
		}
	}
	if len(heard) != 0 {
		t.Error("a panic was heard of twice")
	}
}

// TestOpeningFaultOfAStore: the store logs a panic while a connection to its
// database opens, without what it panicked with, and tries again like after any
// connection that does not open.
func TestOpeningFaultOfAStore(t *testing.T) {
	withoutEnvironment(t)
	clk := clocktest.New(testStart)
	logger, log := goroutinetest.NewLog()
	s, err := Open(Config{
		DataDir: filepath.Join(t.TempDir(), "a"), ServerID: "a", Address: address("a"), BinaryVersion: testVersion,
		KEK: testKEK("the key"), MaxStreams: 1, Logger: logger, URL: brokenURL(), Clock: clk, waits: clk,
		jitter: func(time.Duration) time.Duration { return 0 },
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	ended := goroutinetest.Run(t, "Run", func() { s.Run(ctx) })
	// attempt waits until the loop waits for the time of its next one.
	attempt := func(at time.Time) {
		t.Helper()
		if err := clk.BlockUntilDue(t.Context(), at); err != nil {
			t.Fatal(err)
		}
	}
	next := testStart.Add(s.backoff(0))
	attempt(next)
	if why := s.Waiting(); why != errOpenPanicked.Error() {
		t.Errorf("the store waits because %q, want %q", why, errOpenPanicked)
	}
	clk.Set(next)
	attempt(next.Add(s.backoff(1)))
	records := log.Records("database connection panic recovered")
	if len(records) != 2 || !strings.Contains(records[0], "panic_type=string") || !strings.Contains(records[0], "(*database).configure(") {
		t.Errorf("the log tells of the panics of 2 attempts with\n%s", records)
	}
	if strings.Contains(log.String(), "s3cret") {
		t.Errorf("the log holds the password:\n%s", log)
	}
	if err := s.Shutdown(t.Context()); err != nil {
		t.Errorf("Shutdown = %v", err)
	}
	cancel()
	if fault := ended(); fault != nil {
		t.Errorf("Run panicked: %v", fault)
	}
}

// TestVacantFault: a panic while a connection opens goes on in CheckVacant and in
// Restore, which one command runs, once what they began is undone.
func TestVacantFault(t *testing.T) {
	withoutEnvironment(t)
	var backup []byte
	bubble(t, func(_ *testing.T, d *deployment) { _, backup = backedUp(d) })
	dir := filepath.Join(t.TempDir(), "restored")
	for name, call := range map[string]func() error{
		"CheckVacant": func() error { return CheckVacant(t.Context(), brokenURL()) },
		"Restore": func() error {
			return second(Restore(t.Context(), bytes.NewReader(backup), RestoreConfig{
				DataDir: dir, URL: brokenURL(), BinaryVersion: testVersion,
				Plan: controlstore.RestorePlan{
					ServerID: "restored", Address: address("restored"), Fork: []byte("fork"), At: testStart,
					AnchorSet: controlstore.AnchorSet{Version: 9, Epoch: 9, Signed: []byte("root")},
				},
			}))
		},
	} {
		var err error
		fault := goroutinetest.Caught(func() { err = call() })
		if fault == nil || !strings.Contains(string(fault.Stack), "(*database).configure(") {
			t.Errorf("%s = %v, %v, want the panic to go on", name, err, fault)
		}
	}
	if left := leftBehind(dir, ""); left != "" {
		t.Errorf("Restore left %s", left)
	}
}
