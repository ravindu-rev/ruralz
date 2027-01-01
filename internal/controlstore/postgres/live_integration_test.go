// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package postgres

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/controlstoretest"
	"github.com/ravindu-rev/ruralz/internal/controlstore/controlstoretest/postgresserver"
)

// live is a deployment of whole replicas on a database of a server. The lease,
// the polls and the waits for the database run on the real clock there, so
// every wait of a test is for a condition; the store clock is a fake one.
type live struct {
	t     *testing.T
	s     *server
	name  string
	store *clocktest.Fake
	all   []*liveReplica
	left  string
}

// liveReplica is one replica of a live deployment.
type liveReplica struct {
	id   controlstore.ServerID
	dir  string
	logs *logBuffer
	// Store is nil while the replica does not run.
	*Store

	mu   sync.Mutex
	text string
}

// url returns the replica's connection string.
func (r *liveReplica) url() (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.text, nil
}

// connect has every new connection of the replica use text.
func (r *liveReplica) connect(text string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.text = text
}

// live returns a deployment in a new database of the server.
func (s *server) live(t *testing.T) *live {
	t.Helper()
	return &live{t: t, s: s, name: s.empty(t), store: clocktest.New(testStart)}
}

// add returns the replica id, which connects with text, or to the server when
// that is empty.
func (l *live) add(id controlstore.ServerID, text string) *liveReplica {
	l.t.Helper()
	if text == "" {
		text = at(l.t, l.s.URL(postgresserver.Owner()), l.name)
	}
	r := &liveReplica{id: id, dir: filepath.Join(l.t.TempDir(), string(id)), logs: &logBuffer{}, text: text}
	l.all = append(l.all, r)
	l.t.Cleanup(func() {
		r.stop()
		if l.t.Failed() {
			l.t.Logf("replica %s:\n%s", id, r.logs.text())
		}
	})
	return r
}

