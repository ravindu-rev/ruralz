// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rollout

import (
	"fmt"
	"math/bits"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Bounds of the gates, every one a target
// (docs/architecture/04-control-plane-and-gitops.md "Rollout plan, batches
// and gates").
const (
	// MinSample is how many requests a gate needs to judge a 5xx ratio.
	MinSample = 200
	// RatioMargin is how many percentage points the 5xx ratio may lie above
	// the baseline.
	RatioMargin = 1
	// maxNodeRequests caps what one Node's counters weigh, so a hostile
	// count can neither overflow a sum nor drown every other Node's.
	maxNodeRequests = 1 << 40
)

// Sample is what one Node counted since it activated a Rollout's Revision.
type Sample struct {
	Node string
	fleet.Counters
}

// Judgment is what the counters of a batch's Nodes say.
type Judgment struct {
	fleet.Counters
	Outcome fleet.GateOutcome
	Reason  string
}

// Judge compares the 5xx ratio of a batch's Nodes with a baseline: passed
// at most RatioMargin percentage points above it, failed beyond, and thin
// with fewer than MinSample requests or when leaving out one of several
// Nodes changes the answer, as no single Node's counters decide a
// multi-Node gate.
func Judge(samples []Sample, base fleet.Baseline) Judgment {
	var j Judgment
	kept := make([]Sample, len(samples))
	for i, s := range samples {
		s.Counters = clamp(s.Counters)
		kept[i] = s
		add(&j.Counters, s.Counters)
	}
	if j.Requests < MinSample {
		j.Outcome = fleet.GateThin
		j.Reason = fmt.Sprintf("its Nodes served %d of the %d requests a gate needs", j.Requests, MinSample)
		return j
	}
	above := exceeds(j.Counters, base)
	for _, s := range kept {
		if len(kept) == 1 {
			break
		}
		rest := fleet.Counters{Requests: j.Requests - s.Requests, ServerErrors: j.ServerErrors - s.ServerErrors}
		if rest.Requests == 0 || exceeds(rest, base) != above {
			j.Outcome = fleet.GateThin
			j.Reason = fmt.Sprintf("the counters of Node %s alone decide its 5xx ratio of %s", s.Node, percent(j.ServerErrors, j.Requests))
			return j
		}
	}
	if above {
		j.Outcome = fleet.GateFailed
		j.Reason = fmt.Sprintf("its 5xx ratio of %s is more than %d percentage point above the baseline of %s",
			percent(j.ServerErrors, j.Requests), RatioMargin, percent(base.ServerErrors, base.Requests))
		return j
	}
	j.Outcome = fleet.GatePassed
	return j
}

// clamp bounds one Node's counters: no more errors than requests, and
// requests above maxNodeRequests scaled down with their ratio kept.
func clamp(c fleet.Counters) fleet.Counters {
	c.ServerErrors = min(c.ServerErrors, c.Requests)
	c.Rejections = min(c.Rejections, c.Requests)
	if c.Requests > maxNodeRequests {
		c.ServerErrors = scale(c.ServerErrors, c.Requests)
		c.Rejections = scale(c.Rejections, c.Requests)
		c.Requests = maxNodeRequests
	}
	return c
}

// scale returns part of maxNodeRequests in the ratio of part to whole,
// which part never exceeds.
func scale(part, whole uint64) uint64 {
	hi, lo := bits.Mul64(part, maxNodeRequests)
	q, _ := bits.Div64(hi, lo, whole)
	return q
}

// add adds c to sum.
func add(sum *fleet.Counters, c fleet.Counters) {
	sum.Requests += c.Requests
	sum.ServerErrors += c.ServerErrors
	sum.Rejections += c.Rejections
}

// exceeds reports whether the 5xx ratio of c lies more than RatioMargin
// percentage points above that of base, zero without a request. It
// compares errors/requests - baseErrors/baseRequests > 1/100 in integers,
// multiplied out, so a ratio at the very limit always passes.
func exceeds(c fleet.Counters, base fleet.Baseline) bool {
	b := clamp(fleet.Counters{Requests: base.Requests, ServerErrors: base.ServerErrors})
	if b.Requests == 0 {
		b.Requests = 1
	}
	lh, ll := bits.Mul64(100*c.ServerErrors, b.Requests)
	rh, rl := bits.Mul64(c.Requests, RatioMargin*b.Requests+100*b.ServerErrors)
	return lh > rh || (lh == rh && ll > rl)
}

// percent formats part of whole as a percentage.
func percent(part, whole uint64) string {
	if whole == 0 {
		return "0%"
	}
	return fmt.Sprintf("%.2f%%", 100*float64(part)/float64(whole))
}

// Holds reports whether a value meets the threshold of an external gate:
// at most its max, or at least its min.
func Holds(t v1alpha1.GateThreshold, value float64) bool {
	if t.Max != nil {
		return value <= *t.Max
	}
	return t.Min != nil && value >= *t.Min
}

// Reading is what the queries of one external gate returned since the gate
// window under way opened.
type Reading struct {
	// Name is the gate's.
	Name string
	// Value is the last value, formatted as Prometheus does, and Holds
	// whether it met the threshold; Error says instead why the last query
	// returned none.
	Value string
	Holds bool
	Error string
	// At is when the last query ended.
	At time.Time
	// Broken is the first value of the window that did not meet the
	// threshold, empty while every value did: one is enough to fail the
	// gate.
	Broken string
}

// result returns the reading as a gate's result keeps it.
func (r Reading) result() fleet.GateValue {
	v := fleet.GateValue{Name: r.Name, Value: r.Value, Holds: r.Holds && r.Broken == "", Error: r.Error, At: r.At}
	if r.Broken != "" {
		v.Value, v.Error = r.Broken, ""
	}
	return v
}
