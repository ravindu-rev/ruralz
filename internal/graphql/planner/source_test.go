// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package planner

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/graphql/supergraph"
	"github.com/ravindu-rev/ruralz/internal/graphql/syntax"
)

// TestTransport looks at what a Leg is sent, and that its answer is taken as it
// is: nothing between the two follows, stores or unpacks for it.
func TestTransport(t *testing.T) {
	const data = `{"data":{"me":{"name":"n"}}}`
	graph := mustGraph(t, mustRead(t, compose(accounts, "a", "b")))
	for _, tc := range []struct {
		name   string
		answer func(answer *http.Response)
	}{
		{"an answer", func(*http.Response) {}},
		{"one that says it is compressed", func(answer *http.Response) { answer.Header.Set("Content-Encoding", "gzip") }},
		{"a redirect", func(answer *http.Response) {
			answer.StatusCode, answer.Status = http.StatusTemporaryRedirect, "307 Temporary Redirect"
			answer.Header.Set("Location", "http://elsewhere.invalid/")
		}},
		{"cookies", func(answer *http.Response) { answer.Header.Set("Set-Cookie", "session=1; Path=/") }},
		{"no headers", func(answer *http.Response) { answer.Header = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sent := &recorder{to: answers(func(r *http.Request) (*http.Response, error) {
				answer := respond(r, []byte(data))
				tc.answer(answer)
				return answer, nil
			})}
			c, r := mustCall(t, New(graph, func(*supergraph.Subgraph) Leg { return Leg{Transport: sent} }, nil), `{ me { name } }`, ""), newResolver(t)
			for i := range 2 {
				var got client
				if err := serve(by(t, "ann"), r, c, room(), got.takes); err != nil || !slices.Equal(got.texts, []string{data}) {
					t.Errorf("the result is %q, %v, want %s", got.texts, err, data)
				}
				if len(sent.sent) != i+1 {
					t.Fatalf("there are %d requests after %d operations", len(sent.sent), i+1)
				}
			}
			for i, r := range sent.sent {
				if r.Method != http.MethodPost || r.URL.String() != "http://0"+hostEnd+"/" || r.Context().Value(caller{}) != "ann" {
					t.Errorf("the request is %s %s in the context of %v", r.Method, r.URL, r.Context().Value(caller{}))
				}
				want := http.Header{"Accept": {"application/json"}, "Content-Type": {"application/json"}}
				if fmt.Sprint(r.Header) != fmt.Sprint(want) {
					t.Errorf("the request %d has the headers %v, want %v", i, r.Header, want)
				}
				if body := sent.bodies[i]; body != `{"query":"{me {name}}"}` || r.ContentLength != int64(len(body)) {
					t.Errorf("the request has the body %s and says it has %d bytes", body, r.ContentLength)
				}
				// The transport may write into the headers of a request.
				r.Header.Set("Authorization", "of the first")
			}
		})
	}
}

// TestRequestOf tells the requests of a plan apart, whichever is sent first, and has
// their bodies without a read, also of one that is sent again.
func TestRequestOf(t *testing.T) {
	const document = `{ topProducts { name reviews { body } } product(upc: "1") { price reviews { body } } }`
	s := mustRead(t, fixture(t, "v2-two"))
	w := newWorld(t, s)
	var mu sync.Mutex
	places := map[int]string{}
	p := mustPlanner(t, s, answers(func(r *http.Request) (*http.Response, error) {
		number, body := RequestOf(r)
		read, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		mu.Lock()
		defer mu.Unlock()
		if was, ok := places[number]; ok && was != string(body) || !bytes.Equal(read, body) {
			t.Errorf("the request %d is %s, read as %s, and was %s", number, body, read, was)
		}
		places[number] = string(body)
		again, err := r.GetBody()
		if err != nil {
			return nil, err
		}
		of := r.Clone(r.Context())
		of.Body = again
		if n, b := RequestOf(of); n != number || !bytes.Equal(b, body) {
			t.Errorf("the request %d is %d with %s once it is sent again", number, n, b)
		}
		return w.RoundTrip(of)
	}), nil)
	c, r := mustCall(t, p, document, ""), newResolver(t)
	for range 2 {
		if _, err := resolved(t, r, c); err != nil {
			t.Fatal(err)
		}
	}
	if len(places) != c.Requests || places[0] == "" || places[c.Requests-1] == "" {
		t.Errorf("the %d requests have the places %v", c.Requests, places)
	}
	if n, body := RequestOf(&http.Request{Body: http.NoBody}); n != -1 || body != nil {
		t.Errorf("a request of nobody's is number %d with %q", n, body)
	}
}

