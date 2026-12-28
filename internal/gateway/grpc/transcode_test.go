// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package grpc_test

import (
	"context"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/grpc/transcode"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockgrpc"
)

const mediaJSON = "application/json"

// TestTranscodedRequests: a request to a Route with HTTP criteria is the call that the
// google.api.http rules of its Upstream say, and the reply is the response of an HTTP
// API, over every version of HTTP
// (docs/architecture/07-multi-protocol.md "HTTP/JSON transcoding and reflection").
func TestTranscodedRequests(t *testing.T) {
	var got notes
	reply := map[string]string{
		storeGet: item("pen", 9007199254740993), storeAdd: item("ink", 0), storeSet: "", storeDrop: "",
		storePack: parts(item("cap", 1), ""), storeRead: httpBody("text/plain", "a pen"), storeWrite: item("up", 1), storeTry: item("try", 1),
	}
	s := serve(t, mockgrpc.Unary(func(c *mockgrpc.Call, m []byte) ([]byte, error) {
		got.add(c.Procedure, string(m))
		return []byte(reply[c.Procedure]), nil
	}))
	n := newNode(t, rest(t, "", s.Addr()))
	const pen = `{"name":"pen","count":"9007199254740993"}`
	for _, tc := range []struct {
		name, method, target, media, body string
		procedure, message                string
		want, wantMedia                   string
	}{
		{"path", http.MethodGet, "/v1/items/red%20pen", "", "", storeGet, item("red pen", 0), pen, mediaJSON},
		{"path and query", http.MethodGet, "/v1/items/pen?count=7&tags=a&tags=b+c", "", "", storeGet, item("pen", 7) + "\x22\x01a\x22\x03b c", pen, mediaJSON},
		{"an additional rule", http.MethodGet, "/v1/stock/pen/7", "", "", storeGet, item("pen", 7), pen, mediaJSON},
		{"a dot segment", http.MethodGet, "/v1/none/../items/pen", "", "", storeGet, item("pen", 0), pen, mediaJSON},
		{"the whole body", http.MethodPost, "/v1/items", mediaJSON, `{"name":"pen","count":7}`, storeAdd, item("pen", 7), `{"name":"ink"}`, mediaJSON},
		{"the whole body and the path", http.MethodPut, "/v1/items/pen", "application/json; charset=utf-8", `{"count":"7"}`, storeSet, item("", 7) + item("pen", 0), `{}`, mediaJSON},
		{"no body", http.MethodPost, "/v1/items", "", "", storeAdd, "", `{"name":"ink"}`, mediaJSON},
		{"a method without a body", http.MethodDelete, "/v1/items/pen", "", "", storeDrop, item("pen", 0), `{}`, mediaJSON},
		{"an empty object where no body is", http.MethodDelete, "/v1/items/pen", mediaJSON, "{}", storeDrop, item("pen", 0), `{}`, mediaJSON},
		{"a field as body", http.MethodPatch, "/v1/items/pen/parts", mediaJSON, `[{"name":"cap"},{}]`, storePack, parts(item("cap", 0), "") + item("pen", 0), `[{"name":"cap","count":"1"},{}]`, mediaJSON},
		{"a file", http.MethodGet, "/v1/files/a/b%20c", "", "", storeRead, item("a/b c", 0), "a pen", "text/plain"},
		{"a file as body", http.MethodPost, "/v1/files/a", "image/png", "\x89PNG", storeWrite, file(httpBody("image/png", "\x89PNG")) + item("a", 0), `{"name":"up","count":"1"}`, mediaJSON},
		{"any method", "PURGE", "/v1/try/pen", "", "", storeTry, item("pen", 0), `{"name":"try","count":"1"}`, mediaJSON},
	} {
		for _, w := range n.wires() {
			t.Run(tc.name+" over "+w.name, func(t *testing.T) {
				a := w.content(t, tc.method, tc.target, tc.media, tc.body)
				if a.status != http.StatusOK || a.body != tc.want || a.header.Get("Content-Type") != tc.wantMedia {
					t.Errorf("the answer is %+v, want 200 with %s %q", a, tc.wantMedia, tc.want)
				}
				if g := got.take(); !slices.Equal(g, []string{tc.procedure, tc.message}) {
					t.Errorf("the Upstream got %q, want %s with %q", g, tc.procedure, tc.message)
				}
			})
		}
	}
}

