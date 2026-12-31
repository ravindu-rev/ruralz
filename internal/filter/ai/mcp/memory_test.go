// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/filtertest"
	"github.com/ravindu-rev/ruralz/internal/graphql/restparam"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
)

// large is how many bytes the texts of the cases have, more or less.
const large = 200 << 10

// members returns a member of a JSON object for every 8 bytes of a large text, name0 to
// the last, each with value.
func members(name, value string) string {
	var b strings.Builder
	for i := range large / 8 {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(`"` + name + strconv.Itoa(i) + `":` + value)
	}
	return b.String()
}

// memoryCases returns requests that make the Filter hold as much as it can of a
// kind, with what the tool's Route answers.
func memoryCases() []struct{ name, params, method, answer string } {
	escaped := strings.Repeat(`\u0061`, large/6)
	callOf := func(tool, args string) string { return `{"name":"` + tool + `","arguments":{` + args + `}}` }
	return []struct{ name, params, method, answer string }{
		{"many query parameters", callOf("get_order", `"orderId":"1",`+members("", "1")), methodCall, "ok"},
		{"many arguments that are no parameter", callOf("get_order", `"orderId":"1",`+members("", "null")), methodCall, "ok"},
		{"a long list of one parameter", callOf("get_order", `"orderId":"1","a":[`+strings.TrimSuffix(strings.Repeat(`"",`, large/8), ",")+`]`), methodCall, "ok"},
		{"a long value of a parameter", callOf("get_order", `"orderId":"1","a":"`+strings.Repeat("/", large)+`"`), methodCall, "ok"},
		{"a long name of a parameter", callOf("get_order", `"orderId":"1","`+escaped+`":1`), methodCall, "ok"},
		{"a long number in the path", callOf("get_order", `"orderId":1`+strings.Repeat("0", large)), methodCall, "ok"},
		{"a long segment of the path", callOf("ship_order", `"orderId":"`+strings.Repeat("%", large/2)+`","carrier":"`+strings.Repeat("&", large/2)+`"`), methodCall, "ok"},
		{"a segment that is none", callOf("ship_order", `"orderId":"`+strings.Repeat("%", large/2)+`","carrier":"`+strings.Repeat(`\u0001`, large/12)+`"`), methodCall, "ok"},
		{"a body beside a path", callOf("ship_order", `"orderId":"1","carrier":"c",`+members("", "1")), methodCall, "ok"},
		{"a long name in a body", callOf("ship_order", `"orderId":"1","carrier":"c","`+escaped+`":1`), methodCall, "ok"},
		{"a body as it is", callOf("create_order", members("", "1")), methodCall, "ok"},
		{"an answer that is all escapes", callOf("create_order", ""), methodCall, strings.Repeat("\x01", large/2)},
		{"a long name of a tool", callOf(escaped, ""), methodCall, ""},
		{"a long method", `{}`, escaped, ""},
		{"a long cursor", `{"cursor":"` + escaped + `"}`, methodList, ""},
		{"a long version", `{"protocolVersion":"` + escaped + `"}`, methodInitialize, ""},
		{"many members", `{` + members("x", "1") + `}`, methodPing, ""},
		{"a result with a schema", callOf("checked", ""), methodCall, `{` + members("", "1") + `}`},
		{"a result of small objects", callOf("checked", ""), methodCall, `{"a":[` + strings.TrimSuffix(strings.Repeat(`{"a":1},`, large/8), ",") + `]}`},
		{"many parameters of an object", callOf("read", `"id":"1","a":{`+members("", "1")+`}`), methodCall, "ok"},
		{"many objects of parameters", callOf("read", `"id":"1",`+members("", `{"a":1}`)), methodCall, "ok"},
		{"many objects of nothing", callOf("read", `"id":"1",`+members("", `{}`)), methodCall, "ok"},
		{"objects inside one another", callOf("read", `"id":"1",`+nested(50, strings.Repeat("n", large/50), members("", "1"))), methodCall, "ok"},
		{"one argument as the body", callOf("store", `"id":"1","item":{`+members("", "1")+`}`), methodCall, "ok"},
		{"parameters beside the body", callOf("store", `"id":"1","item":{},`+members("", "1")), methodCall, "ok"},
		{"a body of the other arguments", callOf("send", `"id":"1",`+members("", "1")), methodCall, "ok"},
		{"many parameters that an operation reads", callOf("run", `"id":"1",`+members("", "1")), methodCall, "ok"},
		{"a body beside the parameters of an operation", callOf("run", `"id":"1","0":"a",`+members("x", "1")), methodCall, "ok"},
	}
}

