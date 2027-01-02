// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package modelcall is what the parts of a Node know of a model call: the
// contract between an AI Route, which decodes the request, makes the attempts and
// brings the answer, and the Policies that read and change what goes through it
// (docs/architecture/06-ai-llm-gateway.md). It knows the dialect library, the
// prices and the usage records, and nothing of the gateway: a Filter that is built
// on it is tested without a Node, with the values that package modelcalltest
// makes.
//
// [Calls] is the value that filter.Exchange.Protocol returns on an AI Route, from
// the first onRequestBody Policy to onLog; [Of] returns it. A Route with an ai
// Upstream makes one [Call], which Calls.One returns, and a composition one for
// each ai step, which only ai.token-budget sees. [ChunkOf] returns what
// filter.Chunk.Value does for an event of a stream.
//
// # What each part reads and writes
//
// The Decoder of the Route makes the Calls (New, Calls.Add), says which endpoint
// the request is for (Call.Addressed) and records what it has decoded
// (Call.Decode). For a composition in mode aggregate it fixes the share of each
// step before any has a request (Call.Reserve, Upstream.Share); a step decodes its
// own when it runs. What it refuses it answers with Call.Refuse.
//
// ai.token-budget reserves in onRequestBody: Calls.Tokens or Calls.Cost is R of
// the whole request, whatever its calls are, and Calls.Reserved says in which
// currency it holds a reservation. In onLog Calls.Charge or Calls.ChargeCost is
// what the request has used, over every attempt of every call and with the hit of
// the Semantic Cache under chargeHits. A call without an attempt is charged
// nothing. It needs no request, no event and no answer.
//
// ai.guardrail reads in onRequestBody the Texts of Call.Request and what
// Request.Uninspected yields, in onChunk the Texts of the event of ChunkOf, and in
// onResponse those of Call.Answer, which is nil where onChunk has the text. In each
// Phase it goes through Texts.All, gives a text other content with Text.Set, or with
// Text.SetPart where it stands in several parts of a message, and none at all where it
// is Text.Signed, and ends with Texts.Apply. A stream that it has to end it ends with
// filter.Chunk.End and the code, and takes the event at hand out of it. Calls.Moderate
// asks a provider for its verdict, and Call.Decide records each decision.
//
// ai.semantic-cache reads the same Call.Request, asks Calls.Embed for the vector
// of the prompt, and records what it has found with Call.Cached. A completion that
// it answers with goes out as filter.Response.Cached, so the output guardrails read
// it in onResponse as they do any other. Of an answer that the model has just written
// it begins a Copy in onResponse, with Call.Copy. The Forwarder gives that what the
// client gets, by Calls.Sent, and Copy.Document is what the Policy stores in the end.
//
// Model routing implements Router: it takes the Query of a call, orders its
// Candidates and says after each failed attempt what may follow (Routing). The
// Forwarder makes the attempts: Call.Begin and Attempt.End are the record of each,
// Call.Another says whether limits.maxAttempts leaves one, and Call.Exhausted what
// the client gets where none is left. For a stream it keeps a Stream, whose Value is
// that of each chunk and which lets go of an event once the client has it. What the
// Policies have read whole goes out with Replayed as the value of each chunk.
//
// Call.Unfit takes a candidate that cannot take the request, which gets no attempt: its
// dialect cannot express that, or the API of the request does not go with its model.
// Call.PolicyRefusal says which refusal of a provider the client gets in the end, and
// Routing.Cooldown when a client without an answer may come back. The Report of the Query
// hears of each candidate whose condition fails or that cannot take the request, of each
// failed attempt and of each Provider Fallback.
//
// CEL reads Call.Vars as the variable ai. The request handler puts Calls.Records,
// those of the calls that Policies have made included, into the access record once
// onLog is over. Of each Attempt telemetry reads what a usage record leaves out: the
// times, the status, the reason to stop and why it failed.
//
// # How long it is valid
//
// Provider, Model, Candidate and Upstream belong to a snapshot and never change.
// Calls, Call and Attempt live as long as the request, and what they return is read
// only. A Request is valid until a Policy changes the body: whoever wants the
// request asks Call.Request for it, each time. A Chunk is valid during its onChunk
// call, an Answer during its onResponse call, and a Text until the next one of its
// Texts.
//
// What Text.Set was given is read until the request goes to a provider, the event
// or the answer to the client, so nobody writes to it again.
//
// # Goroutines
//
// None of the types has a lock, and none starts a goroutine. The Phases of a
// request follow one after the other, and the onChunk calls of a stream never
// overlap. The legs of an aggregate run side by side, but each touches its own Call
// alone, and onLog runs when all of them have ended. A Router and an Accounts serve
// any number of requests at once.
//
// # Memory
//
// Whatever is taken here is reserved from the budget of the filter.Exchange that a
// method gets, piece by piece and before it is taken, within the bounds of
// docs/architecture/06-ai-llm-gateway.md "Memory of AI traffic" (Reserving). What a
// decoded request or an answer holds stays reserved until the request ends, or
// until another body takes the place of the one that it was read from: Texts.Apply
// lets go of it then, and Calls.LetGo does where another Policy has written that
// body. The Decoder has reserved dialect.Request.Cost for the request that it hands
// to Call.Decode.
//
// A Policy reserves the content that it makes for Text.Set until Texts.Apply has
// returned. That reserves the new body before it writes it, and the message takes the
// reservation over (filter.Message.SetReservedBody). The list of the changes is
// reserved until then too, or until Texts.Drop, by a Policy that does not get there.
//
// An event of a stream is no larger than limits.maxChunkBytes, and the source of the
// stream reserves what it takes to read one, until the client has it. As long is
// reserved what the Policies have made of it (Stream.Next, Stream.Clear). A few
// hundred bytes for each call, attempt and event do not count.
package modelcall
