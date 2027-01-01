// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package controlstore

import (
	"reflect"
	"testing"
)

// relayRecord returns the op that puts a relay on record.
func relayRecord(t *testing.T, r Relay) Put {
	t.Helper()
	op, err := r.Record()
	if err != nil {
		t.Fatal(err)
	}
	return op
}

// TestRelaysOnRecord reads relays back as they were recorded, in the order of
// their server IDs. A server ID is recorded once, and a record that cannot be
// read is no relay, though its server ID is still on record.
func TestRelaysOnRecord(t *testing.T) {
	f := newFixture(t)
	b := Relay{ServerID: "relay-b", Address: "relay.eu:8091", Clusters: []string{"eu", "eu-2"}, JoinedAt: t0}
	a := Relay{ServerID: "relay-a", Address: "relay.eu:8091", Clusters: []string{"us"}, JoinedAt: t0}
	f.mustAccept(relayRecord(t, b))
	f.mustAccept(relayRecord(t, a))
	f.mustReject(RejectCondition, relayRecord(t, a))
	f.mustAccept(putOf(BucketRelays, "relay-c", "{"), putOf(BucketRelays, "relay-d", `{"serverId":"relay-a"}`))
	f.view(func(v View) {
		if got := v.Relays(); !reflect.DeepEqual(got, []Relay{a, b}) {
			t.Errorf("Relays = %+v, want %+v", got, []Relay{a, b})
		}
		if got, want := v.RelayIDs(), []ServerID{"relay-a", "relay-b", "relay-c", "relay-d"}; !reflect.DeepEqual(got, want) {
			t.Errorf("RelayIDs = %v, want %v", got, want)
		}
		if got, ok := v.Relay("relay-b"); !ok || !got.Serves("eu-2") || got.Serves("us") {
			t.Errorf("Relay(relay-b) = %+v, %t, want one of eu and eu-2", got, ok)
		}
		for _, id := range []ServerID{"relay-c", "relay-d", "relay-e"} {
			if got, ok := v.Relay(id); ok {
				t.Errorf("Relay(%s) = %+v, want none", id, got)
			}
		}
	})
}

// TestRelayRecordChanges puts other Clusters into the record of a relay, and only in
// the place of the one that was read: not after another change, and not where the
// relay was removed.
func TestRelayRecordChanges(t *testing.T) {
	f := newFixture(t)
	r := Relay{ServerID: "relay-1", Address: "relay.eu:8091", Clusters: []string{"eu"}, JoinedAt: t0}
	change := func(index uint64, clusters ...string) Put {
		t.Helper()
		next := r
		next.Clusters = clusters
		op, err := next.Change(index)
		if err != nil {
			t.Fatal(err)
		}
		return op
	}
	modified := func() (index uint64) {
		f.view(func(v View) {
			rec, _ := v.Record(BucketRelays, "relay-1")
			index = rec.ModifyIndex
		})
		return index
	}
	f.mustReject(RejectCondition, change(1, "eu", "us"))
	f.mustAccept(relayRecord(t, r))
	first := modified()
	f.mustAccept(change(first, "eu", "us"))
	f.mustReject(RejectCondition, change(first, "ap"))
	f.view(func(v View) {
		want := Relay{ServerID: "relay-1", Address: "relay.eu:8091", Clusters: []string{"eu", "us"}, JoinedAt: t0}
		if got, ok := v.Relay("relay-1"); !ok || !reflect.DeepEqual(got, want) {
			t.Errorf("Relay = %+v, %t, want %+v", got, ok, want)
		}
		if s := v.ScopeOf(PeerIdentity{Role: RoleRelay, ServerID: "relay-1"}); !s.Has("us") || s.Has("ap") {
			t.Error("the relay does not speak for the Clusters of its record")
		}
	})
	second := modified()
	f.mustAccept(Delete{Bucket: BucketRelays, Key: "relay-1"})
	f.mustReject(RejectCondition, change(second, "ap"))
}

// TestScopes: a replica speaks for every Cluster, one that the deployment does not
// define included, and a relay for those of its record alone.
func TestScopes(t *testing.T) {
	f := newFixture(t)
	f.mustAccept(relayRecord(t, Relay{ServerID: "relay-1", Address: "relay.eu:8091", Clusters: []string{"eu", "eu-2"}, JoinedAt: t0}))
	f.view(func(v View) {
		for _, tc := range []struct {
			name  string
			of    PeerIdentity
			has   []string
			every bool
		}{
			{"a replica", PeerIdentity{Role: RoleReplica, ServerID: "r1"}, []string{"eu", "eu-2", "us"}, true},
			{"a relay", PeerIdentity{Role: RoleRelay, ServerID: "relay-1"}, []string{"eu", "eu-2"}, false},
			{"a replica with the server ID of a relay", PeerIdentity{Role: RoleReplica, ServerID: "relay-1"}, []string{"eu", "eu-2", "us"}, true},
			{"a relay that is not on record", PeerIdentity{Role: RoleRelay, ServerID: "relay-2"}, nil, false},
			{"nobody", PeerIdentity{ServerID: "relay-1"}, nil, false},
		} {
			s := v.ScopeOf(tc.of)
			var has []string
			for _, c := range []string{"eu", "eu-2", "us"} {
				if s.Has(c) {
					has = append(has, c)
				}
			}
			if names, every := s.Clusters(); !reflect.DeepEqual(has, tc.has) || every != tc.every || !every && !reflect.DeepEqual(names, tc.has) {
				t.Errorf("%s speaks for %v of the Clusters, %v by name, every one = %t; want %v, %t", tc.name, has, names, every, tc.has, tc.every)
			}
		}
	})
}

// TestVersionsWithRelays: relays come with the release 0.7, and a development
// build has everything.
func TestVersionsWithRelays(t *testing.T) {
	for v, want := range map[Version]bool{
		{Major: 0, Minor: 5}: false, {Major: 0, Minor: 6}: false, {Major: 0, Minor: 7}: true, {Major: 0, Minor: 8}: true, {Major: 1, Minor: 0}: true, {}: true,
	} {
		if got := v.HasRelays(); got != want {
			t.Errorf("version %s has relays = %t, want %t", v, got, want)
		}
	}
}

// TestRestoreDropsRelays: no relay of the deployment that a backup is of
// reaches the restored one.
func TestRestoreDropsRelays(t *testing.T) {
	f := newFixture(t)
	f.openEpoch(5)
	f.mustAccept(relayRecord(t, Relay{ServerID: "relay-1", Address: "relay.eu:8091", Clusters: []string{"eu"}, JoinedAt: t0}))
	f.mustAccept(Report{ServerID: "relay-1", BinaryVersion: "0.2.0"})
	out, err := f.m.Snapshot().Rebase(RestorePlan{
		ServerID: "restored", Address: "r:8092", AnchorSet: AnchorSet{Version: 9, Epoch: 9, Signed: []byte("a")}, Fork: []byte("fork"), At: t0,
	})
	if err != nil {
		t.Fatal(err)
	}
	out.View(func(v View) {
		if got := v.RelayIDs(); len(got) != 0 {
			t.Errorf("the restored deployment has the relays %v", got)
		}
		if !v.Revoked("relay-1") || len(v.Reports()) != 0 {
			t.Errorf("relay-1 revoked = %t, reports %v", v.Revoked("relay-1"), v.Reports())
		}
		if err := v.RefusesPeer(PeerIdentity{Role: RoleRelay, ServerID: "relay-1"}); err == nil {
			t.Error("the restored deployment lets the relay in")
		}
	})
}
