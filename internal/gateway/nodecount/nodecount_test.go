// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package nodecount

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/filter/ratelimit"
	"github.com/ravindu-rev/ruralz/internal/nodedir"
)

const testCluster = "prod-eu-west"

func start() time.Time { return time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC) }

var _ ratelimit.NodeCount = (*Count)(nil)

// rig is a data directory and the processes that count on it.
type rig struct {
	t    *testing.T
	dir  *nodedir.Dir
	lock *nodedir.Lock
	clk  *clocktest.Fake
	log  bytes.Buffer
}

func newRig(t *testing.T) *rig {
	t.Helper()
	dir, err := nodedir.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r := &rig{t: t, dir: dir, clk: clocktest.New(start())}
	r.take()
	return r
}

// take takes the data-directory lock.
func (r *rig) take() {
	r.t.Helper()
	l, err := r.dir.TryLock()
	if err != nil {
		r.t.Fatal(err)
	}
	r.lock = l
	r.t.Cleanup(func() { _ = l.Release() })
}

// process returns the Count of a process that started on the data
// directory, enrolled in cluster.
func (r *rig) process(cluster string) *Count {
	r.t.Helper()
	c, err := New(Config{
		Dir: r.dir, Lock: func() *nodedir.Lock { return r.lock }, Clock: r.clk,
		Logger: slog.New(slog.NewJSONHandler(&r.log, nil)),
	})
	if err != nil {
		r.t.Fatal(err)
	}
	c.Enrolled(cluster)
	return c
}

// want checks the count in use.
func want(t *testing.T, c *Count, nodes int64, stale bool) {
	t.Helper()
	p, ok := c.Current()
	if !ok || int64(p.Nodes) != nodes || p.Stale != stale {
		t.Fatalf("Current() = %+v, %v, want %d Nodes, stale %v", p, ok, nodes, stale)
	}
	if n, control := c.Count(); n != nodes || !control || c.Nodes() != nodes {
		t.Fatalf("Count() = %d, %v and Nodes() = %d, want %d in Control mode", n, control, c.Nodes(), nodes)
	}
}

// none checks that no count is in use.
func none(t *testing.T, c *Count) {
	t.Helper()
	if p, ok := c.Current(); ok {
		t.Fatalf("Current() = %+v, want none", p)
	}
	if n, control := c.Count(); n != 0 || !control || c.Nodes() != 0 {
		t.Fatalf("Count() = %d, %v and Nodes() = %d, want none in Control mode", n, control, c.Nodes())
	}
}

// file returns what node-count.json holds.
func (r *rig) file() map[string]any {
	r.t.Helper()
	b, err := os.ReadFile(r.dir.Path(nodedir.NodeCountFile))
	if err != nil {
		r.t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		r.t.Fatal(err)
	}
	return m
}

// TestPublish checks that a published count is in use at once and
// persisted with its Cluster and the time it was first received, that the
// same count again changes neither, and that a published 0 is a count.
func TestPublish(t *testing.T) {
	r := newRig(t)
	c := r.process(testCluster)
	none(t, c)
	c.Publish(3)
	want(t, c, 3, false)
	if m := r.file(); m["format"] != Format || m["cluster"] != testCluster || m["count"] != 3.0 || m["since"] != "2026-12-01T12:00:00Z" {
		t.Errorf("node-count.json holds %v", m)
	}
	r.clk.Advance(15 * time.Second)
	if err := r.lock.Remove(nodedir.NodeCountFile); err != nil {
		t.Fatal(err)
	}
	c.Publish(3)
	if p, _ := c.Current(); !p.Since.Equal(start()) {
		t.Errorf("the count is dated %v, want its first receipt %v", p.Since, start())
	}
	if _, err := os.Stat(r.dir.Path(nodedir.NodeCountFile)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the same count was written again: %v", err)
	}
	c.Publish(0)
	want(t, c, 0, false)
	if m := r.file(); m["count"] != 0.0 || m["since"] != "2026-12-01T12:00:15Z" {
		t.Errorf("node-count.json holds %v after a published 0", m)
	}
}

