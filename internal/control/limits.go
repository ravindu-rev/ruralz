// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"net"
	"net/http"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/portlimit"
)

// Ceilings on the open connections of a replica's ports (targets)
// (docs/architecture/04-control-plane-and-gitops.md "Port limits"). 8093 has
// its own, conversion.MaxConnections, past which a connection waits.
const (
	// apiCeiling is that of 8090.
	apiCeiling = 2_000
	// streamCeiling is that of 8091: all the 10,000 Nodes that a deployment
	// may have come to one replica at worst, each with a Control Stream and
	// what it pulls from the relay beside it.
	streamCeiling = 20_000
	// enrollCeiling is how many of them may be without a Node's certificate,
	// which a Node that enrolls has not got yet.
	enrollCeiling = 1_000
	// peerCeiling is that of 8092. It has room for what every other replica
	// forwards at a time (rest.MaxForwards) and for Raft beside it.
	peerCeiling = 5_000
	// joinCeiling is how many of them may be without a peer certificate,
	// which a replica that joins has not got yet.
	joinCeiling = 64
	// adminCeiling is that of 9902.
	adminCeiling = 256
)

// ceiling is how many connections a port takes at a time: all of them, and
// those among them that show no certificate, on a port that asks for one.
// Zero is any number.
type ceiling struct{ all, uncertified int }

// ceilingOf returns the ceiling of a port.
func ceilingOf(port int) ceiling {
	switch port {
	case PortAPI:
		return ceiling{all: apiCeiling}
	case PortStream:
		return ceiling{all: streamCeiling, uncertified: enrollCeiling}
	case PortPeer:
		return ceiling{all: peerCeiling, uncertified: joinCeiling}
	case PortAdmin:
		return ceiling{all: adminCeiling}
	default:
		return ceiling{}
	}
}

// guard returns the listener of a port with its ceiling and, where the port's
// protocol has no such limit of its own, with the limit on an answer that
// nobody takes.
func (r *replica) guard(port int, ln net.Listener) *portlimit.Listener {
	most := r.o.ceiling(port)
	o := portlimit.Options{
		Max: most.all, MaxUncertified: most.uncertified, Clock: r.clk, Refused: r.met.connectionsRefused[port], Logger: r.rt.Logger(componentAdmin),
	}
	switch port {
	case PortAPI:
		o.Logger = r.rt.Logger(componentAPI)
	case PortStream:
		// controlstream.HTTP2 limits a write.
		o.Logger, o.NoStall = r.rt.Logger(componentStream), true
	case PortPeer:
		// raft ends the connection of a replica that is silent.
		o.Logger, o.NoStall = r.rt.Logger(componentStore), true
	case PortWebhook:
		// conversion.WriteTimeout limits an answer.
		o.Logger, o.NoStall = r.rt.Logger(componentConversion), true
	}
	return portlimit.Listen(ln, o)
}

// limitCalls limits the time of the calls that next serves on 8091. A Control
// Stream has none, as it lasts as long as its Node is there, and limits what
// it waits for itself (internal/control/stream).
func limitCalls(clk clock.Clock, next http.Handler) http.Handler {
	limited := portlimit.Limit(clk, next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if controlstream.IsStream(r) {
			next.ServeHTTP(w, r)
			return
		}
		limited.ServeHTTP(w, r)
	})
}
