// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// TestOneReplicaSetsUp: of several replicas that start at the same time on an
// empty database one sets the deployment up, and all of them belong to it.
func TestOneReplicaSetsUp(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		var rs []*replica
		for _, id := range []controlstore.ServerID{"a", "b", "c", "d"} {
			rs = append(rs, d.add(id))
		}
		for _, r := range rs {
			r.open()
		}
		for _, r := range rs {
			r.joined()
		}
		st := d.db.copied()
		versions := 0
		for _, e := range st.entries {
			if e.Kind != kindCommand {
				continue
			}
			cmd, err := controlstore.DecodeCommand(e.Data)
			if err != nil {
				t.Fatal(err)
			}
			for _, op := range cmd.Ops {
				if op.OpType() == controlstore.OpInitVersion {
					versions++
				}
			}
		}
		if versions != 1 || st.lease.term != 1 {
			t.Errorf("the log sets the version %d times and is at term %d, want one leader that did", versions, st.lease.term)
		}
		for _, r := range rs {
			m, ok, err := readMarker(r.dir)
			if err != nil || !ok || m.Store != st.store {
				t.Errorf("replica %s belongs to %+v, %v, want deployment %s", r.id, m, err, st.store)
			}
		}
	})
}

// TestStartWithoutADatabase: a replica that starts while its database is away
// waits for it, not ready, and says why; it serves once the database answers.
func TestStartWithoutADatabase(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		d.db.stop()
		a := d.add("a")
		a.open()
		d.pass(time.Hour)
		if a.loaded() || a.Waiting() != "the database is away" {
			t.Errorf("without a database the replica is ready %v, waiting for %q", a.loaded(), a.Waiting())
		}
		if err := a.View(func(controlstore.View) {}); !errors.Is(err, controlstore.ErrLoading) {
			t.Errorf("View = %v, want ErrLoading", err)
		}
		if _, err := a.Propose(t.Context(), audit("x")); err == nil {
			t.Error("Propose succeeds without a Control Store")
		}
		if got := a.logs.count("the database does not serve the Control Store"); got != 1 {
			t.Errorf("the log says %d times that the database is away, want once", got)
		}
		if got := d.db.count("setUp"); got < int(time.Hour/retryMax) || got > int(time.Hour/retryMax)*2+20 {
			t.Errorf("the replica asked %d times in an hour, want once each %s at most and half of that at least", got, retryMax)
		}
		d.db.serve()
		d.until("ready", retryMax, a.loaded)
		if a.Waiting() != "" {
			t.Errorf("the replica is ready and waits for %q", a.Waiting())
		}
		d.until("led", time.Minute, func() bool { return a.LeaderInfo() == 1 })
	})
}

// TestBackoff: the wait after a failure doubles from 100 ms to 5 s, and half
// of it is random.
func TestBackoff(t *testing.T) {
	s := &Store{cfg: Config{jitter: func(d time.Duration) time.Duration { return d }}}
	for failures, want := range []time.Duration{
		100 * time.Millisecond, 200 * time.Millisecond, 400 * time.Millisecond, 800 * time.Millisecond,
		1600 * time.Millisecond, 3200 * time.Millisecond, 5 * time.Second, 5 * time.Second,
	} {
		if got := s.backoff(failures); got != want {
			t.Errorf("the longest wait after %d failures = %s, want %s", failures, got, want)
		}
	}
	s.cfg.jitter = func(time.Duration) time.Duration { return 0 }
	if got := s.backoff(1000); got != retryMax/2 {
		t.Errorf("the shortest wait after many failures = %s, want half of %s", got, retryMax)
	}
	for range 1000 {
		if got := randomPart(time.Second); got < 0 || got >= time.Second {
			t.Fatalf("randomPart(1s) = %s", got)
		}
	}
	if got := randomPart(0); got != 0 {
		t.Errorf("randomPart(0) = %s", got)
	}
}

// TestNotificationWakesFollowers: an entry reaches the other replicas without
// any time passing, and a lost notification costs one poll.
func TestNotificationWakesFollowers(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		a, b, _ := d.three()
		d.pass(500 * time.Millisecond)
		began := d.clk.Now()
		a.mustPropose(audit("heard"))
		synctest.Wait()
		if got := b.audits(); len(got) != 1 || d.clk.Now() != began {
			t.Errorf("after %s the follower applied %q, want the entry at once", d.clk.Since(began), got)
		}
		d.db.mu.Lock()
		d.db.mute = true
		d.db.mu.Unlock()
		began = d.clk.Now()
		a.mustPropose(audit("missed"))
		synctest.Wait()
		if got := b.audits(); len(got) != 1 {
			t.Errorf("the follower applied %q without a notification or a poll", got)
		}
		d.until("applied by the follower", time.Minute, func() bool { return len(b.audits()) == 2 })
		if got := d.clk.Since(began); got > pollInterval {
			t.Errorf("the follower took %s, want %s at most", got, pollInterval)
		}
	})
}

