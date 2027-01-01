// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package drain runs the Drain of a Node: the graceful shutdown that fails
// readiness, stops accepting, shuts the client listeners' server shards
// down in waves and ends the remaining work at a bounded deadline
// (docs/operations/02-zero-downtime-upgrades-and-hot-reload.md "Drain
// timeline defaults"; docs/architecture/03-data-plane.md "Sources,
// Last-Known-Good and Drain").
//
// # Triggers
//
// A [Drainer] runs one Drain, of one of three kinds:
//
//   - a stop signal, SIGTERM (which ruralz node drain sends) or SIGINT,
//     through [Drainer.Signal], which [Notify] feeds: the timeline below,
//     with STOPPING=1 at its start, then exit 0;
//   - an accepted handover, at the linger's end, through
//     [Drainer.Handover]: no accept window, the deadline 20 s after its
//     start, no notification at all, since the unit keeps serving through
//     the successor, then exit 0;
//   - a part of the Node that stopped after boot, through [Drainer.Fail]:
//     the stop-signal timeline without STOPPING=1, then exit 1, so the
//     process manager restarts the Node.
//
// A second stop signal jumps to the deadline and later ones do nothing; a
// Drain not started by a stop signal counts the first one as its first.
// While a handover steers, from accepted until the linger's end
// ([Drainer.Hold]), stop signals and failures wait: [Drainer.Handover]
// then starts the handover's Drain, a waiting signal counting as its
// first, and [Drainer.Resume], when the successor is lost during the
// linger and the holder keeps serving, starts the Drain they asked for. A
// holder whose Hold fails, because a Drain started, refuses the handover
// with draining. SIGHUP never starts a Drain, and SIGPIPE is ignored, so a
// closed stdout drops log lines instead of ending the process.
//
// # Timeline
//
// Offsets from a stop signal (target values):
//
//	0 s         readiness fails (/readyz 503 draining); the event sources
//	            take no further message; STOPPING=1 and STATUS=draining;
//	            the source stops, so nothing more activates and a pending
//	            Revision is dropped; the data-directory lock, holder.json
//	            and admin.json are released
//	0 to 5 s    accept window, while balancers observe /readyz
//	5 s         stop accepting: each client listener's dispatching
//	            listener closes
//	5 to 15 s   K = 8 waves: shard i of every client listener shuts down
//	            at one uniformly random time within the i-th eighth of the
//	            10 s jitter window, so its connections get GOAWAY, its idle
//	            HTTP/1.1 ones close and its busy ones get Connection: close;
//	            over the same window the long-lived streams and sessions are
//	            asked to end, each at one uniformly random time
//	23 s        the messages of event sources that are still at work end, and
//	            their consumers say goodbye to the brokers
//	25 s        Drain deadline: every shard left shuts down, and the
//	            remaining work ends with RZ-RT-016 through the ending
//	            protocol (retire.Holder.EndAll); the deadline's record
//	            counts the connections left and the requests ended
//	25 to 27 s  the retirer closes once the last request is over, then the
//	            listeners, then the parts of [Config].Stops: the Node-wide
//	            Components, the admin server, the event sources and the
//	            clients of message brokers. The connections still open 1.5 s
//	            after the deadline close under their requests
//	25 to 29 s  once that is over, at 27 s at the latest, the steps of
//	            [Config].Steps in order: first the last writes to the State
//	            Store, those of the post-commit queue, for 2 s at most
//	25 to 30 s  then the telemetry flush, at 29 s at the latest whatever
//	            the State Store does; then Run returns the exit code
//
// A handover's Drain starts at the linger's end, where the listeners
// already stopped accepting: its waves run from its start and its
// deadline follows 20 s later. A stop-signal or failure Drain of a Node
// that never answered /readyz with 200 and has no client listener bound
// goes straight to the deadline and exits after the flush. Everything
// after the deadline shares one bound, the deadline plus 5 s, of which the
// remaining work may take 2 s and the State Store 2 s from there: the next
// step then begins whatever still runs, so telemetry has 1 s at least. After
// a jump the deadline is the jump. Each Drain sends its start notification
// within the planned exit bound, so a service manager that stops reading
// never stalls the Drain.
//
// In Control mode the source is the Control Stream session, whose stop
// sends a last Heartbeat with draining and closes the stream, before the
// lock that lets another process open the node.id's one stream is
// released.
//
// # Long-lived connections
//
// A stream or session outlives any window a Drain can wait for, and
// Server.Shutdown neither ends one nor knows of a hijacked connection. So
// the Node holds them in a registry of its own (stream.Registry), which the
// Drain tells right after stop-accepting ([Config].GoAway): each one that
// does not end by itself gets its protocol's goodbye at a random time of the
// jitter window, an event stream a retry hint, a WebSocket close 1001, and
// its client reconnects to another Node. Those that end by themselves, a
// model's completion and a gRPC call, keep flowing. Whatever is still open at
// the deadline ends with the rest of the work, by RZ-RT-016.
//
// # Parts
//
// The Drainer drives the Node's parts through small interfaces:
// readiness.Tracker ([Readiness]), sdnotify.Notifier ([Notifier]),
// nodedir.Lock ([Lock]), listener.Set ([Listeners]), eventsource.Engine
// ([Sources]) and retire.Holder ([Retirer]); the source's stop and the
// shutdown [Step] values are
// functions, so the handover can wrap the lock to send released once it is
// released. Time comes from an injected clock.Clock and the jitter from an
// injected rand.Source, so the timeline runs in controlled time in tests
// and in the controllable-clock build. A panic in any part is recovered,
// logged and makes the exit code 1; the Drain goes on.
package drain
