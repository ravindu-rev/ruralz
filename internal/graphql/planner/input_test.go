// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package planner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/resolve"

	"github.com/ravindu-rev/ruralz/internal/graphql/supergraph"
)

// template returns what the engine has for a text in which $ and a name stand
// for the value of a variable.
func template(text string) resolve.InputTemplate {
	var t resolve.InputTemplate
	done := 0
	for _, at := range regexp.MustCompile(`\$[a-z.]+`).FindAllStringIndex(text, -1) {
		if at[0] > done {
			t.Segments = append(t.Segments, resolve.TemplateSegment{SegmentType: resolve.StaticSegmentType, Data: []byte(text[done:at[0]])})
		}
		v := &resolve.ContextVariable{Path: strings.Split(text[at[0]+1:at[1]], "."), Renderer: resolve.NewJSONVariableRenderer()}
		t.Segments = append(t.Segments, v.TemplateSegment())
		done = at[1]
	}
	if done < len(text) {
		t.Segments = append(t.Segments, resolve.TemplateSegment{SegmentType: resolve.StaticSegmentType, Data: []byte(text[done:])})
	}
	return t
}

// TestWrite writes requests with the variables that have a value, each with
// its name, and leaves out the others.
func TestWrite(t *testing.T) {
	for _, text := range []string{
		`{"a":$a}`,
		`{"a":$a,"b":$b,"c":$c}`,
		`{"a":$a,"b":$b,"c":$c,"after":[]}`,
		`{"before":0,"a":$a,"b":$b,"c":$c}`,
		`{"before":0,"a":$a,"b":$b,"c":$c,"after":{"a":"$"}}`,
		`{"a":$a,"between":0,"b":$b,"c":$c}`,
		`{"x":{"a":$a,"b":$b},"y":{"c":$c}}`,
		`{"body":{"query":"{a(a: \"b\")}","variables":{"a":$a,"b":$b,"representations":[{"c":0}],"c":$c}}}`,
		`{"one":$a,"two":$a,"b":$b}`,
		`{"nothing":0}`,
	} {
		for of := range 8 {
			values, left := map[string][]byte{}, text
			for i, name := range []string{"a", "b", "c"} {
				value := `"none"`
				if of>>i&1 == 1 {
					value = []string{"null", `[1,"x"]`, `{"a":{}}`}[i]
					values[name] = []byte(value)
				}
				left = strings.ReplaceAll(left, "$"+name, value)
			}
			left = regexp.MustCompile(`"[a-z]+":"none",?`).ReplaceAllString(left, "")
			want := strings.ReplaceAll(left, ",}", "}")

			parts, err := partsOf(template(text).Segments)
			if err != nil {
				t.Fatalf("partsOf(%s) = %v", text, err)
			}
			if got := string(write([]byte("-"), parts, values)); got != "-"+want {
				t.Errorf("%s with the values %s is %s, want -%s", text, values, got, want)
			}
			if n := lengthOf(parts, values); n < int64(len(want)) || n > int64(len(want)+len(values)) {
				t.Errorf("%s with the values %s has the length %d, want %d or little more", text, values, n, len(want))
			}
		}
	}
}

// TestOddInput has an error for a request in which the variables cannot be told
// from each other, or that has something else than these, and never makes one
// with another meaning of it.
func TestOddInput(t *testing.T) {
	for _, text := range []string{
		`$a`, `[$a]`, `{"a": $a}`, `{"a":$a$b}`, `{"a":$a`, `"a":$a}`, `{"x": 0, "a":$a}`, `{"a":$a.b}`, `{"a":1$a}`, `":$a}`,
	} {
		if parts, err := partsOf(template(text).Segments); !errors.Is(err, errInput) || parts != nil {
			t.Errorf("partsOf(%s) = %v, %v, want %v", text, parts, err, errInput)
		}
	}
	object := resolve.NewResolvableObjectVariable(&resolve.Object{}).TemplateSegment()
	if parts, err := partsOf([]resolve.TemplateSegment{{SegmentType: resolve.StaticSegmentType, Data: []byte(`{"a":`)}, object}); !errors.Is(err, errInput) || parts != nil {
		t.Errorf("a request with an object of the result has the parts %v, %v, want %v", parts, err, errInput)
	}
}

// TestOpening takes the request that opens a subscription from what the engine
// has for one.
func TestOpening(t *testing.T) {
	for _, tc := range []struct{ name, input, want string }{
		{"as the engine writes it", `{"body":{"variables":{"a":$a,"b":$b},"query":"subscription{a}"},"url":"u","more":{"body":{}}}`, `{"variables":{"b":2},"query":"subscription{a}"}`},
		{"with the body at the end", `{"url":"u","body":{"query":"subscription{a}","variables":{"b":$b}}}`, `{"query":"subscription{a}","variables":{"b":2}}`},
		{"without variables", `{"body":{"query":"subscription{a}"},"url":"u"}`, `{"query":"subscription{a}"}`},
		{"with spaces", ` { "body" : {"query":"subscription{a}"} , "url":"u"} `, `{"query":"subscription{a}"}`},
		{"without a body", `{"url":"u"}`, ""},
		{"with a body that is none", `{"body":"b"}`, ""},
		{"with a variable before it", `{"b":$b,"body":{"query":"subscription{a}"}}`, ""},
		{"with a variable after it", `{"body":{"query":"subscription{a}"},"b":$b,"c":1}`, ""},
		{"no JSON", `{"body":{`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parts, err := partsOf(template(tc.input).Segments)
			if err != nil {
				t.Fatal(err)
			}
			parts, err = bodyOf(parts)
			if err != nil || tc.want == "" {
				if !errors.Is(err, errInput) || tc.want != "" {
					t.Errorf("bodyOf(%s) = %v, want %q", tc.input, err, tc.want)
				}
				return
			}
			if got := string((&opening{parts: parts}).request(map[string][]byte{"b": []byte("2")})); got != tc.want {
				t.Errorf("the request is %s, want %s", got, tc.want)
			}
		})
	}
}

