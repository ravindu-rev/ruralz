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

	"connectrpc.com/connect"

	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/grpc/transcode"
)

// TestReverseRequests: a call of a Route to an http Upstream is the request that the
// google.api.http rules of the Upstream say of its message, the first one that carries
// it, and the response of the API is the reply, in every client protocol over every
// version of HTTP (docs/architecture/07-multi-protocol.md "Reverse transcoding").
func TestReverseRequests(t *testing.T) {
	var got notes
	n := newNode(t, calls(t, "", api(t, func(w http.ResponseWriter, r *http.Request) {
		got.request(t, r)
		media, body := mediaJSON, `{"name":"ink","count":"9007199254740993"}`
		switch {
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/files/"):
			media, body = "text/plain", "a pen"
		case r.Method == http.MethodPatch:
			body = `[{"name":"lid"},{}]`
		}
		w.Header().Set("Content-Type", media)
		_, _ = io.WriteString(w, body)
	})))
	ink := item("ink", 9007199254740993)
	for _, tc := range []struct {
		name, path, message string
		// line, media and body are those of the request that the API gets, and want is
		// the reply.
		line, media, body, want string
	}{
		{"path", storeGet, item("red pen/1", 0), "GET /v1/items/red%20pen%2F1", "", "", ink},
		{"path and query", storeGet, item("pen", 7) + "\x1a\x02\xff\xfe\x22\x01a\x22\x03b c", "GET /v1/items/pen?count=7&blob=__4%3D&tags=a&tags=b%20c", "", "", ink},
		{"a method without a body", storeDrop, item("pen", 0), "DELETE /v1/items/pen", "", "", ink},
		{"the whole body", storeAdd, item("pen", 7) + parts(item("cap", 1)), "POST /v1/items", mediaJSON, `{"name":"pen","count":"7","parts":[{"name":"cap","count":"1"}]}`, ink},
		{"an empty message", storeAdd, "", "POST /v1/items", mediaJSON, `{}`, ink},
		{"the whole body and the path", storeSet, item("pen", 7), "PUT /v1/items/pen", mediaJSON, `{"count":"7"}`, ink},
		{"a field as body", storePack, parts(item("cap", 1), "") + item("pen", 0), "PATCH /v1/items/pen/parts", mediaJSON, `[{"name":"cap","count":"1"},{}]`, parts(item("lid", 0), "")},
		{"a file", storeRead, item("a/b c", 0), "GET /v1/files/a/b%20c", "", "", httpBody("text/plain", "a pen")},
		{"a file as body", storeWrite, file(httpBody("image/png", "\x89PNG")) + item("a", 0), "POST /v1/files/a", "image/png", "\x89PNG", ink},
		{"a file without a type", storeWrite, file(httpBody("", "x")) + item("a", 0), "POST /v1/files/a", "", "x", ink},
		{"any method", storeTry, item("pen", 2), "POST /v1/try/pen?count=2", "", "", ink},
		{"the first rule", storeFind, item("shelves/a", 2), "GET /v1/shelves/a?count=2", "", "", ink},
		{"the next rule", storeFind, item("boxes/a", 2), "POST /v1/find", mediaJSON, `{"name":"boxes/a","count":"2"}`, ink},
		{"a field that no descriptor has", storeSet, undeclared(item("pen", 7)), "PUT /v1/items/pen", mediaJSON, `{"count":"7"}`, ink},
	} {
		for _, p := range n.pairs() {
			t.Run(tc.name+" in "+p.String(), func(t *testing.T) {
				r := p.w.client(p.p).call(within(t), tc.path, unaryKind, nil, tc.message)
				if r.err != nil || !slices.Equal(r.msgs, []string{tc.want}) {
					t.Errorf("the call ended with %v, want %q", r, tc.want)
				}
				if g, want := got.take(), []string{tc.line, tc.media, tc.body}; !slices.Equal(g, want) {
					t.Errorf("the API got %q, want %q", g, want)
				}
			})
		}
	}
}

// TestReverseCodecs: a client speaks the codec that it wants, and the API JSON. A call
// may come as a Connect GET.
func TestReverseCodecs(t *testing.T) {
	var got notes
	n := newNode(t, calls(t, "", api(t, func(w http.ResponseWriter, r *http.Request) {
		got.request(t, r)
		answers(http.StatusOK, http.Header{"Content-Type": {mediaJSON}}, `{"count": 3, "name": "ink"}`)(w, r)
	})))
	const ink = `{"count":"3","name":"ink"}`
	for _, p := range n.pairs() {
		t.Run(p.String(), func(t *testing.T) {
			r := p.w.client(p.p).json().call(within(t), storeSet, unaryKind, nil, ` {"count": 7, "name": "pen"}`)
			if r.err != nil || !slices.Equal(r.msgs, []string{ink}) {
				t.Errorf("the call ended with %v, want %s", r, ink)
			}
			if g, want := got.take(), []string{"PUT /v1/items/pen", mediaJSON, `{"count":"7"}`}; !slices.Equal(g, want) {
				t.Errorf("the API got %q, want %q", g, want)
			}
		})
	}
	for _, tc := range []struct{ codec, message, want string }{{"json", `{"name":"pen"}`, ink}, {"proto", item("pen", 0), item("", 3) + item("ink", 0)}} {
		a := n.plain(1).get(t, getPath(storeGet, tc.codec, tc.message), nil)
		if a.status != http.StatusOK || a.body != tc.want || a.header.Get("Content-Type") != "application/"+tc.codec {
			t.Errorf("the answer to a GET is %+v, want %q", a, tc.want)
		}
		if g, want := got.take(), []string{"GET /v1/items/pen", "", ""}; !slices.Equal(g, want) {
			t.Errorf("the API got %q of a GET, want %q", g, want)
		}
	}
}

