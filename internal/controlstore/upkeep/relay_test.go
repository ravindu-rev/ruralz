// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package upkeep

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// addRelay puts a relay on record.
func (r *rig) addRelay(id controlstore.ServerID) {
	r.t.Helper()
	op, err := controlstore.Relay{ServerID: id, Address: "relay.eu:8091", Clusters: []string{"eu"}, JoinedAt: r.clk.Now()}.Record()
	if err != nil {
		r.t.Fatal(err)
	}
	r.must(op)
}

// relayed has the replica r1 pass on a request of a relay.
func (r *rig) relayed(id controlstore.ServerID, req controlstore.StatusRequest) controlstore.StatusResponse {
	r.t.Helper()
	payload, err := json.Marshal(controlstore.RelayedRequest{Relay: id, Request: req})
	if err != nil {
		r.t.Fatal(err)
	}
	return r.k.Answer(r.t.Context(), controlstore.PeerIdentity{Role: controlstore.RoleReplica, ServerID: "r1"},
		controlstore.StatusRequest{Kind: controlstore.StatusRelayed, Payload: payload})
}

// reportRelay has a relay report st through the replica r1.
func (r *rig) reportRelay(id controlstore.ServerID, st controlstore.ReplicaStatus) controlstore.StatusResponse {
	r.t.Helper()
	return r.relayed(id, controlstore.StatusRequest{Kind: controlstore.StatusReplica, Replica: &st})
}

// TestRelayReportsForItselfAlone: what a relay reports counts for the relay
// that the replica names, at the address of its record, whatever the report
// says, and never makes it a member.
func TestRelayReportsForItselfAlone(t *testing.T) {
	var admitted []controlstore.ServerID
	r := newRig(t, func(c *Config) {
		c.Admit = func(_ context.Context, st controlstore.ReplicaStatus) { admitted = append(admitted, st.ServerID) }
	})
	r.addRelay("relay-1")
	st := status("r2", "0.2.0")
	st.AppliedIndex, st.SnapshotIndex = 7, 99
	if resp := r.reportRelay("relay-1", st); !resp.Accepted {
		t.Fatalf("the report of a relay = %+v", resp)
	}
	want := []controlstore.LiveReport{{
		ServerID: "relay-1", Address: "relay.eu:8091", BinaryVersion: "0.2.0", AppliedIndex: 7, ConfigDigest: "sha256:r2", At: testStart(),
	}}
	if got := r.k.LiveReports(); !reflect.DeepEqual(got, want) {
		t.Errorf("LiveReports = %+v, want %+v", got, want)
	}
	r.m.View(func(v controlstore.View) {
		if rep := v.Reports(); len(rep) != 1 || rep["relay-1"].BinaryVersion != "0.2.0" || rep["relay-1"].SnapshotIndex != 0 {
			t.Errorf("the committed reports are %+v, want the relay's alone", rep)
		}
		if got := v.MemberIDs(); !slices.Equal(got, []controlstore.ServerID{"r1", "r2"}) {
			t.Errorf("the members are %v", got)
		}
	})
	if len(admitted) != 0 {
		t.Errorf("the driver was to admit %v, and a relay is no member", admitted)
	}
}

// TestRelayedRequests: the leader takes what a replica passes on as the
// relay's own request. It refuses a relay that is not on record, a wrapper in a
// wrapper, a wrapper from a relay and one that it cannot read, with an RZ code
// so that no other replica is asked; a follower names the leader.
func TestRelayedRequests(t *testing.T) {
	var from []controlstore.PeerIdentity
	r := newRig(t, func(c *Config) {
		c.StatusHandler = func(_ context.Context, p controlstore.PeerIdentity, _ string, payload json.RawMessage) (json.RawMessage, error) {
			from = append(from, p)
			return payload, nil
		}
	})
	r.addRelay("relay-1")
	ask := controlstore.StatusRequest{Kind: "nodeReport", Payload: json.RawMessage(`{"n":1}`)}
	if out, err := r.relayed("relay-1", ask).Answer(); err != nil || string(out) != `{"n":1}` {
		t.Errorf("the answer to a relay is %s, %v", out, err)
	}
	relay := controlstore.PeerIdentity{Role: controlstore.RoleRelay, ServerID: "relay-1"}
	if want := []controlstore.PeerIdentity{relay}; !reflect.DeepEqual(from, want) {
		t.Errorf("the handler was asked by %v, want %v", from, want)
	}
	wrapped, err := json.Marshal(controlstore.RelayedRequest{Relay: "relay-1", Request: ask})
	if err != nil {
		t.Fatal(err)
	}
	wrapper := controlstore.StatusRequest{Kind: controlstore.StatusRelayed, Payload: wrapped}
	for name, resp := range map[string]controlstore.StatusResponse{
		"a stranger":               r.relayed("relay-2", ask),
		"the report of a stranger": r.reportRelay("relay-2", status("relay-2", "0.2.0")),
		"no wrapper": r.k.Answer(t.Context(), controlstore.PeerIdentity{Role: controlstore.RoleReplica, ServerID: "r1"},
			controlstore.StatusRequest{Kind: controlstore.StatusRelayed, Payload: json.RawMessage(`[]`)}),
	} {
		if resp.Accepted || resp.Code != controlstore.CodeNoLeader || resp.Detail == "" {
			t.Errorf("%s: %+v, want a refusal with %s", name, resp, controlstore.CodeNoLeader)
		}
	}
	for name, resp := range map[string]controlstore.StatusResponse{
		"a wrapper in a wrapper": r.relayed("relay-1", wrapper),
		"a wrapper from a relay": r.k.Answer(t.Context(), relay, wrapper),
	} {
		if resp.Accepted || resp.Detail == "" {
			t.Errorf("%s: %+v, want a refusal", name, resp)
		}
	}
	if len(from) != 1 {
		t.Errorf("the handler was asked %d times, want once", len(from))
	}
	r.setLead("r2:8092")
	if resp := r.relayed("relay-1", ask); resp.Accepted || resp.Leader != "r2:8092" {
		t.Errorf("a follower answers %+v, want the leader r2:8092", resp)
	}
}

