// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package price

import (
	"errors"
	"testing"

	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestAmount: a budget is counted in millionths exactly as it is written,
// and one that is no decimal, is zero, holds a seventh decimal or passes
// the integer range of a Bundle is refused with its reason.
func TestAmount(t *testing.T) {
	tests := []struct {
		in   v1alpha1.Decimal
		want Micros
		err  error
	}{
		{"250.00", 250_000_000, nil},
		{"1", 1_000_000, nil},
		{"0.000001", 1, nil},
		{"007.5", 7_500_000, nil},
		{"9007199254.740991", MaxAmount, nil},
		{"000000000000000000000000001.0", 1_000_000, nil},
		{"9007199254.740992", 0, errRange},
		{"99999999999999999999999999", 0, errRange},
		{"0", 0, errZero},
		{"0.000000", 0, errZero},
		{"0.0000001", 0, errDecimals},
		{"1.0000000", 0, errDecimals},
		{"", 0, errForm},
		{".5", 0, errForm},
		{"5.", 0, errForm},
		{"-1", 0, errForm},
		{"1e3", 0, errForm},
		{"1.2.3", 0, errForm},
		{" 1", 0, errForm},
	}
	for _, tt := range tests {
		got, err := Amount(tt.in)
		if got != tt.want || !errors.Is(err, tt.err) {
			t.Errorf("Amount(%q) = %d, %v; want %d, %v", tt.in, got, err, tt.want, tt.err)
		}
	}
}
