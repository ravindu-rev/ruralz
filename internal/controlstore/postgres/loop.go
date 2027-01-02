// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// Waits after the database could not do what the replica asked (targets): the
// first, doubled at each failure in a row up to the longest. Half of each is
// random, so the replicas do not all come back at once.
const (
	retryMin = 100 * time.Millisecond
	retryMax = 5 * time.Second
)

// backoff returns the wait after the failures in a row before this one.
func (s *Store) backoff(failures int) time.Duration { return backoffBy(failures, s.cfg.jitter) }

// backoffBy is backoff with jitter for its random part.
func backoffBy(failures int, jitter func(time.Duration) time.Duration) time.Duration {
	d := min(retryMin<<min(failures, 10), retryMax)
	return d/2 + jitter(d/2)
}

// alive reports whether the loop goes on.
func (s *Store) alive() bool { return s.ctx.Err() == nil && s.haltErr() == nil }

// run is the loop that owns the log on this replica: it loads the Control
// Store, follows the leader, and leads. It alone applies entries, takes and
// renews the lease, and appends. However it ends, whoever waits for it hears of
// that.
func (s *Store) run() {
	defer close(s.stopped)
	defer s.take(false)
	if !s.load() {
		return
	}
	for s.alive() {
		if t := s.follow(); t != nil {
			s.leadTerm(t)
		}
	}
}

// load loads the Control Store: it waits for the database as long as that
// takes, and returns false when the replica stops before, or halts.
func (s *Store) load() bool {
	// Only a replica that never saw a deployment may begin one.
	newStore := ""
	if !s.hasMark {
		newStore = newID()
	}
	for failures := 0; ; failures++ {
		err := s.loadOnce(newStore)
		if err == nil {
			break
		}
		if s.haltOf(err) || s.ctx.Err() != nil {
			return false
		}
		s.trouble(err)
		if s.rclk.Sleep(s.ctx, s.backoff(failures)) != nil {
			return false
		}
	}
	// What this replica lacks by now it never reads again, and nobody can
	// have stored anything here yet.
	s.content.Sweep()
	s.fine()
	close(s.read)
	s.enter()
	signal(s.fetchCh)
	signal(s.reportCh)
	return true
}

// loadOnce is one attempt at it.
func (s *Store) loadOnce(newStore string) error {
	ctx, cancel := s.bounded(s.ctx, setUpTimeout)
	store, err := s.db.setUp(ctx, newStore)
	cancel()
	switch {
	case errors.Is(err, errNoDeployment) && newStore == "":
		return wentBack("the database holds no Control Store, but this replica applied entry %d of deployment %s", s.mark.Index, s.mark.Store)
	case err != nil:
		return err
	case s.hasMark && store != s.mark.Store:
		return wentBack("the database holds deployment %s, but this replica belongs to deployment %s", store, s.mark.Store)
	}
	if s.hasMark {
		if err := s.checkHistory(s.mark.at(), s.mark.TermID); err != nil {
			return err
		}
	}
	if s.store = store; s.applied.Index == 0 {
		s.stateMu.Lock()
		s.applied = applied{position: position{Digest: chainStart(store)}}
		s.stateMu.Unlock()
	}
	if _, err := s.catchUp(); err != nil {
		return err
	}
	if err := s.machine.CheckRun(s.newest.Load()); err != nil {
		return err
	}
	return s.inspect()
}

// inspect has Config.Check look at the committed state.
func (s *Store) inspect() error {
	if s.cfg.Check == nil {
		return nil
	}
	var h *controlstore.HaltError
	s.machine.View(func(v controlstore.View) { h = s.cfg.Check(v) })
	if h != nil {
		return h
	}
	return nil
}

// wentBack returns the halt of a replica whose database does not hold what
// the replica applied.
func wentBack(format string, args ...any) error {
	return &controlstore.HaltError{
		Reason: controlstore.HaltDatabase,
		Err: fmt.Errorf("%w; the database went back in time, or is another one: bring back the one that holds it, "+
			"or restore a backup into an empty database with ruralz control restore", fmt.Errorf(format, args...)),
	}
}

