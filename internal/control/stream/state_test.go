// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package stream

import (
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/backup"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// TestClusterStateIsShared: the streams of a Cluster share one state while
// nothing it holds changes, and each change that matters to a Node makes
// another one.
func TestClusterStateIsShared(t *testing.T) {
	d := deploy(t, options{})
	first, second := d.revision(upstream("orders", "v1", 10)), d.revision(upstream("orders", "v2", 10))
	d.deliver(prod, first)
	var s states
	read := func(cluster string) (cs *clusterState) {
		t.Helper()
		var err error
		d.view(func(v controlstore.View) { cs, err = s.of(v, cluster) })
		if err != nil {
			t.Fatal(err)
		}
		return cs
	}
	before := read(prod)
	if before != read(prod) || !before.delivers || before.target == nil || before.target.signature == nil || before.trust == nil {
		t.Fatalf("the state is %+v", before)
	}
	d.node(prod)
	d.deliver(other, first)
	d.promote(other, first)
	d.put(fleet.BucketQuarantine, "n1", fleet.Quarantine{NodeID: "n1", Cluster: prod})
	if read(prod) != before {
		t.Error("a change that concerns no Node of the Cluster made another state")
	}
	changes := []struct {
		name  string
		make  func()
		holds func(cs *clusterState) bool
	}{
		{"an assignment and its delivery", func() { d.deliver(prod, second) }, func(cs *clusterState) bool { return cs.target.Digest == second }},
		{"a signature", func() { d.sign(second) }, func(cs *clusterState) bool { return cs.target.signature != before.target.signature }},
		{"a promotion", func() { d.promote(prod, second) }, func(cs *clusterState) bool { return cs.promotion != nil }},
		{"a Node count", func() {
			d.put(fleet.BucketNodeCounts, prod, fleet.NodeCount{Cluster: prod, Count: 7, At: d.clk.Now()})
		}, func(cs *clusterState) bool { return cs.count != nil && *cs.count == 7 }},
		{"a withheld Node count", func() { d.remove(fleet.BucketNodeCounts, prod) }, func(cs *clusterState) bool { return cs.count == nil }},
		{"the restore hold", func() {
			d.put(backup.BucketRecovery, backup.KeyHold, backup.Hold{Since: d.clk.Now(), Reason: backup.HoldReasonRestore})
		}, func(cs *clusterState) bool { return cs.hold }},
		{"the hold's end", func() { d.remove(backup.BucketRecovery, backup.KeyHold) }, func(cs *clusterState) bool { return !cs.hold }},
		{"an anchor set", func() { d.anchor(d.root, testStart().Add(time.Minute), testStart().Add(-time.Hour)) }, func(cs *clusterState) bool { return cs.trust != before.trust }},
	}
	last := before
	for _, c := range changes {
		c.make()
		cs := read(prod)
		if cs == last || !c.holds(cs) {
			t.Errorf("%s: the state is %+v", c.name, cs)
		}
		if again := read(prod); again != cs {
			t.Errorf("%s: another state without a change", c.name)
		}
		last = cs
	}
	if read(other).trust != last.trust {
		t.Error("two Clusters do not share the trust")
	}
	s.keep(map[string]bool{other: true})
	if len(s.clusters) != 1 || s.clusters[other] == nil {
		t.Errorf("%d states are kept, want the live Cluster's", len(s.clusters))
	}
}
