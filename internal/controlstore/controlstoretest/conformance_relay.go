// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package controlstoretest

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"sync"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// passOn has a replica pass a request of a relay on to the leader.
func (c *trial) passOn(r controlstore.Replica, relay controlstore.ServerID, req controlstore.StatusRequest) (json.RawMessage, error) {
	c.t.Helper()
	payload, err := json.Marshal(controlstore.RelayedRequest{Relay: relay, Request: req})
	if err != nil {
		c.t.Fatal(err)
	}
	var out json.RawMessage
	c.Do("the answer to a relay", func(ctx context.Context) { out, err = r.SendStatus(ctx, controlstore.StatusRelayed, payload) })
	return out, err
}

// testRelays: a relay on record is no replica. What a replica passes on for it
// reaches the leader as the relay's own, its report shows beside those of the
// replicas and holds a finalize, and the leader alone takes it off the record.
func testRelays(c *trial) {
	t := c.t
	var mu sync.Mutex
	var asked []controlstore.PeerIdentity
	for _, id := range []controlstore.ServerID{"r1", "r2", "r3"} {
		c.start(id, Settings{StatusHandler: func(_ context.Context, from controlstore.PeerIdentity, _ string, payload json.RawMessage) (json.RawMessage, error) {
			mu.Lock()
			defer mu.Unlock()
			asked = append(asked, from)
			return payload, nil
		}})
	}
	const relay controlstore.ServerID = "relay-1"
	on, err := controlstore.Relay{ServerID: relay, Address: "relay.test:8091", Clusters: []string{"prod-eu"}}.Record()
	if err != nil {
		t.Fatal(err)
	}
	c.applied(c.propose(ops(on)).Index)
	l, f := c.leader(), c.followers()[0]
	for _, r := range []controlstore.Replica{f, l} {
		if got, err := c.passOn(r, relay, controlstore.StatusRequest{Kind: "nodeReport", Payload: json.RawMessage(`{"n":1}`)}); err != nil || string(got) != `{"n":1}` {
			t.Errorf("the request that %s passes on = %s, %v", r.ServerID(), got, err)
		}
		var refused *controlstore.StatusError
		if _, err := c.passOn(r, "relay-2", controlstore.StatusRequest{Kind: "nodeReport"}); !errors.As(err, &refused) || refused.Code != controlstore.CodeNoLeader {
			t.Errorf("the request of a relay that is not on record = %v, want a refusal with RZ-CP-004", err)
		}
		if _, err := c.passOn(r, relay, controlstore.StatusRequest{
			Kind: controlstore.StatusReplica, Replica: &controlstore.ReplicaStatus{ServerID: relay, BinaryVersion: FirstRelease, AppliedIndex: 5},
		}); err != nil {
			t.Errorf("the report that %s passes on = %v", r.ServerID(), err)
		}
	}
	mu.Lock()
	want := controlstore.PeerIdentity{Role: controlstore.RoleRelay, ServerID: relay}
	if !reflect.DeepEqual(asked, []controlstore.PeerIdentity{want, want}) {
		t.Errorf("the leader was asked by %+v, want twice by %+v", asked, want)
	}
	mu.Unlock()
	if got := l.LiveReports(); !slices.ContainsFunc(got, func(r controlstore.LiveReport) bool {
		return r.ServerID == relay && r.Address == "relay.test:8091" && r.AppliedIndex == 5
	}) {
		t.Errorf("the reports %+v lack that of the relay", got)
	}
	if st, err := l.FinalizeStatus(); err != nil || len(st.Replicas) != 3 || !reflect.DeepEqual(st.Relays, []controlstore.RelayFinalize{{ServerID: relay, BinaryVersion: FirstRelease, Reported: true}}) {
		t.Errorf("FinalizeStatus = %+v, %v, want three replicas and the relay", st, err)
	}
	remove := func(by controlstore.Replica, id controlstore.ServerID) error {
		var err error
		c.Do("the removal of "+string(id), func(ctx context.Context) { err = by.RemoveRelay(ctx, id, []byte("removed a relay")) })
		return err
	}
	if err := remove(f, relay); !errors.Is(err, controlstore.ErrNoLeader) {
		t.Errorf("a removal by a follower = %v, want RZ-CP-004", err)
	}
	if err := remove(l, f.ServerID()); !errors.Is(err, controlstore.ErrNotFound) {
		t.Errorf("the removal of a replica as a relay = %v, want ErrNotFound", err)
	}
	if err := remove(l, relay); err != nil {
		t.Errorf("RemoveRelay = %v", err)
	}
	c.view(l, func(v controlstore.View) {
		if len(v.RelayIDs()) != 0 || !v.Revoked(relay) || len(v.Members()) != 3 {
			t.Errorf("after the removal: relays %v, revoked %t, %d members", v.RelayIDs(), v.Revoked(relay), len(v.Members()))
		}
	})
	if got := audits(l); !slices.Contains(got, "removed a relay") {
		t.Errorf("the audit log holds %q, want the removal", got)
	}
}

// testChanges: every replica at one index names one position, so a relay goes
// on at any of them, and each tells the same changes since a position that it
// remembers. Without word from a leader a replica is fresh for StaleAfter.
func testChanges(c *trial) {
	t := c.t
	settings := Settings{KeepChanges: 4, ClusterOf: func(bucket string, value []byte) string {
		if bucket != "rollouts" {
			return ""
		}
		return string(value)
	}}
	for _, id := range []controlstore.ServerID{"r1", "r2", "r3"} {
		c.start(id, settings)
	}
	c.applied(c.propose(put("a", "prod-eu")).Index)
	at := map[controlstore.ServerID]controlstore.Position{}
	position := func(r controlstore.Replica) (p controlstore.Position) {
		c.view(r, func(v controlstore.View) { p = v.Position() })
		return p
	}
	for id, r := range c.running {
		at[id] = position(r)
		if r.StaleAfter() <= 0 {
			t.Errorf("replica %s is never fresh without word from a leader", id)
		}
	}
	if at["r1"] != at["r2"] || at["r2"] != at["r3"] || at["r1"].Entry.IsZero() {
		t.Fatalf("the replicas are at %+v, want one position", at)
	}
	c.propose(put("a", "prod-us"))
	index := c.propose(ops(controlstore.Delete{Bucket: "rollouts", Key: "a"})).Index
	c.applied(index)
	want := []controlstore.Change{{Part: controlstore.Part{Kind: controlstore.PartRecord, Scope: "rollouts", Key: "a"}, Before: "prod-eu"}}
	for id, r := range c.running {
		c.view(r, func(v controlstore.View) {
			if got, ok := v.ChangesAfter(at["r1"]); !ok || !reflect.DeepEqual(got, want) {
				t.Errorf("replica %s tells the changes %+v, %t, want %+v", id, got, ok, want)
			}
		})
	}
	for range settings.KeepChanges + 1 {
		index = c.propose(put("b", "prod-eu")).Index
	}
	c.applied(index)
	for id, r := range c.running {
		c.view(r, func(v controlstore.View) {
			if got, ok := v.ChangesAfter(at["r1"]); ok {
				t.Errorf("replica %s tells the changes %+v, and was to forget some", id, got)
			}
		})
	}
}