// checkHistory halts unless the database holds the log up to the position at,
// which this replica applied, and whose entry the term termID wrote. Where the
// entry is gone from the log, the ID of the term tells two histories apart.
func (s *Store) checkHistory(at position, termID string) error {
	ctx, cancel := s.bounded(s.ctx, callTimeout)
	defer cancel()
	tr, err := s.db.trace(ctx, at.Index)
	switch {
	case err != nil:
		return err
	case tr.Head.Index < at.Index:
		return wentBack("the log of the database ends at entry %d, but this replica applied entry %d", tr.Head.Index, at.Index)
	case tr.Known && tr.Digest != at.Digest, !tr.Known && tr.TermID != "" && termID != "" && tr.TermID != termID:
		return wentBack("the database holds another entry %d than the one this replica applied", at.Index)
	}
	return nil
}

// look is one look at the database: what it held, and when it was asked.
type look struct {
	observation
	at time.Time
	// outlived says that the lease, or what it is kept for a successor, stood
	// for its whole time without a renewal, by the clock of this replica.
	outlived bool
}

// catchUp applies what the log holds beyond what this replica applied, and
// returns the look at which it had applied all of it. The data directory then
// says so, and which deployment and term the replica saw, also where no entry
// was new.
func (s *Store) catchUp() (look, error) {
	l, err := s.applyNew()
	if err == nil {
		err = s.keepPlace(s.applied.position, s.applied.termID)
	}
	return l, err
}

// applyNew is catchUp without the note of a deployment or a term that is new.
func (s *Store) applyNew() (look, error) {
	for {
		l := look{at: s.rclk.Now()}
		ctx, cancel := s.bounded(s.ctx, callTimeout)
		var err error
		l.observation, err = s.db.observe(ctx, s.applied.Index)
		cancel()
		if errors.Is(err, errNoDeployment) {
			return look{}, wentBack("the database holds no Control Store any more, but this replica applied entry %d", s.applied.Index)
		}
		if err != nil {
			return look{}, err
		}
		if err := s.checkHead(l.observation); err != nil {
			return look{}, err
		}
		s.saw(&l)
		if s.applied.position == l.Head {
			return l, nil
		}
		// A replica that starts loads the newest snapshot first; one that runs
		// only needs it when the entries it lacks are gone from the log.
		follows := len(l.Entries) > 0 && l.Entries[0].Index == s.applied.Index+1
		if follows && (s.applied.Index > 0 || l.Snapshot == 0) {
			err = s.applyAll(l.Entries)
		} else {
			err = s.loadSnapshot()
		}
		if err != nil {
			return look{}, err
		}
		if s.applied.position == l.Head {
			return l, nil
		}
	}
}

// checkHead halts when the database o cannot hold what this replica applied.
func (s *Store) checkHead(o observation) error {
	at := s.applied.position
	switch {
	case o.StoreID != s.store:
		return wentBack("the database holds deployment %s, but this replica belongs to deployment %s", o.StoreID, s.store)
	case o.Head.Index < at.Index:
		return wentBack("the log of the database ends at entry %d, but this replica applied entry %d", o.Head.Index, at.Index)
	case o.Head.Index == at.Index && o.Head.Digest != at.Digest:
		return wentBack("the database holds another entry %d than the one this replica applied", at.Index)
	}
	return nil
}

