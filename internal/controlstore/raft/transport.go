// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package raft

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"sync"
	"time"

	"github.com/hashicorp/go-hclog"
	hraft "github.com/hashicorp/raft"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/peernet"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/faultlog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// maxRPCsInFlight turns off raft's pipelined replication. Its reader of
// responses returns at a rejected append or at a newer term, as every
// leadership transfer brings, and its sender may then wait for that reader
// forever: the follower gets no more entries, and a stop, which waits for
// the replication to end, never finishes. A replica commits few enough
// entries for one request at a time.
const maxRPCsInFlight = 1

// streamLayer is the raft.StreamLayer over 8092: Accept yields the
// connections of the Raft class that other replicas opened, Dial opens one,
// and Addr is the advertised peer address.
type streamLayer struct {
	net       *peernet.Net
	advertise string
	conns     chan net.Conn
	done      chan struct{}
	once      sync.Once
}

// Compile-time check of the contract.
var _ hraft.StreamLayer = (*streamLayer)(nil)

// newStreamLayer returns the stream layer of a replica at advertise, whose
// Net is set before its first use.
func newStreamLayer(advertise string) *streamLayer {
	return &streamLayer{advertise: advertise, conns: make(chan net.Conn), done: make(chan struct{})}
}

// serve is the handler of the Raft class: it hands the connection to raft,
// and returns once raft closed it.
func (s *streamLayer) serve(ctx context.Context, pc *controlstore.PeerConn) {
	c := &acceptedConn{Conn: pc.Conn, closed: make(chan struct{})}
	select {
	case s.conns <- c:
	case <-s.done:
		return
	case <-ctx.Done():
		return
	}
	select {
	case <-c.closed:
	case <-ctx.Done():
	}
}

// acceptedConn is a connection that raft has until it closes it.
type acceptedConn struct {
	net.Conn
	closed chan struct{}
	once   sync.Once
}

// Close closes the connection once.
func (c *acceptedConn) Close() error {
	var err error
	c.once.Do(func() {
		err = c.Conn.Close()
		close(c.closed)
	})
	return err
}

// Accept returns the next connection of the Raft class.
func (s *streamLayer) Accept() (net.Conn, error) {
	select {
	case c := <-s.conns:
		return c, nil
	case <-s.done:
		return nil, peernet.ErrClosed
	}
}

// Close stops Accept; the Net owns the listener.
func (s *streamLayer) Close() error {
	s.once.Do(func() { close(s.done) })
	return nil
}

// Addr returns the advertised peer address.
func (s *streamLayer) Addr() net.Addr { return peerAddr(s.advertise) }

// Dial opens a connection of the Raft class within timeout.
func (s *streamLayer) Dial(address hraft.ServerAddress, timeout time.Duration) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	c, _, err := s.net.Dial(ctx, string(address), controlstore.ClassRaft)
	if err != nil {
		return nil, err
	}
	return c, nil
}

// errNoTakeover ends the request to take over that a voter leaves without an
// answer.
var errNoTakeover = errors.New("controlstore: the voter asked to take over did not answer within one election timeout")

// raftTransport is raft's transport over the stream layer.
type raftTransport struct {
	*hraft.NetworkTransport
	net *peernet.Net
	clk clock.Clock
	log *slog.Logger
	// patience is raft's election timeout.
	patience time.Duration
}

// newRaftTransport returns raft's transport over layer, whose waits run on
// clk. raft logs to rlog.
func newRaftTransport(layer *streamLayer, clk clock.Clock, patience time.Duration, log *slog.Logger, rlog hclog.Logger) *raftTransport {
	return &raftTransport{net: layer.net, clk: clk, log: log, patience: patience, NetworkTransport: hraft.NewNetworkTransportWithConfig(&hraft.NetworkTransportConfig{
		Stream: layer, MaxPool: 3, MaxRPCsInFlight: maxRPCsInFlight, Timeout: controlstore.SilenceLimit, Logger: rlog,
	})}
}

// TimeoutNow asks voter id to take over, the last step of a leadership
// transfer. Raft gives a transfer up after one election timeout, but refuses
// the next one until this call returns, which for a voter that vanished would
// take SilenceLimit. So it returns after one election timeout as well.
func (r *raftTransport) TimeoutNow(id hraft.ServerID, target hraft.ServerAddress, args *hraft.TimeoutNowRequest, resp *hraft.TimeoutNowResponse) error {
	var answer hraft.TimeoutNowResponse
	asked := make(chan error, 1)
	if !r.net.Go(func() {
		// A panic is a failure of this attempt: raft calls from a goroutine of its own.
		err := goroutine.Try(func() error { return r.NetworkTransport.TimeoutNow(id, target, args, &answer) })
		asked <- err
		if f := faultlog.Of(err); f != nil {
			r.log.Error("leadership transfer panic recovered", append([]any{catalog.KeyServerID, string(id)}, f...)...)
		}
	}) {
		return peernet.ErrClosed
	}
	limit := r.clk.NewTimer(r.patience)
	defer limit.Stop()
	select {
	case err := <-asked:
		*resp = answer
		return err
	case <-limit.C():
		return errNoTakeover
	}
}

// peerAddr is an advertised address as a net.Addr.
type peerAddr string

// Network returns "tcp".
func (peerAddr) Network() string { return "tcp" }

// String returns the address.
func (a peerAddr) String() string { return string(a) }
