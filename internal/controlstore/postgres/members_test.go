// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// members returns the addresses of the members as the replica knows them, by
// their server ID.
func (r *replica) memberAddresses() map[controlstore.ServerID]string {
	out := map[controlstore.ServerID]string{}
	r.machine.View(func(v controlstore.View) {
		for _, m := range v.Members() {
			if m.Voter {
				out[m.ServerID] = m.Address
			}
		}
	})
	return out
}

// TestMemberMoves: a replica that starts at another address changes its own
// entry in the list of members, as a follower and as the leader.
func TestMemberMoves(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		moved := map[controlstore.ServerID]string{}
		d.tweak = func(r *replica, cfg *Config) {
			if a := moved[r.id]; a != "" {
				cfg.Address = a
			}
		}
		a, b := d.start("a"), d.start("b")
		moved["b"] = "elsewhere.test:8090"
		b.stop()
		b.open()
		d.until("moved", time.Minute, func() bool { return a.memberAddresses()["b"] == "elsewhere.test:8090" })
		b.stop()
		moved["a"] = "here.test:8090"
		a.stop()
		a.open()
		a.joinedAlone()
		if got := a.memberAddresses(); got["a"] != "here.test:8090" || len(got) != 2 {
			t.Errorf("the members are %v, want a at its new address", got)
		}
	})
}

// TestReadyOnceTakenIn: a new replica is not ready, and says why, until the
// leader took it in, so the leader serves whatever a ready one forwards. One
// that is a member already is ready without a leader.
func TestReadyOnceTakenIn(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		d.countServed()
		d.start("a")
		b := d.add("b")
		b.db.refuse("post")
		b.open()
		d.until("the log read", time.Minute, func() bool { return isClosed(b.read) })
		d.pass(time.Minute)
		if b.loaded() || b.Waiting() != "no leader has taken this replica in yet" {
			t.Errorf("before the leader heard from it the replica is ready %v, waiting for %q", b.loaded(), b.Waiting())
		}
		if err := b.View(func(controlstore.View) {}); !errors.Is(err, controlstore.ErrLoading) {
			t.Errorf("View before that = %v, want ErrLoading", err)
		}
		b.db.faulty(nil)
		d.until("ready", time.Minute, b.loaded)
		if _, err := b.sendStatus("acks", `1`); err != nil || b.Waiting() != "" {
			t.Errorf("the first request of a ready replica = %v, and it waits for %q", err, b.Waiting())
		}

		b.stop()
		d.leader().stop()
		b.db.refuse("take")
		b.open()
		d.until("ready again", time.Second, b.loaded)
		if d.leader() != nil {
			t.Error("there is a leader")
		}
	})
}

// joinAudit is the audit entry of a replica that joins in these tests.
func joinAudit(m controlstore.Member) ([]byte, error) {
	return []byte(string(m.ServerID) + " at " + m.Address), nil
}

// membership is what one transaction that changed the list of members wrote.
type membership struct {
	// members are the members by server ID and address, and audits the audit
	// entries of the same transaction.
	members, audits []string
}

// memberships returns what every transaction that changed the list of members
// wrote, as the log has it.
func (d *deployment) memberships() []membership {
	d.t.Helper()
	binary, err := controlstore.ParseVersion(testVersion)
	if err != nil {
		d.t.Fatal(err)
	}
	d.db.mu.Lock()
	defer d.db.mu.Unlock()
	// The entries of the log go through a state machine of their own.
	log := controlstore.NewMachine(binary)
	var out []membership
	for _, transaction := range d.db.appended {
		var m membership
		for _, e := range transaction {
			switch e.Kind {
			case kindMembers:
				ms, err := decodeMembers(e.Data)
				if err != nil {
					d.t.Fatal(err)
				}
				log.SetConfiguration(e.Index, ms)
				m.members = []string{}
				for _, x := range ms {
					m.members = append(m.members, string(x.ServerID)+" at "+x.Address)
				}
			case kindCommand:
				res, err := log.Apply(e.Index, e.Data)
				if err != nil {
					d.t.Fatal(err)
				}
				log.View(func(v controlstore.View) {
					for _, x := range v.AuditEntries() {
						if slices.Contains(res.AuditSeqs, x.Seq) {
							m.audits = append(m.audits, string(x.Data))
						}
					}
				})
			}
		}
		if m.members != nil {
			out = append(out, m)
		}
	}
	return out
}

