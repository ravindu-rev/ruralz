// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package graphql

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream"
	gql "github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
)

// The parts that the sessions of clients are made of
// (docs/architecture/07-multi-protocol.md "Messages of a session"). The tests of the request
// handler play whole sessions.

// TestPace covers how fast the operations of a session may begin: as many at once as in a
// second, then one more whenever such a part of a second has passed. One that is refused
// takes nothing, and a pause does not add up.
func TestPace(t *testing.T) {
	const ms = time.Millisecond
	// begin has that many operations begin at once, so long after the first ones.
	type begin struct {
		at         time.Duration
		n, allowed int
	}
	for _, tt := range []struct {
		name      string
		perSecond int
		begins    []begin
	}{
		{"as many at once as in a second", 10, []begin{{0, 12, 10}}},
		{"one more for each part of a second", 10, []begin{{0, 10, 10}, {100*ms - 1, 1, 0}, {100 * ms, 2, 1}, {150 * ms, 1, 0}, {400 * ms, 4, 3}}},
		{"refused ones take nothing", 10, []begin{{0, 100, 10}, {50 * ms, 100, 0}, {100 * ms, 100, 1}}},
		{"a pause does not add up", 10, []begin{{0, 10, 10}, {time.Hour, 100, 10}, {time.Hour + 100*ms, 100, 1}}},
		{"at an even pace", 10, []begin{{0, 1, 1}, {100 * ms, 1, 1}, {200 * ms, 1, 1}, {300 * ms, 11, 10}}},
		{"one in a second", 1, []begin{{0, 2, 1}, {time.Second - 1, 1, 0}, {time.Second, 2, 1}}},
		{"a number that does not divide a second", 3, []begin{{0, 4, 3}, {333 * ms, 1, 0}, {334 * ms, 2, 1}, {time.Minute, 4, 3}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			start, p := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC), paceOf(tt.perSecond)
			for _, b := range tt.begins {
				allowed := 0
				for range b.n {
					if p.allow(start.Add(b.at)) {
						allowed++
					}
				}
				if allowed != b.allowed {
					t.Errorf("%d of %d operations may begin after %v, want %d", allowed, b.n, b.at, b.allowed)
				}
			}
		})
	}
}

// TestSpoken covers the subprotocol of a session: the first that its client offers and the
// Node speaks.
func TestSpoken(t *testing.T) {
	for _, tt := range []struct {
		name   string
		offers []string
		want   string
	}{
		{"none", nil, ""},
		{"graphql-transport-ws", []string{"graphql-transport-ws"}, "graphql-transport-ws"},
		{"graphql-ws", []string{"graphql-ws"}, "graphql-ws"},
		{"both, in the order of the client", []string{"graphql-ws, graphql-transport-ws"}, "graphql-ws"},
		{"both, in fields of their own", []string{"graphql-transport-ws", "graphql-ws"}, "graphql-transport-ws"},
		{"behind protocols of others", []string{"chat, mqtt", "v1.graphql, graphql-ws"}, "graphql-ws"},
		{"only protocols of others", []string{"chat"}, ""},
		{"in other letters", []string{"GraphQL-WS"}, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := spoken(http.Header{"Sec-Websocket-Protocol": tt.offers})
			if got != tt.want {
				t.Errorf("spoken(%q) = %q, want %q", tt.offers, got, tt.want)
			}
			if _, ok := dialectOf(got); ok != (tt.want != "") {
				t.Errorf("dialectOf(%q) = %t", got, ok)
			}
		})
	}
}

// joined returns the messages as text.
func joined(messages ...words) []string {
	texts := make([]string, len(messages))
	for i, m := range messages {
		texts[i] = string(slices.Concat(m...))
	}
	return texts
}

