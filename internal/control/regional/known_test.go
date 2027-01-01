// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package regional

import (
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// stored returns what the file of a relay says, and whether there is one.
func stored(t *testing.T, dir string) (rec knownRecord, ok bool) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, keptDir, knownFile)) //nolint:gosec // A file of this test's own directory.
	if errors.Is(err, fs.ErrNotExist) {
		return knownRecord{}, false
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &rec); err != nil {
		t.Fatalf("the relay wrote %q: %v", b, err)
	}
	return rec, true
}

// keepFile puts data where a relay keeps what it knows.
func keepFile(t *testing.T, dir string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, keptDir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, keptDir, knownFile), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestKnownOverARestart: a relay that starts again knows which replicas its
// deployment has, is about to have and had, before it hears from any of them, and
// dials those that it knows.
func TestKnownOverARestart(t *testing.T) {
	bubble(t, func(t *testing.T) {
		r := newRegion(t)
		r.SetMembers([]controlstore.Member{{ServerID: "cp-1", Address: homeA, Voter: true}, {ServerID: "cp-2", Address: homeB, Voter: true}})
		r.revoke("cp-7")
		r.commit(controlstore.AddPending{Member: controlstore.PendingMember{ServerID: "cp-3", Address: homeC, At: time.Now()}})
		r.open(homeA)
		rel := r.relay(relayEU, "", nil, homeA)
		r.loads(rel)
		want := rel.mirror.Known()
		if err := rel.Shutdown(t.Context()); err != nil {
			t.Fatal(err)
		}
		if rec, ok := stored(t, rel.dir); !ok || rec.Relay != relayEU || !reflect.DeepEqual(rec.Known, want) {
			t.Errorf("the relay kept %+v, want %+v", rec, want)
		}
		if info, err := os.Stat(filepath.Join(rel.dir, keptDir, knownFile)); err != nil {
			t.Error(err)
		} else if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
			t.Errorf("the file has the mode %v, want 0600", info.Mode())
		}
		again := r.relay(relayEU, rel.dir, nil)
		r.loads(again)
		if got := again.Feed(); got.Peer != homeA {
			t.Errorf("the relay that started again is fed by %+v, want by the replica that it knows", got)
		}
		if got := again.logs.lines(unknownReplica); len(got) != 0 {
			t.Errorf("the relay that started again says %q", got)
		}
	})
}

// TestKnownBeforeTheFirstContact: what the file says holds from the start, without
// any replica.
func TestKnownBeforeTheFirstContact(t *testing.T) {
	bubble(t, func(t *testing.T) {
		r := newRegion(t)
		known := controlstore.Known{
			Position: controlstore.Position{Epoch: 1, Index: 40, Entry: controlstore.Sum([]byte("entry 40"))},
			Members:  []controlstore.Member{{ServerID: "cp-1", Address: homeA}}, Pending: []controlstore.PendingMember{{ServerID: "cp-3", Address: homeC}},
			Revoked: []controlstore.ServerID{"cp-2"},
		}
		b, err := json.Marshal(knownRecord{Relay: relayEU, Known: known})
		if err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		keepFile(t, dir, b)
		rel := r.relay(relayEU, dir, nil)
		if got := rel.mirror.Known(); !reflect.DeepEqual(got, known) {
			t.Errorf("before its first contact the relay knows %+v, want %+v", got, known)
		}
		for id, want := range map[controlstore.ServerID]string{"cp-1": "", "cp-3": "", "cp-2": "server cp-2 is revoked", "cp-4": "server cp-4 is neither a member nor pending"} {
			got := ""
			if err := rel.authorize(controlstore.PeerIdentity{Role: controlstore.RoleReplica, ServerID: id}, homeB); err != nil {
				got = err.Error()
			}
			if got != want {
				t.Errorf("the relay says of %s %q, want %q", id, got, want)
			}
		}
		if err := rel.View(func(controlstore.View) {}); !errors.Is(err, controlstore.ErrLoading) {
			t.Errorf("View = %v, want ErrLoading: the file is no state", err)
		}
	})
}

