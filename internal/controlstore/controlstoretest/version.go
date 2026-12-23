// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package controlstoretest

import (
	"fmt"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// NewAt returns a leading store at Control Store version v, which the
// binary's own, StoreVersion, follows: a deployment whose replicas already
// run the next release and whose upgrade is not finalized.
func NewAt(clk clock.Clock, v controlstore.Version) *Store {
	s := &Store{m: controlstore.NewMachine(StoreVersion()), clk: clk, leading: true, content: map[controlstore.Digest]controlstore.Object{}}
	if _, err := s.apply([]controlstore.Op{controlstore.InitVersion{Version: v}}, v); err != nil {
		panic(fmt.Sprintf("controlstoretest: set the Control Store version: %v", err))
	}
	return s
}

// Advance commits the version-advance entry to StoreVersion, as finalizing
// the upgrade does.
func (s *Store) Advance() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var from controlstore.Version
	s.m.View(func(v controlstore.View) { from, _ = v.Version() })
	res, err := s.apply([]controlstore.Op{controlstore.AdvanceVersion{From: from, To: StoreVersion()}}, from)
	if err == nil && res.Rejected != nil {
		err = fmt.Errorf("%w: %w", controlstore.ErrRejected, res.Rejected)
	}
	return err
}
