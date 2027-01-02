// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// proposed starts a proposal and returns what its answer will be sent on.
func (r *replica) proposed(p controlstore.Proposal) <-chan error {
	s, errs := r.Store, make(chan error, 1)
	go func() {
		_, err := s.Propose(context.Background(), p)
		errs <- err
	}()
	return errs
}

// answered waits until every channel has an answer, and returns them.
func (d *deployment) answered(chans ...<-chan error) []error {
	d.t.Helper()
	out := make([]error, len(chans))
	for i, ch := range chans {
		d.until(fmt.Sprintf("proposal %d answered", i), time.Minute, func() bool { return len(ch) > 0 })
		out[i] = <-ch
	}
	return out
}

// logged returns how many entries of the database's log hold text.
func (d *deployment) logged(text string) int {
	n := 0
	for _, e := range d.db.copied().entries {
		if e.Kind != kindCommand {
			continue
		}
		cmd, err := controlstore.DecodeCommand(e.Data)
		if err != nil {
			d.t.Fatal(err)
		}
		for _, op := range cmd.Ops {
			a, ok := op.(controlstore.AppendAudit)
			if ok && slices.ContainsFunc(a.Entries, func(b []byte) bool { return string(b) == text }) {
				n++
			}
		}
	}
	return n
}

// TestProposeReachesEveryReplica: a committed entry shows on every replica at
// once, in the same order.
func TestProposeReachesEveryReplica(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		a, b, c := d.three()
		began := d.clk.Now()
		var want []string
		for i := range 5 {
			text := fmt.Sprintf("entry %d", i)
			want = append(want, text)
			a.mustPropose(audit(text))
		}
		synctest.Wait()
		for _, r := range []*replica{a, b, c} {
			if got := r.audits(); !slices.Equal(got, want) {
				t.Errorf("replica %s applied %q, want %q", r.id, got, want)
			}
		}
		if d.clk.Now() != began {
			t.Errorf("the entries took %s", d.clk.Since(began))
		}
	})
}

// TestBrokenCommit: an entry whose transaction broke commits exactly once,
// whether the transaction had committed, had not, or still runs when the
// leader looks, and the leader goes on leading.
func TestBrokenCommit(t *testing.T) {
	for name, tc := range map[string]struct {
		faults []fault
		late   bool
	}{
		"the transaction did not commit":                  {faults: []fault{faultBroken}},
		"the transaction committed":                       {faults: []fault{faultLost}},
		"the transaction still runs":                      {faults: []fault{faultLate}, late: true},
		"each time anew":                                  {faults: []fault{faultBroken, faultLate, faultBroken, faultLost}, late: true},
		"the database refused, then broke":                {faults: []fault{faultRefused, faultRefused, faultBroken}},
		"the database gave no answer, and did not commit": {faults: []fault{faultHangs}},
	} {
		t.Run(name, func(t *testing.T) {
			bubble(t, func(t *testing.T, d *deployment) {
				a, b, c := d.three()
				lead, err := a.AwaitLeadership(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				a.db.once("append", tc.faults...)
				res := a.mustPropose(audit("once"))
				if res.Index == 0 || len(res.AuditSeqs) != 1 {
					t.Errorf("Propose = %+v, want the entry's own result", res)
				}
				if tc.late {
					// What was under way in the old term changes nothing.
					if err := d.db.runLate(); err != nil {
						t.Errorf("the late transaction = %v", err)
					}
				}
				a.mustPropose(audit("next"))
				d.pass(time.Minute)
				for _, r := range []*replica{a, b, c} {
					if got := r.audits(); !slices.Equal(got, []string{"once", "next"}) {
						t.Errorf("replica %s applied %q, want each entry once", r.id, got)
					}
				}
				if over(lead.Lost()) || a.LeaderInfo() != 1 {
					t.Error("the leader stopped leading")
				}
			})
		})
	}
}

// TestDeposedLeaderCommitsNothing: the entry of a leader whose lease another
// replica took never commits, however late its transaction runs, and its
// proposer gets RZ-CP-004.
func TestDeposedLeaderCommitsNothing(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		a, b, c := d.three()
		a.db.faulty(func(op string) fault {
			if op == "append" {
				return faultLate
			}
			return faultRefused
		})
		deposed := a.proposed(audit("deposed"))
		next := d.answered(deposed)
		if !errors.Is(next[0], controlstore.ErrNoLeader) {
			t.Errorf("the proposal of a leader that cannot reach the database = %v, want RZ-CP-004", next[0])
		}
		l := d.await()
		if l == a {
			t.Fatal("the replica without a database leads")
		}
		l.mustPropose(audit("new leader"))
		if err := d.db.runLate(); err != nil {
			t.Errorf("the late transaction = %v", err)
		}
		a.db.faulty(nil)
		d.pass(time.Minute)
		for _, r := range []*replica{a, b, c} {
			if got := r.audits(); !slices.Equal(got, []string{"new leader"}) {
				t.Errorf("replica %s applied %q, want only the new leader's entry", r.id, got)
			}
		}
	})
}

