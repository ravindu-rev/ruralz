// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"crypto/tls"
	"net"
	"net/http"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/control/conversion"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/fdlimit"
	"github.com/ravindu-rev/ruralz/internal/nodecert"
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
	// nodeCeiling is how many of them one Node may have: that of its Control
	// Stream and one for each pull from the relay, of which a Node runs as
	// many at a time as half the processors it has.
	nodeCeiling = 256
	// peerCeiling is that of 8092. It has room for what every other replica
	// forwards at a time (rest.MaxForwards), for Raft beside it, and for what the
	// regional relays have open (internal/control/regional). Under the postgres
	// driver 8092 is for these alone, and as many streams between the replicas
	// pass through the database.
	peerCeiling = 5_000
	// joinCeiling is how many of them may be without a peer certificate,
	// which a replica that joins has not got yet.
	joinCeiling = 64
	// adminCeiling is that of 9902.
	adminCeiling = 256
)

// uploadAhead is how much a client of 8090 may send over HTTP/2 before anybody
// reads it (target).
const uploadAhead = 1 << 20

// filesNeeded is how many file descriptors the process needs: one for each
// connection that its ports take, on a replica with those of 8093, and the reserve
// of every process, which has what a relay opens to the replicas.
func (r *replica) filesNeeded() uint64 {
	need := fdlimit.Reserve
	if !r.isRelay() {
		need += conversion.MaxConnections
	}
	for _, port := range r.ports() {
		need += r.o.ceiling(port).all
	}
	return uint64(need)
}

// ceiling is how many connections a port takes at a time: all of them, and on
// a port that asks for a certificate, those among them that show none and
// those of one client that does. Zero is any number.
type ceiling struct{ all, uncertified, client int }

// ceilingOf returns the ceiling of a port.
func ceilingOf(port int) ceiling {
	switch port {
	case PortAPI:
		return ceiling{all: apiCeiling}
	case PortStream:
		return ceiling{all: streamCeiling, uncertified: enrollCeiling, client: nodeCeiling}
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
		Max: most.all, MaxUncertified: most.uncertified, MaxClient: most.client,
		Clock: r.clk, Refused: r.met.connectionsRefused[port], Logger: r.rt.Logger(componentAdmin),
	}
	switch port {
	case PortAPI:
		o.Logger = r.rt.Logger(componentAPI)
	case PortStream:
		// controlstream.HTTP2 limits a write.
		o.Logger, o.NoStall = r.rt.Logger(componentStream), true
	case PortPeer:
		// The Control Store ends the connection of a peer that is silent.
		o.Logger, o.NoStall = r.rt.Logger(componentStore), true
	case PortWebhook:
		// conversion.WriteTimeout limits an answer.
		o.Logger, o.NoStall = r.rt.Logger(componentConversion), true
	}
	return portlimit.Listen(ln, o)
}

// countNode counts a connection of 8091 once its handshake is through: among
// those of its Node, whichever of its certificates it shows, or among those
// without a certificate. Certificates that name no Node, which no service
// takes, count as one client.
func countNode(conn net.Conn, cs tls.ConnectionState) error {
	if len(cs.VerifiedChains) == 0 {
		return portlimit.Uncertified(conn)
	}
	client := "no Node"
	if node, err := nodecert.Of(cs.PeerCertificates[0]); err == nil {
		client = node.Cluster + "/" + node.NodeID
	}
	return portlimit.Certified(conn, client)
}

// apiHTTP2 returns the HTTP/2 settings of 8090. Its clients may send more ahead
// of what is read than those of the other ports, as the longest upload has to
// arrive in its time over a link with a round trip of a second too.
func apiHTTP2() *http.HTTP2Config {
	c := portlimit.HTTP2()
	c.MaxReceiveBufferPerConnection, c.MaxReceiveBufferPerStream = uploadAhead, uploadAhead
	return c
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
