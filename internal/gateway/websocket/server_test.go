// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package websocket

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/filtertest"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
)

// jsonTree is the claims of a token as the tree that a JSON document is read into, and
// native is that of a token that has no such tree.
type (
	jsonTree struct{ tree any }
	native   struct {
		v   any
		err error
	}
)

// IsNull implements expr.Value.
func (v jsonTree) IsNull() bool { return v.tree == nil }

// AppendBody implements expr.Value.
func (jsonTree) AppendBody(dst []byte) ([]byte, error) { return dst, nil }

// Native implements expr.Value.
func (jsonTree) Native() (any, error) { return nil, errors.New("a copy that nobody needs") }

// Tree implements expr.Tree.
func (v jsonTree) Tree() any { return v.tree }

// IsNull implements expr.Value.
func (v native) IsNull() bool { return v.v == nil }

// AppendBody implements expr.Value.
func (native) AppendBody(dst []byte) ([]byte, error) { return dst, nil }

// Native implements expr.Value.
func (v native) Native() (any, error) { return v.v, v.err }

// TestOpenEnvelope checks what an Upstream learns of a client, once and nowhere else
// (docs/architecture/07-multi-protocol.md "Envelope format"): the Route, the Consumer
// or null, the claims that websocket.claims names and the token has, and the path with
// the query as the request Phases left them. TestOpenEnvelopeNamesTheSubprotocol has the
// rest.
func TestOpenEnvelope(t *testing.T) {
	token := map[string]any{
		"sub": "u1", "scope": []any{"read", "write"}, "level": json.Number("3"), "admin": false, "nothing": nil,
		"address": map[string]any{"zip": "1", "city": "a\"b"}, "secret": "not asked for",
	}
	for _, tt := range []struct {
		name   string
		x      *filtertest.Exchange
		claims []string
		want   string
	}{
		{"a client nobody knows", &filtertest.Exchange{PathV: "/chat"}, []string{"sub"}, `"consumer":null,"claims":{},"path":"/chat"`},
		{
			"a Consumer without a token",
			&filtertest.Exchange{PathV: "/chat", Ident: &filter.Identity{Consumer: &expr.Consumer{Name: "acme"}}},
			[]string{"sub"},
			`"consumer":"acme","claims":{},"path":"/chat"`,
		},
		{
			"a token without a Consumer",
			&filtertest.Exchange{PathV: "/chat", Ident: &filter.Identity{Claims: jsonTree{token}}},
			[]string{"sub"},
			`"consumer":null,"claims":{"sub":"u1"},"path":"/chat"`,
		},
		{
			"claims of every kind in the order of their names in the Upstream",
			&filtertest.Exchange{PathV: "/chat", Ident: &filter.Identity{Claims: jsonTree{token}}},
			[]string{"scope", "level", "absent", "admin", "nothing", "address"},
			`"consumer":null,"claims":{"scope":["read","write"],"level":3,"admin":false,"nothing":null,"address":{"city":"a\"b","zip":"1"}},"path":"/chat"`,
		},
		{
			"claims without a tree",
			&filtertest.Exchange{PathV: "/chat", Ident: &filter.Identity{Claims: native{v: token}}},
			[]string{"sub"},
			`"consumer":null,"claims":{"sub":"u1"},"path":"/chat"`,
		},
		{
			"claims that nobody asked for",
			&filtertest.Exchange{PathV: "/chat", Ident: &filter.Identity{Claims: jsonTree{token}}},
			nil,
			`"consumer":null,"claims":{},"path":"/chat"`,
		},
		{
			"a token that is no object",
			&filtertest.Exchange{PathV: "/chat", Ident: &filter.Identity{Claims: jsonTree{"sub"}}},
			[]string{"sub"},
			`"consumer":null,"claims":{},"path":"/chat"`,
		},
		{
			"a query",
			&filtertest.Exchange{PathV: "/chat", Msg: &filtertest.Message{PathV: "/chat", Query: "room=1&x=\"y\""}},
			nil,
			`"consumer":null,"claims":{},"path":"/chat?room=1&x=\"y\""`,
		},
		{
			"a path that a Policy rewrote",
			&filtertest.Exchange{PathV: "/chat", Msg: &filtertest.Message{PathV: "/rooms/1", Query: "a=b"}},
			nil,
			`"consumer":null,"claims":{},"path":"/rooms/1?a=b"`,
		},
		{
			"a path that is no UTF-8",
			&filtertest.Exchange{PathV: "/caf\xe9/\u00e9"},
			nil,
			`"consumer":null,"claims":{},"path":"/caf%E9/` + "\u00e9" + `"`,
		},
	} {
		o, err := introductionOf(tt.x, "chat-route", tt.claims)
		if err != nil {
			t.Fatalf("%s: %v", tt.name, err)
		}
		open, err := o.envelope(sessionID, 1<<20, new(allocs.Ledger))
		if err != nil {
			t.Fatalf("%s: %v", tt.name, err)
		}
		if got, want := open.settle(""), `{"type":"open","session":"`+sessionID+`","route":"chat-route",`+tt.want+`,"subprotocol":null}`; string(got) != want {
			t.Errorf("%s: the open envelope is %s, want %s", tt.name, got, want)
		}
	}
	bad := errors.New("no value")
	x := &filtertest.Exchange{Ident: &filter.Identity{Claims: native{err: bad}}}
	if _, err := introductionOf(x, "chat-route", []string{"sub"}); !errors.Is(err, bad) {
		t.Errorf("claims that cannot be read = %v, want %v", err, bad)
	}
}

