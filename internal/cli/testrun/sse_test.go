// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package testrun

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

// TestEventReader checks how a stream is read, by the rules of the HTML
// Standard for text/event-stream.
func TestEventReader(t *testing.T) {
	for _, tc := range []struct {
		name, stream string
		want         []streamEvent
	}{
		{"every field", "event: created\nid: 7\ndata: a\n\n", []streamEvent{{"created", "7", "a"}}},
		{"no type is message", "data: a\n\n", []streamEvent{{"message", "", "a"}}},
		{"an empty type is message", "event: x\nevent:\ndata: a\n\n", []streamEvent{{"message", "", "a"}}},
		{"data of several lines", "data: a\ndata:\ndata: b\n\n", []streamEvent{{"message", "", "a\n\nb"}}},
		{"empty data", "data\n\ndata:\n\n", []streamEvent{{"message", "", ""}, {"message", "", ""}}},
		{"one space after the colon goes", "data:a\n\ndata:  a \n\n", []streamEvent{{"message", "", "a"}, {"message", "", " a "}}},
		{"a colon in the value", "data: a: b\n\n", []streamEvent{{"message", "", "a: b"}}},
		{"comments and unknown fields", ": ping\n\n: ping\nretry: 10\nfoo: bar\nDATA: x\ndata: a\n\n", []streamEvent{{"message", "", "a"}}},
		{"an event without data is none", "event: x\nid: 7\n\ndata: a\n\n", []streamEvent{{"message", "", "a"}}},
		{"an id belongs to its event", "id: 7\ndata: a\n\ndata: b\n\n", []streamEvent{{"message", "7", "a"}, {"message", "", "b"}}},
		{"an id with a NUL is ignored", "id: 7\nid: 8\x00\ndata: a\n\n", []streamEvent{{"message", "7", "a"}}},
		{"CRLF", "event: x\r\ndata: a\r\ndata: b\r\n\r\ndata: c\r\n\r\n", []streamEvent{{"x", "", "a\nb"}, {"message", "", "c"}}},
		{"CR", "event: x\rdata: a\r\rdata: b\r\r", []streamEvent{{"x", "", "a"}, {"message", "", "b"}}},
		{"endings of every kind", "data: a\r\ndata: b\rdata: c\n\r\ndata: d\n\r", []streamEvent{{"message", "", "a\nb\nc"}, {"message", "", "d"}}},
		{"a byte order mark", "\ufeffdata: a\n\n", []streamEvent{{"message", "", "a"}}},
		{"a second byte order mark is text", "\ufeff\ufeffdata: a\n\ndata: b\n\n", []streamEvent{{"message", "", "b"}}},
		{"an event that the end cuts", "data: a\n\ndata: b\n", []streamEvent{{"message", "", "a"}}},
		{"a line that the end cuts", "data: a\n\ndata: b", []streamEvent{{"message", "", "a"}}},
		{"nothing", "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// One byte a read: no rule depends on how the bytes come.
			r := newEventReader(io.MultiReader(slices.Collect(func(yield func(io.Reader) bool) {
				for i := range len(tc.stream) {
					if !yield(strings.NewReader(tc.stream[i : i+1])) {
						return
					}
				}
			})...), maxHeld)
			var got []streamEvent
			for {
				e, err := r.next()
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				got = append(got, e)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("events %q, want %q", got, tc.want)
			}
		})
	}
}

// TestAnEventIsNotHeldBack checks that a CR that completes an event does so by
// itself: a reader that waits for the LF that may follow would wait for the
// next event.
func TestAnEventIsNotHeldBack(t *testing.T) {
	r, w := io.Pipe()
	defer func() { _ = r.Close() }()
	go func() { _, _ = io.WriteString(w, "data: a\r\r") }()
	if e, err := newEventReader(r, maxHeld).next(); err != nil || e.data != "a" {
		t.Errorf("next = %q, %v, want the event", e, err)
	}
}

