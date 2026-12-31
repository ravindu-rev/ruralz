// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package graphql

import (
	"errors"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	gql "github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
)

// Tests of the answers of GraphQL in an event stream, for a client that takes nothing else
// (InEvents), and of the request that a service gets for one.

// eventsAccept is the Accept field of a client that takes an event stream alone.
const eventsAccept = "text/event-stream"

// played returns what the client gets of the stream of src, whose results no Policy
// changes.
func played(t *testing.T, src stream.Source) string {
	t.Helper()
	st, err := stream.Open(stream.Config{Budget: newNode(t, 1<<20).budget, MaxChunk: chunkBytes})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	var out strings.Builder
	h, framer := st.Half(stream.ToClient), src.(stream.Framer)
	for {
		p, err := src.Next(t.Context(), h)
		if errors.Is(err, io.EOF) {
			out.Write(framer.Last())
			return out.String()
		}
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		b, err := h.Run(t.Context(), p)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		before, behind, err := framer.Frame(b)
		if err != nil {
			t.Fatalf("Frame: %v", err)
		}
		out.Write(before)
		out.Write(b)
		out.Write(behind)
		src.Sent(b)
		h.Done()
	}
}

// TestInEvents covers which answers go into an event stream, and what becomes of their
// status and of their header section: a refusal of the Node, and a result from wherever it
// came and with whatever status, but no answer of a Policy and none that is no result.
func TestInEvents(t *testing.T) {
	const (
		result  = `{"data":{"me":{"id":"1"}}}`
		refusal = `{"errors":[{"message":"no","extensions":{"code":"RZ-RT-033"}}]}`
	)
	inEvents := func(text string) string { return beforeResult + text + behindResult + allResults }
	jsonHead := func(more ...string) http.Header {
		h := http.Header{"Content-Type": {"application/json"}}
		for pair := range slices.Chunk(more, 2) {
			h.Add(pair[0], pair[1])
		}
		return h
	}
	eventsHead := func(more ...string) http.Header {
		h := jsonHead(more...)
		h["Content-Type"] = []string{eventsAccept}
		return h
	}
	for _, tt := range []struct {
		name  string
		reply snapshot.Reply
		// text is what the client gets, "" for an answer that stays as it is, and header
		// its header section.
		text   string
		header http.Header
	}{
		{
			name:  "a refusal",
			reply: snapshot.Reply{Status: http.StatusBadRequest, Header: jsonHead("Cache-Control", "no-store"), Generated: true, Words: true, Buffered: true, Code: "RZ-RT-033", Body: []byte(refusal)},
			text:  inEvents(refusal), header: eventsHead("Cache-Control", "no-store", "Vary", "Accept"),
		},
		{
			name:  "a hash that nobody knows",
			reply: snapshot.Reply{Status: http.StatusOK, Header: jsonHead(), Generated: true, Words: true, Buffered: true, Body: []byte("{\"errors\":\n[{\"message\":\"PersistedQueryNotFound\"}]}")},
			text:  inEvents(`{"errors": [{"message":"PersistedQueryNotFound"}]}`), header: eventsHead("Vary", "Accept"),
		},
		{
			name:  "a refusal of which a Policy has made something else",
			reply: snapshot.Reply{Status: http.StatusBadRequest, Header: jsonHead(), Generated: true, Words: true, Buffered: true, Code: "RZ-RT-033", Body: []byte(`{"title":"no"}`)},
		},
		{
			name:  "an answer of a Policy in the shape of a result",
			reply: snapshot.Reply{Status: http.StatusForbidden, Header: jsonHead(), Generated: true, Buffered: true, Body: []byte(refusal)},
		},
		{
			name:  "one with status 200",
			reply: snapshot.Reply{Status: http.StatusOK, Header: jsonHead(), Generated: true, Buffered: true, Body: []byte(result)},
		},
		{
			name:  "a problem document",
			reply: snapshot.Reply{Status: http.StatusTooManyRequests, Header: http.Header{}, Generated: true, Code: "RZ-RL-001"},
		},
		{
			name: "a result",
			reply: snapshot.Reply{Status: http.StatusOK, Buffered: true, Body: []byte(result), Header: jsonHead(
				"Content-Length", "26", "Content-Digest", "sha-256=:AA==:", "Accept-Ranges", "bytes", "Etag", `"v1"`, "Vary", "Accept-Encoding", "Cache-Control", "max-age=60", "X-Served-By", "shop")},
			text: inEvents(result), header: eventsHead("Etag", `W/"v1"`, "Vary", "Accept-Encoding", "Vary", "Accept", "Cache-Control", "max-age=60", "X-Served-By", "shop"),
		},
		{
			name:  "a result of the Response Cache",
			reply: snapshot.Reply{Status: http.StatusOK, Cached: true, Buffered: true, Body: []byte(result), Header: jsonHead("Vary", "accept")},
			text:  inEvents(result), header: eventsHead("Vary", "accept"),
		},
		{
			name:  "a result with line breaks",
			reply: snapshot.Reply{Status: http.StatusOK, Buffered: true, Body: []byte("{\r\n  \"data\": {\n    \"text\": \"a\\nb\"\n  }\n}\n"), Header: jsonHead()},
			text:  inEvents(`{    "data": {     "text": "a\nb"   } } `), header: eventsHead("Vary", "Accept"),
		},
		{
			name:  "errors of a service with a status of their own",
			reply: snapshot.Reply{Status: http.StatusInternalServerError, Buffered: true, Body: []byte(`{"errors":[{"message":"no"}]}`), Header: jsonHead()},
			text:  inEvents(`{"errors":[{"message":"no"}]}`), header: eventsHead("Vary", "Accept", "Cache-Control", "no-store"),
		},
		{
			name:  "errors that say how long they last",
			reply: snapshot.Reply{Status: http.StatusNotFound, Buffered: true, Body: []byte(`{"data":null,"errors":[]}`), Header: jsonHead("Cache-Control", "max-age=5")},
			text:  inEvents(`{"data":null,"errors":[]}`), header: eventsHead("Vary", "Accept", "Cache-Control", "max-age=5"),
		},
		{name: "a page", reply: snapshot.Reply{Status: http.StatusBadGateway, Buffered: true, Body: []byte("<html>Bad Gateway</html>"), Header: http.Header{"Content-Type": {"text/html"}}}},
		{name: "nothing", reply: snapshot.Reply{Status: http.StatusServiceUnavailable, Buffered: true, Body: []byte{}, Header: http.Header{}}},
		{name: "another JSON object", reply: snapshot.Reply{Status: http.StatusUnauthorized, Buffered: true, Body: []byte(`{"error":"no"}`), Header: jsonHead()}},
		{name: "no error in the list", reply: snapshot.Reply{Status: http.StatusOK, Buffered: true, Body: []byte(`{"errors":[]}`), Header: jsonHead()}},
		{name: "the events of a service", reply: snapshot.Reply{Status: http.StatusOK, Buffered: true, Body: []byte(inEvents(result)), Header: eventsHead()}},
		{name: "a body that the Node does not hold", reply: snapshot.Reply{Status: http.StatusOK, Header: jsonHead()}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := tt.reply
			r.Header, r.Body = tt.reply.Header.Clone(), slices.Clone(tt.reply.Body)
			body := r.Body
			m := &allocs.Ledger{Refusal: filter.ErrBudget}
			src, err := InEvents(&r, chunkBytes, m)
			if err != nil {
				t.Fatalf("InEvents: %v", err)
			}
			if string(body) != string(tt.reply.Body) {
				t.Errorf("InEvents wrote %q into the body, which others may read", body)
			}
			if tt.text == "" {
				if src != nil || r.Status != tt.reply.Status || r.Buffered != tt.reply.Buffered || string(r.Body) != string(tt.reply.Body) || !maps.EqualFunc(r.Header, tt.reply.Header, slices.Equal[[]string]) {
					t.Errorf("InEvents has made %+v of %+v, with the events %v", r, tt.reply, src)
				}
				if m.Reserved != 0 {
					t.Errorf("%d bytes stay reserved for nothing", m.Reserved)
				}
				return
			}
			got := string(r.Body)
			if r.Generated != (src == nil) || r.Generated != r.Buffered {
				t.Fatalf("InEvents has made %+v, with the events %v: a refusal is a body, a result an event", r, src)
			}
			if src != nil {
				got = played(t, src)
			}
			if r.Status != http.StatusOK || got != tt.text || r.Code != tt.reply.Code {
				t.Errorf("the client gets %d %s\n%q, want 200\n%q", r.Status, r.Code, got, tt.text)
			}
			if !maps.EqualFunc(r.Header, tt.header, slices.Equal[[]string]) {
				t.Errorf("the header section is %v, want %v", r.Header, tt.header)
			}
		})
	}
}