// TestReverseReplies: a response of the class 2xx is the reply. The API may have members
// that the descriptors lack, and none is left when it has no body. One that is no such
// message is a fault of the Upstream, of which the client learns the RZ code
// (docs/architecture/07-multi-protocol.md "Reverse transcoding").
func TestReverseReplies(t *testing.T) {
	const once = "  retries: {attempts: 0}\n"
	media := func(values ...string) http.Header { return http.Header{"Content-Type": values} }
	coded := func(of string) http.Header {
		return http.Header{"Content-Type": {of}, "Content-Encoding": {"gzip"}}
	}
	broken := api(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", mediaJSON)
		w.Header().Set("Content-Length", "100")
		_, _ = io.WriteString(w, `{"name":`)
	})
	for _, tc := range []struct {
		name string
		path string
		// api answers with these, unless address is that of another one.
		status  int
		header  http.Header
		body    string
		address string
		want    string
		code    string
		detail  string
	}{
		{name: "members that no descriptor has", path: storeGet, status: 200, header: media(mediaJSON), body: `{"color":"red","name":"pen","parts":[{"size":[1,{}]}]}`, want: item("pen", 0) + parts("")},
		{name: "a member that is null", path: storeGet, status: 200, header: media(mediaJSON), body: `{"name":null,"count":1}`, want: item("", 1)},
		{name: "another success", path: storeAdd, status: 201, header: media("application/hal+json; v=1"), body: `{"name":"pen"}`, want: item("pen", 0)},
		{name: "no content", path: storeDrop, status: 204, want: ""},
		{name: "no body", path: storeDrop, status: 200, header: media(mediaJSON), want: ""},
		{name: "a file", path: storeRead, status: 200, header: media("a/b"), body: "\x00\xff", want: httpBody("a/b", "\x00\xff")},
		{name: "a file that is JSON", path: storeRead, status: 200, header: media(mediaJSON), body: "{", want: httpBody(mediaJSON, "{")},
		{name: "a file without bytes", path: storeRead, status: 204, want: ""},
		{name: "a body that is no JSON", path: storeGet, status: 200, header: media(mediaJSON), body: `{"name":`, code: "RZ-UP-004", detail: "the JSON text is not strict JSON: unexpected end of input at byte 8"},
		{name: "a member of another type", path: storeGet, status: 200, header: media(mediaJSON), body: `{"count":"many"}`, code: "RZ-UP-004", detail: `field "count" is no integer at byte 9`},
		{name: "another content type", path: storeGet, status: 200, header: media("text/html"), body: "<html>", code: "RZ-UP-004", detail: "the response has a body without one Content-Type of a JSON media type"},
		{name: "two content types", path: storeGet, status: 200, header: media(mediaJSON, mediaJSON), body: "{}", code: "RZ-UP-004", detail: "the response has a body without one Content-Type of a JSON media type"},
		{name: "a file with two content types", path: storeRead, status: 200, header: media("a/b", "c/d"), body: "x", code: "RZ-UP-004", detail: "the body has more than one Content-Type"},
		{name: "JSON with a coding", path: storeGet, status: 200, header: coded(mediaJSON), body: gzipped(t, "{}"), code: "RZ-UP-004", detail: "the JSON text is in a content coding"},
		{
			name: "a file with a coding", path: storeRead, status: 200, header: coded("a/b"), body: gzipped(t, "x"),
			code: "RZ-UP-004", detail: "the body is in a content coding, which a google.api.HttpBody has no field for",
		},
		{name: "a body over the limit", path: storeRead, status: 200, header: media("a/b"), body: strings.Repeat("x", 1<<10+1), code: "RZ-UP-010"},
		{name: "a message over the limit", path: storeRead, status: 200, header: media("a/b"), body: strings.Repeat("x", 1<<10-7), code: "RZ-UP-010", detail: "the message is over the limit when it is converted"},
		{name: "a message at the limit", path: storeRead, status: 200, header: media("a/b"), body: strings.Repeat("x", 1<<10-8), want: httpBody("a/b", strings.Repeat("x", 1<<10-8))},
		{name: "a body that breaks off", path: storeGet, address: broken, code: "RZ-UP-004"},
		{name: "no connection", path: storeGet, address: closedAddr, code: "RZ-UP-001"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			address := tc.address
			if address == "" {
				address = api(t, answers(tc.status, tc.header, tc.body))
			}
			b := calls(t, "")
			b.docs[0] = apiDoc("api", described(storeOf(t, storeProto))+once, address)
			b.gateway = "  limits: {maxResponseBodyBytes: 1Ki}\n"
			n := newNode(t, b)
			for _, p := range n.pairs() {
				r := p.w.client(p.p).call(within(t), tc.path, unaryKind, nil, item("a", 0))
				rec := n.lastRecord()
				if tc.code == "" {
					if r.err != nil || !slices.Equal(r.msgs, []string{tc.want}) || rec.Status != 0 || rec.Code != "" {
						t.Errorf("the call in %s ended with %.300v, want %.300q; its access record has %d %q", p, r, tc.want, rec.Status, rec.Code)
					}
					continue
				}
				code, message := connect.CodeUnavailable, titled(tc.code)
				if tc.code == "RZ-UP-010" {
					code = connect.CodeResourceExhausted
				}
				if tc.detail != "" {
					message += ": " + tc.detail
				}
				if r.code != code || r.message != message || rec.Status != int(code) || rec.Code != tc.code {
					t.Errorf("the call in %s ended with %v, want %v %q; its access record has %d %q", p, r, code, message, rec.Status, rec.Code)
				}
			}
			if used := n.budget.Used(); used != 0 {
				t.Errorf("%d bytes are charged after the last call", used)
			}
		})
	}
}

