// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package modelcall

import (
	"net/http"
	"time"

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
	// leaving the candidate out, orders those that remain, and says so to the call
	// (Call.Routed). It keeps nothing of q beyond the last call of the Routing.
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
	// Report hears what becomes of the candidates and the attempts. nil is nobody.
	Report Report
}

// Routing is the order of the candidates for one call. The Forwarder asks it
// from the goroutine of the call, one question at a time:
//
//	for c := routing.Next(); c != nil; c = routing.Next() {
//		sent, err := request.Call(header, attemptAt(c))
//		switch {
//		case call.Unfit(c, err):
//			continue // its dialect cannot express the request, so nothing is sent
//		case err != nil:
//			return err
//		}
//		for {
//			a := call.Begin(c, now)
//			// The attempt runs. It is committed, or it ends with a Failure.
//			if a.Failure == nil {
//				routing.Served(a)
//				return // and Began(a) from the stream, if its first content is still to come
//			}
//			verdict := routing.Failed(a)
//			if verdict == Fail {
//				return call.Exhausted()
//			}
//			if verdict != Retry || !call.Another() || !retries(a) {
//				break
//			}
//		}
//	}
//	return call.Exhausted()
//
// A refusal for the content policy that comes as an answer is a failed attempt too.
// The Forwarder keeps the answer, and the client gets it in the end where
// Call.PolicyRefusal returns that attempt. A client that gets RZ-AI-004 or RZ-AI-005
// learns from Cooldown when to come back.
type Routing interface {
	// Next returns the candidate of the next attempt, and nil where none is left
	// or Call.Another says that no attempt is. It skips a candidate whose breaker
	// is open or that is cooling, and never returns one a second time.
	Next() *Candidate
	// Failed takes the attempt that has just ended with a Failure, once for each
	// such attempt, retries included. It cools the candidate where the failure is
	// one that does, and says what may follow. The time of one that has TimedOut
	// before its FirstContent may count for the time to first token of the candidate.
	Failed(a *Attempt) Verdict
	// Served takes the attempt whose answer is about to be committed. Its time to
	// first token is the time from Started to FirstContent.
	Served(a *Attempt)
	// Began takes the attempt of a stream that was committed without any content, once
	// its FirstContent is there: Served knew no time to first token of it. Whoever reads
	// the stream asks, at most once, and never where no content comes.
	Began(a *Attempt)
	// Cooldown returns how long it takes until the first of the candidates that could
	// have taken the request is back, once the call has ended without an answer. It is
	// false unless a rate limit or a spend cap is what keeps every one of them from the
	// request, and where no time is known. fits reports whether the dialect of a
	// candidate that got no attempt can express the request. It is asked only where that
	// decides, for it takes as long as writing the request does.
	Cooldown(fits func(*Candidate) bool) (d time.Duration, known bool)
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
// code that the registry gives no single one, or with what else the client gets
// to read.
type StatusError struct {
	Status int
	Err    error
	// Field is the field of the request that the error is about, and "" where it
	// is about none, as that of a dialect.Refusal. Detail is a sentence for the
	// client. Both are names of the API and fixed text, and quote no request.
	Field, Detail string
}

// Error returns what the cause says.
func (e *StatusError) Error() string { return e.Err.Error() }

// Unwrap returns the cause, which has the code.
func (e *StatusError) Unwrap() error { return e.Err }

// Exhausted returns why the call ends without an answer: after a failure that no
// other candidate may follow (Fail), or where Next has none for it
// (docs/architecture/06-ai-llm-gateway.md "Provider Fallback" and "RZ-AI error
// codes").
//
//   - RZ-AI-011 with 400, if the provider of the last attempt calls the request
//     invalid, or if the prompt was too long for every candidate that got an attempt.
//   - RZ-AI-012 with 400, if a provider has refused the request for its content
//     policy (PolicyRefusal), whatever became of the candidates after it.
//   - RZ-AI-002 with 400, if no attempt was made since no eligible candidate has a
//     dialect that can express the request: what the first one refuses.
//   - RZ-AI-004 with 503, if no attempt was made for any other reason.
//   - RZ-AI-005 after all other attempts, with 503 if every one of them failed for a
//     rate limit and 502 otherwise.
func (c *Call) Exhausted() *StatusError {
	if err := c.rejected(); err != nil {
		return err
	}
	if len(c.attempts) == 0 {
		return &StatusError{Status: http.StatusServiceUnavailable, Err: errcode.Errorf("RZ-AI-004", "no candidate of AIModel %s is eligible", c.model.Name)}
	}
	for _, a := range c.attempts {
		if !a.Failure.RateLimited() {
			return &StatusError{Status: http.StatusBadGateway, Err: errcode.Errorf("RZ-AI-005", "%d attempts failed at AIModel %s", len(c.attempts), c.model.Name)}
		}
	}
	return &StatusError{Status: http.StatusServiceUnavailable, Err: errcode.Errorf("RZ-AI-005", "a rate limit ended all %d attempts at AIModel %s", len(c.attempts), c.model.Name)}
}