// TestInEventsBounds covers a result that is longer than an event may be, and one that the
// Node has no memory for.
func TestInEventsBounds(t *testing.T) {
	of := func(size int) string {
		const head, tail = `{"data":{"a":"`, `"}}`
		return head + strings.Repeat("a", size-len(head)-len(tail)) + tail
	}
	reply := func(text string, generated bool) *snapshot.Reply {
		return &snapshot.Reply{Status: http.StatusOK, Header: http.Header{}, Buffered: true, Body: []byte(text), Generated: generated, Words: generated}
	}
	m := &allocs.Ledger{Refusal: filter.ErrBudget}
	if src, err := InEvents(reply(of(chunkBytes), false), chunkBytes, m); err != nil || src == nil {
		t.Errorf("InEvents = %v, %v for the longest result", src, err)
	}
	long := reply(of(chunkBytes+1), false)
	src, err := InEvents(long, chunkBytes, m)
	if e := (*gql.Error)(nil); src != nil || !errors.As(err, &e) || e.Code != gql.CodeChunk || !long.Buffered || long.Status != http.StatusOK || len(long.Header) != 0 {
		t.Errorf("InEvents = %v, %v for one byte more, and left %+v, want %s and the reply as it was", src, err, long, gql.CodeChunk)
	}
	for name, r := range map[string]*snapshot.Reply{
		"a refusal": reply(`{"errors":[{"message":"no"}]}`, true), "a result": reply(of(100), false), "a result on two lines": reply("\n"+of(100), false),
	} {
		m := &allocs.Ledger{Refusal: filter.ErrBudget}
		again := *r
		if _, err := InEvents(&again, chunkBytes, m); err != nil || m.Calls == 0 {
			t.Fatalf("%s: InEvents = %v after %d reservations", name, err, m.Calls)
		}
		for after := 1; after < m.Calls; after++ {
			none, again := &allocs.Ledger{After: after, Refusal: filter.ErrBudget}, *r
			again.Header = http.Header{}
			if src, err := InEvents(&again, chunkBytes, none); src != nil || !errors.Is(err, filter.ErrBudget) || none.Reserved != 0 {
				t.Errorf("%s: InEvents = %v, %v with room for %d reservations of %d, and %d bytes are left", name, src, err, after, m.Calls, none.Reserved)
			}
		}
	}
}