// TestDialectRefused covers how an operation is refused in each protocol: with the list of
// its errors, or with the first one in graphql-ws, where errors that refuse nothing are a
// result.
func TestDialectRefused(t *testing.T) {
	const id, first, list = `a"b`, `{"message":"one"}`, `[{"message":"one"},{"message":"two"}]`
	failed := refusal{list: []byte(list), status: http.StatusBadRequest, code: "RZ-RT-033"}
	told := refusal{list: []byte(list), status: http.StatusOK}
	of := func(typ, payload string) string {
		return `{"id":"a\"b","type":"` + typ + `","payload":` + payload + `}`
	}
	for _, tt := range []struct {
		protocol, name string
		r              refusal
		want           []string
	}{
		{"graphql-transport-ws", "one that failed", failed, []string{of("error", list)}},
		{"graphql-transport-ws", "one that did not fail", told, []string{of("error", list)}},
		{"graphql-ws", "one that failed", failed, []string{of("error", first)}},
		{"graphql-ws", "one that did not fail", told, []string{of("data", `{"errors":`+list+`}`), `{"id":"a\"b","type":"complete"}`}},
	} {
		t.Run(tt.name+" in "+tt.protocol, func(t *testing.T) {
			speak, _ := dialectOf(tt.protocol)
			if got := joined(speak.refused(id, tt.r)...); !slices.Equal(got, tt.want) {
				t.Errorf("refused = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestMistaken covers what a client of graphql-ws gets for a message that is wrong.
func TestMistaken(t *testing.T) {
	for id, want := range map[string]string{
		"":  `{"type":"connection_error","payload":{"message":"the message has no id of an operation"}}`,
		"a": `{"id":"a","type":"error","payload":{"message":"the message has no id of an operation"}}`,
	} {
		if got := joined(mistaken(id, errNameless)); !slices.Equal(got, []string{want}) {
			t.Errorf("mistaken(%q) = %q, want %q", id, got, want)
		}
	}
}

// oneError returns the list of one error with the message and the code, "" for none.
func oneError(message, code string) string {
	if code == "" {
		return `[{"message":"` + message + `"}]`
	}
	return `[{"message":"` + message + `","extensions":{"code":"` + code + `"}}]`
}

// TestRefusalOf covers what the client of an operation is told, and what the records say, of
// each kind of error: its own words where it has some, else the title of its code. Nothing of
// the cause is in it.
func TestRefusalOf(t *testing.T) {
	const cause = "10.0.0.1:443: what the client must not see"
	f := &feeds{statuses: errcode.Statuses()}
	own := refusal{list: []byte(`[{"message":"own words"}]`), status: http.StatusForbidden, code: "RZ-PLG-002"}
	for _, tt := range []struct {
		name string
		err  error
		want refusal
	}{
		{"the response of a Policy", &denied{own}, own},
		{"an error of the library", &gql.Error{Code: gql.CodeRefused, Message: "no", Cause: errors.New(cause)}, refusal{[]byte(oneError("no", "RZ-RT-033")), http.StatusBadRequest, "RZ-RT-033"}},
		{"an unknown document", &gql.Error{Code: gql.CodeQueryNotFound, Message: "PersistedQueryNotFound"}, refusal{[]byte(oneError("PersistedQueryNotFound", "PERSISTED_QUERY_NOT_FOUND")), http.StatusOK, ""}},
		{"a coded error", errcode.Wrap("RZ-UP-003", errors.New(cause)), refusal{[]byte(oneError("Gateway Timeout", "RZ-UP-003")), http.StatusGatewayTimeout, "RZ-UP-003"}},
		{"the error of a leg", &upstream.LegError{Upstream: "shop", Endpoint: "10.0.0.1:443", Err: errcode.Wrap("RZ-UP-001", errors.New(cause))}, refusal{[]byte(oneError("Bad Gateway", "RZ-UP-001")), http.StatusBadGateway, "RZ-UP-001"}},
		{"no room", filter.ErrBudget, refusal{[]byte(oneError("Buffer budget exhausted", "RZ-RT-004")), http.StatusServiceUnavailable, "RZ-RT-004"}},
		{"any other", errors.New(cause), refusal{[]byte(oneError("Internal fault", "RZ-RT-025")), http.StatusInternalServerError, "RZ-RT-025"}},
	} {
		for how, err := range map[string]error{"alone": tt.err, "behind another": fmt.Errorf("an operation: %w", tt.err)} {
			t.Run(tt.name+" "+how, func(t *testing.T) {
				if got := f.refusal(err); string(got.list) != string(tt.want.list) || got.status != tt.want.status || got.code != tt.want.code {
					t.Errorf("refusal = %s with %d %q, want %s with %d %q", got.list, got.status, got.code, tt.want.list, tt.want.status, tt.want.code)
				}
			})
		}
	}
}

// TestFailedLog covers the line that the Node's log has at debug of an operation that
// failed, and what gets none.
func TestFailedLog(t *testing.T) {
	const head = `level=DEBUG msg="a GraphQL operation has failed" resource_kind=Route resource_name=graph `
	own := func(code string, cause error) error { return &gql.Error{Code: code, Message: "refused", Cause: cause} }
	why := errors.New("the reason")
	for _, tt := range []struct {
		name string
		err  error
		// failed is the line of an operation of a session or a subscription, and refused
		// that of any other request, whose access record has the code.
		failed, refused string
	}{
		{"an error that says it all", own("RZ-RT-033", nil), `upstream=reviews error="RZ-RT-033: refused"`, ""},
		{"an error with a cause", own("RZ-RT-015", why), `upstream=reviews error="RZ-RT-015: refused: the reason"`, `error="RZ-RT-015: refused: the reason"`},
		{"a code with a cause", errcode.Wrap("RZ-UP-009", why), `upstream=reviews error="RZ-UP-009: the reason"`, ""},
		{"a leg", &upstream.LegError{Upstream: "loans", Err: errcode.Wrap("RZ-UP-001", why)}, `upstream=loans error="RZ-UP-001: the reason"`, ""},
		{"a leg with an error of its own", &upstream.LegError{Upstream: "loans", Err: own("RZ-RT-015", why)}, `upstream=loans error="RZ-RT-015: refused: the reason"`, `error="RZ-RT-015: refused: the reason"`},
		{"no memory", filter.ErrBudget, `upstream=reviews error="RZ-RT-004: ` + filter.ErrBudget.Error() + `"`, ""},
		{"a fault", why, `upstream=reviews error="RZ-RT-025: the reason"`, ""},
		{"a Policy that refuses it", &denied{refusal{code: "RZ-RL-001"}}, `upstream=reviews error="RZ-RL-001: graphql: a Policy has refused the operation"`, ""},
		{"a Policy that answers it", &denied{}, "", ""},
		{"a hash whose document is asked for", own(gql.CodeQueryNotFound, nil), "", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n := newNode(t, 1<<20)
			f := feedsOf(NewEngine(t.Context(), EngineConfig{Logger: n.logger()}), "graph", nil, &snapshot.Limits{})
			for _, does := range []struct {
				what string
				do   func()
				want string
			}{
				{"failed", func() { f.failed(t.Context(), "reviews", tt.err) }, tt.failed},
				{"refused", func() { f.refused(t.Context(), tt.err) }, tt.refused},
			} {
				n.log.Reset()
				does.do()
				want := does.want
				if want != "" {
					want = head + want + "\n"
				}
				if got := n.log.String(); got != want {
					t.Errorf("%s writes %q, want %q", does.what, got, want)
				}
			}
		})
	}
	t.Run("without an Upstream", func(t *testing.T) {
		n := newNode(t, 1<<20)
		f := feedsOf(NewEngine(t.Context(), EngineConfig{Logger: n.logger()}), "graph", nil, &snapshot.Limits{})
		f.failed(t.Context(), "", own("RZ-RT-033", nil))
		if got, want := n.log.String(), head+`error="RZ-RT-033: refused"`+"\n"; got != want {
			t.Errorf("the log has %q, want %q", got, want)
		}
	})
	t.Run("on a Node that serves no GraphQL", func(t *testing.T) {
		f := feedsOf(nil, "graph", nil, &snapshot.Limits{})
		f.failed(t.Context(), "reviews", why)
		f.refused(t.Context(), own("RZ-RT-015", why))
	})
}

// TestAnswerOf covers what the response of a Policy is for an operation: its result, its
// errors, or an error that says what the response is.
func TestAnswerOf(t *testing.T) {
	const list = `[{"message":"one"},{"message":"two"}]`
	for _, tt := range []struct {
		name string
		gen  filter.Response
		// result is the result, and list has the errors where there is none.
		result, list string
	}{
		{"a result", filter.Response{Status: http.StatusOK, Body: []byte(`{"data":{"me":1}}`)}, `{"data":{"me":1}}`, ""},
		{"a result with errors", filter.Response{Status: http.StatusOK, Body: []byte(`{"data":null,"errors":` + list + `}`)}, `{"data":null,"errors":` + list + `}`, ""},
		{"errors alone", filter.Response{Status: http.StatusForbidden, Code: "RZ-PLG-002", Body: []byte(`{"errors":` + list + `}`)}, "", list},
		{"a denial", filter.Response{Status: http.StatusTooManyRequests, Code: "RZ-RL-003"}, "", oneError("Too Many Requests", "RZ-RL-003")},
		{"a denial with a detail", filter.Response{Status: http.StatusBadGateway, Code: "RZ-RT-012", Detail: "Policy mask"}, "", oneError("Response Policy failed: Policy mask", "RZ-RT-012")},
		{"another body", filter.Response{Status: http.StatusOK, Body: []byte("hello")}, "", oneError("a Policy has answered with something else than a GraphQL result", "")},
		{"no body", filter.Response{Status: http.StatusNoContent}, "", oneError("a Policy has answered with something else than a GraphQL result", "")},
		{"neither data nor errors", filter.Response{Status: http.StatusOK, Body: []byte(`{"errors":[]}`)}, "", oneError("a Policy has answered with something else than a GraphQL result", "")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			result, err := answerOf(&tt.gen, nil)
			if string(result) != tt.result {
				t.Errorf("the result is %q, want %q", result, tt.result)
			}
			var d *denied
			if tt.list == "" {
				if err != nil {
					t.Errorf("the error is %v, want none", err)
				}
			} else if !errors.As(err, &d) || string(d.list) != tt.list || d.status != tt.gen.Status || d.code != tt.gen.Code {
				t.Errorf("the error is %+v, want %s with %d %q", err, tt.list, tt.gen.Status, tt.gen.Code)
			}
		})
	}
	t.Run("without room to read it", func(t *testing.T) {
		if result, err := answerOf(&filter.Response{Status: http.StatusOK, Body: []byte(`{"data":null}`)}, full()); result != nil || !errors.Is(err, errRoom) {
			t.Errorf("answerOf = %q, %v, want %v", result, err, errRoom)
		}
	})
}

// full returns a memory that has nothing left.
func full() gql.Memory { return &allocs.Ledger{Limit: 1, Refusal: errRoom} }

// TestSpoiled covers what a Policy may make of a result: another one, or nothing. That the
// Node has no memory to read it is no fault of the Policy.
func TestSpoiled(t *testing.T) {
	result := []byte(reviewEvent)
	for _, tt := range []struct {
		name string
		out  []byte
		m    gql.Memory
		want string
	}{
		{"the result itself", result, full(), "complete"},
		{"nothing", nil, full(), "complete"},
		{"another result", []byte(`{"data":null}`), nil, "complete"},
		{"no result", []byte(`{}`), nil, codeSpoiled},
		{"no JSON", []byte(`{"data":null`), nil, codeSpoiled},
		{"another result that there is no room to read", []byte(`{"data":null}`), full(), "RZ-RT-004"},
	} {
		if got := endOf(spoiled(result, tt.out, tt.m)); got != tt.want {
			t.Errorf("%s: spoiled = %s, want %s", tt.name, got, tt.want)
		}
	}
}

// TestPatient covers the memory for a message of a client: a session waits for what others
// have, as it does to read the message, and gives up only when it ends.
func TestPatient(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := body.NewBudget(4*body.Increment, nil)
		st, err := stream.Open(stream.Config{Budget: b, MaxChunk: chunkBytes})
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		half := st.Half(stream.ToUpstream)
		ctx, end := context.WithCancelCause(t.Context())
		p := &patient{half: half, work: func(n int64) error { return half.Work(ctx, n) }}
		const more = 2 * body.Increment
		if err := p.Reserve(more); err != nil || b.StreamUsed() != more {
			t.Fatalf("Reserve = %v with %d bytes in use, want %d", err, b.StreamUsed(), more)
		}
		rest := b.Effective() - more
		if err := b.ReserveStream(rest, 0); err != nil {
			t.Fatal(err)
		}
		waits := func() <-chan error {
			t.Helper()
			done := make(chan error, 1)
			go func() { done <- p.Reserve(body.Increment) }()
			synctest.Wait()
			if b.Waiting() != 1 {
				t.Fatalf("Reserve = %v without a wait", <-done)
			}
			return done
		}
		done := waits()
		b.ReleaseStream(rest, 0)
		if err := <-done; err != nil || b.StreamUsed() != more+body.Increment {
			t.Errorf("Reserve = %v with %d bytes in use, want %d", err, b.StreamUsed(), more+body.Increment)
		}
		p.Release(more)
		if used := b.StreamUsed(); used != body.Increment {
			t.Errorf("%d bytes are in use, want the %d that were not given back", used, body.Increment)
		}
		if err := b.ReserveStream(b.Effective()-body.Increment, 0); err != nil {
			t.Fatal(err)
		}
		done = waits()
		end(errLeft)
		if err := <-done; !errors.Is(err, errLeft) {
			t.Errorf("Reserve = %v for a session that ends, want %v", err, errLeft)
		}
	})
}

// TestInWords covers the response in the place of a result: an error of the library is told
// in the words of GraphQL, in the media type that the client takes, and the record names the
// leg behind it. Any other is an error of the request.
func TestInWords(t *testing.T) {
	n := newNode(t, 1<<20)
	r := post(`{"query":"{me}"}`)
	r.Header.Set("Accept", "application/graphql-response+json")
	o := n.begin(r).Outbound()
	leg := &upstream.LegError{Upstream: "shop", Endpoint: "10.0.0.1:443", Attempts: 2, Err: errcode.Wrap("RZ-UP-009", errors.New("reset"))}

	u, err := inWords(o, &gql.Error{Code: gql.CodeResult, Message: "no result", Cause: leg})
	if err != nil || u.Upstream != "shop" || u.Endpoint != "10.0.0.1:443" || u.Attempts != 2 || u.Status != http.StatusBadGateway {
		t.Fatalf("inWords = %+v, %v, want a response with the leg that has failed", u, err)
	}
	if message := wantError(t, u.Generated, http.StatusBadGateway, "RZ-RT-015"); message != "no result" || u.Generated.Header.Get("Content-Type") != gql.MediaTypeResult {
		t.Errorf("the response is %q as %s", message, u.Generated.Header.Get("Content-Type"))
	}
	if u, err = inWords(o, &gql.Error{Code: gql.CodeRefused, Message: "no"}); err != nil || u.Upstream != "" || u.Attempts != 0 {
		t.Errorf("inWords = %+v, %v, want a response of no leg", u, err)
	}
	wantError(t, u.Generated, http.StatusBadRequest, "RZ-RT-033")

	for name, tt := range map[string]struct {
		err  error
		code string
	}{
		"a leg that has failed": {leg, "RZ-UP-009"},
		"no room":               {filter.ErrBudget, "RZ-RT-004"},
		"a fault":               {errors.New("a fault"), ""},
	} {
		u, err := inWords(o, tt.err)
		if code, _ := errcode.CodeOf(err); u != nil || !errors.Is(err, tt.err) || code != tt.code {
			t.Errorf("%s: inWords = %+v, %v with %q, want the error with %q", name, u, err, code, tt.code)
		}
	}
}

// TestOperationHeader covers the header section of the operations of a session: that of the
// handshake, without what makes it one and what is about a body or a stored response of the
// client, and with the fields of a POST that has a JSON body.
func TestOperationHeader(t *testing.T) {
	client := http.Header{
		"Authorization": {"Bearer t"}, "Cookie": {"a=1", "b=2"}, "X-Tenant": {"acme"}, "Origin": {"https://app.example.com"},
		"Connection": {"Upgrade"}, "Upgrade": {"websocket"}, "Sec-Websocket-Key": {"AAAA"}, "Sec-Websocket-Version": {"13"},
		"Sec-Websocket-Protocol": {"graphql-ws"}, "Sec-Websocket-Extensions": {"permessage-deflate"},
		"If-None-Match": {`"1"`}, "Range": {"bytes=0-1"}, "Accept": {"text/html"},
	}
	before := maps.Clone(client)
	got := operationHeader(client)
	want := http.Header{
		"Authorization": {"Bearer t"}, "Cookie": {"a=1", "b=2"}, "X-Tenant": {"acme"}, "Origin": {"https://app.example.com"},
		"Accept": {"application/graphql-response+json, application/json;q=0.9"}, "Content-Type": {"application/json"}, "Content-Length": {"0"},
	}
	if !maps.EqualFunc(got, want, slices.Equal) {
		t.Errorf("operationHeader = %v, want %v", got, want)
	}
	if !maps.EqualFunc(client, before, slices.Equal) {
		t.Errorf("the header section of the client is %v now", client)
	}
	got.Add("Cookie", "c=3")
	if strings.Join(client["Cookie"], ";") != "a=1;b=2" {
		t.Errorf("a field that an operation adds to is one of the client: %q", client["Cookie"])
	}
}
