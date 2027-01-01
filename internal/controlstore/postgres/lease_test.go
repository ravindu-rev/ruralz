// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// over reports whether a channel is closed.
func over(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// TestOneReplicaLeads: of three replicas one leads, the others follow it and
// name it, and every one of them is a member without having joined.
func TestOneReplicaLeads(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		a, b, c := d.three()
		lead, err := a.AwaitLeadership(t.Context())
		if err != nil || lead.Term != 1 || lead.BarrierIndex == 0 {
			t.Errorf("AwaitLeadership = term %d, barrier %d, %v, want term 1 past the entry that set the version", lead.Term, lead.BarrierIndex, err)
		}
		if over(lead.Lost()) {
			t.Error("the leadership is lost at once")
		}
		for _, r := range d.all {
			if id, addr := r.Leader(); id != "a" || addr != address("a") {
				t.Errorf("replica %s takes %q at %q for the leader, want a", r.id, id, addr)
			}
			want := int64(0)
			if r == a {
				want = 1
			}
			if got := r.LeaderInfo(); got != want {
				t.Errorf("LeaderInfo of %s = %d, want %d", r.id, got, want)
			}
			var members []controlstore.ServerID
			_ = r.View(func(v controlstore.View) { members = v.MemberIDs() })
			if !slices.Equal(members, []controlstore.ServerID{"a", "b", "c"}) {
				t.Errorf("the members on %s are %v", r.id, members)
			}
		}
		for _, r := range []*replica{b, c} {
			_, err := r.propose(audit("x"))
			var e *controlstore.Error
			if !errors.Is(err, controlstore.ErrNoLeader) || !errors.As(err, &e) || e.Leader() != address("a") {
				t.Errorf("Propose on the follower %s = %v, want RZ-CP-004 with the leader's address", r.id, err)
			}
		}
	})
}

// TestLeaseRenewal: a leader renews its lease every 2 s for 10 s more, and
// keeps its term for as long as it does.
func TestLeaseRenewal(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		a := d.start("a")
		lead, err := a.AwaitLeadership(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		before, began := d.db.count("renew"), d.clk.Now()
		d.pass(time.Minute)
		if got := d.db.count("renew") - before; got != 30 {
			t.Errorf("%d renewals in %s, want one each 2 s", got, d.clk.Since(began))
		}
		st := d.db.copied()
		if left := st.lease.expires.Sub(d.clk.Now().Add(d.db.ahead)); left != DefaultLease {
			t.Errorf("right after a renewal the lease lasts %s, want %s", left, DefaultLease)
		}
		if over(lead.Lost()) || st.lease.term != 1 {
			t.Errorf("the lease is at term %d, lost %v, want the first one held", st.lease.term, over(lead.Lost()))
		}
	})
}

// TestLeaderStopsBeforeItsLeaseExpires: a leader that cannot renew stops
// leading 8 s after the start of its last good renewal by its own clock, and no
// other replica takes the lease before it expired 2 s later.
func TestLeaderStopsBeforeItsLeaseExpires(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		a, _, _ := d.three()
		lead, err := a.AwaitLeadership(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		d.pass(time.Minute)
		renewed := d.clk.Now()
		a.db.cutOff(errors.New("no route to the database"))
		d.until("without the leader", time.Minute, func() bool { return over(lead.Lost()) })
		if got := d.clk.Since(renewed); got != 8*time.Second {
			t.Errorf("the leader stopped %s after its last renewal, want 8 s", got)
		}
		if a.LeaderInfo() != 0 || d.leader() != nil {
			t.Error("a replica leads before the lease expired")
		}
		next := d.await()
		if got := d.clk.Since(renewed); got != DefaultLease {
			t.Errorf("replica %s leads %s after the last renewal, want %s", next.id, got, DefaultLease)
		}
		took, err := next.AwaitLeadership(t.Context())
		if err != nil || took.Term <= lead.Term {
			t.Errorf("the next term is %d, %v, want one above %d", took.Term, err, lead.Term)
		}
		a.db.cutOff(nil)
		d.until("followed by the one that led", time.Minute, func() bool { id, _ := a.Leader(); return id == next.id })
	})
}