// TestNothingOlderAfterARestart: a relay that starts again takes no state from
// before the one that it had.
func TestNothingOlderAfterARestart(t *testing.T) {
	bubble(t, func(t *testing.T) {
		r := newRegion(t)
		r.SetMembers([]controlstore.Member{{ServerID: "cp-1", Address: homeA, Voter: true}})
		r.open(homeA)
		rel := r.relay(relayEU, "", nil, homeA)
		r.loads(rel)
		if err := rel.Shutdown(t.Context()); err != nil {
			t.Fatal(err)
		}
		rec, _ := stored(t, rel.dir)
		later := rec
		later.Known.Position.Index += 1000
		later.Known.Position.Entry = controlstore.Sum([]byte("an entry that this replica does not have"))
		b, err := json.Marshal(later)
		if err != nil {
			t.Fatal(err)
		}
		keepFile(t, rel.dir, b)
		again := r.relay(relayEU, rel.dir, nil, homeA)
		pass(5 * time.Minute)
		if err := again.View(func(controlstore.View) {}); !errors.Is(err, controlstore.ErrLoading) {
			t.Errorf("the relay takes a state from before its last one: View = %v", err)
		}
		if got := again.mirror.Position(); got != later.Known.Position {
			t.Errorf("the relay is at %+v, want still at %+v", got, later.Known.Position)
		}
		// As many entries later the replica has what the relay had.
		for range 1001 {
			r.put("node-counts", "us", map[string]int{"count": 1})
		}
		pass(10 * time.Second)
		if got := again.mirror.Position(); again.View(func(controlstore.View) {}) != nil || got.Index <= later.Known.Position.Index {
			t.Errorf("once the replica is past the last state the relay is at %+v, and waits: %s", got, again.Waiting())
		}
	})
}