// stream answers with an event stream of text, which ends with it, or, when
// left is set, stays open until the client leaves, which stream reports there.
func stream(text string, left chan<- struct{}) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "Text/Event-Stream; charset=utf-8")
		w.Header().Set("X-Stream", "orders")
		_, _ = io.WriteString(w, text) //nolint:gosec // G705: the answer of a test's server.
		if left == nil {
			return
		}
		_ = http.NewResponseController(w).Flush()
		<-r.Context().Done()
		left <- struct{}{}
	}
}

// orders is a stream of three order events.
const orders = ": connected\n\nevent: created\nid: 1\ndata: {\"id\":\"42\",\"total\":10.50}\n\n" +
	"event: shipped\nid: 2\ndata: by sea\n\ndata: done\n\n"

// TestEvents checks the comparison of each member of an event, and what a case
// says of a stream that differs or ends early.
func TestEvents(t *testing.T) {
	srv := httptest.NewServer(stream(orders, nil))
	t.Cleanup(srv.Close)
	for _, tc := range []struct {
		name, events string
		want         []string
	}{
		{"every member", `[{event: created, id: "1", data: '{"id":"42","total":10.50}', json: {total: 10.5}}, {event: shipped, id: "2", data: by sea}, {event: message, id: "", data: done}]`, nil},
		{"any event", "[{}, {}, {}]", nil},
		{"the first ones alone", "[{event: created}]", nil},
		{"another type", "[{event: created}, {event: created}]", []string{`events[1].event is "shipped", want "created"`}},
		{"another id", `[{id: "7"}]`, []string{`events[0].id is "1", want "7"`}},
		{"other data", "[{}, {data: by air}]", []string{`events[1].data is "by sea", want "by air"`}},
		{"other json", `[{json: {id: "43", state: open}}]`, []string{`events[0].json.id is "42", want "43"`, "events[0].json.state missing"}},
		{"data that is no JSON", "[{}, {json: {}}]", []string{"events[1].data is not one JSON value"}},
		{"every difference of an event", `[{event: a, id: b, data: c, json: 1}, {event: never read}]`, []string{
			`events[0].event is "created", want "a"`, `events[0].id is "1", want "b"`,
			`events[0].data is "{\"id\":\"42\",\"total\":10.50}", want "c"`, `events[0].json is {"id":"42","total":10.50}, want 1`,
		}},
		{"an event too many", "[{}, {}, {}, {}, {}]", []string{"the stream ended after 3 of 5 events"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			check(t, failures(t, targetAt(t, srv.URL, still()), t.TempDir(),
				caseFileOf("{name: c, protocol: sse, request: {method: GET, path: /x}, expect: {headers: {x-stream: orders}, events: "+tc.events+"}}")), tc.want...)
		})
	}
}

// TestTheCaseClosesTheStream checks that a case ends an endless stream itself:
// as soon as it has read the events it expects, at the first that differs, and
// at once when it expects none.
func TestTheCaseClosesTheStream(t *testing.T) {
	left := make(chan struct{}, 1)
	srv := httptest.NewServer(stream(orders, left))
	t.Cleanup(srv.Close)
	for _, tc := range []struct{ name, expect, want string }{
		{"after the last event it expects", "{events: [{}, {event: shipped}]}", ""},
		{"at the event that differs", "{events: [{id: x}, {}, {}, {}]}", `events[0].id is "1", want "x"`},
		{"without events", "{headers: {x-stream: orders}}", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var want []string
			if tc.want != "" {
				want = []string{tc.want}
			}
			check(t, failures(t, targetAt(t, srv.URL, still()), t.TempDir(),
				caseFileOf("{name: c, protocol: sse, request: {method: GET, path: /x}, expect: "+tc.expect+"}")), want...)
			<-left
		})
	}
}