// TestBrokenMailbox: a replica whose listening connection broke opens another
// one, and looks at the database at once, as it may have missed a
// notification.
func TestBrokenMailbox(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		a, b, _ := d.three()
		d.pass(time.Second)
		boxes := d.db.count("mailbox")
		d.db.mu.Lock()
		for box := range d.db.boxes {
			if box.a == b.db {
				box.breakLocked()
			}
		}
		d.db.mu.Unlock()
		a.mustPropose(audit("while it was broken"))
		d.until("applied by the follower", retryMin, func() bool { return len(b.audits()) == 1 })
		if got := d.db.count("mailbox") - boxes; got != 1 {
			t.Errorf("the replica opened %d mailboxes, want one", got)
		}
		began := d.clk.Now()
		a.mustPropose(audit("after"))
		synctest.Wait()
		if got := b.audits(); len(got) != 2 || d.clk.Now() != began {
			t.Errorf("after %s the follower applied %q, want the second entry at once", d.clk.Since(began), got)
		}
	})
}

// TestDatabaseAway: while the database is away nobody leads and writes fail
// with RZ-CP-004, but every replica goes on serving what it applied; once it
// is back one leads again and nothing is lost.
func TestDatabaseAway(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		a, b, c := d.three()
		first := d.assign(a, 1, "A")
		d.pass(time.Second)
		gone := d.clk.Now()
		d.db.stop()
		if _, err := a.propose(audit("x")); !errors.Is(err, controlstore.ErrNoLeader) {
			t.Errorf("Propose = %v, want RZ-CP-004", err)
		}
		if got := d.clk.Since(gone); got > 8*time.Second {
			t.Errorf("the write failed after %s, want while the lease lasted at most", got)
		}
		for _, r := range []*replica{a, b, c} {
			if !r.loaded() || r.Halted() != nil {
				t.Errorf("replica %s is ready %v, halted %v", r.id, r.loaded(), r.Halted())
			}
		}
		d.pass(time.Minute)
		for _, r := range []*replica{a, b, c} {
			if _, err := r.Propose(t.Context(), audit("x")); !errors.Is(err, controlstore.ErrNoLeader) {
				t.Errorf("Propose on %s = %v, want RZ-CP-004", r.id, err)
			}
			if f, _ := r.Freshness(); f != controlstore.Rebalancing {
				t.Errorf("replica %s is %s after a minute, want rebalancing", r.id, f)
			}
			if !r.MayServe(first, false) {
				t.Errorf("replica %s does not serve the last assignment to a Node without one", r.id)
			}
			if r.MayServe(first, true) {
				t.Errorf("replica %s serves a stale assignment to a Node that has one", r.id)
			}
			if got := r.logs.count("the database does not serve the Control Store"); got != 1 {
				t.Errorf("replica %s logs %d times that the database is away, want once", r.id, got)
			}
		}
		back := d.clk.Now()
		d.db.serve()
		l := d.await()
		if got := d.clk.Since(back); got > retryMax {
			t.Errorf("replica %s leads %s after the database is back, want within %s", l.id, got, retryMax)
		}
		l.mustPropose(audit("after"))
		d.pass(10 * time.Second)
		for _, r := range []*replica{a, b, c} {
			if got := r.audits(); !slices.Equal(got, []string{"after"}) {
				t.Errorf("replica %s applied %q", r.id, got)
			}
			if f, _ := r.Freshness(); f != controlstore.Fresh || !r.MayServe(first, true) {
				t.Errorf("replica %s is %s once the database is back", r.id, f)
			}
			if got := r.logs.count("the database serves the Control Store again"); got != 1 {
				t.Errorf("replica %s logs %d times that the database is back, want once", r.id, got)
			}
		}
	})
}

// assign opens the storeEpoch 11 when there is none, records the Revision text,
// and has the leader r assign it to the Cluster prod-eu at seq.
func (d *deployment) assign(r *replica, seq uint64, text string) controlstore.Assignment {
	d.t.Helper()
	if seq == 1 {
		r.mustPropose(controlstore.Proposal{Ops: []controlstore.Op{controlstore.AcceptAnchorSet{AnchorSet: controlstore.AnchorSet{Version: 11, Epoch: 11, Signed: []byte("root")}}}})
	}
	o := controlstore.Object{Kind: controlstore.KindRevision, Format: "ruralz.canonical.v1", Data: []byte("revision " + text)}
	as := controlstore.Assignment{
		Cluster: "prod-eu", Environment: "prod", Digest: o.Digest(), RolloutID: "01JROLLOUT",
		Fence: controlstore.Fence{Epoch: 11, Seq: seq}, Signed: []byte(r.id),
	}
	r.mustPropose(controlstore.Proposal{Content: []controlstore.Object{o}, Ops: []controlstore.Op{
		controlstore.RecordRevision{Revision: controlstore.RevisionRecord{Environment: "prod", Digest: o.Digest()}},
	}})
	r.mustPropose(controlstore.Proposal{Ops: []controlstore.Op{controlstore.Assign{Assignment: as}}})
	synctest.Wait()
	return as
}