// TestUntranscodable: a request that is no call gets a problem document that says what
// is wrong with it, once the auth Policies let it pass, and no Upstream gets anything
// (docs/architecture/07-multi-protocol.md "Transcoded requests").
func TestUntranscodable(t *testing.T) {
	s := serve(t, mockgrpc.Echo)
	b := rest(t, attached("rule"), s.Addr()).with(policyDoc("rule", "authz.cel", `{rule: '!("deny" in request.headers)'}`, ""))
	b.gateway = "  limits: {maxRequestBodyBytes: 1Ki}\n"
	n := newNode(t, b)
	w := n.plain(1)
	for _, tc := range []struct {
		name, method, target, media, body string
		status                            int
		code, detail                      string
	}{
		{name: "no rule for the path", method: http.MethodGet, target: "/v1/orders/7", status: 404, code: "RZ-RT-001", detail: `no method of the API has the path of the request`},
		{name: "no rule for the HTTP method", method: http.MethodPost, target: "/v1/items/pen", status: 404, code: "RZ-RT-001", detail: `no method of the API has the path of the request for its HTTP method`},
		{name: "a method that streams", method: http.MethodGet, target: "/v1/items/pen/events", status: 404, code: "RZ-RT-001", detail: `the method streams, and only a unary call has an HTTP form`},
		{name: "a parameter that is no field", method: http.MethodGet, target: "/v1/items/pen?color=red", status: 400, code: "RZ-RT-029", detail: `the message has no field of the name in query parameter 1`},
		{name: "a parameter with another type", method: http.MethodGet, target: "/v1/items/pen?count=many", status: 400, code: "RZ-RT-029", detail: `field "count" is no integer in query parameter 1`},
		{name: "a path variable with another type", method: http.MethodGet, target: "/v1/stock/pen/many", status: 400, code: "RZ-RT-029", detail: `field "count" is no integer`},
		{name: "a body where none is", method: http.MethodDelete, target: "/v1/items/pen", media: mediaJSON, body: `{"count":1}`, status: 400, code: "RZ-RT-029", detail: `the request has a body, and the rule of the method takes none`},
		{name: "a member that is no field", method: http.MethodPost, target: "/v1/items", media: mediaJSON, body: `{"color":"red"}`, status: 400, code: "RZ-RT-029", detail: `the message has a member that is no field of message "shop.v1.Item" at byte 1`},
		{name: "a member with another type", method: http.MethodPost, target: "/v1/items", media: mediaJSON, body: `{"parts":[{"count":"many"}]}`, status: 400, code: "RZ-RT-029", detail: `field "parts[0].count" is no integer at byte 19`},
		{name: "a field that is set twice", method: http.MethodPut, target: "/v1/items/pen", media: mediaJSON, body: `{"name":"ink"}`, status: 400, code: "RZ-RT-029", detail: `field "name" has another value in the path at byte 8`},
		{name: "a parameter beside the whole body", method: http.MethodPost, target: "/v1/items?count=1", media: mediaJSON, body: `{}`, status: 400, code: "RZ-RT-029", detail: `the message has every field that the path does not bind in the body, and none in query parameter 1`},
		{name: "no JSON", method: http.MethodPost, target: "/v1/items", media: mediaJSON, body: `{"name":`, status: 400, code: "RZ-RT-028", detail: `the JSON text is not strict JSON: unexpected end of input at byte 8`},
		{name: "a member twice", method: http.MethodPost, target: "/v1/items", media: mediaJSON, body: `{"name":"a","name":"b"}`, status: 400, code: "RZ-RT-028", detail: `the JSON text is not strict JSON: duplicate object member name at byte 12`},
		{name: "another content type", method: http.MethodPost, target: "/v1/items", media: "text/plain", body: `{"name":"pen"}`, status: 400, code: "RZ-RT-029", detail: `the request has a body without one Content-Type of a JSON media type`},
		{name: "a content type that is no media type", method: http.MethodPost, target: "/v1/items", media: "application/json, text/plain", body: `{"name":"pen"}`, status: 400, code: "RZ-RT-028", detail: `the JSON text has a Content-Type that names JSON and is not one media type`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := w.content(t, tc.method, tc.target, tc.media, tc.body)
			d := a.problem(t)
			if a.status != tc.status || d.Code != tc.code || d.Detail != tc.detail {
				t.Errorf("the answer is %d %s %q, want %d %s %q", a.status, d.Code, d.Detail, tc.status, tc.code, tc.detail)
			}
		})
	}
	if s.Calls() > 0 {
		t.Errorf("the Upstream got %d calls, want none", s.Calls())
	}
}

// TestUntranscodableAfterAuth: the auth Policies decide before the Node says what is
// wrong with a request, so a client that they refuse learns nothing of the API.
func TestUntranscodableAfterAuth(t *testing.T) {
	s := serve(t, mockgrpc.Echo)
	n := newNode(t, rest(t, attached("rule"), s.Addr()).with(policyDoc("rule", "authz.cel", `{rule: '!("deny" in request.headers)'}`, "")))
	for _, target := range []string{"/v1/orders/7", "/v1/items/pen?color=red", "/v1/items/pen"} {
		if a := n.plain(1).get(t, target, http.Header{"Deny": {"me"}}); a.status != http.StatusForbidden || a.problem(t).Code != "RZ-AUTH-010" {
			t.Errorf("the answer for %s is %+v, want 403 RZ-AUTH-010", target, a)
		}
	}
}

