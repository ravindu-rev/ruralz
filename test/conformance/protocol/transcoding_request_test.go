// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package protocol

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/encoding/protowire"
)

// jsonBody is the Content-Type of a request with a JSON body.
func jsonBody() [2]string { return [2]string{"Content-Type", "application/json"} }

// wantHTTP fails the test when the response r to a request of an HTTP API holds a field
// in which gRPC says something of a call.
func wantHTTP(t testing.TB, r *response) {
	t.Helper()
	for where, h := range map[string]http.Header{"header": r.Header, "trailer": r.Trailer} {
		for name := range h {
			if strings.HasPrefix(name, "Grpc-") {
				t.Errorf("the %s section of the response has %s: %q", where, name, h[name])
			}
		}
	}
}

// caseRequests checks requests over every version of HTTP: the path, the query and the
// body are one message of the method whose rule they have, its reply is the JSON body of
// the response, and metadata passes both ways, text and binary, in the header section and
// behind the body. A request may have a body of any framing, and trailers of its own go
// nowhere. HTTP/1.0 has no trailers.
func caseRequests(t *testing.T, g *callNode) {
	raw := base64.RawStdEncoding.EncodeToString([]byte(binaryOne))
	eachProto(t, protos(), func(t *testing.T, p proto) {
		for _, m := range []struct {
			name, method, target, body string
			chunked, http10            bool
			trailer                    [][2]string
			// rpc is the method that is called, msg its message and want the body of the
			// response.
			rpc, msg, want string
		}{
			{
				name: "a path and a query", method: http.MethodGet, target: "/items/a%20pen?count=2&tags=red+ink&tags=%C3%BC", rpc: mGet,
				msg: tagged(tagged(item("a pen", 2), "red ink"), "\u00fc"), want: `{"name":"a pen","count":"2","tags":["red ink","` + "\u00fc" + `","Get"]}`,
			},
			{
				name: "a path and a body", method: http.MethodPut, target: "/items/pen", body: ` {"count": 9007199254740993, "blob": "AP8"}`, rpc: mPut,
				msg: counted(1<<53+1) + "\x1a\x02\x00\xff" + named("pen"), want: `{"count":"9007199254740993","blob":"AP8=","name":"pen","tags":["Put"]}`,
			},
			{
				name: "a body of an unknown length", method: http.MethodPost, target: "/items", body: `{"name":"pen","count":"2","parts":[{"name":"cap"}]}`, chunked: true,
				trailer: [][2]string{{"X-Late", "1"}}, rpc: mPut, msg: item("pen", 2) + "\x2a\x05" + named("cap"), want: `{"name":"pen","count":"2","parts":[{"name":"cap"}],"tags":["Put"]}`,
			},
			{name: "no body where the rule has one", method: http.MethodPost, target: "/items", rpc: mPut, want: `{"tags":["Put"]}`},
			{name: "HTTP/1.0", method: http.MethodGet, target: "/items/pen", http10: true, rpc: mGet, msg: named("pen"), want: `{"name":"pen","tags":["Get"]}`},
		} {
			if m.http10 && !p.isH1() || len(m.trailer) > 0 && !m.chunked {
				continue
			}
			t.Run(m.name, func(t *testing.T) {
				id := g.shop.newCase()
				req := request{Method: m.method, Target: apiPath(sPlain) + m.target, HTTP10: m.http10, Chunked: m.chunked, Trailer: m.trailer}
				req.Header = append(asCase(id), [2]string{"X-Text", "a, b"}, [2]string{"X-Text", "c"}, [2]string{"X-Raw-Bin", raw}, [2]string{"User-Agent", "shop-app/2"})
				if m.body != "" {
					req.Header, req.Body = append(req.Header, jsonBody()), []byte(m.body)
				}
				r := g.do(t, p, req)
				wantJSON(t, r, http.StatusOK, m.want)
				wantHTTP(t, r)
				tail, tailBin := []string{"three", "four"}, []string{raw}
				if m.http10 {
					tail, tailBin = nil, nil
				}
				for _, f := range []struct {
					in   http.Header
					name string
					want []string
				}{
					{r.Header, leadName, []string{"one", "two"}},
					{r.Header, leadName + binaryTag, []string{raw}},
					{r.Trailer, tailName, tail},
					{r.Trailer, tailName + binaryTag, tailBin},
				} {
					if got := f.in.Values(f.name); !slices.Equal(got, f.want) {
						t.Errorf("the response has %s: %q, want %q", f.name, got, f.want)
					}
				}
				v := g.shop.only(t, id)
				if got, whole := v.got(); !whole || !slices.Equal(got, []string{m.msg}) || v.Procedure != "/"+shopPackage+"."+sPlain+"/"+m.rpc {
					t.Errorf("the Upstream got %s with %q (whole %t), want %s with %q", v.Procedure, got, whole, m.rpc, m.msg)
				}
				for name, want := range map[string][]string{
					"x-text": {"a, b", "c"}, "x-raw-bin": {binaryOne}, "content-type": {"application/grpc+proto"}, "content-length": nil, "x-late": nil,
				} {
					if got := v.Metadata[name]; !slices.Equal(got, want) {
						t.Errorf("the Upstream got %s: %q, want %q", name, got, want)
					}
				}
				if v.Timeout <= 0 || v.Timeout > callTimeout {
					t.Errorf("the Upstream has %v for the call, want at most the %v of the Route", v.Timeout, callTimeout)
				}
			})
		}
	})
}

