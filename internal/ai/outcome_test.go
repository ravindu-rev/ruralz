// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package ai

import "testing"

func TestOutcomeCharge(t *testing.T) {
	const reserved = 6096 // E = 2,000 and C = 4,096
	for _, tt := range []struct {
		name string
		o    Outcome
		used int64
		want int64
	}{
		{"an attempt that reported its usage costs that usage", OutcomeReported, 2512, 2512},
		{"a reported usage may pass what was reserved", OutcomeReported, 6136, 6136},
		{"a reported usage of nothing costs nothing", OutcomeReported, 0, 0},
		{"an attempt that lost its usage costs what was reserved", OutcomeUsageLost, 0, reserved},
		{"a smaller partial usage changes nothing", OutcomeUsageLost, 2040, reserved},
		{"a larger partial usage takes the place of what was reserved", OutcomeUsageLost, 7000, 7000},
		{"an attempt that got an error status or was never sent costs nothing", OutcomeUnserved, 2000, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.o.Charge(reserved, tt.used); got != tt.want {
				t.Errorf("Charge(%d, %d) = %d, want %d", reserved, tt.used, got, tt.want)
			}
		})
	}
}
