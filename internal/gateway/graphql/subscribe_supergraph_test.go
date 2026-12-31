// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package graphql

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream"
)

// The subscription of the tests of this file: its events come from "reviews", and the
// name of the product that each is about from "products".
const (
	addedDocument = `subscription { reviewAdded(upc: "1") { body product { name } } }`
	addedEvent    = `{"data":{"reviewAdded":{"body":"fine","product":{"__typename":"Product","upc":"1"}}}}`
	addedName     = `{"data":{"_entities":[{"__typename":"Product","name":"Table"}]}}`
	addedResult   = `{"data":{"reviewAdded":{"body":"fine","product":{"name":"Table"}}}}`
)

// follows returns a shop whose reviews come on l, and a Federated on it.
func follows(tb testing.TB, l *line) (*shop, *Federated) {
	tb.Helper()
	s := newShop(tb)
	s.products.answer, s.live = addedName, l
	s.on = s.route("live")
	return s, s.federated()
}

// added is the request with the subscription.
func added() *http.Request { return post(`{"query":` + quoted(addedDocument) + `}`) }

// idle checks that nothing of the operations of s is left but what the Node keeps.
func (s *shop) idle() {
	s.tb.Helper()
	if n := s.units.InUse(); n != 0 {
		s.tb.Errorf("%d in-flight units stay taken", n)
	}
	if asked, ended := len(s.products.got), s.products.ended.Load(); int64(asked) != ended {
		s.tb.Errorf("%d of the %d requests to products ended", ended, asked)
	}
}

// TestSubscribeSupergraph follows a subscription on a supergraph: the subgraph that has
// its events is asked for them on the leg of its own Upstream, with the header fields of
// the client, and the subgraph that has the rest is asked for each event anew. Nothing
// is left between two events but the one connection.
func TestSubscribeSupergraph(t *testing.T) {
	l, services := dialing(t)
	s, f := follows(t, l)
	r := added()
	r.Header["Authorization"] = []string{"Bearer of a Policy"}
	w := s.watch(f, s.clk, r)
	service := <-services
	got := l.one()
	if want := (upstream.Target{Step: "reviews", Method: http.MethodPost, Path: "/api/graph", MaxBodyBytes: 1 << 16, Subscription: true}); got.to != want {
		t.Errorf("the leg goes to %+v, want %+v", got.to, want)
	}
	if h := got.o.X.Header(); h.Get("Accept") != "text/event-stream" || h.Get("Content-Type") != "application/json" || h.Get("Authorization") != "Bearer of a Policy" {
		t.Errorf("the leg sends the header %v", h)
	}
	var request struct{ Query string }
	if err := json.Unmarshal([]byte(got.text), &request); err != nil || !strings.HasPrefix(request.Query, "subscription") || strings.Contains(request.Query, "name}") {
		t.Errorf("reviews is asked for %q, %v, want its own part of the subscription", request.Query, err)
	}
	if !got.o.Own || !got.o.Readable {
		t.Errorf("the request is the Node's own: %t, readable: %t", got.o.Own, got.o.Readable)
	}

	service.Want(text, `{"type":"connection_init"}`)
	service.Send(text, `{"type":"connection_ack"}`)
	service.Want(text, `{"id":"1","type":"subscribe","payload":`+got.text+`}`)
	w.want("open reviews-upstream")
	for i := range 3 {
		service.Send(text, next(addedEvent))
		w.want("next " + addedResult)
		if n := len(s.products.got); n != i+1 {
			t.Fatalf("products got %d requests for %d events", n, i+1)
		}
		s.idle()
	}
	if to := s.products.got[0]; !strings.Contains(to.text, `"upc":"1"`) || to.to.Subscription || to.o.X.Header().Get("Authorization") != "Bearer of a Policy" {
		t.Errorf("products got %s on a leg to %+v", to.text, to.to)
	}
	service.Send(text, `{"id":"1","type":"complete"}`)
	w.want("over complete")
	service.WantGoodbye(1000, "")
	w.ends()
	s.idle()
}