// TestSlowLeaderIsFenced: a leader whose transaction waited until another
// replica led learns from the database that it does not lead any more.
func TestSlowLeaderIsFenced(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		// The lease of this leader is taken from it while it believes to hold
		// it, as when its clock ran slow.
		a, b, _ := d.three()
		lead, err := a.AwaitLeadership(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		st := d.db.copied()
		st.lease.process, st.lease.holder, st.lease.address, st.lease.term = b.process, "b", address("b"), st.lease.term+1
		d.db.setBack(st)
		if _, err := a.propose(audit("fenced")); !errors.Is(err, controlstore.ErrNoLeader) {
			t.Errorf("Propose of a fenced leader = %v, want RZ-CP-004", err)
		}
		if !over(lead.Lost()) {
			t.Error("the fenced leader still leads")
		}
		if n := d.logged("fenced"); n != 0 {
			t.Errorf("the log holds the fenced entry %d times", n)
		}
	})
}

// TestBrokenCommitAcrossLeaders: when another replica took the lease before the
// old leader could settle its broken commit, the log says what became of it.
func TestBrokenCommitAcrossLeaders(t *testing.T) {
	for name, tc := range map[string]struct {
		broke     fault
		committed bool
	}{
		"the transaction committed":   {faultLost, true},
		"the transaction did not run": {faultBroken, false},
	} {
		t.Run(name, func(t *testing.T) {
			bubble(t, func(t *testing.T, d *deployment) {
				a, b, _ := d.three()
				a.db.faulty(func(op string) fault {
					switch op {
					case "append":
						return tc.broke
					case "settle":
						// Another replica takes the lease first.
						st := d.db.copied()
						st.lease.process, st.lease.holder, st.lease.address, st.lease.term = b.process, "b", address("b"), st.lease.term+1
						d.db.setBack(st)
						a.db.faulty(nil)
					}
					return faultNone
				})
				_, err := a.propose(audit("unsettled"))
				if tc.committed && err != nil || !tc.committed && !errors.Is(err, controlstore.ErrNoLeader) {
					t.Errorf("Propose = %v, committed %v", err, tc.committed)
				}
				if a.LeaderInfo() != 0 {
					t.Error("the replica leads although another one took its lease")
				}
				want := 0
				if tc.committed {
					want = 1
				}
				if n := d.logged("unsettled"); n != want {
					t.Errorf("the log holds the entry %d times, want %d", n, want)
				}
			})
		})
	}
}

// TestUnsettledCommit: a leader that cannot settle its broken commit while it
// leads says that the outcome is not known, and applies the entry later if it
// committed.
func TestUnsettledCommit(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		a := d.start("a")
		a.db.faulty(func(op string) fault {
			if op == "append" {
				return faultLost
			}
			return faultRefused
		})
		began := d.clk.Now()
		_, err := a.propose(audit("unknown"))
		if !errors.Is(err, controlstore.ErrNoLeader) || !strings.Contains(err.Error(), "not known") {
			t.Errorf("Propose = %v, want RZ-CP-004 that says so", err)
		}
		if got := d.clk.Since(began); got > 8*time.Second {
			t.Errorf("the answer took %s, longer than the replica led", got)
		}
		if got := a.audits(); len(got) != 0 {
			t.Errorf("the replica applied %q before it knew that it committed", got)
		}
		a.db.faulty(nil)
		d.await()
		if got := a.audits(); !slices.Equal(got, []string{"unknown"}) {
			t.Errorf("the replica applied %q, want the entry that committed", got)
		}
	})
}

// TestProposalsShareTransactions: what is proposed while a transaction is under
// way commits together in the next one.
func TestProposalsShareTransactions(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		a := d.start("a")
		release := make(chan struct{})
		a.db.faulty(func(op string) fault {
			if op == "append" {
				<-release
			}
			return faultNone
		})
		before := d.db.count("append")
		answers := []<-chan error{a.proposed(audit("first"))}
		synctest.Wait()
		for i := range 100 {
			answers = append(answers, a.proposed(audit(fmt.Sprintf("entry %d", i))))
		}
		synctest.Wait()
		close(release)
		for i, err := range d.answered(answers...) {
			if err != nil {
				t.Errorf("proposal %d = %v", i, err)
			}
		}
		if got := d.db.count("append") - before; got != 3 {
			t.Errorf("101 proposals took %d transactions, want the first's, and two of at most %d entries", got, batchEntries)
		}
		if got := len(a.audits()); got != 101 {
			t.Errorf("the replica applied %d entries, want 101", got)
		}
	})
}

