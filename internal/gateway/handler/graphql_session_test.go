// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/handler/handlertest"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/problem"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/testkit/wspeer"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Sessions of GraphQL operations as a Node serves them
// (docs/architecture/07-multi-protocol.md "Subscriptions"): the Bundle compiled, the
// Filters of the release in their chain, and the clients and the services played by the
// test, over pipes, which hold nothing.

const (
	// modern and legacy are the protocols of a session.
	modern = "graphql-transport-ws"
	legacy = "graphql-ws"

	// What both peers say outside of the operations.
	sayInit = `{"type":"connection_init"}`
	sayAck  = `{"type":"connection_ack"}`
	sayPing = `{"type":"ping"}`
	sayPong = `{"type":"pong"}`

	// me is a query, whose result is mine, and watch a subscription, with an event.
	me    = "query{me{id}}"
	mine  = `{"data":{"me":{"id":"1"}}}`
	watch = "subscription{news{text}}"
	news  = `{"data":{"news":{"text":"rain"}}}`
)

// messageOf returns the text of the message of the type typ for the operation id, "" for
// none, with the JSON text payload, "" for none.
func messageOf(typ, id, payload string) string {
	out := "{"
	if id != "" {
		out += `"id":"` + id + `",`
	}
	out += `"type":"` + typ + `"`
	if payload != "" {
		out += `,"payload":` + payload
	}
	return out + "}"
}

// What a client of graphql-transport-ws says, and hears, of the operation id: it asks for
// a document, gets a result, and learns that this was the last one, or why there is none.
func begins(id, document string) string { return messageOf("subscribe", id, operation(document, "")) }
func gets(id, result string) string     { return messageOf("next", id, result) }
func ended(id string) string            { return messageOf("complete", id, "") }
func denied(id, code, message string) string {
	return messageOf("error", id, `[`+errorOf(code, message)+`]`)
}

// errorOf returns the JSON text of an error with this code.
func errorOf(code, message string) string {
	return `{"message":"` + message + `","extensions":{"code":"` + code + `"}}`
}

// errorAt returns the JSON text of an error of RZ-RT-033 for the column of a document of
// one line.
func errorAt(message string, column int) string {
	return `{"message":"` + message + `","locations":[{"line":1,"column":` + strconv.Itoa(column) + `}],"extensions":{"code":"RZ-RT-033"}}`
}

// talks is what the Bundle of a Node with sessions has, beside its Route graphql on
// /graphql to the Upstream shop.
type talks struct {
	// edge, route and upstream are further spec lines of the Gateway, of the Route and of
	// the Upstream, and docs further resources.
	edge, route, upstream string
	docs                  []string
	// replace has the Factories of Policy types.
	replace map[v1alpha1.PolicyType]filter.Factory
	// answer answers what is no handshake, answered for nil.
	answer func(sent) reply
	// units is the ceiling of the in-flight units, that of a Node for 0.
	units int64
	// env is the environment of the Node.
	env map[string]string
	// quiet has the Node leave a silent client alone, for a test in which a long time
	// passes at once.
	quiet bool
	// clock, when set, makes the clock of the sessions from that of the Node.
	clock func(clock.Clock) clock.Clock
}

// open returns the Node with the Bundle b. Its services open the connection of each
// subscription.
func (b talks) open(t *testing.T) *served {
	t.Helper()
	answer := b.answer
	if answer == nil {
		answer = answered
	}
	var n *served
	n = newServed(t, b.replace, func(s sent) reply {
		if s.header.Get("Upgrade") != "" {
			return n.ups.opens(s)
		}
		return answer(s)
	}, func(o *kitOptions) {
		o.start, o.env, o.sessions = beyondDeadlines(), b.env, b.clock
		if b.units > 0 {
			o.units = b.units
		}
	})
	docs := append(slices.Clone(b.docs), graphUpstream("shop", b.upstream), graphRoute("graphql", b.route))
	if b.quiet {
		docs = append(docs, operationRules("quiet", `{keepAlive: 0s}`, ""))
		b.edge += attached("quiet")
	}
	n.apply(nil, append(docs, edge(b.edge))...)
	return n
}

// meet begins a session of graphql-transport-ws on /graphql, whose connection is
// acknowledged.
func (n *served) meet(fields ...string) *guest {
	n.t.Helper()
	g := n.join("/graphql", modern, fields...)
	g.tells(sayInit)
	g.hears(sayAck)
	return g
}

// wantRecord checks the access record of the session, the last one of its Node, and
// returns it.
func (g *guest) wantRecord(status int, code string) emit.AccessRecord {
	g.n.t.Helper()
	rec := g.n.last()
	if rec.Protocol != protoLabel(emit.ProtoGraphQL) || rec.Status != status || rec.Code != code || !rec.Messages || !rec.GatewayDurationSkipped {
		g.n.t.Errorf("record = %+v, want a session of operations that ended with %d %q", rec, status, code)
	}
	if rec.MessagesIn != g.told || rec.MessagesOut != g.heard || rec.RequestBytes != g.wire.in.Load() || rec.ResponseBytes != g.wire.out.Load() {
		g.n.t.Errorf("record has %d messages of %d bytes in and %d of %d out, want %d of %d and %d of %d",
			rec.MessagesIn, rec.RequestBytes, rec.MessagesOut, rec.ResponseBytes, g.told, g.wire.in.Load(), g.heard, g.wire.out.Load())
	}
	return rec
}

// takes has the service take the connection and the operation, and returns the request
// of this.
func (s *socket) takes(t *testing.T) string {
	t.Helper()
	s.Want(inText, sayInit)
	s.Send(inText, sayAck)
	f := s.Next()
	request, ok := strings.CutPrefix(string(f.Payload), `{"id":"1","type":"subscribe","payload":`)
	if f.First != inText || !ok {
		t.Fatalf("the service got the frame %v, want an operation", f)
	}
	return strings.TrimSuffix(request, "}")
}

// gives sends an event.
func (s *socket) gives(result string) { s.Send(inText, gets("1", result)) }

// completes ends the operation, and with it the connection.
func (s *socket) completes() {
	s.Send(inText, ended("1"))
	s.WantGoodbye(1000, "")
}

// idle waits until the client has every event that the service gave, for a clock that jumps.
func (s *socket) idle() { s.Send(wspeer.Fin|wspeer.Pong, "") }

// left reads what the service hears of an operation that nobody waits for any more.
func (s *socket) left() {
	s.Want(inText, ended("1"))
	s.WantGoodbye(1000, "")
}

