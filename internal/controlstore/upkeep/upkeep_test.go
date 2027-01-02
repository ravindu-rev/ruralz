// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package upkeep

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
)

// testStart is the fixed start of test time.
func testStart() time.Time { return time.Date(2027, 1, 1, 8, 0, 0, 0, time.UTC) }

// v02 is the Control Store version of the tests.
func v02() controlstore.Version { return controlstore.Version{Major: 0, Minor: 2} }

// rig is a Keeper of a driver that commits onto a Machine in memory.
type rig struct {
	t    *testing.T
	m    *controlstore.Machine
	clk  *clocktest.Fake
	k    *Keeper
	cfg  Config
	mu   sync.Mutex
	idx  uint64
	lead error
	// fail, when set, is what the next commits return instead of
	// committing, one each.
	fail []error
	// commits counts the calls of Commit.
	commits int
}

// newRig returns a leading rig at Control Store version 0.2, with the
// members r1 and r2, whose binary is 0.3.
func newRig(t *testing.T, tweak func(*Config)) *rig {
	t.Helper()
	r := &rig{t: t, m: controlstore.NewMachine(controlstore.Version{Major: 0, Minor: 3}), clk: clocktest.New(testStart())}
	r.cfg = Config{
		Machine: r.m, Clock: r.clk, Logger: slog.New(slog.DiscardHandler),
		Check: func() error { return nil },
		CheckLeader: func() error {
			r.mu.Lock()
			defer r.mu.Unlock()
			return r.lead
		},
		Commit: r.commit,
	}
	if tweak != nil {
		tweak(&r.cfg)
	}
	r.k = New(r.cfg)
	r.must(controlstore.InitVersion{Version: v02()})
	r.members("r1", "r2")
	return r
}

// commit applies a proposal as the next entry.
func (r *rig) commit(_ context.Context, p controlstore.Proposal) (controlstore.Result, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.commits++
	if len(r.fail) > 0 {
		err := r.fail[0]
		r.fail = r.fail[1:]
		return controlstore.Result{}, err
	}
	data, err := r.m.Prepare(p, r.clk.Now())
	if err != nil {
		return controlstore.Result{}, err
	}
	r.idx++
	return controlstore.Outcome(r.m.Apply(r.idx, data))
}

// must commits ops that the Machine accepts.
func (r *rig) must(ops ...controlstore.Op) {
	r.t.Helper()
	if _, err := r.commit(r.t.Context(), controlstore.Proposal{Ops: ops}); err != nil {
		r.t.Fatal(err)
	}
}

// members makes ids the voters.
func (r *rig) members(ids ...controlstore.ServerID) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var ms []controlstore.Member
	for _, id := range ids {
		ms = append(ms, controlstore.Member{ServerID: id, Address: string(id) + ":8092", Voter: true})
	}
	r.idx++
	r.m.SetConfiguration(r.idx, ms)
}

// commitsSoFar returns how often Commit was called.
func (r *rig) commitsSoFar() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.commits
}

// setLead makes the rig follow a leader at address, or lead for "".
func (r *rig) setLead(address string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lead = nil
	if address != "" {
		r.lead = controlstore.NotLeader(address)
	}
}

// report has replica id report st to the leader.
func (r *rig) report(id controlstore.ServerID, st controlstore.ReplicaStatus) controlstore.StatusResponse {
	r.t.Helper()
	return r.k.Answer(r.t.Context(), controlstore.PeerIdentity{Role: controlstore.RoleReplica, ServerID: id},
		controlstore.StatusRequest{Kind: controlstore.StatusReplica, Replica: &st})
}

// status is a report of replica id running binary.
func status(id controlstore.ServerID, binary string) controlstore.ReplicaStatus {
	return controlstore.ReplicaStatus{ServerID: id, Address: string(id) + ":8092", BinaryVersion: binary, ConfigDigest: "sha256:" + string(id)}
}

// waitFor polls until cond holds.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

// TestReportCommitsOnlyChanges: the first report of a replica and one with
// another binary version commit an entry; a repeated one commits none.
func TestReportCommitsOnlyChanges(t *testing.T) {
	r := newRig(t, nil)
	before := r.commitsSoFar()
	for i, step := range []struct {
		binary string
		want   int
	}{{"0.2.0", 1}, {"0.2.0", 1}, {"0.3.0", 2}, {"0.3.0", 2}} {
		if resp := r.report("r1", status("r1", step.binary)); !resp.Accepted {
			t.Fatalf("report %d = %+v", i, resp)
		}
		if got := r.commitsSoFar() - before; got != step.want {
			t.Errorf("after report %d: %d entries, want %d", i, got, step.want)
		}
	}
	// A snapshot past the last version advance commits once more.
	r.must(controlstore.AdvanceVersion{From: v02(), To: controlstore.Version{Major: 0, Minor: 3}})
	before = r.commitsSoFar()
	past := status("r1", "0.3.0")
	past.SnapshotIndex = r.m.Index()
	for range 2 {
		if resp := r.report("r1", past); !resp.Accepted {
			t.Fatalf("the report of a snapshot = %+v", resp)
		}
	}
	if got := r.commitsSoFar() - before; got != 1 {
		t.Errorf("two reports of one snapshot commit %d entries, want 1", got)
	}
}

