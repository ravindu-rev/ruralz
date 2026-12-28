// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package websocket serves the WebSocket sessions of a Node
// (docs/architecture/07-multi-protocol.md "WebSocket"): the opening handshake
// with a client, the one with the Upstream as a leg of the Route, the messages
// of both directions and the end of the session.
//
// # A direct session
//
// Direct is the snapshot.Server of a Route to websocket Upstreams in direct
// mode. The request Phases admit the session, which is a long-lived operation
// from then on; a leg opens the connection to the Upstream; the response Phases
// run on what that answered; and a 101 that is left of it commits the session.
// Then two relays run, one for each direction, on a goroutine each: a relay
// reads a message, passes it through the onChunk Policies and writes it, and
// only then reads the next one. A peer that takes nothing so stops the reads of
// the other, whose own TCP connection pushes back.
//
// A message no Policy subscribes to is copied through a buffer of 32 KiB as it
// comes, whatever its size, and a fragment goes on without a wait for the next.
// One that a Policy does is a chunk of package stream: read whole, within the
// stream's reservation and limits.maxChunkBytes, both of which count what a
// compressed message decompresses to.
//
// # Hops
//
// A session has two hops, each a Conn: Engine.Accept makes the client's and
// Engine.Dial the Upstream's. What is of one hop alone stays on it: pings and
// pongs, close frames, masking, fragments and compression. Conn.Next returns the
// next message, whose payload is read as it comes and held to UTF-8 when it is
// text, and Conn.Write sends one; one goroutine reads a Conn and any may write.
//
// The frames of a hop are this package's. coder/websocket answers the opening
// handshake of a client and puts the messages together of the frames it is given,
// which are those of the peer after wire checked them, cut to what has arrived.
// The handshake with an Upstream is the leg's, one for each attempt. The library
// does not write a frame, nor compress: it would hold a compressor of over a
// megabyte for each message on its way out and pass on a compressed message that
// was cut short; its close frames run on the time of the machine and not on the
// Node's clock; it reports a violation and a lost connection alike; and it does
// not check a text for UTF-8.
//
// # The loop
//
// Session.Run is the loop of every session, whatever its protocol does with the
// messages. It runs Tasks, each on a goroutine of its own, waits for the first
// reason to end, closes both hops and returns the End for the access record once
// nothing of the session runs any more. An End is what each peer is told, what is
// recorded, and the RZ code of a failure. It comes from:
//
//   - a Task that returns one, mostly what ClientEnd or UpstreamEnd make of the
//     error of a hop or of a stream of messages;
//   - Session.End, for whoever else decides that the session is over;
//   - the write bound, the owner's signal, its hard end, and the context of the
//     Route's deadline, which the loop watches itself.
//
// Tasks that all return without an End complete the session with 1000. Closing
// takes CloseTimeout at most, for both hops together: each peer gets its close
// frame at once, behind the frame that is being written, and has until then to
// answer it, and an Upstream to end the connection; what is left is cut. The
// connection of a client ends as soon as it answered, whatever the Upstream does.
// What comes of a peer meanwhile is read and dropped.
//
// # Close codes
//
//	What ends the session                 To the client      To the Upstream    Recorded
//	A close frame of the client           Its code, echoed   Its code, reason   Its code, 1005 for none
//	A close frame of the Upstream         Its code, reason   Its code, echoed   Its code, 1005 for none
//	A violation by the client             1002 or 1007       1001               What the client got
//	A client gone without a close frame   Nothing            1001               1006
//	A violation by the Upstream           1011               1002 or 1007       1011, RZ-UP-009
//	An Upstream gone without one          1011               Nothing            1011, RZ-UP-009
//	A message over limits.maxChunkBytes   1009               1009               1009, RZ-RT-013
//	A Policy that failed closed           1011               1011               1011, its code
//	A Policy that ended the session       1000               1000               1000
//	The same with a code                  1011               1011               1011, that code
//	A client that takes nothing in time   1013               1001               1013
//	An Upstream that takes nothing        1013               1001               1013, RZ-UP-009
//	A retired snapshot, a Drain           1001               1001               1001
//	The Route timeout                     1001               1001               1001
//	The end of the grace period or the
//	Drain deadline                        Nothing            Nothing            1006, RZ-RT-014 or RZ-RT-016
//	An internal fault                     1011               1011               No record: RZ-RT-025 in
//	                                                                            the log and the metrics
//
// A code no close frame may carry, such as 1006 or 1015, goes out as 1011, and a
// reason too long for the frame is cut between two characters.
//
// # The write bound
//
// Settings.WriteTimeout bounds each write to a peer, of a frame of 32 KiB at
// most. One that stays blocked for longer ends the session, but not the write:
// the peer still has CloseTimeout to take what is on its way and the close frame
// behind it. The request handler's own bound of a client's write (snapshot.
// LongLived.WriteTimeout), which fails the write and with it the connection,
// has to be longer by more than that, as that of Direct is.
//
// # Going away
//
// When the snapshot of a session is retired or its Node drains, Owner.GoingAway
// says so. No message begins from then on; those in hand, of which a byte was
// read, go where they go; and then both peers get 1001. Messages that do not end
// within CloseTimeout are cut by the close frame.
//
// # Another protocol on the loop
//
// A Server whose sessions are no direct ones, the multiplexer and GraphQL
// subscriptions, takes these steps on the request's goroutine:
//
//	if gen := Check(c, r); gen != nil { ... }          // before any Phase
//	// its Phases, Call.LongLived, and what it needs of an Upstream
//	client, ok := e.Accept(c, r, reply, settings)      // after Call.Respond or Refuse
//	s := e.NewSession(client, nil, c)
//	end := s.Run(ctx, read, write)                     // Tasks of its own
//	c.End(int(end.Status), end.Code)
//
// Either hop may be missing. The session of a client whose messages go into a
// connection that others share has none to an Upstream: End.Upstream then says
// what to put in its close envelope. The shared connection is a session of its
// own without a client, whose Owner is what keeps it. A read Task calls Conn.Next
// and hands the message to stream.Half.Read, which holds it whole; a write Task
// takes what waits for the client from a bounded queue and calls Conn.Write,
// under the same write bound. A protocol with close codes of its own returns an
// End that has them, and one that records another RZ code for an end of the loop's
// own replaces it in what Run returns.
package websocket