// TestRestart checks that a restarted Node uses the persisted count,
// flagged stale until the next one arrives, and keeps its date.
func TestRestart(t *testing.T) {
	r := newRig(t)
	r.process(testCluster).Publish(40)
	r.clk.Advance(time.Hour)
	c := r.process(testCluster)
	want(t, c, 40, true)
	if !strings.Contains(r.log.String(), `"nodes":40,"since":"2026-12-01T12:00:00Z","stale":true`) {
		t.Errorf("the log does not flag the stale count:\n%s", r.log.String())
	}
	c.Publish(40)
	want(t, c, 40, false)
	if p, _ := c.Current(); !p.Since.Equal(start()) {
		t.Errorf("the confirmed count is dated %v, want %v", p.Since, start())
	}
	c = r.process(testCluster)
	c.Publish(44)
	want(t, c, 44, false)
	want(t, r.process(testCluster), 44, true)
}

// TestCluster checks that a count serves only the Cluster it was published
// for: a Node without an Enrollment has none until it enrolls, one that
// enrolls in another Cluster drops the former count, and a new Enrollment
// in the same Cluster keeps it.
func TestCluster(t *testing.T) {
	r := newRig(t)
	r.process(testCluster).Publish(7)

	c := r.process("")
	none(t, c)
	c.Enrolled(testCluster)
	want(t, c, 7, true)
	c.Publish(8)
	c.Enrolled(testCluster)
	want(t, c, 8, false)

	c.Enrolled("prod-us-east")
	none(t, c)
	c.Publish(2)
	want(t, c, 2, false)
	if m := r.file(); m["cluster"] != "prod-us-east" || m["count"] != 2.0 {
		t.Errorf("node-count.json holds %v", m)
	}
	none(t, r.process(testCluster))
}

// TestUnusableFile checks that a node-count.json that holds no usable count
// leaves the Node without one, with a warning, and is replaced by the next
// published count.
func TestUnusableFile(t *testing.T) {
	for _, tc := range []struct{ name, body string }{
		{"empty", ""},
		{"not JSON", "3"},
		{"another format", `{"format":"ruralz.nodecount.v2","cluster":"prod-eu-west","count":3}`},
		{"without a cluster", `{"format":"ruralz.nodecount.v1","count":3}`},
		{"without a count", `{"format":"ruralz.nodecount.v1","cluster":"prod-eu-west"}`},
		{"a negative count", `{"format":"ruralz.nodecount.v1","cluster":"prod-eu-west","count":-1}`},
		{"a count over 32 bits", `{"format":"ruralz.nodecount.v1","cluster":"prod-eu-west","count":4294967296}`},
		{"over 4 KiB", `{"format":"ruralz.nodecount.v1","cluster":"prod-eu-west","count":3}` + strings.Repeat(" ", 4<<10)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			if err := os.WriteFile(r.dir.Path(nodedir.NodeCountFile), []byte(tc.body), 0o600); err != nil {
				t.Fatal(err)
			}
			c := r.process(testCluster)
			none(t, c)
			if !strings.Contains(r.log.String(), "the persisted Node count is unusable") {
				t.Errorf("no warning:\n%s", r.log.String())
			}
			c.Publish(5)
			want(t, r.process(testCluster), 5, true)
		})
	}
	t.Run("absent", func(t *testing.T) {
		r := newRig(t)
		none(t, r.process(testCluster))
		if r.log.Len() != 0 {
			t.Errorf("a first start logs %s", r.log.String())
		}
	})
}

// TestOnlyTheHolderWrites checks that a process without the data-directory
// lock, and one whose Drain released it, use a published count and write
// none.
func TestOnlyTheHolderWrites(t *testing.T) {
	r := newRig(t)
	c := r.process(testCluster)
	c.Publish(3)
	held := r.lock
	r.lock = nil
	c.Publish(4)
	want(t, c, 4, false)
	r.lock = held
	if err := held.Release(); err != nil {
		t.Fatal(err)
	}
	c.Publish(5)
	want(t, c, 5, false)
	if m := r.file(); m["count"] != 3.0 {
		t.Errorf("node-count.json holds %v, want the count the holder wrote", m)
	}
	if strings.Contains(r.log.String(), "cannot be persisted") {
		t.Errorf("a released lock is logged as a failure:\n%s", r.log.String())
	}
	// The next holder's first published count is written, though this
	// process already uses it.
	r.take()
	c.Publish(5)
	if m := r.file(); m["count"] != 5.0 {
		t.Errorf("node-count.json holds %v, want the new holder's count", m)
	}
}