// TestSubscribeSupergraphEvents covers what becomes of an event: what others do not
// have is an error in its result, and one that cannot have a result ends the
// subscription, which the subgraph is told.
func TestSubscribeSupergraphEvents(t *testing.T) {
	long := `{"data":{"_entities":[{"__typename":"Product","name":"` + strings.Repeat("a", chunkBytes) + `"}]}}`
	for _, tt := range []struct {
		name  string
		event string
		// products is what the other subgraph answers, and then what comes after it.
		products string
		then     io.Reader
		// client is what the client hears, and goes on that another event is a
		// result then.
		client string
		goesOn bool
	}{
		{
			name: "the other subgraph is down", event: addedEvent, products: `{"data":`, then: broken{err: io.ErrUnexpectedEOF},
			client: `next {"errors":[{"message":"a subgraph did not answer","path":["reviewAdded","product"],"extensions":{"code":"RZ-UP-004"}}],"data":{"reviewAdded":{"body":"fine","product":{"name":null}}}}`, goesOn: true,
		},
		{
			name: "errors beside the data", event: `{"data":{"reviewAdded":null},"errors":[{"message":"no","path":["reviewAdded"]}]}`, products: addedName,
			client: `next {"errors":[{"message":"no","path":["reviewAdded"]}],"data":{"reviewAdded":null}}`, goesOn: true,
		},
		{name: "an event that is no result", event: `{}`, products: addedName, client: "over RZ-RT-015"},
		{name: "more than the client may get, with what others have", event: addedEvent, products: long, client: "over RZ-RT-013"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			l, services := dialing(t)
			s, f := follows(t, l)
			s.products.answer, s.products.then = tt.products, tt.then
			w := s.watch(f, s.clk, added())
			service := <-services
			service.Want(text, `{"type":"connection_init"}`)
			service.Send(text, `{"type":"connection_ack"}`)
			service.Want(text, `{"id":"1","type":"subscribe","payload":`+l.one().text+`}`)
			w.want("open reviews-upstream")
			service.Send(text, next(tt.event))
			if tt.goesOn {
				w.want(tt.client)
				s.products.answer, s.products.then = addedName, nil
				service.Send(text, next(addedEvent))
				w.want("next " + addedResult)
				service.Send(text, `{"id":"1","type":"complete"}`)
				w.want("over complete")
			} else {
				service.Want(text, `{"id":"1","type":"complete"}`)
				w.want(tt.client)
			}
			service.WantGoodbye(1000, "")
			w.ends()
			s.idle()
		})
	}
}

// TestSubscribeSupergraphOver covers a subscription on a supergraph whose context ends,
// wherever it stands: what the client hears is what has ended that, and the end of its time
// has the code of a request that ran no leg, of one without its response, and of one that
// has it.
func TestSubscribeSupergraphOver(t *testing.T) {
	t.Run("before a leg", func(t *testing.T) {
		l := streaming(t, "event: complete\n\n", nil)
		s, f := follows(t, l)
		// The Node has a plan then, so nothing but the leg waits for anything.
		w := s.watch(f, s.clk, added())
		w.want("open reviews-upstream", "over complete")
		w.ends()
		ctx, stop := context.WithCancelCause(t.Context())
		stop(context.DeadlineExceeded)
		v := &viewer{tb: t, heard: make(chan string, 4)}
		f.subscribe(ctx, s.accepted(f, added()), v)
		v.want("over RZ-RT-007")
		if len(l.got) != 1 {
			t.Errorf("reviews got %d requests, want that of the first subscription alone", len(l.got))
		}
	})
	for _, tt := range []struct {
		name  string
		cause error
		early bool
		want  string
	}{
		{"before the subgraph has it", context.DeadlineExceeded, true, "over RZ-UP-003"},
		{"while another subgraph is asked", context.DeadlineExceeded, false, "over RZ-UP-009"},
		{"while another subgraph is asked for a client that lets go", errLeft, false, "over " + errLeft.Error()},
	} {
		t.Run(tt.name, func(t *testing.T) {
			l, services := dialing(t)
			s, f := follows(t, l)
			s.products.hangs = make(chan struct{}, 1)
			w := s.watch(f, s.clk, added())
			service := <-services
			service.Want(text, `{"type":"connection_init"}`)
			if tt.early {
				w.stop(tt.cause)
				service.WantClose(1000, "")
				service.WantEnd()
			} else {
				service.Send(text, `{"type":"connection_ack"}`)
				service.Want(text, `{"id":"1","type":"subscribe","payload":`+l.one().text+`}`)
				w.want("open reviews-upstream")
				service.Send(text, next(addedEvent))
				<-s.products.hangs
				w.stop(tt.cause)
				service.Want(text, over)
				service.WantGoodbye(1000, "")
			}
			w.want(tt.want)
			w.ends()
			if n := s.units.InUse(); n != 0 {
				t.Errorf("%d in-flight units stay taken", n)
			}
		})
	}
}

