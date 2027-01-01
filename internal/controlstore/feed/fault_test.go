// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package feed

import (
	"bufio"
	"context"
	"io"
	"log/slog"
	"net"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/frame"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
)

// feedPanicked is the message of the record that tells of a panic of a relay's feed.
const feedPanicked = "relay feed panic recovered"

// TestFeedFault has a try of the feed panic on each of its goroutines: it is a try
// that failed, which the log tells with the stack and without the value, and the
// relay asks again. It goes on with the state that it has by then.
func TestFeedFault(t *testing.T) {
	for name, tt := range map[string]struct {
		// breaks has the try panic where it calls use.
		breaks func(cfg *FollowerConfig)
		// replica is what the record names.
		replica string
	}{
		"the dial": {replica: `server_id=""`, breaks: func(cfg *FollowerConfig) {
			use, dial := goroutinetest.PanicIn("(*Follower).follow"), cfg.Dial
			cfg.Dial = func(ctx context.Context, address string) (net.Conn, controlstore.ServerID, error) {
				use()
				return dial(ctx, address)
			}
		}},
		"the alives": {replica: "server_id=r1", breaks: func(cfg *FollowerConfig) {
			cfg.Clock = goroutinetest.OnUse(cfg.Clock, goroutinetest.PanicIn("(*pulse).next("))
		}},
		"a step of the state": {replica: "server_id=r1", breaks: func(cfg *FollowerConfig) {
			use, applied := goroutinetest.PanicIn("(*taking).batch("), cfg.Applied
			cfg.Applied = func(ds []controlstore.Digest) {
				use()
				applied(ds)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			bubble(t, func(t *testing.T, clk clock.Clock) {
				log, records := goroutinetest.NewLog()
				r := newReplica(t, clk, 100)
				f := followWith(t, clk, "0.7.0", map[string]*Server{"r1:8092": r.server()}, nil, controlstore.Known{}, func(cfg *FollowerConfig) {
					cfg.Logger = log
					tt.breaks(cfg)
				})
				pass(minRetry)
				records.Fault(t, feedPanicked, "address=r1:8092", tt.replica)
				if got, want := f.reaches(r), []string{"eu/a=1", "us/a=1"}; !slices.Equal(got, want) || f.fed() != "r1:8092" {
					t.Errorf("the relay has %v from %q, want %v", got, f.Status().Peer, want)
				}
				if n := f.Wholes(WholeStart); n != 1 || f.Wholes(WholeSight) != 0 {
					t.Errorf("the relay took the whole state %d times at its start and %d times later, want once", n, f.Wholes(WholeSight))
				}
				r.put("eu/b", "1")
				if got, want := f.reaches(r), []string{"eu/a=1", "eu/b=1", "us/a=1"}; !slices.Equal(got, want) {
					t.Errorf("the relay has %v, want %v", got, want)
				}
				f.beaten()
			})
		})
	}
}

// TestFeedFaultAgain: a try of the feed that panics each time is asked for after the
// waits of any other that fails, and the log tells of it once. What the relay says of
// it to an operator does not have the value.
func TestFeedFaultAgain(t *testing.T) {
	bubble(t, func(t *testing.T, clk clock.Clock) {
		log, records := goroutinetest.NewLog()
		f := followWith(t, clk, "0.7.0", map[string]*Server{}, nil, controlstore.Known{}, func(cfg *FollowerConfig) { cfg.Logger = log })
		f.fleet.put("r1:8092", func(context.Context) (net.Conn, error) {
			goroutinetest.Panic()
			return nil, nil
		})
		f.mu.Lock()
		f.settings.Peers = []string{"r1:8092"}
		f.mu.Unlock()
		f.Restart()
		pass(time.Minute)
		f.fleet.mu.Lock()
		at := f.fleet.at
		f.fleet.mu.Unlock()
		for i, want := range []time.Duration{minRetry, 2 * minRetry, 4 * minRetry, 8 * minRetry, 16 * minRetry, maxRetry, maxRetry} {
			if len(at) < i+2 {
				t.Fatalf("the relay asked %d times within a minute", len(at))
			}
			if got := at[i+1].Sub(at[i]).Round(time.Millisecond); got != want {
				t.Errorf("try %d came %s after the one before, want %s", i+2, got, want)
			}
		}
		records.Fault(t, feedPanicked, "address=r1:8092")
		said := f.Status().Said["r1:8092"]
		if !strings.Contains(said, "panicked with a value of type string") {
			t.Errorf("the relay says %q of the replica", said)
		}
		goroutinetest.NoValue(t, "what the relay says of the replica", said)
	})
}

// usedConn is a connection that calls used before each Read.
type usedConn struct {
	net.Conn
	used func()
}

func (c usedConn) Read(p []byte) (int, error) {
	c.used()
	return c.Conn.Read(p)
}

// TestServingFault has the feed of one relay panic on each goroutine of the replica:
// the panic goes on to whoever serves the connection, which is closed by then, the
// feed of another relay goes on, and the same relay gets one again.
func TestServingFault(t *testing.T) {
	for name, place := range map[string]string{
		"the one that reads the alives": "(*Server).Serve.func",
		"the one that sends":            "(*giving).run(",
	} {
		t.Run(name, func(t *testing.T) {
			bubble(t, func(t *testing.T, clk clock.Clock) {
				r := newReplica(t, clk, 100)
				other := controlstore.Relay{ServerID: "relay-2", Address: "other:8091", Clusters: []string{"eu"}, JoinedAt: begin}
				r.join(other)
				var breaks atomic.Pointer[func()]
				used := func() {
					if use := breaks.Load(); use != nil {
						(*use)()
					}
				}
				s := NewServer(ServerConfig{Source: r, Admit: r.admit, Look: r.look, Clock: goroutinetest.OnUse(clk, used), Logger: slog.New(slog.DiscardHandler)})
				beside := rawFeedOf(t, s, other.ServerID, hello{})
				beside.nextBatch()
				if beside.next().Beat == nil {
					t.Fatal("the other relay hears no beat")
				}
				// The feed of the other relay waits by then, so the panic is not its own.
				synctest.Wait()
				use := goroutinetest.PanicIn(place)
				breaks.Store(&use)
				here, there := net.Pipe()
				ended := goroutinetest.Run(t, "Serve", func() {
					s.Serve(t.Context(), &controlstore.PeerConn{
						Conn: usedConn{Conn: here, used: used}, Class: controlstore.ClassFeed, Peer: controlstore.PeerIdentity{Role: controlstore.RoleRelay, ServerID: relay.ServerID},
					})
				})
				for _, header := range []any{hello{BinaryVersion: "0.7.0"}, alive{Number: 1}} {
					if err := frame.WriteHeader(there, header); err != nil {
						t.Fatal(err)
					}
				}
				if _, err := io.Copy(io.Discard, bufio.NewReader(there)); err != nil {
					t.Errorf("the connection ended with %v, want its end", err)
				}
				goroutinetest.Check(t, ended())
				if n := s.Relays(); n != 1 {
					t.Errorf("the replica feeds %d relays after the panic, want the other one", n)
				}
				r.put("eu/b", "1")
				if got, want := keysOf(t, beside.nextBatch()), []string{"eu/b=1"}; !slices.Equal(got, want) {
					t.Errorf("the other relay gets %v, want %v", got, want)
				}
				if got, want := keysOf(t, rawFeed(t, s, hello{}).nextBatch()), []string{"of eu,us", "version 0.7", "anchors 5", "eu/a=1", "eu/b=1", "us/a=1"}; !slices.Equal(got, want) {
					t.Errorf("the relay gets %v, want %v", got, want)
				}
			})
		})
	}
}