// nested returns the text of objects inside one another, n of them, each the only member of
// the one around it, under name, and inside the members of the last one.
func nested(n int, name, inside string) string {
	return strings.Repeat(`"`+name+`":{`, n) + inside + strings.Repeat("}", n)
}

// measured is orders with a tool that has an output schema, with three whose Route makes
// gRPC calls of its requests, and with one whose Route has a fixed GraphQL operation that
// reads a query parameter for every member of members("", "").
func measured(t testing.TB) *Filter {
	t.Helper()
	r := newShopRoute(t, `
		rpc Read(In) returns (Out) { option (google.api.http) = {get: "/v1/things/{id}"}; }
		rpc Store(In) returns (Out) { option (google.api.http) = {put: "/v1/things/{id}" body: "item"}; }
		rpc Send(In) returns (Out) { option (google.api.http) = {post: "/v1/things/{id}" body: "*"}; }`,
		`{"hosts":["a.example"],"path":{"template":"/v1/things/{id}"}}`)
	env := envOf(t, strings.Replace(orders, `"tools": [`, `"tools": [
		{"name":"read","route":"r","method":"GET","description":"d","inputSchema":{"type":"object"}},
		{"name":"store","route":"r","method":"PUT","description":"d","inputSchema":{"type":"object"}},
		{"name":"send","route":"r","method":"POST","description":"d","inputSchema":{"type":"object"}},
		{"name":"run","route":"g","method":"POST","description":"d","inputSchema":{"type":"object"}},
		{"name":"checked","route":"orders","method":"PATCH","description":"d","inputSchema":{"type":"object"},"outputSchema":{"type":"object"}},`, 1))
	env.Bundle = hub.NewBundle(append(env.Bundle.Resources(), r.route, route(t, "g", `{"hosts":["a.example"],"path":{"template":"/v1/graph/{id}"}}`)))
	env.Transcoding = r.transcoding
	env.Operation = func(route string) (*restparam.Request, error) {
		if route != "g" {
			return nil, nil
		}
		o := &restparam.Request{Mutation: true}
		for i := range large / 8 {
			o.Query = append(o.Query, restparam.Parameter{Name: strconv.Itoa(i)})
		}
		return o, nil
	}
	return build(t, env)
}

// TestHoldsWhatItReserves: at no time does a message make the Filter hold more of
// the heap than what it has reserved, but for some small values, and only the request
// of the tool and the answer stay reserved.
func TestHoldsWhatItReserves(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector changes what small allocations take")
	}
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	const noise = 8 << 10
	f := measured(t)
	for _, tc := range memoryCases() {
		t.Run(tc.name, func(t *testing.T) {
			x := reply(earlier(tc.method, tc.params), http.StatusOK, tc.answer)
			answer := x.InternalFn
			x.InternalFn = func(ctx context.Context, q *filter.InternalRequest) (*filter.InternalResponse, error) {
				x.Budget.Heap.Measure(x.Budget.Reserved)
				return answer(ctx, q)
			}
			x.Budget.Heap = allocs.Watch()
			r := f.Handle(t.Context(), phase.OnRequestBody, x)
			if r.Outcome != filter.Respond {
				t.Fatalf("Handle = %+v, want an answer", r)
			}
			x.Budget.Heap.Measure(x.Budget.Reserved)
			// What the tool's Route answered is the fake's.
			if over := x.Budget.Heap.Over - taken([]byte(tc.answer)); over > noise {
				t.Errorf("the heap was %d bytes above what was reserved, up to %d", over, x.Budget.Peak)
			}
			held := taken(r.Response.Body)
			for _, q := range x.Internals {
				held += taken([]byte(q.Path)) + taken([]byte(q.RawQuery))
				if q.Route == "ship-order" || q.Route == "g" || q.Route == "r" && q.Method == http.MethodPost {
					// Any other body is part of the request.
					held += taken(q.Body[:cap(q.Body)])
				}
			}
			if got := x.Budget.Reserved; got > held+held/8+noise {
				t.Errorf("%d bytes stay reserved for some %d", got, held)
			}
		})
	}
}

