// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package routing chooses the candidates of an AIModel for each request, and says
// after a failed attempt whether Provider Fallback goes on to the next one
// (docs/architecture/06-ai-llm-gateway.md "Model routing"). It implements
// modelcall.Router. The Forwarder makes the attempts: it asks for a candidate, and
// tells how each attempt went.
//
// # Order
//
// A request may go to the candidates whose condition is true, in the order of the
// strategy of the AIModel. One whose condition fails to evaluate is left out, and
// the Report hears of it. Whether a candidate is cooling, or its circuit breaker is
// open, is looked at each time that a candidate is asked for: it is passed over
// then, and may still have its turn later in the same request.
//
// The strategies weighted and latency draw the first candidate, the one share by
// weight, the other to try a candidate that is not known as the fastest once in 20
// requests. Only the first attempt is drawn: after it the request goes through the
// others in their order. A candidate that got no attempt, since its dialect cannot
// express the request, was not the first, so that the next one is drawn like it.
//
// # Provider Fallback
//
// Each class of failure is a row of the fallback trigger matrix, with the verdict
// that it has there. A rate limit and a spend cap cool the candidate for as long as
// the provider asks for, and where it says nothing for circuitBreaker.openDuration
// of the Upstream. A request that got no answer for such limits alone learns from
// modelcall.Routing.Cooldown when the first of its candidates is back.
//
// # State
//
// A State holds what a Node learns of the candidates from its own traffic: until
// when each one cools, and how long it takes to its first token. A stream that was
// committed without one counts once it comes. An attempt that ends at its deadline
// without one counts with the time it took, where that is longer than the average, so a
// candidate that hangs loses its place. No other Node hears of it.
//
// The State is kept for a candidate by its AIModel, its name, its provider account and
// its model, whatever Upstreams serve the AIModel, so a Revision that changes something
// else, its weight for one, finds it as it was, and a candidate that is another account
// or another model starts anew. A snapshot holds a Set, the part of the State that it
// names; what no open Set names is dropped. A candidate takes a few hundred bytes,
// however many requests it gets.
//
// # Goroutines
//
// The package starts none. A State, and the Routers of its Sets, serve any number
// of requests at once; a modelcall.Routing belongs to the goroutine of its request,
// and then to that of the stream. No lock is held while a condition, a breaker or a
// Report is asked.
package routing