// open starts the replica, and returns at once.
func (l *live) open(r *liveReplica, s controlstoretest.Settings) {
	l.t.Helper()
	cfg := Config{
		DataDir: r.dir, ServerID: r.id, Address: address(r.id), URL: r.url, Clock: l.store, KEK: testKEK("the key of the deployment"), MaxStreams: testStreams,
		Logger: slog.New(slog.NewTextHandler(r.logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	}
	settle(&cfg, s)
	if cfg.BinaryVersion == "" {
		cfg.BinaryVersion = testVersion
	}
	st, err := Open(cfg)
	if err != nil {
		l.t.Fatalf("Open %s: %v", r.id, err)
	}
	r.Store = st
}

// stop stops the replica, if it runs.
func (r *liveReplica) stop() {
	if r.Store == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	_ = r.Shutdown(ctx)
	r.Store = nil
}

// voter reports whether the replica is a member of its deployment.
func (r *liveReplica) voter() bool {
	var ok bool
	_ = r.View(func(v controlstore.View) { ok = v.IsMember(r.id) })
	return ok
}

// join adds the replicas ids, which connect with text, or to the server when
// that is empty, and starts one after another until each is a member. The
// first of a new deployment leads.
func (l *live) join(text string, ids ...controlstore.ServerID) {
	l.t.Helper()
	for _, id := range ids {
		r := l.add(id, text)
		l.open(r, controlstoretest.Settings{})
		until(l.t, "replica "+string(id)+" a voter", r.voter)
	}
}

// reopen starts every replica that does not run.
func (l *live) reopen() {
	l.t.Helper()
	for _, r := range l.all {
		if r.Store == nil {
			l.open(r, controlstoretest.Settings{})
		}
	}
}

// stop stops every replica.
func (l *live) stop() {
	for _, r := range l.all {
		r.stop()
	}
}

// wantDiverged waits until every replica halted, as the database does not hold
// what it applied, and stops them all.
func (l *live) wantDiverged() {
	l.t.Helper()
	for _, r := range l.all {
		until(l.t, "replica "+string(r.id)+" halted", func() bool { return r.Halted() != nil })
		var h *controlstore.HaltError
		if err := r.Halted(); !errors.As(err, &h) || h.Reason != controlstore.HaltDatabase {
			l.t.Errorf("replica %s halted: %v, want the reason %s", r.id, err, controlstore.HaltDatabase)
		}
		if r.LeaderInfo() != 0 {
			l.t.Errorf("replica %s leads although it halted", r.id)
		}
	}
	l.stop()
}

// leader waits for the replica that leads.
func (l *live) leader() *liveReplica {
	l.t.Helper()
	var out *liveReplica
	until(l.t, "a leader", func() bool {
		for _, r := range l.all {
			if r.Store != nil && r.LeaderInfo() == 1 {
				out = r
				return true
			}
		}
		return false
	})
	return out
}

// write commits an entry to the audit log on whichever replica leads.
func (l *live) write(text string) {
	l.t.Helper()
	until(l.t, "the entry "+text+" committed", func() bool {
		_, err := l.leader().Propose(l.t.Context(), audit(text))
		if err != nil {
			l.t.Logf("the entry %s: %v", text, err)
		}
		return err == nil
	})
}

// audits returns what the audit log of the replica holds.
func (r *liveReplica) audits() []string {
	var out []string
	_ = r.View(func(v controlstore.View) {
		for _, e := range v.AuditEntries() {
			out = append(out, string(e.Data))
		}
	})
	return out
}

// wantAudits waits until every replica that runs has exactly want in its audit
// log.
func (l *live) wantAudits(want ...string) {
	l.t.Helper()
	for _, r := range l.all {
		if r.Store == nil {
			continue
		}
		until(l.t, "replica "+string(r.id)+" up to date", func() bool { return len(r.audits()) >= len(want) })
		if got := r.audits(); !slices.Equal(got, want) {
			l.t.Errorf("the audit log of %s holds %q, want %q", r.id, got, want)
		}
	}
}

// Clock implements controlstoretest.Deployment.
func (l *live) Clock() *clocktest.Fake { return l.store }

// Until implements controlstoretest.Deployment.
func (l *live) Until(what string, holds func() bool) {
	l.t.Helper()
	until(l.t, what, holds)
}

// Do implements controlstoretest.Deployment.
func (l *live) Do(_ string, fn func(context.Context)) {
	ctx, cancel := context.WithTimeout(l.t.Context(), time.Minute)
	defer cancel()
	fn(ctx)
}

// known returns the replica id, or nil when the deployment never had it.
func (l *live) known(id controlstore.ServerID) *liveReplica {
	for _, r := range l.all {
		if r.id == id {
			return r
		}
	}
	return nil
}

// Start implements controlstoretest.Deployment.
func (l *live) Start(id controlstore.ServerID, s controlstoretest.Settings) (controlstore.Replica, error) {
	l.t.Helper()
	r := l.known(id)
	if r == nil {
		r = l.add(id, "")
	}
	l.open(r, s)
	until(l.t, "replica "+string(id)+" loaded", func() bool { return r.loaded() || r.Halted() != nil })
	if err := r.Halted(); err != nil {
		r.stop()
		return nil, err
	}
	until(l.t, "replica "+string(id)+" a voter", func() bool { return r.voter() || r.Halted() != nil })
	return r.Store, nil
}

// Stop implements controlstoretest.Deployment.
func (l *live) Stop(id controlstore.ServerID) {
	if r := l.known(id); r != nil {
		r.stop()
	}
}

// Restore implements controlstoretest.Deployment.
func (l *live) Restore(backup io.Reader, s controlstoretest.RestoreSettings) (controlstoretest.Deployment, error) {
	l.t.Helper()
	next := l.s.live(l.t)
	next.store = l.store
	if err := next.fill(backup, s); err != nil {
		l.left = next.left
		return nil, err
	}
	return next, nil
}

// fill restores a backup into the deployment, which is empty. When that fails,
// left says what is there all the same.
func (l *live) fill(backup io.Reader, s controlstoretest.RestoreSettings) error {
	l.t.Helper()
	r := l.add(s.Plan.ServerID, "")
	var err error
	l.Do("a restore", func(ctx context.Context) {
		_, err = Restore(ctx, backup, RestoreConfig{DataDir: r.dir, URL: r.url, Plan: s.Plan, BinaryVersion: s.BinaryVersion, Check: s.Check})
	})
	if err == nil {
		return nil
	}
	schema := ""
	if serr := l.s.admin(l.t, l.name).QueryRow(l.t.Context(), `SELECT coalesce(to_regnamespace('ruralz')::text, '')`).Scan(&schema); serr != nil {
		l.t.Fatal(serr)
	}
	l.left = leftBehind(r.dir, schema)
	return err
}

// Left implements controlstoretest.Deployment.
func (l *live) Left() string { return l.left }

// TestDatabaseConformance holds the driver on PostgreSQL to the contract of
// every Control Store driver.
func TestDatabaseConformance(t *testing.T) {
	servers(t, postgresserver.Options{TLS: true}, func(t *testing.T, s *server) {
		on := func(t *testing.T, run func(*testing.T, controlstoretest.Deployment)) { run(t, s.live(t)) }
		controlstoretest.RunConformance(t, on)
		controlstoretest.RunClusterConformance(t, on)
	})
}
