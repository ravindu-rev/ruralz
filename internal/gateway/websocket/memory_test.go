// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package websocket

import (
	"bytes"
	"errors"
	"net"
	"net/http"
	"runtime"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
)

// Tests for the memory of a session beside its messages: what decompressing one takes,
// and the envelope that opens a session on a shared connection.

// unzips is what the budget reserves for a direction that decompresses a message.
const unzips = 2 * stream.Reservation

// zipped has the hops of a session agree on compression, and its messages take their
// memory from b.
func zipped(b stream.Budget, p policies) func(*rigOptions) {
	return func(o *rigOptions) { o.Compression, o.window, o.budget, o.policies = true, 15, b, p }
}

// takes has p read whatever comes and say goodbye, as a server does, once the Node does.
// The channel is closed when it is done.
func (p peer) takes() <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			f, err := p.Read()
			if err != nil {
				return
			}
			if f.First == fin|closes {
				_, _ = p.Conn().Write(p.Encode(fin|closes, string(f.Payload)))
				p.Leave()
				return
			}
		}
	}()
	return done
}

// halves returns a compressed message that no reader has whole after its first part,
// with what the two parts decompress to.
func halves(t *testing.T) (first, last []byte, says string) {
	t.Helper()
	one, two := noise(1, 3000), noise(2, 3000)
	return append(deflated(t, one), 0, 0, 0xff, 0xff), deflated(t, two), string(one) + string(two)
}

// TestCompressedMessageTakesMemory checks that what it takes to decompress a message is
// reserved from its first byte to its last, whether a Policy reads the message or not and
// whichever peer sends it, and not while the session is idle. The heap has no more of it
// than that and the buffer that the message is copied through.
func TestCompressedMessageTakesMemory(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	for _, tt := range []struct {
		name string
		p    policies
		// idle is what the session has reserved between two messages.
		idle int64
	}{
		{"no Policy", nil, 0},
		{"a Policy", func(filter.Chunk) error { return nil }, stream.Reservation},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := &allocs.Gauge[emit.Stripe]{}
			b := body.NewBudget(8<<20, g)
			r := newRig(t, zipped(b, tt.p))
			first, last, says := halves(t)
			for way, p := range r.ways() {
				for i := range 2 {
					waitFor(t, "end of the message before", func() bool { return b.Used() == tt.idle })
					g.Watch()
					p[0].Write(p[0].Encode(rsv1|binry, string(first)))
					waitFor(t, "begin of the message", func() bool { return b.Used() == unzips })
					if tt.p == nil {
						// What is there of the message goes on at once.
						if f := p[1].Next(); f.First != rsv1|binry {
							t.Fatalf("%s: the message begins with %v", way, f)
						}
					}
					// The first message leaves the compressor of the Node.
					if g.Measure(); i > 0 && !raceEnabled && g.Heap.Over > bufferSize {
						t.Errorf("%s: the heap is %d bytes above what is reserved, want a buffer of %d at most", way, g.Heap.Over, bufferSize)
					}
					p[0].Write(p[0].Encode(fin|cont, string(last)))
					f := p[1].Next()
					if tt.p != nil && string(inflated(t, f.Payload)) != says {
						t.Errorf("%s: the message arrives as another one", way)
					}
				}
			}
			waitFor(t, "end of the last message", func() bool { return b.Used() == tt.idle })
		})
	}
}

// TestCompressedMessageWaits checks a compressed message that the budget has no room to
// decompress: its sender waits, while the messages of the other direction pass, until
// there is room. A session that ends meanwhile leaves nothing behind.
func TestCompressedMessageWaits(t *testing.T) {
	msg := strings.Repeat("compress me ", 1000)
	for _, tt := range []struct {
		name string
		p    policies
		idle int64
	}{
		{"no Policy", nil, 0},
		{"a Policy", func(filter.Chunk) error { return nil }, stream.Reservation},
	} {
		t.Run(tt.name, func(t *testing.T) {
			b := body.NewBudget(1<<20, nil)
			r := newRig(t, zipped(b, tt.p))
			free := b.Effective() - tt.idle
			if err := b.ReserveStream(free, 0); err != nil {
				t.Fatal(err)
			}
			zip := string(deflated(t, []byte(msg)))
			r.client.Write(r.client.Encode(fin|rsv1|text, zip))
			waitFor(t, "wait for memory", func() bool { return b.Waiting() == 1 })
			if n := b.Used(); n != b.Effective() {
				t.Errorf("%d bytes are reserved while the message waits, want no more than the %d of before", n, b.Effective())
			}
			r.upstream.Send(fin|text, "not compressed")
			r.client.Want(fin|text, "not compressed")
			b.ReleaseStream(free, 0)
			if f := r.upstream.Next(); f.First != fin|rsv1|text || string(inflated(t, f.Payload)) != msg {
				t.Errorf("the message arrives as %v", f)
			}
			waitFor(t, "end of the message", func() bool { return b.Used() == tt.idle })

			if err := b.ReserveStream(free, 0); err != nil {
				t.Fatal(err)
			}
			r.client.Write(r.client.Encode(fin|rsv1|text, zip))
			waitFor(t, "wait for memory", func() bool { return b.Waiting() == 1 })
			r.upstream.bye(CodeNormal, "")
			r.client.wantGoodbye(Close{Code: CodeNormal})
			r.upstream.wantGoodbye(Close{Code: CodeNormal})
			r.wantEnd(CodeNormal, "")
			if n := b.Waiting(); n != 0 || b.Used() != b.Effective() {
				t.Errorf("a session that is over has %d waits and %d bytes", n, b.Used()-free)
			}
		})
	}
}