// saw notes what the loop read, and bounds what the database says of the lease
// by this replica's own clock. The database's may be set back, and a lease would
// then outlast its holder by as much: a replica that sees no renewal for the
// whole time of the lease takes it to be over all the same, as its holder
// stopped leading by its own clock before that.
func (s *Store) saw(l *look) {
	s.highest = max(s.highest, l.Lease.Term)
	s.noteSnapshot(l.Snapshot)
	row := &l.Lease
	renewed := row.Renewals != s.renewals
	if renewed {
		s.renewals, s.renewalSeen = row.Renewals, s.rclk.Now()
	}
	rest := row.For - s.rclk.Since(s.renewalSeen)
	l.outlived = rest <= 0
	row.Left = min(row.Left, rest)
	if row.SuccessorLeft = min(row.SuccessorLeft, rest); row.SuccessorLeft <= 0 {
		row.Successor, row.SuccessorLeft = "", 0
	}
	s.mu.Lock()
	changed := row.Process != s.seen.Process || row.Term != s.seen.Term
	s.seen, s.seenAt = *row, l.at
	// The look that shows a renewal first knows its age best.
	if at := l.at.Add(-max(row.Age, 0)); renewed && at.After(s.contact) {
		s.contact = at
	}
	if changed {
		close(s.seenChanged)
		s.seenChanged = make(chan struct{})
	}
	s.mu.Unlock()
	if changed {
		signal(s.reportCh)
	}
}

// endLook wakes who waits for a look at the database, whatever came of it.
func (s *Store) endLook() {
	s.mu.Lock()
	defer s.mu.Unlock()
	close(s.looked)
	s.looked = make(chan struct{})
}

// refresh has a follower look at the database now, and returns once it did,
// or could not for callTimeout.
func (s *Store) refresh(ctx context.Context) {
	s.mu.Lock()
	looked := s.looked
	s.mu.Unlock()
	signal(s.wakeCh)
	ctx, cancel := s.bounded(ctx, callTimeout)
	defer cancel()
	select {
	case <-looked:
	case <-ctx.Done():
	case <-s.stopped:
	}
}

// applyAll applies entries that follow what this replica applied.
func (s *Store) applyAll(entries []entry) error {
	at := s.applied.position
	for _, e := range entries {
		if e.Index != at.Index+1 || chained(at.Digest, e) != e.Digest {
			return wentBack("entry %d of the database does not follow what this replica applied", e.Index)
		}
		at = e.at()
	}
	last := entries[len(entries)-1]
	if err := s.keepPlace(last.at(), last.TermID); err != nil {
		return err
	}
	for _, e := range entries {
		if _, err := s.apply(e); err != nil {
			return err
		}
	}
	return s.afterApply()
}

// keepPlace writes to the data directory that this replica applied the log up
// to at, whose entry the term with the ID termID wrote. It comes before
// anybody sees what was applied, and never goes back.
func (s *Store) keepPlace(at position, termID string) error {
	m := marker{Store: s.store, Index: at.Index, Digest: at.Digest, TermID: termID, Highest: s.highest, Process: s.processID}
	if s.hasMark {
		switch {
		case at.Index < s.mark.Index:
			return nil
		case at.Index == s.mark.Index && at.Digest != s.mark.Digest:
			return wentBack("the database holds another entry %d than the one this replica applied", at.Index)
		}
		m.Format = s.mark.Format
		if m == s.mark {
			return nil
		}
	}
	if err := writeMarker(s.cfg.DataDir, m); err != nil {
		return fmt.Errorf("this replica cannot keep its place in the log: %w", err)
	}
	m.Format = markerFormat
	s.mark, s.hasMark = m, true
	return nil
}

// apply applies one entry, whose place is kept already.
func (s *Store) apply(e entry) (controlstore.Result, error) {
	res, err := s.advance(e)
	if err != nil {
		return controlstore.Result{}, err
	}
	s.logged.Add(int64(len(e.Data)))
	s.content.Release(res.Released)
	return res, nil
}

// advance applies one entry to the state machine and notes how far it got.
func (s *Store) advance(e entry) (controlstore.Result, error) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	res, err := s.applyLocked(e)
	if err == nil {
		s.applied = applied{position: e.at(), term: e.Term, termID: e.TermID}
	}
	return res, err
}