// TestPositionOfTheLeader: the leader tells a replica how far it is, and nobody
// else; a replica that does not lead names the leader instead.
func TestPositionOfTheLeader(t *testing.T) {
	r := newRig(t, func(c *Config) {
		c.StatusHandler = func(context.Context, controlstore.PeerIdentity, string, json.RawMessage) (json.RawMessage, error) {
			t.Error("the handler was asked for what the Control Store answers itself")
			return nil, nil
		}
	})
	r.addRelay("relay-1")
	ask := controlstore.StatusRequest{Kind: controlstore.StatusPosition}
	replica := controlstore.PeerIdentity{Role: controlstore.RoleReplica, ServerID: "r2"}
	var want, got controlstore.Position
	r.m.View(func(v controlstore.View) { want = v.Position() })
	out, err := r.k.Answer(t.Context(), replica, ask).Answer()
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(out, &got); err != nil || got.Index == 0 || got.Epoch != want.Epoch || got.Index != want.Index || got.Entry != want.Entry {
		t.Errorf("the leader says that it is at %s, %v, want %+v", out, err, want)
	}
	for name, resp := range map[string]controlstore.StatusResponse{
		"a relay":                   r.k.Answer(t.Context(), controlstore.PeerIdentity{Role: controlstore.RoleRelay, ServerID: "relay-1"}, ask),
		"a relay through a replica": r.relayed("relay-1", ask),
	} {
		if resp.Accepted || resp.Detail == "" || len(resp.Payload) != 0 {
			t.Errorf("%s: %+v, want a refusal", name, resp)
		}
	}
	r.setLead("r2:8092")
	if resp := r.k.Answer(t.Context(), replica, ask); resp.Accepted || resp.Leader != "r2:8092" {
		t.Errorf("a follower answers %+v, want the leader r2:8092", resp)
	}
}

// TestRelayOfAnUnsupportedRelease: the leader refuses the report of a relay by
// the rule for a replica.
func TestRelayOfAnUnsupportedRelease(t *testing.T) {
	r := newRig(t, nil)
	r.addRelay("relay-1")
	for binary, ok := range map[string]bool{"0.1.9": false, "0.2.0": true, "0.3.1": true, "0.4.0": false} {
		resp := r.reportRelay("relay-1", status("relay-1", binary))
		if resp.Accepted != ok || !ok && resp.Code != controlstore.CodeFinalize {
			t.Errorf("the report of binary %s = %+v, want accepted = %t", binary, resp, ok)
		}
	}
}

