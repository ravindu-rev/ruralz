// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/testkit/mockgraph"
)

// Operations on a supergraph for the client of a session and for one over Server-Sent
// Events (docs/architecture/07-multi-protocol.md "Subscriptions"): each is planned and run
// as it is for a request, and an event of a subscription is one more result, for which the
// other subgraphs are asked.

// The subscription of these tests, whose events need two subgraphs beside the one that has
// them, and what the client gets of the event lentEvent.
const (
	lentWhole  = "subscription{lent{id book{title} borrower{name}}}"
	lentEvent  = `{"data":{"lent":{"id":"l1","book":{"__typename":"Book","isbn":"1"},"borrower":{"__typename":"Person","id":"p2"}}}}`
	lentResult = `{"data":{"lent":{"id":"l1","book":{"title":"Notes"},"borrower":{"name":"Grace"}}}}`
)

// reads opens a library of version2 with the spec lines extra of its Gateway, whose clients
// may say something.
func reads(t *testing.T, extra string) *library {
	t.Helper()
	l := newLibrary(t, nil, func(o *kitOptions) { o.start = beyondDeadlines() })
	l.serve(bundle{supergraph: version2, edge: extra})
	return l
}

// reader begins a session on /library, whose connection is acknowledged.
func (l *library) reader(fields ...string) *guest {
	l.t.Helper()
	g := l.join("/library", modern, fields...)
	g.tells(sayInit)
	g.hears(sayAck)
	return g
}

// TestFederatedSession covers the operations of a session on a supergraph: a query over
// some subgraphs, one that has errors of a subgraph beside its data, one of the schema,
// which no subgraph is asked for, a mutation, and a subscription, of whose events the other
// subgraphs have a part.
func TestFederatedSession(t *testing.T) {
	l := reads(t, "")
	defer l.resting()()
	g := l.reader("Authorization", "Bearer p1")
	for _, tt := range []struct{ name, document, result, asked string }{
		{
			"a query", `{book(isbn:"1"){title loans{borrower{name email}}}}`,
			`{"data":{"book":{"title":"Notes","loans":[{"borrower":{"name":"Grace","email":"grace@library.example"}}]}}}`, "books loans people",
		},
		{"who the client is", `{me{name}}`, `{"data":{"me":{"name":"Ada"}}}`, "people"},
		{"the schema", `{__typename __type(name:"Place"){name}}`, `{"data":{"__typename":"Query","__type":{"name":"Place"}}}`, ""},
		{
			"a mutation", `mutation{addBook(book:{isbn:"8",title:"New"}){title} lend(isbn:"2",to:"p1"){id borrower{name}}}`,
			`{"data":{"addBook":{"title":"New"},"lend":{"id":"l3","borrower":{"name":"Ada"}}}}`, "books loans people",
		},
		{
			"a mutation that a subgraph refuses in part", `mutation{addBook(book:{isbn:"8",title:""}){title} lend(isbn:"2",to:"p1"){id}}`,
			`{"errors":[{"message":"a book has a title","path":["addBook"],"extensions":{"code":"NO_TITLE"}}],"data":{"addBook":null,"lend":{"id":"l3"}}}`, "books loans",
		},
	} {
		g.tells(begins("a", tt.document))
		g.hears(gets("a", tt.result), ended("a"))
		if got := alphabetic(l.asked()); got != tt.asked {
			t.Errorf("%s asked %q, want %q", tt.name, got, tt.asked)
		}
	}
	g.tells(begins("s", lentWhole))
	s := l.socket()
	if got := s.takes(t); !strings.Contains(got, "lent {id book {__typename isbn} borrower {__typename id}}") {
		t.Errorf("loans got the subscription %s, want its own part of it", got)
	}
	if s.asked.header.Get("Authorization") != "Bearer p1" || s.asked.subgraph() != mockgraph.Loans {
		t.Errorf("the subscription went to %s with the header %v", s.asked.host, s.asked.header)
	}
	l.ups.take()
	for range 2 {
		s.gives(lentEvent)
		g.hears(gets("s", lentResult))
		got := l.ups.take()
		for _, asked := range got {
			if asked.header.Get("Authorization") != "Bearer p1" {
				t.Errorf("%s is asked for an event with the header %v", asked.subgraph(), asked.header)
			}
		}
		if names := namesOf(got); names != "books people" {
			t.Errorf("an event asked %q, want the two others", names)
		}
		// Another operation runs between two events.
		g.tells(begins("a", `{version}`))
		g.hears(gets("a", `{"data":{"version":"1"}}`), ended("a"))
		l.ups.take()
	}
	s.completes()
	g.hears(ended("s"))
	g.leaves()
	if rec := g.wantRecord(1000, ""); rec.Upstream != mockgraph.Books {
		t.Errorf("the record names the Upstream %q, want that of the last operation that got an answer", rec.Upstream)
	}
}

// namesOf returns the subgraphs that got the requests, in the order of the alphabet.
func namesOf(got []sent) string {
	names := make([]string, len(got))
	for i, s := range got {
		names[i] = s.subgraph()
	}
	slices.Sort(names)
	return strings.Join(names, " ")
}