// answered is the message of the status of a call that a response of the API with the
// HTTP status ended, whose body says nothing.
func answered(status int) string {
	return fmt.Sprintf("the Upstream answered with HTTP status %d", status)
}

// TestReverseStatuses: any other response ends the call with the gRPC status of its HTTP
// status, by the table of docs/architecture/07-multi-protocol.md "Status mapping", and
// with nothing of its body.
func TestReverseStatuses(t *testing.T) {
	var status int
	n := newNode(t, calls(t, "", api(t, func(w http.ResponseWriter, r *http.Request) {
		if _, err := fmt.Sscan(r.Header.Get("Want"), &status); err != nil {
			t.Error(err)
		}
		w.Header().Set("Shop", "north")
		answers(status, http.Header{"Content-Type": {"text/html"}, "Location": {"/v1/items/ink"}}, "<html>")(w, r)
	})))
	codes := map[int]transcode.Code{
		300: transcode.Unknown, 302: transcode.Unknown, 400: transcode.InvalidArgument, 401: transcode.Unauthenticated, 402: transcode.Unknown,
		403: transcode.PermissionDenied, 404: transcode.NotFound, 405: transcode.Unknown, 408: transcode.DeadlineExceeded, 409: transcode.Aborted,
		412: transcode.FailedPrecondition, 413: transcode.ResourceExhausted, 415: transcode.Unknown, 416: transcode.OutOfRange, 418: transcode.Unknown,
		422: transcode.InvalidArgument, 429: transcode.ResourceExhausted, 499: transcode.Canceled, 500: transcode.Internal, 501: transcode.Unimplemented,
		502: transcode.Unavailable, 503: transcode.Unavailable, 504: transcode.DeadlineExceeded, 505: transcode.Unknown, 304: transcode.Unknown,
	}
	for _, p := range n.pairs() {
		for status, code := range codes {
			t.Run(fmt.Sprintf("%d in %s", status, p), func(t *testing.T) {
				r := p.w.client(p.p).call(within(t), storeGet, unaryKind, http.Header{"Want": {fmt.Sprint(status)}}, item("pen", 0))
				if r.code != connect.Code(code) || r.message != answered(status) || len(r.details) > 0 || r.trailer.Get("Shop") != "north" {
					t.Errorf("the call ended with %v, want %v %q and the fields of the API", r, code, answered(status))
				}
				// The definition says that Get has no side effects, so the default of retryOn
				// repeats it after a 503, and after no other status.
				attempts := 1
				if status == http.StatusServiceUnavailable {
					attempts = 2
				}
				if rec := n.lastRecord(); rec.Status != int(code) || rec.Code != "" || rec.Attempts != attempts {
					t.Errorf("the access record has the status %d, the code %q and %d attempts, want %d attempts", rec.Status, rec.Code, rec.Attempts, attempts)
				}
			})
		}
	}
}

