// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// Bounds on what one transaction appends, and on the proposals that wait for
// the loop (targets).
const (
	batchEntries    = 64
	batchBytes      = 4 << 20
	queuedProposals = 256
)

// proposal is a write on its way into the log.
type proposal struct {
	// term is the term it was proposed under; it commits under no other.
	term *term
	// parts are the entries it writes, all in one transaction.
	parts []part
	// advance says that one of them advances the Control Store version,
	// which has a transaction of its own.
	advance bool
	done    chan answer
}

// part is one entry of a proposal.
type part struct {
	kind entryKind
	data []byte
}

// answer is what became of a proposal: the result of its last entry, or why
// it did not commit.
type answer struct {
	res controlstore.Result
	err error
}

// answer tells the proposer, once.
func (p *proposal) answer(res controlstore.Result, err error) { p.done <- answer{res: res, err: err} }

// size returns the bytes of the proposal's entries.
func (p *proposal) size() int {
	n := 0
	for _, e := range p.parts {
		n += len(e.data)
	}
	return n
}

// Propose writes the proposal's content to the database, then commits its ops
// as one entry. Only client ops pass.
func (s *Store) Propose(ctx context.Context, p controlstore.Proposal) (controlstore.Result, error) {
	if err := s.check(); err != nil {
		return controlstore.Result{}, err
	}
	if err := p.CheckClientOps(); err != nil {
		return controlstore.Result{}, err
	}
	return s.propose(ctx, p)
}

// propose commits ops under this replica's leadership, writing their content
// first.
func (s *Store) propose(ctx context.Context, p controlstore.Proposal) (controlstore.Result, error) {
	if err := s.check(); err != nil {
		return controlstore.Result{}, err
	}
	t := s.leadership()
	if t == nil {
		return controlstore.Result{}, s.notLeader()
	}
	data, err := s.machine.Prepare(p, s.clk.Now())
	if err != nil {
		return controlstore.Result{}, err
	}
	if len(p.Content) > 0 {
		if err := s.putAll(ctx, p.Content); err != nil {
			if s.leadership() != t && ctx.Err() == nil {
				return controlstore.Result{}, s.notLeader()
			}
			return controlstore.Result{}, err
		}
	}
	return s.submit(ctx, &proposal{
		term: t, parts: []part{{kind: kindCommand, data: data}}, done: make(chan answer, 1),
		advance: slices.ContainsFunc(p.Ops, func(op controlstore.Op) bool { return op.OpType() == controlstore.OpAdvanceVersion }),
	})
}

// submit hands a proposal to the loop and waits for its answer.
func (s *Store) submit(ctx context.Context, p *proposal) (controlstore.Result, error) {
	select {
	case s.proposals <- p:
	case <-ctx.Done():
		return controlstore.Result{}, ctx.Err()
	case <-p.term.lost:
		return controlstore.Result{}, s.notLeader()
	case <-s.stopped:
		return controlstore.Result{}, s.gone()
	}
	select {
	case a := <-p.done:
		return a.res, a.err
	case <-ctx.Done():
		return controlstore.Result{}, ctx.Err()
	case <-s.stopped:
	}
	// The loop may have answered before it ended.
	select {
	case a := <-p.done:
		return a.res, a.err
	default:
		return controlstore.Result{}, s.gone()
	}
}

// gone is the error of a call that the loop can no longer serve.
func (s *Store) gone() error {
	if err := s.check(); err != nil && !errors.Is(err, controlstore.ErrLoading) {
		return err
	}
	return controlstore.ErrClosed
}

// gather returns p and the proposals that wait already, as far as one
// transaction takes them, and the first one that has to wait for the next. What
// was proposed under another term is refused.
func (s *Store) gather(t *term, p *proposal) (batch []*proposal, next *proposal) {
	entries, size := 0, 0
	for {
		switch {
		case p.term != t:
			p.answer(controlstore.Result{}, s.notLeader())
		case len(batch) > 0 && (p.advance || batch[0].advance || entries+len(p.parts) > batchEntries || size+p.size() > batchBytes):
			return batch, p
		default:
			batch = append(batch, p)
			entries += len(p.parts)
			size += p.size()
		}
		select {
		case p = <-s.proposals:
		default:
			return batch, nil
		}
	}
}

// commit appends the batch to the log, applies it and answers its proposers.
// An error says that t is over, and why.
func (s *Store) commit(t *term, batch []*proposal) error {
	entries, err := s.write(t, batch)
	if len(entries) == 0 {
		s.refuse(batch, err)
		return err
	}
	signal(s.office.announceCh)
	last := entries[len(entries)-1]
	if perr := s.keepPlace(last.at(), last.TermID); perr != nil {
		// The entries committed, but nobody may see them here: the replica
		// applies them again once it can keep its place.
		s.refuse(batch, controlstore.Errorf(controlstore.ErrNoLeader, "%w", perr))
		return perr
	}
	for i, p := range batch {
		var res controlstore.Result
		for range p.parts {
			var aerr error
			if res, aerr = s.apply(entries[0]); aerr != nil {
				s.refuse(batch[i:], aerr)
				return aerr
			}
			entries = entries[1:]
		}
		p.answer(controlstore.Outcome(res, nil))
	}
	if aerr := s.afterApply(); aerr != nil {
		return aerr
	}
	if s.snapshotDue() {
		signal(s.snapshotCh)
	}
	return err
}