// caseHeadOfRule checks a HEAD: the Upstream gets the call of the GET on its path, and
// the client the header section of that response with its length, behind which the next
// request of an HTTP/1.1 connection is answered. An OPTIONS that no Policy answers needs a
// rule of its own.
func caseHeadOfRule(t *testing.T, g *callNode) {
	eachProto(t, protos(), func(t *testing.T, p proto) {
		id := g.shop.newCase()
		send := func(req request) *response { return g.do(t, p, req) }
		if p.isH1() {
			c := g.dialH1(t, p)
			defer c.close()
			ctx := guard(t, exchangeGuard)
			send = func(req request) *response { return c.exchange(ctx, req.method(), req.h1Bytes(g.addr(p))) }
		}
		req := request{Method: http.MethodHead, Target: apiPath(sPlain) + "/items/pen?count=2", Header: asCase(id)}
		head := send(req)
		req.Method = http.MethodGet
		got := send(req)
		wantJSON(t, got, http.StatusOK, `{"name":"pen","count":"2","tags":["Get"]}`)
		if head.Status != http.StatusOK || len(head.Body) > 0 || head.Header.Get("Content-Length") != strconv.Itoa(len(got.Body)) || head.Header.Get("Content-Type") != "application/json" {
			t.Errorf("the response to a HEAD is %v with %v, want the header section of the GET", head, head.Header)
		}
		if vs := g.shop.calls(id); len(vs) != 2 || vs[0].Procedure != vs[1].Procedure {
			t.Errorf("the Upstream got %d calls, want that of the GET twice", len(vs))
		}
		id = g.shop.newCase()
		wantDetail(t, g.do(t, p, request{Method: http.MethodOptions, Target: req.Target, Header: asCase(id)}), http.StatusNotFound, "RZ-RT-001", "no method of the API has the path of the request for its HTTP method")
		if n := len(g.shop.calls(id)); n > 0 {
			t.Errorf("the Upstream got %d calls of an OPTIONS", n)
		}
	})
}

// caseUnruled checks the requests of a Route that no rule takes: 404 RZ-RT-001 with a
// detail, for a path that none has, for one that rules have for other HTTP methods, and
// for a method that streams.
func caseUnruled(t *testing.T, g *callNode) {
	const (
		noPath   = "no method of the API has the path of the request"
		noMethod = "no method of the API has the path of the request for its HTTP method"
		streams  = "the method streams, and only a unary call has an HTTP form"
	)
	eachProto(t, protos(), func(t *testing.T, p proto) {
		for _, m := range []struct{ method, target, detail string }{
			{http.MethodGet, "/item/pen", noPath},
			{http.MethodGet, "/items/pen/", noPath},
			{http.MethodPost, "/" + shopPackage + "." + sPlain + "/" + mCount, noPath},
			{http.MethodDelete, "/items/pen", noMethod},
			{http.MethodGet, "/items", noMethod},
			{http.MethodPost, "/uploads", streams},
			{http.MethodGet, "/items/pen/events", streams},
		} {
			id := g.shop.newCase()
			r := g.do(t, p, request{Method: m.method, Target: apiPath(sPlain) + m.target, Header: asCase(id)})
			t.Logf("%s %s", m.method, m.target)
			wantDetail(t, r, http.StatusNotFound, "RZ-RT-001", m.detail)
			if n := len(g.shop.calls(id)); n > 0 {
				t.Errorf("the Upstream got %d calls", n)
			}
		}
	})
}

