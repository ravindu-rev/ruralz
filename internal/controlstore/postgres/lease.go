// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// The parts of the lease, which a longer or shorter one keeps: a leader renews
// it after a fifth of it, 2 s, and stops leading once four fifths of it, 8 s,
// have passed since its last renewal began. The last fifth is the margin
// against a clock of the replica that runs slower than the database's.
const (
	leaseParts = 5
	heldParts  = 4
)

// renewAfter returns how long after a renewal the next one is due.
func (s *Store) renewAfter() time.Duration { return s.cfg.Lease / leaseParts }

// heldFor returns how long after a renewal a leader still leads.
func (s *Store) heldFor() time.Duration { return s.cfg.Lease / leaseParts * heldParts }

// term is one term of this replica's leadership.
type term struct {
	// number is the term that the replica took, which its Leadership names.
	number uint64
	// barrier is the index of the last entry before the leader services
	// start.
	barrier uint64
	// lost is closed when the term ends.
	lost chan struct{}

	// renewed is when the last renewal that succeeded began, and until when
	// the replica leads without another one. Only the loop changes them, and
	// guards that with Store.mu.
	renewed, until time.Time
	// watch ends the term at until.
	watch clock.Timer

	// stamp is the term as the lease has it. Only the loop uses it.
	stamp stamp
}

// stamp is what the lease and the entries of a term carry. The term gets
// another one when the loop settles a broken commit.
type stamp struct {
	number uint64
	id     string
}

// leadership returns the term in which this replica leads, or nil. It reads
// the clock, so a replica that was stopped for a while never leads by a timer
// that is late.
func (s *Store) leadership() *term {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lead == nil || !s.rclk.Now().Before(s.lead.until) {
		return nil
	}
	return s.lead
}

// extend notes a renewal of t that began at start and succeeded.
func (s *Store) extend(t *term, start time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t.renewed, t.until = start, start.Add(s.heldFor())
	if s.lead == t {
		t.watch.ResetAt(t.until)
	}
}

// publish starts the leader services of t: every entry before the election is
// applied, as the lease goes only to a replica that applied the whole log. It
// reports false when the replica halted or stops.
func (s *Store) publish(t *term) bool {
	if !s.leads(t) {
		return false
	}
	s.log.Info("leader services start")
	s.leaderServices(t)
	return true
}

// leads has this replica lead in t, and reports false when it halted or stops.
func (s *Store) leads(t *term) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.taking = false
	s.leadChangedLocked()
	if s.halted != nil || s.closed {
		return false
	}
	t.barrier = s.machine.Index()
	t.watch = s.rclk.AfterFuncAt(t.until, func() {
		defer goroutine.Catch(s.wg.Fail)
		s.expire(t)
	})
	s.lead = t
	return true
}

// leadChangedLocked tells who waits that this replica leads, or does not;
// s.mu is held.
func (s *Store) leadChangedLocked() {
	close(s.leadChanged)
	s.leadChanged = make(chan struct{})
}

// take notes that the loop asks for the lease, or that it did not get it.
func (s *Store) take(begins bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.taking = begins
	if !begins {
		s.leadChangedLocked()
	}
}

// awaitElection waits while this replica takes the lease. The others see that
// it has the lease before it leads, and may ask it for something already.
func (s *Store) awaitElection(ctx context.Context) {
	for {
		s.mu.Lock()
		taking, changed := s.taking, s.leadChanged
		s.mu.Unlock()
		if !taking {
			return
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return
		}
	}
}

// expire ends t once its time is over; the timer that calls it may have been
// set again meanwhile.
func (s *Store) expire(t *term) {
	if s.expired(t) {
		s.log.Warn("the lease was not renewed in time, so this replica stops leading")
		s.endTerm()
	}
}

// expired reports whether this replica leads in t, whose time is over.
func (s *Store) expired(t *term) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lead == t && !s.rclk.Now().Before(t.until)
}

// endTerm ends the published leadership, if any.
func (s *Store) endTerm() {
	if s.leadsNoLonger() {
		s.log.Info("leader services stop")
		signal(s.reportCh)
	}
}

// leadsNoLonger takes back what leads published, and reports whether there was
// anything.
func (s *Store) leadsNoLonger() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.lead
	if t == nil {
		return false
	}
	s.lead = nil
	close(t.lost)
	if t.renewed.After(s.contact) {
		s.contact = t.renewed
	}
	s.leadChangedLocked()
	// Last, as the clock is not the store's: whoever waits knows by then.
	t.watch.Stop()
	return true
}

// leaderServices are the store's own work in a term: this replica's status
// report, the audit retention and the optional timed soak, the snapshots, and
// the removal of what nobody needs any longer.
func (s *Store) leaderServices(t *term) {
	s.ClearReports()
	ctx, cancel := context.WithCancel(s.ctx)
	s.wg.Go(func() {
		defer cancel()
		select {
		case <-t.lost:
		case <-s.ctx.Done():
		}
	})
	s.wg.Go(func() { s.Lead(ctx) })
	s.wg.Go(func() { s.snapshotLoop(ctx) })
	s.wg.Go(func() { s.sweepLoop(ctx) })
	signal(s.reportCh)
}