// TestMutates: a request is a mutation where it runs the fields of one, also when it is
// sent again. What a mutation or a query asks for of entities is a query.
func TestMutates(t *testing.T) {
	s := mustRead(t, fixture(t, "v2-three"))
	for _, tc := range []struct {
		document string
		// want are the operations that the subgraphs get.
		want []string
	}{
		{
			`mutation { addBook(book: {isbn: "1", title: "A"}) { title loans { id } } lend(isbn: "1", to: "2") { id borrower { name } } }`,
			[]string{"mutation addBook", "mutation lend", "query _entities", "query _entities"},
		},
		{`{ book(isbn: "1") { title loans { id } } me { name } }`, []string{"query _entities", "query book", "query me"}},
	} {
		w := newWorld(t, s)
		var mu sync.Mutex
		var got []string
		p := mustPlanner(t, s, answers(func(r *http.Request) (*http.Response, error) {
			_, body := RequestOf(r)
			var sent struct{ Query string }
			if err := json.Unmarshal(body, &sent); err != nil {
				return nil, err
			}
			d, err := syntax.ParseExecutable(sent.Query, 0)
			if err != nil {
				return nil, err
			}
			o := &d.Operations[0]
			mu.Lock()
			defer mu.Unlock()
			got = append(got, string(o.Type)+" "+o.Selections[0].Name)
			again := r.Clone(r.Context())
			if again.Body, err = r.GetBody(); err != nil {
				return nil, err
			}
			if want := o.Type == syntax.Mutation; Mutates(r) != want || Mutates(again) != want {
				t.Errorf("Mutates of %s = %t, and %t once it is sent again, want %t", body, Mutates(r), Mutates(again), want)
			}
			return w.RoundTrip(again)
		}), nil)
		if _, err := resolved(t, newResolver(t), mustCall(t, p, tc.document, "")); err != nil {
			t.Fatal(err)
		}
		if slices.Sort(got); !slices.Equal(got, tc.want) {
			t.Errorf("%s: the subgraphs got %q, want %q", tc.document, got, tc.want)
		}
	}
	if Mutates(&http.Request{Body: http.NoBody}) {
		t.Error("a request of nobody's is a mutation")
	}
}

// ending is the body of an answer that ends with an error.
type ending struct {
	io.Reader
	err, closed error
}

func (e *ending) Read(p []byte) (int, error) {
	n, err := e.Reader.Read(p)
	if errors.Is(err, io.EOF) && e.err != nil {
		err = e.err
	}
	return n, err
}

func (e *ending) Close() error { return e.closed }