// caseMisfits checks the requests that are no message of their method. The detail names
// a field or the number of a parameter, and nothing that the client wrote. A body and the
// message that it becomes may have limits.maxRequestBodyBytes, and one byte more is 413.
func caseMisfits(t *testing.T, g *callNode) {
	const file = "image/png"
	// The message of a file has six bytes beside its type and its content.
	size := callLimit - len(file) - 2 - 1 - 3
	if n := len(httpBody(file, strings.Repeat("f", size))); n != callLimit {
		t.Fatalf("the message at the limit has %d bytes, want %d", n, callLimit)
	}
	media := func(value string) [2]string { return [2]string{"Content-Type", value} }
	eachProto(t, protos(), func(t *testing.T, p proto) {
		for _, m := range []struct {
			name, method, target, body string
			header                     [][2]string
			chunked                    bool
			status                     int
			code, detail               string
		}{
			{name: "an unknown parameter", method: http.MethodGet, target: "/items/pen?color=red", status: 400, code: "RZ-RT-029", detail: "the message has no field of the name in query parameter 1"},
			{name: "a parameter of another type", method: http.MethodGet, target: "/items/pen?tags=a&count=two", status: 400, code: "RZ-RT-029", detail: `field "count" is no integer in query parameter 2`},
			{name: "a body without a rule for one", method: http.MethodGet, target: "/items/pen", header: [][2]string{jsonBody()}, body: `{"count":2}`, status: 400, code: "RZ-RT-029", detail: "the request has a body, and the rule of the method takes none"},
			{name: "a member of another type", method: http.MethodPut, target: "/items/pen", header: [][2]string{jsonBody()}, body: `{"count":"two"}`, status: 400, code: "RZ-RT-029", detail: `field "count" is no integer at byte 9`},
			{name: "a body of another type", method: http.MethodPut, target: "/items/pen", header: [][2]string{media("text/plain")}, body: `{"count":2}`, status: 400, code: "RZ-RT-029", detail: "the request has a body without one Content-Type of a JSON media type"},
			{name: "a body that is no JSON", method: http.MethodPut, target: "/items/pen", header: [][2]string{jsonBody()}, body: `{"count":2,}`, status: 400, code: "RZ-RT-028"},
			{name: "a body in a coding", method: http.MethodPut, target: "/items/pen", header: [][2]string{jsonBody(), {"Content-Encoding", "gzip"}}, body: packed(t, `{"count":2}`), status: 400, code: "RZ-RT-028"},
			{name: "a body over the limit", method: http.MethodPost, target: "/files", header: [][2]string{media(file)}, body: strings.Repeat("f", callLimit+1), status: 413, code: "RZ-RT-003"},
			{name: "a body over the limit without a length", method: http.MethodPost, target: "/files", header: [][2]string{media(file)}, body: strings.Repeat("f", callLimit+1), chunked: true, status: 413, code: "RZ-RT-003"},
			{name: "a message over the limit", method: http.MethodPost, target: "/files", header: [][2]string{media(file)}, body: strings.Repeat("f", size+1), status: 413, code: "RZ-RT-003"},
		} {
			t.Run(m.name, func(t *testing.T) {
				id := g.shop.newCase()
				r := g.do(t, p, request{Method: m.method, Target: apiPath(sPlain) + m.target, Header: append(asCase(id), m.header...), Body: []byte(m.body), Chunked: m.chunked})
				if m.detail != "" {
					wantDetail(t, r, m.status, m.code, m.detail)
				} else {
					wantProblem(t, r, m.status, m.code)
				}
				if n := len(g.shop.calls(id)); n > 0 {
					t.Errorf("the Upstream got %d calls", n)
				}
			})
		}
		id := g.shop.newCase()
		r := g.do(t, p, request{Method: http.MethodPost, Target: apiPath(sPlain) + "/files", Header: append(asCase(id, doFail), media(file)), Body: []byte(strings.Repeat("f", size))})
		if got, _ := g.shop.only(t, id).got(); r.Status != http.StatusBadRequest || r.isProblem() || len(got) != 1 || len(got[0]) != callLimit {
			t.Errorf("a message at the limit: response %v, and the Upstream got %d messages, want the status of the Upstream for it", r, len(got))
		}
	})
}

// httpBody returns a google.api.HttpBody.
func httpBody(contentType, data string) string {
	b := protowire.AppendString(protowire.AppendTag(nil, 1, protowire.BytesType), contentType)
	return string(protowire.AppendString(protowire.AppendTag(b, 2, protowire.BytesType), data))
}