// TestReportRefusals: a report is refused of another replica, of a malformed
// or unsupported binary version, and by a replica that does not lead, which
// names the leader.
func TestReportRefusals(t *testing.T) {
	r := newRig(t, nil)
	if resp := r.report("r1", status("r2", "0.2.0")); resp.Accepted || resp.Code != "" {
		t.Errorf("r1 reports for r2: %+v", resp)
	}
	for _, binary := range []string{"", "v0.2", "0.1.9", "0.4.0"} {
		if resp := r.report("r1", status("r1", binary)); resp.Accepted || resp.Code != controlstore.CodeFinalize {
			t.Errorf("a report of binary %q = %+v, want %s", binary, resp, controlstore.CodeFinalize)
		}
	}
	if got := r.k.Refusal("0.4.0"); got == "" {
		t.Error(`Refusal("0.4.0") = "" at Control Store version 0.2`)
	}
	if got := r.k.Refusal("0.3.0"); got != "" {
		t.Errorf(`Refusal("0.3.0") = %q at Control Store version 0.2`, got)
	}
	r.setLead("r2:8092")
	if resp := r.report("r1", status("r1", "0.2.0")); resp.Accepted || resp.Leader != "r2:8092" {
		t.Errorf("a report to a follower = %+v, want the leader r2:8092", resp)
	}
}

// TestReportAdmitsFirst: the driver learns of a report before it is judged,
// which it is by the state before that.
func TestReportAdmitsFirst(t *testing.T) {
	var admitted []controlstore.ServerID
	r := newRig(t, func(c *Config) {
		c.Admit = func(_ context.Context, st controlstore.ReplicaStatus) { admitted = append(admitted, st.ServerID) }
	})
	r.report("r1", status("r1", "0.4.0"))
	r.report("r2", status("r2", "0.2.0"))
	if !slices.Equal(admitted, []controlstore.ServerID{"r1", "r2"}) {
		t.Errorf("admitted %v, want r1 and r2", admitted)
	}
}

// TestStatusHandlerAnswers: the leader's StatusHandler answers the other
// kinds with its payload or its refusal, whose RZ code stays, whoever gave it;
// without a handler they are refused, and a follower names the leader.
func TestStatusHandlerAnswers(t *testing.T) {
	handler := func(_ context.Context, from controlstore.PeerIdentity, kind string, payload json.RawMessage) (json.RawMessage, error) {
		switch kind {
		case "bad":
			return nil, controlstore.Errorf(controlstore.ErrContentQuorum, "from %s", from.ServerID)
		case "denied":
			return nil, errcode.Errorf("RZ-CP-007", "not for %s", from.ServerID)
		case "wrapped":
			return nil, fmt.Errorf("the request: %w", errcode.Errorf("RZ-CP-007", "not for %s", from.ServerID))
		case "failed":
			return nil, errors.New("the term ended")
		}
		return payload, nil
	}
	ask := func(r *rig, kind string) controlstore.StatusResponse {
		return r.k.Answer(t.Context(), controlstore.PeerIdentity{Role: controlstore.RoleReplica, ServerID: "r2"},
			controlstore.StatusRequest{Kind: kind, Payload: json.RawMessage(`{"n":1}`)})
	}
	r := newRig(t, func(c *Config) { c.StatusHandler = handler })
	if out, err := ask(r, "acks").Answer(); err != nil || string(out) != `{"n":1}` {
		t.Errorf("the answer is %s, %v", out, err)
	}
	for kind, want := range map[string]controlstore.StatusError{
		"bad":     {Code: controlstore.CodeContentQuorum, Detail: "from r2"},
		"denied":  {Code: "RZ-CP-007", Detail: "not for r2"},
		"wrapped": {Code: "RZ-CP-007", Detail: "the request: RZ-CP-007: not for r2"},
		"failed":  {Detail: "the term ended"},
	} {
		var refused *controlstore.StatusError
		if _, err := ask(r, kind).Answer(); !errors.As(err, &refused) || *refused != want || controlstore.CodeOf(err) != want.Code {
			t.Errorf("the refusal of the request %q = %v, want %v", kind, err, &want)
		}
	}
	if resp := ask(r, ""); resp.Accepted || resp.Detail == "" {
		t.Errorf("a request without a kind = %+v", resp)
	}
	r.setLead("r1:8092")
	if resp := ask(r, "acks"); resp.Accepted || resp.Leader != "r1:8092" {
		t.Errorf("a follower answers %+v, want the leader r1:8092", resp)
	}
	if resp := ask(newRig(t, nil), "acks"); resp.Accepted || resp.Code != controlstore.CodeNoLeader {
		t.Errorf("without a handler = %+v, want %s", resp, controlstore.CodeNoLeader)
	}
}