// TestOperationSession follows a session from its handshake to its records: the Node
// speaks the first protocol of the client's that it knows, and asks no service for the
// session; a query and a mutation each get their one result out of a request like any
// other, and a subscription its events out of a connection of its own, while the others
// go on; and the client ends it all.
func TestOperationSession(t *testing.T) {
	n := talks{}.open(t)
	defer n.resting()()
	m := handlertest.NewListener()
	n.active.Listeners[0].Metrics = m.M
	tap := subscribe(t, n.kit)
	g := n.join("/graphql?debug=1", "chat, "+modern+", "+legacy, "Authorization", "Bearer p1", "Origin", "http://example.com", "X-Tenant", "acme")
	g.tells(`{"type":"ping","payload":{"at":1}}`)
	g.hears(`{"type":"pong","payload":{"at":1}}`)
	g.tells(sayInit)
	g.hears(sayAck)
	if h := g.w.Header(); g.w.Code != http.StatusSwitchingProtocols || h.Get("Sec-Websocket-Protocol") != modern || h.Get("Sec-Websocket-Accept") != wspeer.AcceptKey {
		t.Errorf("the handshake is answered with %d %v, want a 101 of %s", g.w.Code, h, modern)
	}
	if got := n.ups.take(); len(got) != 0 {
		t.Errorf("the service was asked for the session: %+v", got)
	}

	g.tells(messageOf("subscribe", "news", operation(watch, `,"operationName":null`)))
	s := n.socket()
	if got, want := s.takes(t), operation(watch, ""); got != want {
		t.Errorf("the service is asked for %s, want %s", got, want)
	}
	s.gives(news)
	g.hears(gets("news", news))
	n.ups.take()

	g.tells(messageOf("subscribe", "me", operation("query Me { me { id } }", `,"operationName":"Me","variables":{}`)))
	g.hears(gets("me", mine), ended("me"))
	got := n.one()
	want := http.Header{
		"Accept": {"application/graphql-response+json, application/json;q=0.9"}, "Accept-Encoding": {"identity"}, "Authorization": {"Bearer p1"},
		"Content-Type": {"application/json"}, "Origin": {"http://example.com"}, "Via": {"1.1 ruralz"}, "X-Tenant": {"acme"},
		"Traceparent": {firstTrace}, "User-Agent": {""}, "X-Forwarded-For": {"192.0.2.10"}, "X-Forwarded-Host": {"example.com"}, "X-Forwarded-Proto": {"http"},
	}
	if h := got.header.Clone(); got.method != http.MethodPost || got.uri != "/graphql" || got.body != operation("query Me{me{id}}", `,"operationName":"Me","variables":{}`) {
		t.Errorf("the service got %s %s with %s", got.method, got.uri, got.body)
	} else if delete(h, "Content-Length"); !maps.EqualFunc(h, want, slices.Equal[[]string]) {
		t.Errorf("the service got the header fields\n%v, want\n%v", h, want)
	}
	s.gives(news)
	g.hears(gets("news", news))
	g.tells(begins("pay", "mutation{pay}"), sayPong)
	g.hears(gets("pay", mine), ended("pay"))
	if got := n.one(); got.method != http.MethodPost || got.body != operation("mutation{pay}", "") {
		t.Errorf("the service got the mutation as %s %s", got.method, got.body)
	}
	s.completes()
	g.hears(ended("news"))
	n.clk.Advance(3 * time.Second)
	g.leaves()

	rec := g.wantRecord(1000, "")
	if rec.Method != http.MethodGet || rec.Route != "graphql" || rec.Upstream != "shop" || rec.Endpoint != "shop.example:4000" || rec.Attempts != 1 || rec.Duration != 3*time.Second {
		t.Errorf("record = %+v, want one session of 3 s, with the leg of its last operation", rec)
	}
	if v := m.Sessions[emit.ProtoGraphQL].Values(); !slices.Equal(v, []uint64{uint64(3 * time.Second)}) {
		t.Errorf("durations = %v, want one session of 3 s", v)
	}
	if got, want := m.Requests.Events(), (handlertest.ListenerRequest{Protocol: emit.ProtoGraphQL, Status: http.StatusSwitchingProtocols, Origin: emit.OriginUpstream}); len(got) != 1 || got[0] != want {
		t.Errorf("counted %+v, want %+v", got, want)
	}
	<-tap.lines
	if line := tap.String(); !strings.Contains(line, `"messagesIn":6`) || !strings.Contains(line, `"messagesOut":9`) || !strings.Contains(line, `"status":1000`) {
		t.Errorf("tap line %s, want the end of the session and its messages", line)
	}
}

// turn is one message of a conversation: of the client, or of the Node.
type turn struct {
	client bool
	text   string
}

// says and hears are the turns of the client and of the Node.
func says(text string) turn  { return turn{true, text} }
func hears(text string) turn { return turn{false, text} }

// converse goes through the turns.
func (g *guest) converse(turns []turn) {
	g.n.t.Helper()
	for _, t := range turns {
		if t.client {
			g.tells(t.text)
		} else {
			g.hears(t.text)
		}
	}
}