// TestReverseErrors: a failed response whose body is a google.rpc.Status in JSON, on its
// own or as the member error, ends the call with that when its code has the HTTP status of
// the response. Any other body, or one that cannot be read, says nothing
// (docs/architecture/07-multi-protocol.md "Reverse transcoding").
func TestReverseErrors(t *testing.T) {
	const duration = `{"@type":"type.googleapis.com/google.protobuf.Duration","value":"1.500s"}`
	broken := api(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", mediaJSON)
		w.Header().Set("Content-Length", "1000")
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"code":5,"message":"no such item"}`)
	})
	json := http.Header{"Content-Type": {mediaJSON}}
	for _, tc := range []struct {
		name    string
		status  int
		header  http.Header
		body    string
		address string
		code    transcode.Code
		message string
		// details are the types of the details with their values.
		details []string
	}{
		{
			name: "a status", status: 404, header: json, body: `{"code":5,"message":"kein St\u00fcck: 100%","details":[` + duration + `,{"@type":"type.googleapis.com/shop.v1.Item","name":"pen"}]}`,
			code: transcode.NotFound, message: "kein St\u00fcck: 100%", details: []string{"google.protobuf.Duration", "\x08\x01\x10\x80\xca\xb5\xee\x01", "shop.v1.Item", item("pen", 0)},
		},
		{
			name: "the member error", status: 409, header: http.Header{"Content-Type": {"application/json; charset=utf-8"}},
			body: `{"error":{"code":409,"message":"there is one","status":"ALREADY_EXISTS","details":[` + duration + `]}}`,
			code: transcode.AlreadyExists, message: "there is one", details: []string{"google.protobuf.Duration", "\x08\x01\x10\x80\xca\xb5\xee\x01"},
		},
		{name: "a status without a message", status: 500, header: json, body: `{"code":15}`, code: transcode.DataLoss},
		{name: "a detail of a type that nobody has", status: 404, header: json, body: `{"code":5,"message":"no","details":[{"@type":"a.b/c.D","x":1},` + duration + `]}`, code: transcode.NotFound, message: "no", details: []string{"google.protobuf.Duration", "\x08\x01\x10\x80\xca\xb5\xee\x01"}},
		{name: "a code of another HTTP status", status: 404, header: json, body: `{"code":7,"message":"no"}`, code: transcode.NotFound, message: answered(404)},
		{name: "a status of its own", status: 400, header: json, body: `{"code":3,"message":"no","hint":"a"}`, code: transcode.InvalidArgument, message: answered(400)},
		{name: "no JSON", status: 503, header: json, body: `{"code":14,`, code: transcode.Unavailable, message: answered(503)},
		{name: "another content type", status: 404, header: http.Header{"Content-Type": {"text/plain"}}, body: `{"code":5,"message":"no"}`, code: transcode.NotFound, message: answered(404)},
		{name: "a coding", status: 404, header: http.Header{"Content-Type": {mediaJSON}, "Content-Encoding": {"gzip"}}, body: gzipped(t, `{"code":5,"message":"no"}`), code: transcode.NotFound, message: answered(404)},
		{name: "no body", status: 404, header: json, code: transcode.NotFound, message: answered(404)},
		{name: "a body over the limit", status: 404, header: json, body: `{"code":5,"message":"` + strings.Repeat("x", 1<<10) + `"}`, code: transcode.NotFound, message: answered(404)},
		{name: "a body that breaks off", status: 404, address: broken, code: transcode.NotFound, message: answered(404)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			address := tc.address
			if address == "" {
				address = api(t, answers(tc.status, tc.header, tc.body))
			}
			b := calls(t, "", address)
			b.gateway = "  limits: {maxResponseBodyBytes: 1Ki}\n"
			n := newNode(t, b)
			for _, p := range n.pairs() {
				r := p.w.client(p.p).call(within(t), storeGet, unaryKind, nil, item("pen", 0))
				var details []string
				for _, d := range r.details {
					details = append(details, d.Type(), string(d.Bytes()))
				}
				if r.code != connect.Code(tc.code) || r.message != tc.message || !slices.Equal(details, tc.details) {
					t.Errorf("the call in %s ended with %v and the details %q, want %v %q with %q", p, r, details, tc.code, tc.message, tc.details)
				}
				if rec := n.lastRecord(); rec.Status != int(tc.code) || rec.Code != "" {
					t.Errorf("the access record has the status %d and the code %q", rec.Status, rec.Code)
				}
			}
			if used := n.budget.Used(); used != 0 {
				t.Errorf("%d bytes are charged after the last call", used)
			}
		})
	}
}

// TestReverseUncallable: a call that has no request of the API ends without one, once the
// auth Policies let it pass: a method that no rule describes, that the descriptors do not
// have or that streams, and a message that no rule of its method carries
// (docs/architecture/07-multi-protocol.md "Reverse transcoding").
func TestReverseUncallable(t *testing.T) {
	var got notes
	address := api(t, func(_ http.ResponseWriter, r *http.Request) { got.request(t, r) })
	n := newNode(t, calls(t, attached("rule"), address).with(policyDoc("rule", "authz.cel", `{rule: '!("deny" in request.headers)'}`, "")))
	for _, tc := range []struct {
		name, path, message string
		kind                connect.StreamType
		code                connect.Code
		text                string
	}{
		{name: "a method without a rule", path: storeCount, code: connect.CodeUnimplemented, text: titled("RZ-RT-001") + ": the method has no HTTP request that the call could be"},
		{name: "a method that streams", path: storeWatch, kind: connect.StreamTypeServer, code: connect.CodeUnimplemented, text: titled("RZ-RT-001") + ": " + transcode.ErrStreams.Error()},
		{name: "a method that no descriptor has", path: "/shop.v1.Store/New", code: connect.CodeUnimplemented, text: titled("RZ-RT-001") + ": the descriptors do not have the method"},
		{
			name: "a value that no path holds", path: storeGet, message: item("", 7), code: connect.CodeInvalidArgument,
			text: titled("RZ-RT-029") + `: field "name" has a value that the path template of the request does not take`,
		},
		{
			name: "a field that no query holds", path: storeGet, message: item("pen", 0) + parts(item("cap", 0)), code: connect.CodeInvalidArgument,
			text: titled("RZ-RT-029") + `: field "parts" is a map or a list of messages, which no query carries`,
		},
		{
			name: "a path that is too long", path: storeGet, message: item(strings.Repeat("p", 9<<10), 0), code: connect.CodeInvalidArgument,
			text: titled("RZ-RT-029") + `: field "name" has a value that the path template of the request does not take`,
		},
		{name: "no message", path: storeGet, message: "\x0a\x7f", code: connect.CodeInvalidArgument, text: titled("RZ-RT-029") + ": the message ends inside a record at byte 0"},
	} {
		for _, p := range n.pairs() {
			t.Run(tc.name+" in "+p.String(), func(t *testing.T) {
				r := p.w.client(p.p).call(within(t), tc.path, tc.kind, nil, tc.message)
				if r.code != tc.code || r.message != tc.text {
					t.Errorf("the call ended with %v, want %v %q", r, tc.code, tc.text)
				}
				r = p.w.client(p.p).call(within(t), tc.path, tc.kind, http.Header{"Deny": {"me"}}, tc.message)
				if r.code != connect.CodePermissionDenied || r.message != titled("RZ-AUTH-010") {
					t.Errorf("a call that a Policy refuses ended with %v, want PERMISSION_DENIED %q", r, titled("RZ-AUTH-010"))
				}
			})
		}
	}
	if g := got.take(); len(g) > 0 {
		t.Errorf("the API got %q, want nothing", g)
	}
}

// TestReverseMetadata: the metadata of a call are the header fields of the request that
// it becomes, with the user agent of the client and with what the Node takes of a
// response: whole, in no coding and in the charset that the API gives without being
// asked. Nothing is there that a protocol says of the call itself. The header section and
// the trailer section of the response are the metadata of the answer
// (docs/architecture/07-multi-protocol.md "Metadata and status").
func TestReverseMetadata(t *testing.T) {
	got := make(chan http.Header, 1)
	n := newNode(t, calls(t, "", api(t, func(w http.ResponseWriter, r *http.Request) {
		h := r.Header.Clone()
		h["Content-Length"], h["Transfer-Encoding"] = []string{fmt.Sprint(r.ContentLength)}, r.TransferEncoding
		got <- h
		maps.Copy(w.Header(), http.Header{
			"Content-Type": {mediaJSON}, "Shop": {"north", "south"}, "Seal-Bin": {"AP8="}, "Etag": {`"v1"`}, "Content-Language": {"en"}, "Set-Cookie": {"a=b"},
			"Grpc-Status": {"5"}, "Grpc-Message": {"no"}, "Connect-Timeout-Ms": {"1"}, "X-Odd": {"\u00fc"}, "Trailer": {"Spent"},
		})
		if r.Header.Get("Fail") != "" {
			w.WriteHeader(http.StatusNotFound)
		}
		_, _ = io.WriteString(w, `{"name":"pen"}`)
		w.Header().Set("Spent", "3")
		w.Header().Set(http.TrailerPrefix+"Sum-Bin", "AQ==")
		w.Header().Set(http.TrailerPrefix+"Grpc-Status", "7")
	})))
	sent := http.Header{
		"X-Tenant": {"acme", "ruralz"}, "Ticket-Bin": {"AP8"}, "Authorization": {"Bearer t"}, "Cookie": {"a=b"}, "Accept-Language": {"en"},
		"Accept": {"text/plain"}, "User-Agent": {"shop-app/2"}, "Range": {"bytes=0-1"}, "If-Range": {`"v1"`}, "Accept-Charset": {"utf-16"}, "A-Im": {"vcdiff"},
	}
	for _, m := range []struct {
		path, message string
		// want are fields that are not the same for each method.
		want http.Header
	}{
		{storeSet, item("pen", 7), http.Header{"Accept": {mediaJSON}, "Content-Type": {mediaJSON}, "Content-Length": {"13"}}},
		{storeGet, item("pen", 0), http.Header{"Accept": {mediaJSON}, "Content-Type": nil, "Content-Length": {"0"}}},
		{storeRead, item("pen", 0), http.Header{"Accept": nil, "Content-Type": nil, "Content-Length": {"0"}}},
		{storeWrite, item("pen", 0) + file(httpBody("a/b", "x")), http.Header{"Accept": {mediaJSON}, "Content-Type": {"a/b"}, "Content-Length": {"1"}}},
	} {
		for _, p := range n.pairs() {
			for _, fails := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s in %s fails %t", m.path, p, fails), func(t *testing.T) {
					md := sent.Clone()
					if fails {
						md.Set("Fail", "1")
					}
					ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
					defer cancel()
					r := p.w.client(p.p, connect.WithSendGzip()).call(ctx, m.path, unaryKind, md, m.message)
					h := <-got
					want := http.Header{
						"X-Tenant": {"acme", "ruralz"}, "Ticket-Bin": {"AP8"}, "Authorization": {"Bearer t"}, "Cookie": {"a=b"}, "Accept-Language": {"en"},
						"User-Agent": {"shop-app/2"}, "Accept-Encoding": {"identity"}, "Range": nil, "If-Range": nil, "Accept-Charset": nil, "A-Im": nil,
						"Te": nil, "Content-Encoding": nil, "Transfer-Encoding": nil,
						"Grpc-Timeout": nil, "Grpc-Encoding": nil, "Grpc-Accept-Encoding": nil, "X-Grpc-Web": nil, "X-User-Agent": nil,
						"Connect-Protocol-Version": nil, "Connect-Timeout-Ms": nil,
					}
					maps.Copy(want, m.want)
					for name, want := range want {
						if !slices.Equal(h[name], want) {
							t.Errorf("the API got %s: %q, want %q", name, h[name], want)
						}
					}
					header, trailer := r.header, r.trailer
					if fails {
						if r.code != connect.CodeNotFound {
							t.Fatalf("the call ended with %v, want NOT_FOUND", r)
						}
						// A client has both sections in one.
						header = r.trailer
					} else if r.err != nil {
						t.Fatalf("the call ended with %v", r)
					}
					for name, want := range map[string][]string{
						"Shop": {"north", "south"}, "Seal-Bin": {"AP8"}, "Etag": {`"v1"`}, "Content-Language": {"en"}, "Set-Cookie": {"a=b"},
						"Connect-Timeout-Ms": nil, "X-Odd": nil,
					} {
						if !slices.Equal(header[name], want) {
							t.Errorf("the client got %s: %q, want %q", name, header[name], want)
						}
					}
					for name, want := range map[string][]string{"Spent": {"3"}, "Sum-Bin": {"AQ"}} {
						if !slices.Equal(trailer[name], want) {
							t.Errorf("the client got %s: %q in the trailing metadata, want %q", name, trailer[name], want)
						}
					}
				})
			}
		}
	}
}

// TestReverseDeadline: the time of a call is that of the request that it becomes: that of
// its client, or that of the Route. An answer that comes later is too late.
func TestReverseDeadline(t *testing.T) {
	var asked atomic.Int64
	address := api(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		asked.Add(1)
		<-r.Context().Done()
		answers(http.StatusOK, http.Header{"Content-Type": {mediaJSON}}, "{}")(w, r)
	})
	b := calls(t, "  timeout: 10s\n", address)
	// With no retry to keep time for, the one attempt has all of it.
	b.docs[0] = apiDoc("api", described(storeOf(t, storeProto))+"  retries: {attempts: 0}\n", address)
	n := newNode(t, b)
	for _, limit := range []time.Duration{0, 3 * time.Second} {
		for _, p := range n.pairs() {
			t.Run(fmt.Sprintf("%v in %s", limit, p), func(t *testing.T) {
				before, done := asked.Load(), make(chan *answer, 1)
				h, passes := http.Header{}, 10*time.Second
				if limit > 0 {
					passes = limit
					if p.p == connectRPC {
						h.Set("Connect-Timeout-Ms", "3000")
					} else {
						h.Set("Grpc-Timeout", "3S")
					}
				}
				msg := item("pen", 0)
				if p.p != connectRPC {
					msg = enveloped(0, msg)
				}
				go func() { done <- p.w.post(t, storeAdd, p.p.media("proto", true), msg, h) }()
				n.eventually("the API to have the request", func() bool { return asked.Load() > before })
				n.clk.Advance(passes - time.Millisecond)
				select {
				case a := <-done:
					t.Fatalf("the call ended with %+v before its deadline", a)
				default:
				}
				n.clk.Advance(time.Millisecond)
				if code, message, _ := (<-done).ended(t, p.p, true); code != connect.CodeDeadlineExceeded || message != titled("RZ-UP-003") {
					t.Errorf("the call ended with %v %q, want DEADLINE_EXCEEDED %q", code, message, titled("RZ-UP-003"))
				}
			})
		}
	}
}

// TestReverseLimits: a call may have limits.maxRequestBodyBytes as a message and as the
// request that it becomes. One byte more ends it with RZ-RT-003.
func TestReverseLimits(t *testing.T) {
	const limit = 2000
	var size atomic.Int64
	b := calls(t, "", api(t, func(_ http.ResponseWriter, r *http.Request) {
		n, _ := io.Copy(io.Discard, r.Body)
		size.Store(n)
	}))
	b.gateway = fmt.Sprintf("  limits: {maxRequestBodyBytes: %d}\n", limit)
	n := newNode(t, b)
	name := func(c int) string { return strings.Repeat("n", c) }
	for _, tc := range []struct {
		name, path, message string
		// length is that of the body that the API gets, -1 for no request.
		length int
		detail string
	}{
		{"a message at the limit", storeWrite, item("a", 0) + file(httpBody("", name(limit-9))), limit - 9, ""},
		{"a message over the limit", storeWrite, item("a", 0) + file(httpBody("", name(limit-8))), -1, ""},
		{"a request at the limit", storeAdd, item(name(limit-11), 0), limit, ""},
		{"a request over the limit", storeAdd, item(name(limit-10), 0), -1, ": the message is over the limit when it is converted at byte 0"},
		{"a message whose JSON is over the limit", storeAdd, item(strings.Repeat("\x01", limit/3), 0), -1, `: field "name" is over the limit when it is converted at byte 3`},
	} {
		for _, p := range n.pairs() {
			t.Run(tc.name+" in "+p.String(), func(t *testing.T) {
				size.Store(-1)
				r := p.w.client(p.p).call(within(t), tc.path, unaryKind, nil, tc.message)
				if got := int(size.Load()); got != tc.length {
					t.Errorf("the API got a body of %d bytes, want %d", got, tc.length)
				}
				if tc.length >= 0 {
					if r.err != nil {
						t.Errorf("the call ended with %v", r)
					}
					return
				}
				if want := titled("RZ-RT-003") + tc.detail; r.code != connect.CodeResourceExhausted || r.message != want {
					t.Errorf("the call ended with %v, want RESOURCE_EXHAUSTED %q", r, want)
				}
			})
		}
	}
}

// TestReverseHotReload: a call that is under way when the descriptors of its Upstream
// change ends with the rules and the types that it began with, and the ones after the
// change have the new ones
// (docs/architecture/03-data-plane.md "Why no in-flight request is dropped").
func TestReverseHotReload(t *testing.T) {
	var got notes
	var asked atomic.Int64
	replies := make(chan struct{})
	address := api(t, func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		if r.Header.Get("Wait") != "" {
			<-replies
		} else {
			got.request(t, r)
		}
		answers(http.StatusOK, http.Header{"Content-Type": {mediaJSON}}, `{"name":"ink","count":7,"amount":8}`)(w, r)
	})
	n := newNode(t, calls(t, "", address))
	pairs := n.pairs()
	running := make(chan *reply, len(pairs))
	for _, p := range pairs {
		go func() {
			running <- p.w.client(p.p).json().call(within(t), storeGet, unaryKind, http.Header{"Wait": {"1"}}, `{"name":"pen"}`)
		}()
	}
	n.eventually("the API to have the requests", func() bool { return asked.Load() == int64(len(pairs)) })

	set := storeOf(t, strings.NewReplacer("/v1/items", "/v1/goods", "count", "amount").Replace(storeProto))
	n.load(bundle{
		docs:  []string{apiDoc("api", described(set), address), restRoute("calls", "{grpc: {service: shop.v1.Store}}", "api", "")},
		files: map[string][]byte{shopFile: set},
	})
	for _, p := range pairs {
		r := p.w.client(p.p).json().call(within(t), storeGet, unaryKind, nil, `{"name":"pen"}`)
		if want := `{"name":"ink","amount":"8"}`; r.err != nil || !slices.Equal(r.msgs, []string{want}) {
			t.Errorf("a call after the change in %s ended with %v, want %s", p, r, want)
		}
		if g, want := got.take(), []string{"GET /v1/goods/pen", "", ""}; !slices.Equal(g, want) {
			t.Errorf("the API got %q after the change, want %q", g, want)
		}
	}
	close(replies)
	for range pairs {
		if r, want := <-running, `{"name":"ink","count":"7"}`; r.err != nil || !slices.Equal(r.msgs, []string{want}) {
			t.Errorf("a call that was under way ended with %v, want %s", r, want)
		}
	}
}

// TestReverseUpstreams: a call may go to any Upstream of its Route, so the Route serves
// the methods that each of them declares unary. The request is the one that the rules of
// the picked Upstream say, and an Any may have a type of any of them
// (docs/architecture/07-multi-protocol.md "Method types, retries and balancing").
func TestReverseUpstreams(t *testing.T) {
	var got notes
	const color = `{"name":"pen","extra":{"@type":"type.googleapis.com/shop.v1.Color","of":"red"}}`
	echo := func(name string) string {
		return api(t, func(w http.ResponseWriter, r *http.Request) {
			b, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
			}
			got.add(name + " " + r.Method + " " + r.RequestURI + " " + string(b))
			answers(http.StatusOK, http.Header{"Content-Type": {mediaJSON}}, color)(w, r)
		})
	}
	set, other := storeOf(t, storeProto), storeOf(t, otherProto)
	n := newNode(t, bundle{
		docs: []string{
			apiDoc("one", described(set), echo("one")), apiDoc("two", pinnedAs("other.pb", other), echo("two")),
			doc("Route", "calls", "  match: {grpc: {service: shop.v1.Store}}\n  upstreams: [{name: one, weight: 1}, {name: two, weight: 1}]\n"),
		},
		files: map[string][]byte{shopFile: set, "other.pb": other},
	})
	c := n.plain(2).client(nativeGRPC).json()
	for _, tc := range []struct {
		path, message string
		one, two      string
	}{
		{storeGet, `{"name":"pen"}`, "one GET /v1/items/pen ", "two GET /v2/items/pen "},
		{storeAdd, color, "one POST /v1/items " + color, "two POST /v2/items " + color},
	} {
		t.Run(tc.path, func(t *testing.T) {
			seen := map[string]bool{}
			n.eventually("both Upstreams to have a call", func() bool {
				if r := c.call(within(t), tc.path, unaryKind, nil, tc.message); r.err != nil || !slices.Equal(r.msgs, []string{color}) {
					t.Fatalf("the call ended with %v, want %s", r, color)
				}
				for _, g := range got.take() {
					if g != tc.one && g != tc.two {
						t.Fatalf("an Upstream got %q, want %q or %q", g, tc.one, tc.two)
					}
					seen[g] = true
				}
				return len(seen) == 2
			})
		})
	}
	for path, text := range map[string]string{
		storeSet: titled("RZ-RT-001") + ": a JSON call needs descriptors of its method",
		storeTry: titled("RZ-RT-001") + ": " + transcode.ErrStreams.Error(),
	} {
		if r := c.call(within(t), path, unaryKind, nil, `{"name":"pen"}`); r.code != connect.CodeUnimplemented || r.message != text {
			t.Errorf("a call of %s, which the second Upstream has not or as a stream, ended with %v, want UNIMPLEMENTED %q", path, r, text)
		}
	}
}

// TestReverseMemory: the request that a call becomes and the message that a response
// becomes are charged to limits.maxBufferedBytes before they are built, beside what they
// are made of, and nothing else is. Without room for one the call ends with RZ-RT-004,
// but for the body of a failed response, without which the HTTP status still says why.
func TestReverseMemory(t *testing.T) {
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
	var behind, held, asked atomic.Int64
	n = newNode(t, calls(t, "", api(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		asked.Add(1)
		held.Store(n.budget.Used() / body.Increment)
		room(behind.Load())
		status, text := http.StatusOK, "{}"
		switch r.Method {
		case http.MethodGet:
			text = `{"name":"` + name + `"}`
		case http.MethodDelete:
			status, text = http.StatusNotFound, `{"code":5,"message":"no such item"}`
		}
		answers(status, http.Header{"Content-Type": {mediaJSON}}, text)(w, r)
	})))
	for _, tc := range []struct {
		name, path, message string
		// ahead and behind are what the budget has until the API has the request, and
		// from then on, -1 for everything. held is what is charged when it has it.
		ahead, behind, held int64
		code                connect.Code
		text                string
	}{
		{"a call without room for its request", storeAdd, item(name, 0), 3, -1, 0, connect.CodeUnavailable, titled("RZ-RT-004")},
		{"a call with room for both", storeAdd, item(name, 0), 4, -1, 4, 0, ""},
		{"a call without room for a smaller copy of its request", storeAdd, item(name, 0), 5, -1, 5, 0, ""},
		{"a call with room for a smaller copy of its request", storeAdd, item(name, 0), 6, -1, 4, 0, ""},
		{"a call without room for a short request", storeGet, item("pen", 0), 1, -1, 0, connect.CodeUnavailable, titled("RZ-RT-004")},
		{"a call with room for a short request", storeGet, item("pen", 0), 2, -1, 2, 0, ""},
		{"a response without room for its message", storeGet, item("pen", 0), -1, 6, 2, connect.CodeUnavailable, titled("RZ-RT-004")},
		{"a response with room for both", storeGet, item("pen", 0), -1, 7, 2, 0, ""},
		{"a status without room for its message", storeDrop, item("pen", 0), -1, 2, 2, connect.CodeNotFound, answered(404)},
		{"a status with room", storeDrop, item("pen", 0), -1, 3, 2, connect.CodeNotFound, "no such item"},
		{"a status with all the room there is", storeDrop, item("pen", 0), -1, -1, 2, connect.CodeNotFound, "no such item"},
	} {
		for _, p := range n.pairs() {
			t.Run(tc.name+" in "+p.String(), func(t *testing.T) {
				before, want := asked.Load(), int64(1)
				if tc.held == 0 {
					want = 0
				}
				held.Store(0)
				behind.Store(tc.behind)
				room(tc.ahead)
				defer room(-1)
				r := p.w.client(p.p).call(within(t), tc.path, unaryKind, nil, tc.message)
				if r.code != tc.code || r.message != tc.text || asked.Load() != before+want {
					t.Errorf("the call ended with %.300v after %d requests of the API, want %v %q after %d", r, asked.Load()-before, tc.code, tc.text, want)
				}
				if got := held.Load(); got != tc.held {
					t.Errorf("%d increments are charged while the API has the request, want %d", got, tc.held)
				}
				n.lastRecord()
				if used := n.budget.Used(); used != 0 {
					t.Errorf("%d bytes are charged after the call", used)
				}
			})
		}
	}
}
