// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package fleet

import (
	"fmt"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// TestWriteBacks finds the user of a commit the Bundle editor made, and
// makes room for the next write-back by forgetting the oldest.
func TestWriteBacks(t *testing.T) {
	record := func(i int) controlstore.Op {
		w := WriteBack{Commit: fmt.Sprintf("%040x", WriteBacksKept-i), User: "alice", Environment: "prod", At: testTime().Add(time.Duration(i) * time.Second)}
		return put(t, BucketWriteBacks, w.Commit, w)
	}
	var ops []controlstore.Op
	for i := range WriteBacksKept - 1 {
		ops = append(ops, record(i))
	}
	s := newStore(t, ops...)
	view(t, s, func(v controlstore.View) {
		if stale, err := StaleWriteBacks(v); err != nil || stale != nil {
			t.Errorf("StaleWriteBacks with room left = %+v, %v", stale, err)
		}
		if w, ok, err := WriteBackOf(v, fmt.Sprintf("%040x", WriteBacksKept)); err != nil || !ok || w.User != "alice" || w.Environment != "prod" {
			t.Errorf("WriteBackOf = %+v, %t, %v", w, ok, err)
		}
		if _, ok, err := WriteBackOf(v, "c0ffee"); ok || err != nil {
			t.Errorf("WriteBackOf another commit = %t, %v", ok, err)
		}
	})
	if _, err := s.Propose(t.Context(), controlstore.Proposal{Ops: []controlstore.Op{record(WriteBacksKept - 1), record(WriteBacksKept)}}); err != nil {
		t.Fatal(err)
	}
	view(t, s, func(v controlstore.View) {
		stale, err := StaleWriteBacks(v)
		if err != nil || len(stale) != 2 {
			t.Fatalf("StaleWriteBacks one past the limit = %+v, %v, want the two oldest", stale, err)
		}
		for i, op := range stale {
			if d, ok := op.(controlstore.Delete); !ok || d.Bucket != BucketWriteBacks || d.Key != fmt.Sprintf("%040x", WriteBacksKept-i) {
				t.Errorf("stale op %d is %+v", i, op)
			}
		}
	})
}