// TestTranscodedStatuses: a call that fails at the Upstream has the HTTP status of its
// gRPC status, for every status there is, and its google.rpc.Status in JSON as the
// body, with the metadata of the call around it, whether or not a message came first
// (docs/architecture/07-multi-protocol.md "Transcoded responses and statuses").
func TestTranscodedStatuses(t *testing.T) {
	const message = "no more \u00fcnicorns: 100%"
	s := serve(t, func(c *mockgrpc.Call) error {
		m, err := c.Recv()
		if err != nil {
			return err
		}
		if err := c.SetHeader(map[string][]string{"shop": {"north"}}); err != nil {
			return err
		}
		c.SetTrailer(map[string][]string{"spent": {"3"}})
		var code uint32
		var after bool
		if _, err := fmt.Sscanf(c.Metadata["want"][0], "%d %t", &code, &after); err != nil {
			return err
		}
		if after {
			if err := c.Send(m); err != nil {
				return err
			}
		}
		return mockgrpc.Status(code, message, durationpb.New(1500*time.Millisecond))
	})
	b := rest(t, "", s.Addr())
	b.docs[0] = upstreamDoc("shop", described(storeOf(t, storeProto))+"  retries: {attempts: 0}\n", s.Addr())
	n := newNode(t, b)
	statuses := map[transcode.Code]int{
		transcode.Canceled: 499, transcode.Unknown: 500, transcode.InvalidArgument: 400, transcode.DeadlineExceeded: 504, transcode.NotFound: 404,
		transcode.AlreadyExists: 409, transcode.PermissionDenied: 403, transcode.ResourceExhausted: 429, transcode.FailedPrecondition: 400,
		transcode.Aborted: 409, transcode.OutOfRange: 400, transcode.Unimplemented: 501, transcode.Internal: 500, transcode.Unavailable: 503,
		transcode.DataLoss: 500, transcode.Unauthenticated: 401,
	}
	for _, w := range []wire{n.plain(1), n.plain(2), n.secure(3)} {
		for code := transcode.Canceled; code <= transcode.Unauthenticated; code++ {
			for _, after := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s %v after a message %t", w.name, code, after), func(t *testing.T) {
					a := w.get(t, "/v1/items/pen", http.Header{"Want": {fmt.Sprintf("%d %t", code, after)}})
					want := fmt.Sprintf(`{"code":%d,"message":%q,"details":[{"@type":"type.googleapis.com/google.protobuf.Duration","value":"1.500s"}]}`, code, message)
					if a.status != statuses[code] || a.body != want || a.header.Get("Content-Type") != mediaJSON {
						t.Errorf("the answer is %+v, want %d with %s", a, statuses[code], want)
					}
					if a.header.Get("Shop") != "north" {
						t.Errorf("the header section %v lacks the metadata of the Upstream", a.header)
					}
					if r := n.lastRecord(); r.Status != statuses[code] || r.Code != "" {
						t.Errorf("the access record has the status %d and the code %q", r.Status, r.Code)
					}
				})
			}
		}
	}
}

// TestTranscodedMetadata: the header fields of a request are the metadata of the call,
// but for those that say something of the request alone, and the metadata of the answer
// are the fields of the response. What the Upstream sends behind its message is the
// trailer section (docs/architecture/07-multi-protocol.md "Metadata and status").
func TestTranscodedMetadata(t *testing.T) {
	got := make(chan map[string][]string, 1)
	s := serve(t, func(c *mockgrpc.Call) error {
		got <- c.Metadata
		if _, err := c.Recv(); err != nil {
			return err
		}
		if err := c.SetHeader(map[string][]string{"shop": {"north", "south"}, "seal-bin": {"\x00\xff"}, "etag": {`"v1"`}, "content-language": {"en"}}); err != nil {
			return err
		}
		c.SetTrailer(map[string][]string{"spent": {"3"}, "sum-bin": {"\x01"}})
		if c.Metadata["fail"] != nil {
			return mockgrpc.Status(uint32(transcode.NotFound), "no such item")
		}
		return c.Send([]byte(item("pen", 0)))
	})
	n := newNode(t, rest(t, "", s.Addr()))
	sent := http.Header{
		"X-Tenant": {"acme", "ruralz"}, "Ticket-Bin": {"AP8"}, "Authorization": {"Bearer t"}, "Cookie": {"a=b"}, "Accept": {"application/json"},
		"Accept-Language": {"en"}, "If-None-Match": {`"v0"`}, "User-Agent": {"shop-app/2"}, "Accept-Encoding": {"gzip"}, "Te": {"trailers"},
		"Grpc-Timeout": {"1n"}, "Content-Type": {mediaJSON}, "Connection": {"X-Hop"}, "X-Hop": {"1"},
	}
	for _, w := range n.wires() {
		for _, fails := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s fails %t", w.name, fails), func(t *testing.T) {
				fields := sent.Clone()
				if w.major > 1 {
					delete(fields, "Connection")
					delete(fields, "X-Hop")
				}
				if fails {
					fields.Set("Fail", "1")
				}
				a := w.send(t, http.MethodPost, "/v1/items", strings.NewReader(`{"name":"pen"}`), fields)
				md := <-got
				for name, want := range map[string][]string{
					"x-tenant": {"acme", "ruralz"}, "ticket-bin": {"\x00\xff"}, "authorization": {"Bearer t"}, "cookie": {"a=b"}, "accept": {"application/json"},
					"accept-language": {"en"}, "if-none-match": {`"v0"`}, "accept-encoding": nil, "x-hop": nil, "content-length": nil,
					"content-type": {"application/grpc+proto"},
				} {
					if !slices.Equal(md[name], want) {
						t.Errorf("the Upstream got %s: %q, want %q", name, md[name], want)
					}
				}
				if agent := strings.Join(md["user-agent"], ""); !strings.Contains(agent, "grpc-go/") || strings.Contains(agent, "shop-app") {
					t.Errorf("the Upstream got the user agent %q, want that of the Node", agent)
				}
				status := http.StatusOK
				if fails {
					status = http.StatusNotFound
				}
				if a.status != status {
					t.Fatalf("the answer is %+v, want %d", a, status)
				}
				for name, want := range map[string][]string{
					"Shop": {"north", "south"}, "Seal-Bin": {"AP8"}, "Etag": {`"v1"`}, "Content-Language": {"en"}, "Grpc-Status": nil, "Grpc-Message": nil,
					"Content-Type": {mediaJSON},
				} {
					if !slices.Equal(a.header[name], want) {
						t.Errorf("the client got %s: %q, want %q", name, a.header[name], want)
					}
				}
				if want := (http.Header{"Spent": {"3"}, "Sum-Bin": {"AQ"}}); !maps.EqualFunc(a.trailer, want, slices.Equal) {
					t.Errorf("the trailer section is %v, want %v", a.trailer, want)
				}
			})
		}
		t.Run(w.name+" with a trailer section", func(t *testing.T) {
			// A call has no place for what comes behind the content of a request.
			r, err := http.NewRequestWithContext(t.Context(), http.MethodPost, w.base+"/v1/items", io.MultiReader(strings.NewReader(`{"name":"pen"}`)))
			if err != nil {
				t.Fatal(err)
			}
			r.Header.Set("Content-Type", mediaJSON)
			r.Trailer = http.Header{"X-Sum": {"1"}}
			res, err := w.http.Do(r)
			if err != nil {
				t.Fatal(err)
			}
			_ = res.Body.Close()
			if md := <-got; res.StatusCode != http.StatusOK || md["x-sum"] != nil || md["trailer"] != nil {
				t.Errorf("the answer is %d, and the Upstream got %v, want 200 and nothing of the trailer section", res.StatusCode, md)
			}
		})
	}
}

