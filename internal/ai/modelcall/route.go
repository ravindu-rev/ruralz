// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package modelcall

import (
	"net/http"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/expr"
)

// Router chooses the candidates of one AIModel for every request that names it:
// the seam between the Forwarder, which makes the attempts, and model routing
// with Provider Fallback, which says at whom
// (docs/architecture/06-ai-llm-gateway.md "Model routing"). One Router serves
// any number of requests at once. What it knows of a candidate, a cooldown or a
// time to first token, stays on the Node.
type Router interface {
	// Route starts the routing of one call, in onRoute: it evaluates the
	// condition of each candidate in q.Call.Candidates once, a runtime error
	// leaving the candidate out, and orders those that remain. It keeps nothing
	// of q beyond the last call of the Routing.
	Route(q Query) Routing
}

// Query is what a Router is asked with.
type Query struct {
	// Call is the call, with its Model, E, C and Candidates.
	Call *Call
	// Vars are the variables that a condition reads, ai and region among them.
	Vars *expr.Vars
	// Open reports a candidate whose circuit breaker lets nothing through at
	// this moment. nil reports none.
	Open func(*Candidate) bool
}

// Routing is the order of the candidates for one call. The Forwarder asks it
// from the goroutine of the call, one question at a time:
//
//	for c := routing.Next(); c != nil; c = routing.Next() {
//		for {
//			a := call.Begin(c, now)
//			// The attempt runs. It is committed, or it ends with a Failure.
//			if a.Failure == nil {
//				routing.Served(a)
//				return
//			}
//			verdict := routing.Failed(a)
//			if verdict == Fail {
//				return // the client gets the failure
//			}
//			if verdict != Retry || !call.Another() || !retries(a) {
//				break
//			}
//		}
//	}
//	// No candidate is left: the client gets call.Exhausted().
type Routing interface {
	// Next returns the candidate of the next attempt, and nil where none is left
	// or Call.Another says that no attempt is. It skips a candidate whose breaker
	// is open or that is cooling, and never returns one a second time.
	Next() *Candidate
	// Failed takes the attempt that has just ended with a Failure, once for each
	// such attempt, retries included. It cools the candidate where the failure is
	// one that does, and says what may follow.
	Failed(a *Attempt) Verdict
	// Served takes the attempt whose answer is about to be committed. Its time to
	// first token is the time from Started to FirstContent.
	Served(a *Attempt)
}

// Verdict is what may follow a failed attempt.
type Verdict uint8

// The verdicts.
const (
	// Fail ends the call: the client gets the failure, whatever candidates are
	// left.
	Fail Verdict = iota
	// Fallback asks the next candidate.
	Fallback
	// Retry tries the same candidate again if the retries of the Upstream and its
	// retryOn allow it, and asks the next candidate otherwise.
	Retry
)

// String returns the verdict in a word.
func (v Verdict) String() string {
	switch v {
	case Fail:
		return "fail"
	case Fallback:
		return "fallback"
	case Retry:
		return "retry"
	default:
		return "unknown"
	}
}

// StatusError is an error of a call with the status that the client gets, for a
// code that the registry gives no single one.
type StatusError struct {
	Status int
	Err    error
}

// Error returns what the cause says.
func (e *StatusError) Error() string { return e.Err.Error() }

// Unwrap returns the cause, which has the code.
func (e *StatusError) Unwrap() error { return e.Err }

// Exhausted returns why the call ends without an answer where Next has no
// candidate for it: RZ-AI-004 with 503 if no attempt was made, and RZ-AI-005
// after one, with 503 if every attempt failed for a rate limit and 502
// otherwise (docs/architecture/06-ai-llm-gateway.md "RZ-AI error codes").
func (c *Call) Exhausted() *StatusError {
	if len(c.attempts) == 0 {
		return &StatusError{http.StatusServiceUnavailable, errcode.Errorf("RZ-AI-004", "no candidate of AIModel %s is eligible", c.model.Name)}
	}
	for _, a := range c.attempts {
		if !a.Failure.RateLimited() {
			return &StatusError{http.StatusBadGateway, errcode.Errorf("RZ-AI-005", "%d attempts failed at AIModel %s", len(c.attempts), c.model.Name)}
		}
	}
	return &StatusError{http.StatusServiceUnavailable, errcode.Errorf("RZ-AI-005", "a rate limit ended all %d attempts at AIModel %s", len(c.attempts), c.model.Name)}
}