// TestFailedWrite checks that a count that cannot be persisted is used, is
// logged once, and is written with the next published one.
func TestFailedWrite(t *testing.T) {
	r := newRig(t)
	// A directory in the file's place refuses the atomic rename.
	path := r.dir.Path(nodedir.NodeCountFile)
	if err := os.MkdirAll(path+"/x", 0o700); err != nil {
		t.Fatal(err)
	}
	c := r.process(testCluster)
	r.log.Reset()
	c.Publish(3)
	c.Publish(3)
	want(t, c, 3, false)
	if n := strings.Count(r.log.String(), "cannot be persisted"); n != 1 {
		t.Errorf("the failure is logged %d times, want once:\n%s", n, r.log.String())
	}
	if err := os.RemoveAll(path); err != nil {
		t.Fatal(err)
	}
	c.Publish(3)
	if m := r.file(); m["count"] != 3.0 {
		t.Errorf("node-count.json holds %v", m)
	}
	if !strings.Contains(r.log.String(), "persisted again") {
		t.Errorf("the recovery is not logged:\n%s", r.log.String())
	}
}

// TestAdopt checks what a successor makes of the count its holder hands
// it: it replaces a count read from the data directory, keeps the holder's
// stale flag, and never replaces one the process received itself.
func TestAdopt(t *testing.T) {
	r := newRig(t)
	r.process(testCluster).Publish(10)
	c := r.process(testCluster)
	want(t, c, 10, true)
	c.Adopt(10, false)
	want(t, c, 10, false)
	if p, _ := c.Current(); !p.Since.Equal(start()) {
		t.Errorf("the handed count is dated %v, want %v", p.Since, start())
	}

	c = r.process(testCluster)
	c.Adopt(12, true)
	want(t, c, 12, true)
	c.Adopt(13, false)
	want(t, c, 13, false)
	c.Adopt(14, false)
	want(t, c, 13, false)

	c = r.process(testCluster)
	c.Publish(11)
	c.Adopt(9, false)
	want(t, c, 11, false)
}

// TestChanged checks that Changed's channel closes with a changed count, a
// first one, a published 0 and a dropped one included, and stays open while
// the count is the same.
func TestChanged(t *testing.T) {
	r := newRig(t)
	c := r.process(testCluster)
	closed := func(ch <-chan struct{}) bool {
		select {
		case <-ch:
			return true
		default:
			return false
		}
	}
	for _, step := range []struct {
		name string
		do   func()
		want bool
	}{
		{"first count", func() { c.Publish(3) }, true},
		{"the same count", func() { c.Publish(3) }, false},
		{"another count", func() { c.Publish(4) }, true},
		{"a published 0", func() { c.Publish(0) }, true},
		{"the same Cluster", func() { c.Enrolled(testCluster) }, false},
		{"another Cluster", func() { c.Enrolled("prod-us-east") }, true},
		{"a third Cluster without a count either", func() { c.Enrolled("prod-ap-south") }, false},
		{"a handed count", func() { c.Adopt(5, false) }, true},
	} {
		ch := c.Changed()
		step.do()
		if got := closed(ch); got != step.want {
			t.Errorf("%s: the channel closed = %v, want %v", step.name, got, step.want)
		}
	}
}

// TestNewChecksItsConfig checks that a Count needs its data directory and
// lock.
func TestNewChecksItsConfig(t *testing.T) {
	r := newRig(t)
	for name, cfg := range map[string]Config{
		"no directory": {Lock: func() *nodedir.Lock { return nil }},
		"no lock":      {Dir: r.dir},
	} {
		if _, err := New(cfg); !errors.Is(err, ErrConfig) {
			t.Errorf("%s: New = %v, want ErrConfig", name, err)
		}
	}
	if _, err := New(Config{Dir: r.dir, Lock: func() *nodedir.Lock { return nil }}); err != nil {
		t.Errorf("New = %v, want a Count on the real clock", err)
	}
}