// TestTranscodedMethodsOfHTTP: a HEAD is the call of the GET on its path and has the
// header section of its response without the body. An OPTIONS that is a preflight is
// answered by the cors Policy, and any other has the rule of a method or none
// (docs/architecture/07-multi-protocol.md "HTTP rules").
func TestTranscodedMethodsOfHTTP(t *testing.T) {
	var got notes
	s := serve(t, mockgrpc.Unary(func(c *mockgrpc.Call, m []byte) ([]byte, error) {
		got.add(c.Procedure)
		if string(m) == item("none", 0) {
			return nil, mockgrpc.Status(uint32(transcode.NotFound), "no such item")
		}
		return m, nil
	}))
	n := newNode(t, rest(t, attached("cors"), s.Addr()).with(policyDoc("cors", "cors", `{allowOrigins: ["https://shop.example"], allowMethods: [GET, PUT]}`, "")))
	preflight := http.Header{"Origin": {"https://shop.example"}, "Access-Control-Request-Method": {"PUT"}}
	for _, tc := range []struct {
		name, method, target string
		fields               http.Header
		status               int
		length               string
		calls                []string
	}{
		{name: "HEAD", method: http.MethodHead, target: "/v1/items/pen", status: 200, length: "14", calls: []string{storeGet}},
		{name: "HEAD of a status", method: http.MethodHead, target: "/v1/items/none", status: 404, length: "35", calls: []string{storeGet}},
		{name: "HEAD of any method", method: http.MethodHead, target: "/v1/try/pen", status: 200, length: "14", calls: []string{storeTry}},
		{name: "HEAD without a rule", method: http.MethodHead, target: "/v1/items", status: 404},
		{name: "a preflight", method: http.MethodOptions, target: "/v1/items/pen", fields: preflight, status: 204},
		{name: "OPTIONS without a rule", method: http.MethodOptions, target: "/v1/items/pen", status: 404},
		{name: "OPTIONS of any method", method: http.MethodOptions, target: "/v1/try/pen", status: 200, length: "14", calls: []string{storeTry}},
	} {
		for _, w := range n.wires() {
			t.Run(tc.name+" over "+w.name, func(t *testing.T) {
				fields := tc.fields.Clone()
				if fields == nil {
					fields = http.Header{}
				}
				a := w.send(t, tc.method, tc.target, nil, fields)
				if a.status != tc.status || tc.length != "" && a.header.Get("Content-Length") != tc.length {
					t.Errorf("the answer is %+v, want %d and a length of %q", a, tc.status, tc.length)
				}
				if tc.method == http.MethodHead && a.body != "" {
					t.Errorf("the answer to a HEAD has the body %q", a.body)
				}
				if tc.fields != nil && a.header.Get("Access-Control-Allow-Origin") != "https://shop.example" {
					t.Errorf("the answer to a preflight has the header section %v", a.header)
				}
				if g := got.take(); !slices.Equal(g, tc.calls) {
					t.Errorf("the Upstream got the calls %q, want %q", g, tc.calls)
				}
			})
		}
	}
}

