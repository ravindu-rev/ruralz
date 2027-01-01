// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package controlstore

import (
	"errors"
	"fmt"
	"time"
)

// CheckClientOps refuses a proposal that holds an op of the store's own:
// what every driver's Propose does first.
func (p Proposal) CheckClientOps() error {
	for _, op := range p.Ops {
		if op == nil || !ClientOp(op) {
			return fmt.Errorf("%w: op %T is the store's own", ErrInvalid, op)
		}
	}
	return nil
}

// opContent returns the content an op references, each with the kind it
// must have; a zero kind takes any.
func opContent(op Op) map[Digest]Kind {
	out := map[Digest]Kind{}
	switch o := op.(type) {
	case Put:
		for _, d := range o.Refs {
			out[d] = 0
		}
	case RecordRevision:
		for _, d := range o.Revision.Pinned {
			out[d] = KindPinned
		}
		out[o.Revision.Digest] = KindRevision
		if !o.Revision.Source.IsZero() {
			out[o.Revision.Source] = KindSource
		}
		if !o.Revision.Diff.IsZero() {
			out[o.Revision.Diff] = KindDiff
		}
	case SealAudit:
		out[o.Segment] = KindAuditSegment
	}
	return out
}

// Prepare checks p against the committed state and encodes its entry,
// proposed at the time at: what a driver does before it writes content and
// commits. A digest an op references is either in the proposal, so its
// content is written now, or already referenced, so it was written before.
// The entry is in the Control Store version, before which only an
// InitVersion alone may come.
func (m *Machine) Prepare(p Proposal, at time.Time) ([]byte, error) {
	if len(p.Ops) == 0 {
		return nil, fmt.Errorf("%w: a proposal needs at least one op", ErrInvalid)
	}
	kinds := map[Digest]Kind{}
	for _, o := range p.Content {
		if err := o.Validate(); err != nil {
			return nil, err
		}
		if d := o.Digest(); o.Kind != KindPinned || kinds[d] == 0 {
			kinds[d] = o.Kind
		}
	}
	var version Version
	var set bool
	var refErr error
	m.View(func(v View) {
		version, set = v.Version()
		for _, op := range p.Ops {
			for d, want := range opContent(op) {
				got, inProposal := kinds[d]
				switch {
				case inProposal && want != 0 && got != want && want != KindPinned:
					refErr = fmt.Errorf("%w: content %s is a %s object, not a %s", ErrInvalid, d, got, want)
				case !inProposal && !v.Referenced(d):
					refErr = fmt.Errorf("%w: content %s is neither in the proposal nor referenced", ErrInvalid, d)
				}
			}
		}
	})
	if refErr != nil {
		return nil, refErr
	}
	if !set {
		init, ok := p.Ops[0].(InitVersion)
		if !ok || len(p.Ops) != 1 {
			return nil, Errorf(ErrNoLeader, "the Control Store version is not set yet")
		}
		version = init.Version
	}
	return EncodeCommand(Command{Version: version, At: at.UTC(), Ops: p.Ops})
}

// Outcome returns what a proposer gets for its committed entry, which the
// Machine applied with res or halted at with err: ErrRejected wrapping the
// *Rejection of one it did not accept, ErrHalted wrapping the *HaltError.
func Outcome(res Result, err error) (Result, error) {
	var h *HaltError
	switch {
	case errors.As(err, &h):
		return Result{}, fmt.Errorf("%w: %w", ErrHalted, h)
	case err != nil:
		return Result{}, err
	case res.Rejected != nil:
		return res, fmt.Errorf("%w: %w", ErrRejected, res.Rejected)
	default:
		return res, nil
	}
}
