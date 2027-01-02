// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package controlstoretest has what the tests of the Control Store share.
// New is an in-memory one for the components that write and read through
// controlstore.Store: one replica, leading unless a test says otherwise, that
// applies every proposal on the real Machine, so its rules, preconditions and
// rejections are the Control Store's own. RunConformance and
// RunClusterConformance hold a driver to the contract, which the tests of
// both do, and RunMove moves a deployment from one to the other.
package controlstoretest

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// StoreVersion returns the Control Store version of a store of New. It is past
// every release, as the version of a deployment is past the older ones once its
// upgrade is finalized, so a build renders at the schema levels of the newest
// release (docs/architecture/02-configuration-model.md "Version skew") and no
// release changes it. A test about the levels of one release takes NewAt.
func StoreVersion() controlstore.Version { return controlstore.Version{Major: 99, Minor: 9} }

// Store is the in-memory store.
type Store struct {
	mu      sync.Mutex
	m       *controlstore.Machine
	clk     clock.Clock
	index   uint64
	leading bool
	content map[controlstore.Digest]controlstore.Object
	// Proposals counts the proposals that committed.
	Proposals int
}

// New returns a leading store whose Control Store version is set, its
// entries timed by clk. Its Machine has opts.
func New(clk clock.Clock, opts ...controlstore.MachineOption) *Store {
	v := StoreVersion()
	s := &Store{m: controlstore.NewMachine(v, opts...), clk: clk, leading: true, content: map[controlstore.Digest]controlstore.Object{}}
	if _, err := s.apply([]controlstore.Op{controlstore.InitVersion{Version: v}}, v); err != nil {
		panic(fmt.Sprintf("controlstoretest: set the Control Store version: %v", err))
	}
	return s
}

// SetLeading makes the store lead or follow: a follower refuses
// proposals with RZ-CP-004, as a replica that does not lead.
func (s *Store) SetLeading(leading bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.leading = leading
}

// Propose commits the proposal's ops as one entry, its content stored
// first, and returns the Machine's result; a rejected entry returns
// controlstore.ErrRejected wrapping its rejection.
func (s *Store) Propose(_ context.Context, p controlstore.Proposal) (controlstore.Result, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.leading {
		return controlstore.Result{}, controlstore.Errorf(controlstore.ErrNoLeader, "this replica does not lead")
	}
	if len(p.Ops) == 0 {
		return controlstore.Result{}, fmt.Errorf("%w: a proposal needs at least one op", controlstore.ErrInvalid)
	}
	for _, op := range p.Ops {
		if op == nil || !controlstore.ClientOp(op) {
			return controlstore.Result{}, fmt.Errorf("%w: op %T is the store's own", controlstore.ErrInvalid, op)
		}
	}
	for _, o := range p.Content {
		if err := o.Validate(); err != nil {
			return controlstore.Result{}, err
		}
		s.content[o.Digest()] = o
	}
	res, err := s.commit(p.Ops)
	if err == nil {
		s.Proposals++
	}
	return res, err
}

// CommitOwn commits one entry of ops that no caller can propose, as the leader of
// a driver does for what it removes or finalizes.
func (s *Store) CommitOwn(ops ...controlstore.Op) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.commit(ops)
	return err
}

// commit commits ops as the next entry, in the version of the store; s.mu is
// held.
func (s *Store) commit(ops []controlstore.Op) (controlstore.Result, error) {
	var version controlstore.Version
	s.m.View(func(v controlstore.View) { version, _ = v.Version() })
	res, err := s.apply(ops, version)
	if err != nil {
		return controlstore.Result{}, err
	}
	if res.Rejected != nil {
		return res, fmt.Errorf("%w: %w", controlstore.ErrRejected, res.Rejected)
	}
	return res, nil
}

// apply applies ops as the next entry; s.mu is held or s is new.
func (s *Store) apply(ops []controlstore.Op, version controlstore.Version) (controlstore.Result, error) {
	data, err := controlstore.EncodeCommand(controlstore.Command{Version: version, At: s.clk.Now().UTC(), Ops: ops})
	if err != nil {
		return controlstore.Result{}, err
	}
	s.index++
	res, err := s.m.Apply(s.index, data)
	if err != nil {
		var halt *controlstore.HaltError
		if errors.As(err, &halt) {
			return controlstore.Result{}, fmt.Errorf("%w: %w", controlstore.ErrHalted, err)
		}
		return controlstore.Result{}, err
	}
	return res, nil
}

// SetMembers commits a Raft configuration of members, as the driver
// mirrors one.
func (s *Store) SetMembers(members []controlstore.Member) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.index++
	s.m.SetConfiguration(s.index, members)
}

// View runs fn on the committed state.
func (s *Store) View(fn func(controlstore.View)) error {
	s.m.View(fn)
	return nil
}

// Changed returns a channel closed once the next index applies.
func (s *Store) Changed() <-chan struct{} { return s.m.Changed() }

// PutContent stores objects.
func (s *Store) PutContent(_ context.Context, objs ...controlstore.Object) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, o := range objs {
		if err := o.Validate(); err != nil {
			return err
		}
		s.content[o.Digest()] = o
	}
	return nil
}

// Content returns a stored object.
func (s *Store) Content(_ context.Context, d controlstore.Digest) (controlstore.Object, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, ok := s.content[d]
	if !ok {
		return controlstore.Object{}, fmt.Errorf("%w: content %s", controlstore.ErrNotFound, d)
	}
	return o, nil
}

// HasContent reports whether an object is stored.
func (s *Store) HasContent(d controlstore.Digest) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.content[d]
	return ok
}