// TestHeldFromTheStartOfARenewal: what a renewal took counts against the time
// that the leader may lead, as the database may have begun the lease anew at
// any moment of it.
func TestHeldFromTheStartOfARenewal(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		a := d.start("a")
		d.pass(time.Minute)
		asked, answer := make(chan time.Time, 1), make(chan struct{})
		a.db.faulty(func(op string) fault {
			if op == "renew" {
				asked <- d.clk.Now()
				<-answer
				a.db.faulty(func(string) fault { return faultRefused })
			}
			return faultNone
		})
		var start time.Time
		d.until("renewing", time.Minute, func() bool {
			select {
			case start = <-asked:
				return true
			default:
				return false
			}
		})
		d.pass(2500 * time.Millisecond)
		close(answer)
		d.until("without a leader", time.Minute, func() bool { return a.LeaderInfo() == 0 })
		if got := d.clk.Since(start); got != 8*time.Second {
			t.Errorf("the leader stopped %s after its last good renewal began, want 8 s", got)
		}
	})
}

// TestLeadsByTheClock: a replica that stood still does not lead by the word of
// a timer that is late.
func TestLeadsByTheClock(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		late := false
		d.tweak = func(_ *replica, cfg *Config) { cfg.waits = lateTimers{Fake: d.clk, late: &late} }
		a := d.start("a")
		late = true
		a.db.cutOff(errors.New("the machine stood still"))
		d.clk.Jump(8 * time.Second)
		if a.LeaderInfo() != 0 {
			t.Error("the replica leads 8 s after its last renewal")
		}
		if f, _ := a.Freshness(); f != controlstore.Fresh {
			t.Errorf("Freshness = %s, want that of a follower that heard from a leader 8 s ago", f)
		}
		if _, err := a.Propose(t.Context(), audit("x")); !errors.Is(err, controlstore.ErrNoLeader) {
			t.Errorf("Propose = %v, want RZ-CP-004", err)
		}
		synctest.Wait()
		a.db.cutOff(nil)
	})
}

// TestReleasedLeaseIsTakenAtOnce: a leader that stops gives the lease up, and
// another replica leads without waiting for it to expire.
func TestReleasedLeaseIsTakenAtOnce(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		a, _, _ := d.three()
		lead, err := a.AwaitLeadership(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		a.mustPropose(audit("before"))
		stopped := d.clk.Now()
		a.stop()
		if !over(lead.Lost()) {
			t.Error("the leader stopped and Lost is open")
		}
		next := d.await()
		if got := d.clk.Since(stopped); got != 0 {
			t.Errorf("replica %s leads %s after the leader stopped, want at once", next.id, got)
		}
		if got := next.audits(); !slices.Equal(got, []string{"before"}) {
			t.Errorf("the new leader applied %q", got)
		}
		next.mustPropose(audit("after"))
	})
}

// TestCrashedLeaderIsReplaced: the lease of a replica that vanished expires, and
// another one leads at the next term, 10 s after the last renewal.
func TestCrashedLeaderIsReplaced(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		a, _, _ := d.three()
		d.pass(time.Minute)
		renewed := d.clk.Now()
		a.crash()
		next := d.await()
		if got := d.clk.Since(renewed); got != DefaultLease {
			t.Errorf("replica %s leads %s after the last renewal, want %s", next.id, got, DefaultLease)
		}
		if st := d.db.copied(); st.lease.term != 2 {
			t.Errorf("the lease is at term %d, want 2", st.lease.term)
		}
	})
}

// TestFreshness: a follower is fresh until the last renewal it knows of is one
// lease ago, then stale, and rebalancing after 30 s of that; the age it reports
// is that of the renewal.
func TestFreshness(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		a, b := d.start("a"), d.start("b")
		// From here on the follower looks at the database a second after each
		// renewal.
		d.pass(time.Second)
		signal(b.wakeCh)
		d.pass(time.Minute)
		if f, age := b.Freshness(); f != controlstore.Fresh || age != time.Second {
			t.Errorf("Freshness while the leader renews = %s after %s, want fresh after 1 s", f, age)
		}
		if f, age := a.Freshness(); f != controlstore.Fresh || age != 0 || a.LeaderContactAgeSeconds() != 0 {
			t.Errorf("Freshness of the leader = %s after %s", f, age)
		}
		d.db.stop()
		defer d.db.serve()
		for _, step := range []struct {
			pass time.Duration
			want controlstore.Freshness
			age  int64
		}{
			{8900 * time.Millisecond, controlstore.Fresh, 9},
			{200 * time.Millisecond, controlstore.Stale, 10},
			{29800 * time.Millisecond, controlstore.Stale, 39},
			{200 * time.Millisecond, controlstore.Rebalancing, 40},
		} {
			d.pass(step.pass)
			if f, age := b.Freshness(); f != step.want || b.LeaderContactAgeSeconds() != step.age {
				t.Errorf("Freshness %s after the last renewal = %s, age %d s, want %s, %d s", age, f, b.LeaderContactAgeSeconds(), step.want, step.age)
			}
		}
	})
}

