// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package tokenbudget is the ai.token-budget Policy
// (docs/architecture/06-ai-llm-gateway.md "Token Budget" and "Shared and
// currency budgets"): budgets of LLM tokens and of money, over fixed windows
// or UTC calendar months. A request reserves what it may use before any
// provider sees it, and is charged in the end what it has used. Filter is a
// Consumptive admission Filter of onRequestBody, at Gateway or Route scope,
// that settles in onLog.
//
// # Budgets
//
// config.consumerQuota names a quota of the Consumer, in tokens or in a
// currency. A request without a Consumer, or of one without such a quota, is
// denied 403 RZ-AI-007. config.limits holds up to 8 budgets of the Policy
// itself, whose counters config.key, a CEL string, tells apart; without it
// every request draws on the same ones.
//
// # Reservation
//
// R is what the model calls of the request may use (modelcall.Calls): the
// estimated input and the output cap of each or, for a budget in a currency,
// what they cost at the dearest candidate, in millionths rounded up. A
// composition in mode aggregate reserves for all of its steps at once.
//
// One State Store call reserves R in every budget of the Policy or in none
// (statestore.Budget), under an ID of 128 random bits, in one script with the
// calls of the other Policies whose counters have its hash tag. Budgets that do
// not cover R deny the request, 429 RZ-AI-006, with Retry-After at the end of
// the one of their windows that closes last. No RateLimit field names a budget
// (docs/architecture/09-traffic-management-and-resilience.md "RateLimit response
// headers"). An R of 0 is always covered; its reservation is made too, as the
// settlement needs one to charge.
//
// A request for the model list costs nothing, whatever becomes of it. It passes
// without a State Store call and without a decision, so also for a Consumer without
// the quota and while the State Store is down. So does a composition in which no
// step can call a model.
//
// A request charges a Consumer quota once (filter.Exchange.Charge): a later
// ai.token-budget Policy that names a quota which an earlier one of the request
// reserved in takes the decision of that one without a call, and has nothing to
// settle.
//
// # Failures
//
// failureMode, closed by default, decides about a request for which there is no
// answer: open admits it unmetered, and closed answers 503, with the RZ-STS
// code of a State Store call that failed, and with RZ-AI-014 where config.key
// has a runtime error or a candidate has no price in the currency of a budget. A
// call whose reply was lost may have reserved all the same, so a release goes to
// the post-commit queue at once, and gives R back if it did.
//
// # Settlement
//
// In onLog the reservation is settled at what the request has used
// (modelcall.Calls.Charge and ChargeCost), in the windows that reserved, whatever
// the time is by then, and past their limits if need be. Without an attempt that
// is nothing, so R goes back whole when a later Policy refuses the request, when
// no candidate takes it and when the Semantic Cache answers it for free. The
// settlement goes to the settle class of the post-commit queue with the Policy's
// stateStoreTimeout; one that is dropped leaves R charged.
//
// The guard that ends a stream over its output cap is the AI Route's, which
// knows the candidate that is answering ("Streaming guard"). The Policy has
// nothing to do in onChunk.
package tokenbudget