// TestAnswersThatAreNoStream checks an sse case whose answer has another status
// or type than a stream.
func TestAnswersThatAreNoStream(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/refused":
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, "data: a\n\n")
		case "/json":
			w.Header().Set("Content-Type", "application/json")
		case "/untyped":
			w.Header()["Content-Type"] = nil
		case "/busy":
			w.Header().Set("Content-Type", typeEventStream)
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, "data: later\n\n")
		}
	}))
	t.Cleanup(srv.Close)
	for _, tc := range []struct {
		name, path, expect string
		want               []string
	}{
		{"a refusal", "/refused", "{events: [{}]}", []string{"status 401, want 200"}},
		{"an expected refusal", "/refused", "{status: 401, headers: {content-type: application/problem+json}}", nil},
		{"a refusal with another header", "/refused", "{status: 401, headers: {content-type: text/plain}}", []string{`header content-type is "application/problem+json", want "text/plain"`}},
		{"json", "/json", "{events: [{}]}", []string{`content-type is "application/json", want text/event-stream`}},
		{"json without expected events", "/json", "{status: 200}", []string{`content-type is "application/json", want text/event-stream`}},
		{"no type", "/untyped", "{status: 200}", []string{`content-type is "", want text/event-stream`}},
		{"a stream of another status", "/busy", "{status: 503, events: [{data: later}]}", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			check(t, failures(t, targetAt(t, srv.URL, still()), t.TempDir(),
				caseFileOf("{name: c, protocol: sse, request: {method: GET, path: "+tc.path+"}, expect: "+tc.expect+"}")), tc.want...)
		})
	}
}

// TestEventsAreBounded checks that a case holds at most its bound of an event,
// whether one line of it or all of them pass it, and none of what is no event.
func TestEventsAreBounded(t *testing.T) {
	const bound = 32
	for _, tc := range []struct {
		name, stream string
		want         []string
	}{
		{"within", "data: " + strings.Repeat("x", bound-6) + "\n\n", nil},
		{"one line", "data: " + strings.Repeat("x", bound) + "\n\n", []string{"events[0] is larger than 32 bytes"}},
		{"a line without an end", strings.Repeat("x", 10*bound), []string{"events[0] is larger than 32 bytes"}},
		{"many lines", strings.Repeat("data:x\n", bound) + "\n", []string{"events[0] is larger than 32 bytes"}},
		{"many comments", strings.Repeat(": ping\n\n", bound) + "data: x\n\n", nil},
		{"many events without data", strings.Repeat("event: ping\n\n", bound) + "data: x\n\n", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(stream(tc.stream, nil))
			t.Cleanup(srv.Close)
			tg := targetAt(t, srv.URL, still())
			tg.held = bound
			check(t, failures(t, tg, t.TempDir(), caseFileOf("{name: c, protocol: sse, request: {method: GET, path: /x}, expect: {events: [{}]}}")), tc.want...)
		})
	}
}

// TestAStreamThatBreaks checks the failure of a stream whose connection fails.
func TestAStreamThatBreaks(t *testing.T) {
	tg := targetAt(t, "http://gateway.example", still()).through(roundTripper(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {typeEventStream}}, ContentLength: -1, Request: r,
			Body: &scriptedBody{reads: []func() (string, error){
				func() (string, error) { return "data: a\n\n", nil },
				func() (string, error) { return "", errors.New("connection reset") },
			}},
		}, nil
	}))
	check(t, failures(t, tg, t.TempDir(), caseFileOf("{name: c, protocol: sse, request: {method: GET, path: /x}, expect: {events: [{}, {}]}}")),
		"reading the stream failed after 1 of 2 events: connection reset")
}

// TestSecretsStayOutOfEvents checks that no member of an event shows what a
// request header read from a file.
func TestSecretsStayOutOfEvents(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get("X-Key")
		stream("event: "+key+"\nid: "+key+"\ndata: {\"key\":\""+key+"\"}\n\n", nil)(w, r)
	}))
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	write(t, dir, "key", "s3cr3t")
	check(t, failures(t, targetAt(t, srv.URL, still()), dir, caseFileOf(
		"{name: c, protocol: sse, request: {method: GET, path: /x, headers: {x-key: {file: key}}}, expect: {events: [{event: a, id: b, data: c, json: {key: d}}]}}")),
		`events[0].event is "{file: key}", want "a"`, `events[0].id is "{file: key}", want "b"`,
		`events[0].data is "{\"key\":\"{file: key}\"}", want "c"`, `events[0].json.key is "{file: key}", want "d"`)
}
