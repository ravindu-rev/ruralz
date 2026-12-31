// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package stream carries the chunks of a stream through the onChunk Phase,
// within the memory a Node gives to streams (docs/architecture/03-data-plane.md
// "Streaming", docs/architecture/07-multi-protocol.md "Chunk model"). Every
// protocol whose messages subscribers see runs on it: Server-Sent Events
// (package sse), the streams of model providers, WebSocket messages, gRPC
// messages and the events of a GraphQL subscription. What frames a chunk, and
// what ends a stream, is the protocol's; what a chunk may take, who sees it
// and in which order, is this package's.
//
// # One direction
//
// Open reserves the stream's Reservation before the response commits, and
// fails with RZ-RT-004 when the Node has none left. A Stream has a Half for
// each Direction. The goroutine that serves a direction repeats, until an
// error:
//
//	b, err := h.Read(ctx, message, size) // or h.Scan, or Hold after a library's read
//	out, err := h.Run(ctx, stream.Piece{Data: b})
//	// forward out, and wait until the peer took it
//	h.Done()
//
// Nothing is read before the chunk ahead of it was forwarded, so a slow
// reader stalls its own source and nothing else. The memory rules live in the
// three ways to read:
//
//   - Read takes one message from a reader that ends with it, as a WebSocket
//     library hands them out, and reads it into the stream's own buffer.
//   - Scan cuts a stream of bytes into chunks with the protocol's Splitter,
//     as sse does.
//   - Hold charges a message that a library already read into memory of its
//     own, as a gRPC library does, until Done.
//
// What a protocol takes beside the message in hand, such as the copy that its
// library writes it from, it charges with Lend, or with ReadLent in one step with
// the message. Another form of the message, such as its JSON text, is written with
// Make, which has the memory for it before it takes any. What reading a message
// takes, such as to decompress it, it charges with Work, and so does a protocol that
// passes messages on without holding one whole, over a stream of Config.Scratch.
//
// Each grows the reservation for a chunk that needs more, from the stream
// share, then from free general budget, and pauses until bytes are free or
// its ctx ends. A stream that waits keeps nothing another one waits for. A
// chunk over limits.maxChunkBytes ends the stream with RZ-RT-013. Pass a ctx
// that ends with the Route's deadline, and cancel it to end a wait or, with
// the read, a stream that has to go away.
//
// What is reserved is the memory that the buffers take, whole size classes and
// pages of the allocator, those for what Filters put in a chunk's place included.
// A buffer that a chunk outgrows counts until its bytes are in the larger one;
// where the budget has no room for both, one buffer at a time on the Node moves
// without, so that a chunk the budget has room for never waits for that.
//
// A protocol whose source must not wait for a slow reader, because others read
// from it too, holds messages in a queue of its own. Stream.Reserve charges each
// of them beside the chunks, without a wait, and Stream.Release gives its bytes
// back once it was forwarded; what the queue may hold, and what becomes of a
// stream whose message finds no bytes, is the protocol's. Stream.Beside counts the
// buffer of such a protocol that a message outgrew, as above. Stream.Lend and Return
// keep the bytes of a message reserved that somebody still reads once its stream
// is closed.
//
// # Subscribers
//
// Run passes a chunk through the onChunk Policies of its direction on the
// caller's goroutine: a message to the client through the leg's and then the
// client chain's, a message to the Upstream the other way round. The Chain
// that knows them is executor.Run.Chunks, which a Server reaches through
// snapshot.Call.Stream; package stream only gives it the Chunk. Filter calls
// of one request never overlap, whatever its streams and their directions,
// since they share its exchange.
//
// A Filter reads the chunk's bytes, or its decoded Value where the protocol's
// Codec gives one, and may replace it, take it out, or end the stream after
// it. Run returns the bytes to forward and why the stream ends:
//
//   - nil: it goes on.
//   - ErrEnd: a Filter ended it on purpose. Forward the bytes and end as a
//     complete stream of the protocol ends.
//   - ErrClosed: the other direction closed the stream. Forward nothing and
//     return; whoever closed it told the peers.
//   - any other error: forward the bytes, if there are any, and end as the
//     protocol tells a failure with the RZ code of the error
//     (errcode.CodeOf): an error event, close code 1011 or 1009, a gRPC
//     status.
//
// An ended stream stays ended for both directions: from then on Run hands out
// nothing, plain bytes included, so a chunk that a goroutine still holds when
// the other one ends or closes the stream never passes the subscribers by. A
// protocol with a goroutine for each direction closes the Stream from
// whichever ends first; the other gets its ErrClosed from Run, Read, Scan or
// Hold, even in a wait for bytes, and needs its own connection's read ended.
//
// # Sources
//
// An Upstream response that ends up in an HTTP response body needs no loop of
// its own. The leg returns a Source with it, in
// snapshot.UpstreamResponse.Source, which reads the chunks, decodes them for
// Filters and frames an early end, as well as each chunk and the end of all of them
// where the subscribers see no more than what its frame holds (Framer); the request
// handler does the rest, deadlines, flushing, going away and the records included.
// What decoding a chunk takes is the stream's too: Half.Work has it until Done,
// Half.Grab without a wait for a Codec, and Half.Keep what stays with the Source
// between two chunks. While it has no chunk, it may say something of its own, so that
// the connection of the client does not stay silent (Piece.Idle). NewReader gives the
// same stream to a caller that reads it whole.
//
// # Going away
//
// A Registry holds the open streams and sessions of a Node. When a snapshot
// becomes closing or the Node drains, it asks them to end in the words of
// their protocol, before the hard end of the ending protocol. A Server gets
// the signal from snapshot.Call.GoingAway.
package stream