// accounts has a user whose fields two subgraphs resolve.
const accounts = `
type Query @join__type(graph: A) @join__type(graph: B) { me(x: Int = 5, y: [Int]): User @join__field(graph: A) users(x: Int = 5): [User!] @join__field(graph: A) }
type Mutation @join__type(graph: A) { set(x: Int): User }
type Subscription @join__type(graph: A) { me(x: Int = 5, y: [Int]): User }
type User @join__type(graph: A, key: "id") @join__type(graph: B, key: "id") { id: ID! name: String @join__field(graph: A) mail(x: Int = 5, y: [Int]): String @join__field(graph: B) }`

// TestVariablesOfRequests gives each subgraph the variables that have a value,
// null too, and does not say null for those that have none, for which a field
// of the subgraph may have a default.
func TestVariablesOfRequests(t *testing.T) {
	s := mustRead(t, compose(accounts, "a", "b"))
	var mu sync.Mutex
	var bodies []string
	seen := func(body []byte) {
		mu.Lock()
		defer mu.Unlock()
		bodies = append(bodies, string(body))
	}
	w := newWorld(t, s)
	p := New(mustGraph(t, s), func(*supergraph.Subgraph) Leg {
		return Leg{
			Transport: answers(func(r *http.Request) (*http.Response, error) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					return nil, err
				}
				seen(body)
				r.Body = io.NopCloser(bytes.NewReader(body))
				return w.RoundTrip(r)
			}),
			Subscribe: func(_ context.Context, request []byte, next func([]byte) error) error {
				seen(request)
				return next(w.answer(0, request))
			},
		}
	}, nil)
	for _, tc := range []struct{ values, want string }{
		{`{}`, `{}`},
		{`{"p":null}`, `{"p":null}`},
		{`{"q":[1,null]}`, `{"q":[1,null]}`},
		{`{"p":7,"q":null}`, `{"p":7,"q":null}`},
	} {
		for document, requests := range map[string]int{
			`query ($p: Int, $q: [Int]) { me(x: $p, y: $q) { mail(x: $p, y: $q) } }`:        2,
			`query ($p: Int, $q: [Int]) { users { mail(x: $p, y: $q) name } }`:              2,
			`subscription ($p: Int, $q: [Int]) { me(x: $p, y: $q) { mail(x: $p, y: $q) } }`: 2,
		} {
			t.Run(document+tc.values, func(t *testing.T) {
				bodies = nil
				c, err := p.Plan(t.Context(), mustOperation(t, document), []byte(tc.values), wide(), memory())
				if err != nil {
					t.Fatal(explained(err))
				}
				if err := serve(t.Context(), newResolver(t), c, room(), (&client{}).takes); err != nil {
					t.Fatal(err)
				}
				if len(bodies) != requests {
					t.Errorf("there are %d requests, want %d", len(bodies), requests)
				}
				for _, body := range bodies {
					var request struct{ Variables map[string]json.RawMessage }
					if err := json.Unmarshal([]byte(body), &request); err != nil {
						t.Fatalf("%s: %v", body, err)
					}
					delete(request.Variables, "representations")
					if got, err := json.Marshal(request.Variables); err != nil || strings.Contains(body, "$p") && string(got) != tc.want {
						t.Errorf("a request is %s, %v, want the variables %s", body, err, tc.want)
					}
				}
			})
		}
	}
	for _, f := range w.faults {
		t.Error(f)
	}
}

// TestVariablesTakeNoTree runs an operation with a long list, whose memory is
// some times that of its text, as that of any other value. Read into a tree,
// it is more than forty times as much.
func TestVariablesTakeNoTree(t *testing.T) {
	p := mustPlanner(t, mustRead(t, compose(accounts, "a", "b")), answers(func(r *http.Request) (*http.Response, error) {
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			return nil, err
		}
		return respond(r, []byte(`{"data":{"me":{"id":"1"}}}`)), nil
	}), nil)
	values := `{"q":[1` + strings.Repeat(",1", 1<<20) + `]}`
	c, err := p.Plan(t.Context(), mustOperation(t, `query ($q: [Int]) { me(y: $q) { id } }`), []byte(values), wide(), memory())
	if err != nil {
		t.Fatal(explained(err))
	}
	r := newResolver(t)
	before := allocated()
	if _, err := resolved(t, r, c); err != nil {
		t.Fatal(err)
	}
	if took := allocated() - before; took > 12*int64(len(values)) {
		t.Errorf("an operation with %d bytes of variables takes %d", len(values), took)
	}
}

// allocated returns how many bytes the process has allocated.
func allocated() int64 {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return int64(m.TotalAlloc) //nolint:gosec // A test is far from allocating as much as an int64 can be.
}
