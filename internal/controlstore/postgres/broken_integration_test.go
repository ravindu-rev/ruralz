// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package postgres

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/controlstoretest/postgresserver"
	"github.com/ravindu-rev/ruralz/internal/testkit/faultproxy"
)

// gate is the way to a server, on which a test can keep back what one side
// says, and cut every connection.
type gate struct {
	t *testing.T
	p *faultproxy.Proxy

	mu sync.Mutex
	// shut is the direction in which nothing goes through, and kept is closed
	// once something waits there.
	shut faultproxy.Direction
	kept chan struct{}
	// word is what a replica has to say before the gate shuts in the direction
	// then, "" when it shuts at once.
	word string
	then faultproxy.Direction
}

// gate puts a gate in front of the server.
func (s *server) gate(t *testing.T) *gate {
	t.Helper()
	g := &gate{t: t}
	p, err := faultproxy.Start(t.Context(), faultproxy.Config{
		Upstream: s.Addr(),
		ConnTap:  func(faultproxy.ConnInfo) faultproxy.ConnHooks { return faultproxy.ConnHooks{Hold: g.hold} },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Close() })
	g.p = p
	return g
}

// hold keeps back a chunk of the direction that is shut, for good.
func (g *gate) hold(dir faultproxy.Direction, b []byte, _ func()) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.word != "" && dir == faultproxy.Up && holds(b, g.word) {
		g.shut, g.word = g.then, ""
	}
	if dir != g.shut {
		return false
	}
	select {
	case <-g.kept:
	default:
		close(g.kept)
	}
	return true
}

// keep shuts the gate in one direction, and returns a channel that is closed
// once something waits there.
func (g *gate) keep(dir faultproxy.Direction) <-chan struct{} {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.shut, g.kept = dir, make(chan struct{})
	return g.kept
}

// keepFrom shuts the gate in one direction once a replica says word, which it
// must say in the clear, and returns a channel that is closed once something
// waits there.
func (g *gate) keepFrom(word string, dir faultproxy.Direction) <-chan struct{} {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.word, g.then, g.kept = word, dir, make(chan struct{})
	return g.kept
}

// cut ends every connection, and loses what was kept back. New ones get
// through.
func (g *gate) cut() {
	g.t.Helper()
	g.mu.Lock()
	g.shut = 0
	g.mu.Unlock()
	for _, m := range []faultproxy.Mode{faultproxy.Reset{}, faultproxy.Pass{}} {
		if err := g.p.SetMode(m); err != nil {
			g.t.Fatal(err)
		}
	}
}

// url returns the connection string of the owner through the gate.
func (g *gate) url(s *server) string { return s.URL(postgresserver.Owner(), s.Via(g.p.Addr())) }