// TestSessionProtocol covers what a client of graphql-transport-ws may say: what the Node
// answers, what it lets pass without a word, and the close code of each breach of the
// protocol, which ends the session with everything on it.
func TestSessionProtocol(t *testing.T) {
	const invalid, stranger, nameless, payload = 4400, "a client sends no message of this type", "the message has no id of an operation", "the payload of the message is no object"
	for _, tt := range []struct {
		name  string
		turns []turn
		// code and reason are what the Node closes with, 0 where the client ends the
		// session behind the turns.
		code   int
		reason string
	}{
		{name: "pings before and behind the acknowledgment", turns: []turn{says(sayPing), hears(sayPong), says(sayInit), hears(sayAck), says(`{"type":"ping","payload":{"a":[1]}}`), hears(`{"type":"pong","payload":{"a":[1]}}`), says(sayPing), hears(sayPong)}},
		{name: "a pong that nobody asked for", turns: []turn{says(sayPong), says(sayInit), hears(sayAck), says(`{"type":"pong","payload":{"a":1}}`), says(sayPing), hears(sayPong)}},
		{name: "payloads that are null", turns: []turn{says(`{"type":"connection_init","payload":null}`), hears(sayAck), says(`{"type":"ping","payload":null}`), hears(sayPong)}},
		{name: "members that no message has", turns: []turn{says(`{"type":"connection_init","payload":{"token":"x"},"more":1}`), hears(sayAck), says(`{"id":"a","type":"ping"}`), hears(sayPong)}},
		{name: "a complete of an operation that there is not", turns: []turn{says(sayInit), hears(sayAck), says(ended("a")), says(sayPing), hears(sayPong)}},
		{name: "a complete before the acknowledgment", turns: []turn{says(ended("a")), says(sayInit), hears(sayAck)}},
		{name: "an id again once its operation is over", turns: []turn{says(sayInit), hears(sayAck), says(begins("a", me)), hears(gets("a", mine)), hears(ended("a")), says(begins("a", me)), hears(gets("a", mine)), hears(ended("a"))}},
		{name: "an id again once its operation was refused", turns: []turn{says(sayInit), hears(sayAck), says(messageOf("subscribe", "a", `{}`)), hears(denied("a", "RZ-RT-033", "the request has neither a document nor the hash of one")), says(begins("a", me)), hears(gets("a", mine)), hears(ended("a"))}},
		{name: "an id of characters that JSON escapes", turns: []turn{says(sayInit), hears(sayAck), says(begins(`\u0022\n\u00e9`, me)), hears(gets(`\"\né`, mine)), hears(ended(`\"\né`))}},
		{name: "an operation before the acknowledgment", turns: []turn{says(begins("a", me))}, code: 4401, reason: "Unauthorized"},
		{name: "a second connection_init", turns: []turn{says(sayInit), hears(sayAck), says(sayInit)}, code: 4429, reason: "Too many initialisation requests"},
		{name: "a connection_init with a list", turns: []turn{says(`{"type":"connection_init","payload":[1]}`)}, code: invalid, reason: payload},
		{name: "a ping with a text", turns: []turn{says(`{"type":"ping","payload":"a"}`)}, code: invalid, reason: payload},
		{name: "a pong with a number", turns: []turn{says(`{"type":"pong","payload":1}`)}, code: invalid, reason: payload},
		{name: "no JSON", turns: []turn{says(`{"type":"ping"`)}, code: invalid, reason: "the message is not strict JSON"},
		{name: "nothing", turns: []turn{says("")}, code: invalid, reason: "the message is not strict JSON"},
		{name: "a member twice", turns: []turn{says(`{"type":"ping","type":"pong"}`)}, code: invalid, reason: "the message is not strict JSON"},
		{name: "a member twice in the payload", turns: []turn{says(sayInit), hears(sayAck), says(messageOf("subscribe", "a", `{"query":"{a}","query":"{b}"}`))}, code: invalid, reason: "the message is not strict JSON"},
		{name: "a list", turns: []turn{says("[" + sayPing + "]")}, code: invalid, reason: "the message is no JSON object"},
		{name: "no type", turns: []turn{says(`{"id":"a"}`)}, code: invalid, reason: "the message has no type that is a string"},
		{name: "a type that is a number", turns: []turn{says(`{"type":1}`)}, code: invalid, reason: "the message has no type that is a string"},
		{name: "an id that is a number", turns: []turn{says(sayInit), hears(sayAck), says(`{"id":1,"type":"complete"}`)}, code: invalid, reason: "the id of the message is no string of one character or more"},
		{name: "an id without a character", turns: []turn{says(sayInit), hears(sayAck), says(`{"id":"","type":"complete"}`)}, code: invalid, reason: "the id of the message is no string of one character or more"},
		{name: "a type that there is not", turns: []turn{says(sayInit), hears(sayAck), says(`{"type":"Subscribe"}`)}, code: invalid, reason: stranger},
		{name: "a message of a server", turns: []turn{says(sayInit), hears(sayAck), says(gets("a", mine))}, code: invalid, reason: stranger},
		{name: "a message of graphql-ws", turns: []turn{says(sayInit), hears(sayAck), says(messageOf("start", "a", operation(me, "")))}, code: invalid, reason: stranger},
		{name: "a subscribe without an id", turns: []turn{says(sayInit), hears(sayAck), says(messageOf("subscribe", "", operation(me, "")))}, code: invalid, reason: nameless},
		{name: "a subscribe without a payload", turns: []turn{says(sayInit), hears(sayAck), says(messageOf("subscribe", "a", ""))}, code: invalid, reason: payload},
		{name: "a subscribe with a list", turns: []turn{says(sayInit), hears(sayAck), says(messageOf("subscribe", "a", "[]"))}, code: invalid, reason: payload},
		{name: "a complete without an id", turns: []turn{says(sayInit), hears(sayAck), says(`{"type":"complete"}`)}, code: invalid, reason: nameless},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n := talks{}.open(t)
			defer n.resting()()
			g := n.join("/graphql", modern)
			g.converse(tt.turns)
			if tt.code == 0 {
				g.leaves()
				g.wantRecord(1000, "")
				return
			}
			g.ends(tt.code, tt.reason)
			g.wantRecord(tt.code, "")
		})
	}
	t.Run("bytes", func(t *testing.T) {
		n := talks{}.open(t)
		defer n.resting()()
		g := n.meet()
		g.Send(wspeer.Fin|wspeer.Binary, sayPing)
		g.told++
		g.ends(4400, "the message is binary")
		g.wantRecord(4400, "")
	})
	t.Run("an id in use", func(t *testing.T) {
		n := talks{}.open(t)
		defer n.resting()()
		g := n.meet()
		g.tells(begins("a", watch))
		s := n.socket()
		s.takes(t)
		g.tells(begins("a", me))
		s.left()
		g.ends(4409, "Subscriber for a already exists")
		g.wantRecord(4409, "")
		if got := n.ups.take(); len(got) != 1 {
			t.Errorf("the service got %+v, want no request for the second operation", got)
		}
	})
}

// What a client of graphql-ws says, and hears, of the operation a, which ends with the
// same complete.
func starts(document string) string { return messageOf("start", "a", operation(document, "")) }
func yields(result string) string   { return messageOf("data", "a", result) }

