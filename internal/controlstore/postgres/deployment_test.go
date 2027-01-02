// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// testStart is when the clocks of these tests start.
var testStart = time.Date(2027, 1, 4, 10, 0, 0, 0, time.UTC)

// testVersion is the product version of the replicas.
const testVersion = "0.8.0"

// testStreams is Config.MaxStreams of the replicas.
const testStreams = 4

// deployment is a set of replicas on one database in memory, all on one fake
// clock. It lives in the bubble of synctest.Test, and time passes only in
// until and do: from one deadline to the next, each time once every goroutine
// waits again, so none that a busy machine runs late misses the time it was
// woken at.
type deployment struct {
	t   *testing.T
	clk *clocktest.Fake
	db  *memory
	all []*replica
	// versions are the product versions of the replicas whose binary is not
	// testVersion, and tweak changes a replica's configuration.
	versions map[controlstore.ServerID]string
	tweak    func(*replica, *Config)
	// ports are the 8092 of the replicas, nil where they open none.
	ports *peerPorts
}

// replica is one replica of a deployment, which a test stops and starts again.
type replica struct {
	d    *deployment
	id   controlstore.ServerID
	dir  string
	db   *access
	logs *logBuffer
	*Store

	mu    sync.Mutex
	halts []*controlstore.HaltError
}

// logBuffer collects log records.
type logBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

// Write implements io.Writer.
func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

// text returns the records.
func (l *logBuffer) text() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// count returns how often the records hold text.
func (l *logBuffer) count(text string) int { return strings.Count(l.text(), text) }

// bubble runs a test on an empty deployment.
func bubble(t *testing.T, fn func(t *testing.T, d *deployment)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		clk := clocktest.New(testStart)
		fn(t, &deployment{t: t, clk: clk, db: newMemory(clk), versions: map[controlstore.ServerID]string{}})
	})
}

// until lets time pass until something holds, for limit at most.
func (d *deployment) until(what string, limit time.Duration, holds func() bool) {
	d.t.Helper()
	end := d.clk.Now().Add(limit)
	for synctest.Wait(); !holds(); synctest.Wait() {
		now := d.clk.Now()
		if !now.Before(end) {
			d.t.Fatalf("after %s: not %s\n%s", limit, what, d.describe())
		}
		at := end
		if next, ok := d.clk.Next(); ok && next.Before(end) {
			at = next
		}
		d.clk.Set(at)
	}
}

// pass lets exactly dur pass.
func (d *deployment) pass(dur time.Duration) {
	d.t.Helper()
	end := d.clk.Now().Add(dur)
	d.until("at "+end.String(), dur, func() bool { return !d.clk.Now().Before(end) })
}

// do runs fn while time passes, for limit at most, and returns once it did.
func (d *deployment) do(what string, limit time.Duration, fn func()) {
	d.t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	d.until(what, limit, func() bool {
		select {
		case <-done:
			return true
		default:
			return false
		}
	})
}

// describe says what every replica knows, for a test that fails.
func (d *deployment) describe() string {
	var b strings.Builder
	st := d.db.copied()
	fmt.Fprintf(&b, "%s: database: lease %d of %q until %s, head %d, %d entries\n",
		d.clk.Now().Sub(testStart), st.lease.term, st.lease.holder, st.lease.expires.Add(-d.db.ahead).Sub(testStart), st.head.Index, len(st.entries))
	for _, r := range d.all {
		if r.Store == nil {
			fmt.Fprintf(&b, "%s: stopped\n", r.id)
			continue
		}
		leader, _ := r.Leader()
		f, age := r.Freshness()
		fmt.Fprintf(&b, "%s: leads %v, leader %q, %s (%s), applied %d, waiting %q, halted %v\n",
			r.id, r.LeaderInfo() == 1, leader, f, age, r.machine.Index(), r.Waiting(), r.Halted())
	}
	return b.String()
}