// TestDatabaseClockSetBack: a lease lasts no longer than it was for, by the
// clock of the replicas that see it, when the database's clock is set back
// before its holder can renew it, or before the replica that it is kept for
// takes it.
func TestDatabaseClockSetBack(t *testing.T) {
	t.Run("the leader vanished", func(t *testing.T) {
		bubble(t, func(t *testing.T, d *deployment) {
			a, _, _ := d.three()
			d.pass(time.Minute)
			renewed := d.clk.Now()
			a.crash()
			d.db.turn(-time.Hour)
			next := d.await()
			if got := d.clk.Since(renewed); got < DefaultLease || got > DefaultLease+pollInterval {
				t.Errorf("replica %s leads %s after the last renewal, want %s, and %s at most for the others to have seen it",
					next.id, got, DefaultLease, pollInterval)
			}
			next.mustPropose(audit("after"))
		})
	})
	t.Run("its successor vanished too", func(t *testing.T) {
		bubble(t, func(t *testing.T, d *deployment) {
			a, b, c := d.three()
			// The next report comes from b, so the transfer names it first.
			d.pass(time.Second)
			b.reportOnce()
			b.db.cutOff(errors.New("no route to the database"))
			over := make(chan error, 1)
			go func() { over <- a.TransferLeadership(context.Background(), "a") }()
			d.until("kept for b", time.Second, func() bool { return d.db.copied().lease.successor == "b" })
			released := d.clk.Now()
			a.crash()
			if err := <-over; err == nil {
				t.Error("TransferLeadership of a replica that stopped = nil")
			}
			d.db.turn(-time.Hour)
			if next := d.await(); next != c {
				t.Errorf("replica %s leads, want c", next.id)
			}
			if got := d.clk.Since(released); got < reserved || got > reserved+pollInterval {
				t.Errorf("replica c leads %s after the lease was kept for b for %s", got, reserved)
			}
			b.db.cutOff(nil)
		})
	})
	t.Run("the leader goes on", func(t *testing.T) {
		bubble(t, func(t *testing.T, d *deployment) {
			a, _, _ := d.three()
			lead, err := a.AwaitLeadership(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			d.pass(time.Minute)
			d.db.turn(-time.Hour)
			a.mustPropose(audit("after"))
			d.pass(time.Minute)
			if over(lead.Lost()) || a.LeaderInfo() != 1 {
				t.Error("a leader that renews its lease lost it")
			}
		})
	})
}

// TestDatabaseClockSetForward: a lease that the database's clock ends early goes
// to another replica, and the former leader, which learns of it with its next
// transaction, appends nothing any more.
func TestDatabaseClockSetForward(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		a, b, _ := d.three()
		lead, err := a.AwaitLeadership(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		a.mustPropose(audit("before"))
		d.db.turn(time.Hour)
		signal(b.wakeCh)
		d.until("led by b", pollInterval, func() bool { return b.LeaderInfo() == 1 })
		if _, err := a.propose(audit("lost")); !errors.Is(err, controlstore.ErrNoLeader) {
			t.Errorf("Propose on the former leader = %v, want RZ-CP-004", err)
		}
		if !over(lead.Lost()) || a.LeaderInfo() != 0 {
			t.Error("the former leader still leads after its transaction was refused")
		}
		b.mustPropose(audit("after"))
		if got := b.audits(); !slices.Equal(got, []string{"before", "after"}) {
			t.Errorf("the log holds %q", got)
		}
	})
}