// TestBrokenCompressedMessage checks a compressed message that ends the session in its
// middle, because it does not decompress, is over limits.maxChunkBytes or has lost its
// sender: nothing stays reserved for it.
func TestBrokenCompressedMessage(t *testing.T) {
	first, _, _ := halves(t)
	seen := func(filter.Chunk) error { return nil }
	for _, tt := range []struct {
		name string
		p    policies
		// ends is what the client does behind the first part of the message.
		ends func(r *rig)
		code Code
		rz   string
	}{
		{"no DEFLATE behind it", nil, func(r *rig) { r.client.Feed(r.client.Encode(fin|cont, "\xff\xff\xff\xff\xff")) }, CodeInvalidData, ""},
		{"no DEFLATE behind it, for a Policy", seen, func(r *rig) { r.client.Feed(r.client.Encode(fin|cont, "\xff\xff\xff\xff\xff")) }, CodeInvalidData, ""},
		{"more than a chunk may have", seen, func(r *rig) { r.client.Feed(r.client.Encode(cont, string(bytes.Repeat(first, 2)))) }, CodeTooLarge, stream.CodeTooLarge},
		{"no client any more", nil, func(r *rig) { r.client.Leave() }, CodeLost, ""},
		{"no client any more, for a Policy", seen, func(r *rig) { r.client.Leave() }, CodeLost, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			b := body.NewBudget(1<<20, nil)
			r := newRig(t, zipped(b, tt.p), func(o *rigOptions) { o.maxChunk = 8000 })
			r.client.Write(r.client.Encode(rsv1|binry, string(first)))
			waitFor(t, "begin of the message", func() bool { return b.Used() == unzips })
			gone := r.upstream.takes()
			tt.ends(r)
			if tt.code != CodeLost {
				r.client.wantGoodbye(Close{Code: tt.code})
			}
			r.wantEnd(tt.code, tt.rz)
			await(t, gone, "goodbye of the Upstream")
			if n := b.Used(); n > stream.Reservation || tt.p == nil && n != 0 {
				t.Errorf("%d bytes stay reserved for the message", n)
			}
		})
	}
}

// TestBlockedPieceHasOneBuffer checks a compressed piece that its peer does not take: the
// session has the one buffer for it that a piece takes which is not compressed.
func TestBlockedPieceHasOneBuffer(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector changes what small allocations take")
	}
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	r := newRig(t, func(o *rigOptions) { o.window = 15 })
	msg := string(noise(3, 20_000))
	// The first message leaves the compressor of the Node.
	r.client.Send(fin|binry, msg)
	r.upstream.Next()
	waitFor(t, "end of the write", func() bool { return !writing(r.up) })
	h := allocs.Watch()
	r.client.Send(fin|binry, msg)
	waitFor(t, "write to the Upstream", func() bool { return writing(r.up) })
	if h.Measure(0); h.Over > bufferSize+2*kib {
		t.Errorf("a piece that waits for the Upstream takes %d bytes, want a buffer of %d", h.Over, bufferSize)
	}
	if f := r.upstream.Next(); f.First != fin|rsv1|binry || string(inflated(t, f.Payload)) != msg {
		t.Errorf("the Upstream got %v", f)
	}
}