// TestFederatedEvents covers what becomes of an event whose other subgraphs fail it: the
// client gets what there is of it, with an error for the part that is missing, and the next
// event as if nothing had been. One that is too large with what the others have to add ends
// the subscription, as one does that comes too large from its service.
func TestFederatedEvents(t *testing.T) {
	const (
		partly = `{"errors":[{"message":"a subgraph answered with an error","path":["lent","borrower"],"extensions":{"code":"RZ-UP-011"}}],"data":{"lent":{"id":"l1","book":{"title":"Notes"},"borrower":{"name":null}}}}`
		none   = `{"errors":[{"message":"a subgraph answered with an error","path":["lent","book"],"extensions":{"code":"RZ-UP-011"}}],"data":null}`
	)
	down := func(sent) reply { return reply{status: http.StatusServiceUnavailable, body: "busy"} }
	large := func(sent) reply {
		return jsonReply(`{"data":{"_entities":[{"__typename":"Book","title":"` + strings.Repeat("x", smallChunk) + `"}]}}`)
	}
	for _, tt := range []struct {
		name string
		// fails is the subgraph that answers with answer for an event.
		fails  string
		answer func(sent) reply
		// result is what the client gets of the event, "" where it ends the subscription.
		result string
	}{
		{"a field that may be null", mockgraph.People, down, partly},
		{"a field that may not", mockgraph.Books, down, none},
		{"over the cap with the parts of others", mockgraph.Books, large, ""},
	} {
		t.Run(tt.name+", on a session", func(t *testing.T) {
			l := reads(t, smallChunks)
			defer l.resting()()
			g := l.reader()
			g.tells(begins("a", lentWhole))
			s := l.socket()
			s.takes(t)
			s.gives(lentEvent)
			g.hears(gets("a", lentResult))
			l.instead[tt.fails] = tt.answer
			s.gives(lentEvent)
			if tt.result == "" {
				g.hears(denied("a", "RZ-RT-013", "the operation takes more from the subgraphs than one result may be made of"))
				s.left()
			} else {
				g.hears(gets("a", tt.result))
				delete(l.instead, tt.fails)
				s.gives(lentEvent)
				g.hears(gets("a", lentResult))
				s.completes()
				g.hears(ended("a"))
			}
			g.leaves()
			g.wantRecord(1000, "")
		})
		t.Run(tt.name+", over Server-Sent Events", func(t *testing.T) {
			l := reads(t, smallChunks)
			defer l.resting()()
			c := l.follow("/library", lentWhole)
			p := l.provider()
			c.began()
			p.gives(lentEvent)
			c.next()
			l.instead[tt.fails] = tt.answer
			p.gives(lentEvent)
			if tt.result == "" {
				p.left()
				l.wantFailed(c, eventOf(lentResult), "RZ-RT-013")
				return
			}
			c.next()
			delete(l.instead, tt.fails)
			p.gives(lentEvent)
			p.completes()
			l.wantEvents(c, 3, eventOf(lentResult)+eventOf(tt.result)+eventOf(lentResult)+lastEvent)
		})
	}
}

// TestFederatedEventUnits covers the requests for the parts of an event, each of which has an
// in-flight unit for as long as it runs, as in any fan-out. On a Node without one the part is
// missing, and the subscription goes on.
func TestFederatedEventUnits(t *testing.T) {
	l := reads(t, "")
	defer l.resting()()
	g := l.reader()
	g.tells(begins("a", lentWhole))
	s := l.socket()
	s.takes(t)
	units := l.units.InUse()
	arrived, goOn := make(chan struct{}), make(chan struct{})
	for _, name := range []string{mockgraph.Books, mockgraph.People} {
		l.instead[name] = func(s sent) reply {
			arrived <- struct{}{}
			<-goOn
			return l.answer(s)
		}
	}
	s.gives(lentEvent)
	<-arrived
	<-arrived
	if got := l.units.InUse(); got != units+2 {
		t.Errorf("the Node has %d units in use with two requests for an event, want %d", got, units+2)
	}
	close(goOn)
	g.hears(gets("a", lentResult))
	waitUntil(t, "the end of the requests for the event", func() bool { return l.units.InUse() == units })

	left := l.units.Ceiling() - units
	if err := l.units.Acquire(left); err != nil {
		t.Fatal(err)
	}
	s.gives(lentEvent)
	silent := func(one, other string) string {
		const message, code = `{"message":"a subgraph did not answer","path":["lent","`, `"],"extensions":{"code":"RZ-RT-005"}}`
		return gets("a", `{"errors":[`+message+one+code+","+message+other+code+`],"data":null}`)
	}
	// The two requests run at the same time, so either error may be the first.
	if _, text, _ := g.Message(); string(text) != silent("book", "borrower") && string(text) != silent("borrower", "book") {
		t.Errorf("without a unit the client hears %s, want %s", text, silent("book", "borrower"))
	}
	g.heard++
	l.units.Release(left)
	clear(l.instead)
	s.gives(lentEvent)
	g.hears(gets("a", lentResult))
	s.completes()
	g.hears(ended("a"))
	g.leaves()
	g.wantRecord(1000, "")
}