// applyLocked applies one entry to the state machine; s.stateMu is held.
func (s *Store) applyLocked(e entry) (controlstore.Result, error) {
	switch e.Kind {
	case kindCommand:
		return s.machine.Apply(e.Index, e.Data)
	case kindMembers:
		ms, err := decodeMembers(e.Data)
		if err != nil {
			return controlstore.Result{}, &controlstore.HaltError{Reason: controlstore.HaltEntry, Err: fmt.Errorf("entry %d: %w", e.Index, err)}
		}
		s.machine.SetConfiguration(e.Index, ms)
		return controlstore.Result{Index: e.Index}, nil
	default:
		return controlstore.Result{}, &controlstore.HaltError{
			Reason: controlstore.HaltEntry, Err: fmt.Errorf("entry %d is of kind %d, which this binary does not know", e.Index, e.Kind),
		}
	}
}

// afterApply does what new state asks for: a replica that it removed stops,
// one that it makes a member is ready, and the content it references is
// fetched.
func (s *Store) afterApply() error {
	if err := s.removed(); err != nil {
		return err
	}
	s.enter()
	signal(s.fetchCh)
	return nil
}

// loadSnapshot replaces what this replica applied with the newest snapshot.
func (s *Store) loadSnapshot() error {
	var snap *controlstore.Snapshot
	var row snapshotRow
	found, err := s.db.snapshot(s.ctx, func(r snapshotRow, body io.Reader) error {
		var err error
		row = r
		snap, err = controlstore.ReadSnapshot(body, s.binary)
		return err
	})
	switch {
	case err != nil:
		return err
	case !found || row.At.Index <= s.applied.Index:
		return wentBack("the log of the database does not reach back to entry %d, and no snapshot holds it", s.applied.Index+1)
	case snap.Index() != row.At.Index:
		return wentBack("the snapshot of the database at entry %d holds the state at entry %d", row.At.Index, snap.Index())
	}
	if err := s.keepPlace(row.At, row.TermID); err != nil {
		return err
	}
	s.restoreTo(snap, row)
	s.noteSnapshot(row.At.Index)
	return s.afterApply()
}

// restoreTo has the state machine hold snap, the snapshot of row.
func (s *Store) restoreTo(snap *controlstore.Snapshot, row snapshotRow) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	s.machine.Restore(snap)
	s.applied = applied{position: row.At, term: row.Term, termID: row.TermID}
}

// follow applies what the leader appends until this replica leads, and
// returns its term, or nil once it stops. It looks at the database every
// pollInterval, at each notification, and when the lease can be taken.
func (s *Store) follow() *term {
	for failures := 0; s.alive(); {
		l, err := s.catchUp()
		var t *term
		if err == nil {
			t, err = s.tryLead(l)
		}
		s.endLook()
		switch {
		case t != nil:
			s.fine()
			return t
		case err == nil:
			s.fine()
			failures = 0
			s.idle(s.nextLook(l), true)
		case s.haltOf(err):
			return nil
		default:
			s.trouble(err)
			s.idle(s.backoff(failures), false)
			failures++
		}
	}
	return nil
}

// nextLook returns how long after the look l this replica looks again: when
// the lease can be had, and after pollInterval at most.
func (s *Store) nextLook(l look) time.Duration {
	d := pollInterval
	if l.Lease.Left > 0 {
		d = min(d, l.Lease.Left)
	}
	if l.Lease.SuccessorLeft > 0 && l.Lease.Successor != s.id {
		d = min(d, l.Lease.SuccessorLeft)
	}
	if left := s.passedOn.Sub(s.rclk.Now()); left > 0 {
		d = min(d, left)
	}
	return d
}

// idle waits for d, or for a notification when wakeable, and meanwhile
// answers what only a leader does.
func (s *Store) idle(d time.Duration, wakeable bool) {
	timer := s.rclk.NewTimer(d)
	defer timer.Stop()
	wake := s.wakeCh
	if !wakeable {
		wake = nil
	}
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-timer.C():
			return
		case <-wake:
			return
		case p := <-s.proposals:
			p.answer(controlstore.Result{}, s.notLeader())
		case h := <-s.handovers:
			h.done <- nil
		}
	}
}