// add returns a new replica that is not started.
func (d *deployment) add(id controlstore.ServerID) *replica {
	r := &replica{d: d, id: id, dir: filepath.Join(d.t.TempDir(), string(id)), db: &access{m: d.db}, logs: &logBuffer{}}
	d.all = append(d.all, r)
	d.t.Cleanup(r.stop)
	return r
}

// address returns the address of the replica id.
func address(id controlstore.ServerID) string { return string(id) + ".test:8090" }

// config returns the replica's configuration.
func (r *replica) config() Config {
	cfg := Config{
		DataDir: r.dir, ServerID: r.id, Address: address(r.id), BinaryVersion: cmp.Or(r.d.versions[r.id], testVersion), Clock: r.d.clk,
		Logger: slog.New(slog.NewTextHandler(r.logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		OnHalt: func(h *controlstore.HaltError) {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.halts = append(r.halts, h)
		},
		KEK: testKEK("the key of the deployment"), MaxStreams: testStreams,
		tables: r.db, waits: r.d.clk, jitter: func(time.Duration) time.Duration { return 0 },
	}
	if r.d.tweak != nil {
		r.d.tweak(r, &cfg)
	}
	if r.d.ports != nil {
		r.d.ports.open(r.id, &cfg)
	}
	return cfg
}

// open starts the replica and returns at once.
func (r *replica) open() {
	r.d.t.Helper()
	s, err := Open(r.config())
	if err != nil {
		r.d.t.Fatalf("Open %s: %v", r.id, err)
	}
	r.Store = s
}

// stop shuts the replica down, if it runs.
func (r *replica) stop() {
	r.d.t.Helper()
	if s := r.Store; s != nil {
		r.d.do("replica "+string(r.id)+" stopped", time.Minute, func() { _ = s.Shutdown(context.Background()) })
		r.Store = nil
	}
}

// crash ends the replica without a word to the database: what it held
// expires, and its mail stays.
func (r *replica) crash() {
	r.d.t.Helper()
	r.db.cutOff(errors.New("the process is gone"))
	r.stop()
	r.db.cutOff(nil)
}

// start adds a replica, starts it, and waits until it is a member of the
// deployment that the leader hears from.
func (d *deployment) start(id controlstore.ServerID) *replica {
	d.t.Helper()
	r := d.add(id)
	r.open()
	r.joined()
	return r
}

// joined waits until the replica is a member that the leader hears from.
func (r *replica) joined() {
	r.d.t.Helper()
	r.d.until("replica "+string(r.id)+" a member that reports", time.Minute, func() bool {
		l := r.d.leader()
		return l != nil && slices.ContainsFunc(l.LiveReports(), func(x controlstore.LiveReport) bool { return x.ServerID == r.id })
	})
}

// three returns three replicas, of which the first leads.
func (d *deployment) three() (a, b, c *replica) {
	d.t.Helper()
	a, b, c = d.start("a"), d.start("b"), d.start("c")
	if a.LeaderInfo() != 1 {
		d.t.Fatalf("replica a does not lead\n%s", d.describe())
	}
	return a, b, c
}

// leader returns the replica that leads, or nil.
func (d *deployment) leader() *replica {
	for _, r := range d.all {
		if r.Store != nil && r.leadership() != nil {
			return r
		}
	}
	return nil
}

// await waits for a leader, and returns it.
func (d *deployment) await() *replica {
	d.t.Helper()
	d.until("led", time.Minute, func() bool { return d.leader() != nil })
	return d.leader()
}

// upgrade starts every replica again with the binary version, the leader last,
// and returns the leader once the soak is over, during which no replica runs.
func (d *deployment) upgrade(version string) *replica {
	d.t.Helper()
	rs := slices.Clone(d.all)
	l := d.await()
	slices.SortStableFunc(rs, func(a, b *replica) int {
		switch l {
		case a:
			return 1
		case b:
			return -1
		default:
			return 0
		}
	})
	for _, r := range rs {
		d.versions[r.id] = version
		r.stop()
		r.open()
		r.joined()
	}
	for _, r := range rs {
		r.stop()
	}
	d.clk.Advance(24 * time.Hour)
	for _, r := range rs {
		r.open()
		r.joined()
	}
	l = d.await()
	if st, err := l.FinalizeStatus(); err != nil || !st.Ready {
		d.t.Fatalf("FinalizeStatus after the soak = %+v, %v", st, err)
	}
	return l
}

// finalize finalizes the upgrade on the leader.
func (r *replica) finalize() {
	r.d.t.Helper()
	var err error
	r.d.do("finalized", time.Minute, func() { err = r.Finalize(context.Background(), []byte(`{"finalize":true}`)) })
	if err != nil {
		r.d.t.Fatalf("Finalize = %v\n%s", err, r.d.describe())
	}
}

// audit returns a proposal that appends one entry to the audit log.
func audit(text string) controlstore.Proposal {
	return controlstore.Proposal{Ops: []controlstore.Op{controlstore.AppendAudit{Entries: [][]byte{[]byte(text)}}}}
}

// audits returns what the audit log of the replica holds.
func (r *replica) audits() []string {
	var out []string
	r.machine.View(func(v controlstore.View) {
		for _, e := range v.AuditEntries() {
			out = append(out, string(e.Data))
		}
	})
	return out
}

// propose proposes on the replica while time passes.
func (r *replica) propose(p controlstore.Proposal) (controlstore.Result, error) {
	r.d.t.Helper()
	var res controlstore.Result
	var err error
	r.d.do("the proposal answered", time.Minute, func() { res, err = r.Propose(context.Background(), p) })
	return res, err
}

// mustPropose is propose for a proposal that has to commit.
func (r *replica) mustPropose(p controlstore.Proposal) controlstore.Result {
	r.d.t.Helper()
	res, err := r.propose(p)
	if err != nil {
		r.d.t.Fatalf("Propose on %s: %v\n%s", r.id, err, r.d.describe())
	}
	return res
}

// halt returns why the replica halted, or nil.
func (r *replica) halt() *controlstore.HaltError {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.halts) == 0 {
		return nil
	}
	return r.halts[0]
}

// wantHalt waits until the replica halted for reason, told OnHalt once, and
// serves nothing more.
func (r *replica) wantHalt(reason string) {
	r.d.t.Helper()
	_ = r.halted(reason)
}

// halted does what wantHalt does, and returns the halt.
func (r *replica) halted(reason string) *controlstore.HaltError {
	r.d.t.Helper()
	r.d.until("replica "+string(r.id)+" halted", time.Minute, func() bool { return r.halt() != nil })
	h := r.halt()
	if h.Reason != reason {
		r.d.t.Errorf("replica %s halted for %q (%v), want %q", r.id, h.Reason, h, reason)
	}
	r.mu.Lock()
	n := len(r.halts)
	r.mu.Unlock()
	if n != 1 {
		r.d.t.Errorf("OnHalt was told %d times, want once", n)
	}
	if err := r.View(func(controlstore.View) {}); !errors.Is(err, controlstore.ErrHalted) {
		r.d.t.Errorf("View of a halted replica = %v, want ErrHalted", err)
	}
	if r.LeaderInfo() != 0 {
		r.d.t.Errorf("replica %s leads although it halted", r.id)
	}
	return h
}

// object returns a test object.
func object(kind controlstore.Kind, data string) controlstore.Object {
	return controlstore.Object{Kind: kind, Format: "test.v1", Data: []byte(data)}
}

// lateTimers is a clock on a machine that runs timers late: no callback of a
// deadline runs until the test lets it.
type lateTimers struct {
	*clocktest.Fake
	late *bool
}

// AfterFuncAt returns a timer whose callback does nothing while timers are
// late.
func (c lateTimers) AfterFuncAt(t time.Time, fn func()) clock.Timer {
	return c.Fake.AfterFuncAt(t, func() {
		if !*c.late {
			fn()
		}
	})
}
