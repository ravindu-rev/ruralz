// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package listener runs the client listeners of a Node
// (docs/architecture/03-data-plane.md "Listeners and protocols" and
// "Bounded resources"): a Set binds one SO_REUSEPORT socket per Gateway
// listener (internal/gateway/reuseport) and feeds it to [Shards] net/http
// Server shards that call one http.Handler for every request. An https
// listener with http3 has a UDP socket on the same port too, whose QUIC
// connections as many HTTP/3 shards serve through the same http.Handler. The
// connections of an mqtt or mqtts listener go to [Devices] instead.
//
// # Servers
//
// Each client listener serves through K = [Shards] Server shards that
// share the handler ("Sources, Last-Known-Good and Drain"): the socket's
// dispatching listener, one accept loop, hands the Node's connection n,
// counted over every client listener, to shard n modulo K through the
// shard's channel-fed listener, so shard i of every listener together,
// one Drain wave, holds an equal share of the Node's connections.
// Server.Shutdown sends all of a Server's GOAWAYs at once and ignores
// hijacked connections, so the Drain shuts the shards down one at a time
// and clients reconnect in K waves, without a per-connection GOAWAY API
// or the x/net/http2 Server. A shard that stopped taking connections
// passes its turn to the next shard still serving.
//
// Every Server is configured once, at start, with the Bounded resources
// values: ReadHeaderTimeout (which net/http also applies to the TLS
// handshake), IdleTimeout, MaxHeaderBytes (a larger header block gets
// net/http's plain 431 before any handler) and, through HTTP2Config only
// (docs/adr/0009-http-stack-net-http-quic-go.md), the HTTP/2 stream,
// receive-buffer and frame limits. ReadTimeout and WriteTimeout stay
// unset: the handler sets body and write deadlines. An https listener
// serves HTTP/1.1 and HTTP/2 negotiated by ALPN h2; an http listener
// serves HTTP/1.1 and h2c by prior knowledge only (no Upgrade: h2c).
// Server.ErrorLog goes to the telemetry error-log bridge.
//
// # HTTP/3
//
// internal/gateway/listener/h3 wraps quic-go: an Endpoint per UDP socket
// takes the QUIC connections and a Server per shard serves them, with the
// HTTP/3 values of the Bounded resources. An accept loop per socket hands
// each connection whose handshake completed to the next shard, in the turn
// order the TCP connections follow, so a Drain wave shuts both down
// together. The HTTP/3 side of a listener is a part of its own: a Hot
// Reload that turns http3 on or off opens or closes it and leaves the TCP
// sockets as they are.
//
// # Devices
//
// An mqtt or mqtts listener (docs/architecture/07-multi-protocol.md "MQTT
// listeners") has the sockets, the ceiling, the PROXY protocol, the record and the
// TLS of every other, and a Hot Reload, a Drain and a Zero-Downtime Upgrade change,
// close and steer its sockets in the same way. What differs is who serves a
// connection: [Devices], on a goroutine for each, and not one of the shards. So the
// waves of a Drain pass its connections by, and nothing here ends one over a Hot
// Reload, not even where the listener is gone: Devices sees to both, as it knows what
// each device signed in with. It gets the connection with its record, which says what
// the listener served devices with at that time ([Conn.MQTT]).
//
// A connection beyond mqtt.maxConnections is closed before its TLS handshake. Its
// place is free again as soon as one closes. ALPN offers mqtt alone.
//
// # Addresses
//
// A listener binds every interface with one socket, or one socket per
// host of Options.Hosts, all on its port: with RURALZ_BIND_LOOPBACK=true
// the wiring passes [LoopbackHosts], 127.0.0.1 and, where the host has
// IPv6, ::1 ("Listeners and protocols"). The sockets of a listener share
// its Server shards; each has its own dispatching listener and its own
// reuseport group, which the kernel keys by address, so pinning and
// steering cover every group. The UDP sockets follow the same hosts and
// have groups of their own. [BindAdminPorts] binds the admin port the same
// way, one [AdminPort] per host.
//
// # Connections
//
// One goroutine per socket, the dispatching listener, accepts connections
// and hands each to a shard of the listener's current Servers; an accept
// error other than a closed socket is retried after 5 ms, doubling up to
// 1 s. A connection passes, in
// order: the Node-wide client connection ceiling (admission.ConnLimiter:
// a slot per accepted connection; at the ceiling the listener holds the
// connection it accepted until a slot frees), the PROXY protocol v2 reader
// when the listener sets proxyProtocol (internal/clientaddr), the
// listener's [Conn] record and, on https and mqtts, TLS. The handler finds the record with [ConnFrom]: the
// listener name, the connection's stripe, the client-address peer, the
// per-connection cache of auth.mtls and whether the handshake requested a
// client certificate.
//
// Of what a client sent over TCP and the Node has not read, the kernel holds about
// 256 KiB, and of what the Node wrote to it 128 KiB unsent. A connection has both
// bounds from the socket that accepted it (internal/sockbuf), the admin port's
// too, so they hold while it waits for a slot as well.
//
// TLS comes from internal/tlsconf: each handshake reads the listener's
// current state, which picks the certificate by SNI and sets the minimum
// version and the client-certificate request mode of auth.mtls, so secret
// rotations and Hot Reloads reach new handshakes only. net/http runs each
// handshake; a goroutine per TLS connection waits on the same handshake to
// measure it, so ruralz_listener_tls_handshake_duration_seconds runs from
// accept to the handshake's end.
//
// ruralz_listener_open_connections counts a connection under http1 until
// it is known to speak HTTP/2 (ALPN h2, or the h2c preface).
// ruralz_listener_connections_total counts each connection once: accepted
// with its protocol once known (a cleartext connection that closes before
// its first bytes decide counts as http1), tls_failure for a failed
// handshake, refused for a missing, malformed or late PROXY v2 header.
// Failures count under http1, the default protocol, and a connection closed
// locally first counts no failure. Everything of a device counts under mqtt: its
// connection is accepted with its TLS handshake, or without TLS with its first
// bytes, and one that finds no place is refused.
//
// A QUIC connection takes admission.QUICSlots slots of the ceiling before
// its handshake and gives them back as it ends. With fewer slots free it is
// refused at once, before any stream, and counts as refused; nothing waits,
// so its client stays on TCP. From 64 handshakes under way on the Node a new
// client first proves its address with a Retry, so forged addresses never
// take the slots of more connections than that. The metrics count a QUIC
// connection under http3 from the start: accepted, tls_failure and refused,
// open connections and the handshake duration, which runs from the client's
// first packet to the handshake's end. Its Conn.Peer follows a client that
// moves to another address, once QUIC has validated the new one. A connection
// whose unread request data takes more than h3.MaxUnreadMemory is closed with
// H3_EXCESSIVE_LOAD, and the error log says so with the client's address.
//
// # Hot Reload
//
// A Hot Reload never changes a running Server. [Set.Prepare], before the
// snapshot swap, binds new sockets for every added listener and every
// listener whose identity (snapshot.ListenerKey: name, port, protocol,
// proxyProtocol) changed, without listening on Linux, so a port error
// rejects the Revision with RZ-CFG-039 while nothing queues on the new
// socket; it also builds the TLS state of every https listener whose TLS
// settings changed. [Plan.Commit], right after the swap, listens and
// serves on the new sockets, steers each port's reuseport group to its
// new socket, publishes the new TLS states and stops the sockets no
// listener uses any more. A socket replaced on the same port keeps
// accepting for the Linger after its group was steered away, so
// handshakes begun before the steering finish, then closes; a removed
// listener stops accepting at once. A changed client-certificate request
// mode starts a new group of Server shards on the same socket and shuts
// the previous group down: GOAWAY on HTTP/2, idle connections closed,
// Connection: close on busy HTTP/1.1 ones. A stopped socket's shards shut
// down the same way, so their connections finish. Commit also reports the
// http and mqtt listeners as cleartext client hops. [Plan.Abort] releases what
// Prepare bound when the activation fails before the swap.
//
// The UDP sockets of http3 are bound and started in the same steps, and
// HTTP/3 shards follow a changed client-certificate request mode as the TCP
// ones do. They differ in how they end, because one UDP socket carries every
// QUIC connection of its port. A listener that is removed or turns http3 off
// refuses new QUIC connections at once, sends GOAWAY, and keeps the socket
// until the last open connection ended. A listener replaced on the same port
// loses its QUIC connections: from the steering on, their packets reach the
// new socket, so they get GOAWAY, finish what still reaches them, and are
// closed when the Linger ends.
//
// # Drain and Zero-Downtime Upgrade
//
// In the process that holds the data-directory lock (Options.Steer, or
// [Set.Pin] once a handover successor takes the lock), each port's
// reuseport group is pinned to the socket serving it, after every bind,
// and a port the Set does not serve yet is first probe-bound without
// SO_REUSEPORT and closed at once (reuseport.Probe), so a port another
// process listens on, such as a ruralzd with another RURALZ_DATA_DIR,
// refuses the Revision with RZ-CFG-039 instead of joining that process's
// group (ADR-0015 "Pinning"). A handover successor skips the probe: the
// holder's sockets listen on its ports. [Set.SteerToSuccessor] steers
// every group to the socket a handover successor added (ADR-0015
// "Steering"); [Set.Pin] re-pins every group to the holder's own sockets
// when that successor is lost during the linger. A holder calls
// [Set.WaitLingers] before it accepts a handover: the kernel moves a
// group's last socket into the place of one that closes, so no socket of
// the holder may close while the successor's socket is in its group.
//
// A UDP socket is in its group from its bind on, with no listen after it. A
// successor therefore binds each UDP port only to learn whether it may,
// closes it, and binds it for good once the holder accepted the handover and
// changes no socket any more; until it is steered to, the socket receives
// nothing. When the holder steers away, its QUIC connections get GOAWAY and
// end with the linger at the latest, for their packets reach the successor;
// when the successor is lost meanwhile, the holder's sockets take new QUIC
// connections again.
//
// [AdminPort] keeps the admin listener's socket the same way: probe-bound
// and pinned by the lock holder, bound without listening by a successor
// until its handover is accepted, steered and re-pinned with the client
// listeners.
//
// The Drain (internal/gateway/drain) drives the rest: [Set.Bound] tells
// whether any socket accepts; [Set.StopAccepting] closes every socket,
// and so every dispatching listener, while the shards keep serving (also
// a handover's linger end), and refuses new QUIC connections, whose sockets
// stay open for the ones it has; [Set.ShutdownShard] starts the one
// Server.Shutdown of shard i of every listener, without waiting, at its
// jittered time; at the Drain deadline [Set.Shutdown] shuts down every
// shard left, and [Devices], and waits for the connections within its context, then
// closes the rest; [Set.Close] ends everything at once and waits for
// every goroutine the Set started.
package listener
