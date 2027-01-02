// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package raft

import (
	"context"
	"crypto/tls"
	"errors"
	"log/slog"
	"net"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/go-hclog"
	hraft "github.com/hashicorp/raft"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/controlstoretest/peertest"
	"github.com/ravindu-rev/ruralz/internal/controlstore/peernet"
)

// TestConfigDial: a replica opens every connection to another through
// Config.Dial, those of raft and those of the other classes, so a test that
// refuses them cuts the replica off.
func TestConfigDial(t *testing.T) {
	c := newGroup(t)
	refused := errors.New("the test cut the replica off")
	var mu sync.Mutex
	var cut bool
	dialed := map[string]bool{}
	c.tweak = func(cfg *Config) {
		from := cfg.Address
		cfg.Dial = func(ctx context.Context, network, address string) (net.Conn, error) {
			mu.Lock()
			defer mu.Unlock()
			if cut {
				return nil, refused
			}
			dialed[from+" to "+address] = true
			return (&net.Dialer{}).DialContext(ctx, network, address)
		}
	}
	r1 := c.bootstrap()
	r2 := c.join("r2")
	mu.Lock()
	for _, want := range []string{r1.addr + " to " + r2.addr, r2.addr + " to " + r1.addr} {
		if !dialed[want] {
			t.Errorf("no connection of %s went through Config.Dial: %v", want, dialed)
		}
	}
	cut = true
	mu.Unlock()
	follower := others([]*replica{r1, r2}, c.leader())[0]
	if conn, err := follower.store.DialLeader(boundedCtx(t)); !errors.Is(err, refused) {
		if err == nil {
			_ = conn.Close()
		}
		t.Errorf("DialLeader of a replica cut off = %v, want %v", err, refused)
	}
}

// silentAddress is where a silent peer of these tests is. Nothing listens
// there: the tests connect the replicas themselves.
const silentAddress = "127.0.0.1:8092"

// netTo returns the 8092 of the replica "here", whose connections to others dial
// opens, and whose waits run on air.
func netTo(t *testing.T, pki *peertest.PKI, air clock.Clock, log *slog.Logger, dial func(ctx context.Context) (net.Conn, error)) *peernet.Net {
	t.Helper()
	n := peernet.New(peernet.Config{
		TLS: pki.Source(pki.Replica(t, "here")), Clock: clocktest.New(testStart), PeerClock: air, Logger: log,
		Authorize: func(controlstore.PeerIdentity, string) error { return nil },
		Dial:      func(ctx context.Context, _, _ string) (net.Conn, error) { return dial(ctx) },
	})
	t.Cleanup(n.Close)
	return n
}

// TestHandoverEndsForSilentReplica: raft begins no other leadership transfer
// while it asks a voter to take over, so asking a silent one ends with that
// transfer, after one election timeout, whether it takes the connection or not.
func TestHandoverEndsForSilentReplica(t *testing.T) {
	const patience = time.Second
	pki := peertest.NewPKI(t)
	for name, connects := range map[string]bool{"no connection": false, "no answer": true} {
		t.Run(name, func(t *testing.T) {
			// asked is closed once the voter was dialed or, where it takes the
			// connection, asked.
			asked := make(chan struct{})
			voter := pki.Replica(t, "there")
			air := clocktest.New(testStart)
			layer := newStreamLayer("here.example:8092")
			log := slog.New(slog.DiscardHandler)
			layer.net = netTo(t, pki, air, log, func(ctx context.Context) (net.Conn, error) {
				if connects {
					near, far := net.Pipe()
					go silentVoter(t.Context(), voter, far, asked) //nolint:contextcheck // the voter outlives the dial.
					return near, nil
				}
				close(asked)
				<-ctx.Done()
				return nil, ctx.Err()
			})
			peers := newRaftTransport(layer, air, patience, log, hclog.NewNullLogger())
			t.Cleanup(func() { _ = peers.Close() })
			result := make(chan error, 1)
			go func() {
				result <- peers.TimeoutNow("there", silentAddress, &hraft.TimeoutNowRequest{}, &hraft.TimeoutNowResponse{})
			}()
			ctx := boundedCtx(t)
			select {
			case <-asked:
			case <-ctx.Done():
				t.Fatal("the voter was never asked")
			}
			if err := air.BlockUntilDue(ctx, testStart.Add(patience)); err != nil {
				t.Fatal(err)
			}
			air.Advance(patience)
			select {
			case err := <-result:
				if !errors.Is(err, errNoTakeover) {
					t.Errorf("the request ends with %v, want %v", err, errNoTakeover)
				}
			case <-ctx.Done():
				t.Fatal("the replica still waits for the voter")
			}
		})
	}
}

// silentVoter takes a connection of the Raft class as the replica of cert and
// reads the first of a request, which it never answers.
func silentVoter(ctx context.Context, cert tls.Certificate, far net.Conn, asked chan<- struct{}) {
	tc := tls.Server(far, &tls.Config{
		MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{cert}, NextProtos: []string{string(controlstore.ClassRaft)},
		ClientAuth: tls.RequireAnyClientCert, SessionTicketsDisabled: true,
	})
	if err := tc.HandshakeContext(ctx); err != nil {
		return
	}
	if _, err := tc.Read(make([]byte, 1)); err == nil {
		close(asked)
	}
}

// TestReportGoesOnPastSilentPeer: a replica whose first configured peer is
// silent reports to the next one after 10 s, whose leader adds it to the
// cluster.
func TestReportGoesOnPastSilentPeer(t *testing.T) {
	c := newGroup(t)
	air := clocktest.New(testStart)
	asked := make(chan struct{}, 1)
	c.tweak = func(cfg *Config) {
		cfg.peerClock = air
		cfg.Dial = func(ctx context.Context, network, address string) (net.Conn, error) {
			if address != silentAddress {
				return (&net.Dialer{}).DialContext(ctx, network, address)
			}
			select {
			case asked <- struct{}{}:
			default:
			}
			<-ctx.Done()
			return nil, ctx.Err()
		}
	}
	r1 := c.bootstrap()
	c.leader()
	ln := listen(t, "")
	c.propose(controlstore.Proposal{Ops: []controlstore.Op{controlstore.AddPending{Member: controlstore.PendingMember{ServerID: "r2", Address: ln.Addr().String()}}}})
	c.startOn("r2", ln, false, silentAddress, r1.addr)
	select {
	case <-asked:
	case <-boundedCtx(t).Done():
		t.Fatal("r2 never reported to its first peer")
	}
	air.Advance(controlstore.SilenceLimit)
	waitFor(t, "the leader to add r2", func() bool {
		return slices.ContainsFunc(r1.store.r.GetConfiguration().Configuration().Servers, func(s hraft.Server) bool { return s.ID == "r2" })
	})
}
