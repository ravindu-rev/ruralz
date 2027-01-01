// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"crypto/pbkdf2"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/testkit/wspeer"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Tests for docs/architecture/08-security-and-identity.md "Credentials of a page that
// opens a WebSocket", with the Filters of the release.

// offered returns the subprotocol in which the script of a page sends credential.
func offered(credential string) string {
	return "ruralz.credential." + base64.RawURLEncoding.EncodeToString([]byte(credential))
}

// keyRule returns an auth.api-key Policy, and the Consumer acme with the key callerKey.
func keyRule() (ruled, string) {
	sum := sha256.Sum256([]byte(callerKey))
	return ruled{"signs-in", policy("signs-in", v1alpha1.PolicyTypeAuthAPIKey, "{}", "")},
		resource("Consumer", "acme", "  credentials:\n    apiKeys:\n      - name: page\n        hash: \"sha256:"+hex.EncodeToString(sum[:])+"\"\n")
}

// admitting returns a Node whose sessions begin with the auth Policy rule, each on a Route
// of its own: /graphql for operations, /chat on a connection that they share, and /direct
// on one of their own. The pages of another origin may open them without credentials of a
// user. The 101 has the name that user gives the client in X-User, and in X-Offers what a
// Policy behind the auth Policy finds in the list of subprotocols.
func admitting(t *testing.T, rule ruled, user string, replace map[v1alpha1.PolicyType]filter.Factory, docs ...string) *served {
	t.Helper()
	rules := []ruled{
		rule,
		corsRule(`{allowOrigins: ["https://shop.example"], allowMethods: [GET]}`, ""),
		fieldRule("tells", `{response: {set: [
    {name: X-User, valueExpression: "`+user+`"},
    {name: X-Offers, valueExpression: "'sec-websocket-protocol' in request.headers ? request.headers['sec-websocket-protocol'] : 'none'"}]}}`),
	}
	var names []string
	for _, r := range rules {
		names, docs = append(names, r.name), append(docs, r.doc)
	}
	// A Route that sees a credential in the list takes the handshake from the others.
	leak := "    when: \"'sec-websocket-protocol' in request.headers && request.headers['sec-websocket-protocol'].lowerAscii().contains('credential')\"\n"
	return talks{route: attached(names...), replace: replace, docs: append(docs,
		resource("Upstream", "chat", speaking("chat.v2")+"    - address: \"chat.example:9000\"\n"),
		resource("Route", "chat", "  match:\n    path:\n      exact: /chat\n  upstreams:\n    - name: chat\n"+attached(names...)),
		resource("Upstream", "direct", "  protocol: websocket\n  endpoints:\n    - address: \"direct.example:9000\"\n"),
		resource("Route", "direct", "  match:\n    path:\n      exact: /direct\n  upstreams:\n    - name: direct\n"+attached(names...)),
		resource("Route", "leaks", "  match:\n    path:\n      prefix: /\n"+leak+"  upstreams:\n    - name: direct\n"),
	)}.open(t)
}

