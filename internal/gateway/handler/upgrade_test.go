// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"net/http"
	"slices"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/testkit/wspeer"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestTransformOfAnUpgrade covers docs/architecture/07-multi-protocol.md "Session
// lifecycle" for a transform.request that reads no body, with the Filters of the release:
// it runs once on the upgrade that begins a session, for the Gateway as for the Route. The
// Upstream gets the path, the query and the fields that are left with the handshake of a
// direct session, and the path and the query in the open envelope of one that shares its
// connection. One that fails refuses the session before there is a leg.
func TestTransformOfAnUpgrade(t *testing.T) {
	rewrite := func(name, prefix, extra string) ruled {
		return ruled{name, policy(name, v1alpha1.PolicyTypeTransformRequest, `{
    set: [
      {target: path, valueExpression: "'/`+prefix+`' + request.path"},
      {target: query, name: `+prefix+`, valueExpression: "request.headers['x-tenant']"},
      {target: header, name: x-`+prefix+`, valueExpression: "request.headers['x-tenant']"},
    ],
    remove: [{target: query, name: token}, {target: header, name: x-internal}]}`, extra)}
	}
	for _, tt := range []struct {
		name           string
		gateway, route []ruled
		fields         []string
		// uri is the target that the Upstream gets, and header fields of a direct
		// session's handshake, with nil for one that is not there; code is the refusal of the
		// client instead.
		uri    string
		header http.Header
		code   string
	}{
		{
			name: "of the Route", route: []ruled{rewrite("own", "r", "")}, uri: "/r/chat?room=7&r=acme",
			header: http.Header{"X-R": {"acme"}, "X-Internal": nil, "X-Kept": {"1"}},
		},
		{
			name: "of the Gateway", gateway: []ruled{rewrite("all", "g", "")}, uri: "/g/chat?room=7&g=acme",
			header: http.Header{"X-G": {"acme"}, "X-Internal": nil, "X-Kept": {"1"}},
		},
		{
			name: "of both", gateway: []ruled{rewrite("all", "g", "")}, route: []ruled{rewrite("own", "r", "")}, uri: "/r/g/chat?room=7&g=acme&r=acme",
			header: http.Header{"X-G": {"acme"}, "X-R": {"acme"}, "X-Internal": nil},
		},
		{
			name: "that does not apply", route: []ruled{rewrite("own", "r", "  when: request.method == 'POST'\n")}, uri: "/chat?token=secret&room=7",
			header: http.Header{"X-R": nil, "X-Internal": {"1"}},
		},
		{name: "that fails", route: []ruled{rewrite("own", "r", "")}, fields: []string{"X-Internal", "1"}, code: "RZ-RT-011"},
	} {
		for _, shared := range []bool{false, true} {
			name := tt.name + "/direct"
			upstream := "  protocol: websocket\n  endpoints:\n    - address: \"chat.example:9000\"\n"
			if shared {
				name, upstream = tt.name+"/on a shared connection", sharedChat+"    - address: \"chat.example:9000\"\n"
			}
			t.Run(name, func(t *testing.T) {
				var docs []string
				lines := func(rules []ruled) string {
					if len(rules) == 0 {
						return ""
					}
					var names []string
					for _, r := range rules {
						names, docs = append(names, r.name), append(docs, r.doc)
					}
					return attached(names...)
				}
				gateway, route := lines(tt.gateway), lines(tt.route)
				n := talks{edge: gateway, docs: append(docs,
					resource("Upstream", "chat", upstream),
					resource("Route", "chat", "  match:\n    path:\n      exact: /chat\n  upstreams:\n    - name: chat\n"+route),
				)}.open(t)
				timers := n.clk.Pending()
				defer waitUntil(t, "the end of everything about the session", func() bool {
					return n.units.InUse() == 0 && n.units.LongLived() == 0 && pins(n.active) == 0 && n.budget.Used() == 0 && n.clk.Pending() == timers
				})
				fields := tt.fields
				if fields == nil {
					fields = []string{"X-Tenant", "acme", "X-Internal", "1", "X-Kept", "1"}
				}
				g := n.join("/chat?token=secret&room=7", "", fields...)
				if tt.code != "" {
					<-g.over
					wantProblem(t, result{ResponseRecorder: g.w.ResponseRecorder}, http.StatusServiceUnavailable, tt.code)
					if got := n.ups.take(); len(got) != 0 {
						t.Errorf("the Upstream got %+v", got)
					}
					return
				}
				s := n.socket()
				if shared {
					u := wspeer.Mux{Peer: s.Peer}
					open := u.WantOpen()
					if open.Path != tt.uri || s.asked.uri != "/" {
						t.Errorf("the session has the path %q on a connection to %q, want %q on one to /", open.Path, s.asked.uri, tt.uri)
					}
					works(g.Peer, u, open.Session)
					g.leaves()
					u.WantClosed(open.Session, 1000, "")
					s.Leave()
					return
				}
				if s.asked.uri != tt.uri {
					t.Errorf("the handshake is for %q, want %q", s.asked.uri, tt.uri)
				}
				for name, want := range tt.header {
					if got := s.asked.header[name]; !slices.Equal(got, want) {
						t.Errorf("the handshake has %s %q, want %q", name, got, want)
					}
				}
				g.Send(inText, "hello")
				s.Want(inText, "hello")
				g.Bye(1000, "")
				s.WantGoodbye(1000, "")
				g.ends(1000, "")
			})
		}
	}
}