// TestSubscribeSupergraphErrors covers a subgraph that ends a subscription with errors:
// the client gets them as it gets those of a result.
func TestSubscribeSupergraphErrors(t *testing.T) {
	l, services := dialing(t)
	s, f := follows(t, l)
	w := s.watch(f, s.clk, added())
	service := <-services
	service.Want(text, `{"type":"connection_init"}`)
	service.Send(text, `{"type":"connection_ack"}`)
	service.Want(text, `{"id":"1","type":"subscribe","payload":`+l.one().text+`}`)
	service.Send(text, `{"id":"1","type":"error","payload":[{"message":"no such product","locations":[{"line":1,"column":1}]}]}`)
	w.want("open reviews-upstream", `failed [{"message":"no such product","path":["reviewAdded"]}]`, "over complete")
	service.WantGoodbye(1000, "")
	w.ends()
	s.idle()
}

// TestSubscribeOneResult covers a subgraph that opens no subscription: a GraphQL result
// is the one event of it, one with errors alone ends it, and any other answer fails
// it, with what the access record says of the leg.
func TestSubscribeOneResult(t *testing.T) {
	const one = `{"data":{"reviewAdded":{"body":"fine","product":null}}}`
	answer := func(status int, body io.Reader) func(l *line) *snapshot.UpstreamResponse {
		return func(l *line) *snapshot.UpstreamResponse { return l.response(status, "application/json", body) }
	}
	made := func(res *filter.Response) func(l *line) *snapshot.UpstreamResponse {
		return func(*line) *snapshot.UpstreamResponse {
			return &snapshot.UpstreamResponse{Status: res.Status, Generated: res, Upstream: "reviews-upstream"}
		}
	}
	for _, tt := range []struct {
		name   string
		answer func(l *line) *snapshot.UpstreamResponse
		client []string
		whole  int
	}{
		{"a result", answer(http.StatusOK, strings.NewReader(one)), []string{"open reviews-upstream", "next " + one, "over complete"}, 1},
		{
			"errors alone", answer(http.StatusBadRequest, strings.NewReader(`{"errors":[{"message":"no"}]}`)),
			[]string{"open reviews-upstream", `failed [{"message":"no","path":["reviewAdded"]}]`, "over complete"},
			1,
		},
		{"nothing in it", answer(http.StatusOK, strings.NewReader(`{}`)), []string{"over RZ-RT-015"}, 1},
		{"an empty list of errors", answer(http.StatusOK, strings.NewReader(`{"errors":[]}`)), []string{"over RZ-RT-015"}, 1},
		{"no JSON", answer(http.StatusOK, strings.NewReader(`<html>`)), []string{"over RZ-RT-015"}, 1},
		{"an error status and no result", answer(http.StatusBadGateway, strings.NewReader(`<html>`)), []string{"over RZ-UP-011"}, 1},
		{"no body", answer(http.StatusNoContent, http.NoBody), []string{"over RZ-RT-015"}, 1},
		{"more than an event may have", answer(http.StatusOK, strings.NewReader(`{"data":{"a":"`+strings.Repeat("a", chunkBytes)+`"}}`)), []string{"over RZ-RT-013"}, 1},
		{"cut short", answer(http.StatusOK, broken{err: io.ErrUnexpectedEOF}), []string{"over RZ-UP-004"}, 1},
		{"a denial of a Policy of the leg", made(&filter.Response{Status: http.StatusTooManyRequests, Code: "RZ-RL-001"}), []string{"over RZ-RL-001"}, 0},
		{"a result that a Policy of the leg made", made(&filter.Response{Status: http.StatusOK, Body: []byte(one)}), []string{"open reviews-upstream", "next " + one, "over complete"}, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			l := &line{tb: t}
			l.answer = func(context.Context) (*snapshot.UpstreamResponse, error) { return tt.answer(l), nil }
			s, f := follows(t, l)
			hooks := &policies{n: s.node, run: func(b []byte) ([]byte, error) { return b, nil }}
			w := s.watch(f, s.clk, added(), func(w *watching) { w.o.Hooks = hooks })
			w.want(tt.client...)
			w.ends()
			s.idle()
			if hooks.whole != tt.whole {
				t.Errorf("the answer was made whole %d times, want %d", hooks.whole, tt.whole)
			}
		})
	}
}