// TestLegacySessionProtocol covers what a client of graphql-ws may say, which hears of
// each breach of the protocol and goes on: an operation may begin before the connection
// is acknowledged, one that has the id of another one takes its place, and the error of
// an operation is one error and not a list.
func TestLegacySessionProtocol(t *testing.T) {
	refused := func(text string) turn {
		return hears(`{"type":"connection_error","payload":{"message":"` + text + `"}}`)
	}
	mistaken := func(id, text string) turn {
		return hears(messageOf("error", id, `{"message":"`+text+`"}`))
	}
	const stranger = "a client sends no message of this type"
	for _, tt := range []struct {
		name  string
		turns []turn
	}{
		{"an operation behind the acknowledgment", []turn{says(sayInit), hears(sayAck), says(starts(me)), hears(yields(mine)), hears(ended("a"))}},
		{"an operation without one", []turn{says(starts(me)), hears(yields(mine)), hears(ended("a"))}},
		{"connection_init twice", []turn{says(sayInit), hears(sayAck), says(`{"type":"connection_init","payload":{"token":"x"}}`), hears(sayAck)}},
		{"an id again once its operation is over", []turn{says(starts(me)), hears(yields(mine)), hears(ended("a")), says(starts(me)), hears(yields(mine)), hears(ended("a"))}},
		{"a stop of an operation that there is not", []turn{says(messageOf("stop", "a", "")), says(sayInit), hears(sayAck)}},
		{"a stop without an id", []turn{says(`{"type":"stop"}`), says(sayInit), hears(sayAck)}},
		{"a refused operation", []turn{
			says(messageOf("start", "a", `{}`)), hears(messageOf("error", "a", errorOf("RZ-RT-033", "the request has neither a document nor the hash of one"))),
			says(starts(me)), hears(yields(mine)), hears(ended("a")),
		}},
		{"a hash that the Node does not know", []turn{
			says(messageOf("start", "a", `{`+persisted(me)+`}`)), hears(yields(`{"errors":[` + errorOf("PERSISTED_QUERY_NOT_FOUND", "PersistedQueryNotFound") + `]}`)), hears(ended("a")),
		}},
		{"no JSON", []turn{says("ping"), refused("the message is not strict JSON"), says(sayInit), hears(sayAck)}},
		{"a list", []turn{says("[]"), refused("the message is no JSON object"), says(sayInit), hears(sayAck)}},
		{"a type that there is not", []turn{says(`{"type":"GQL_START"}`), refused(stranger), says(sayInit), hears(sayAck)}},
		{"a type that there is not, for an operation", []turn{says(messageOf("GQL_START", "a", "")), mistaken("a", stranger), says(sayInit), hears(sayAck)}},
		{"messages of graphql-transport-ws", []turn{says(sayPing), refused(stranger), says(begins("a", me)), mistaken("a", stranger), says(ended("a")), mistaken("a", stranger)}},
		{"a start without an id", []turn{says(messageOf("start", "", operation(me, ""))), refused("the message has no id of an operation"), says(sayInit), hears(sayAck)}},
		{"a start without a payload", []turn{says(messageOf("start", "a", "")), mistaken("a", "the payload of the message is no object"), says(sayInit), hears(sayAck)}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n := talks{}.open(t)
			defer n.resting()()
			g := n.join("/graphql", legacy)
			g.converse(tt.turns)
			g.tells(`{"type":"connection_terminate"}`)
			g.ends(1000, "")
			if got := g.w.Header().Get("Sec-Websocket-Protocol"); got != legacy {
				t.Errorf("the handshake selects %q, want %s", got, legacy)
			}
			g.wantRecord(1000, "")
		})
	}
	t.Run("bytes", func(t *testing.T) {
		n := talks{}.open(t)
		defer n.resting()()
		g := n.join("/graphql", legacy)
		g.Send(wspeer.Fin|wspeer.Binary, sayInit)
		g.told++
		g.converse([]turn{refused("the message is binary"), says(sayInit), hears(sayAck)})
		g.leaves()
		g.wantRecord(1000, "")
	})
	t.Run("a subscription", func(t *testing.T) {
		n := talks{}.open(t)
		defer n.resting()()
		g := n.join("/graphql", legacy)
		g.tells(starts(watch))
		s := n.socket()
		s.takes(t)
		s.gives(news)
		g.hears(yields(news))
		s.completes()
		g.hears(ended("a"))
		g.tells(starts(watch))
		s = n.socket()
		s.takes(t)
		s.Send(inText, messageOf("error", "1", `[{"message":"no news"},{"message":"at all"}]`))
		s.WantGoodbye(1000, "")
		g.hears(yields(`{"errors":[{"message":"no news"},{"message":"at all"}]}`), ended("a"))
		g.leaves()
		g.wantRecord(1000, "")
	})
	t.Run("a stop", func(t *testing.T) {
		n := talks{}.open(t)
		defer n.resting()()
		g := n.join("/graphql", legacy)
		g.tells(starts(watch))
		s := n.socket()
		s.takes(t)
		s.gives(news)
		g.hears(yields(news))
		g.tells(messageOf("stop", "a", ""))
		s.left()
		g.tells(sayInit)
		g.hears(sayAck)
		g.leaves()
		g.wantRecord(1000, "")
	})
	t.Run("an id in use", func(t *testing.T) {
		n := talks{}.open(t)
		defer n.resting()()
		g := n.join("/graphql", legacy)
		g.tells(starts(watch))
		first := n.socket()
		first.takes(t)
		first.gives(news)
		g.hears(yields(news))
		g.tells(starts(watch))
		first.left()
		second := n.socket()
		second.takes(t)
		second.gives(news)
		g.hears(yields(news))
		second.completes()
		g.hears(ended("a"))
		g.leaves()
		g.wantRecord(1000, "")
	})
}

// TestSessionWithoutAProtocol covers a client that offers no protocol which the Node
// speaks: its handshake is answered without one, so that it learns why the session ends
// from the close code.
func TestSessionWithoutAProtocol(t *testing.T) {
	for name, offers := range map[string]string{"none": "", "another one": "chat", "one in other letters": "GraphQL-Transport-WS", "several others": "mqtt, soap"} {
		t.Run(name, func(t *testing.T) {
			n := talks{}.open(t)
			defer n.resting()()
			g := n.join("/graphql", offers)
			g.ends(4406, "Subprotocol not acceptable")
			if h := g.w.Header(); g.w.Code != http.StatusSwitchingProtocols || h["Sec-Websocket-Protocol"] != nil {
				t.Errorf("the handshake is answered with %d %v, want a 101 without a protocol", g.w.Code, h)
			}
			g.wantRecord(4406, "")
		})
	}
	t.Run("in the order of the client", func(t *testing.T) {
		n := talks{}.open(t)
		defer n.resting()()
		g := n.join("/graphql", "chat, "+legacy+", "+modern)
		g.tells(sayInit)
		g.hears(sayAck)
		if got := g.w.Header().Get("Sec-Websocket-Protocol"); got != legacy {
			t.Errorf("the handshake selects %q, want %s, which the client names first", got, legacy)
		}
		g.leaves()
	})
}

// TestSessionInitTimeout covers a client of graphql-transport-ws that does not say
// connection_init: the session ends 3 seconds after it began, whatever else it says. One
// that has said it stays as long as it likes, and so does a client of graphql-ws, which
// may leave it out.
func TestSessionInitTimeout(t *testing.T) {
	const within = 3 * time.Second
	n := talks{quiet: true}.open(t)
	defer n.resting()()
	g := n.join("/graphql", modern)
	g.tells(sayPing)
	g.hears(sayPong)
	// The Node has read the ping, and what it wrote is out.
	g.Send(wspeer.Fin|wspeer.Pong, "")
	n.clk.Advance(within - 1)
	g.tells(sayPing)
	g.hears(sayPong)
	g.Send(wspeer.Fin|wspeer.Pong, "")
	n.clk.Advance(1)
	g.ends(4408, "Connection initialisation timeout")
	g.wantRecord(4408, "")

	for _, protocol := range []string{modern, legacy} {
		g := n.join("/graphql", protocol)
		g.tells(sayInit)
		g.hears(sayAck)
		if protocol == legacy {
			g.leaves()
			g = n.join("/graphql", protocol)
		}
		g.Send(wspeer.Fin|wspeer.Pong, "")
		n.clk.Advance(time.Minute)
		if protocol == modern {
			g.tells(begins("a", me))
			g.hears(gets("a", mine), ended("a"))
		} else {
			g.tells(starts(me))
			g.hears(yields(mine), ended("a"))
		}
		g.leaves()
		g.wantRecord(1000, "")
	}
}

