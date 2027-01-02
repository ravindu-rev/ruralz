// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package controlstoretest

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// Settings are what the conformance suite sets of a replica's configuration,
// as the Config of every driver has it.
type Settings struct {
	// BinaryVersion is the replica's product version; empty is FirstRelease.
	BinaryVersion      string
	AuditRetention     time.Duration
	TimedSoak          time.Duration
	TimedFinalizeAudit func(controlstore.FinalizeStatus) []byte
	ConfigDigest       func() string
	ForwardHandler     controlstore.Handler
	StatusHandler      controlstore.StatusHandler
	JoinHandler        controlstore.Handler
	RelayHandlers      map[controlstore.Class]controlstore.Handler
	KeepChanges        int
	ClusterOf          func(bucket string, value []byte) string
	OnHalt             func(*controlstore.HaltError)
}

// The releases that the suite upgrades through.
const (
	FirstRelease  = "0.7.0"
	secondRelease = "0.8.0"
	thirdRelease  = "0.9.0"
)

// RestoreSettings are what the suite sets of a restore.
type RestoreSettings struct {
	Plan          controlstore.RestorePlan
	BinaryVersion string
	Check         func(*controlstore.Snapshot) error
}

// Deployment is a deployment of one driver's replicas, empty at first. Its
// methods fail the test when the driver cannot do what they need.
type Deployment interface {
	// Clock is the store clock of every replica, by which entries, reports,
	// the soak and the retention are timed. Neither the lease nor an election
	// depends on it.
	Clock() *clocktest.Fake
	// Start starts the replica id, for the first time or again, and returns
	// it once it loaded the Control Store, or why it did not. The first one
	// of a deployment begins it, and every other one is a voter when Start
	// returns.
	Start(id controlstore.ServerID, s Settings) (controlstore.Replica, error)
	// Stop stops the replica id in order, if it runs.
	Stop(id controlstore.ServerID)
	// Until waits until something holds.
	Until(what string, holds func() bool)
	// Do runs fn, which waits for a replica, and returns once it did. The
	// context of fn ends when that takes too long. fn calls no other method
	// of the deployment.
	Do(what string, fn func(ctx context.Context))
	// Restore restores a backup into an empty deployment, and returns it, or
	// why it did not. The driver of that is the same one, except for RunMove.
	Restore(backup io.Reader, s RestoreSettings) (Deployment, error)
	// Left says what of the last restore is still there, or "" when it left
	// nothing.
	Left() string
}

// Runner runs a case of the suite on a new deployment.
type Runner func(t *testing.T, run func(t *testing.T, d Deployment))

// conformanceCase is one case of the suite.
type conformanceCase struct {
	name string
	run  func(c *trial)
}

// runCases runs cases, each on a deployment of on.
func runCases(t *testing.T, on Runner, cases []conformanceCase) {
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			on(t, func(t *testing.T, d Deployment) {
				tc.run(&trial{t: t, Deployment: d, running: map[controlstore.ServerID]controlstore.Replica{}})
			})
		})
	}
}

// trial is a deployment under test, and the replicas of it that run.
type trial struct {
	t *testing.T
	Deployment
	running map[controlstore.ServerID]controlstore.Replica
}

// start starts a replica that has to load.
func (c *trial) start(id controlstore.ServerID, s Settings) controlstore.Replica {
	c.t.Helper()
	r, err := c.try(id, s)
	if err != nil {
		c.t.Fatalf("replica %s does not start: %v", id, err)
	}
	return r
}

// try starts a replica, or returns why it did not load.
func (c *trial) try(id controlstore.ServerID, s Settings) (controlstore.Replica, error) {
	c.t.Helper()
	c.stop(id)
	if s.BinaryVersion == "" {
		s.BinaryVersion = FirstRelease
	}
	r, err := c.Start(id, s)
	if err != nil {
		return nil, err
	}
	c.running[id] = r
	return r, nil
}

// stop stops a replica, if it runs.
func (c *trial) stop(id controlstore.ServerID) {
	c.t.Helper()
	delete(c.running, id)
	c.Stop(id)
}

// three starts three replicas.
func (c *trial) three() {
	c.t.Helper()
	for _, id := range []controlstore.ServerID{"r1", "r2", "r3"} {
		c.start(id, Settings{})
	}
}

// leader waits for the replica that leads, and returns it.
func (c *trial) leader() controlstore.Replica {
	c.t.Helper()
	var l controlstore.Replica
	c.Until("a leader", func() bool {
		l = nil
		for _, r := range c.running {
			if r.LeaderInfo() == 1 {
				l = r
			}
		}
		return l != nil
	})
	return l
}

// followers returns the running replicas that do not lead, by their IDs.
func (c *trial) followers() []controlstore.Replica {
	c.t.Helper()
	l := c.leader()
	var out []controlstore.Replica
	for _, r := range c.running {
		if r != l {
			out = append(out, r)
		}
	}
	slices.SortFunc(out, func(a, b controlstore.Replica) int { return bytes.Compare([]byte(a.ServerID()), []byte(b.ServerID())) })
	return out
}

