// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rollout

import (
	"math"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

func TestJudge(t *testing.T) {
	type c = fleet.Counters
	base := func(requests, errors uint64) fleet.Baseline {
		return fleet.Baseline{Requests: requests, ServerErrors: errors, From: fleet.BaselinePrevious}
	}
	tests := []struct {
		name     string
		counters []c
		base     fleet.Baseline
		want     fleet.GateOutcome
		reason   string
	}{
		{"no Node", nil, base(1000, 0), fleet.GateThin, "served 0 of the 200"},
		{"199 requests are thin", []c{{Requests: 100}, {Requests: 99}}, base(1000, 0), fleet.GateThin, "served 199 of the 200"},
		{"199 failing requests are thin", []c{{Requests: 100, ServerErrors: 100}, {Requests: 99, ServerErrors: 99}}, base(1000, 0), fleet.GateThin, "served 199"},
		{"200 requests are enough", []c{{Requests: 100}, {Requests: 100}}, base(1000, 0), fleet.GatePassed, ""},
		{"exactly one point above the baseline passes", []c{{Requests: 10000, ServerErrors: 150}, {Requests: 10000, ServerErrors: 150}}, base(200, 1), fleet.GatePassed, ""},
		{"a request more fails", []c{{Requests: 10000, ServerErrors: 151}, {Requests: 10000, ServerErrors: 151}}, base(200, 1), fleet.GateFailed, "1.51% is more than 1 percentage point above the baseline of 0.50%"},
		{"without a baseline one percent passes", []c{{Requests: 100, ServerErrors: 1}, {Requests: 100, ServerErrors: 1}}, fleet.Baseline{}, fleet.GatePassed, ""},
		{"without a baseline two percent fail", []c{{Requests: 100, ServerErrors: 2}, {Requests: 100, ServerErrors: 2}}, fleet.Baseline{}, fleet.GateFailed, "baseline of 0%"},
		{"one Node decides its own gate", []c{{Requests: 200, ServerErrors: 100}}, base(1000, 0), fleet.GateFailed, "50.00%"},
		{"one Node passes its own gate", []c{{Requests: 200}}, base(1000, 0), fleet.GatePassed, ""},
		{"one Node alone cannot fail a gate", []c{{Requests: 1000, ServerErrors: 900}, {Requests: 500}, {Requests: 500}}, base(1000, 0), fleet.GateThin, "Node n0 alone"},
		{"one Node alone cannot pass a gate", []c{{Requests: 1 << 50}, {Requests: 100, ServerErrors: 50}, {Requests: 100, ServerErrors: 50}}, base(1000, 0), fleet.GateThin, "Node n0 alone"},
		{"the only Node with requests decides nothing", []c{{Requests: 5000}, {}}, base(1000, 0), fleet.GateThin, "Node n0 alone"},
		{"two failing Nodes fail a gate", []c{{Requests: 500, ServerErrors: 100}, {Requests: 500, ServerErrors: 100}, {Requests: 500}}, base(1000, 0), fleet.GateFailed, ""},
		{"more errors than requests count as every request", []c{{Requests: 100, ServerErrors: math.MaxUint64}, {Requests: 100, ServerErrors: math.MaxUint64}}, base(1000, 0), fleet.GateFailed, "100.00%"},
		{"the largest counts do not overflow", []c{{Requests: math.MaxUint64}, {Requests: math.MaxUint64}, {Requests: math.MaxUint64, ServerErrors: math.MaxUint64 / 200}}, base(math.MaxUint64, math.MaxUint64/100), fleet.GatePassed, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			samples := make([]Sample, len(tt.counters))
			for i, k := range tt.counters {
				samples[i] = Sample{Node: "n" + string(rune('0'+i)), Counters: k}
			}
			got := Judge(samples, tt.base)
			if got.Outcome != tt.want || !strings.Contains(got.Reason, tt.reason) || (tt.reason == "" && tt.want == fleet.GatePassed && got.Reason != "") {
				t.Errorf("Judge() = %s %q, want %s with %q", got.Outcome, got.Reason, tt.want, tt.reason)
			}
		})
	}
}

func TestHolds(t *testing.T) {
	limit := 0.5
	most, least := v1alpha1.GateThreshold{Max: &limit}, v1alpha1.GateThreshold{Min: &limit}
	tests := []struct {
		name  string
		t     v1alpha1.GateThreshold
		value float64
		want  bool
	}{
		{"at most max", most, 0.5, true},
		{"above max", most, 0.50001, false},
		{"at least min", least, 0.5, true},
		{"below min", least, 0.4999, false},
		{"an infinite value is above max", most, math.Inf(1), false},
		{"an infinite value is above min", least, math.Inf(1), true},
		{"no number meets no threshold", most, math.NaN(), false},
		{"a threshold without a bound holds nothing", v1alpha1.GateThreshold{}, 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Holds(tt.t, tt.value); got != tt.want {
				t.Errorf("Holds(%v) = %v, want %v", tt.value, got, tt.want)
			}
		})
	}
}