// statusJSON is the google.rpc.Status in JSON that the shop ends a call with code for.
func statusJSON(code codes.Code) string { return fmt.Sprintf(`{"code":%d,%s}`, code, failureJSON()) }

// failureJSON returns the members of that object which every code has.
func failureJSON() string {
	return fmt.Sprintf(`"message":%q,"details":[{"@type":"type.googleapis.com/google.protobuf.StringValue","value":%q}]`, failureText, failureDetail)
}

// caseStatusBodies checks a call that fails at the Upstream, for every status of gRPC:
// the response has the HTTP status of the table and the google.rpc.Status in JSON as its
// body, with the metadata of the call around it. A HEAD has its header section.
func caseStatusBodies(t *testing.T, g *callNode) {
	eachProto(t, protos(), func(t *testing.T, p proto) {
		for code, known := range connectCodes() {
			if code == int(codes.OK) {
				continue
			}
			code := codes.Code(code)
			for _, method := range []string{http.MethodGet, http.MethodHead} {
				r := g.do(t, p, request{Method: method, Target: apiPath(sPlain) + "/items/pen", Header: asCase(g.shop.newCase(), doEnd+strconv.Itoa(int(code)))})
				want := statusJSON(code)
				if length := strconv.Itoa(len(want)); method == http.MethodHead {
					if r.Header.Get("Content-Length") != length {
						t.Errorf("%v to a HEAD has the length %q, want %s", code, r.Header.Get("Content-Length"), length)
					}
					want = ""
				}
				wantJSON(t, r, known.status, want)
				wantHTTP(t, r)
				if got := r.Header.Values(leadName); !slices.Equal(got, []string{"one", "two"}) {
					t.Errorf("%v: the header section has %s: %q, want the metadata of the call", code, leadName, got)
				}
				if got := r.Trailer.Values(tailName); method == http.MethodGet && !slices.Equal(got, []string{"three", "four"}) {
					t.Errorf("%v: the trailer section has %s: %q, want the metadata of the call", code, tailName, got)
				}
			}
		}
	})
}

// caseFiles checks a method that takes and gives a google.api.HttpBody: the bytes of the
// request are its data under the type that the client names, and those of the reply the
// body of the response, whatever they are. One that names no type gets that of any bytes.
func caseFiles(t *testing.T, g *callNode) {
	eachProto(t, protos(), func(t *testing.T, p proto) {
		for _, m := range []struct{ media, body, msg, want string }{
			{"image/png", "\x89PNG\x00\xff", httpBody("image/png", "\x89PNG\x00\xff"), "image/png"},
			{"application/json", `{"no": JSON`, httpBody("application/json", `{"no": JSON`), "application/json"},
			{"", "\x00", "\x12\x01\x00", "application/octet-stream"},
			{"", "", "", ""},
		} {
			id := g.shop.newCase()
			req := request{Method: http.MethodPost, Target: apiPath(sPlain) + "/files", Header: asCase(id), Body: []byte(m.body)}
			if m.media != "" {
				req.Header = append(req.Header, [2]string{"Content-Type", m.media})
			}
			r := g.do(t, p, req)
			if r.Status != http.StatusOK || string(r.Body) != m.body || r.Header.Get("Content-Type") != m.want {
				t.Errorf("a file of type %q: response %v of type %q, want its bytes as %q", m.media, r, r.Header.Get("Content-Type"), m.want)
			}
			if got, _ := g.shop.only(t, id).got(); !slices.Equal(got, []string{m.msg}) {
				t.Errorf("a file of type %q: the Upstream got %q, want %q", m.media, got, m.msg)
			}
		}
	})
}