// TestTranscodedRefusals: what the Node itself refuses or cannot do for a transcoded
// request is a problem document, as on every Route with HTTP criteria, and never a
// google.rpc.Status (docs/architecture/07-multi-protocol.md "Status mapping").
func TestTranscodedRefusals(t *testing.T) {
	const once = "  retries: {attempts: 0}\n"
	replies := func(m string) string {
		return serve(t, mockgrpc.Unary(func(*mockgrpc.Call, []byte) ([]byte, error) { return []byte(m), nil })).Addr()
	}
	echo, hung := serve(t, mockgrpc.Echo), serve(t, func(c *mockgrpc.Call) error {
		<-c.Context().Done()
		return c.Context().Err()
	})
	for _, tc := range []struct {
		name, route, upstream, address string
		docs                           []string
		// passes is how much time of the Node passes once the Upstream has the call.
		passes       time.Duration
		status       int
		code, detail string
	}{
		{name: "a Policy", route: attached("key"), docs: []string{policyDoc("key", "auth.api-key", "{header: x-api-key}", "")}, status: 401, code: "RZ-AUTH-001"},
		{
			name: "a Policy that cannot decide", route: attached("mark"), status: 503, code: "RZ-RT-011",
			docs: []string{policyDoc("mark", "headers", `{request: {set: [{name: x-a, valueExpression: 'request.headers["x-none"]'}]}}`, "  failureMode: closed\n")},
		},
		{name: "a Policy of the Upstream", upstream: attached("hook"), status: 429, code: "RZ-RL-001"},
		{name: "no connection", address: closedAddr(t), upstream: once, status: 502, code: "RZ-UP-001"},
		{name: "retries exhausted", address: closedAddr(t), upstream: "  retries: {attempts: 2}\n", status: 502, code: "RZ-UP-007"},
		{name: "a reset", address: raws(t, func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }), upstream: once, status: 502, code: "RZ-UP-004"},
		{name: "the deadline", address: hung.Addr(), route: "  timeout: 10s\n", passes: 10 * time.Second, status: 504, code: "RZ-UP-003"},
		{name: "a reply that is no message", address: replies("\x0a\x7f"), upstream: once, status: 502, code: "RZ-UP-004", detail: "the message ends inside a record at byte 0"},
		{
			name: "a reply without a JSON form", address: replies("\x0a\x01\xff"), upstream: once, status: 502, code: "RZ-UP-004",
			detail: `field "name" is a string that is no valid UTF-8 at byte 2`,
		},
		{name: "a reply over the limit", address: replies(item(strings.Repeat("p", 2<<10), 0)), upstream: once, status: 502, code: "RZ-UP-010"},
		{
			name: "a reply whose JSON is over the limit", address: replies(item(strings.Repeat("\x01", 200), 0)), upstream: once, status: 502, code: "RZ-UP-010",
			detail: `field "name" is over the limit when it is converted at byte 3`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			address := tc.address
			if address == "" {
				address = echo.Addr()
			}
			b := rest(t, tc.route, address).with(tc.docs...)
			b.docs[0] = upstreamDoc("shop", described(storeOf(t, storeProto))+tc.upstream, address)
			b.gateway = "  limits: {maxResponseBodyBytes: 1Ki}\n"
			n := newNode(t, b.hooked("hook", "", func(context.Context, phase.Phase, filter.Exchange) filter.Result {
				return filter.Reply(&filter.Response{Status: http.StatusTooManyRequests, Code: "RZ-RL-001"})
			}, phase.OnUpstreamRequest))
			for _, method := range []string{http.MethodGet, http.MethodHead} {
				done, calls := make(chan *answer, 1), hung.Calls()
				go func() { done <- n.plain(2).send(t, method, "/v1/items/pen", nil, http.Header{}) }()
				if tc.passes > 0 {
					n.eventually("the Upstream to have the call", func() bool { return hung.Calls() > calls })
					n.clk.Advance(tc.passes)
				}
				a := <-done
				if a.status != tc.status {
					t.Fatalf("the answer to a %s is %+v, want %d", method, a, tc.status)
				}
				if method == http.MethodGet {
					if d := a.problem(t); d.Code != tc.code || d.Detail != tc.detail {
						t.Errorf("the answer is %s %q, want %s %q", d.Code, d.Detail, tc.code, tc.detail)
					}
				}
				if r := n.lastRecord(); r.Status != tc.status || r.Code != tc.code {
					t.Errorf("the access record of a %s has the status %d and the code %s", method, r.Status, r.Code)
				}
			}
			if used := n.budget.Used(); used != 0 {
				t.Errorf("%d bytes are charged after the last request", used)
			}
		})
	}
}