// TestFailures says what a client gets, and what the log, for each way in which
// a subgraph can have no GraphQL result. The client learns neither the name of
// the subgraph nor anything that it or its transport has said.
func TestFailures(t *testing.T) {
	reset := errors.New("connection reset by shop.internal")
	status := func(code int, body string) answers {
		return func(r *http.Request) (*http.Response, error) {
			answer := respond(r, []byte(body))
			answer.StatusCode, answer.Status = code, http.StatusText(code)
			return answer, nil
		}
	}
	with := func(body io.ReadCloser) answers {
		return func(r *http.Request) (*http.Response, error) {
			answer := respond(r, nil)
			answer.Body = body
			return answer, nil
		}
	}
	const user = `{"data":{"me":{"name":"n"}}}`
	graph := mustGraph(t, mustRead(t, compose(accounts, "a", "b")))
	for _, tc := range []struct {
		name          string
		answer        answers
		message, code string
		// cause is what the log says after the name of the subgraph, whole.
		cause string
	}{
		{"an error of the transport", func(*http.Request) (*http.Response, error) { return nil, reset }, messageNoAnswer, "RZ-RT-015", reset.Error()},
		{"one with a code of its own", func(*http.Request) (*http.Response, error) {
			return nil, fmt.Errorf("the leg: %w", errcode.Wrap("RZ-UP-005", errors.New("the breaker of shop is open")))
		}, messageNoAnswer, "RZ-UP-005", "the leg: RZ-UP-005: the breaker of shop is open"},
		{"no transport", nil, messageNoAnswer, "RZ-RT-015", "the subgraph has no transport"},
		{"neither an answer nor an error", func(*http.Request) (*http.Response, error) { return nil, nil }, messageNoAnswer, "RZ-RT-015", "the transport has neither an answer nor an error"},
		{"an answer that breaks off", with(&ending{Reader: strings.NewReader(user), err: reset}), messageNoAnswer, "RZ-RT-015", reset.Error()},
		{"one that does not end well", with(&ending{Reader: strings.NewReader(user), closed: reset}), messageNoAnswer, "RZ-RT-015", reset.Error()},
		{"no body", with(nil), messageNoResult, "RZ-RT-015", "the answer is no GraphQL result: jsonval: unexpected end of input at offset 0"},
		{"no body with an error status", func(r *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusServiceUnavailable, Request: r}, nil
		}, messageStatus, "RZ-UP-011", "the answer has the status 503"},
		{"an error status", status(http.StatusBadGateway, "<html>shop.internal is down</html>"), messageStatus, "RZ-UP-011", "the answer has the status 502"},
		{"a redirect", status(http.StatusFound, ""), messageStatus, "RZ-UP-011", "the answer has the status 302"},
		{"an error status with other JSON", status(http.StatusNotFound, `{"error":"no such path"}`), messageStatus, "RZ-UP-011", "the answer has the status 404"},
		{"no JSON", status(http.StatusOK, "shop"), messageNoResult, "RZ-RT-015", "the answer is no GraphQL result: jsonval: invalid character at start of value at offset 0"},
		{"half a character", status(http.StatusOK, `{"data":{"me":{"name":"\ud83d"}}}`), messageNoResult, "RZ-RT-015", "the answer is no GraphQL result: jsonval: unpaired surrogate escape at offset 23"},
		{"no object", status(http.StatusOK, `[`+user+`]`), messageNoResult, "RZ-RT-015", "the answer is no GraphQL result: it is no JSON object with data or errors"},
		{"two objects", status(http.StatusOK, user+user), messageNoResult, "RZ-RT-015", "the answer is no GraphQL result: jsonval: invalid character after top-level value at offset 28"},
		{"no data", status(http.StatusOK, `{"data":null}`), messageNoResult, "RZ-RT-015", "the answer is no GraphQL result: it is no JSON object with data or errors"},
		{"no data and an empty list of errors", status(http.StatusOK, `{"errors":[],"data":null}`), messageNoResult, "RZ-RT-015", "the answer is no GraphQL result: it is no JSON object with data or errors"},
		{"neither data nor errors", status(http.StatusOK, `{"extensions":{"data":{}}}`), messageNoResult, "RZ-RT-015", "the answer is no GraphQL result: it is no JSON object with data or errors"},
		{"data that is no object", status(http.StatusOK, `{"data":"shop"}`), messageNoResult, "RZ-RT-015", "the answer is no GraphQL result: its data is no JSON object"},
		{"errors that are no list", status(http.StatusOK, `{"data":{"me":null},"errors":"shop"}`), messageNoResult, "RZ-RT-015", "the answer is no GraphQL result: its errors are no list"},
		{"one that nests too deep", status(http.StatusOK, `{"data":{"me":{"name":`+strings.Repeat("[", maxNesting-2)+strings.Repeat("]", maxNesting-2)+`}}}`), messageNoResult, "RZ-RT-015", "the answer is no GraphQL result: jsonval: nesting too deep at offset 275"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			leg := Leg{}
			if tc.answer != nil {
				leg.Transport = tc.answer
			}
			c := mustCall(t, New(graph, func(*supergraph.Subgraph) Leg { return leg }, nil), `{ me { name } }`, "")
			got, err := c.Resolve(t.Context(), newResolver(t), room())
			if err != nil {
				t.Fatal(explained(err))
			}
			if want := `{"errors":[{"message":"` + tc.message + `","path":["me"],"extensions":{"code":"` + tc.code + `"}}],"data":{"me":null}}`; string(got.Text) != want || got.Errors != 1 {
				t.Errorf("the result has %d errors: %s\nwant %s", got.Errors, got.Text, want)
			}
			if want := `[subgraph "a": ` + tc.cause + `]`; fmt.Sprint(got.Causes) != want {
				t.Errorf("the log gets %v\nwant %s", got.Causes, want)
			}
		})
	}
}