// caseRequestRefusals checks what the Node itself refuses or cannot do for a request that
// becomes a call: a problem document, as on every Route with HTTP criteria. A client that
// auth.* refuses learns nothing of the API behind it.
func caseRequestRefusals(t *testing.T, g *callNode) {
	eachProto(t, protos(), func(t *testing.T, p proto) {
		key := [2]string{"X-Api-Key", g.apiKey}
		for _, m := range []struct {
			name, service, target, body string
			header                      [][2]string
			status                      int
			code                        string
		}{
			{name: "without a credential", service: sGuarded, target: "/items/pen", status: 401, code: "RZ-AUTH-001"},
			{name: "without a credential for no rule", service: sGuarded, target: "/item/pen", status: 401, code: "RZ-AUTH-001"},
			{name: "without a credential for no message", service: sGuarded, target: "/items", header: [][2]string{jsonBody()}, body: "{", status: 401, code: "RZ-AUTH-001"},
			{name: "with a credential for no rule", service: sGuarded, target: "/item/pen", header: [][2]string{key}, status: 404, code: "RZ-RT-001"},
			{name: "with a credential for no message", service: sGuarded, target: "/items", header: [][2]string{key, jsonBody()}, body: "{", status: 400, code: "RZ-RT-028"},
			{name: "an Upstream where nobody listens", service: sDead, target: "/items/pen", status: 502, code: "RZ-UP-001"},
			{name: "an Upstream that breaks off", service: sBroken, target: "/items/pen", status: 502, code: "RZ-UP-004"},
			{name: "a reply over the limit", service: sPlain, target: "/items/pen", header: [][2]string{{doHeader, doLarge}}, status: 502, code: "RZ-UP-010"},
		} {
			t.Run(m.name, func(t *testing.T) {
				req := request{Target: apiPath(m.service) + m.target, Header: append(asCase(g.shop.newCase()), m.header...)}
				if m.body != "" {
					req.Method, req.Body = http.MethodPost, []byte(m.body)
				}
				r := g.do(t, p, req)
				wantProblem(t, r, m.status, m.code)
				wantHTTP(t, r)
			})
		}
		r := g.do(t, p, request{Target: apiPath(sGuarded) + "/items/pen", Header: append(asCase(g.shop.newCase()), key)})
		wantJSON(t, r, http.StatusOK, `{"name":"pen","tags":["Get"]}`)
	})
}

// caseRequestPolicies checks where the transcoder stands: the Policies of the Route read
// and change the messages of the HTTP API, those of the Upstream the messages of the
// call in their JSON form, and the preflight of a browser reaches neither.
func caseRequestPolicies(t *testing.T, g *callNode) {
	eachProto(t, protos(), func(t *testing.T, p proto) {
		id := g.shop.newCase()
		target := apiPath(sEdited) + "/items/pen"
		r := g.do(t, p, request{Method: http.MethodPut, Target: target, Header: append(asCase(id), jsonBody()), Body: []byte(`{"count":2}`)})
		wantJSON(t, r, http.StatusOK, `{"count":"9","name":"pen","tags":["count of pen is 7","Put"],"shop":"pen from the shop"}`)
		if got, _ := g.shop.only(t, id).got(); !slices.Equal(got, []string{tagged(counted(7)+named("pen"), "count of pen is 7")}) {
			t.Errorf("the Upstream got %q, want the message with what both Policies changed", got)
		}
		id = g.shop.newCase()
		r = g.do(t, p, request{Method: http.MethodOptions, Target: target, Header: append(asCase(id), [2]string{"Origin", corsOrigin}, [2]string{"Access-Control-Request-Method", http.MethodPut})})
		if r.Status != http.StatusNoContent || r.Header.Get("Access-Control-Allow-Origin") != corsOrigin || len(g.shop.calls(id)) > 0 {
			t.Errorf("the response to a preflight is %v with %v, want 204 for %s and no call", r, r.Header, corsOrigin)
		}
	})
}

// caseStoredReplies checks the Response Cache on a Route that transcodes, which holds the
// response of the HTTP API: a GET and a HEAD get it without a call of the Upstream, and a
// client that has it a 304.
func caseStoredReplies(t *testing.T, g *callNode) {
	eachProto(t, protos(), func(t *testing.T, p proto) {
		id := g.shop.newCase()
		req := request{Target: apiPath(sCached) + "/items/" + id + "?count=2", Header: asCase(id, doFresh)}
		want := `{"name":"` + id + `","count":"2","tags":["Get"]}`
		// The Node may store an answer behind its response.
		ctx, r := guard(t, exchangeGuard), g.do(t, p, req)
		for !strings.HasPrefix(r.Header.Get("Cache-Status"), "ruralz;hit") {
			wantJSON(t, r, http.StatusOK, want)
			if ctx.Err() != nil {
				t.Fatalf("%d calls reached the Upstream, and no response was kept", len(g.shop.calls(id)))
			}
			r = g.do(t, p, req)
		}
		wantJSON(t, r, http.StatusOK, want)
		calls := len(g.shop.calls(id))
		req.Method = http.MethodHead
		if r := g.do(t, p, req); r.Status != http.StatusOK || len(r.Body) > 0 || r.Header.Get("Content-Length") != strconv.Itoa(len(want)) {
			t.Errorf("the response to a HEAD is %v with %v, want the header section of what the cache holds", r, r.Header)
		}
		req.Method, req.Header = http.MethodGet, append(req.Header, [2]string{"If-None-Match", `"v1"`})
		if r := g.do(t, p, req); r.Status != http.StatusNotModified || len(r.Body) > 0 {
			t.Errorf("the response to a client that has it is %v, want 304", r)
		}
		if n := len(g.shop.calls(id)) - calls; n > 0 {
			t.Errorf("the Upstream got %d calls for what the cache holds", n)
		}
	})
}