// TestSubscribeLegRecord covers what the access record says of the leg of a subscription
// that has no event, whoever keeps it from one.
func TestSubscribeLegRecord(t *testing.T) {
	recorded := func(t *testing.T, err error) {
		t.Helper()
		if le := (*upstream.LegError)(nil); !errors.As(err, &le) || le.Upstream != "reviews-upstream" || le.Endpoint != "reviews:4000" || le.Attempts != 2 {
			t.Errorf("it ends with %#v, want what the leg came to", err)
		}
	}
	l := &line{tb: t}
	l.answer = func(context.Context) (*snapshot.UpstreamResponse, error) {
		return l.response(http.StatusOK, "text/html", strings.NewReader(`<html>`)), nil
	}
	s, f := follows(t, l)
	var err error
	w := s.watch(f, s.clk, added(), func(w *watching) { w.v.told = func(e error) { err = e } })
	w.want("over RZ-RT-015")
	w.ends()
	recorded(t, err)

	l = streaming(t, "event: next\n\n", nil)
	n, p, clk := reading(t, l)
	w = n.watch(p, clk, post(`{"query":`+quoted(reviewed)+`}`), func(w *watching) {
		w.v.told, w.v.denied = func(e error) { err = e }, errcode.Errorf("RZ-RT-005", "full")
	})
	w.want("open reviews-upstream", "over RZ-RT-005")
	w.ends()
	recorded(t, err)
}

// TestSubscribeAlone covers two clients with the same subscription: each has a leg, a
// connection and events of its own, and the end of one leaves the other alone
// (docs/architecture/07-multi-protocol.md "Subscriptions").
func TestSubscribeAlone(t *testing.T) {
	l, services := dialing(t)
	s, f := follows(t, l)
	first, second := s.watch(f, s.clk, added()), s.watch(f, s.clk, added())
	a, b := <-services, <-services
	l.mu.Lock()
	requests := slices.Clone(l.got)
	l.mu.Unlock()
	if len(requests) != 2 || requests[0].text != requests[1].text {
		t.Fatalf("reviews got %d requests, want two that ask for the same", len(requests))
	}
	accept := `{"id":"1","type":"subscribe","payload":` + requests[0].text + `}`
	a.Want(text, `{"type":"connection_init"}`)
	a.Send(text, `{"type":"connection_ack"}`)
	a.Want(text, accept)
	// One of the two has an event, and nobody knows which: the other has none before it
	// gets one of its own.
	a.Send(text, next(addedEvent))
	on, off := first, second
	select {
	case got := <-first.heard:
		if got != "open reviews-upstream" {
			t.Fatalf("the first client hears %q", got)
		}
	case got := <-second.heard:
		if got != "open reviews-upstream" {
			t.Fatalf("the second client hears %q", got)
		}
		on, off = second, first
	}
	on.want("next " + addedResult)
	b.Want(text, `{"type":"connection_init"}`)
	b.Send(text, `{"type":"connection_ack"}`)
	b.Want(text, accept)
	off.want("open reviews-upstream")
	on.stop(errLeft)
	a.Want(text, `{"id":"1","type":"complete"}`)
	a.WantGoodbye(1000, "")
	on.want("over " + errLeft.Error())
	<-on.done
	b.Send(text, next(addedEvent))
	off.want("next " + addedResult)
	b.Send(text, `{"id":"1","type":"complete"}`)
	off.want("over complete")
	b.WantGoodbye(1000, "")
	on.st.Close()
	off.ends()
	s.idle()
}

// TestSubscribeWithoutRoom covers an event for whose result the Node has no memory: it
// ends the subscription, whose events would wait for what others hold.
func TestSubscribeWithoutRoom(t *testing.T) {
	l := streaming(t, "event: next\ndata: "+addedEvent+"\n\n", silence())
	s, f := follows(t, l)
	var back func()
	w := s.watch(f, s.clk, added(), func(w *watching) {
		// The service is asked once there is a plan, which needs some memory too.
		answer := l.answer
		l.answer = func(ctx context.Context) (*snapshot.UpstreamResponse, error) {
			back = spend(s.node, w.v.st, int64(len(addedEvent)+64))
			return answer(ctx)
		}
	})
	w.want("open reviews-upstream", "over RZ-RT-004")
	back()
	w.ends()
	s.idle()
}

