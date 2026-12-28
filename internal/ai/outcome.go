// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package ai

// Outcome is how an attempt at a provider ended, as far as it decides what
// a Token Budget is charged for it
// (docs/architecture/06-ai-llm-gateway.md "Settlement").
type Outcome uint8

const (
	// OutcomeUnserved is an attempt that never reached the provider, as
	// after a connect or TLS failure, or that the provider answered with an
	// error status. It is charged nothing.
	OutcomeUnserved Outcome = iota
	// OutcomeUsageLost is an attempt that reached the provider and ended
	// without its final usage, as after a timeout, a reset or a client that
	// left. The provider may bill all of it, so it is charged what was
	// reserved, or the partial usage read when that is larger.
	OutcomeUsageLost
	// OutcomeReported is an attempt whose final usage the provider
	// reported, whatever became of it. It is charged that usage.
	OutcomeReported
)

// Charge returns the tokens that a Token Budget which reserved tokens for
// the request is charged for an attempt that ended as o, having used the
// tokens the provider reported so far. A request is charged the sum over
// its attempts.
func (o Outcome) Charge(reserved, used int64) int64 {
	switch o {
	case OutcomeReported:
		return used
	case OutcomeUsageLost:
		return max(reserved, used)
	default:
		return 0
	}
}