// TestAskedForAResult covers the Accept field that a service gets with a query or a
// mutation: that of the client, but for one that takes an event stream alone, whose service
// is asked for a result in JSON that the Node can read. The client's request stays as it is.
func TestAskedForAResult(t *testing.T) {
	const document = "query{me{id}}"
	for _, tt := range []struct {
		name   string
		accept []string
		want   []string
	}{
		{"no Accept", nil, nil},
		{"a result", []string{"application/json"}, []string{"application/json"}},
		{"events and a result", []string{"text/event-stream, application/json"}, []string{"text/event-stream, application/json"}},
		{"events alone", []string{eventsAccept}, []string{accepted}},
		{"events alone, on two lines", []string{eventsAccept, "*/*;q=0"}, []string{accepted}},
	} {
		for _, r := range []*http.Request{post(`{"query":` + quoted(document) + `}`), get("query", document)} {
			t.Run(tt.name+" with a "+r.Method, func(t *testing.T) {
				if tt.accept != nil {
					r.Header["Accept"] = tt.accept
				}
				r.Header["X-Tenant"] = []string{"acme"}
				n := newNode(t, 1<<20)
				p, l := n.passThrough()
				got, refused := n.run(p, l, r)
				if refused != nil {
					t.Fatalf("the request is answered %d %s", refused.Status, refused.Body)
				}
				alone := !slices.Equal(tt.accept, tt.want)
				if !slices.Equal(got.header["Accept"], tt.want) || got.readable != alone || got.header.Get("X-Tenant") != "acme" {
					t.Errorf("the service gets Accept %q, readable %t, with %v, want %q and %t", got.header["Accept"], got.readable, got.header, tt.want, alone)
				}
				if !slices.Equal(r.Header["Accept"], tt.accept) {
					t.Errorf("the client's Accept is %q after that, want %q", r.Header["Accept"], tt.accept)
				}
			})
		}
	}
}
