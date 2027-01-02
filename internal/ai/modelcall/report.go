// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package modelcall

import (
	"errors"
	"fmt"
	"net/http"
	"slices"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/errcode"
)

// Report hears what becomes of the candidates and the attempts of a call, as it
// happens: the one place from which model routing and Provider Fallback are
// counted (docs/architecture/10-observability.md "AI metrics"). It is called on
// the goroutine of the call, and never blocks.
type Report interface {
	// Skipped takes a candidate that call passes over because its condition has
	// failed with err. One whose condition is false is not reported, nor is one that
	// is cooling or whose breaker is open.
	Skipped(call *Call, c *Candidate, err error)
	// Unfit takes a candidate that call passes over because its dialect cannot express
	// the request, the API of that does not go with its model or its provider does not run
	// the guardrail that the client names, for which err is a dialect.Refusal. It hears of
	// each once, as its turn comes, and so of none whose turn never does.
	Unfit(call *Call, c *Candidate, err error)
	// Failed takes each attempt that has ended with a Failure, retries of one
	// candidate included. Its Settlement is SettlementFailed for one that never
	// reached the provider or got an error status. One that the Node has cut short is
	// SettlementInterrupted here, and SettlementAbandoned from the moment on in which
	// another attempt follows it.
	Failed(a *Attempt)
	// Fallback takes a Provider Fallback as the attempt to begins, at a candidate
	// other than that of from, the failed attempt before it. Another try at the
	// same candidate is none, and neither is a failure that no attempt at another
	// candidate follows.
	Fallback(from, to *Attempt)
}

// Routed says how many of the Candidates are eligible, which are those without a
// condition and those whose condition is true, and who hears what becomes of them:
// nil for nobody. A Router calls it once, in Route.
func (c *Call) Routed(eligible int, r Report) { c.eligible, c.report = eligible, r }

// Unfit takes an error of dialect.Request.Call for the candidate that Next has
// returned. It reports whether that candidate cannot take the request, with its dialect or
// its model, for which err is a dialect.Refusal: nothing goes to it then, so no attempt
// begins, the Report hears of it, and the Forwarder asks Next for another one, which may.
// Any other error is about no candidate, and ends the call.
func (c *Call) Unfit(to *Candidate, err error) bool {
	var refusal *dialect.Refusal
	if !errors.As(err, &refusal) {
		return false
	}
	if c.unfit = append(c.unfit, to); len(c.unfit) == 1 {
		c.misfit = fmt.Errorf("candidate %s: %w", to.Name, err)
	}
	if c.report != nil {
		c.report.Unfit(c, to, err)
	}
	return true
}

// Misfit reports whether Unfit has found that the dialect of the candidate cannot
// express the request.
func (c *Call) Misfit(to *Candidate) bool { return slices.Contains(c.unfit, to) }

// PolicyRefusal returns the attempt whose refusal for the content policy of its
// provider the client gets where the call ends without an answer
// (docs/architecture/06-ai-llm-gateway.md "Provider Fallback"): the last one that
// was refused so, whatever became of the candidates after it, and nil without one,
// or where the last attempt was one that its provider calls invalid. The client
// gets RZ-AI-012 for a refusal that came with an error status (Exhausted). One that
// came as an answer without any content, whose Stop is dialect.StopPolicy, it gets
// as the provider gave it, so the Forwarder keeps that answer until the call ends.
func (c *Call) PolicyRefusal() *Attempt {
	for _, a := range slices.Backward(c.attempts) {
		switch a.class() {
		case dialect.FailureInvalid:
			return nil
		case dialect.FailureContentPolicy:
			return a
		default:
		}
	}
	return nil
}

// class returns the class of the failure of a, and 0 for an attempt without one.
func (a *Attempt) class() dialect.FailureClass {
	if a.Failure == nil {
		return 0
	}
	return a.Failure.Class
}

// rejected returns the error of a call that ends without an answer because the
// request itself is refused, by a provider or by the dialects of all candidates
// that it could go to, and nil for any other end.
func (c *Call) rejected() *StatusError {
	if len(c.attempts) == 0 {
		if len(c.unfit) == 0 || len(c.unfit) < c.eligible {
			return nil
		}
		return &StatusError{Status: http.StatusBadRequest, Err: c.misfit}
	}
	says := func(code, what string, a *Attempt) *StatusError {
		return &StatusError{Status: http.StatusBadRequest, Err: errcode.Errorf(code, "AIProvider %s %s, with the status %d and the code %q",
			a.Candidate.Provider.Name, what, a.Failure.Status, a.Failure.Code)}
	}
	if last := c.attempts[len(c.attempts)-1]; last.class() == dialect.FailureInvalid {
		return says("RZ-AI-011", "calls the request invalid", last)
	}
	if a := c.PolicyRefusal(); a != nil {
		return says("RZ-AI-012", "refuses the request for its content policy", a)
	}
	if c.overlong() {
		return says("RZ-AI-011", "finds the prompt too long", c.attempts[len(c.attempts)-1])
	}
	return nil
}

// overlong reports whether the prompt was too long for every candidate that got an
// attempt, by the last one at each. The attempts at a candidate follow each other.
func (c *Call) overlong() bool {
	for i, a := range c.attempts {
		last := i+1 == len(c.attempts) || c.attempts[i+1].Candidate != a.Candidate
		if last && a.class() != dialect.FailureContextWindow {
			return false
		}
	}
	return true
}