// TestTranscodedLimits: a body may have limits.maxRequestBodyBytes and the message that
// it becomes as well, and a reply limits.maxResponseBodyBytes in both of its forms. One
// byte more ends the request, 413 RZ-RT-003 or 502 RZ-UP-010.
func TestTranscodedLimits(t *testing.T) {
	const limit = 2000
	var size atomic.Int64
	reply := make(chan string, 1)
	s := serve(t, mockgrpc.Unary(func(_ *mockgrpc.Call, m []byte) ([]byte, error) {
		size.Store(int64(len(m)))
		return []byte(<-reply), nil
	}))
	b := rest(t, "", s.Addr())
	b.gateway = fmt.Sprintf("  limits: {maxRequestBodyBytes: %d, maxResponseBodyBytes: %d}\n", limit, limit)
	n := newNode(t, b)
	// A name of c characters is a message of c+3 bytes, and its JSON one of c+11.
	name := func(c int) string { return strings.Repeat("n", c) }
	for _, tc := range []struct {
		name, method, target, media, body, reply string
		status                                   int
		code                                     string
		// length is that of the message that the Upstream gets, or of the body that the
		// client gets.
		length int
	}{
		{name: "a body at the limit", body: `{"name":"` + name(limit-11) + `"}`, status: 200, length: limit - 8},
		{name: "a body over the limit", body: `{"name":"` + name(limit-10) + `"}`, status: 413, code: "RZ-RT-003"},
		{name: "a message at the limit", method: http.MethodPost, target: "/v1/files/a", media: "a/b", body: name(limit - 3 - 5 - 3 - 3), status: 200, length: limit},
		{name: "a message over the limit", method: http.MethodPost, target: "/v1/files/a", media: "a/b", body: name(limit - 3 - 5 - 3 - 2), status: 413, code: "RZ-RT-003"},
		{name: "a reply at the limit", body: "{}", reply: item(name(limit-11), 0), status: 200, length: limit},
		{name: "a reply over the limit", body: "{}", reply: item(name(limit-10), 0), status: 502, code: "RZ-UP-010"},
		{name: "a file at the limit", method: http.MethodGet, target: "/v1/files/a", reply: httpBody("", name(limit-3)), status: 200, length: limit - 3},
		{name: "a file over the limit", method: http.MethodGet, target: "/v1/files/a", reply: httpBody("", name(limit-2)), status: 502, code: "RZ-UP-010"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			method, target, media := tc.method, tc.target, tc.media
			if target == "" {
				method, target, media = http.MethodPost, "/v1/items", mediaJSON
			}
			if tc.code != "RZ-RT-003" {
				reply <- tc.reply
			}
			size.Store(-1)
			a := n.plain(1).content(t, method, target, media, tc.body)
			if a.status != tc.status {
				t.Fatalf("the answer is %d %.100q, want %d", a.status, a.body, tc.status)
			}
			if tc.code != "" {
				if d := a.problem(t); d.Code != tc.code {
					t.Errorf("the answer is %s, want %s", d.Code, tc.code)
				}
				return
			}
			got := int(size.Load())
			if tc.reply != "" {
				got = len(a.body)
			}
			if got != tc.length {
				t.Errorf("the message or the reply has %d bytes, want %d", got, tc.length)
			}
		})
	}
}

// TestTranscodedMemory: a message and a response that the Node makes are charged to
// limits.maxBufferedBytes before they are built, beside what they are made of. Without
// room for one the request ends with 503 RZ-RT-004, and nothing stays charged.
func TestTranscodedMemory(t *testing.T) {
	name := strings.Repeat("n", body.Increment+body.Increment/4)
	var n *node
	// room leaves the bodies and messages of the Node k increments, or all there are.
	room := func(k int64) {
		if k < 0 {
			n.budget.SetExternal(0)
			return
		}
		n.budget.SetExternal(n.budget.Total() - n.budget.StreamShare() - k*body.Increment)
	}
	var behind atomic.Int64
	s := serve(t, mockgrpc.Unary(func(c *mockgrpc.Call, _ []byte) ([]byte, error) {
		room(behind.Load())
		switch c.Procedure {
		case storeGet:
			return []byte(item(name, 0)), nil
		case storeDrop:
			return nil, mockgrpc.Status(uint32(transcode.NotFound), "no such item")
		default:
			return nil, nil
		}
	}))
	n = newNode(t, rest(t, "", s.Addr()))
	for _, tc := range []struct {
		name, method, target, body string
		// ahead and behind are what the budget has until the Upstream has the call, and
		// from then on, -1 for everything.
		ahead, behind int64
		status        int
	}{
		{"a request without room for its message", http.MethodPost, "/v1/items", `{"name":"` + name + `"}`, 4, -1, 503},
		{"a request with room for both", http.MethodPost, "/v1/items", `{"name":"` + name + `"}`, 5, -1, 200},
		{"a request without room for a short message", http.MethodGet, "/v1/items/pen", "", 0, -1, 503},
		{"a reply without room for its response", http.MethodGet, "/v1/items/pen", "", -1, 5, 503},
		{"a reply with room for both", http.MethodGet, "/v1/items/pen", "", -1, 6, 200},
		{"a status without room for its response", http.MethodDelete, "/v1/items/pen", "", -1, 2, 503},
		{"a status with room", http.MethodDelete, "/v1/items/pen", "", -1, 3, 404},
		{"a status with all the room there is", http.MethodDelete, "/v1/items/pen", "", -1, -1, 404},
	} {
		for _, w := range []wire{n.plain(1), n.plain(2), n.secure(3)} {
			t.Run(tc.name+" over "+w.name, func(t *testing.T) {
				media, calls, want := "", s.Calls(), 1
				if tc.body != "" {
					media = mediaJSON
				}
				if tc.ahead >= 0 && tc.status == http.StatusServiceUnavailable {
					want = 0
				}
				behind.Store(tc.behind)
				room(tc.ahead)
				defer room(-1)
				a := w.content(t, tc.method, tc.target, media, tc.body)
				if a.status != tc.status || s.Calls() != calls+want {
					t.Errorf("the answer is a %d with %.100q after %d calls of the Upstream, want %d after %d", a.status, a.body, s.Calls()-calls, tc.status, want)
				}
				if tc.status == http.StatusServiceUnavailable {
					if d := a.problem(t); d.Code != "RZ-RT-004" {
						t.Errorf("the answer is %s, want RZ-RT-004", d.Code)
					}
				}
				n.lastRecord()
				if used := n.budget.Used(); used != 0 {
					t.Errorf("%d bytes are charged after the request", used)
				}
			})
		}
	}
}