// TestSessionRefused covers what keeps a session from beginning: the handshake is
// answered as any request is, no service hears of it, and the Node holds nothing of it.
func TestSessionRefused(t *testing.T) {
	for _, tt := range []struct {
		name string
		talks
		// change changes the handshake, and before the Node.
		change func(http.Header)
		before func(*served)
		status int
		code   string
	}{
		{name: "a Policy that denies it", talks: talks{route: attached("staff"), docs: []string{policy("staff", v1alpha1.PolicyTypeAuthzCEL, `{rule: "'x-staff' in request.headers"}`, "")}}, status: http.StatusForbidden, code: "RZ-AUTH-010"},
		{name: "a rate limit", talks: talks{route: attached("rare"), docs: []string{policy("rare", v1alpha1.PolicyTypeRateLimit, `{limits: [{requests: 1, window: 1h}]}`, "")}}, before: func(n *served) {
			g := n.join("/graphql", modern)
			g.leaves()
		}, status: http.StatusTooManyRequests, code: "RZ-RL-002"},
		{name: "no key", change: func(h http.Header) { delete(h, "Sec-Websocket-Key") }, status: http.StatusBadRequest, code: codeRejected},
		{name: "another version", change: func(h http.Header) { h["Sec-Websocket-Version"] = []string{"8"} }, status: http.StatusUpgradeRequired, code: codeUpgradeRequired},
		{name: "a full share", before: func(n *served) {
			for n.units.EnterLongLived(handlertest.DefaultLimits().MaxLongLivedPercent) {
				n.t.Cleanup(n.units.LeaveLongLived)
			}
		}, status: http.StatusServiceUnavailable, code: codeFull},
		{name: "no room for its messages", before: func(n *served) {
			for {
				s, err := stream.Open(stream.Config{Budget: n.budget, MaxChunk: 1})
				if err != nil {
					return
				}
				n.t.Cleanup(s.Close)
			}
		}, status: http.StatusServiceUnavailable, code: codeBudget},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n := tt.open(t)
			if tt.before != nil {
				tt.before(n)
			}
			defer n.resting()()
			g := n.arrive("/graphql", modern, tt.change)
			<-g.over
			if d, err := problem.Decode(g.w.Body.Bytes()); err != nil || g.w.Code != tt.status || d.Code != tt.code {
				t.Errorf("the handshake is answered with %d %s, want a problem document %d %s", g.w.Code, g.w.Body, tt.status, tt.code)
			}
			rec := n.last()
			if rec.Protocol != protoLabel(emit.ProtoGraphQL) || rec.Status != tt.status || rec.Code != tt.code || rec.Messages || rec.Upstream != "" {
				t.Errorf("record = %+v, want a request of GraphQL that ended with %d %s", rec, tt.status, tt.code)
			}
			if got := n.ups.take(); len(got) != 0 {
				t.Errorf("the service got %+v", got)
			}
		})
	}
}

// pluginPolicy returns the Plugin name, which runs in phases, and the Policy of the same
// name that runs it, with the spec lines extra.
func pluginPolicy(name, phases, extra string) string {
	return resource("Plugin", name, "  image: ghcr.io/acme/"+name+":1.0.0@sha256:"+strings.Repeat("a", 64)+"\n  abi: ruralz.plugin.v1\n  phases: ["+phases+"]\n") + "---\n" +
		policy(name, v1alpha1.PolicyTypePlugin, "{}", "  plugin: "+name+"\n"+extra)
}

// plugins builds the Filters of plugin Policies out of functions, by the names of these
// Policies.
type plugins map[string]func(ctx context.Context, p phase.Phase, x filter.Exchange) filter.Result

// Build implements filter.Factory.
func (f plugins) Build(_ context.Context, env filter.BuildEnv) (filter.Filter, error) {
	return filterFunc(f[env.Policy.Metadata.Name]), nil
}

// as returns the Factories with f for the type plugin.
func (f plugins) as() map[v1alpha1.PolicyType]filter.Factory {
	return map[v1alpha1.PolicyType]filter.Factory{v1alpha1.PolicyTypePlugin: f}
}

// notes keeps what Policies see, in order.
type notes struct {
	mu    sync.Mutex
	taken []string
}

// add keeps a note.
func (n *notes) add(text string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.taken = append(n.taken, text)
}

// want checks the notes since the last call, and forgets them.
func (n *notes) want(t *testing.T, when string, want ...string) {
	t.Helper()
	n.mu.Lock()
	defer n.mu.Unlock()
	if !slices.Equal(n.taken, want) {
		t.Errorf("%s the Policies see\n\t%s\nwant\n\t%s", when, strings.Join(n.taken, "\n\t"), strings.Join(want, "\n\t"))
	}
	n.taken = nil
}

// noting returns the Filter of the Policy who, which notes what it sees in each Phase.
func (n *notes) noting(who string) func(context.Context, phase.Phase, filter.Exchange) filter.Result {
	return func(ctx context.Context, p phase.Phase, x filter.Exchange) filter.Result {
		text := who + " " + p.String()
		switch p {
		case phase.OnRequestHeaders, phase.OnRequestBody:
			b, _ := x.Message().Body(ctx)
			text += " " + x.Method() + " " + x.Header().Get("Content-Type") + " " + string(b)
		case phase.OnUpstreamRequest:
			text += " " + x.Leg().Request.Method + " " + x.Leg().Request.Header.Get("Upgrade")
		case phase.OnUpstreamResponseHeaders:
			if r := x.Leg().Response; r != nil {
				text += " " + strconv.Itoa(r.StatusCode)
			} else {
				text += " " + x.Leg().ErrorKind
			}
		case phase.OnResponse:
			text += " " + strconv.Itoa(x.Message().Status())
		case phase.OnChunk:
			text += " " + string(x.Chunk().Data())
		case phase.OnLog:
			text += " " + strconv.Itoa(x.Final().Status) + " " + x.Final().Code
		default:
		}
		n.add(strings.TrimSpace(text))
		return filter.Next()
	}
}

// TestSessionPhases covers which Phases run for a session and for each operation on it
// (docs/architecture/07-multi-protocol.md "Filter Chain applicability per protocol"): the
// handshake is the request, an operation has its own body and legs, each result and event
// is a chunk, the answer of a service to a query is a response body, which the events of a
// subscription are not, and onLog runs once, when the session is over.
func TestSessionPhases(t *testing.T) {
	seen := &notes{}
	n := talks{
		route: attached("client"), upstream: attached("leg", "whole"),
		docs: []string{
			pluginPolicy("client", "onRequestHeaders, onRequestBody, onRoute, onResponse, onChunk, onLog", ""),
			pluginPolicy("leg", "onUpstreamRequest, onUpstreamResponseHeaders, onChunk", ""),
			pluginPolicy("whole", "onUpstreamResponseBody", "  failureMode: open\n"),
		},
		replace: plugins{"client": seen.noting("client"), "leg": seen.noting("leg"), "whole": seen.noting("whole")}.as(),
	}.open(t)
	defer n.resting()()
	g := n.meet()
	seen.want(t, "at the handshake", "client onRequestHeaders GET", "client onRoute", "client onResponse 101")
	g.tells(begins("a", me))
	g.hears(gets("a", mine), ended("a"))
	seen.want(t, "of a query", "client onRequestBody POST application/json "+operation(me, ""), "leg onUpstreamRequest POST", "leg onUpstreamResponseHeaders 200",
		"whole onUpstreamResponseBody", "client onChunk "+mine)
	g.tells(begins("a", watch))
	s := n.socket()
	s.takes(t)
	s.gives(news)
	g.hears(gets("a", news))
	seen.want(t, "of a subscription with one event", "client onRequestBody POST application/json "+operation(watch, ""), "leg onUpstreamRequest GET websocket", "leg onUpstreamResponseHeaders 101", "leg onChunk "+news, "client onChunk "+news)
	s.gives(news)
	g.hears(gets("a", news))
	s.completes()
	g.hears(ended("a"))
	seen.want(t, "of another event", "leg onChunk "+news, "client onChunk "+news)
	g.leaves()
	seen.want(t, "at the end", "client onLog 101")

	// The same Policy runs on the answer to a request of its own.
	if res := n.ask("/graphql", operation(me, "")); res.Code != http.StatusOK {
		t.Fatalf("answered %d %s", res.Code, res.Body)
	}
	seen.want(t, "of a query over HTTP", "client onRequestHeaders POST application/json", "client onRequestBody POST application/json "+operation(me, ""), "client onRoute",
		"leg onUpstreamRequest POST", "leg onUpstreamResponseHeaders 200", "whole onUpstreamResponseBody", "client onResponse 200", "client onLog 200")
}