// tryLead takes the lease when it can be had, and returns the term that
// began, which publish has to follow, or nil.
func (s *Store) tryLead(l look) (t *term, err error) {
	own := l.Lease.Process == s.process
	held := l.Lease.Holder != "" && l.Lease.Left > 0 && (!s.locked || l.Lease.Holder != s.id)
	others := l.Lease.Successor != s.id && (l.Lease.SuccessorLeft > 0 || s.rclk.Now().Before(s.passedOn))
	if !own && (held || others) || s.ctx.Err() != nil {
		return nil, nil
	}
	if err := s.mayLead(); err != nil {
		return nil, err
	}
	s.take(true)
	defer func() {
		if t == nil {
			s.take(false)
		}
	}()
	t = &term{stamp: stamp{id: newID()}, lost: make(chan struct{}), renewed: s.rclk.Now()}
	t.until = t.renewed.Add(s.heldFor())
	c := claim{
		ID: s.id, Address: s.cfg.Address, Process: s.process, Key: s.keys[0].ID(), TermID: t.stamp.id, Applied: s.applied.position,
		Above: s.highest, Own: s.locked, For: s.cfg.Lease,
	}
	if l.outlived {
		c.Outlived = l.Lease.Renewals
	}
	ctx, cancel := s.bounded(s.releasing, callTimeout)
	number, err := s.db.take(ctx, c)
	cancel()
	if err != nil || number == 0 {
		// Whether a broken transaction took the lease shows at the next look:
		// its own process may take it again then.
		return nil, err
	}
	t.number, t.stamp.number, s.highest = number, number, number
	signal(s.office.announceCh)
	if err = s.keepPlace(s.applied.position, s.applied.termID); err == nil {
		err = s.begin(t)
	}
	if errors.Is(err, errDeposed) {
		signal(s.wakeCh)
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return t, nil
}

// mayLead returns why this replica must not lead, which halts it: it was
// removed from the deployment, whose list of members a leader enters by itself,
// the leader would refuse its status reports, or Config.Check refuses the
// state.
func (s *Store) mayLead() error {
	if err := s.removed(); err != nil {
		return err
	}
	if refusal := s.Refusal(s.cfg.BinaryVersion); refusal != "" {
		return &controlstore.HaltError{Reason: controlstore.HaltReport, Err: errors.New(refusal)}
	}
	return s.inspect()
}

// begin writes what the log needs before the leader services of t start: that
// this replica is a member, which another leader may not have noted yet, and
// the Control Store version of a new store.
func (s *Store) begin(t *term) error {
	parts, err := s.joining(member(s.id, s.cfg.Address))
	if err != nil {
		return err
	}
	var version bool
	s.machine.View(func(v controlstore.View) { _, version = v.Version() })
	if !version {
		p := controlstore.Proposal{Ops: []controlstore.Op{controlstore.InitVersion{Version: s.binary}}}
		data, err := s.machine.Prepare(p, s.clk.Now())
		if err != nil {
			return err
		}
		parts = append(parts, part{kind: kindCommand, data: data})
	}
	if len(parts) == 0 {
		return nil
	}
	return s.commit(t, []*proposal{{term: t, parts: parts, done: make(chan answer, 1)}})
}

// leadTerm leads for the term t, until it ends, or a panic ends it.
func (s *Store) leadTerm(t *term) {
	var err error
	defer func() {
		s.endTerm()
		s.haltOf(err)
		if !errors.Is(err, errDeposed) {
			// What the replica still holds keeps the others waiting.
			_ = s.giveUp(t, "")
		}
	}()
	if s.publish(t) {
		err = s.serveTerm(t)
	}
}

// serveTerm renews the lease and appends what is proposed until t ends. It
// returns why: errDeposed when the lease is not this replica's any more, a
// *controlstore.HaltError when the replica has to stop, and nil when it is
// asked to stop or its time is over.
func (s *Store) serveTerm(t *term) error {
	renewal := s.rclk.NewTimerAt(t.renewed.Add(s.renewAfter()))
	defer renewal.Stop()
	// next is a proposal that the last transaction had no room for.
	var next *proposal
	defer func() {
		if next != nil {
			next.answer(controlstore.Result{}, s.notLeader())
		}
	}()
	ready := make(chan struct{})
	close(ready)
	failures := 0
	for {
		in, again := s.proposals, ready
		if next == nil {
			again = nil
		} else {
			in = nil
		}
		select {
		case <-s.ctx.Done():
			return nil
		case <-t.lost:
			return nil
		case h := <-s.handovers:
			s.endTerm()
			s.passedOn = s.rclk.Now().Add(leftToOthers)
			err := s.giveUp(t, h.to)
			h.done <- err
			if err == nil {
				err = errDeposed
			}
			return err
		case <-renewal.C():
			switch err := s.renew(t); {
			case errors.Is(err, errDeposed):
				return err
			case err != nil:
				s.trouble(err)
				renewal.Reset(s.backoff(failures))
				failures++
				continue
			}
		case p := <-in:
			var err error
			if next, err = s.commitNext(t, p); err != nil {
				return err
			}
		case <-again:
			// It is not in next while it commits, so that a panic after its
			// answer does not have it answered twice.
			p := next
			next = nil
			var err error
			if next, err = s.commitNext(t, p); err != nil {
				return err
			}
		}
		failures = 0
		renewal.ResetAt(t.renewed.Add(s.renewAfter()))
	}
}

// commitNext commits p and what was proposed after it, as far as one
// transaction takes them, and returns the first proposal it had no room for.
func (s *Store) commitNext(t *term, p *proposal) (*proposal, error) {
	batch, next := s.gather(t, p)
	if len(batch) == 0 {
		return next, nil
	}
	return next, s.commit(t, batch)
}

// within bounds one transaction of a leader by callTimeout and by the time it
// leads. A replica that stops finishes the one under way.
func (s *Store) within(t *term) (context.Context, context.CancelFunc) {
	return s.bounded(s.releasing, max(min(callTimeout, t.until.Sub(s.rclk.Now())), 0))
}

// pause waits for d, and reports false when t is over by then or the replica
// stops.
func (s *Store) pause(t *term, d time.Duration) bool {
	return s.rclk.Now().Add(d).Before(t.until) && s.rclk.Sleep(s.ctx, d) == nil
}

// leaseOf returns what a transaction of t proves.
func (s *Store) leaseOf(t *term) lease {
	return lease{Process: s.process, Term: t.stamp.number, Head: s.applied.position, For: s.cfg.Lease}
}

// renew extends the lease; errDeposed when it is not this replica's any more.
// Any other error leaves it as it was.
func (s *Store) renew(t *term) error {
	start := s.rclk.Now()
	ctx, cancel := s.within(t)
	defer cancel()
	held, err := s.db.renew(ctx, s.leaseOf(t))
	if err != nil {
		return err
	}
	if !held {
		return s.deposed()
	}
	s.extend(t, start)
	s.fine()
	return nil
}

// errDeposed ends a term whose lease is not the replica's any more.
var errDeposed = errors.New("the lease is not this replica's any more")

// deposed ends the term of a replica that the database does not take for the
// leader any more.
func (s *Store) deposed() error {
	s.log.Warn("the lease is not this replica's any more, so it stops leading")
	s.endTerm()
	return errDeposed
}

// giveUp releases the lease, for a while only to the replica to when it names
// one. What is not released expires.
func (s *Store) giveUp(t *term, to controlstore.ServerID) error {
	ctx, cancel := s.bounded(s.releasing, callTimeout)
	defer cancel()
	if err := s.db.release(ctx, s.leaseOf(t), to, reserved); err != nil {
		return err
	}
	// The office may have stopped with the replica, so the loop wakes the
	// others itself. What they do not hear they see at their next poll.
	_ = s.db.notify(ctx)
	return nil
}

// setUpTimeout bounds setting the database up, for which a replica waits
// while another one does it (target).
const setUpTimeout = 30 * time.Second
