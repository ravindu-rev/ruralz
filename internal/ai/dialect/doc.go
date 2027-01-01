// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package dialect reads and writes the wire formats of the AI providers: the
// surface decoders, the edits of a native request, the parsers of answers and
// streams, and the translations of the OpenAI-compatible façade
// (docs/architecture/06-ai-llm-gateway.md "Unified API").
//
// It knows bytes, HTTP header fields and the types of the configuration, and
// nothing of the gateway: it starts no goroutine, reads no clock, writes no
// log and calls no network. A value of one of its types is for one goroutine at
// a time.
//
// # Decoder
//
// The surface decoder of a Route calls [Decode] for surface: native, with the
// dialect that all candidates of its models share, and [DecodeFacade] for
// surface: openai. The [Request] says which AIModel the client names, whether it
// asks for a stream, its cap on the output, its tools, where it wants the model to
// run, the stored state that it names and, on the façade, the items of a conversation
// that it brings along with their IDs, and has every text in its [Content].
// Request.CapOutput makes C of the client's cap and limits.maxOutputTokens.
//
// What cannot be decoded is a [Refusal], whose code errcode.CodeOf finds and
// whose Detail is for the client, or an error that matches jsonval.ErrTooLarge
// for a body that needs more memory than Options.MaxCost. [Match] says the
// [Endpoint] of any request, that of a refused one too, and Endpoint.Problem
// writes the answer to it in the shape of its API.
//
// # Estimator
//
// Content.Pieces yields all text that counts as input, and Content.Size says how
// much that is at most. The parts beside it have a Kind with a Class: media and
// references count by rules of their own, and input that came as token IDs has its
// size in Part.Tokens.
//
// A [Draft] reads a body that is no request yet, that of a client of a composition,
// of which each step makes a request of its own. Content.Forms yields its text in
// each form in which the request may have it, and Content.Rest is the size of all
// that is not among it.
//
// # Forwarder
//
// The Forwarder of a Route makes an [Attempt] for each candidate, and
// Request.Call makes the [Call] of it: the method, the path, the query, the
// header fields and the body, to which the Route adds the base URL and the
// credential. On the façade a Refusal of Call is about the one candidate, and so is
// one on a native surface that is about its model or its account: Request.Suits says
// beforehand whether the operation goes with those, which InvokeModel does with a Claude
// model alone, and a guardrail that the client names with a provider that runs it. A
// [SizeError] says that the body would be larger than Attempt.MaxBody.
//
// The header of a request in the API of OpenAI may name a [Guardrail] of Bedrock. The
// body for Converse has it in a member, so Call.InBody says which header fields do not go
// out beside that, and a caller whose Policies change the header of an attempt gives what
// they have left of it as Attempt.Guardrail, from [GuardrailOf].
//
// Format.Classify reads an answer with an error status as a [Failure], whose
// Class is a row of the fallback trigger matrix. Any other answer goes through a
// [Framer] of the framing that Format.Framing says, and frame by frame through
// a [Reader] on a native surface or a [Translator] on the façade. A [Scanner]
// takes the place of both for a native answer that is one JSON document and that
// nothing has to see whole.
//
//   - The first [Event] that Commits commits the response header. Until then the
//     events are held, and a Failure, or an [Outcome] that Refused, may still go
//     to the next candidate.
//   - An event that is not Hidden goes to the client as Event.Bytes returns it.
//   - At the end of the connection Outcome.Complete tells a whole answer from one
//     that broke off. Reader.Problem and Translator.Problem write the event that
//     ends a stream with an error.
//
// A Translator writes the answer in the API that the client speaks. That of Responses
// repeats the request of the client, which no other provider knows, so the Call has an
// Echo of it. What a model has thought goes to a client of that API and back to the
// model in a form that says which [Attempt] may read it again
// (docs/architecture/06-ai-llm-gateway.md "Reasoning in Responses").
//
// [AppendModels] answers a request of the façade for the model list, which goes
// to no provider.
//
// # Streaming guard
//
// Event.Output yields what the model wrote in a frame, reasoning included, for
// the guard to count against C. On the façade a Hidden event has output too:
// that of which the client sees nothing.
//
// # Guardrail
//
// Content.TextBytes reads each of the Texts of a Request or an Event, Content.Next
// says which of them are one text, and Kind.Class and Request.ServerTools say what
// is in there that no detector can read. The [Replacement] of each match goes to
// Content.Redact, after which the new body is decoded like the one of the client, or
// to Event.Redact, whose frame goes to the client in the place of Event.Bytes. The
// texts of a stream arrive in pieces: Event.Run names the text that one is a piece
// of, and with AnswerOptions.Runs Event.Ends says which of them end with an event.
// Who holds back the end of a text, since a match may begin there, gives it out in
// the last piece of the text, with Event.Rewrite, or in an event of its own that
// Event.Late makes. Event.Longer says how much longer a frame gets with a longer text.
// What a Policy has found in the JSON text of a tool's arguments goes to RedactJSON, or
// piece by piece to an [Arguments].
//
// On the façade the events are those of the Translator, which hold what the client
// reads. Part.Echo marks what an answer gives back of its request, which no
// model wrote. Again reads what a Policy has made of an event.
//
// [ModerationCall] asks a provider what it makes of texts, and Format.Flagged
// reads the answer.
//
// # Usage record
//
// Outcome.Usage returns the ai.Usage of an attempt with a [UsageState]:
// UsageFinal is what the attempt is settled with, and UsagePartial counts where
// it is more than was reserved. Request.Approximate reports a request whose cost
// no usage can say in full. Outcome.Stop says why the answer ended, and
// Call.DroppedMarkers how many Prompt Cache markers were left out.
//
// # Shared accounts
//
// Package isolation keeps the callers of one AIProvider apart. Its Keeper makes
// Attempt.StoredIDs of Request.StoredIDs, Attempt.Origins of Request.Items, and
// AnswerOptions.Tag for the answer, and its CacheKey is the Attempt.PromptCacheKey.
//
// # Semantic Cache
//
// Request.Question says what of a request is compared by its meaning, the text of
// the last turn of the user, and makes a digest of the rest, which has to be equal.
// It has a [Bypass] for a request that the text does not tell whole. [EmbeddingsCall]
// asks a provider for the vectors of texts, and Format.Vectors reads them.
//
// An [Assembly] makes one document of the answer that a client has got,
// whether that was a document or a stream, and Format.Replay gives it to a later
// request in the form that this asks for: as the document, or as a stream of the
// API, cut into events of a few KiB. The arguments of a call that a stream gives in
// the pieces of partialArgs are whole in either. Both know the format of the client
// only, which on the façade is that of OpenAI. The stored IDs in the answer have
// their tags already.
//
// # Memory
//
// Whatever a function of this package allocates, copies that are gone when it
// returns included, is within a bound that its caller sets or knows before
// (docs/architecture/06-ai-llm-gateway.md "Memory of AI traffic"). Few bodies need as
// much, and nobody knows it of one before it is read, so a caller that reserves memory,
// as a Node does from limits.maxBufferedBytes, gives a [Memory]: that reserves each
// piece before it is taken, and where it has no more the work ends with its error. A
// few KiB that a call takes whatever it reads do not count, nor does the copy of a text
// or an ID that the caller asks for by itself.
//
//   - Decode, DecodeFacade and Draft.Decode take no more than Options.MaxCost beside
//     the body, which Options.Memory reserves, and of that Request.Cost stays in use
//     with the Request. A decode
//     needs next to nothing for long texts, twice the body for messages of 200
//     characters and 20 times the body for the shortest ones, so the bound
//     is best a multiple of limits.maxRequestBodyBytes, not of the body at hand.
//   - Request.Call takes Request.CallCost, which is known once the request is
//     decoded, and Attempt.MaxBody for the body that it writes, whose size
//     Attempt.Memory reserves once that is known, and for a client of Responses as
//     much again for Call.Echo. Of these only the lengths of Call.Body and Call.Echo
//     are still in use when it has returned. A translation makes no copy of a text,
//     a document or an image on its way from one body into the other, so its peak is
//     the new body and the places of what is in the old one. In multiples of the
//     client's body these are less than a tenth for a request of long texts or media,
//     some 3 to 5 for one of many short messages, and never 10. The new body is
//     hardly ever larger than the client's, and never more than 8 times as large but
//     for 1 KiB and what Attempt says of a guardrail and of embeddings. So a request
//     of 10 MiB with one long document takes some 11 MiB for a call. EmbeddingsCall
//     and ModerationCall take their body alone, which Attempt.Memory reserves too.
//   - Content.Redact, Content.Rewrite, those of an Event, Event.Late, RedactJSON and
//     Arguments.Redact take no more than their maxCost, what they
//     return included. 64 KiB and 4 times the length of the body or the frame
//     will do for all but one that is full of matches. RewriteWith, LateWith and the
//     last two have a Memory reserve what they take.
//   - A Framer holds one frame that is not whole yet, of at most the length
//     that NewFramer is given. A [Splitter] finds the frames in a buffer of its
//     caller, and takes nothing.
//   - Reader.Read takes no more than AnswerOptions.MaxCost beside the frame,
//     with what Event.Bytes takes for the tags of stored IDs, and a Reader keeps
//     less than 2 MiB from one frame to the next. A read needs several times the
//     length of a short frame, so this bound is best a multiple of
//     limits.maxChunkBytes, or of limits.maxResponseBodyBytes for a document.
//     Most frames need a few KiB. Of what ReadWith has a Memory reserve, what
//     Event.Cost says stays in use with the event, and what Kept says with the
//     Reader, which has let go of the frame when the read returns.
//   - A Scanner takes less than 2 MiB for an answer of any size.
//   - Translator.Read and Translator.Close take no more than
//     TranslatorOptions.MaxCost beside the frame, the chunks for the client
//     included, and TranslatorOptions.MaxBody for the client's answer to a
//     document. For embeddings they take what a Scanner takes instead of
//     MaxCost. A Translator keeps less than 2 MiB from one frame to the next.
//     In a stream of Responses each event that comes of a frame takes
//     TranslatorOptions.MaxEvent and, to read it, MaxCost of its own, and the
//     Translator keeps what the model has said for the last one, in up to 5 times
//     MaxEvent, beside the Echo. ReadWith and Kept are those of a Reader, as FeedWith
//     and CloseWith of a Scanner are.
//   - Request.Question has a Memory reserve all of what it takes: the text, 24 bytes
//     for each part of the turn, tool and marker, and 6 KiB.
//   - An Assembly has no more than AssemblyOptions.MaxCost in use at any time, the
//     document that it returns included, and Format.Replay no more than
//     ReplayOptions.MaxCost beside the document, the stream included. Both have a
//     Memory reserve that as they go. 32 times the longest document will do for all
//     but one of hundreds of parts with next to nothing in them.
//   - Format.Classify takes at most 1 MiB beside the body of the error, and
//     Format.Vectors at most twice the body and 48 KiB. Format.Flagged takes no more
//     than its maxCost, which a Memory reserves.
package dialect