// replies returns the Filter of a Policy that answers in the Phase at with res, where
// doing says so.
func replies(at phase.Phase, res *filter.Response, doing func(filter.Exchange) bool) func(context.Context, phase.Phase, filter.Exchange) filter.Result {
	return func(_ context.Context, p phase.Phase, x filter.Exchange) filter.Result {
		if p == at && doing(x) {
			return filter.Reply(res)
		}
		return filter.Next()
	}
}

// ofMe reports whether the request of x has the query me.
func ofMe(x filter.Exchange) bool {
	b, _ := x.Message().Body(context.Background())
	return strings.Contains(string(b), "me")
}

// partnerKey is the API key of partner.
const partnerKey = "the key of a partner"

// partner returns the resources of a Consumer with the API key partnerKey, which may have
// so many requests in a day: its own, the Policy keys that knows it, and the Policy calls
// that counts them.
func partner(requests int) []string {
	sum := sha256.Sum256([]byte(partnerKey))
	return []string{
		resource("Consumer", "partner", "  credentials:\n    apiKeys:\n      - name: primary\n        hash: \"sha256:"+hex.EncodeToString(sum[:])+"\"\n"+
			"  quotas:\n    - {name: calls, unit: requests, limit: "+strconv.Itoa(requests)+", window: 24h}\n"),
		policy("keys", v1alpha1.PolicyTypeAuthAPIKey, `{header: x-api-key}`, ""),
		policy("calls", v1alpha1.PolicyTypeQuota, `{consumerQuota: calls}`, ""),
	}
}

// TestSessionOperationDenied covers an operation that a Policy or a limit refuses while
// a subscription of the same session goes on: its client gets an error with the code for
// its id, no service gets the operation, the others and the session go on, and the id is
// free for another one.
func TestSessionOperationDenied(t *testing.T) {
	plugin := func(at phase.Phase, res *filter.Response) talks {
		return talks{
			route: attached("own"), docs: []string{pluginPolicy("own", at.String(), "")},
			replace: plugins{"own": replies(at, res, ofMe)}.as(),
		}
	}
	atService := plugin(phase.OnUpstreamRequest, &filter.Response{Status: http.StatusForbidden, Code: "RZ-PLG-002"})
	atService.route, atService.upstream = "", atService.route
	for _, tt := range []struct {
		name string
		talks
		// payload is the operation, a query of me for "".
		payload string
		// errors are what the client gets, and policy the one that the record of the
		// session names.
		errors, policy string
		// last is set where no other operation may follow.
		last bool
	}{
		{name: "a rate limit", talks: talks{route: attached("rare"), docs: []string{policy("rare", v1alpha1.PolicyTypeRateLimit, `{limits: [{requests: 2, window: 1h, burst: 2}], localOnly: true}`, "")}}, errors: errorOf("RZ-RL-001", "Too Many Requests"), policy: "rare", last: true},
		{name: "a quota", talks: talks{route: attached("keys", "calls"), docs: partner(2)}, errors: errorOf("RZ-RL-003", "Too Many Requests"), policy: "calls", last: true},
		{name: "a limit of operations", talks: talks{route: attached("flat"), docs: []string{operationRules("flat", `{maxAliases: 0}`, "")}}, payload: operation("{a:me{id}}", ""), errors: errorAt("the operation has 1 alias, over the limit of 0", 1), policy: "flat"},
		{name: "a limit of operations without a Policy", payload: operation(nested(13), ""), errors: errorAt("the operation nests its fields 13 levels deep, over the limit of 12", 31)},
		{name: "a document that does not parse", payload: operation("{me{", ""), errors: errorAt("expected a selection, found the end of the document", 5)},
		{name: "a schema for the request", talks: talks{route: attached("shape"), docs: []string{policy("shape", v1alpha1.PolicyTypeValidationJSONSchema, `{schema: {properties: {variables: {required: [x]}}}}`, "")}}, payload: operation(me, `,"variables":{}`), errors: errorOf("RZ-RT-009", "Request body failed validation: Request body does not match the schema at /properties/variables/required"), policy: "shape"},
		{name: "a rule on the body", talks: talks{route: attached("rule"), docs: []string{policy("rule", v1alpha1.PolicyTypeAuthzCEL, `{rule: "!request.body.query.contains('me')"}`, "")}}, errors: errorOf("RZ-AUTH-010", "Forbidden"), policy: "rule"},
		{name: "a Policy with errors of its own", talks: plugin(phase.OnRequestBody, &filter.Response{Status: http.StatusForbidden, Code: "RZ-PLG-002", Body: []byte(`{"errors":[{"message":"not here"},{"message":"nor there"}]}`)}), errors: `{"message":"not here"},{"message":"nor there"}`, policy: "own"},
		{name: "a Policy without words", talks: plugin(phase.OnRequestBody, &filter.Response{Status: http.StatusConflict, Body: []byte("no")}), errors: `{"message":"Conflict"}`, policy: "own"},
		{name: "a Policy that answers with something else", talks: plugin(phase.OnRequestBody, &filter.Response{Status: http.StatusOK, Body: []byte(`{"ok":true}`)}), errors: `{"message":"a Policy has answered with something else than a GraphQL result"}`, policy: "own"},
		{name: "a Policy of the Upstream", talks: atService, errors: errorOf("RZ-PLG-002", "Forbidden"), policy: "own"},
		{name: "a request over limits.maxRequestBodyBytes", talks: talks{edge: "  limits:\n    maxRequestBodyBytes: 100\n"}, payload: operation(me, `,"variables":{"x":"`+strings.Repeat("x", 100)+`"}`), errors: errorOf("RZ-RT-003", "Request body too large")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n := tt.open(t)
			g := n.meet("X-Api-Key", partnerKey)
			g.tells(begins("w", watch))
			s := n.socket()
			s.takes(t)
			s.gives(news)
			g.hears(gets("w", news))
			n.ups.take()
			bytes, units := n.budget.Used(), n.units.InUse()

			payload := tt.payload
			if payload == "" {
				payload = operation(me, "")
			}
			g.tells(messageOf("subscribe", "a", payload))
			g.hears(messageOf("error", "a", "["+tt.errors+"]"))
			if got := n.ups.take(); len(got) != 0 {
				t.Errorf("the service got %+v", got)
			}
			waitUntil(t, "the end of the operation", func() bool { return n.units.InUse() == units && n.budget.Used() == bytes })
			s.gives(news)
			g.hears(gets("w", news))
			if !tt.last {
				g.tells(begins("a", "{you{id}}"))
				g.hears(gets("a", mine), ended("a"))
			}
			s.completes()
			g.hears(ended("w"))
			g.leaves()
			if rec := g.wantRecord(1000, ""); rec.ShortCircuitPolicy != tt.policy {
				t.Errorf("the record names the Policy %q, want %q", rec.ShortCircuitPolicy, tt.policy)
			}
		})
	}
}

// subscribed begins the subscription watch under each id, whose services take it, and
// returns the ends of these.
func (g *guest) subscribed(ids ...string) []*socket {
	g.n.t.Helper()
	services := make([]*socket, len(ids))
	for i, id := range ids {
		g.tells(begins(id, watch))
		services[i] = g.n.socket()
		services[i].takes(g.n.t)
	}
	return services
}