// caseRequestAttempts checks the retries that an Upstream has by default, which read the
// request of the client and the HTTP status of the call: a GET whose call ends with
// UNAVAILABLE goes to the other Endpoint, and a POST gets the status.
func caseRequestAttempts(t *testing.T, g *callNode) {
	eachProto(t, protos(), func(t *testing.T, p proto) {
		ctx := guard(t, exchangeGuard)
		// A retry waits for its backoff on the Node clock.
		do := func(req request) (r *response) {
			t.Helper()
			if err := advancing(ctx, g.top, func() error { r = g.do(t, p, req); return nil }); err != nil { //nolint:contextcheck // the connection is the test's.
				t.Fatal(err)
			}
			return r
		}
		id := g.shop.newCase()
		wantJSON(t, do(request{Target: apiPath(sTwins) + "/items/pen", Header: asCase(id, doBusy)}), http.StatusOK, `{"name":"pen","tags":["Get"]}`)
		if vs := g.shop.calls(id); len(vs) != 2 || vs[0].server == vs[1].server {
			t.Errorf("a GET had %d attempts, want one to each Endpoint", len(vs))
		}
		id = g.shop.newCase()
		r := do(request{Method: http.MethodPost, Target: apiPath(sTwins) + "/items", Header: append(asCase(id, doBusy), jsonBody()), Body: []byte("{}")})
		wantJSON(t, r, http.StatusServiceUnavailable, `{"code":14,"message":"busy"}`)
		g.shop.only(t, id)
	})
}

// caseMirroredRequests checks the mirror of a Route whose requests become calls: a server
// gets the call that the one of the Upstream got, with the message that the Policies of
// that Upstream left, and the client has the answer of the Upstream.
func caseMirroredRequests(t *testing.T, g *callNode) {
	eachProto(t, protos(), func(t *testing.T, p proto) {
		for _, m := range []struct{ method, target, body, rpc, msg string }{
			{http.MethodGet, "/items/pen?count=2", "", mGet, item("pen", 2)},
			{http.MethodPut, "/items/pen", `{"count":2}`, mPut, counted(2) + named("pen")},
		} {
			ctx, id := guard(t, exchangeGuard), g.shop.newCase()
			req := request{Method: m.method, Target: apiPath(sMirrored) + m.target, Header: asCase(id)}
			if m.body != "" {
				req.Header, req.Body = append(req.Header, jsonBody()), []byte(m.body)
			}
			r := g.do(t, p, req)
			if got := r.Header.Get(serverName); r.Status != http.StatusOK || got != shopPlain {
				t.Errorf("%s: the client has %v of %q, want the answer of the Upstream", m.rpc, r, got)
			}
			var servers []string
			for n := range 2 {
				v := g.shop.visit(ctx, t, id, n+1)
				v.wantWhole(ctx, t, []string{tagged(m.msg, "count of pen is 2")})
				if v.Procedure != "/"+shopPackage+"."+sMirrored+"/"+m.rpc {
					t.Errorf("the server %s got %s, want a call of %s", v.server, v.Procedure, m.rpc)
				}
				servers = append(servers, v.server)
			}
			if slices.Sort(servers); !slices.Equal(servers, []string{shopPlain, shopTwin}) {
				t.Errorf("%s: the calls went to %q, want one to the Upstream and one to the mirror", m.rpc, servers)
			}
		}
	})
}

// caseRequestAborts checks that a client that gives its request up ends the call that it
// became.
func caseRequestAborts(t *testing.T, g *callNode) {
	eachProto(t, protos(), func(t *testing.T, p proto) {
		ctx, id := guard(t, exchangeGuard), g.shop.newCase()
		x := g.openRequest(t, p, request{Target: apiPath(sPlain) + "/items/pen", Header: asCase(id, doStep)})
		v := g.shop.visit(ctx, t, id, 1)
		v.want(t, named("pen"))
		x.leave()
		v.wantGone(ctx, t)
		v.end()
	})
}