// TestKnownFileThatCannotBeRead: without a file that it can read the relay starts
// like one that never ran, says so in one line, and has a file again with its next
// state.
func TestKnownFileThatCannotBeRead(t *testing.T) {
	rec := func(change func(*knownRecord)) string {
		r := knownRecord{Relay: relayEU, Known: controlstore.Known{
			Position: controlstore.Position{Epoch: 9, Index: 1 << 30}, Members: []controlstore.Member{{ServerID: "cp-9", Address: homeC}},
			Revoked: []controlstore.ServerID{"cp-1"},
		}}
		change(&r)
		b, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	good := rec(func(*knownRecord) {})
	for name, tc := range map[string]struct{ file, want string }{
		"none":                      {"", "level=INFO msg=\"the relay knows nothing of its deployment yet\""},
		"damaged":                   {strings.Replace(good, "{", "[", 1), "level=WARN"},
		"cut short":                 {good[:len(good)/2], "level=WARN"},
		"of another relay":          {rec(func(r *knownRecord) { r.Relay = relayUS }), "level=WARN"},
		"a member without an ID":    {rec(func(r *knownRecord) { r.Known.Members[0].ServerID = "" }), "level=WARN"},
		"a pending one without one": {rec(func(r *knownRecord) { r.Known.Pending = []controlstore.PendingMember{{Address: homeA}} }), "level=WARN"},
		"a removed one that is no server ID": {
			rec(func(r *knownRecord) { r.Known.Revoked = append(r.Known.Revoked, "no server/id") }), "level=WARN",
		},
		"too large": {good + strings.Repeat(" ", maxKnown), "level=WARN"},
	} {
		t.Run(name, func(t *testing.T) {
			bubble(t, func(t *testing.T) {
				r := newRegion(t)
				r.SetMembers([]controlstore.Member{{ServerID: "cp-1", Address: homeA, Voter: true}})
				r.open(homeA)
				dir := t.TempDir()
				if tc.file != "" {
					keepFile(t, dir, []byte(tc.file))
				}
				rel := r.relay(relayEU, dir, nil, homeA)
				r.loads(rel)
				if got := rel.logs.lines("of its deployment", tc.want); len(got) != 1 {
					t.Errorf("the log has %q of the file, want one line with %q", got, tc.want)
				}
				if got := rel.Feed(); got.Peer != homeA {
					t.Errorf("the relay is fed by %+v", got)
				}
				want := rel.mirror.Known()
				if got, ok := stored(t, dir); !ok || got.Relay != relayEU || !reflect.DeepEqual(got.Known, want) {
					t.Errorf("with its next state the relay keeps %+v, want %+v", got, want)
				}
			})
		})
	}
}

// TestWhenKnownIsWritten: another replica, another history or a state that went
// back is on disk at once, and the progress of the state alone a minute later, or
// when the relay stops.
func TestWhenKnownIsWritten(t *testing.T) {
	clk := clocktest.New(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC))
	dir := t.TempDir()
	var logs logbook
	m := &memory{dir: dir, relay: relayEU, clk: clk, log: slog.New(slog.NewTextHandler(&logs, nil))}
	m.recall()
	var known controlstore.Known
	for _, tc := range []struct {
		name   string
		change func()
		after  time.Duration
		last   bool
		want   bool
	}{
		{"nothing", func() {}, time.Hour, true, false},
		{"the first state", func() {
			known = controlstore.Known{Position: controlstore.Position{Epoch: 1, Index: 10}, Members: []controlstore.Member{{ServerID: "cp-1", Address: homeA}}}
		}, 0, false, true},
		{"nothing new", func() {}, time.Hour, false, false},
		{"nothing new at the end", func() {}, 0, true, false},
		{"progress", func() { known.Position.Index++ }, 0, false, true},
		{"progress within the minute", func() { known.Position.Index++ }, progressEvery - time.Nanosecond, false, false},
		{"progress after the minute", func() {}, time.Nanosecond, false, true},
		{"another replica", func() {
			known.Members = append(slices.Clone(known.Members), controlstore.Member{ServerID: "cp-2", Address: homeB})
		}, 0, false, true},
		{"another address", func() { known.Members[0].Address = homeC }, 0, false, true},
		{"one that is about to join", func() { known.Pending = []controlstore.PendingMember{{ServerID: "cp-3", Address: homeC}} }, 0, false, true},
		{"one that was removed", func() { known.Revoked = []controlstore.ServerID{"cp-0"} }, 0, false, true},
		{"a later storeEpoch", func() { known.Position.Epoch++ }, 0, false, true},
		{"an index that went back", func() { known.Position.Index -= 5 }, 0, false, true},
		{"progress within the minute again", func() { known.Position.Index++ }, time.Second, false, false},
		{"the same at the end", func() {}, 0, true, true},
	} {
		tc.change()
		clk.Advance(tc.after)
		if err := os.RemoveAll(filepath.Join(dir, keptDir)); err != nil {
			t.Fatal(err)
		}
		// The mirror has slices of its own.
		b, err := json.Marshal(known)
		if err != nil {
			t.Fatal(err)
		}
		var now controlstore.Known
		if err := json.Unmarshal(b, &now); err != nil {
			t.Fatal(err)
		}
		m.keep(controlstore.NewMirror(now), tc.last)
		rec, ok := stored(t, dir)
		if ok != tc.want {
			t.Errorf("%s: the relay wrote the file: %t, want %t", tc.name, ok, tc.want)
		}
		if ok && !reflect.DeepEqual(rec, knownRecord{Relay: relayEU, Known: now}) {
			t.Errorf("%s: the file says %+v, want %+v", tc.name, rec, now)
		}
	}
	if got := logs.lines("level=ERROR"); len(got) != 0 {
		t.Errorf("the log has %q", got)
	}
}

// TestKnownThatCannotBeWritten: the log says once that the relay cannot keep what
// it knows, and the next write that succeeds has all of it.
func TestKnownThatCannotBeWritten(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, keptDir), []byte("a file where the directory goes"), 0o600); err != nil {
		t.Fatal(err)
	}
	var logs logbook
	m := &memory{dir: dir, relay: relayEU, clk: clocktest.New(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)), log: slog.New(slog.NewTextHandler(&logs, nil))}
	m.recall()
	known := controlstore.Known{Position: controlstore.Position{Epoch: 1, Index: 10}, Revoked: []controlstore.ServerID{"cp-2"}}
	for range 3 {
		m.keep(controlstore.NewMirror(known), false)
	}
	if got := logs.lines("level=ERROR", "the relay cannot keep what it knows of its deployment"); len(got) != 1 {
		t.Errorf("the log has %q, want one line", got)
	}
	if err := os.Remove(filepath.Join(dir, keptDir)); err != nil {
		t.Fatal(err)
	}
	m.keep(controlstore.NewMirror(known), false)
	if got, ok := stored(t, dir); !ok || !reflect.DeepEqual(got.Known, known) {
		t.Errorf("once it can the relay keeps %+v, want %+v", got, known)
	}
}