// TestRestart: a replica that starts again applies the log anew and is where
// it was, under the same deployment.
func TestRestart(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		a := d.start("a")
		for i := range 300 {
			a.mustPropose(audit(fmt.Sprint(i)))
		}
		want := a.audits()
		a.stop()
		a.open()
		a.joinedAlone()
		if got := a.audits(); !slices.Equal(got, want) {
			t.Errorf("after the restart the replica applied %d entries, want the same %d", len(got), len(want))
		}
	})
}

// TestCheckHaltsBeforeReady: a replica whose Config.Check refuses the committed
// state never gets ready, and one that it refuses later never leads.
func TestCheckHaltsBeforeReady(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		refuse := false
		d.tweak = func(r *replica, cfg *Config) {
			if r.id != "a" {
				cfg.Check = func(v controlstore.View) *controlstore.HaltError {
					if !refuse || len(v.AuditEntries()) == 0 {
						return nil
					}
					return &controlstore.HaltError{Reason: controlstore.HaltKey, Err: errors.New("the key does not fit")}
				}
			}
		}
		a := d.start("a")
		b := d.start("b")
		a.mustPropose(audit("x"))
		refuse = true
		c := d.add("c")
		c.open()
		c.wantHalt(controlstore.HaltKey)
		if c.loaded() {
			t.Error("the refused replica is ready")
		}
		if b.Halted() != nil {
			t.Errorf("a follower halted: %v", b.Halted())
		}
		a.stop()
		b.wantHalt(controlstore.HaltKey)
		if d.leader() != nil {
			t.Error("a replica whose key does not fit leads")
		}
	})
}

// TestUnknownEntry: a replica halts on an entry that its binary does not know,
// and on a list of members that does not decode, and skips neither.
func TestUnknownEntry(t *testing.T) {
	for name, tc := range map[string]struct {
		kind entryKind
		data string
	}{
		"of an unknown kind":  {9, "{}"},
		"with an unknown op":  {kindCommand, `{"v":"0.8","at":"2027-01-04T10:00:00Z","ops":[{"type":"frobnicate","op":{}}]}`},
		"with damaged fields": {kindMembers, `{`},
	} {
		t.Run(name, func(t *testing.T) {
			bubble(t, func(_ *testing.T, d *deployment) {
				a, b := d.start("a"), d.start("b")
				synctest.Wait()
				st := d.db.copied()
				e := st.head.next(st.lease.term, st.terms[len(st.terms)-1].id, tc.kind, []byte(tc.data))
				st.entries, st.head = append(st.entries, e), e.at()
				d.db.setBack(st)
				b.wantHalt(controlstore.HaltEntry)
				_ = a
			})
		})
	}
}

// TestNewerSchema: a replica halts on a database whose schema is newer than the
// one it knows, when it starts and while it runs.
func TestNewerSchema(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		d.start("a")
		b, c := d.start("b"), d.add("c")
		st := d.db.copied()
		st.schema = 2
		d.db.setBack(st)
		c.open()
		c.wantHalt(controlstore.HaltVersion)
		if c.loaded() {
			t.Error("the replica is ready with a schema it does not know")
		}
		b.wantHalt(controlstore.HaltVersion)
	})
}

// TestOpenRefusals: what no wait resolves, Open refuses.
func TestOpenRefusals(t *testing.T) {
	good := func() Config {
		return Config{
			DataDir: t.TempDir(), ServerID: "a", Address: address("a"), BinaryVersion: testVersion, KEK: testKEK("the key"), MaxStreams: 1,
			URL: func() (string, error) { return "host=/tmp", nil },
		}
	}
	s, err := Open(good())
	if err != nil {
		t.Fatalf("Open without a mistake = %v", err)
	}
	if err := s.Shutdown(t.Context()); err != nil {
		t.Errorf("Shutdown = %v", err)
	}
	for name, change := range map[string]func(*Config){
		"no data directory":  func(c *Config) { c.DataDir = "" },
		"no address":         func(c *Config) { c.Address = "" },
		"no port":            func(c *Config) { c.Address = "a.test" },
		"no connection":      func(c *Config) { c.URL = nil },
		"no server ID":       func(c *Config) { c.ServerID = "" },
		"no version":         func(c *Config) { c.BinaryVersion = "" },
		"no key":             func(c *Config) { c.KEK = nil },
		"no streams":         func(c *Config) { c.MaxStreams = 0 },
		"a negative lease":   func(c *Config) { c.Lease = -time.Second },
		"a negative soak":    func(c *Config) { c.TimedSoak = -time.Second },
		"a soak in silence":  func(c *Config) { c.TimedSoak = time.Hour },
		"a damaged marker":   func(c *Config) { damageMarker(t, c.DataDir) },
		"an unusable folder": func(c *Config) { c.DataDir = filepath.Join(c.DataDir, "file"); touch(t, c.DataDir) },
	} {
		cfg := good()
		change(&cfg)
		if s, err := Open(cfg); err == nil {
			t.Errorf("Open with %s succeeds", name)
			_ = s.Shutdown(t.Context())
		}
	}
}

// damageMarker writes a marker that does not decode.
func damageMarker(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, Dir), 0o750); err != nil {
		t.Fatal(err)
	}
	touch(t, filepath.Join(dir, Dir, markerFile))
}

// touch writes an empty file.
func touch(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
}
