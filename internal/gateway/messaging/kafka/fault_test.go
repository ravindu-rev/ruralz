// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"bytes"
	"context"
	"net"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/sasl"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/messagingtest"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
)

// explosive panics once after somebody armed it, as goroutinetest.Panic does: as a
// compressor, which a sender calls, and as a source of randomness, which the session
// calls too.
type explosive struct{ armed atomic.Bool }

func (e *explosive) explode() {
	if e.armed.CompareAndSwap(true, false) {
		goroutinetest.Panic()
	}
}

func (e *explosive) Compress(_ *bytes.Buffer, src []byte, _ ...kgo.CompressFlag) ([]byte, kgo.CompressionCodecType) {
	e.explode()
	return src, kgo.CodecNone
}

func (e *explosive) Uint64() uint64 {
	e.explode()
	return 0
}

// TestPanics checks that a panic on a goroutine of the client ends the messages
// that are under way and not the process, that the client begins anew, and that it tells
// of the panic once, with the place and without the value.
func TestPanics(t *testing.T) {
	for _, tc := range []struct {
		name string
		// topic and key are those of the message that makes the client panic.
		topic, key string
		where      string
	}{
		{name: "a sender", topic: "orders", key: keyOf(0, 2), where: "kafka.(*batch).encode("},
		{name: "the session", topic: "others", where: "kafka.(*publisher).draw("},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bubble(t, 2, topics(2, "orders", "others"), func(t *testing.T, r *rig) {
				r.falls = true
				bomb := &explosive{}
				r.set.Rand = bomb
				r.lead(0, 1)
				r.open()
				r.pub.pack = bomb
				r.must("orders", keyOf(0, 2), "before")
				r.must("orders", keyOf(1, 2), "before")

				r.net.hush(true)
				away := r.publish(t.Context(), message("orders", keyOf(1, 2), "under way"))
				r.settled()
				behind := r.publish(t.Context(), message("orders", keyOf(1, 2), "behind it"))
				r.settled()
				bomb.armed.Store(true)
				first := r.publish(t.Context(), message(tc.topic, tc.key, "first"))
				for name, s := range map[string]*sent{"under way": away, "behind it": behind, "first": first} {
					<-s.ended
					r.failed(s, resilience.KindReset, messaging.ReasonNone)
					if s.took > time.Millisecond {
						t.Errorf("the message %q waited %v, want an end at once", name, s.took)
					}
					goroutinetest.CheckError(t, s.err)
				}
				r.settled()
				for name, s := range map[string]*sent{"behind it": behind, "first": first} {
					select {
					case <-s.released:
					default:
						t.Errorf("the message %q is not released", name)
					}
				}
				select {
				case <-away.released:
					t.Error("a message was released whose request is under way")
				default:
				}
				r.net.hush(false)
				<-away.released

				r.must("orders", keyOf(0, 2), "after")
				r.must("orders", keyOf(1, 2), "after")
				r.must("others", "", "after")
				r.wantStates("connected", "reset", "connected")
				got := values(r.stored())
				slices.Sort(got)
				if want := []string{"after", "after", "before", "before", "under way"}; !slices.Equal(got, want) {
					t.Errorf("the topic has %q, want %q", got, want)
				}
				r.pub.mu.Lock()
				defer r.pub.mu.Unlock()
				if r.pub.under != 0 || len(r.pub.all) != 0 {
					t.Errorf("%d messages are still under way", len(r.pub.all))
				}
				r.panics.Once(t, away.err, behind.err, first.err, r.told())
				if all := r.panics.String(); !strings.Contains(all, tc.where) {
					t.Errorf("the log does not show that the panic came from %s:\n%s", tc.where, all)
				}
			})
		})
	}
}

// TestPanicAtAMessage checks a panic with a part of a message, as the library writes the
// message to its broker: it ends that connection and nothing else, and the message goes
// out over the next one, for no broker has anything of it. The client tells of the panic
// once, and nothing that it says has the value.
func TestPanicAtAMessage(t *testing.T) {
	bubble(t, 1, topics(1, "orders"), func(t *testing.T, r *rig) {
		r.falls = true
		r.set.Repeats = 0
		messagingtest.Spoil(&r.set.Connection)
		r.open()
		for _, value := range []string{"before", goroutinetest.Value, "after"} {
			r.must("orders", "", value)
		}
		if got, want := values(r.stored()), []string{"before", goroutinetest.Value, "after"}; !slices.Equal(got, want) {
			t.Errorf("the topic has %q, want %q", got, want)
		}
		r.wantStates("connected")
		r.panics.Once(t, r.told())
	})
}