// TestContactWhileTheDatabaseClockIsSetBack: a follower counts from when it
// learned of the last renewal, also when the database's clock has that renewal
// in the time to come, and names no leader longer than the lease lasts.
func TestContactWhileTheDatabaseClockIsSetBack(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		_, b := d.start("a"), d.start("b")
		// From here on the follower looks at the database a second after each
		// renewal.
		d.pass(time.Second)
		signal(b.wakeCh)
		d.pass(time.Minute)
		d.db.turn(-time.Hour)
		signal(b.wakeCh)
		synctest.Wait()
		d.db.stop()
		defer d.db.serve()
		for _, step := range []struct {
			pass   time.Duration
			want   controlstore.Freshness
			age    int64
			leader controlstore.ServerID
		}{
			{8900 * time.Millisecond, controlstore.Fresh, 9, "a"},
			{200 * time.Millisecond, controlstore.Stale, 10, "a"},
			{time.Second, controlstore.Stale, 11, ""},
		} {
			d.pass(step.pass)
			if f, age := b.Freshness(); f != step.want || b.LeaderContactAgeSeconds() != step.age {
				t.Errorf("Freshness %s after the last renewal = %s, age %d s, want %s, %d s", age, f, b.LeaderContactAgeSeconds(), step.want, step.age)
			}
			if id, _ := b.Leader(); id != step.leader {
				t.Errorf("%d s after the last renewal the follower takes %q for the leader, want %q", step.age, id, step.leader)
			}
		}
	})
}

// TestTransferLeadership: the leader gives the lease to a replica that reports
// to it, which leads at once, and does so again when asked again.
func TestTransferLeadership(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		a, b, _ := d.three()
		lead, err := a.AwaitLeadership(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		transfer := func(r *replica, from controlstore.ServerID) error {
			var err error
			d.do("the transfer over", time.Minute, func() { err = r.TransferLeadership(context.Background(), from) })
			return err
		}
		if err := transfer(a, "b"); err != nil || over(lead.Lost()) {
			t.Errorf("TransferLeadership from a replica that does not lead = %v, want nothing done", err)
		}
		if err := transfer(b, "a"); !errors.Is(err, controlstore.ErrNoLeader) {
			t.Errorf("TransferLeadership on a follower = %v, want RZ-CP-004", err)
		}
		began := d.clk.Now()
		if err := transfer(a, "a"); err != nil {
			t.Fatalf("TransferLeadership = %v", err)
		}
		next := d.leader()
		if !over(lead.Lost()) || next == nil || next == a || d.clk.Now() != began {
			t.Fatalf("after %s the leader is not another replica\n%s", d.clk.Since(began), d.describe())
		}
		if err := transfer(next, next.id); err != nil {
			t.Fatalf("the next TransferLeadership = %v", err)
		}
		if l := d.leader(); l == nil || l == next {
			t.Errorf("the second transfer left the leader where it was\n%s", d.describe())
		}
	})
}

// TestTransferPassesOverASilentReplica: a transfer names another replica when
// the one it named does not take the lease, and nobody else takes it before.
func TestTransferPassesOverASilentReplica(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		a, b, c := d.three()
		// The next report comes from b, so the transfer names it first.
		d.pass(time.Second)
		b.reportOnce()
		b.db.cutOff(errors.New("no route to the database"))
		began := d.clk.Now()
		var err error
		d.do("the transfer over", time.Minute, func() { err = a.TransferLeadership(context.Background(), "a") })
		if err != nil || d.leader() != c {
			t.Fatalf("TransferLeadership = %v, want c to lead\n%s", err, d.describe())
		}
		if got := d.clk.Since(began); got < reserved || got > 2*reserved {
			t.Errorf("the transfer took %s, want the %s that the lease was kept for b, and little more", got, reserved)
		}
		b.db.cutOff(nil)
	})
}

// TestTransferWithoutAnotherReplica: a transfer fails with RZ-CP-004 in a
// deployment of one replica, and when no other one reports, and the leader
// goes on.
func TestTransferWithoutAnotherReplica(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		a := d.start("a")
		var err error
		d.do("the transfer over", time.Minute, func() { err = a.TransferLeadership(context.Background(), "a") })
		if !errors.Is(err, controlstore.ErrNoLeader) || !errors.Is(err, errNoOtherReplica) {
			t.Errorf("TransferLeadership of a replica alone = %v, want RZ-CP-004", err)
		}
		b := d.start("b")
		b.crash()
		d.pass(controlstore.SilenceLimit)
		began := d.clk.Now()
		d.do("the transfer over", time.Minute, func() { err = a.TransferLeadership(context.Background(), "a") })
		if !errors.Is(err, controlstore.ErrNoLeader) || !errors.Is(err, errNobodyAnswers) {
			t.Errorf("TransferLeadership to a replica that is gone = %v, want RZ-CP-004", err)
		}
		if got := d.clk.Since(began); got != controlstore.TransferWait {
			t.Errorf("the transfer gave up after %s, want %s", got, controlstore.TransferWait)
		}
		if d.leader() != a {
			t.Errorf("the leader stopped leading\n%s", d.describe())
		}
	})
}