// refuse answers every proposal of a batch that did not commit, or whose
// result is lost, with err.
func (s *Store) refuse(batch []*proposal, err error) {
	var h *controlstore.HaltError
	switch {
	case errors.As(err, &h):
		err = fmt.Errorf("%w: %w", controlstore.ErrHalted, h)
	case errors.Is(err, errDeposed):
		err = s.notLeader()
	}
	for _, p := range batch {
		p.answer(controlstore.Result{}, err)
	}
}

// stamped returns the entries of the batch as t writes them next, and the
// schema version that has to be in place with them, zero when they leave it
// as it is.
func (s *Store) stamped(t *term, batch []*proposal) (entries []entry, schema int) {
	at := s.applied.position
	for _, p := range batch {
		for _, e := range p.parts {
			next := at.next(t.stamp.number, t.stamp.id, e.kind, e.data)
			entries = append(entries, next)
			at = next.at()
		}
	}
	if batch[0].advance {
		schema = s.schemaAfter(entries)
	}
	return entries, schema
}

// schemaAfter returns the schema version that the Control Store version after
// entries needs. They are tried on a copy of the state: a version advance that
// the state machine rejects must not migrate the schema.
func (s *Store) schemaAfter(entries []entry) int {
	trial := controlstore.NewMachine(s.binary)
	trial.Restore(s.machine.Snapshot())
	for _, e := range entries {
		if res, err := trial.Apply(e.Index, e.Data); err != nil || res.Rejected != nil {
			return 0
		}
	}
	var version controlstore.Version
	trial.View(func(v controlstore.View) { version, _ = v.Version() })
	return schemaFor(s.cfg.migrations, version)
}

// write appends the batch under the lease and returns its entries once they
// committed. What the database could not do is tried again for as long as the
// replica leads. Without entries the error says why they did not commit; with
// them, an error says that t is over all the same.
func (s *Store) write(t *term, batch []*proposal) ([]entry, error) {
	for failures := 0; ; failures++ {
		entries, schema := s.stamped(t, batch)
		start := s.rclk.Now()
		ctx, cancel := s.within(t)
		held, err := s.db.append(ctx, s.leaseOf(t), entries, schema)
		cancel()
		switch {
		case err == nil && held:
			s.extend(t, start)
			s.fine()
			if s.cfg.ObserveCommit != nil {
				s.cfg.ObserveCommit(s.rclk.Since(start))
			}
			return entries, nil
		case err == nil:
			return nil, s.deposed()
		case isHalt(err):
			return nil, err
		}
		s.trouble(err)
		if errors.Is(err, errOutcomeUnknown) {
			committed, serr := s.settle(t, entries[len(entries)-1].at())
			switch {
			case committed:
				return entries, serr
			case serr != nil:
				return nil, serr
			}
			err = errBroke
		}
		if !s.pause(t, s.backoff(failures)) {
			return nil, controlstore.Errorf(controlstore.ErrNoLeader, "the entry did not commit: %w", err)
		}
	}
}

// errBroke is why a transaction whose outcome is settled did not commit.
var errBroke = errors.New("the connection to the database broke")

// isHalt reports whether err is a *controlstore.HaltError.
func isHalt(err error) bool {
	var h *controlstore.HaltError
	return errors.As(err, &h)
}

// settle finds out from the log whether the entries up to last committed,
// whose transaction broke while it was under way: appending them once more
// could write them twice. An error says that t is over.
func (s *Store) settle(t *term, last position) (committed bool, err error) {
	for failures := 0; ; failures++ {
		known, committed, err := s.settleOnce(t, last)
		if known || isHalt(err) {
			return committed, err
		}
		s.trouble(err)
		if !s.pause(t, s.backoff(failures)) {
			return false, controlstore.Errorf(controlstore.ErrNoLeader, "whether the entry committed is not known: %w", err)
		}
	}
}

// settleOnce is one attempt at it. It takes the lease again first, under a
// new term, so what is still under way in the old one can commit no more.
func (s *Store) settleOnce(t *term, last position) (known, committed bool, err error) {
	start := s.rclk.Now()
	ctx, cancel := s.within(t)
	defer cancel()
	next := stamp{id: newID()}
	var head position
	if next.number, head, err = s.db.settle(ctx, s.leaseOf(t), next.id); err != nil {
		return false, false, err
	}
	if next.number > 0 {
		t.stamp, s.highest = next, next.number
		s.extend(t, start)
		switch head {
		case last:
			return true, true, nil
		case s.applied.position:
			return true, false, nil
		default:
			return false, false, wentBack("the log of the database ends at entry %d, but this replica applied entry %d", head.Index, s.applied.Index)
		}
	}
	// Another replica took the lease, which had the same effect.
	tr, err := s.db.trace(ctx, last.Index)
	if err != nil {
		return false, false, err
	}
	committed = tr.Known && tr.Digest == last.Digest || !tr.Known && tr.TermID == t.stamp.id
	return true, committed, s.deposed()
}
