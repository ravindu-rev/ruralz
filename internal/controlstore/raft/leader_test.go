// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package raft

import (
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// TestSuccessor checks who the attempts of a leadership transfer go to: raft picks for
// the first one while every voter is in contact, and whenever none is. The
// leader names the voter of any other attempt, among those in contact each in
// its turn, the one heard from last first.
func TestSuccessor(t *testing.T) {
	// heard returns voters that were last heard from so long after testStart,
	// away ones never.
	const away = -1
	heard := func(after ...time.Duration) []voter {
		var out []voter
		for i, d := range after {
			v := voter{Member: controlstore.Member{ServerID: controlstore.ServerID("abc"[i : i+1]), Voter: true}}
			if d != away {
				v.heard = testStart.Add(d)
			}
			out = append(out, v)
		}
		return out
	}
	const raftPicks = ""
	for _, tt := range []struct {
		name   string
		voters []voter
		// want are the voters of the attempts, one after the other.
		want []controlstore.ServerID
	}{
		{"every voter is in contact", heard(1, 3, 2), []controlstore.ServerID{raftPicks, "b", "c", "a", "b"}},
		{"one is away", heard(away, 1, 2), []controlstore.ServerID{"c", "b", "c", "b"}},
		{"one is left", heard(away, 1, away), []controlstore.ServerID{"b", "b"}},
		{"nobody is in contact", heard(away, away), []controlstore.ServerID{raftPicks, raftPicks}},
		{"the only other voter", heard(1), []controlstore.ServerID{raftPicks, "a", "a"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			named := map[controlstore.ServerID]int{}
			for i, want := range tt.want {
				got, ok := successor(tt.voters, named, i == 0)
				if got.ServerID != want || ok != (want != raftPicks) {
					t.Fatalf("attempt %d goes to %q, %v, want %q", i+1, got.ServerID, ok, want)
				}
				named[got.ServerID]++
			}
		})
	}
}