// TestDeepAnswers takes an answer that nests as deep as one may, which the
// engine reads as well.
func TestDeepAnswers(t *testing.T) {
	const more = maxNesting - 3
	deep := strings.Repeat("[", more) + `"n"` + strings.Repeat("]", more)
	s := mustRead(t, compose(`scalar Any @join__type(graph: A) type Query @join__type(graph: A) @join__type(graph: B) { me: User @join__field(graph: A) } type User @join__type(graph: A) { any: Any }`, "a", "b"))
	p := mustPlanner(t, s, answers(func(r *http.Request) (*http.Response, error) {
		return respond(r, []byte(`{"data":{"me":{"any":`+deep+`}}}`)), nil
	}), nil)
	got, err := resolved(t, newResolver(t), mustCall(t, p, `{ me { any } }`, ""))
	if want := `{"data":{"me":{"any":` + deep + `}}}`; err != nil || string(got) != want {
		t.Errorf("the result is %s, %v, want %s", got, err, want)
	}
}

// TestAnyStatus takes a GraphQL result whatever the status that it comes with:
// services answer with their errors under more than one.
func TestAnyStatus(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusAccepted, http.StatusMultipleChoices, http.StatusBadRequest, http.StatusInternalServerError} {
		for body, want := range map[string]string{
			`{"data":{"me":{"name":"n"}}}`:                                      `{"data":{"me":{"name":"n"}}}`,
			`{"errors":[{"message":"no","path":["me"]}]}`:                       `{"errors":[{"message":"no","path":["me"]}],"data":{"me":null}}`,
			`{"errors":[{"message":"no","path":["me"]}],"data":{"me":null}}`:    `{"errors":[{"message":"no","path":["me"]}],"data":{"me":null}}`,
			`{"errors":[{"message":"no"}],"data":{"me":{"name":"n"}},"a":[{}]}`: `{"errors":[{"message":"no","path":["me"]}],"data":{"me":{"name":"n"}}}`,
		} {
			p := mustPlanner(t, mustRead(t, compose(accounts, "a", "b")), answers(func(r *http.Request) (*http.Response, error) {
				answer := respond(r, []byte(body))
				answer.StatusCode = status
				return answer, nil
			}), nil)
			got, err := resolved(t, newResolver(t), mustCall(t, p, `{ me { name } }`, ""))
			if err != nil || string(got) != want {
				t.Errorf("with the status %d and %s the result is %s, %v\nwant %s", status, body, got, err, want)
			}
		}
	}
}

// TestLateReader has a transport that reads a request once it has answered it,
// as one does that is still sending. It reads its own bytes, though the memory
// that the engine had for them has served another operation by then.
func TestLateReader(t *testing.T) {
	const users = 100
	ids := func(of string) string {
		var b strings.Builder
		for i := range users {
			fmt.Fprintf(&b, `,{"__typename":"User","id":"%s-%d"}`, of, i)
		}
		return b.String()[1:]
	}
	of := ""
	var late []io.Reader
	p := mustPlanner(t, mustRead(t, compose(accounts, "a", "b")), answers(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "0"+hostEnd {
			return respond(r, []byte(`{"data":{"users":[`+ids(of)+`]}}`)), nil
		}
		late = append(late, r.Body)
		return respond(r, []byte(`{"data":{"_entities":[`+strings.Repeat("null,", users-1)+`null]}}`)), nil
	}), nil)
	c, r := mustCall(t, p, `{ users { mail } }`, ""), newResolver(t)
	all := []string{"first", "other", "third"}
	for _, of = range all {
		if _, err := resolved(t, r, c); err != nil {
			t.Fatal(err)
		}
	}
	for i, body := range late {
		got, err := io.ReadAll(body)
		if err != nil || !strings.Contains(string(got), `"representations":[`+ids(all[i])+`]`) {
			t.Errorf("the request %d has %.300s, %v, want the users of the %s operation", i, got, err, all[i])
		}
	}
}