// fragile is a connection of which the end panics, once.
type fragile struct {
	net.Conn
	bomb *explosive
}

// Close implements net.Conn.
func (c fragile) Close() error {
	_ = c.Conn.Close()
	c.bomb.explode()
	return nil
}

// TestPanicOutsideOfAMessage checks a panic in what the client does for no message alone,
// mostly on a goroutine of the library: a message that comes then waits for the next
// connection at most, and the client tells of the panic once.
func TestPanicOutsideOfAMessage(t *testing.T) {
	for _, tc := range []struct {
		name string
		// ready prepares the client, and breaks has an open one panic.
		ready  func(r *rig, bomb *explosive)
		breaks func(r *rig, bomb *explosive)
		states []string
	}{
		{"as it dials", func(r *rig, bomb *explosive) {
			dial := r.set.Dial
			r.set.Dial = func(ctx context.Context, network, address string) (net.Conn, error) {
				bomb.explode()
				return dial(ctx, network, address)
			}
			bomb.armed.Store(true)
		}, nil, []string{"connect", "connected"}},
		{"as it gets what it signs in with", func(r *rig, bomb *explosive) {
			r.takes("OAUTHBEARER", 0, func(string) (string, *kerr.Error) { return "", nil })
			r.set.SignIn.AccessToken = func(context.Context) (string, error) {
				bomb.explode()
				return "a token", nil
			}
			bomb.armed.Store(true)
		}, nil, []string{"connect", "connected"}},
		{"as it closes a connection", func(r *rig, bomb *explosive) {
			dial := r.set.Dial
			r.set.Dial = func(ctx context.Context, network, address string) (net.Conn, error) {
				conn, err := dial(ctx, network, address)
				if err != nil {
					return nil, err
				}
				return fragile{conn, bomb}, nil
			}
		}, func(r *rig, bomb *explosive) {
			bomb.armed.Store(true)
			r.net.drop("")
		}, []string{"connected"}},
		{"as it hears of the end of a connection", func(r *rig, _ *explosive) {
			r.set.Clock = goroutinetest.OnUse(clock.Real(), goroutinetest.PanicIn("(*publisher).lost("))
		}, func(r *rig, _ *explosive) { r.net.drop("") }, []string{"connected", "reset", "connected"}},
		{"as it releases a message", nil, func(r *rig, _ *explosive) {
			if _, err := r.pub.Publish(r.t.Context(), message("orders", "", "before"), goroutinetest.Panic); err != nil {
				r.t.Errorf("Publish = %v, want that the broker has the message", err)
			}
		}, []string{"connected"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bubble(t, 1, topics(1, "orders"), func(t *testing.T, r *rig) {
				r.falls = true
				bomb := &explosive{}
				if tc.ready != nil {
					tc.ready(r, bomb)
				}
				r.open()
				r.connected()
				if tc.breaks != nil {
					tc.breaks(r, bomb)
					r.settled()
				}
				r.must("orders", "", "after")
				r.wantStates(tc.states...)
				r.panics.Once(t, r.told())
				r.pub.Close(t.Context())
				r.pub.mu.Lock()
				defer r.pub.mu.Unlock()
				if r.pub.under != 0 || len(r.pub.all) != 0 {
					t.Errorf("%d messages are still under way", len(r.pub.all))
				}
			})
		})
	}
}

// bad is a mechanism that panics at the answer of the broker.
type bad struct{}

func (bad) Name() string { return "BAD" }

func (b bad) Authenticate(context.Context, string) (sasl.Session, []byte, error) { return b, nil, nil }

func (bad) Challenge([]byte) (bool, []byte, error) {
	goroutinetest.Panic()
	return true, nil, nil
}

// TestPanicAtAChallenge checks that a panic at what the broker says to a sign-in is a
// connection that failed and no refusal by the broker.
func TestPanicAtAChallenge(t *testing.T) {
	conn := &messaging.Connection{Clock: clock.Real()}
	panics := messagingtest.Hear(conn)
	g := &guarded{Mechanism: bad{}, c: &client{conn: conn, lines: newLines(conn, watch{})}}
	s, _, err := g.Authenticate(t.Context(), brokerAt(0))
	if err != nil {
		t.Fatal(err)
	}
	done, _, err := s.Challenge([]byte("the answer"))
	if kind, reason := verdictOf(err); done || kind != resilience.KindConnect || reason != messaging.ReasonNone {
		t.Errorf("Challenge = %t, %v, want that the connection failed", done, err)
	}
	goroutinetest.CheckError(t, err)
	panics.Once(t, err)
}