// idsOf returns the ids of n operations.
func idsOf(n int) []string {
	ids := make([]string, n)
	for i := range ids {
		ids[i] = "s" + strconv.Itoa(i)
	}
	return ids
}

// idle waits until the Node has done all that the client has asked for: it has read a
// frame behind that, and so its answers are out, for a clock that jumps.
func (g *guest) idle() { g.Send(wspeer.Fin|wspeer.Pong, "") }

// TestSessionBounds covers how many operations a client may have at once on one session,
// and how many it may begin in a second: by default, by a Policy, and by the stricter of
// two. One past a bound gets its error and counts for neither, an operation has its place
// until the client knows that it is over, and another session has bounds of its own.
func TestSessionBounds(t *testing.T) {
	for _, tt := range []struct {
		name string
		talks
		most, rate int
	}{
		{"by default", talks{}, 20, 10},
		{"of a Policy", talks{route: attached("own"), docs: []string{operationRules("own", `{maxSessionOperations: 3, sessionOperationsPerSecond: 2}`, "")}}, 3, 2},
		{"of a Policy with one of them", talks{route: attached("own"), docs: []string{operationRules("own", `{sessionOperationsPerSecond: 40}`, "")}}, 20, 40},
		{"the stricter of two", talks{edge: attached("all"), route: attached("own"), docs: []string{
			operationRules("all", `{maxSessionOperations: 2, sessionOperationsPerSecond: 7}`, ""), operationRules("own", `{maxSessionOperations: 30, sessionOperationsPerSecond: 4}`, "  slot: own\n"),
		}}, 2, 4},
		{"without a Policy that does not apply", talks{route: attached("own"), docs: []string{operationRules("own", `{maxSessionOperations: 1, sessionOperationsPerSecond: 1}`, "  when: \"'x-guest' in request.headers\"\n")}}, 20, 10},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n := tt.open(t)
			defer n.resting()()
			many := errorOf("RZ-RT-033", "the session has "+strconv.Itoa(tt.most)+" operations, as many as it may have at once")
			fast := errorOf("RZ-RT-033", "the session begins more than "+strconv.Itoa(tt.rate)+" operations in a second")
			g := n.meet()
			var services []*socket
			for ids := idsOf(tt.most); len(ids) > 0; {
				now := ids[:min(len(ids), tt.rate)]
				services, ids = append(services, g.subscribed(now...)...), ids[len(now):]
				g.idle()
				n.clk.Advance(time.Second)
			}
			// One that finds no place takes no part of the rate.
			for range tt.rate + 1 {
				g.tells(begins("more", me))
				g.hears(messageOf("error", "more", "["+many+"]"))
			}
			other := n.meet()
			other.tells(begins("a", me))
			other.hears(gets("a", mine), ended("a"))
			other.leaves()

			services[0].completes()
			g.hears(ended("s0"))
			for range tt.rate {
				g.tells(begins("a", me))
				g.hears(gets("a", mine), ended("a"))
			}
			g.tells(begins("a", me))
			g.hears(messageOf("error", "a", "["+fast+"]"))
			g.idle()
			n.clk.Advance(time.Second/time.Duration(tt.rate) - 1)
			g.tells(begins("a", me))
			g.hears(messageOf("error", "a", "["+fast+"]"))
			g.idle()
			n.clk.Advance(1)
			g.tells(begins("a", me))
			g.hears(gets("a", mine), ended("a"))
			g.tells(begins("a", me))
			g.hears(messageOf("error", "a", "["+fast+"]"))

			for i, s := range services[1:] {
				s.gives(news)
				g.hears(gets("s"+strconv.Itoa(i+1), news))
				s.completes()
				g.hears(ended("s" + strconv.Itoa(i+1)))
			}
			g.leaves()
			g.wantRecord(1000, "")
		})
	}
}

// TestSessionEndedOperations covers the operations that are over for their client but still
// hold their unit and their memory, since a peer takes its time: a client may begin another
// one as soon as it can know that one is over, but once twice as many hold something as it
// may have at once, its session reads nothing more until one of them lets go. No operation
// is refused for that, and the end of the session ends the wait.
func TestSessionEndedOperations(t *testing.T) {
	const most, held = 2, 4
	bounded := talks{route: attached("own"), docs: []string{operationRules("own", `{maxSessionOperations: 2, sessionOperationsPerSecond: 1000}`, "")}}
	// letGo begins subscriptions and lets go of each at once, and returns their services,
	// which have got the goodbye and have not answered it.
	letGo := func(t *testing.T, g *guest) []*socket {
		t.Helper()
		services := make([]*socket, held)
		for i := range services {
			services[i] = g.subscribed("a")[0]
			g.tells(ended("a"))
			services[i].Want(inText, ended("1"))
			services[i].WantClose(1000, "")
		}
		return services
	}
	// answers has a service answer the goodbye.
	answers := func(s *socket) {
		s.Bye(1000, "")
		s.Leave()
	}
	// holds waits until so many operations hold a unit beside the session.
	holds := func(t *testing.T, n *served, want int64) {
		t.Helper()
		waitUntil(t, "the units of "+strconv.FormatInt(want, 10)+" operations", func() bool { return n.units.InUse() == 1+want })
	}
	// waits begins a subscription for which there is no place yet, and checks that it does
	// not begin while the Node serves a client of another session from its handshake to its
	// goodbye.
	waits := func(t *testing.T, g *guest) {
		t.Helper()
		g.hands(begins("a", watch))
		other := g.n.meet()
		other.tells(begins("a", me))
		other.hears(gets("a", mine), ended("a"))
		other.leaves()
		holds(t, g.n, held)
		if len(g.n.ups.sockets) != 0 {
			t.Fatal("an operation has begun beside those that still hold their units")
		}
	}
	t.Run("a service that says no goodbye", func(t *testing.T) {
		n := bounded.open(t)
		defer n.resting()()
		g := n.meet()
		for range 3 {
			letGo(t, g)
			waits(t, g)
			// The time that a service has for its goodbye is over.
			n.clk.Advance(5 * time.Second)
			s := n.socket()
			s.takes(t)
			holds(t, n, 1)
			s.gives(news)
			g.hears(gets("a", news))
			s.completes()
			g.hears(ended("a"))
			holds(t, n, 0)
		}
		g.leaves()
		g.wantRecord(1000, "")
	})
	t.Run("a service whose goodbye comes", func(t *testing.T) {
		n := bounded.open(t)
		defer n.resting()()
		g := n.meet()
		services := letGo(t, g)
		waits(t, g)
		answers(services[2])
		s := n.socket()
		s.takes(t)
		holds(t, n, held)
		for _, i := range []int{0, 1, 3} {
			answers(services[i])
		}
		holds(t, n, 1)
		s.completes()
		g.hears(ended("a"))
		g.leaves()
		g.wantRecord(1000, "")
	})
	t.Run("a session that goes away", func(t *testing.T) {
		n := bounded.open(t)
		defer n.resting()()
		g := n.meet()
		letGo(t, g)
		waits(t, g)
		n.sendsAway(codeDrain)
		// The time of the services is over first, so there is a place for the operation in
		// hand, and the session waits for nothing else.
		n.clk.Advance(4 * time.Second)
		g.ends(1001, "")
		if len(n.ups.sockets) != 0 {
			t.Error("an operation has begun on a session that goes away")
		}
		g.wantRecord(1001, "")
	})
	t.Run("at the cap", func(t *testing.T) {
		n := bounded.open(t)
		defer n.resting()()
		g := n.meet()
		services := g.subscribed(idsOf(most)...)
		// An operation that its service completes is over with that, and one that its client
		// lets go of at once. No other one waits for a goodbye.
		services[0].Send(inText, ended("1"))
		g.hears(ended("s0"))
		services = append(services, g.subscribed("s2")...)
		g.tells(ended("s1"))
		services = append(services, g.subscribed("s3")...)
		holds(t, n, held)
		// Nor does a refusal.
		g.tells(begins("a", me))
		g.hears(denied("a", "RZ-RT-033", "the session has 2 operations, as many as it may have at once"))
		services[1].Want(inText, ended("1"))
		for _, s := range services[:most] {
			s.WantGoodbye(1000, "")
		}
		for i, s := range services[most:] {
			s.completes()
			g.hears(ended("s" + strconv.Itoa(most+i)))
		}
		g.leaves()
		g.wantRecord(1000, "")
	})
	// What the tests share has to be of no bubble.
	if _, err := sharedPreview(); err != nil {
		t.Fatal(err)
	}
	t.Run("a client that reads nothing", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			n := bounded.open(t)
			defer n.resting()()
			g := n.meet()
			for i := range held + 2 {
				if i <= held {
					// The operation is over at once, with an error that its client does not take.
					g.tells(begins("a"+strconv.Itoa(i), "{"))
				}
				synctest.Wait()
				if got, want := n.units.InUse()-1, int64(min(i+1, held)); got != want {
					t.Fatalf("%d operations hold a unit, want %d", got, want)
				}
			}
			// The time of a write to the client is over, which then has some for what is on
			// its way, and for the goodbye. It reads again once the session knows that.
			n.clk.Advance(30 * time.Second)
			synctest.Wait()
			f := g.Next()
			for ; f.First == inText; f = g.Next() {
				g.heard++
			}
			if code, _ := wspeer.ReadClose(f.Payload); f.First != wspeer.Fin|wspeer.Close || code != 1013 || g.heard > 1+held {
				t.Errorf("the client gets %v behind %d messages, want a close with 1013", f, g.heard)
			}
			g.Bye(1013, "")
			<-g.over
			g.wantRecord(1013, "")
		})
	})
}

