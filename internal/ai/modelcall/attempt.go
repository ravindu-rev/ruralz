// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package modelcall

import (
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/ai/price"
	"github.com/ravindu-rev/ruralz/internal/ai/usage"
)

// Attempt is one request to one candidate, a retry of the same candidate being
// another Attempt. The Forwarder begins it (Call.Begin), notes in it what comes
// back, and ends it once (End); everyone else only reads it.
type Attempt struct {
	Candidate *Candidate
	// Number counts the attempts of the call from 1.
	Number int
	// Started is when it was sent. FirstContent is when its first content event
	// came, or for an answer that is one document the first bytes of it, which a
	// provider sends once the model has written all: the blank lines that some send
	// before are none. It is zero for an attempt that never got any, and as long as a
	// stream that had to be committed without any goes on without. Ended is when it
	// was over.
	Started, FirstContent, Ended time.Time
	// Status is the HTTP status of the answer, and 0 where none came.
	Status int
	// Stop says why the answer ended, and Reason how the provider puts it.
	Stop   dialect.Stop
	Reason string
	// Failure says why the attempt gave the client no answer, and is nil for one
	// whose answer was committed, whatever became of it then. A refusal for the
	// content policy that came as an answer has one, even where the client gets that
	// answer in the end (Call.PolicyRefusal).
	Failure *Failure

	// Settlement says how the attempt ended for whoever pays, and is empty until
	// End. Usage is what the provider has reported, the partial usage of an
	// attempt that lost its final one included.
	Settlement usage.Settlement
	Usage      ai.Usage
	// Cost is what Usage costs, in the Currency of the provider's pricing. Without
	// a price for the model both are empty.
	Currency string
	Cost     price.Cost
	// Approximate says that a price was missing for a part of the usage, or that
	// no usage says all that the request may cost.
	Approximate bool
}

// Failure is why an attempt failed before anything was committed to the client:
// what the Forwarder tells the Routing that has chosen the candidate.
type Failure struct {
	// Class is the row of the fallback trigger matrix
	// (docs/architecture/06-ai-llm-gateway.md "Provider Fallback"). A refusal
	// for the content policy is one whether it came as an error status or as an
	// answer without any content.
	Class dialect.FailureClass
	// Status is that of the answer, or the one that an event of a stream states,
	// and 0 where there is none.
	Status int
	// Code is the word of the provider for the error, "" without one.
	Code string
	// Cooldown is how long from Attempt.Ended on the provider asks to be left
	// alone, and Stated whether it does: a rate limit or a spend cap for which it
	// says nothing cools the candidate for as long as the routing decides.
	Cooldown time.Duration
	Stated   bool
	// TimedOut says that the deadline of the attempt has ended it, whatever the class:
	// that of perTryTimeout, or an earlier one of the Upstream or of the Route.
	TimedOut bool
	// Err is the cause, for a log: errcode.CodeOf finds the code that the client
	// gets where no other candidate answers.
	Err error
}

// FailureOf returns the Failure of an answer that the dialect library has read as
// one, at the time now.
func FailureOf(f *dialect.Failure, now time.Time) *Failure {
	out := &Failure{Class: f.Class, Status: f.Status, Code: f.Code}
	out.Cooldown, out.Stated = f.Cooldown(now)
	return out
}

// RateLimited reports whether the provider has refused the attempt for a limit
// that ends by itself.
func (f *Failure) RateLimited() bool { return f != nil && f.Class == dialect.FailureRateLimit }

// End is how an attempt ended.
type End struct {
	// Settlement is how it is settled (docs/architecture/06-ai-llm-gateway.md
	// "Settlement"): SettlementAbandoned for one that Provider Fallback has
	// canceled after it reached the provider, SettlementFailed for one that
	// never did or got an error status.
	Settlement usage.Settlement
	// Usage is what the provider has reported by then, all of it or a part.
	Usage ai.Usage
	// OtherTools reports a request that offers a tool of the provider whose calls
	// no usage reports (dialect.Request.Approximate).
	OtherTools bool
	// Stop, Reason and Failure are those of the Attempt.
	Stop    dialect.Stop
	Reason  string
	Failure *Failure
}

// End ends the attempt at the time now and prices its usage. Only the first End
// counts.
func (a *Attempt) End(now time.Time, e End) {
	if a.Settlement != "" {
		return
	}
	a.Ended, a.Settlement, a.Usage = now, e.Settlement, e.Usage
	a.Stop, a.Reason, a.Failure = e.Stop, e.Reason, e.Failure
	if c := a.Candidate; c.Price != nil {
		a.Currency = c.Currency()
		a.Cost, a.Approximate = c.Price.Cost(e.Usage, e.OtherTools)
	}
}

// outcome returns the outcome by which a Token Budget is charged for a. One that
// nobody has ended may have cost all that was reserved.
func (a *Attempt) outcome() ai.Outcome {
	if a.Settlement == "" {
		return ai.OutcomeUsageLost
	}
	return a.Settlement.Outcome()
}

// Record returns the attempt as its usage record has it, and with its error class for
// the metrics. One that was given up before it was sent, as when its client left, has none.
func (a *Attempt) Record() usage.Attempt {
	out := usage.Attempt{
		Candidate: a.Candidate.Name, Provider: a.Candidate.Provider.Name, Model: a.Candidate.Model,
		Settlement: a.Settlement, Usage: a.Usage, Currency: a.Currency, Cost: a.Cost, Approximate: a.Approximate,
	}
	if class := a.class(); class != 0 && a.Settlement == usage.SettlementFailed {
		out.ErrorClass = class.String()
	}
	if a.Currency != "" {
		out.PricingVersion = a.Candidate.Provider.Prices.Version()
	}
	return out
}