// written returns what the entries of the log hold, as the superuser sees it.
func written(t *testing.T, admin *pgx.Conn) []string {
	t.Helper()
	rows, err := admin.Query(t.Context(), `SELECT convert_from(data, 'UTF8') FROM ruralz.entry ORDER BY index`)
	if err != nil {
		t.Fatal(err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// leading returns a replica at d that holds the lease of a new deployment.
func leading(t *testing.T, d *database) *fellow {
	t.Helper()
	r := &rig{t: t, open: func(int) tables { return d }}
	f := r.fellow("a")
	f.lead(1)
	return f
}

// TestCommitOfUnknownOutcome breaks the connection of an append before its statement
// reached the server, and before the answer came back. The replica knows
// neither from the other, until settle tells it where the log ends.
func TestCommitOfUnknownOutcome(t *testing.T) {
	for _, tc := range []struct {
		name string
		lost faultproxy.Direction
		want []string
	}{
		{"request lost", faultproxy.Up, []string{"one"}},
		{"answer lost", faultproxy.Down, []string{"one", "two"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := process(t, postgresserver.Options{TLS: true})
			g := s.gate(t)
			admin := s.admin(t, postgresserver.Database)
			f := leading(t, open(t, g.url(s), migrations(), clocktest.New(testStart)))
			f.write("one")
			es := f.entries("two")
			kept := g.keep(tc.lost)
			ended := make(chan error, 1)
			go func() {
				_, err := f.append(t.Context(), f.l, es, 0)
				ended <- err
			}()
			<-kept
			until(t, "the log as it has to be", func() bool { return slices.Equal(written(t, admin), tc.want) })
			g.cut()
			if err := <-ended; !errors.Is(err, errOutcomeUnknown) {
				t.Errorf("append whose connection broke = %v, want %v", err, errOutcomeUnknown)
			}
			term, head, err := f.settle(t.Context(), f.l, "settled")
			if err != nil || term != 2 || head.Index != uint64(len(tc.want)) {
				t.Errorf("settle = %d, %d, %v, want the term 2 and the entry %d", term, head.Index, err, len(tc.want))
			}
			if ok, err := f.append(t.Context(), f.l, es, 0); ok || err != nil {
				t.Errorf("the append of the term before, once more = %v, %v, want false", ok, err)
			}
			if got := written(t, admin); !slices.Equal(got, tc.want) {
				t.Errorf("the log holds %q, want %q", got, tc.want)
			}
		})
	}
}

// TestStalledDatabase checks that no transaction waits for ever for a server
// that says nothing any more, and that no broken connection keeps the next one
// from its place in the pool.
func TestStalledDatabase(t *testing.T) {
	s := process(t, postgresserver.Options{})
	g, clk := s.gate(t), clocktest.New(testStart)
	d := open(t, g.url(s), migrations(), clk)
	f := leading(t, d)
	o := object(controlstore.KindRevision, "content")
	dg := controlstore.Sum(o.Data)
	if err := d.putContent(t.Context(), dg, o); err != nil {
		t.Fatalf("putContent: %v", err)
	}
	g.keep(faultproxy.Down)
	ended := make(chan error)
	for range bulkConnections {
		go func() { ended <- second(d.content(t.Context(), dg)) }()
	}
	if err := clk.BlockUntil(t.Context(), bulkConnections); err != nil {
		t.Fatal(err)
	}
	clk.Advance(stallTimeout)
	for range bulkConnections {
		if err := <-ended; !errors.Is(err, errTookTooLong) {
			t.Errorf("content from a server that says nothing = %v, want %v", err, errTookTooLong)
		}
	}
	ctx, cancel := context.WithCancelCause(t.Context())
	for range shortConnections {
		go func() { ended <- second(f.renew(ctx, f.l)) }()
	}
	stops := errors.New("the replica stops")
	cancel(stops)
	for range shortConnections {
		if err := <-ended; !errors.Is(err, stops) {
			t.Errorf("renew when the replica stops = %v, want %v", err, stops)
		}
	}
	// The connections that broke are still open at the gate, and answer
	// nothing. New ones go through.
	g.mu.Lock()
	g.shut = 0
	g.mu.Unlock()
	if got, err := d.content(t.Context(), dg); err != nil || string(got.Data) != "content" {
		t.Errorf("content once the server answers = %q, %v", got.Data, err)
	}
	if ok, err := f.renew(t.Context(), f.l); !ok || err != nil {
		t.Errorf("renew once the server answers = %v, %v, want true", ok, err)
	}
}

// TestCloseOfAStalledDatabase checks that a replica stops although its server
// says nothing any more.
func TestCloseOfAStalledDatabase(t *testing.T) {
	s := process(t, postgresserver.Options{})
	g, clk := s.gate(t), clocktest.New(testStart)
	d := open(t, g.url(s), migrations(), clk)
	leading(t, d)
	b, err := d.mailbox(t.Context(), "a")
	if err != nil {
		t.Fatalf("mailbox: %v", err)
	}
	g.keep(faultproxy.Down)
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		b.close()
		d.close()
	}()
	for waits := true; waits; {
		select {
		case <-closed:
			waits = false
		default:
			if next, ok := clk.Next(); ok {
				clk.Set(next)
			}
		}
	}
	if _, err := d.observe(t.Context(), 0); err == nil {
		t.Errorf("observe of a closed database = nil, want an error")
	}
}

// TestCommitOutlivesItsCall checks that a commit that waits for the standby is
// never canceled: the server would end the wait and keep the transaction, and
// the entry would be on one server alone.
func TestCommitOutlivesItsCall(t *testing.T) {
	s := process(t, postgresserver.Options{})
	f := leading(t, s.owned(t))
	standby := s.Standby(true)
	until(t, "the lease renewed over the standby", func() bool {
		ok, err := f.renew(t.Context(), f.l)
		return ok && err == nil
	})
	standby.Stop()
	admin := s.admin(t, postgresserver.Database)
	ctx, cancel := context.WithCancelCause(t.Context())
	ended := make(chan error, 1)
	es := f.entries("one")
	go func() {
		_, err := f.append(ctx, f.l, es, 0)
		ended <- err
	}()
	waits := func() (n int) {
		if err := admin.QueryRow(t.Context(), `SELECT count(*) FROM pg_stat_activity WHERE wait_event = 'SyncRep'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	until(t, "the append waits for the standby", func() bool { return waits() == 1 })
	cancel(errTookTooLong)
	if err := <-ended; !errors.Is(err, errOutcomeUnknown) || !errors.Is(err, errTookTooLong) {
		t.Errorf("append that took too long = %v, want %v", err, errOutcomeUnknown)
	}
	// Once the replica gave up, the entry is on no replica's way, as the
	// server still waits for the standby.
	if got := written(t, admin); len(got) != 0 || waits() != 1 {
		t.Errorf("before the standby is back, the log holds %q, and %d commits wait for it", got, waits())
	}
	standby.Restart()
	until(t, "the entry in the log", func() bool { return slices.Equal(written(t, admin), []string{"one"}) })
	if term, head, err := f.settle(t.Context(), f.l, "settled"); err != nil || term != 2 || head != es[0].at() {
		t.Errorf("settle = %d, %+v, %v, want the term 2 and the entry", term, head, err)
	}
}

// TestStandbyTakesNoReplica checks that a replica passes over a standby among
// the servers of its connection string, and finds the one that was promoted.
func TestStandbyTakesNoReplica(t *testing.T) {
	s := process(t, postgresserver.Options{TLS: true})
	first := s.owned(t)
	if _, err := first.setUp(t.Context(), "one"); err != nil {
		t.Fatalf("setUp: %v", err)
	}
	standby := s.Standby(true)
	owner := postgresserver.Owner()
	alone := open(t, standby.URL(owner), migrations(), clocktest.New(testStart))
	if _, err := alone.observe(t.Context(), 0); err == nil || !strings.Contains(err.Error(), "the server is a standby, or read-only") {
		t.Errorf("observe on a standby = %v, want that it is one", err)
	}
	both := open(t, s.URL(owner, standby.Addr(), s.Addr()), migrations(), clocktest.New(testStart))
	r := &rig{t: t, open: func(int) tables { return both }}
	f := r.fellow("a")
	f.lead(1)
	until(t, "an entry that the standby has too", func() bool { return f.write("one") })
	s.Crash()
	if _, err := both.observe(t.Context(), 0); err == nil {
		t.Errorf("observe while the only server that takes writes is gone = nil, want an error")
	}
	standby.Promote()
	until(t, "the entry on the next server", func() bool {
		o, err := both.observe(t.Context(), 0)
		return err == nil && slices.Equal(texts(o.Entries), []string{"one"})
	})
}