// TestTranscodedHotReload: a request that is under way when the descriptors of its
// Upstream change ends with the rules and the types that it began with, and the ones
// after the change have the new ones
// (docs/architecture/03-data-plane.md "Why no in-flight request is dropped").
func TestTranscodedHotReload(t *testing.T) {
	reply := make(chan struct{})
	s := serve(t, mockgrpc.Unary(func(c *mockgrpc.Call, m []byte) ([]byte, error) {
		if c.Metadata["wait"] != nil {
			<-reply
		}
		return []byte(string(m) + item("", 7)), nil
	}))
	n := newNode(t, rest(t, "", s.Addr()))
	wires := []wire{n.plain(1), n.plain(2), n.secure(3)}
	running := make(chan *answer, len(wires))
	for _, w := range wires {
		go func() { running <- w.get(t, "/v1/items/pen", http.Header{"Wait": {"1"}}) }()
	}
	n.eventually("the Upstream to have the calls", func() bool { return s.Calls() == len(wires) })

	set := storeOf(t, strings.NewReplacer("/v1/items", "/v1/goods", "count", "amount").Replace(storeProto))
	n.load(bundle{
		docs:  []string{upstreamDoc("shop", described(set), s.Addr()), restRoute("rest", "{path: {prefix: /v1}}", "shop", "")},
		files: map[string][]byte{shopFile: set},
	})
	for _, w := range wires {
		if a := w.get(t, "/v1/goods/ink", nil); a.status != http.StatusOK || a.body != `{"name":"ink","amount":"7"}` {
			t.Errorf("a request of the new rules over %s is answered with %+v", w.name, a)
		}
		if a := w.get(t, "/v1/items/ink", nil); a.status != http.StatusNotFound || a.problem(t).Code != "RZ-RT-001" {
			t.Errorf("a request of the old rules over %s is answered with %+v", w.name, a)
		}
	}
	close(reply)
	for range wires {
		if a := <-running; a.status != http.StatusOK || a.body != `{"name":"pen","count":"7"}` {
			t.Errorf("a request that was under way is answered with %+v", a)
		}
	}
}

// otherProto declares another version of the service: Set is gone, Try takes a stream,
// and there is a type of its own.
const otherProto = `
	syntax = "proto3";
	package shop.v1;
	import "google/api/annotations.proto";
	import "google/protobuf/any.proto";
	message Item { string name = 1; google.protobuf.Any extra = 6; }
	message Color { string of = 1; }
	service Store {
		rpc Get(Item) returns (Item) { option (google.api.http) = {get: "/v2/items/{name}"}; }
		rpc Add(Item) returns (Item) { option (google.api.http) = {post: "/v2/items" body: "*"}; }
		rpc Try(stream Item) returns (Item);
	}
`

// TestTranscodedUpstreams: a request may go to any Upstream of its Route, so it reaches
// only the methods that each of them declares unary, by the rules of the first one and
// with its types. An Any may have a type of any of them
// (docs/architecture/07-multi-protocol.md "Method types, retries and balancing").
func TestTranscodedUpstreams(t *testing.T) {
	one, two := serve(t, mockgrpc.Echo), serve(t, mockgrpc.Echo)
	set, other := storeOf(t, storeProto), storeOf(t, otherProto)
	n := newNode(t, bundle{
		docs: []string{
			upstreamDoc("one", described(set), one.Addr()), upstreamDoc("two", pinnedAs("other.pb", other), two.Addr()),
			doc("Route", "rest", "  match: {path: {prefix: /}}\n  upstreams: [{name: one, weight: 1}, {name: two, weight: 1}]\n"),
		},
		files: map[string][]byte{shopFile: set, "other.pb": other},
	})
	const color = `{"name":"pen","count":"2","extra":{"@type":"type.googleapis.com/shop.v1.Color","of":"red"}}`
	for _, tc := range []struct {
		name, method, target, body string
		status                     int
		want                       string
	}{
		{"a method of both", http.MethodGet, "/v1/items/pen?count=2", "", 200, `{"name":"pen","count":"2"}`},
		{"a type of the second one", http.MethodPost, "/v1/items", color, 200, color},
		{"a method of the first one alone", http.MethodPut, "/v1/items/pen", "{}", 404, ""},
		{"a method that streams in the second one", http.MethodGet, "/v1/try/pen", "", 404, ""},
		{"a rule of the second one", http.MethodGet, "/v2/items/pen", "", 404, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := [2]int{one.Calls(), two.Calls()}
			// Each request goes to one of the Upstreams.
			for range 16 {
				media := ""
				if tc.body != "" {
					media = mediaJSON
				}
				a := n.plain(1).content(t, tc.method, tc.target, media, tc.body)
				if a.status != tc.status || tc.want != "" && a.body != tc.want {
					t.Fatalf("the answer is %+v, want %d with %s", a, tc.status, tc.want)
				}
			}
			if got := [2]int{one.Calls() - before[0], two.Calls() - before[1]}; (got[0]+got[1] == 16) != (tc.status == 200) || got[0] > 16 || got[1] > 16 {
				t.Errorf("the Upstreams had %d calls", got)
			}
		})
	}
}

