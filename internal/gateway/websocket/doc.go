// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package websocket serves the WebSocket sessions of a Node
// (docs/architecture/07-multi-protocol.md "WebSocket"): the opening handshake
// with a client, the one with the Upstream as a leg of the Route, the messages
// of both directions and the end of the session.
//
// # A direct session
//
// Server is the snapshot.Server of a Route to websocket Upstreams, each in direct
// or in multiplex mode. The request Phases admit the session, which is a
// long-lived operation from then on; a leg opens the connection to the Upstream,
// or finds the session a place on one; the response Phases run on what that
// answered; and a 101 that is left of it commits the session. In direct mode two
// relays run then, one for each direction, on a goroutine each: a relay reads a
// message, passes it through the onChunk Policies and writes it, and only then
// reads the next one. A peer that takes nothing so stops the reads of the other,
// whose own TCP connection pushes back.
//
// A message no Policy subscribes to is copied through a buffer of 32 KiB as it
// comes, whatever its size, and a fragment goes on without a wait for the next.
// One that a Policy does is a chunk of package stream: read whole, within the
// stream's reservation and limits.maxChunkBytes, both of which count what a
// compressed message decompresses to. What decompressing takes is reserved too
// while a message is read, on a session without a subscriber over a stream that has
// nothing else (stream.Config.Scratch): a direction without room for it waits before
// it reads the message. A piece is compressed in the memory of the one buffer that it
// came in, with a compressor that all sessions share.
//
// # Pages of other origins
//
// A browser opens a WebSocket for any page, and sends the credentials of its user with
// the handshake. A cors Policy of the Route refuses the pages of the origins that it does
// not allow in onRequestHeaders, whatever the mode (package internal/filter/cors). Of
// those that pass, in direct mode the Upstream gets the Origin and judges the page. Where
// the 101 is the Node's own (snapshot.UpstreamResponse.Live), as on a shared connection
// and for a protocol that the Node speaks itself, nobody behind the Node learns of it, so
// the Node judges: a page of another origin gets a session only where a browser would let
// it read the 101, as the response Phases leave that, as the answer to any other request
// (offer; docs/architecture/07-multi-protocol.md "Pages of other origins"). There is one
// function for that, so no Server has a rule of its own.
//
// # Sessions that share a connection
//
// In multiplex mode the sessions of many clients share one connection to an
// Endpoint, each message in an envelope that names its session
// (docs/architecture/07-multi-protocol.md "Multiplexing"). A share has the
// connections of one Route on one snapshot, and the snapshot closes it at its own
// end. A leg asks it for a place through snapshot.Sharer, once Admit of that has let the
// session in: a page that may have none takes no place and has nobody dial, so the
// response Phases run before the leg goes on for a page of another origin, and stand for
// those of the place. The first session to an Endpoint gets the dial instead, whose
// handshake is no client's, and those that come meanwhile wait for how that goes. A place
// is a seat, the Body of the 101 of its leg, and gives itself back when it is closed. The
// Endpoint hears nothing of the subprotocols that a client offers, so the Node selects one
// of those in the Upstream's list (Settings.Subprotocols). The open envelope of the session
// names the one that the client has once the response Phases ran. All that may go wrong with
// the envelope does so before them, with room for whatever they leave (draft).
//
// The connection is a shared. Its loop is a Session of its own without a client,
// which goes away when the share closes, and has two Tasks. The one that reads
// hands each envelope to the session it names and waits for nobody. The one that
// writes sends one envelope at a time, of the session whose turn it is. The session
// of a client has no hop to an Upstream. Its relay writes to the seat, which has one
// envelope wait for its turn, so a slow Upstream pushes back on every client. What
// comes for the client waits in the inbox of the seat, which is bounded, so a
// client that takes too little loses its session and holds nobody up.
//
// An intake reads the text of an envelope and a codec what it says. All that the
// connection and its sessions hold is reserved in their streams, and whatever
// refers to a buffer lets go of it before its bytes go back: a message or an
// envelope may wait longer than the session it is of. What it takes to decompress an
// envelope the connection has from its dial to its end, since its reader waits for
// nothing.
//
// # Hops
//
// A direct session has two hops, each a Conn: Engine.Accept makes the client's and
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
// Those of a direct session. A session that shares its connection has the same for
// its client, and a close envelope for the Upstream; that table and the one of the
// connection are in docs/architecture/07-multi-protocol.md "End of a multiplexed
// session" and "End of a shared connection".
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
// has to be longer by more than that, which Admit sees to.
//
// # Going away
//
// When the snapshot of a session is retired or its Node drains, Owner.GoingAway
// says so. No message begins from then on; those in hand, of which a byte was
// read, go where they go; and then both peers get 1001. Messages that do not end
// within CloseTimeout are cut by the close frame. A message that no peer has sent, such
// as the answer to one that takes its time, is in hand from Session.Enter to Leave.
//
// # Another protocol on the loop
//
// A protocol whose sessions are none of Server, such as those of package graphql, takes
// these steps on the request's goroutine:
//
//	r, ok := Admit(ctx, c, timeout, phases...)          // Check, the request Phases, Call.LongLived
//	messages, err := c.Stream(config)                   // room for the messages; Fail(ctx, c, err) without
//	client, ok := e.Welcome(ctx, c, r, res, settings)   // the response Phases, the page, Accept
//	s := e.NewSession(client, nil, c)
//	end := s.Run(ctx, read, reap)                       // Tasks of its own
//	c.End(int(end.Status), end.Code)
//
// Where ok is false the client has its answer. res is a 101 with the subprotocol, and Live
// where the Node itself speaks the protocol, by which Welcome judges the page. Either hop
// may be missing, as on both sides of a shared connection: a service that the Node is a
// client of gets a Session of its own, whose hop is the Conn of Dial.
//
// A read Task calls Conn.Next and then Message.Hold, which reads the message whole into a
// stream.Half. Any goroutine calls Conn.Write or, for a message whose parts lie apart,
// WriteParts, under the write bound. Whatever begins goroutines of its own has a Task that
// waits for them, since Run returns once its Tasks have. A protocol with close codes of its
// own returns an End that has them, one whose peer was waited for long enough a Hasty one,
// and one that records another RZ code for an end of the loop's own replaces it in what Run
// returns.
package websocket