// TestTransactionBytes: proposals that are too large together commit in several
// transactions.
func TestTransactionBytes(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		a := d.start("a")
		release := make(chan struct{})
		a.db.faulty(func(op string) fault {
			if op == "append" {
				<-release
			}
			return faultNone
		})
		before := d.db.count("append")
		answers := []<-chan error{a.proposed(audit("first"))}
		synctest.Wait()
		large := strings.Repeat("x", 600<<10)
		for range 10 {
			answers = append(answers, a.proposed(audit(large)))
		}
		synctest.Wait()
		close(release)
		for i, err := range d.answered(answers...) {
			if err != nil {
				t.Errorf("proposal %d = %v", i, err)
			}
		}
		// 600 KiB are 800 KiB in the JSON of an entry, and 5 of them fit.
		if got := d.db.count("append") - before; got != 3 {
			t.Errorf("10 proposals of 800 KiB took %d transactions after the first, want 2 of at most %d bytes", got-1, batchBytes)
		}
	})
}

// TestProposalsEndWithTheirTerm: proposals that wait when the leader stops, or
// loses its lease, all fail, and none commits later.
func TestProposalsEndWithTheirTerm(t *testing.T) {
	for name, end := range map[string]func(d *deployment, a *replica){
		"the replica stops": func(_ *deployment, a *replica) { a.stop() },
		"the lease expires": func(d *deployment, a *replica) {
			a.db.cutOff(errors.New("no route to the database"))
			d.until("without a leader", time.Minute, func() bool { return a.LeaderInfo() == 0 })
			a.db.cutOff(nil)
		},
	} {
		t.Run(name, func(t *testing.T) {
			bubble(t, func(t *testing.T, d *deployment) {
				a := d.start("a")
				release := make(chan struct{})
				a.db.faulty(func(op string) fault {
					if op == "append" {
						<-release
						return faultRefused
					}
					return faultNone
				})
				var answers []<-chan error
				for i := range 2*batchEntries + 10 {
					answers = append(answers, a.proposed(audit(fmt.Sprintf("entry %d", i))))
				}
				synctest.Wait()
				go func() {
					_ = d.clk.Sleep(context.Background(), time.Second)
					close(release)
				}()
				synctest.Wait()
				end(d, a)
				for i, err := range d.answered(answers...) {
					if !errors.Is(err, controlstore.ErrNoLeader) && !errors.Is(err, controlstore.ErrClosed) {
						t.Errorf("proposal %d = %v, want RZ-CP-004 or ErrClosed", i, err)
					}
				}
				d.pass(time.Minute)
				for i := range answers {
					if n := d.logged(fmt.Sprintf("entry %d", i)); n != 0 {
						t.Errorf("the log holds entry %d, whose proposer was told that it did not commit", i)
					}
				}
			})
		})
	}
}

// TestStoppingLeaderFinishesItsTransaction: a replica that stops while its
// transaction is under way waits for the database, so the proposer learns that
// it committed.
func TestStoppingLeaderFinishesItsTransaction(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		a := d.start("a")
		release := make(chan struct{})
		a.db.faulty(func(op string) fault {
			if op == "append" {
				<-release
			}
			return faultNone
		})
		answer := a.proposed(audit("last"))
		synctest.Wait()
		go func() {
			_ = d.clk.Sleep(context.Background(), time.Second)
			close(release)
		}()
		synctest.Wait()
		a.stop()
		if err := d.answered(answer)[0]; err != nil {
			t.Errorf("the proposal under way = %v, want it committed", err)
		}
		if n := d.logged("last"); n != 1 {
			t.Errorf("the log holds the entry %d times, want once", n)
		}
		if st := d.db.copied(); st.lease.holder != "" {
			t.Errorf("the lease is still held by %s", st.lease.holder)
		}
	})
}

// TestProposeRefusals: what a caller may not propose, and an entry that the
// state machine rejects, fail without ending the term.
func TestProposeRefusals(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		a := d.start("a")
		for name, tc := range map[string]struct {
			p    controlstore.Proposal
			want error
		}{
			"nothing":           {controlstore.Proposal{}, controlstore.ErrInvalid},
			"an op of a store":  {controlstore.Proposal{Ops: []controlstore.Op{controlstore.RevokePeer{ServerID: "b"}}}, controlstore.ErrInvalid},
			"too much":          {audit(strings.Repeat("x", controlstore.MaxEntryBytes)), controlstore.ErrEntryTooLarge},
			"a stale condition": {controlstore.Proposal{Ops: []controlstore.Op{controlstore.Put{Bucket: "b", Key: "k", Cond: controlstore.Cond{Index: 99}}}}, controlstore.ErrRejected},
		} {
			if _, err := a.propose(tc.p); !errors.Is(err, tc.want) {
				t.Errorf("Propose of %s = %v, want %v", name, err, tc.want)
			}
		}
		a.mustPropose(audit("fine"))
	})
}
