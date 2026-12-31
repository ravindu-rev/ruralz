// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package statestore

import (
	"math"
	"testing"
	"time"
)

// TestClocksAgree: the clocks of a Node and of the State Store may be 60 s
// apart either way, and whatever number a server names, none beyond that
// agrees.
func TestClocksAgree(t *testing.T) {
	node := time.Date(2026, 9, 26, 12, 0, 0, 0, time.UTC)
	ms, skew := node.UnixMilli(), ClockSkew.Milliseconds()
	for _, tc := range []struct {
		name   string
		server int64
		want   bool
	}{
		{"equal", ms, true},
		{"60 s ahead", ms + skew, true},
		{"60 s behind", ms - skew, true},
		{"further ahead", ms + skew + 1, false},
		{"further behind", ms - skew - 1, false},
		{"zero", 0, false},
		{"the least number", math.MinInt64, false},
		{"the greatest number", math.MaxInt64, false},
		{"as far off as numbers go", ms + math.MinInt64, false},
	} {
		if got := ClocksAgree(node, tc.server); got != tc.want {
			t.Errorf("%s: ClocksAgree(%d, %d) = %v, want %v", tc.name, ms, tc.server, got, tc.want)
		}
	}
}

// TestTimely: the time beside an entry is at most 60 s from the sealed one, and
// neither is further than that ahead of the State Store's clock. No number
// beside an entry overflows its way past the check.
func TestTimely(t *testing.T) {
	const sealed, skew = int64(1_790_000_000_000), int64(60_000)
	for _, tc := range []struct {
		name           string
		stored, server int64
		want           bool
	}{
		{"the same instant", sealed, sealed, true},
		{"60 s later", sealed + skew, sealed + skew, true},
		{"60 s earlier", sealed - skew, sealed, true},
		{"60 s later, as the server's clock was behind", sealed + skew, sealed, true},
		{"more than 60 s later", sealed + skew + 1, sealed + time.Hour.Milliseconds(), false},
		{"more than 60 s earlier", sealed - skew - 1, sealed, false},
		{"stored ahead of the server", sealed + 30_000, sealed - 30_001, false},
		{"sealed ahead of the server", sealed - 30_000, sealed - skew - 1, false},
		{"both 60 s ahead of the server", sealed, sealed - skew, true},
		{"zero", 0, sealed, false},
		{"the least number", math.MinInt64, sealed, false},
		{"the greatest number", math.MaxInt64, sealed, false},
		{"as far off as numbers go", sealed + math.MinInt64, sealed, false},
	} {
		if got := Timely(sealed, tc.stored, tc.server); got != tc.want {
			t.Errorf("%s: Timely(%d, %d, %d) = %v, want %v", tc.name, sealed, tc.stored, tc.server, got, tc.want)
		}
	}
}
