// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package raft

import (
	"errors"
	"sync/atomic"
	"testing"

	hraft "github.com/hashicorp/raft"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// The container-free Control Store suites run three replicas in one
// process over loopback mutual TLS, each with its own data directory
// (docs/engineering/03-testing-and-quality-strategy.md "Integration
// tests"). Raft runs on the real clock, so every wait is a condition poll
// under waitBound.

// TestContentWithoutAQuorum: content that reaches no quorum of voters is
// refused with RZ-CP-013, so no entry ever references it.
func TestContentWithoutAQuorum(t *testing.T) {
	c, rs := three(t)
	l := c.leader()
	for _, r := range others(rs, l) {
		r.stop()
	}
	err := l.store.PutContent(boundedCtx(t), controlstore.Object{Kind: controlstore.KindPlan, Format: "plan.v1", Data: []byte("p")})
	if !errors.Is(err, controlstore.ErrContentQuorum) || controlstore.CodeOf(err) != "RZ-CP-013" {
		t.Errorf("PutContent without a quorum = %v, want RZ-CP-013", err)
	}
}

// TestRemoveVoterKeepsAMajority: RZ-CP-019 for a removal that would leave no
// majority of the new voter set in contact; the voter that is lost goes.
func TestRemoveVoterKeepsAMajority(t *testing.T) {
	c, rs := three(t)
	l := c.leader()
	fs := others(rs, l)
	ctx := boundedCtx(t)
	fs[1].stop()
	waitFor(t, "the leader to lose contact with the stopped voter", func() bool { return !l.store.inContact(fs[1].id) })
	if err := l.store.RemoveVoter(ctx, fs[0].id, nil); !errors.Is(err, controlstore.ErrRemoveRefused) {
		t.Errorf("removing the voter in contact while another is down = %v, want RZ-CP-019", err)
	}
	if err := l.store.RemoveVoter(ctx, fs[1].id, nil); err != nil {
		t.Errorf("removing the lost voter: %v", err)
	}
}

// TestLeadershipTransfer: a transfer from the leader moves leadership to
// a caught-up voter, repeating an attempt raft gave up; one naming a
// follower is a no-op; with no other voter, or none taking over within
// TransferWait, it is RZ-CP-004.
func TestLeadershipTransfer(t *testing.T) {
	c := newGroup(t)
	solo := c.bootstrap()
	c.leader()
	if err := solo.store.TransferLeadership(boundedCtx(t), "r1"); !errors.Is(err, controlstore.ErrNoLeader) {
		t.Errorf("a transfer with no other voter = %v, want RZ-CP-004", err)
	}
	c.join("r2")
	c.join("r3")
	l := c.leader()
	if err := l.store.TransferLeadership(boundedCtx(t), "not-the-leader"); err != nil {
		t.Errorf("a transfer from a follower = %v, want a no-op", err)
	}

	// No attempt succeeds: the transfer gives up once TransferWait passes
	// on the store's clock, and the replica still leads.
	never := func() error { return errors.New("injected: the voter is behind") }
	l.store.beforeTransfer.Store(&never)
	done := make(chan error, 1)
	go func() { done <- l.store.TransferLeadership(boundedCtx(t), l.id) }()
	var err error
	waitFor(t, "the transfer to give up", func() bool {
		c.fake.Advance(controlstore.TransferWait)
		select {
		case err = <-done:
			return true
		default:
			return false
		}
	})
	if !errors.Is(err, controlstore.ErrNoLeader) {
		t.Errorf("a transfer no voter took over = %v, want RZ-CP-004", err)
	}
	if c.leader() != l {
		t.Fatal("leadership moved although every attempt failed")
	}

	// The first attempt fails, as raft's does when the voter needs longer
	// than one election timeout to catch up; the next one hands over.
	var attempts atomic.Int32
	once := func() error {
		if attempts.Add(1) == 1 {
			return errors.New("injected: leadership transfer timeout")
		}
		return nil
	}
	l.store.beforeTransfer.Store(&once)
	if err := l.store.TransferLeadership(boundedCtx(t), l.id); err != nil {
		t.Fatalf("TransferLeadership after a failed attempt: %v", err)
	}
	if n := attempts.Load(); n < 2 {
		t.Errorf("attempts = %d, want the failed one repeated", n)
	}
	waitFor(t, "leadership to move", func() bool { return c.leader() != l })
}

// raftVoters returns the voters of a replica's raft configuration.
func raftVoters(t *testing.T, r *replica) int {
	t.Helper()
	f := r.store.r.GetConfiguration()
	if err := f.Error(); err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, s := range f.Configuration().Servers {
		if s.Suffrage == hraft.Voter {
			n++
		}
	}
	return n
}

// TestRestartKeepsMembership is the regression test of replicas that
// came back with an empty raft configuration ("no known peers") after a
// restart: raft's own committed-entry replay skipped the configuration
// entries it replayed when no snapshot held them. Every replica of a
// stopped cluster restarts knowing its peers, elects a leader and
// commits.
func TestRestartKeepsMembership(t *testing.T) {
	c, rs := three(t)
	for _, r := range rs {
		r.stop()
	}
	for _, r := range rs {
		if err := r.restart(); err != nil {
			t.Fatal(err)
		}
		if got := raftVoters(t, r); got != 3 {
			t.Errorf("replica %s restarted with %d voters, want 3", r.id, got)
		}
	}
	res := c.propose(controlstore.Proposal{Ops: []controlstore.Op{controlstore.Put{Bucket: "x", Key: "after-restart"}}})
	c.applied(res.Index, rs...)
}

// TestShutdownTransfersLeadership: a stopping leader hands leadership to
// a caught-up voter before it stops, repeating an attempt that failed.
func TestShutdownTransfersLeadership(t *testing.T) {
	c, _ := three(t)
	l := c.leader()
	got := make(chan error, 1)
	hook := func(err error) { got <- err }
	l.store.afterStepDown.Store(&hook)
	var attempts atomic.Int32
	once := func() error {
		if attempts.Add(1) == 1 {
			return errors.New("injected: leadership transfer timeout")
		}
		return nil
	}
	l.store.beforeTransfer.Store(&once)
	l.stop()
	if n := attempts.Load(); n < 2 {
		t.Errorf("attempts = %d, want the failed one repeated", n)
	}
	select {
	case err := <-got:
		if err != nil {
			t.Errorf("the shutdown transfer failed: %v", err)
		}
	default:
		t.Fatal("a stopping leader made no leadership transfer")
	}
	if c.leader() == l {
		t.Error("the stopped replica still leads")
	}
}