// AwaitLeadership blocks until this replica leads, every entry before its
// election applied and the Control Store version set.
func (s *Store) AwaitLeadership(ctx context.Context) (controlstore.Leadership, error) {
	for {
		if err := s.check(); err != nil && !errors.Is(err, controlstore.ErrLoading) {
			return controlstore.Leadership{}, err
		}
		s.mu.Lock()
		changed := s.leadChanged
		s.mu.Unlock()
		if t := s.leadership(); t != nil {
			return controlstore.NewLeadership(t.number, t.barrier, t.lost), nil
		}
		select {
		case <-ctx.Done():
			return controlstore.Leadership{}, ctx.Err()
		case <-s.ctx.Done():
			return controlstore.Leadership{}, controlstore.ErrClosed
		case <-changed:
		}
	}
}

// leaderRow returns the lease of the leader that this replica knows, itself
// included; false when none does as far as it knows.
func (s *Store) leaderRow() (leaseRow, bool) {
	if t := s.leadership(); t != nil {
		return leaseRow{Term: t.number, Holder: s.id, Address: s.cfg.Address, Process: s.process}, true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.seen.Holder == "" || s.seen.Process == s.process || s.rclk.Since(s.seenAt) >= s.seen.Left {
		return leaseRow{}, false
	}
	return s.seen, true
}

// followed reports whether another process than that of l leads, this one
// included, as far as this replica knows.
func (s *Store) followed(l leaseRow) bool {
	leader, known := s.leaderRow()
	return known && leader.Process != l.Process
}

// Leader returns the current leader's server ID and address.
func (s *Store) Leader() (controlstore.ServerID, string) {
	l, _ := s.leaderRow()
	return l.Holder, l.Address
}

// Freshness returns this replica's fencing state: fresh while it leads, and
// while the last renewal of the lease that it knows of is less than one lease
// ago. Unless a leader gives the lease up, another one can take it only after
// that.
func (s *Store) Freshness() (controlstore.Freshness, time.Duration) {
	if s.leadership() != nil {
		return controlstore.Fresh, 0
	}
	s.mu.Lock()
	contact := s.contact
	s.mu.Unlock()
	age := max(s.rclk.Since(contact), 0)
	return controlstore.FreshnessOf(false, age, s.cfg.Lease), age
}

// StaleAfter returns how long a replica is fresh without word from a leader,
// which is the lease.
func (s *Store) StaleAfter() time.Duration { return s.cfg.Lease }

// LeaderInfo is ruralz_control_leader_info: 1 while this replica leads.
func (s *Store) LeaderInfo() int64 {
	if s.leadership() != nil {
		return 1
	}
	return 0
}

// LeaderContactAgeSeconds is ruralz_control_leader_contact_age_seconds: zero
// while this replica leads, else how long ago a leader last renewed its lease.
func (s *Store) LeaderContactAgeSeconds() int64 {
	_, age := s.Freshness()
	return int64(age / time.Second)
}

// MayServe reports whether this replica may send assignment a to a Node now:
// an assignment the state machine accepted in the current epoch, whose content
// is local, under the fencing rule. A missing object starts a fetch.
func (s *Store) MayServe(a controlstore.Assignment, nodeHasActive bool) bool {
	if s.check() != nil {
		return false
	}
	var accepted, latest bool
	s.machine.View(func(v controlstore.View) { accepted, latest = v.Accepted(a), v.Latest(a) })
	if !accepted {
		return false
	}
	if !s.content.Has(a.Digest) {
		signal(s.fetchCh)
		return false
	}
	f, _ := s.Freshness()
	return controlstore.MayServeAssignment(f, latest, nodeHasActive)
}

// checkLeader returns nil while this replica leads, else RZ-CP-004 with the
// leader's address.
func (s *Store) checkLeader() error {
	if s.leadership() == nil {
		return s.notLeader()
	}
	return nil
}

// notLeader returns RZ-CP-004 with the leader's address, when another replica
// leads.
func (s *Store) notLeader() error {
	l, known := s.leaderRow()
	if !known || l.Holder == s.id {
		return controlstore.NotLeader("")
	}
	return controlstore.NotLeader(l.Address)
}

// handover asks the loop to give up the lease.
type handover struct {
	// to is the replica that alone may take it for a while.
	to   controlstore.ServerID
	done chan error
}

// How long a released lease waits for another replica (targets).
const (
	// reserved is how long only the named successor may take it; one that is
	// away costs no more than this.
	reserved = 2 * time.Second
	// leftToOthers is how long the replica that gave it up does not take it
	// back: after the named successor's time any other one has as long again.
	leftToOthers = 2 * reserved
)

// errNoOtherReplica fails a transfer in a deployment of one replica.
var errNoOtherReplica = errors.New("no other replica to transfer leadership to")

// errNobodyAnswers fails a transfer while the leader heard from no other
// replica.
var errNobodyAnswers = errors.New("no other replica reports to the leader")

// TransferLeadership gives up the lease for another replica when from leads;
// a no-op otherwise. It names one that reports to this leader, the one heard
// from last first, and tries the next one when that does not take the lease,
// for TransferWait on the store's clock; RZ-CP-004 when none took over by
// then, or there is no other.
func (s *Store) TransferLeadership(ctx context.Context, from controlstore.ServerID) error {
	if err := s.check(); err != nil {
		return err
	}
	leaderID, _ := s.Leader()
	if leaderID != from || from == "" {
		return nil
	}
	if from != s.id || s.leadership() == nil {
		return s.notLeader()
	}
	if !s.hasOthers() {
		return controlstore.Errorf(controlstore.ErrNoLeader, "%w", errNoOtherReplica)
	}
	return s.handOver(ctx, s.clk, controlstore.TransferWait)
}

// StepDown gives the lease to the replica heard from last when this one leads
// and another one reports to it. It waits for as long as it leaves the lease to
// the others, since each one that lives has seen by then that it is free. Where
// none reports, the replica leads on until Shutdown releases the lease.
func (s *Store) StepDown(ctx context.Context) error {
	if s.leadership() == nil || s.successor(nil) == "" {
		return nil
	}
	return s.handOver(ctx, s.rclk, leftToOthers)
}

// handOver gives the lease to another replica; RZ-CP-004 when none took it
// within wait by clk.
func (s *Store) handOver(ctx context.Context, clk clock.Clock, wait time.Duration) error {
	tctx, cancel := context.WithCancel(ctx)
	defer cancel()
	t := clk.AfterFunc(wait, cancel)
	defer t.Stop()
	if err := s.transfer(tctx); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return controlstore.Errorf(controlstore.ErrNoLeader, "no other replica took over within %s: %w", wait, err)
	}
	return nil
}