// TestSessionLongID covers what an operation with a long id holds of the memory of the Node:
// the id, which its client has chosen, and as much for each of its messages that there may be
// at a time.
func TestSessionLongID(t *testing.T) {
	id := strings.Repeat("i", 900<<10)
	for protocol, tt := range map[string]struct {
		start  string
		copies int64
	}{modern: {"subscribe", 3}, legacy: {"start", 4}} {
		t.Run(protocol, func(t *testing.T) {
			n := talks{}.open(t)
			defer n.resting()()
			g := n.join("/graphql", protocol)
			g.tells(sayInit)
			g.hears(sayAck)
			idle := n.budget.Used()
			g.tells(messageOf(tt.start, id, operation(watch, "")))
			s := n.socket()
			s.takes(t)
			// The message itself is not kept.
			g.idle()
			if got, want := n.budget.Used()-idle, tt.copies*int64(len(id)); got < want || got > want+int64(len(id))/2 {
				t.Errorf("an operation with an id of %d bytes holds %d, want %d times the id", len(id), got, tt.copies)
			}
			s.completes()
			g.hears(ended(id))
			g.leaves()
			g.wantRecord(1000, "")
		})
	}
}

// TestSessionNodeBounds covers what an operation takes of the Node: an in-flight unit,
// that of a subscription in the share of long-lived operations, and the room of its
// messages. One that the Node has nothing left for gets an error with the code of that,
// and the session and its other operations go on; whatever ends gives back what it took.
func TestSessionNodeBounds(t *testing.T) {
	t.Run("units", func(t *testing.T) {
		n := talks{units: 3, edge: "  limits:\n    maxLongLivedPercent: 100\n"}.open(t)
		defer n.resting()()
		g := n.meet()
		services := g.subscribed("a", "b")
		g.tells(begins("c", me))
		g.hears(denied("c", "RZ-RT-005", "Node at capacity"))
		services[0].completes()
		g.hears(ended("a"))
		waitUntil(t, "the unit of the operation that is over", func() bool { return n.units.InUse() == 2 })
		g.tells(begins("c", me))
		g.hears(gets("c", mine), ended("c"))
		services[1].gives(news)
		g.hears(gets("b", news))
		services[1].completes()
		g.hears(ended("b"))
		g.leaves()
		g.wantRecord(1000, "")
	})
	t.Run("the share", func(t *testing.T) {
		n := talks{units: 10, edge: "  limits:\n    maxLongLivedPercent: 30\n"}.open(t)
		defer n.resting()()
		g := n.meet()
		// The session has a place itself.
		services := g.subscribed("a", "b")
		g.tells(begins("c", watch))
		g.hears(denied("c", "RZ-RT-005", "Node at capacity"))
		g.tells(begins("c", me))
		g.hears(gets("c", mine), ended("c"))
		services[0].completes()
		g.hears(ended("a"))
		waitUntil(t, "the place of the subscription that is over", func() bool { return n.units.LongLived() == 2 })
		services[0] = g.subscribed("c")[0]
		for i, id := range []string{"c", "b"} {
			services[i].completes()
			g.hears(ended(id))
		}
		g.leaves()
		g.wantRecord(1000, "")
	})
	t.Run("memory", func(t *testing.T) {
		n := talks{}.open(t)
		defer n.resting()()
		g := n.meet()
		service := g.subscribed("a")[0]
		giveBack := n.spend()
		for _, document := range []string{me, watch} {
			g.tells(begins("b", document))
			g.hears(denied("b", "RZ-RT-004", "Buffer budget exhausted"))
		}
		// What the subscription has reserved is its own.
		service.gives(news)
		g.hears(gets("a", news))
		giveBack()
		g.tells(begins("b", me))
		g.hears(gets("b", mine), ended("b"))
		service.completes()
		g.hears(ended("a"))
		g.leaves()
		g.wantRecord(1000, "")
	})
	t.Run("memory to read a message", func(t *testing.T) {
		n := talks{}.open(t)
		defer n.resting()()
		g := n.meet()
		var members strings.Builder
		for i := range 2000 {
			fmt.Fprintf(&members, `"%04d":0,`, i)
		}
		// The session has the memory for this message, and not for its names too.
		held := int64(0)
		for n.budget.ReserveStream(body.Increment, 0) == nil {
			held += body.Increment
		}
		g.tells(messageOf("subscribe", "a", operation(me, `,"extensions":{`+strings.TrimSuffix(members.String(), ",")+`}`)))
		waitUntil(t, "the session that waits", func() bool { return n.budget.Waiting() == 1 })
		n.budget.ReleaseStream(held, 0)
		g.hears(gets("a", mine), ended("a"))
		g.leaves()
		g.wantRecord(1000, "")
	})
}