// TestStepDown: a leader that steps down for a stop waits for another replica
// that reports to take the lease, and no longer than it leaves the lease to the
// others. Where none reports it waits for nobody and leads on.
func TestStepDown(t *testing.T) {
	stepDown := func(d *deployment, r *replica) (took time.Duration, err error) {
		began := d.clk.Now()
		d.do("the step down over", time.Minute, func() { err = r.StepDown(context.Background()) })
		return d.clk.Since(began), err
	}
	t.Run("another replica takes over", func(t *testing.T) {
		bubble(t, func(t *testing.T, d *deployment) {
			a, b, _ := d.three()
			if took, err := stepDown(d, b); err != nil || took != 0 || d.leader() != a {
				t.Errorf("StepDown of a follower = %v after %s, want nothing done", err, took)
			}
			if took, err := stepDown(d, a); err != nil || took != 0 {
				t.Errorf("StepDown of the leader = %v after %s, want nil at once", err, took)
			}
			if l := d.leader(); l == nil || l == a {
				t.Errorf("no other replica leads\n%s", d.describe())
			}
		})
	})
	t.Run("nobody reports", func(t *testing.T) {
		bubble(t, func(t *testing.T, d *deployment) {
			a, b := d.start("a"), d.start("b")
			b.crash()
			d.pass(controlstore.SilenceLimit)
			if took, err := stepDown(d, a); err != nil || took != 0 || d.leader() != a {
				t.Errorf("StepDown = %v after %s, want nil at once, and the replica to lead on\n%s", err, took, d.describe())
			}
			a.mustPropose(audit("still"))
		})
	})
	t.Run("nobody takes the lease", func(t *testing.T) {
		bubble(t, func(t *testing.T, d *deployment) {
			a, b := d.start("a"), d.start("b")
			b.db.cutOff(errors.New("no route to the database"))
			if took, err := stepDown(d, a); !errors.Is(err, controlstore.ErrNoLeader) || took != leftToOthers {
				t.Errorf("StepDown = %v after %s, want RZ-CP-004 after %s", err, took, leftToOthers)
			}
			b.db.cutOff(nil)
			a.stop()
			d.until("led by b", time.Minute, func() bool { return b.LeaderInfo() == 1 })
		})
	})
}

// TestAwaitLeadershipEnds: a replica that waits to lead stops waiting with its
// context, when it halts and when it stops.
func TestAwaitLeadershipEnds(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		_, b, c := d.three()
		ctx, cancel := context.WithCancel(t.Context())
		errs := make(chan error, 1)
		go func() {
			_, err := b.AwaitLeadership(ctx)
			errs <- err
		}()
		synctest.Wait()
		cancel()
		if err := <-errs; !errors.Is(err, context.Canceled) {
			t.Errorf("AwaitLeadership with its context ended = %v", err)
		}
		go func() {
			_, err := b.AwaitLeadership(t.Context())
			errs <- err
		}()
		synctest.Wait()
		b.haltWith(&controlstore.HaltError{Reason: controlstore.HaltReport})
		if err := <-errs; !errors.Is(err, controlstore.ErrHalted) {
			t.Errorf("AwaitLeadership on a replica that halts = %v, want ErrHalted", err)
		}
		s := c.Store
		go func() {
			_, err := s.AwaitLeadership(t.Context())
			errs <- err
		}()
		synctest.Wait()
		c.stop()
		if err := <-errs; !errors.Is(err, controlstore.ErrClosed) {
			t.Errorf("AwaitLeadership on a replica that stops = %v, want ErrClosed", err)
		}
	})
}

// TestTermsRiseInADatabaseThatLostSome: a replica takes a term above every one
// it has seen, also in a database that counts fewer.
func TestTermsRiseInADatabaseThatLostSome(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		a := d.start("a")
		before := d.db.copied()
		for range 3 {
			a.crash()
			a.open()
			d.await()
		}
		seen := d.db.copied().lease.term
		a.crash()
		// The log did not change meanwhile, only the lease did.
		st := d.db.copied()
		st.lease, st.terms = before.lease, before.terms
		d.db.setBack(st)
		a.open()
		d.await()
		if got := d.db.copied().lease.term; got <= seen {
			t.Errorf("the replica leads at term %d, want one above %d, which it led at before", got, seen)
		}
	})
}
