// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package grpc_test

import (
	"context"
	"io"
	"math/rand/v2"
	"net/http"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"google.golang.org/grpc"

	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockgrpc"
)

// noise returns n bytes that no compression makes shorter.
func noise(n int) string {
	b := make([]byte, n)
	_, _ = rand.NewChaCha8([32]byte{1}).Read(b)
	return string(b)
}

// room leaves the messages of unary calls k increments of the budget, or all there are
// where k is negative.
func (n *node) room(k int64) {
	if k < 0 {
		n.budget.SetExternal(0)
		return
	}
	n.budget.SetExternal(n.budget.Total() - n.budget.StreamShare() - k*body.Increment)
}

// zipping returns h for an Upstream that compresses whatever it sends.
func zipping(h mockgrpc.Handler) mockgrpc.Handler {
	return func(c *mockgrpc.Call) error {
		if err := grpc.SetSendCompressor(c.Context(), "gzip"); err != nil {
			return err
		}
		return h(c)
	}
}

// TestReplyMemory: a reply that is larger than what an Upstream may send unasked is
// reserved before it comes, next to the copy that the Node makes of it, and so is one
// that is compressed before it is decompressed. A call that the budget has no room for
// ends with RZ-RT-004 (docs/architecture/07-multi-protocol.md "Memory of messages").
func TestReplyMemory(t *testing.T) {
	const size = 3*body.Increment + body.Increment/4
	for _, tc := range []struct {
		name, reply string
		zips        bool
		// least is what the call needs of the budget: an increment for its message, and
		// for the reply what the transport has of it and the first increment of the copy.
		least int64
	}{
		{"as it is", noise(size), false, 1 + 4 + 1},
		// 48 KiB to decompress with, and both forms of the reply, in one sum.
		{"compressed", noise(size), true, 1 + 9},
		{"compressed to little", strings.Repeat("g", size), true, 1 + 5},
	} {
		h := mockgrpc.Unary(func(*mockgrpc.Call, []byte) ([]byte, error) { return []byte(item(tc.reply, 0)), nil })
		if tc.zips {
			h = zipping(h)
		}
		n := newNode(t, cart(t, "", serve(t, h).Addr()))
		for _, p := range every() {
			t.Run(tc.name+" in "+string(p), func(t *testing.T) {
				short, msg := p == connectRPC, item("pen", 2)
				if !short {
					msg = enveloped(0, msg)
				}
				for less, want := range map[int64]connect.Code{1: connect.CodeUnavailable, 0: 0} {
					n.room(tc.least - less)
					code, text, _ := n.plain(2).post(t, cartPut, p.media("proto", short), msg, nil).ended(t, p, short)
					n.room(-1)
					if code != want || want != 0 && text != titled("RZ-RT-004") {
						t.Errorf("with %d increments less than it needs the call ended with %v %q, want %v", less, code, text, want)
					}
					n.lastRecord()
					if used := n.budget.Used(); used != 0 {
						t.Errorf("%d bytes are held after the call", used)
					}
				}
			})
		}
	}
}

// TestEndOfAWait: a stream whose message of the Upstream waits for its memory ends when
// its client leaves and when the time of the call is over, and has nothing of the budget
// then. The Upstream learns of it.
func TestEndOfAWait(t *testing.T) {
	over := make(chan struct{}, 1)
	s := serve(t, func(c *mockgrpc.Call) error {
		m, err := c.Recv()
		if err == nil {
			err = c.Send(m)
		}
		if err == nil {
			_, err = c.Recv()
		}
		if err == nil {
			err = c.Send([]byte(noise(4 * body.Increment)))
		}
		<-c.Context().Done()
		over <- struct{}{}
		return err
	})
	n := newNode(t, opaque("", s.Addr()))
	for _, p := range every() {
		t.Run(string(p), func(t *testing.T) {
			ctx, leave := context.WithCancel(within(t))
			defer leave()
			st := n.plain(2).client(p).of(cartChat).CallBidiStream(ctx)
			e := echoed{t, st}
			defer e.close()
			e.say("a")
			e.hear("a")
			rest := n.budget.Effective() - n.budget.Used()
			if err := n.budget.ReserveStream(rest, 0); err != nil {
				t.Fatal(err)
			}
			defer n.budget.ReleaseStream(rest, 0)
			e.say("more")
			n.eventually("the message to wait for room", func() bool { return n.budget.Waiting() == 1 })
			leave()
			// The client of net/http says so once nobody reads the answer any more.
			e.close()
			select {
			case <-over:
			case <-within(t).Done():
				t.Error("the Upstream never learns that the call is over")
			}
			n.lastRecord()
			if used := n.budget.Used(); used != rest || n.budget.Waiting() != 0 {
				t.Errorf("%d bytes are held after the stream, and %d wait", used-rest, n.budget.Waiting())
			}
		})
	}
}

// TestBrokenMessageOfTheUpstream: a message that says it is compressed and is not ends
// the call as an Upstream does that breaks its answer off.
func TestBrokenMessageOfTheUpstream(t *testing.T) {
	whole := gzipped(t, strings.Repeat("g", 100<<10))
	for name, sent := range map[string]string{
		"no gzip": noise(100), "cut short": whole[:len(whole)-9], "a wrong checksum": whole[:len(whole)-8] + "no check",
		"nothing": "", "large and no gzip": noise(200 << 10),
	} {
		addr := raws(t, func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			h := w.Header()
			h.Set("Content-Type", "application/grpc")
			h.Set("Grpc-Encoding", "gzip")
			h.Set("Trailer", "Grpc-Status")
			_, _ = io.WriteString(w, enveloped(1, sent))
			h.Set("Grpc-Status", "0")
		})
		n := newNode(t, cart(t, "", addr))
		for _, p := range every() {
			for _, m := range []struct {
				shape, path string
				kind        connect.StreamType
				code        string
			}{{"unary", cartPut, unaryKind, "RZ-UP-004"}, {"stream", cartWatch, connect.StreamTypeServer, "RZ-UP-009"}} {
				t.Run(name+", "+m.shape+" in "+string(p), func(t *testing.T) {
					r := n.plain(2).client(p).call(within(t), m.path, m.kind, nil, item("pen", 2))
					want := outcome{m.code, connect.CodeUnavailable, http.StatusBadGateway}
					if r.code != want.status || r.message != want.text() || len(r.msgs) > 0 {
						t.Errorf("the call ended with %v, want %v %q", r, want.status, want.text())
					}
					if rec := n.lastRecord(); rec.Code != m.code {
						t.Errorf("the access record has the code %q, want %q", rec.Code, m.code)
					}
					if used := n.budget.Used(); used != 0 {
						t.Errorf("%d bytes are held after the call", used)
					}
				})
			}
		}
	}
}