// TestCredentialOfAPage covers the session of a page of another origin that sends its
// credential beside its subprotocol, for each auth Policy that reads one and for each way
// to serve a session: the Policy lets the client in as with a header field, the 101 selects
// the other subprotocol, and nobody else gets to see the credential: no match.when, Policy or
// Upstream, and neither the access log, /tap nor the process log.
func TestCredentialOfAPage(t *testing.T) {
	signer, acme := keyRule()
	salt := []byte("0123456789abcdef")
	derived, err := pbkdf2.Key(sha256.New, "pa:ss", salt, 600_000, sha256.Size)
	if err != nil {
		t.Fatal(err)
	}
	factory, trust, token := issued(t, clocktest.New(beyondDeadlines()))
	config, err := json.Marshal(trust)
	if err != nil {
		t.Fatal(err)
	}
	enc := base64.RawURLEncoding.EncodeToString
	ways := append(hosts(), host{name: "a session on a connection of its own", target: "/direct?room=7", serve: func(n *served, g *guest) {
		s := n.socket()
		g.Send(inText, "hello")
		s.Want(inText, "hello")
		g.Bye(1000, "")
		s.WantGoodbye(1000, "")
		g.ends(1000, "")
	}})
	for _, tt := range []struct {
		// sends is what the page has for the Policy, and want what user makes of it.
		name, sends string
		rule        ruled
		docs        []string
		replace     map[v1alpha1.PolicyType]filter.Factory
		user, want  string
	}{
		{name: "auth.api-key", sends: callerKey, rule: signer, docs: []string{acme}, user: "consumer.name", want: "acme"},
		{
			name: "auth.basic", sends: "acme-batch:pa:ss", rule: ruled{"signs-in", policy("signs-in", v1alpha1.PolicyTypeAuthBasic, "{}", "")},
			docs: []string{resource("Consumer", "acme", "  credentials:\n    basic:\n      - username: acme-batch\n        hash: \"pbkdf2-sha256:"+enc(salt)+":"+enc(derived)+"\"\n")},
			user: "consumer.name", want: "acme",
		},
		{
			name: "auth.jwt", sends: token, rule: ruled{"signs-in", policy("signs-in", v1alpha1.PolicyTypeAuthJWT, string(config), "")},
			replace: map[v1alpha1.PolicyType]filter.Factory{v1alpha1.PolicyTypeAuthJWT: factory}, user: "auth.claims.sub", want: "alice",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n := admitting(t, tt.rule, tt.user, tt.replace, tt.docs...)
			tap := subscribe(t, n.kit)
			for _, way := range ways {
				name := way.offers
				if name == "" {
					name = "chat.v2"
				}
				g := n.join(way.target, offered(tt.sends)+", "+name, "Origin", shopPage)
				way.serve(n, g)
				<-tap.lines
				h := g.w.Header()
				if g.w.Code != http.StatusSwitchingProtocols || h.Get("X-User") != tt.want || h.Get("X-Offers") != name || h.Get("Sec-Websocket-Protocol") != name {
					t.Errorf("%s: the handshake is answered with %d %v, want a 101 for %s that selects %s, the one subprotocol that a Policy sees", way.name, g.w.Code, h, tt.want, name)
				}
				rec := n.last()
				if want := strings.Trim(strings.SplitN(way.target, "?", 2)[0], "/"); rec.Route != want {
					t.Errorf("%s: Route %s has the session, want %s", way.name, rec.Route, want)
				}
				if got := n.ups.take(); slices.ContainsFunc(got, func(s sent) bool { return revealed(s, tt.sends) }) {
					t.Errorf("%s: an Upstream got the credential: %+v", way.name, got)
				}
				if revealed(rec, tt.sends) {
					t.Errorf("%s: the access log has the credential: %+v", way.name, rec)
				}
			}
			if lines := tap.String(); strings.Count(lines, "\n") < len(ways) || revealed(lines, tt.sends) {
				t.Errorf("/tap has %s, want the sessions without the credential", lines)
			}
			if lines := n.logs.with("credential"); revealed(n.logs.with(""), tt.sends) || len(lines) > 0 {
				t.Errorf("the process log has the credential: %q", lines)
			}
		})
	}
}

// revealed reports that v, printed, has credential or what a page makes of it.
func revealed(v any, credential string) bool {
	text := strings.ToLower(fmt.Sprintf("%+v", v))
	return strings.Contains(text, "ruralz.credential") ||
		strings.Contains(text, strings.ToLower(credential)) ||
		strings.Contains(text, strings.ToLower(strings.TrimPrefix(offered(credential), "ruralz.credential.")))
}

// TestRefusedCredentialOfAPage covers what a page sends in the list of subprotocols that does
// not let it in: nothing, two credentials, one that cannot be read, and one that the
// Policy refuses. There is no attempt, and the answer says no more than for a header field.
func TestRefusedCredentialOfAPage(t *testing.T) {
	signer, acme := keyRule()
	n := admitting(t, signer, "consumer.name", nil, acme)
	for _, tt := range []struct {
		name   string
		offers []string
		code   string
	}{
		{"none", []string{"chat.v2"}, "RZ-AUTH-001"},
		{"two", []string{"chat.v2, " + offered(callerKey) + ", " + offered(callerKey)}, "RZ-AUTH-002"},
		{"two on two lines", []string{offered(callerKey), "chat.v2", offered(callerKey)}, "RZ-AUTH-002"},
		{"one without a value", []string{"chat.v2, ruralz.credential."}, "RZ-AUTH-002"},
		{"one with padding", []string{"chat.v2, " + offered(callerKey+"12") + "=="}, "RZ-AUTH-002"},
		{"one that nobody holds", []string{"chat.v2, " + offered("guess-0123456789abcdefghijklmnop")}, "RZ-AUTH-002"},
	} {
		for _, target := range []string{"/graphql", "/chat", "/direct"} {
			t.Run(tt.name+target, func(t *testing.T) {
				g := n.arrive(target, "", func(h http.Header) { h["Sec-Websocket-Protocol"] = slices.Clone(tt.offers) })
				<-g.over
				wantProblem(t, result{ResponseRecorder: g.w.ResponseRecorder}, http.StatusUnauthorized, tt.code)
				if h := g.w.Header(); h.Get("Www-Authenticate") == "" || h["Sec-Websocket-Protocol"] != nil {
					t.Errorf("the refusal has the fields %v, want the challenge of the Policy and no subprotocol", h)
				}
				if got := n.ups.take(); len(got) != 0 {
					t.Errorf("an Upstream got %+v", got)
				}
			})
		}
	}
}

