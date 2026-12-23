// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package backup

import (
	"math"
	"slices"
	"strings"
	"testing"
)

// TestRetiredKey: retirement records are found under their prefix and sort
// by the storeEpoch they retire, whatever its number of digits.
func TestRetiredKey(t *testing.T) {
	epochs := []uint64{0, 9, 10, 1_798_761_600_000_000_000, 1_798_761_600_000_000_001, 11_000_000_000_000_000_000, math.MaxUint64}
	keys := make([]string, len(epochs))
	for i, e := range epochs {
		keys[i] = RetiredKey(e)
		if !strings.HasPrefix(keys[i], PrefixRetired) || len(keys[i]) != len(keys[0]) {
			t.Errorf("RetiredKey(%d) = %q", e, keys[i])
		}
	}
	if !slices.IsSorted(keys) || len(slices.Compact(keys)) != len(epochs) {
		t.Errorf("the keys do not sort by epoch: %q", keys)
	}
}