// TestSharedConnectionDecompresses checks what a shared connection has reserved to
// decompress envelopes: that for as long as it is there where its Upstream agreed on
// compression, and nothing where it did not. Without the room there is no dial.
func TestSharedConnectionDecompresses(t *testing.T) {
	for _, tt := range []struct {
		name   string
		window int
		want   int64
	}{
		{"an Upstream that compresses", 15, unzips},
		{"one that does not", 0, stream.Reservation},
	} {
		t.Run(tt.name, func(t *testing.T) {
			l := newLobby(t, func(o *lobbyOptions) { o.Compression, o.window = true, tt.window })
			u, g := l.first()
			waitFor(t, "place of a session", func() bool { return l.wire.Used() == tt.want })
			g.leave(u)
			l.pass(IdleTimeout)
			u.wantGoodbye(Close{Code: CodeNormal})
			l.waitConns(0)
			waitFor(t, "end of the connection", func() bool { return l.wire.Used() == 0 })
		})
	}
	t.Run("no room", func(t *testing.T) {
		l := newLobby(t, func(o *lobbyOptions) { o.Compression, o.wire = true, stream.Reservation })
		g := l.arrive()
		await(t, g.done, "answer to the client")
		if code, _ := errcode.CodeOf(g.failed); code != stream.CodeBudget || !errors.Is(g.failed, filter.ErrBudget) {
			t.Errorf("the client got its answer for %v, want %s", g.failed, stream.CodeBudget)
		}
		if n := l.wire.Used(); n != 0 || len(l.lines) != 0 {
			t.Errorf("%d bytes are reserved for a connection and %d opened, want none", n, len(l.lines))
		}
	})
}

// TestDirectSessionDecompresses checks a Route whose Upstream compresses, without a
// Policy that reads its messages: the session has nothing reserved but for a compressed
// message, however the two hops agreed.
func TestDirectSessionDecompresses(t *testing.T) {
	l := newLobby(t)
	s := pipeSettings()
	s.Compression = true
	near, far := net.Pipe()
	up := newPeer(t, far, false)
	l.server = l.e.NewServer(Config{
		Route: "chat-route", MaxMessage: l.o.maxChunk, Upstreams: map[string]Settings{"plain": s},
		Forward: &legs{res: &snapshot.UpstreamResponse{
			Status: http.StatusSwitchingProtocols, Header: http.Header{}, Body: &pipeSwitch{Conn: near}, Upstream: "plain",
		}},
	})
	g := l.arrive(func(v *visit) {
		v.bare = true
		v.r.Header.Set("Sec-WebSocket-Extensions", "permessage-deflate")
	})
	g.Send(fin|text, "as it is")
	up.Want(fin|text, "as it is")
	if n := l.budget.peak(); n != 0 {
		t.Errorf("%d bytes were reserved for a message that is not compressed", n)
	}
	first, last, says := halves(t)
	g.Write(g.Encode(rsv1|binry, string(first)))
	got := string(up.Next().Payload)
	if n := l.budget.Used(); n != unzips {
		t.Errorf("%d bytes are reserved with a compressed message in hand, want %d", n, unzips)
	}
	g.Write(g.Encode(fin|cont, string(last)))
	if got += string(up.Next().Payload); got != says {
		t.Errorf("the message arrives as %d other bytes", len(got))
	}
	waitFor(t, "end of the message", func() bool { return l.budget.Used() == 0 })
	g.bye(CodeNormal, "")
	up.wantGoodbye(Close{Code: CodeNormal})
	g.wantGoodbye(Close{Code: CodeNormal})
	g.wantOver(CodeNormal, "")
}

// opens returns the open envelopes of clients that make a long one, each a Work of its
// own: whatever a client sends of them has its memory before it is written.
func opens() []allocs.Work {
	var works []allocs.Work
	for name, o := range map[string]introduction{
		"a short one":            {route: "chat-ws", consumer: "partner-app", claims: []claim{{"sub", "user-42"}}, path: "/v1/chat/ws?room=7"},
		"a long path":            {route: "chat-ws", path: "/" + strings.Repeat("a", 60_000)},
		"a query full of quotes": {route: "chat-ws", path: "/?" + strings.Repeat(`"`, 60_000)},
		"a long claim":           {route: "chat-ws", claims: []claim{{"groups", strings.Repeat("\x01", 20_000)}}, path: "/"},
		"a long subprotocol":     {route: "chat-ws", path: "/", offers: []string{"chat.v1", strings.Repeat("a", 60_000)}},
		"a claim with many values": {
			route: "chat-ws", path: "/", claims: []claim{{"groups", func() (list []any) {
				for range 10_000 {
					list = append(list, "g")
				}
				return list
			}()}},
		},
	} {
		works = append(works, allocs.Work{Name: name, Do: func(b *allocs.Ledger) (any, int64, error) {
			open, err := o.envelope(sessionID, 1<<20, b)
			return open.text, int64(sizeOf(open.text)), err
		}})
	}
	return works
}

// TestOpenEnvelopeTakesMemory checks that the open envelope of a session has its memory
// before it is written, and no more than it takes.
func TestOpenEnvelopeTakesMemory(t *testing.T) { allocs.CheckFirst(t, opens()...) }

// TestOpenEnvelopeWithoutMemory checks an open envelope that the budget has no room for.
func TestOpenEnvelopeWithoutMemory(t *testing.T) { allocs.CheckRefusals(t, opens()...) }