// TestPageCredentialElsewhere covers a request that is no handshake and still offers
// the credential of a page: no Policy reads it, and it goes nowhere, whatever the
// protocol of the request.
func TestPageCredentialElsewhere(t *testing.T) {
	signer, acme := keyRule()
	docs := []string{
		signer.doc, acme, edge(""),
		resource("Upstream", "shop", "  protocol: http\n  endpoints:\n    - address: \"shop.example:8080\"\n"),
		resource("Route", "open", "  match:\n    path:\n      prefix: /open\n  upstreams:\n    - name: shop\n"),
		resource("Route", "closed", "  match:\n    path:\n      prefix: /closed\n  upstreams:\n    - name: shop\n"+attached(signer.name)),
	}
	n := newServed(t, nil, func(sent) reply { return reply{status: http.StatusOK} })
	n.apply(nil, docs...)
	for _, tt := range []struct {
		name string
		mod  func(*http.Request)
		left []string
	}{
		{name: "a request", mod: func(*http.Request) {}, left: []string{"chat.v2"}},
		{name: "one with the credential alone", mod: func(r *http.Request) { r.Header["Sec-Websocket-Protocol"] = []string{offered(callerKey)} }},
		{name: "one that asks for another upgrade", mod: func(r *http.Request) { r.Header["Upgrade"] = []string{"h2c"} }, left: []string{"chat.v2"}},
		{name: "one of HTTP/1.0 that asks for a WebSocket", mod: func(r *http.Request) {
			r.Proto, r.ProtoMinor = "HTTP/1.0", 0
			r.Header["Upgrade"] = []string{"websocket"}
		}, left: []string{"chat.v2"}},
		{name: "one of HTTP/2 that asks for a WebSocket", mod: func(r *http.Request) {
			r.Proto, r.ProtoMajor, r.ProtoMinor = "HTTP/2.0", 2, 0
			r.Header["Upgrade"] = []string{"websocket"}
		}, left: []string{"chat.v2"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			request := func(target string) *http.Request {
				r := n.request(http.MethodPost, target, "{}")
				r.Header["Sec-Websocket-Protocol"] = []string{"chat.v2, " + offered(callerKey)}
				tt.mod(r)
				return r
			}
			if res := n.do(request("/open")); res.Code != http.StatusOK {
				t.Fatalf("status %d, want 200", res.Code)
			}
			got := n.ups.take()
			if len(got) != 1 || !slices.Equal(got[0].header["Sec-Websocket-Protocol"], tt.left) || revealed(got, callerKey) {
				t.Errorf("the Upstream got %+v, want the subprotocols %q", got, tt.left)
			}
			wantProblem(t, n.do(request("/closed")), http.StatusUnauthorized, "RZ-AUTH-001")
		})
	}
}

// TestPageCredentialIsNoCookie covers docs/architecture/07-multi-protocol.md "Pages of other
// origins" for a credential in the list of subprotocols: it opens no session to a page that
// may have none, and needs no allowCredentials, as a browser sends none by itself.
func TestPageCredentialIsNoCookie(t *testing.T) {
	signer, acme := keyRule()
	n := admitting(t, signer, "consumer.name", nil, acme)
	for _, tt := range []struct {
		name, origin string
		fields       []string
		want         int
	}{
		{"a page that may have the session", shopPage, nil, http.StatusSwitchingProtocols},
		{"one with a cookie, which the Policy does not allow", shopPage, []string{"Cookie", "session=1"}, http.StatusForbidden},
		{"a page that may not", evilPage, nil, http.StatusForbidden},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := n.join("/chat", "chat.v2, "+offered(callerKey), append([]string{"Origin", tt.origin}, tt.fields...)...)
			if tt.want != http.StatusSwitchingProtocols {
				<-g.over
				wantProblem(t, result{ResponseRecorder: g.w.ResponseRecorder}, tt.want, "RZ-RT-008")
				return
			}
			s := n.socket()
			u := wspeer.Mux{Peer: s.Peer}
			open := u.WantOpen()
			g.leaves()
			u.WantClosed(open.Session, 1000, "")
			s.Leave()
			if g.w.Code != tt.want || g.w.Header().Get("X-User") != "acme" {
				t.Errorf("the handshake is answered with %d %v, want a 101 for acme", g.w.Code, g.w.Header())
			}
		})
	}
}
