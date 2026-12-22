// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rest

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/control/backup"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/controlstoretest"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// liveNodes is what Nodes report in a test.
type liveNodes []fleet.NodeStatus

func (l liveNodes) Node(id string) (fleet.NodeStatus, bool) {
	i := slices.IndexFunc(l, func(n fleet.NodeStatus) bool { return n.NodeID == id })
	if i < 0 {
		return fleet.NodeStatus{}, false
	}
	return l[i], true
}

func (l liveNodes) Nodes(cluster string) []fleet.NodeStatus {
	var out []fleet.NodeStatus
	for _, n := range l {
		if cluster == "" || n.Cluster == cluster {
			out = append(out, n)
		}
	}
	return out
}

func (liveNodes) Steady() time.Time        { return time.Time{} }
func (liveNodes) Changed() <-chan struct{} { return nil }

// TestHoldShowsWhatNodesRun: the restore hold names, for each Cluster, the
// digest it adopts, the active digests of its connected Nodes with that one
// first, whether Ruralz Control holds each Revision, and the Nodes that run
// none; it keeps a defined Cluster no Node reports from, and one that Nodes
// report from before its definition was applied again. Of two digests as
// many Nodes run, the Cluster adopts its last complete Rollout's.
func TestHoldShowsWhatNodesRun(t *testing.T) {
	at := time.Date(2027, 1, 4, 10, 0, 0, 0, time.UTC)
	st := controlstoretest.New(clocktest.New(at))
	recorded, other, unknown := controlstore.Sum([]byte("recorded")), controlstore.Sum([]byte("other")), controlstore.Sum([]byte("unknown"))
	propose := func(ops ...controlstore.Op) {
		t.Helper()
		if _, err := st.Propose(t.Context(), controlstore.Proposal{Ops: ops}); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"prod-west", "prod-east", "prod-tie"} {
		b, err := json.Marshal(fleet.Cluster{Name: name, Spec: v1alpha1.ClusterSpec{Environment: "prod"}, At: at})
		if err != nil {
			t.Fatal(err)
		}
		propose(controlstore.Put{Bucket: fleet.BucketClusters, Key: name, Value: b})
	}
	meta, err := json.Marshal(fleet.RevisionMeta{})
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []controlstore.Digest{recorded, other} {
		propose(controlstore.RecordRevision{Revision: controlstore.RevisionRecord{Environment: "prod", Digest: d, Meta: meta, RecordedAt: at}})
	}
	higher, lower := recorded, other
	if higher.String() < lower.String() {
		higher, lower = lower, higher
	}
	last, err := json.Marshal(fleet.Rollout{ID: "01JZ00000000000000000000R1", Cluster: "prod-tie", Environment: "prod", Digest: higher, State: fleet.RolloutComplete})
	if err != nil {
		t.Fatal(err)
	}
	propose(controlstore.Put{Bucket: fleet.BucketRollouts, Key: fleet.Key("prod-tie", "01JZ00000000000000000000R1"), Value: last})
	node := func(id, cluster string, d controlstore.Digest, connected bool) fleet.NodeStatus {
		return fleet.NodeStatus{NodeID: id, Cluster: cluster, ActiveDigest: d, Connected: connected}
	}
	live := liveNodes{
		node("01JZ0000000000000000000001", "prod-east", other, true),
		node("01JZ0000000000000000000002", "prod-east", recorded, true),
		node("01JZ0000000000000000000003", "prod-east", recorded, true),
		node("01JZ0000000000000000000004", "prod-east", unknown, true),
		node("01JZ0000000000000000000005", "prod-east", controlstore.Digest{}, true),
		node("01JZ0000000000000000000006", "prod-east", other, false),
		node("01JZ0000000000000000000007", "lab", recorded, true),
		node("01JZ0000000000000000000008", "prod-tie", lower, true),
		node("01JZ0000000000000000000009", "prod-tie", higher, true),
	}
	s := &Server{o: Options{Live: live}}
	hold := backup.Hold{Since: at, Reason: backup.HoldReasonRestore}
	show := func() string {
		t.Helper()
		var got *holdView
		var holdErr error
		if err := st.View(func(v controlstore.View) { got, holdErr = s.holdOf(v, hold) }); err != nil || holdErr != nil {
			t.Fatal(err, holdErr)
		}
		b, err := json.Marshal(got)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	tie := []string{other.String(), unknown.String()}
	slices.Sort(tie)
	reported := func(d string, nodes, held string) string {
		return `{"digest":"` + d + `","nodes":` + nodes + `,"recorded":` + held + `}`
	}
	held := map[string]string{other.String(): "true", unknown.String(): "false"}
	want := `{"since":"2027-01-04T10:00:00Z","reason":"restore","clusters":[` +
		`{"cluster":"lab","adopted":"` + recorded.String() + `","reported":[` + reported(recorded.String(), "1", "false") + `],"idle":0},` +
		`{"cluster":"prod-east","environment":"prod","adopted":"` + recorded.String() + `","reported":[` + reported(recorded.String(), "2", "true") + `,` +
		reported(tie[0], "1", held[tie[0]]) + `,` + reported(tie[1], "1", held[tie[1]]) + `],"idle":1},` +
		`{"cluster":"prod-tie","environment":"prod","adopted":"` + higher.String() + `","reported":[` +
		reported(higher.String(), "1", "true") + `,` + reported(lower.String(), "1", "true") + `],"idle":0},` +
		`{"cluster":"prod-west","environment":"prod","reported":[],"idle":0}]}`
	if got := show(); got != want {
		t.Errorf("the hold shows\n%s\nwant\n%s", got, want)
	}
	s.o.Live = nil
	want = `{"since":"2027-01-04T10:00:00Z","reason":"restore","clusters":[` +
		`{"cluster":"prod-east","environment":"prod","reported":[],"idle":0},` +
		`{"cluster":"prod-tie","environment":"prod","reported":[],"idle":0},` +
		`{"cluster":"prod-west","environment":"prod","reported":[],"idle":0}]}`
	if got := show(); got != want {
		t.Errorf("without reports the hold shows\n%s\nwant\n%s", got, want)
	}
}