// wantMemberships checks what the transactions that changed the list of
// members wrote.
func (d *deployment) wantMemberships(want ...membership) {
	d.t.Helper()
	if got := d.memberships(); !slices.EqualFunc(got, want, func(a, b membership) bool {
		return slices.Equal(a.members, b.members) && slices.Equal(a.audits, b.audits)
	}) {
		d.t.Errorf("the transactions that changed the members wrote %q, want %q", got, want)
	}
}

// auditJoins has every replica audit who joins, and gives the ones in at the
// address there.
func (d *deployment) auditJoins(at map[controlstore.ServerID]string) {
	d.tweak = func(r *replica, cfg *Config) {
		cfg.JoinAudit = joinAudit
		if a := at[r.id]; a != "" {
			cfg.Address = a
		}
	}
}

// TestJoinIsAudited: a replica that the leader takes in, and one that reports
// from another address, leaves an audit entry in the transaction that changes
// the list of members. One that only comes back changes nothing.
func TestJoinIsAudited(t *testing.T) {
	bubble(t, func(_ *testing.T, d *deployment) {
		at := map[controlstore.ServerID]string{}
		d.auditJoins(at)
		d.start("a")
		b := d.start("b")
		began := membership{members: []string{"a at a.test:8090"}}
		joined := membership{members: []string{"a at a.test:8090", "b at b.test:8090"}, audits: []string{"b at b.test:8090"}}
		d.wantMemberships(began, joined)
		b.stop()
		b.open()
		b.joined()
		d.pass(time.Minute)
		d.wantMemberships(began, joined)
		at["b"] = "elsewhere.test:8090"
		b.stop()
		b.open()
		b.joined()
		d.pass(time.Minute)
		d.wantMemberships(began, joined,
			membership{members: []string{"a at a.test:8090", "b at elsewhere.test:8090"}, audits: []string{"b at elsewhere.test:8090"}})
	})
}

// TestFirstReplicaJoinsNobody: the first replica of an empty deployment becomes
// its member without an audit entry, as under the raft driver: nobody took it
// in.
func TestFirstReplicaJoinsNobody(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		d.auditJoins(nil)
		a := d.start("a")
		d.wantMemberships(membership{members: []string{"a at a.test:8090"}})
		if got := a.audits(); len(got) != 0 {
			t.Errorf("the audit log holds %q, want nothing", got)
		}
	})
}

// TestJoinOfAReplicaThatLeadsIsAudited: a new replica that gets the lease
// before a leader took it in becomes a member by itself, and the transaction
// that says so holds the audit entry too.
func TestJoinOfAReplicaThatLeadsIsAudited(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		d.auditJoins(nil)
		d.start("a").stop()
		b := d.start("b")
		if b.LeaderInfo() != 1 {
			t.Fatalf("replica b does not lead\n%s", d.describe())
		}
		d.wantMemberships(
			membership{members: []string{"a at a.test:8090"}},
			membership{members: []string{"a at a.test:8090", "b at b.test:8090"}, audits: []string{"b at b.test:8090"}},
		)
	})
}

// TestMoveOfAReplicaThatLeadsIsAudited: a replica that comes back under another
// address and gets the lease before a leader heard of it notes the address by
// itself, and the transaction that says so holds the audit entry too.
func TestMoveOfAReplicaThatLeadsIsAudited(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		at := map[controlstore.ServerID]string{}
		d.auditJoins(at)
		a := d.start("a")
		a.stop()
		at["a"] = "elsewhere.test:8090"
		a.open()
		a.joined()
		if a.LeaderInfo() != 1 {
			t.Fatalf("replica a does not lead\n%s", d.describe())
		}
		d.wantMemberships(
			membership{members: []string{"a at a.test:8090"}},
			membership{members: []string{"a at elsewhere.test:8090"}, audits: []string{"a at elsewhere.test:8090"}},
		)
	})
}

// TestJoinWithoutItsAuditEntry: a replica whose audit entry cannot be written
// stays out, whether a leader is to take it in or it gets the lease itself.
func TestJoinWithoutItsAuditEntry(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		d.tweak = func(_ *replica, cfg *Config) {
			cfg.JoinAudit = func(controlstore.Member) ([]byte, error) { return nil, errors.New("no entry") }
		}
		a := d.start("a")
		b := d.add("b")
		b.open()
		d.pass(time.Minute)
		a.stop()
		d.pass(time.Minute)
		d.wantMemberships(membership{members: []string{"a at a.test:8090"}})
		if b.LeaderInfo() != 0 {
			t.Error("replica b leads although it is no member")
		}
		for _, r := range []struct {
			name string
			logs *logBuffer
		}{{"leader", a.logs}, {"replica", b.logs}} {
			if r.logs.count("the audit entry of replica b: no entry") == 0 {
				t.Errorf("the %s does not say why the replica stays out:\n%s", r.name, r.logs.text())
			}
		}
	})
}

