// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package semanticcache is the ai.semantic-cache Policy
// (docs/architecture/06-ai-llm-gateway.md "Semantic Cache"): it answers a request with
// the completion that the same principal got for a question of nearly the same meaning,
// and keeps the completions that a model writes for the questions it cannot answer yet.
// Filter is a cache-class Filter at Route scope that looks in onRequestBody, begins its
// copy of the answer in onResponse and hands that over in Finish.
//
// # What it compares
//
// Only requests that ask a model for an answer count, each once, as a hit, a miss or a
// bypass. The question of one is what the user says last (dialect.Request.Question),
// which a provider embeds as a vector: two questions are alike when the cosine of their
// vectors reaches cache.semantic.similarityThreshold of the AIModel. Everything else is
// compared to the letter, as the digest of a partition: the principal, the Route and the
// surface, the AIModel, the embedding, config.key, the output cap, the Policies that
// inspect the calls, and all the rest of the request. An entry of another partition is
// never seen, however near it is.
//
// A request goes by, a bypass, where nothing can or should be compared: without a
// principal, for an AIModel without both parameters of cache.semantic, with no-store, with
// media, tool results or parameters off the grid, with a question over MaxText, where
// config.key has a runtime error, and where the Node has as many embedding calls or lookups
// under way as it may, or no memory for one more.
//
// # What a client may ask
//
// The Cache-Control of a request counts by the rules of the Response Cache
// (docs/architecture/09-traffic-management-and-resilience.md "Response caching"). max-age
// and min-fresh bound the age of the entry that the State Store is asked for. Where no
// entry would do, as with no-cache, the question is embedded without a lookup, so that the
// answer of the model can be stored. With only-if-cached no model is asked: a miss, a
// bypass and a failure end the request with RZ-RT-018, whatever failureMode says.
//
// # Hits
//
// The entry is the answer as the document of the API that the client speaks, and a client
// that asks for a stream gets the events of one (dialect.Format.Replay). Its Cache-Status
// says that it is a hit, and for how long the entry still lives. It goes out as
// filter.Response.Cached, so every Policy of onResponse and onChunk runs on it as on the
// answer of a model. It is free, since no attempt was made, but under config.chargeHits,
// where a Token Budget is charged what the completion cost when it was made: an entry
// that does not say so is a miss.
//
// # Misses
//
// The copy is what the client gets (modelcall.Copy), and the entry goes to the semantic
// class of the post-commit queue once the client has it whole. Errors, answers that broke
// off, blocked ones, those over statestore.MaxSemanticCompletion bytes and those that no
// replay can stream are none, and each is counted with its reason, as is a store that the
// buffer budget, the caps, the memory rules or a full queue stop.
//
// # Failures
//
// failureMode, open by default, decides about a request for which the provider has not
// embedded the question, RZ-AI-014, or the State Store has not answered, with its RZ-STS
// code: a State Store without vector search is one of these. The State Store is asked
// first whether it can look at all, so nobody pays for a vector that nothing is compared
// with. limits.maxBufferedBytes without room for the cache is no failure of either, and
// the request goes by under both modes. Under only-if-cached neither mode has a say, since
// the client takes no answer of a model.
//
// # Memory
//
// What the Policy holds is reserved from the budget of the request before it is there:
// the question and its digest until the provider has answered, the vector, all that a
// lookup takes until the State Store has answered and the completion after that, the
// replay of a hit, the copy of an answer, and an entry that is to be stored until the
// queue has counted it. The queue bounds what it holds itself.
package semanticcache
