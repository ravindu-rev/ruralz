// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rest

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/backup"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// TestViewHealth: a replica is reporting while its newest report is at
// most three report intervals old, only voters count, and the answer keeps
// an admin's facts, peer addresses, log indexes and configuration digests,
// out.
func TestViewHealth(t *testing.T) {
	now := time.Date(2027, 1, 4, 10, 0, 0, 0, time.UTC)
	ago := func(d time.Duration) *time.Time { at := now.Add(-d); return &at }
	voter := func(id string, last *time.Time) replicaView {
		return replicaView{
			ServerID: id, Address: "10.0.0.1:8092", Membership: membershipVoter, BinaryVersion: "0.2.0", AppliedIndex: 41, SnapshotIndex: 7,
			ConfigDigest: "sha256:ab", ConfigMatches: new(true), LastReport: last,
		}
	}
	for _, tc := range []struct {
		name             string
		replicas         []replicaView
		voters, answered int
		reporting        []bool
	}{
		{"no replica", nil, 0, 0, nil},
		{"fresh", []replicaView{voter("a", ago(0))}, 1, 1, []bool{true}},
		{"as old as allowed", []replicaView{voter("a", ago(15*time.Second))}, 1, 1, []bool{true}},
		{"older", []replicaView{voter("a", ago(15*time.Second+1))}, 1, 0, []bool{false}},
		{"never reported", []replicaView{voter("a", nil)}, 1, 0, []bool{false}},
		{"three voters, one lost", []replicaView{voter("a", ago(0)), voter("b", ago(time.Minute)), voter("c", ago(0))}, 3, 2, []bool{true, false, true}},
		{"a pending member does not vote", []replicaView{voter("a", ago(0)), {ServerID: "b", Membership: membershipPending}}, 1, 1, []bool{true, false}},
		{"a non-voter does not vote", []replicaView{voter("a", ago(0)), {ServerID: "b", Membership: membershipNonVoter, LastReport: ago(0)}}, 1, 1, []bool{true, true}},
		{"no relay votes", []replicaView{voter("a", ago(0)), {ServerID: "b", Membership: membershipRelay, LastReport: ago(0)}, {ServerID: "c", Membership: membershipRelay}}, 1, 1, []bool{true, true, false}},
	} {
		got := viewHealth(controlstore.Version{Major: 0, Minor: 2}, nil, tc.replicas, now)
		if got.Version != "0.2" || got.Voters != tc.voters || got.Reporting != tc.answered {
			t.Errorf("%s: viewHealth = %+v", tc.name, got)
		}
		var reporting []bool
		for _, r := range got.Replicas {
			reporting = append(reporting, r.Reporting)
		}
		if !reflect.DeepEqual(reporting, tc.reporting) {
			t.Errorf("%s: reporting = %v, want %v", tc.name, reporting, tc.reporting)
		}
	}
	held := viewHealth(controlstore.Version{Major: 0, Minor: 2}, &backup.Hold{Since: now, Reason: backup.HoldReasonRestore}, []replicaView{voter("a", ago(0))}, now)
	b, err := json.Marshal(held)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"hold":{"since":"2027-01-04T10:00:00Z","reason":"restore"}`) {
		t.Errorf("the health lacks the restore hold: %s", b)
	}
	for _, secret := range []string{"10.0.0.1", "sha256:", "41"} {
		if strings.Contains(string(b), secret) {
			t.Errorf("a viewer's answer holds %q: %s", secret, b)
		}
	}
}

// TestViewFinalize: versions read as MAJOR.MINOR, and an unset target,
// time or report is absent rather than a zero value.
func TestViewFinalize(t *testing.T) {
	at := time.Date(2027, 1, 4, 10, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name string
		in   controlstore.FinalizeStatus
		want string
	}{
		{
			"nothing to finalize",
			controlstore.FinalizeStatus{Version: controlstore.Version{Minor: 2}, Blockers: []string{"no replica reports the release after 0.2"}, Replicas: []controlstore.ReplicaFinalize{{ServerID: "a"}}},
			`{"version":"0.2","replicas":[{"serverId":"a","reported":false}],"ready":false,"blockers":["no replica reports the release after 0.2"]}`,
		},
		{
			"ready",
			controlstore.FinalizeStatus{
				Version: controlstore.Version{Minor: 2}, Target: controlstore.Version{Minor: 3}, Ready: true,
				LastAdvance: &controlstore.VersionAdvance{Index: 9, From: controlstore.Version{Minor: 1}, To: controlstore.Version{Minor: 2}, At: at},
				SoakStart:   at, SoakEnds: at.Add(time.Hour), HeldSince: at.Add(time.Hour), FinalizesAt: at.Add(2 * time.Hour),
				Replicas: []controlstore.ReplicaFinalize{{ServerID: "a", BinaryVersion: "0.3.0", SnapshotIndex: 12, Reported: true}},
			},
			`{"version":"0.2","target":"0.3","lastAdvance":{"index":9,"from":"0.1","to":"0.2","at":"2027-01-04T10:00:00Z"},` +
				`"replicas":[{"serverId":"a","reported":true,"binaryVersion":"0.3.0","snapshotIndex":12}],` +
				`"soakStart":"2027-01-04T10:00:00Z","soakEnds":"2027-01-04T11:00:00Z","heldSince":"2027-01-04T11:00:00Z","finalizesAt":"2027-01-04T12:00:00Z","ready":true,"blockers":[]}`,
		},
		{
			"relays, one of which has not reported",
			controlstore.FinalizeStatus{
				Version: controlstore.Version{Minor: 7}, Blockers: []string{"relay c has not reported"},
				Replicas: []controlstore.ReplicaFinalize{{ServerID: "a", BinaryVersion: "0.8.0", Reported: true}},
				Relays:   []controlstore.RelayFinalize{{ServerID: "b", BinaryVersion: "0.8.0", Reported: true}, {ServerID: "c"}},
			},
			`{"version":"0.7","replicas":[{"serverId":"a","reported":true,"binaryVersion":"0.8.0"}],` +
				`"relays":[{"serverId":"b","reported":true,"binaryVersion":"0.8.0"},{"serverId":"c","reported":false}],"ready":false,"blockers":["relay c has not reported"]}`,
		},
	} {
		b, err := json.Marshal(viewFinalize(tc.in))
		if err != nil {
			t.Fatal(err)
		}
		if string(b) != tc.want {
			t.Errorf("%s: viewFinalize = %s\nwant %s", tc.name, b, tc.want)
		}
	}
}