// TestRevokedReplicaDoesNotLead: a replica that was removed halts before it
// takes the lease, also when nobody else wants it, so it cannot enter the list
// of members again by leading.
func TestRevokedReplicaDoesNotLead(t *testing.T) {
	alone := membership{members: []string{"a at a.test:8090"}}
	both := membership{members: []string{"a at a.test:8090", "b at b.test:8090"}, audits: []string{"b at b.test:8090"}}
	check := func(t *testing.T, d *deployment, b *replica, want ...membership) {
		t.Helper()
		takes := d.db.count("take")
		b.wantHalt(controlstore.HaltRemoved)
		d.pass(time.Minute)
		if got := d.db.count("take") - takes; got != 0 {
			t.Errorf("the removed replica asked for the lease %d times", got)
		}
		d.wantMemberships(want...)
	}
	t.Run("removed while it was away", func(t *testing.T) {
		bubble(t, func(t *testing.T, d *deployment) {
			d.auditJoins(nil)
			a, b := d.start("a"), d.start("b")
			b.crash()
			var err error
			d.do("the removal answered", time.Minute, func() { err = a.RemoveVoter(t.Context(), "b", nil) })
			if err != nil {
				t.Fatal(err)
			}
			a.stop()
			b.open()
			check(t, d, b, alone, both, alone)
		})
	})
	// The rule holds at the lease itself, whatever told the replica of its
	// removal: its state says so here without an entry of the log.
	t.Run("at the lease", func(t *testing.T) {
		bubble(t, func(t *testing.T, d *deployment) {
			d.auditJoins(nil)
			a, b := d.start("a"), d.start("b")
			data, err := b.machine.Prepare(controlstore.Proposal{Ops: []controlstore.Op{controlstore.RevokePeer{ServerID: "b"}}}, d.clk.Now())
			if err != nil {
				t.Fatal(err)
			}
			b.machine.SetConfiguration(b.machine.Index()+1, []controlstore.Member{member("a", address("a"))})
			if res, err := b.machine.Apply(b.machine.Index()+1, data); err != nil || res.Rejected != nil {
				t.Fatalf("the removal = %+v, %v", res, err)
			}
			a.stop()
			check(t, d, b, alone, both)
		})
	})
}

// TestReports: the leader shows what every replica reports: its versions, its
// configuration, its address and how far it applied the log; a follower shows
// nothing.
func TestReports(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		d.tweak = func(r *replica, cfg *Config) { cfg.ConfigDigest = func() string { return "config of " + string(r.id) } }
		a, b, _ := d.three()
		a.mustPropose(audit("x"))
		d.pass(controlstore.ReportInterval)
		got := a.LiveReports()
		if len(got) != 3 {
			t.Fatalf("LiveReports = %+v, want three", got)
		}
		for i, id := range []controlstore.ServerID{"a", "b", "c"} {
			r := got[i]
			if r.ServerID != id || r.Address != address(id) || r.BinaryVersion != testVersion || r.ConfigDigest != "config of "+string(id) || r.AppliedIndex != a.machine.Index() {
				t.Errorf("the report of %s = %+v", id, r)
			}
		}
		if got := b.LiveReports(); got != nil {
			t.Errorf("LiveReports of a follower = %+v, want none", got)
		}
	})
}