// TestSmallBudgets: whatever the budget has room for, a message gets an answer or ends
// with filter.ErrBudget, and never reserves more than that.
func TestSmallBudgets(t *testing.T) {
	f := measured(t)
	for _, tc := range memoryCases() {
		t.Run(tc.name, func(t *testing.T) {
			free := reply(earlier(tc.method, tc.params), http.StatusOK, tc.answer)
			if r := f.Handle(t.Context(), phase.OnRequestBody, free); r.Outcome != filter.Respond {
				t.Fatalf("Handle = %+v, want an answer", r)
			}
			refused := 0
			for i := range int64(20) {
				x := reply(earlier(tc.method, tc.params), http.StatusOK, tc.answer)
				x.Budget.Limit = free.Budget.Peak * (i + 1) / 20
				r := f.Handle(t.Context(), phase.OnRequestBody, x)
				if x.Budget.Peak > x.Budget.Limit {
					t.Errorf("%d bytes reserved of a budget of %d", x.Budget.Peak, x.Budget.Limit)
				}
				if r.Outcome == filter.Respond {
					continue
				}
				refused++
				if r.Outcome != filter.CannotDecide || r.Code != CodeUndecided || !errors.Is(r.Err, filter.ErrBudget) {
					t.Errorf("a budget of %d: %+v, want filter.ErrBudget", x.Budget.Limit, r)
				}
			}
			if refused == 0 {
				t.Errorf("no budget up to %d was too small", free.Budget.Peak)
			}
		})
	}
}