// TestSessionThatNeverBegins checks each reason for which a client of a shared
// connection gets no session: what it is answered with, that the Upstream never hears
// of it, and that nothing is kept for it. The response Phases run once, so whatever the
// Node itself refuses the session for comes before they run on the 101: they then run on
// the error.
func TestSessionThatNeverBegins(t *testing.T) {
	claimed := func(n int) func(*visit) {
		return func(v *visit) {
			v.x.Ident = &filter.Identity{Claims: jsonTree{map[string]any{"groups": strings.Repeat("g", n)}}}
		}
	}
	offering := func(n int) func(*visit) {
		return func(v *visit) { v.r.Header["Sec-Websocket-Protocol"] = []string{"chat.v1, " + strings.Repeat("s", n)} }
	}
	full := errcode.Wrap("RZ-RT-005", errors.New("the share is full"))
	for _, tt := range []struct {
		name  string
		total int64
		visit func(*visit)
		// change changes the Node before the client comes.
		change func(l *lobby)
		code   string
		// status is what the client gets of the Server itself.
		status int
	}{
		{name: "no room among the long-lived operations", visit: func(v *visit) { v.refused = full }, code: "RZ-RT-005"},
		{name: "no bytes for its messages", total: 32 * kib, visit: func(*visit) {}, code: "RZ-RT-004"},
		{name: "no bytes for its open envelope", total: 64 * kib, visit: claimed(100 * kib), code: "RZ-RT-004"},
		{name: "an open envelope over the limit", visit: claimed(224 * kib), code: "RZ-RT-013"},
		{name: "no bytes for its subprotocol", total: 64 * kib, visit: offering(100 * kib), code: "RZ-RT-004"},
		{name: "a subprotocol that takes the open envelope over the limit", visit: offering(224 * kib), code: "RZ-RT-013"},
		{
			name: "no entropy for its id", visit: func(*visit) {}, code: "RZ-RT-025",
			change: func(l *lobby) { l.e.entropy = iotest.ErrReader(errors.New("no entropy")) },
		},
		{
			name: "claims that JSON has no form for", code: "RZ-RT-025",
			visit: func(v *visit) {
				v.x.Ident = &filter.Identity{Claims: jsonTree{map[string]any{"groups": struct{}{}}}}
			},
		},
		{
			name: "a Policy that answers", visit: func(v *visit) {
				v.answer = &snapshot.Reply{Status: http.StatusForbidden, Generated: true}
			},
		},
		{name: "a Policy that takes the 101 back", visit: func(v *visit) { v.answer = &snapshot.Reply{Status: http.StatusOK} }},
		{name: "a snapshot that ended first", visit: func(v *visit) { v.refuse = "RZ-RT-014" }, status: http.StatusServiceUnavailable},
	} {
		t.Run(tt.name, func(t *testing.T) {
			l := newLobby(t, capped(32*kib), func(o *lobbyOptions) {
				o.Claims = []string{"groups"}
				if tt.total > 0 {
					o.total = tt.total
				}
			})
			u, other := l.first()
			if tt.change != nil {
				tt.change(l)
			}
			g := l.arrive(tt.visit)
			await(t, g.done, "answer to the client")
			code, _ := errcode.CodeOf(g.failed)
			if code != tt.code || g.answered != (tt.status == 0) || g.w.status != tt.status || g.status != 0 {
				t.Errorf("the client got an answer (%t) for %v with status %d, want %q", g.answered, g.failed, g.w.status, tt.code)
			}
			switched := 0
			if tt.code == "" {
				switched = 1
			}
			if len(g.asked) != switched {
				t.Errorf("the response Phases ran on %d answers of 101, want %d", len(g.asked), switched)
			}
			u.wantWorks(other)
			if n, held := l.ep.sessions.Load(), l.budget.Used(); n != 1 || held != stream.Reservation {
				t.Errorf("%d sessions are counted and %d KiB reserved, want one with 32", n, held/kib)
			}
		})
	}
}