// TestSubscribeRefused covers a subscription that never gets to a subgraph.
func TestSubscribeRefused(t *testing.T) {
	l := &line{tb: t}
	s, f := follows(t, l)
	for _, tt := range []struct {
		name string
		mod  func(w *watching)
		stop error
		want string
	}{
		{"a Policy has made a query of it", func(w *watching) {
			if err := w.o.X.Message().SetBody(t.Context(), []byte(`{"query":"{ latestReviews { body } }"}`)); err != nil {
				t.Fatal(err)
			}
		}, nil, "refused RZ-RT-033"},
		{"its request was not decoded", func(w *watching) { w.o.X = undecoded{w.o.X} }, nil, "refused " + errNotDecoded.Error()},
		{"a Policy reads the body of the response", func(w *watching) {
			w.o.Hooks = &policies{refusal: &filter.Response{Status: http.StatusBadGateway, Code: "RZ-RT-012"}}
		}, nil, "refused RZ-RT-012"},
	} {
		t.Run(tt.name, func(*testing.T) {
			w := s.watch(f, s.clk, added(), tt.mod)
			w.want(tt.want)
			w.ends()
		})
	}
	if len(l.got) != 0 {
		t.Errorf("reviews got %d requests", len(l.got))
	}

	// A subscription of the engine that belongs to no operation is a fault of the Node.
	g := &subgraph{of: s.on, name: "reviews", leg: l}
	for name, ctx := range map[string]context.Context{
		"without an operation":   t.Context(),
		"of one with one result": context.WithValue(t.Context(), runKey{}, &run{}),
	} {
		if err := g.subscribe(ctx, []byte(`{}`), nil); !errors.Is(err, errNoRun) {
			t.Errorf("a subscription %s ends with %v, want %v", name, err, errNoRun)
		}
	}
}

// undecoded is a request that no Decoder has read.
type undecoded struct{ filter.Exchange }

// Protocol implements filter.Exchange.
func (undecoded) Protocol() any { return nil }

// TestSubscribeSupergraphFault covers a fault in the work on an event: whoever runs the
// subscription gets it with the stack that it had, and nothing is left behind.
func TestSubscribeSupergraphFault(t *testing.T) {
	l, services := dialing(t)
	s, f := follows(t, l)
	w := s.watch(f, s.clk, added(), func(w *watching) {
		w.o.Hooks = &policies{n: s.node, run: func([]byte) ([]byte, error) { panic("a fault") }}
	})
	service := <-services
	service.Want(text, `{"type":"connection_init"}`)
	service.Send(text, `{"type":"connection_ack"}`)
	service.Want(text, `{"id":"1","type":"subscribe","payload":`+l.one().text+`}`)
	w.want("open reviews-upstream")
	service.Send(text, next(addedEvent))
	service.WantEnd()
	w.ends()
	s.idle()
	fault, ok := w.fault.(snapshot.Fault)
	if !ok || fault.Value != "a fault" || !bytes.Contains(fault.Stack, []byte("subscribe_supergraph_test.go")) {
		t.Errorf("the subscription panicked with %+v, want the fault and its stack", w.fault)
	}
}

// TestSubscribeSupergraphPolicies covers the onChunk Policies of the subgraph's Upstream:
// they see what the subgraph sent, and the others add to what they leave.
func TestSubscribeSupergraphPolicies(t *testing.T) {
	l, services := dialing(t)
	s, f := follows(t, l)
	var seen []string
	w := s.watch(f, s.clk, added(), func(w *watching) {
		w.o.Hooks = &policies{n: s.node, run: func(b []byte) ([]byte, error) {
			seen = append(seen, string(b))
			if len(seen) == 2 {
				return nil, stream.ErrEnd
			}
			return bytes.Replace(b, []byte("fine"), []byte("****"), 1), nil
		}}
	})
	service := <-services
	service.Want(text, `{"type":"connection_init"}`)
	service.Send(text, `{"type":"connection_ack"}`)
	service.Want(text, `{"id":"1","type":"subscribe","payload":`+l.one().text+`}`)
	service.Send(text, next(addedEvent))
	w.want("open reviews-upstream", "next "+strings.Replace(addedResult, "fine", "****", 1))
	service.Send(text, next(addedEvent))
	service.Want(text, `{"id":"1","type":"complete"}`)
	w.want("over complete")
	service.WantGoodbye(1000, "")
	w.ends()
	s.idle()
	if !slices.Equal(seen, []string{addedEvent, addedEvent}) {
		t.Errorf("the Policy saw %q", seen)
	}
}