// TestTargetMemory: a target takes no more than what is reserved to build it, which
// is bounded by the longest target that a Node accepts, and keeps what it holds.
func TestTargetMemory(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector changes what small allocations take")
	}
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	const limit = 32 << 10
	list := make([]any, 100_000)
	names, read := map[string]any{"orderId": "1", "carrier": "c"}, map[string]any{"id": "1"}
	for i := range 20_000 {
		names[strconv.Itoa(i)] = json.Number("1")
		read[strconv.Itoa(i)] = json.Number("1")
	}
	deep := map[string]any{"a": names}
	for range 50 {
		deep = map[string]any{strings.Repeat("n", 100): deep}
	}
	f := measured(t)
	for _, tc := range []struct {
		name, tool string
		args       map[string]any
		// beside is what is reserved beside a bound that the limit gives.
		beside int64
	}{
		{"nothing", "create_order", map[string]any{"a": strings.Repeat("a", 1<<20)}, 0},
		{"a short one", "get_order", map[string]any{"orderId": "o-1", "expand": "items", "limit": json.Number("10")}, 0},
		{"a path", "ship_order", map[string]any{"orderId": strings.Repeat("a", 1000), "carrier": strings.Repeat("%", 1000)}, 0},
		{"a path past the limit", "ship_order", map[string]any{"orderId": strings.Repeat("%", 1<<20), "carrier": "c"}, 0},
		{"a path and a query", "get_order", map[string]any{"orderId": strings.Repeat("%", 10<<10), "a": strings.Repeat("%", 1<<20)}, 0},
		{"nulls", "get_order", map[string]any{"orderId": "1", "a": list}, 0},
		{"many names", "get_order", names, int64(len(names)+1) * nameBytes},
		{"no place for one", "get_order", map[string]any{"orderId": "1", "a": strings.Repeat("a", 10<<10), "b": map[string]any{}}, 0},
		{"a dot segment", "get_order", map[string]any{"orderId": ".."}, 0},
		{"an object", "read", map[string]any{"id": "1", "a": map[string]any{"b": strings.Repeat("%", 1000), "c": true}}, 0},
		{"many names in many objects", "read", map[string]any{"id": "1", "a": deep}, int64(len(names)+60) * nameBytes},
		{"a name past the limit", "read", map[string]any{"id": "1", strings.Repeat("%", 1<<20): map[string]any{"b": "c", "d": "e"}}, 0},
		{"no place for one in an object", "read", map[string]any{"id": "1", "a": map[string]any{"b": []any{map[string]any{}}}}, 0},
		{"parameters beside a body", "store", map[string]any{"id": "1", "item": names, "a": "b"}, 0},
		{"parameters of an operation", "run", map[string]any{"id": "1", "0": "a", "1": strings.Repeat("%", 1000), "a": names}, 0},
		{"many parameters of an operation", "run", read, int64(len(read)) * nameBytes},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var (
				to      target
				refusal string
				err     error
			)
			l := &allocs.Ledger{}
			took := allocs.Least(3, func() {
				*l = allocs.Ledger{}
				to, refusal, err = f.tools[tc.tool].target(l, tc.args, limit)
			})
			if err != nil {
				t.Fatal(err)
			}
			// Each segment is a string of its own for a moment, one at a time.
			reserved := l.Peak + 256
			for seg := range strings.SplitSeq(to.path, "/") {
				reserved += taken([]byte("/" + seg))
			}
			if int64(took) > reserved { //nolint:gosec // G115: some kilobytes.
				t.Errorf("a target of %d bytes takes %d, %d are reserved", len(to.path)+len(to.query), took, l.Peak)
			}
			if most := jsonval.AllocSize(3*(3*(limit+1)+100), false) + jsonval.AllocSize(tc.beside, true); l.Peak > most {
				t.Errorf("%d bytes reserved, want at most %d", l.Peak, most)
			}
			kept := int64(0)
			if tc.tool != "create_order" && refusal == "" {
				kept = taken([]byte(to.path)) + taken([]byte(to.query))
			}
			if l.Reserved != kept {
				t.Errorf("%d bytes stay reserved, want %d for %d of the path and %d of the query", l.Reserved, kept, len(to.path), len(to.query))
			}
			// With any less, nothing is built and nothing stays reserved.
			if l.Peak == 0 {
				return
			}
			short := &allocs.Ledger{Limit: l.Peak - 1, Refusal: filter.ErrBudget}
			if to, refusal, err := f.tools[tc.tool].target(short, tc.args, limit); to != (target{}) || refusal != "" || !errors.Is(err, filter.ErrBudget) || short.Reserved != 0 {
				t.Errorf("target with one byte less = %+v, %q, %v with %d bytes reserved", to, refusal, err, short.Reserved)
			}
		})
	}
}

// TestLongTextIsNotCopied: what a message says in strings that the server only compares
// costs nothing in proportion to their length.
func TestLongTextIsNotCopied(t *testing.T) {
	long := strings.Repeat(`\u0061`, 100<<10)
	body := []byte(`{"jsonrpc":"2.0","id":1,"method":"` + long + `","params":{"name":"` + long + `","cursor":"` + long +
		`","protocolVersion":"` + long + `","` + long + `":1}}`)
	r := new(reader)
	var m message
	took := allocs.Least(3, func() { m, _, _ = r.read(body, &allocs.Ledger{}) })
	if took > 4<<10 {
		t.Errorf("a message of %d bytes takes %d", len(body), took)
	}
	for _, v := range []value{m.method, m.params.name, m.params.cursor, m.params.version} {
		if v.is(methodPing) || !v.begins("aaa") || v.begins("aab") || !v.is(strings.Repeat("a", 100<<10)) {
			t.Errorf("the string of %d bytes reads as another one", len(v.raw))
		}
	}
	x := &filtertest.Exchange{}
	f := server(t, orders)
	took = allocs.Least(3, func() {
		_, _ = f.callOf(x, &message{id: m.id, method: value{kind: jsonval.KindString, raw: []byte(`"` + methodCall + `"`)}, params: m.params})
	})
	if took > 4<<10 {
		t.Errorf("the search for a tool with a name of %d bytes takes %d", len(m.params.name.raw), took)
	}
}