// TestFinalizeWaitsForRelays: no finalize before every relay reports the
// release, and a day after the last one began to. It names the relay that it
// waits for, and goes on once that is removed.
func TestFinalizeWaitsForRelays(t *testing.T) {
	r := newRig(t, nil)
	for _, id := range []controlstore.ServerID{"relay-1", "relay-2", "relay-3"} {
		r.addRelay(id)
	}
	blocked := func(why string) {
		t.Helper()
		err := r.k.Finalize(t.Context(), nil)
		if controlstore.CodeOf(err) != controlstore.CodeFinalize || !strings.Contains(err.Error(), why) {
			t.Errorf("Finalize = %v, want %s that says %q", err, controlstore.CodeFinalize, why)
		}
	}
	for _, id := range []controlstore.ServerID{"r1", "r2"} {
		r.report(id, status(id, "0.3.0"))
	}
	r.reportRelay("relay-1", status("relay-1", "0.3.0"))
	r.reportRelay("relay-2", status("relay-2", "0.2.0"))
	r.clk.Advance(2 * controlstore.FinalizeSoak)
	blocked("relay relay-2 reports 0.2.0, not 0.3")
	blocked("relay relay-3 has not reported")
	if err := r.k.RemoveRelay(t.Context(), "relay-3", []byte("removed relay-3")); err != nil {
		t.Fatalf("RemoveRelay: %v", err)
	}
	blocked("relay relay-2 reports 0.2.0, not 0.3")
	r.reportRelay("relay-2", status("relay-2", "0.3.0"))
	blocked("the soak ends at " + r.clk.Now().Add(controlstore.FinalizeSoak).Format(time.RFC3339))
	st, err := r.k.FinalizeStatus()
	want := []controlstore.RelayFinalize{{ServerID: "relay-1", BinaryVersion: "0.3.0", Reported: true}, {ServerID: "relay-2", BinaryVersion: "0.3.0", Reported: true}}
	if err != nil || !reflect.DeepEqual(st.Relays, want) {
		t.Errorf("FinalizeStatus = %+v, %v, want the relays %+v", st, err, want)
	}
	r.clk.Advance(controlstore.FinalizeSoak)
	if err := r.k.Finalize(t.Context(), nil); err != nil {
		t.Errorf("Finalize: %v", err)
	}
}

// TestNewerRelayFinalizesNothing: the release that a finalize goes to is that
// of the replicas, and a relay of a newer one waits for them.
func TestNewerRelayFinalizesNothing(t *testing.T) {
	r := newRig(t, nil)
	r.addRelay("relay-1")
	for _, id := range []controlstore.ServerID{"r1", "r2"} {
		r.report(id, status(id, "0.2.0"))
	}
	r.reportRelay("relay-1", status("relay-1", "0.3.0"))
	r.clk.Advance(2 * controlstore.FinalizeSoak)
	st, err := r.k.FinalizeStatus()
	if err != nil || st.Ready || !st.Target.IsZero() || !slices.Equal(st.Blockers, []string{"no replica reports the release after 0.2"}) {
		t.Errorf("FinalizeStatus = %+v, %v, want no release to go to", st, err)
	}
}

// TestRemoveRelay: a removed relay is off the record, refused on 8092, without
// a report, and its removal is in the audit log with the same entry. What is no
// relay stays.
func TestRemoveRelay(t *testing.T) {
	r := newRig(t, nil)
	r.addRelay("relay-1")
	r.reportRelay("relay-1", status("relay-1", "0.2.0"))
	for _, id := range []controlstore.ServerID{"r2", "relay-9"} {
		if err := r.k.RemoveRelay(t.Context(), id, nil); !errors.Is(err, controlstore.ErrNotFound) {
			t.Errorf("RemoveRelay(%s) = %v, want ErrNotFound", id, err)
		}
	}
	if err := r.k.RemoveRelay(t.Context(), "no id", nil); !errors.Is(err, controlstore.ErrInvalid) {
		t.Errorf("RemoveRelay of a malformed server ID = %v, want ErrInvalid", err)
	}
	r.setLead("r2:8092")
	if err := r.k.RemoveRelay(t.Context(), "relay-1", nil); controlstore.CodeOf(err) != controlstore.CodeNoLeader {
		t.Errorf("RemoveRelay on a follower = %v, want %s", err, controlstore.CodeNoLeader)
	}
	r.setLead("")
	before := r.commitsSoFar()
	if err := r.k.RemoveRelay(t.Context(), "relay-1", []byte("removed")); err != nil {
		t.Fatalf("RemoveRelay: %v", err)
	}
	if got := r.commitsSoFar() - before; got != 1 {
		t.Errorf("the removal took %d entries, want 1", got)
	}
	r.m.View(func(v controlstore.View) {
		if _, ok := v.Relay("relay-1"); ok || len(v.RelayIDs()) != 0 || !v.Revoked("relay-1") || len(v.Reports()) != 0 {
			t.Errorf("after the removal: on record %t, revoked %t, reports %v", ok, v.Revoked("relay-1"), v.Reports())
		}
		if err := v.RefusesPeer(controlstore.PeerIdentity{Role: controlstore.RoleRelay, ServerID: "relay-1"}); err == nil {
			t.Error("8092 lets the removed relay in")
		}
		if es := v.AuditEntries(); len(es) != 1 || string(es[0].Data) != "removed" {
			t.Errorf("the audit entries are %v", es)
		}
	})
	if got := r.k.LiveReports(); len(got) != 0 {
		t.Errorf("LiveReports = %+v, want none of the removed relay", got)
	}
	if resp := r.reportRelay("relay-1", status("relay-1", "0.2.0")); resp.Accepted || resp.Code != controlstore.CodeNoLeader {
		t.Errorf("the removed relay reports: %+v", resp)
	}
}
