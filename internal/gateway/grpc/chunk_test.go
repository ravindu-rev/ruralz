// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package grpc_test

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockgrpc"
)

// TestChunkPolicies: the onChunk Policies of a Route and of its Upstream see each
// message of a stream in either direction, those of the Upstream nearest to it, and
// what one of them writes goes on in its place. An emptied one is an empty message
// (docs/architecture/03-data-plane.md "Streaming").
func TestChunkPolicies(t *testing.T) {
	var got notes
	s := serve(t, func(c *mockgrpc.Call) error {
		for {
			m, err := c.Recv()
			if errors.Is(err, io.EOF) {
				return nil
			}
			if err != nil {
				return err
			}
			got.add(string(m))
			if err := c.Send([]byte("(" + string(m) + ")")); err != nil {
				return err
			}
		}
	})
	mark := func(name string) hook {
		return func(_ context.Context, _ phase.Phase, x filter.Exchange) filter.Result {
			c := x.Chunk()
			next := string(c.Data()) + name + ">"
			if c.ToClient() {
				next = string(c.Data()) + "<" + name
			}
			if strings.HasPrefix(next, "none") {
				next = ""
			}
			if err := c.Replace([]byte(next)); err != nil {
				return filter.Undecided("", err)
			}
			return filter.Next()
		}
	}
	b := bundle{docs: []string{upstreamDoc("shop", attached("leg"), s.Addr()), routeDoc("cart", "", "shop", attached("route"))}}
	n := newNode(t, b.hooked("leg", "", mark("u"), phase.OnChunk).hooked("route", "", mark("r"), phase.OnChunk))
	for _, w := range []wire{n.plain(2), n.secure(3)} {
		for _, p := range every() {
			if p == nativeGRPC && w.major == 3 {
				continue
			}
			t.Run(w.name+" "+string(p), func(t *testing.T) {
				r := w.client(p).call(within(t), cartChat, connect.StreamTypeBidi, nil, "a", "none", "c")
				if want := []string{"(ar>u>)<u<r", "(u>)<u<r", "(cr>u>)<u<r"}; r.err != nil || !slices.Equal(r.msgs, want) {
					t.Errorf("the call ended with %v, want %q", r, want)
				}
				if g, want := got.take(), []string{"ar>u>", "u>", "cr>u>"}; !slices.Equal(g, want) {
					t.Errorf("the Upstream got %q, want %q", g, want)
				}
				if last := n.lastRecord(); !last.Messages || last.MessagesIn != 3 || last.MessagesOut != 3 {
					t.Errorf("the access record counts %d and %d messages, want 3 and 3", last.MessagesIn, last.MessagesOut)
				}
			})
		}
	}
}

// TestChunkPolicyEndsStream: a Policy ends a stream after the message in hand, in
// either direction, as if it were complete or with an RZ code, which the client
// gets as a status. The message goes on before that, and the Upstream learns that
// the call is over (docs/architecture/07-multi-protocol.md "Termination per
// protocol").
func TestChunkPolicyEndsStream(t *testing.T) {
	var got notes
	over := make(chan struct{}, 64)
	s := serve(t, func(c *mockgrpc.Call) error {
		for {
			m, err := c.Recv()
			if errors.Is(err, io.EOF) {
				<-c.Context().Done()
				err = c.Context().Err()
			}
			if err != nil {
				over <- struct{}{}
				return err
			}
			got.add(string(m))
			if string(m) == "quiet" {
				continue
			}
			if err := c.Send(append([]byte("re "), m...)); err != nil {
				over <- struct{}{}
				return err
			}
		}
	})
	hook := func(_ context.Context, _ phase.Phase, x filter.Exchange) filter.Result {
		c := x.Chunk()
		text := string(c.Data())
		switch text {
		case "stop", "re halt":
			c.End("")
		case "refuse", "re deny":
			c.End("RZ-RT-017")
		case "re drop":
			if err := c.Replace(nil); err != nil {
				return filter.Undecided("", err)
			}
			c.End("RZ-RL-001")
		case "re fail":
			return filter.Undecided("", errors.New("no idea"))
		}
		return filter.Next()
	}
	nodes := map[string]*node{}
	for _, mode := range []string{"open", "closed"} {
		nodes[mode] = newNode(t, opaque(attached("hook"), s.Addr()).hooked("hook", "  failureMode: "+mode+"\n", hook, phase.OnChunk))
	}
	for _, tc := range []struct {
		name, mode string
		// sent are the messages of the client, which stays there after them, and msgs
		// what it gets.
		sent, msgs []string
		code       connect.Code
		message    string
	}{
		{name: "complete, by the client's", sent: []string{"a", "stop"}, msgs: []string{"re a"}},
		{name: "refused, by the client's", sent: []string{"refuse"}, code: connect.CodeInvalidArgument, message: titled("RZ-RT-017")},
		{name: "complete, by the Upstream's", sent: []string{"halt"}, msgs: []string{"re halt"}},
		{name: "refused, by the Upstream's", sent: []string{"deny"}, msgs: []string{"re deny"}, code: connect.CodeInvalidArgument, message: titled("RZ-RT-017")},
		{name: "refused, without the message", sent: []string{"drop"}, msgs: []string{""}, code: connect.CodeResourceExhausted, message: titled("RZ-RL-001")},
		{name: "undecided", mode: "closed", sent: []string{"fail"}, code: connect.CodeUnavailable, message: "RZ-PLG-001: Bad Gateway"},
		{name: "undecided, open", sent: []string{"fail", "halt"}, msgs: []string{"re fail", "re halt"}},
	} {
		if tc.mode == "" {
			tc.mode = "open"
		}
		n := nodes[tc.mode]
		for _, p := range every() {
			t.Run(tc.name+" "+string(p), func(t *testing.T) {
				st := n.plain(2).client(p).of(cartChat).CallBidiStream(within(t))
				r := &reply{}
				receive := func() bool {
					m, err := st.Receive()
					if err != nil {
						r.ended(err)
						return false
					}
					r.msgs = append(r.msgs, string(m.b))
					return true
				}
				for i, m := range tc.sent {
					if err := st.Send(&raw{[]byte(m)}); err != nil {
						t.Fatal(err)
					}
					if i < len(tc.sent)-1 {
						receive()
					}
				}
				for receive() {
				}
				if r.code != tc.code || r.message != tc.message {
					t.Errorf("the call ended with %v, want %v %q", r, tc.code, tc.message)
				}
				// The Upstream may have answered the last message of the client before
				// the call was over.
				if !slices.Equal(r.msgs[:min(len(r.msgs), len(tc.msgs))], tc.msgs) || len(r.msgs) > len(tc.msgs)+1 {
					t.Errorf("the client got %q, want %q", r.msgs, tc.msgs)
				}
				_ = st.CloseRequest()
				_ = st.CloseResponse()
				select {
				case <-over:
				case <-within(t).Done():
					t.Error("the Upstream never learns that the call is over")
				}
				// The last message went out ahead of the reset that ends the call, but
				// the library of the Upstream drops what it did not read by then.
				if g := got.take(); len(g) < len(tc.sent)-1 || !slices.Equal(g, tc.sent[:min(len(g), len(tc.sent))]) {
					t.Errorf("the Upstream got %q, want %q", g, tc.sent)
				}
				if last := n.lastRecord(); last.Status != int(tc.code) {
					t.Errorf("the access record has the status %d, want %d", last.Status, tc.code)
				}
			})
		}
	}
}
