// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package fleet

import (
	"bytes"
	"slices"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// TestMostRun picks the Revision most connected Nodes run, the Cluster's
// last one of two that as many do.
func TestMostRun(t *testing.T) {
	low, high := controlstore.Sum([]byte("a")), controlstore.Sum([]byte("b"))
	if bytes.Compare(low[:], high[:]) > 0 {
		low, high = high, low
	}
	on := func(d controlstore.Digest, connected bool) *NodeStatus {
		return &NodeStatus{ActiveDigest: d, Connected: connected}
	}
	for _, tt := range []struct {
		name   string
		nodes  []*NodeStatus
		prefer controlstore.Digest
		want   controlstore.Digest
		on     int
	}{
		{name: "nobody", prefer: low},
		{name: "nobody runs any", nodes: []*NodeStatus{on(controlstore.Digest{}, true)}, prefer: low},
		{name: "gone ones", nodes: []*NodeStatus{on(low, false), on(low, false), on(high, true)}, want: high, on: 1},
		{name: "the most", nodes: []*NodeStatus{on(low, true), on(high, true), on(low, true)}, prefer: high, want: low, on: 2},
		{name: "a tie, preferred", nodes: []*NodeStatus{on(low, true), on(high, true)}, prefer: high, want: high, on: 1},
		{name: "a tie, the lower", nodes: []*NodeStatus{on(high, true), on(low, true)}, want: low, on: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if d, n := MostRun(slices.Values(tt.nodes), tt.prefer); d != tt.want || n != tt.on {
				t.Errorf("MostRun = %s, %d, want %s, %d", d, n, tt.want, tt.on)
			}
		})
	}
}