// TestLiveReports: the leader lists the newest report of every member and
// pending member in the order of their server IDs, and nobody else's; a
// follower lists none, and a new term starts without any.
func TestLiveReports(t *testing.T) {
	r := newRig(t, nil)
	r.must(controlstore.AddPending{Member: controlstore.PendingMember{ServerID: "p1", Address: "p1:8092"}})
	for _, id := range []controlstore.ServerID{"r2", "stranger", "p1", "r1"} {
		r.report(id, status(id, "0.2.0"))
	}
	r.clk.Advance(time.Second)
	newer := status("r1", "0.2.0")
	newer.AppliedIndex = 42
	r.report("r1", newer)
	got := r.k.LiveReports()
	var ids []controlstore.ServerID
	for _, l := range got {
		ids = append(ids, l.ServerID)
	}
	if !slices.Equal(ids, []controlstore.ServerID{"p1", "r1", "r2"}) {
		t.Fatalf("LiveReports lists %v", ids)
	}
	if l := got[1]; l.AppliedIndex != 42 || l.ConfigDigest != "sha256:r1" || !l.At.Equal(testStart().Add(time.Second)) {
		t.Errorf("the report of r1 is %+v", l)
	}
	r.setLead("r2:8092")
	if got := r.k.LiveReports(); got != nil {
		t.Errorf("a follower lists %v", got)
	}
	r.setLead("")
	r.k.ClearReports()
	if got := r.k.LiveReports(); len(got) != 0 {
		t.Errorf("a new term starts with %v", got)
	}
}

// TestAuditRetentionRetries: a prune that did not commit is tried again
// after the status-report interval, though nothing commits meanwhile.
func TestAuditRetentionRetries(t *testing.T) {
	r := newRig(t, func(c *Config) { c.AuditRetention = time.Hour })
	seg := controlstore.Object{Kind: controlstore.KindAuditSegment, Format: "audit.v1", Data: []byte("e1")}
	r.must(controlstore.AppendAudit{Entries: [][]byte{[]byte("e1")}})
	if err := r.k.SealAudit(t.Context(), seg, 1, 1); err != nil {
		t.Fatal(err)
	}
	r.must(controlstore.RecordBackup{Backup: controlstore.BackupRecord{ID: "b", Index: r.m.Index()}})
	r.clk.Advance(2 * time.Hour)
	r.mu.Lock()
	r.fail = []error{controlstore.Errorf(controlstore.ErrNoLeader, "the database is away")}
	r.mu.Unlock()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.k.Lead(ctx)
	}()
	defer func() {
		cancel()
		<-done
	}()
	if err := r.clk.BlockUntilDue(t.Context(), r.clk.Now().Add(controlstore.ReportInterval)); err != nil {
		t.Fatal(err)
	}
	segments := func() int {
		n := 0
		r.m.View(func(v controlstore.View) { n = len(v.AuditSegments()) })
		return n
	}
	if segments() != 1 {
		t.Fatal("the segment went although its prune failed")
	}
	r.clk.Advance(controlstore.ReportInterval)
	waitFor(t, "the prune to be tried again", func() bool { return segments() == 0 })
}

// TestLeadFault: a panic in one of the loops of a term ends the other one and goes
// on in Lead.
func TestLeadFault(t *testing.T) {
	for name, place := range map[string]string{
		"the audit retention": "(*Keeper).auditLoop(",
		"the timed soak":      "(*Keeper).timedSoakLoop(",
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, func(c *Config) {
				c.Clock = goroutinetest.OnUse(c.Clock, goroutinetest.PanicIn(place))
				c.TimedFinalizeAudit = func(controlstore.FinalizeStatus) []byte { return nil }
			})
			goroutinetest.Check(t, goroutinetest.Run(t, "Lead", func() { r.k.Lead(t.Context()) })())
		})
	}
}

// TestCheckSettings refuses a negative duration and a timed soak without its
// audit entry.
func TestCheckSettings(t *testing.T) {
	audit := func(controlstore.FinalizeStatus) []byte { return nil }
	for _, tc := range []struct {
		name            string
		retention, soak time.Duration
		audit           func(controlstore.FinalizeStatus) []byte
		ok              bool
	}{
		{"none", 0, 0, nil, true},
		{"both", time.Hour, time.Hour, audit, true},
		{"a negative retention", -1, 0, nil, false},
		{"a negative soak", 0, -1, audit, false},
		{"a soak without its audit entry", 0, time.Hour, nil, false},
	} {
		if err := CheckSettings(tc.retention, tc.soak, tc.audit); (err == nil) != tc.ok || err != nil && !errors.Is(err, controlstore.ErrInvalid) {
			t.Errorf("%s: CheckSettings = %v", tc.name, err)
		}
	}
}