// await returns the leadership of a replica that has to get it.
func (c *trial) await(r controlstore.Replica) controlstore.Leadership {
	c.t.Helper()
	var lead controlstore.Leadership
	var err error
	c.Do("the leadership of "+string(r.ServerID()), func(ctx context.Context) { lead, err = r.AwaitLeadership(ctx) })
	if err != nil {
		c.t.Fatalf("AwaitLeadership of %s: %v", r.ServerID(), err)
	}
	return lead
}

// ask proposes on one replica.
func (c *trial) ask(r controlstore.Replica, p controlstore.Proposal) (controlstore.Result, error) {
	c.t.Helper()
	var res controlstore.Result
	var err error
	c.Do("the answer to a proposal", func(ctx context.Context) { res, err = r.Propose(ctx, p) })
	return res, err
}

// propose commits a proposal on whichever replica leads.
func (c *trial) propose(p controlstore.Proposal) controlstore.Result {
	c.t.Helper()
	for {
		res, err := c.ask(c.leader(), p)
		switch {
		case err == nil:
			return res
		case !errors.Is(err, controlstore.ErrNoLeader):
			c.t.Fatalf("Propose: %v", err)
		}
	}
}

// ops is a proposal of ops alone.
func ops(o ...controlstore.Op) controlstore.Proposal { return controlstore.Proposal{Ops: o} }

// put is a proposal that writes one record.
func put(key, value string) controlstore.Proposal {
	return ops(controlstore.Put{Bucket: "rollouts", Key: key, Value: []byte(value)})
}

// epoch commits an anchor set that opens the storeEpoch n.
func (c *trial) epoch(n uint64) {
	c.t.Helper()
	c.propose(ops(controlstore.AcceptAnchorSet{AnchorSet: controlstore.AnchorSet{Version: n, Epoch: n, Signed: []byte("root")}}))
}

// revision commits a Revision of the Environment prod, and returns it.
func (c *trial) revision(text string) controlstore.Object {
	c.t.Helper()
	o := controlstore.Object{Kind: controlstore.KindRevision, Format: "ruralz.canonical.v1", Data: []byte(text)}
	c.propose(controlstore.Proposal{Content: []controlstore.Object{o}, Ops: []controlstore.Op{
		controlstore.RecordRevision{Revision: controlstore.RevisionRecord{Environment: "prod", Digest: o.Digest()}},
	}})
	return o
}

// assignment is an assignment of the Cluster prod-eu.
func assignment(o controlstore.Object, epoch, seq uint64, signer string) controlstore.Assignment {
	return controlstore.Assignment{
		Cluster: "prod-eu", Environment: "prod", Digest: o.Digest(), RolloutID: "01JROLLOUT",
		Fence: controlstore.Fence{Epoch: epoch, Seq: seq}, Signed: []byte(signer),
	}
}

// view reads the state of a replica, which has to let it.
func (c *trial) view(r controlstore.Replica, fn func(controlstore.View)) {
	c.t.Helper()
	if err := r.View(fn); err != nil {
		c.t.Errorf("View of %s: %v", r.ServerID(), err)
	}
}

// record returns the value of a record that put wrote, as a replica has it.
func record(r controlstore.Replica, key string) (value string, ok bool) {
	_ = r.View(func(v controlstore.View) {
		var rec controlstore.Record
		rec, ok = v.Record("rollouts", key)
		value = string(rec.Value)
	})
	return value, ok
}

// version returns the Control Store version as a replica has it.
func version(r controlstore.Replica) string {
	out := ""
	_ = r.View(func(v controlstore.View) {
		if n, ok := v.Version(); ok {
			out = n.String()
		}
	})
	return out
}

// audits returns the unsealed entries of the audit log as a replica has them.
func audits(r controlstore.Replica) []string {
	var out []string
	_ = r.View(func(v controlstore.View) {
		for _, e := range v.AuditEntries() {
			out = append(out, string(e.Data))
		}
	})
	return out
}

// applied waits until every running replica applied the entry at index.
func (c *trial) applied(index uint64) {
	c.t.Helper()
	for id, r := range c.running {
		c.Until("replica "+string(id)+" applied what was committed", func() bool {
			got := uint64(0)
			_ = r.View(func(v controlstore.View) { got = v.Index() })
			return got >= index
		})
	}
}

// content returns an object as a replica has it.
func (c *trial) content(r controlstore.Replica, d controlstore.Digest) (controlstore.Object, error) {
	c.t.Helper()
	var o controlstore.Object
	var err error
	c.Do("content "+d.String(), func(ctx context.Context) { o, err = r.Content(ctx, d) })
	return o, err
}

// backup returns a backup that a replica takes.
func (c *trial) backup(r controlstore.Replica) ([]byte, controlstore.BackupInfo) {
	c.t.Helper()
	var buf bytes.Buffer
	var info controlstore.BackupInfo
	var err error
	c.Do("a backup", func(ctx context.Context) { info, err = r.Backup(ctx, &buf) })
	if err != nil {
		c.t.Fatalf("Backup: %v", err)
	}
	return buf.Bytes(), info
}
