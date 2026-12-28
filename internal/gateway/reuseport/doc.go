// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package reuseport opens the TCP listening sockets and the HTTP/3 UDP
// sockets of ruralzd with SO_REUSEPORT and steers each port's reuseport
// groups with a classic BPF program: the kernel side of a Zero-Downtime
// Upgrade (docs/adr/0015-zero-downtime-upgrades-so-reuseport.md) and of a
// Hot Reload that gives a listener a new socket on a port it keeps
// (docs/architecture/03-data-plane.md "Listeners and protocols").
// SO_REUSEPORT serves only these handovers, never scaling: two Nodes per
// network namespace are not planned
// (docs/architecture/11-scalability-and-distributed-state.md
// "SO_REUSEPORT and listeners").
//
// # Sockets
//
// [Listen] opens a socket listening on an address: an IP literal and a
// port, or an empty host for every interface (IPv6 dual-stack, or IPv4
// where the kernel has no IPv6). Host names are refused, so binding never
// waits on name resolution. [Bind] binds without listening: a bound TCP
// socket joins its port's reuseport group only when [Socket.Listen] is
// called, so it receives no connection before, while a port conflict
// already fails at Bind ("Bind, not listen" in ADR-0015). [Probe] binds a
// port without SO_REUSEPORT and closes it at once: a lock holder probes
// each port it does not serve yet, so a port another process listens on
// refuses the bind instead of joining that process's group ("Pinning").
//
// [ListenUDP] and [ProbeUDP] are the same two steps for the UDP socket of
// an HTTP/3 listener, which has no listen step: it joins its port's group
// as it binds. [ReceiveBuffer] tells the receive buffer the kernel gave a
// socket, which bounds the datagrams a burst can queue.
//
// # Steering
//
// The kernel keeps the sockets of a reuseport group in an array: a TCP
// socket that starts listening, or a UDP socket that binds, is appended,
// and a socket that closes is replaced by the last one. The TCP and the
// UDP sockets of one port are two groups. [Steer] attaches an
// SO_ATTACH_REUSEPORT_CBPF program that returns one array position, so
// every new connection of a TCP port, and every datagram of a UDP port,
// those of open QUIC connections included, goes to the socket there; a
// position past the end falls back to the kernel's hash. A [Group]
// mirrors that array for this process's sockets of one port and protocol,
// so [Group.Pin] steers to a socket and [Group.SteerTo] to a position
// after them, the socket a handover successor added.
//
// # Buffers of the kernel
//
// On Linux, a socket that [Listen] or [Bind] opens gives each connection that it
// accepts the bounds of internal/sockbuf, since what the kernel holds for a client
// counts toward the memory of the Node's container and toward no limit of the
// Node's own (docs/architecture/03-data-plane.md "Bounded resources").
//
// # Platforms
//
// Linux supports all of it. On BSD and macOS (development only), Listen
// and ListenUDP set SO_REUSEPORT, so a second socket binds a port that
// another one holds; Bind, Steer and ReceiveBuffer return
// errors.ErrUnsupported, and Probe listens for an instant, since only
// Linux binds without listening. Elsewhere (Windows, which has no ruralzd)
// sockets are plain and a second socket on a port fails to bind.
// [SharedPorts] and [Steering] report the platform's case.
package reuseport