// hasOthers reports whether the deployment has another replica.
func (s *Store) hasOthers() bool {
	others := false
	s.machine.View(func(v controlstore.View) {
		for _, m := range v.Members() {
			others = others || m.ServerID != s.id
		}
	})
	return others
}

// transfer gives up the lease to one replica after another until one takes it
// or ctx ends.
func (s *Store) transfer(ctx context.Context) error {
	named := map[controlstore.ServerID]int{}
	err := errNobodyAnswers
	for {
		// The channels come first: a change after them is not missed.
		leadChanged, seenChanged := s.changes()
		if lead := s.leadership(); lead != nil {
			to := s.successor(named)
			if to != "" {
				named[to]++
				h := &handover{to: to, done: make(chan error, 1)}
				select {
				case s.handovers <- h:
				case <-lead.lost:
					continue
				case <-ctx.Done():
					return err
				}
				select {
				case herr := <-h.done:
					if herr != nil {
						err = herr
					}
				case <-s.stopped:
					// A panic ended the loop before it answered.
					return s.gone()
				}
			}
		} else if l, known := s.leaderRow(); known && l.Holder != s.id {
			return nil
		}
		if s.awaitChange(ctx, leadChanged, seenChanged) != nil {
			return err
		}
	}
}

// changes returns the channels that are closed once this replica leads or
// stops leading, and once it sees another process hold the lease, or none.
func (s *Store) changes() (lead, seen <-chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.leadChanged, s.seenChanged
}

// awaitChange waits for one of two changes, for a while at most, or until ctx
// ends.
func (s *Store) awaitChange(ctx context.Context, lead, seen <-chan struct{}) error {
	timer := s.rclk.NewTimer(reserved / 2)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-s.ctx.Done():
		return controlstore.ErrClosed
	case <-s.stopped:
		// Nobody looks at the database any more.
		return controlstore.ErrClosed
	case <-lead:
	case <-seen:
	case <-timer.C():
	}
	return nil
}

// successor returns the replica that the next attempt of a transfer names: of
// those whose status report reached this leader within controlstore.SilenceLimit,
// the one that the fewest attempts named, and among these the one heard from
// last; "" when there is none.
func (s *Store) successor(named map[controlstore.ServerID]int) controlstore.ServerID {
	var best controlstore.LiveReport
	now := s.clk.Now()
	for _, r := range s.LiveReports() {
		if r.ServerID == s.id || now.Sub(r.At) >= controlstore.SilenceLimit {
			continue
		}
		fewer := named[r.ServerID] < named[best.ServerID]
		same := named[r.ServerID] == named[best.ServerID]
		if best.ServerID == "" || fewer || same && r.At.After(best.At) {
			best = r
		}
	}
	return best.ServerID
}

// trouble notes that the database could not do what the replica asked, in the
// log when that is new.
func (s *Store) trouble(err error) {
	msg := err.Error()
	s.mu.Lock()
	news := s.waiting != msg
	s.waiting = msg
	s.mu.Unlock()
	if news && s.ctx.Err() == nil {
		s.log.Warn("the database does not serve the Control Store", slog.String(catalog.KeyError, msg))
	}
}

// fine notes that the database did what the replica asked.
func (s *Store) fine() {
	s.mu.Lock()
	was := s.waiting
	s.waiting = ""
	s.mu.Unlock()
	if was != "" && s.loaded() {
		s.log.Info("the database serves the Control Store again")
	}
}