// TestRemoveVoter: a removed replica halts and stays out, and the entry that
// removes it holds the audit entry too. The leader cannot be removed, nor a
// replica that is none, and only the leader removes.
func TestRemoveVoter(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		a, b, c := d.three()
		remove := func(r *replica, id controlstore.ServerID) error {
			var err error
			d.do("the removal answered", time.Minute, func() { err = r.RemoveVoter(t.Context(), id, []byte("removed "+string(id))) })
			return err
		}
		if err := remove(b, "c"); !errors.Is(err, controlstore.ErrNoLeader) {
			t.Errorf("RemoveVoter on a follower = %v, want RZ-CP-004", err)
		}
		if err := remove(a, "a"); !errors.Is(err, controlstore.ErrRemoveRefused) {
			t.Errorf("RemoveVoter of the leader = %v, want RZ-CP-019", err)
		}
		if err := remove(a, "nobody"); !errors.Is(err, controlstore.ErrNotFound) {
			t.Errorf("RemoveVoter of a stranger = %v, want ErrNotFound", err)
		}
		if got := a.audits(); len(got) != 0 {
			t.Errorf("the refused removals left %q", got)
		}
		transactions := d.db.count("append")
		if err := remove(a, "c"); err != nil {
			t.Fatalf("RemoveVoter = %v", err)
		}
		if got := d.db.count("append") - transactions; got != 1 {
			t.Errorf("the removal took %d transactions, want one", got)
		}
		if got := a.audits(); !slices.Equal(got, []string{"removed c"}) {
			t.Errorf("the audit log holds %q", got)
		}
		if got := a.memberAddresses(); len(got) != 2 || got["c"] != "" {
			t.Errorf("the members are %v", got)
		}
		c.wantHalt(controlstore.HaltRemoved)
		// Its data directory never serves again, also once the entry is behind a
		// snapshot.
		c.stop()
		if err := a.snapshotNow(); err != nil {
			t.Fatal(err)
		}
		st := d.db.copied()
		st.entries = nil
		d.db.setBack(st)
		c.mu.Lock()
		c.halts = nil
		c.mu.Unlock()
		c.open()
		c.wantHalt(controlstore.HaltRemoved)
		if c.loaded() {
			t.Error("the removed replica is ready")
		}
		// The address is free for another one.
		d.tweak = func(r *replica, cfg *Config) {
			if r.id == "d" {
				cfg.Address = address("c")
			}
		}
		d.start("d")
		if got := a.memberAddresses(); len(got) != 3 || got["d"] != address("c") {
			t.Errorf("the members are %v, want d in the place of c", got)
		}
	})
}

// TestRemovedWhileAway: a replica that is removed while it does not run halts
// when it comes back.
func TestRemovedWhileAway(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		a, b := d.start("a"), d.start("b")
		b.crash()
		var err error
		d.do("the removal answered", time.Minute, func() { err = a.RemoveVoter(t.Context(), "b", nil) })
		if err != nil {
			t.Fatal(err)
		}
		b.open()
		b.wantHalt(controlstore.HaltRemoved)
		d.pass(time.Minute)
		if got := a.memberAddresses(); len(got) != 1 {
			t.Errorf("the members are %v, want a alone", got)
		}
	})
}

// TestBinaryOfAnotherMinor: a replica whose binary is older than the Control
// Store version, or more than one minor newer, halts before it is ready, and
// becomes no member.
func TestBinaryOfAnotherMinor(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		a := d.start("a")
		for id, tc := range map[controlstore.ServerID]struct{ version, reason string }{
			"old": {"0.7.3", controlstore.HaltVersion},
			"new": {"0.10.0", controlstore.HaltSkippedMinor},
		} {
			d.versions[id] = tc.version
			r := d.add(id)
			r.open()
			r.wantHalt(tc.reason)
			if r.loaded() {
				t.Errorf("replica %s is ready with binary %s", id, tc.version)
			}
		}
		if got := a.memberAddresses(); len(got) != 1 {
			t.Errorf("the members are %v, want a alone", got)
		}
	})
}

// TestReportRefused: while a member has not reported a snapshot past the last
// finalize, the leader refuses the report of a newer binary, whose replica
// halts and becomes no member; without a leader the replica halts before it
// takes the lease.
func TestReportRefused(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		d.start("a")
		d.start("b")
		l := d.upgrade("0.9.0")
		for _, r := range d.all {
			if r != l {
				r.crash()
			}
		}
		l.finalize()
		d.until("a snapshot", time.Minute, func() bool { return d.db.copied().snap != nil })
		d.versions["c"] = "0.10.0"
		c := d.add("c")
		c.open()
		h := c.halted(controlstore.HaltReport)
		if !strings.Contains(h.Error(), controlstore.CodeFinalize) {
			t.Errorf("the halt = %v, want the leader's RZ-CP-021", h)
		}
		if got := l.memberAddresses(); len(got) != 2 {
			t.Errorf("the members are %v, want the first two", got)
		}
		l.crash()
		d.versions["e"] = "0.10.0"
		e := d.add("e")
		e.open()
		e.wantHalt(controlstore.HaltReport)
		if st := d.db.copied(); st.lease.holder == "e" {
			t.Error("the refused replica holds the lease")
		}
	})
}