// TestTranscodedContent: a google.api.HttpBody goes both ways as it is. The Node decodes
// no content coding, so it cannot read JSON that has one, nor say in a message that the
// bytes of a file have one.
func TestTranscodedContent(t *testing.T) {
	var got notes
	const events = "id: 1\ndata: a\n\ndata: b\n\n"
	s := serve(t, mockgrpc.Unary(func(_ *mockgrpc.Call, m []byte) ([]byte, error) {
		got.add(string(m))
		switch string(m) {
		case item("events", 0):
			return []byte(httpBody("text/event-stream", events)), nil
		case item("bytes", 0):
			return []byte(httpBody("", "\x00\xff")), nil
		default:
			return nil, nil
		}
	}))
	n := newNode(t, rest(t, "", s.Addr()))
	w := n.plain(1)
	for _, tc := range []struct {
		name, method, target string
		fields               http.Header
		body                 string
		status               int
		code, detail         string
		message, media, want string
	}{
		{
			name: "JSON with a coding", method: http.MethodPost, target: "/v1/items", fields: http.Header{"Content-Type": {mediaJSON}, "Content-Encoding": {"gzip"}}, body: gzipped(t, "{}"),
			status: 400, code: "RZ-RT-028", detail: "the JSON text is in a content coding",
		},
		{
			name: "a file with a coding", method: http.MethodPost, target: "/v1/files/a", fields: http.Header{"Content-Type": {"a/b"}, "Content-Encoding": {"br"}}, body: "x",
			status: 400, code: "RZ-RT-029", detail: "the body is in a content coding, which a google.api.HttpBody has no field for",
		},
		{
			name: "JSON as it is", method: http.MethodPost, target: "/v1/items", fields: http.Header{"Content-Type": {mediaJSON}, "Content-Encoding": {"identity"}}, body: `{"name":"a"}`,
			status: 200, message: item("a", 0), media: mediaJSON, want: "{}",
		},
		{
			name: "a file without a type", method: http.MethodPost, target: "/v1/files/a", fields: http.Header{}, body: "x",
			status: 200, message: file(httpBody("", "x")) + item("a", 0), media: mediaJSON, want: "{}",
		},
		{
			name: "a file with two types", method: http.MethodPost, target: "/v1/files/a", fields: http.Header{"Content-Type": {"a/b", "c/d"}}, body: "x",
			status: 400, code: "RZ-RT-029", detail: "the body has more than one Content-Type",
		},
		{name: "a reply of bytes", method: http.MethodGet, target: "/v1/files/bytes", status: 200, message: item("bytes", 0), media: "application/octet-stream", want: "\x00\xff"},
		{name: "a reply without bytes", method: http.MethodGet, target: "/v1/files/none", status: 200, message: item("none", 0)},
		{name: "a reply of events", method: http.MethodGet, target: "/v1/files/events", status: 200, message: item("events", 0), media: "text/event-stream", want: events},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fields := tc.fields
			if fields == nil {
				fields = http.Header{}
			}
			a := w.send(t, tc.method, tc.target, strings.NewReader(tc.body), fields)
			if a.status != tc.status {
				t.Fatalf("the answer is %+v, want %d", a, tc.status)
			}
			if tc.code != "" {
				if d := a.problem(t); d.Code != tc.code || d.Detail != tc.detail {
					t.Errorf("the answer is %s %q, want %s %q", d.Code, d.Detail, tc.code, tc.detail)
				}
				return
			}
			if a.body != tc.want || a.header.Get("Content-Type") != tc.media {
				t.Errorf("the answer is %+v, want %s %q", a, tc.media, tc.want)
			}
			if g := got.take(); !slices.Equal(g, []string{tc.message}) {
				t.Errorf("the Upstream got %q, want %q", g, tc.message)
			}
		})
	}
}

// TestTranscodedEvents: a file that is a stream of events is one to the Policies of the
// Route as from any Upstream: each event passes those on onChunk, and one of them may end
// the stream.
func TestTranscodedEvents(t *testing.T) {
	const events = "data: a\n\ndata: b\n\ndata: c\n\n"
	s := serve(t, mockgrpc.Unary(func(*mockgrpc.Call, []byte) ([]byte, error) {
		return []byte(httpBody("text/event-stream", events)), nil
	}))
	n := newNode(t, rest(t, attached("hook"), s.Addr()).hooked("hook", "", func(_ context.Context, _ phase.Phase, x filter.Exchange) filter.Result {
		c := x.Chunk()
		if string(c.Data()) == "data: b\n\n" {
			c.End("")
		}
		if err := c.Replace([]byte(": seen\n" + string(c.Data()))); err != nil {
			return filter.Undecided("", err)
		}
		return filter.Next()
	}, phase.OnChunk))
	for _, w := range n.wires() {
		if a := w.get(t, "/v1/files/a", nil); a.status != http.StatusOK || a.body != ": seen\ndata: a\n\n: seen\ndata: b\n\n" || a.header.Get("Content-Type") != "text/event-stream" {
			t.Errorf("the answer over %s is %+v", w.name, a)
		}
	}
}