// TestDialWithoutBudget checks a connection that the Node has no bytes for: the session
// that would open it is refused, and the next one tries again.
func TestDialWithoutBudget(t *testing.T) {
	l := newLobby(t, func(o *lobbyOptions) { o.wire = 32 * kib })
	if err := l.wire.ReserveStream(32*kib, 0); err != nil {
		t.Fatal(err)
	}
	g := l.arrive()
	await(t, g.done, "answer to the client")
	if code, _ := errcode.CodeOf(g.failed); code != "RZ-RT-004" {
		t.Errorf("the client got its answer for %v, want RZ-RT-004", g.failed)
	}
	l.wire.ReleaseStream(32*kib, 0)
	u, g := l.first()
	u.wantWorks(g)
}

// split is a Forwarder that has each leg go to the Upstream whose turn it is.
type split struct{ legs chan snapshot.Forwarder }

// Forward implements snapshot.Forwarder.
func (s split) Forward(ctx context.Context, o *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
	return (<-s.legs).Forward(ctx, o)
}

// TestServerOfBothModes checks a Route with an Upstream in each mode: a session has the
// mode of the one that balancing sends it to.
func TestServerOfBothModes(t *testing.T) {
	l := newLobby(t)
	next := split{legs: make(chan snapshot.Forwarder, 2)}
	l.server = l.e.NewServer(Config{
		Route: "chat-route", Forward: next, MaxMessage: l.o.maxChunk,
		Upstreams: map[string]Settings{"chat": l.o.Settings, "plain": pipeSettings()},
	})
	next.legs <- l
	u, shared := l.first()

	near, far := net.Pipe()
	direct := newPeer(t, far, false)
	next.legs <- &legs{res: &snapshot.UpstreamResponse{Status: http.StatusSwitchingProtocols, Header: http.Header{}, Body: &pipeSwitch{Conn: near}, Upstream: "plain"}}
	g := l.arrive(func(v *visit) { v.bare = true })
	g.Send(fin|text, "as it is")
	direct.Want(fin|text, "as it is")
	direct.Send(fin|text, "and back")
	g.Want(fin|text, "and back")

	u.wantWorks(shared)
	g.bye(4001, "")
	direct.wantGoodbye(Close{Code: 4001})
	g.wantGoodbye(Close{Code: 4001})
	g.wantOver(4001, "")
	if g.in != 1 || g.out != 1 {
		t.Errorf("%d messages came from the client in direct mode and %d went to it, want 1 and 1", g.in, g.out)
	}
	u.wantWorks(shared)
	shared.leave(u)
}
