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

// jsonAnswer returns an answer of an API with the status and the JSON text body.
func jsonAnswer(status int, body string) given {
	return given{status: status, header: http.Header{"Content-Type": {"application/json"}}, body: body}
}

// caseCallsOfAPI checks the calls of every client over every version of HTTP to an API
// over every version that an Upstream can have. The API gets the request that the rule of
// the method says, with the metadata as header fields and nothing in which gRPC or Connect
// says something of a call, and its response is the reply: a member that the descriptors
// lack is left out, and the fields around it are the metadata of the answer.
func caseCallsOfAPI(t *testing.T, g *callNode) {
	raw := base64.RawStdEncoding.EncodeToString([]byte(binaryOne))
	eachCall(t, protos(), func(t *testing.T, p proto, by speaker) {
		for _, u := range servedUpstreams() {
			for _, m := range []struct {
				method, msg    string
				json           bool
				verb, uri      string
				media          []string
				body, response string
				want           string
			}{
				{
					method: mGet, msg: tagged(tagged(item("a/b", 2), "red ink"), "&"), verb: http.MethodGet, uri: "/items/a%2Fb?count=2&tags=red%20ink&tags=%26",
					response: `{"name":"a/b","count":3,"color":"red"}`, want: item("a/b", 3),
				},
				{
					method: mPut, msg: strange(item("pen", 2)), verb: http.MethodPut, uri: "/items/pen", media: []string{"application/json"}, body: `{"count":"2"}`,
					response: `{"tags":["a"]}`, want: tagged("", "a"),
				},
				{
					method: mPut, msg: `{"count": 2, "blob": "_w"}`, json: true, verb: http.MethodPost, uri: "/items", media: []string{"application/json"}, body: `{"count":"2","blob":"/w=="}`,
					response: ` {"count": "3"} `, want: `{"count":"3"}`,
				},
			} {
				id := g.origin.newCase()
				a := jsonAnswer(http.StatusOK, m.response)
				a.header[http.CanonicalHeaderKey(leadName)] = []string{"one", "two"}
				a.header[http.CanonicalHeaderKey(leadName+binaryTag)] = []string{raw}
				a.trailer = http.Header{http.CanonicalHeaderKey(tailName): {"three", "four"}, http.CanonicalHeaderKey(tailName + binaryTag): {raw}}
				g.origin.answers(id, a)
				c := rpc{by: by, service: overUp(u), method: m.method, header: asCase(id), msgs: []string{m.msg}, json: m.json, gzip: true}
				c = c.with([2]string{"X-Text", "a, b"}, [2]string{"X-Text", "c"}, [2]string{"X-Raw-Bin", raw}, [2]string{"User-Agent", "shop-app/2"})
				o := g.invoke(t, p, c)
				c.wantReplies(t, o, []string{m.want})
				for _, f := range []struct {
					in   http.Header
					name string
					want []string
				}{
					{o.header, leadName, []string{"one", "two"}},
					{o.header, leadName + binaryTag, []string{raw}},
					{o.trailer, tailName, []string{"three", "four"}},
					{o.trailer, tailName + binaryTag, []string{raw}},
				} {
					if got := f.in.Values(f.name); !slices.Equal(got, f.want) {
						t.Errorf("%v: the client got %s: %q, want %q", c, f.name, got, f.want)
					}
				}
				s := g.origin.only(t, id)
				if s.Method != m.verb || s.RequestURI != apiPath(c.service)+m.uri || string(s.Body) != m.body {
					t.Errorf("%v: the API got %s %s with %q, want %s %s with %q", c, s.Method, s.RequestURI, s.Body, m.verb, m.uri, m.body)
				}
				for name, want := range map[string][]string{
					"X-Text": {"a, b", "c"}, "X-Raw-Bin": {raw}, "User-Agent": {"shop-app/2"}, "Content-Type": m.media,
					"Accept": {"application/json"}, "Accept-Encoding": {"identity"}, "Content-Encoding": nil, "Te": nil,
				} {
					if got := s.Header.Values(name); !slices.Equal(got, want) {
						t.Errorf("%v: the API got %s: %q, want %q", c, name, got, want)
					}
				}
				for name := range s.Header {
					if strings.HasPrefix(name, "Grpc-") || strings.HasPrefix(name, "Connect-") || strings.HasPrefix(name, "X-Grpc-") {
						t.Errorf("%v: the API got the field %s of a call", c, name)
					}
				}
			}
		}
	})
}

// caseAPIStatuses checks the responses of an API that end a call: one outside 2xx with
// the gRPC status of the table and a message that says nothing of its body, and one whose
// body is a status for its HTTP status, a google.rpc.Status or the object of AIP-193,
// with that.
func caseAPIStatuses(t *testing.T, g *callNode) {
	table := map[int]codes.Code{
		302: codes.Unknown, 400: codes.InvalidArgument, 401: codes.Unauthenticated, 403: codes.PermissionDenied, 404: codes.NotFound, 408: codes.DeadlineExceeded,
		409: codes.Aborted, 412: codes.FailedPrecondition, 413: codes.ResourceExhausted, 416: codes.OutOfRange, 418: codes.Unknown, 422: codes.InvalidArgument,
		429: codes.ResourceExhausted, 499: codes.Canceled, 500: codes.Internal, 501: codes.Unimplemented, 502: codes.Unavailable, 503: codes.Unavailable,
		504: codes.DeadlineExceeded,
	}
	eachCall(t, protos(), func(t *testing.T, p proto, by speaker) {
		// call returns how a call ends that the API answers with a.
		call := func(a given) *outcome {
			id := g.origin.newCase()
			g.origin.answers(id, a)
			o := g.invoke(t, p, rpc{by: by, service: overUp(upH1), method: mGet, header: asCase(id), msgs: []string{item("pen", 2)}})
			g.origin.only(t, id)
			return o
		}
		for status, code := range table {
			o := call(given{status: status, header: http.Header{"Content-Type": {"text/html"}}, body: "<html>"})
			if want := fmt.Sprintf("the Upstream answered with HTTP status %d", status); o.code != code || o.message != want || len(o.details) > 0 || len(o.msgs) > 0 {
				t.Errorf("%d in %v: the call ended with %v, want %v %q", status, by, o, code, want)
			}
		}
		for code, known := range connectCodes() {
			if code == int(codes.OK) {
				continue
			}
			name := strings.Replace(strings.ToUpper(known.name), "CANCELED", "CANCELLED", 1) //nolint:misspell // gRPC spells it with two letters l.
			for _, text := range []string{
				statusJSON(codes.Code(code)),
				fmt.Sprintf(`{"error":{"code":%d,"status":%q,%s}}`, known.status, name, failureJSON()),
			} {
				o := call(jsonAnswer(known.status, text))
				if want := []detail{{"google.protobuf.StringValue", "\x0a\x07" + failureDetail}}; int(o.code) != code || o.message != failureText || !slices.Equal(o.details, want) {
					t.Errorf("%s with %d in %v: the call ended with %v, want that status", text, known.status, by, o)
				}
			}
		}
		// A status that its HTTP status belies is none.
		if o := call(jsonAnswer(http.StatusNotFound, statusJSON(codes.Internal))); o.code != codes.NotFound || o.message == failureText {
			t.Errorf("the status INTERNAL with 404 in %v: the call ended with %v, want NOT_FOUND", by, o)
		}
	})
}

// caseAPIFiles checks a method that takes and gives a google.api.HttpBody: its data is the
// body of the request under its type, and the body of the response, whatever its type, the
// reply.
func caseAPIFiles(t *testing.T, g *callNode) {
	eachCall(t, protos(), func(t *testing.T, p proto, by speaker) {
		id := g.origin.newCase()
		g.origin.answers(id, given{status: http.StatusCreated, header: http.Header{"Content-Type": {"text/csv"}}, body: "a,b\n\xff"})
		c := rpc{by: by, service: overUp(upH1), method: mFile, header: asCase(id), msgs: []string{httpBody("image/png", "\x89PNG\x00\xff")}}
		c.wantReplies(t, g.invoke(t, p, c), []string{httpBody("text/csv", "a,b\n\xff")})
		s := g.origin.only(t, id)
		if s.Method != http.MethodPost || s.RequestURI != apiPath(c.service)+"/files" || string(s.Body) != "\x89PNG\x00\xff" || s.Header.Get("Content-Type") != "image/png" || s.Header["Accept"] != nil {
			t.Errorf("%v: the API got %s %s with %q and %v, want the file under its type", c, s.Method, s.RequestURI, s.Body, s.Header)
		}
	})
}

// caseAPIRefusals checks the calls that end at the Node: those of which there is no
// request, before the API hears of them, and those whose response is no reply. A message
// may have limits.maxRequestBodyBytes as its request.
func caseAPIRefusals(t *testing.T, g *callNode) {
	// As JSON the bytes of a message are a third longer.
	large := string(protowire.AppendString(protowire.AppendTag(nil, 3, protowire.BytesType), strings.Repeat("\xff", 3*callLimit/4)))
	eachCall(t, protos(), func(t *testing.T, p proto, by speaker) {
		for _, m := range []struct {
			name, method, msg string
			// answer is that of the API, which gets no request without one.
			answer     *given
			code       codes.Code
			rz, detail string
		}{
			{name: "a method without a rule", method: mCount, code: codes.Unimplemented, rz: "RZ-RT-001", detail: "the method has no HTTP request that the call could be"},
			{name: "a method that streams", method: mWatch, code: codes.Unimplemented, rz: "RZ-RT-001", detail: "the method streams, and only a unary call has an HTTP form"},
			{name: "a value that no path holds", method: mGet, msg: counted(2), code: codes.InvalidArgument, rz: "RZ-RT-029", detail: `field "name" has a value that the path template of the request does not take`},
			{name: "a field that no query holds", method: mGet, msg: named("pen") + "\x2a\x00", code: codes.InvalidArgument, rz: "RZ-RT-029", detail: `field "parts" is a map or a list of messages, which no query carries`},
			{name: "bytes that are no message", method: mPut, msg: "\x0a\x7f", code: codes.InvalidArgument, rz: "RZ-RT-029", detail: "the message ends inside a record at byte 0"},
			{name: "a request over the limit", method: mPut, msg: large, code: codes.ResourceExhausted, rz: "RZ-RT-003"},
			{name: "a reply that is no JSON", method: mPut, answer: new(jsonAnswer(200, `{"count":`)), code: codes.Unavailable, rz: "RZ-UP-004", detail: "the JSON text is not strict JSON: unexpected end of input at byte 9"},
			{name: "a reply that does not fit", method: mPut, answer: new(jsonAnswer(200, `{"count":"many"}`)), code: codes.Unavailable, rz: "RZ-UP-004", detail: `field "count" is no integer at byte 9`},
			{name: "a reply of another type", method: mPut, answer: &given{status: 200, header: http.Header{"Content-Type": {"text/html"}}, body: "<html>"}, code: codes.Unavailable, rz: "RZ-UP-004", detail: "the response has a body without one Content-Type of a JSON media type"},
			{name: "a reply over the limit", method: mPut, answer: new(jsonAnswer(200, `{"name":"`+strings.Repeat("l", callLimit)+`"}`)), code: codes.ResourceExhausted, rz: "RZ-UP-010"},
		} {
			t.Run(m.name, func(t *testing.T) {
				id := g.origin.newCase()
				requests := 0
				if m.answer != nil {
					g.origin.answers(id, *m.answer)
					requests = 1
				}
				c := rpc{by: by, service: overUp(upH1), method: m.method, header: asCase(id), msgs: []string{m.msg}}
				c.wantRefused(t, g.invoke(t, p, c), m.code, m.rz, m.detail)
				if n := len(g.origin.requests(id)); n != requests {
					t.Errorf("the API got %d requests, want %d", n, requests)
				}
			})
		}
	})
}

// caseMirroredCallsOfAPI checks the mirror of a Route whose calls become requests: the
// request that the API gets goes there over the transport of the mirror's Upstream, and
// the client has the reply of the API.
func caseMirroredCallsOfAPI(t *testing.T, g *callNode) {
	eachCall(t, protos(), func(t *testing.T, p proto, by speaker) {
		ctx, id := guard(t, exchangeGuard), g.origin.newCase()
		g.origin.answers(id, jsonAnswer(http.StatusOK, `{"count":3}`))
		c := rpc{by: by, service: sMirrored, method: mPut, header: asCase(id), msgs: []string{item("pen", 2)}}
		o := g.invoke(t, p, c)
		c.wantReplies(t, o, []string{counted(3)})
		if got := o.header.Get(originHeader); got != upH1.String() {
			t.Errorf("%v: the client has the reply of %q, want that of the API over %s", c, got, upH1)
		}
		rs, err := g.origin.waitRequests(ctx, id, 2)
		if err != nil {
			t.Fatal(err)
		}
		var over []upstream
		for _, s := range rs {
			if s.Method != http.MethodPut || s.RequestURI != apiPath(sMirrored)+"/items/pen" || string(s.Body) != `{"count":"2"}` || s.Header.Get("Content-Type") != "application/json" {
				t.Errorf("%v: the request over %s is %s %s with %q", c, s.Upstream, s.Method, s.RequestURI, s.Body)
			}
			over = append(over, s.Upstream)
		}
		if slices.Sort(over); !slices.Equal(over, []upstream{upH1, upH2}) {
			t.Errorf("%v: the requests came over %v, want one of the API and one of the mirror", c, over)
		}
	})
}

// caseAPIAborts checks that the end of one side reaches the other: a client that leaves
// ends the request that its call became, and an API that breaks its response off ends the
// call with UNAVAILABLE.
func caseAPIAborts(t *testing.T, g *callNode) {
	eachCall(t, protos(), func(t *testing.T, p proto, by speaker) {
		for _, u := range servedUpstreams() {
			ctx, id := guard(t, exchangeGuard), g.origin.newCase()
			g.origin.answers(id, given{status: http.StatusOK, held: true})
			c := rpc{by: by, service: overUp(u), method: mPut, header: asCase(id)}
			l := g.openCall(ctx, t, p, c)
			l.say(item("pen", 2))
			l.finish()
			if err := g.origin.waitHeld(ctx, id, 1); err != nil {
				t.Fatal(err)
			}
			l.leave()
			if err := g.origin.waitHeld(ctx, id, 0); err != nil {
				t.Errorf("%v: the request of the API outlived its client: %v", c, err)
			}

			c.header, c.msgs = asCase(g.origin.newCase()), []string{item("pen", 2)}
			a := jsonAnswer(http.StatusOK, `{"count":3`)
			a.cut = true
			g.origin.answers(c.header[0][1], a)
			c.wantRefused(t, g.invoke(t, p, c), codes.Unavailable, "RZ-UP-004", "")
		}
	})
}

// caseBothDirections checks that a request that a call became is that call again: a Route
// makes requests of the calls of sLoop, and their API is another Route of the same Node,
// which makes calls of the shop of them. The client has the message, the status with its
// details and the metadata of the shop as if it had called it.
func caseBothDirections(t *testing.T, g *callNode) {
	eachCall(t, protos(), func(t *testing.T, p proto, by speaker) {
		for _, m := range []struct{ method, msg string }{{mGet, tagged(item("a b/\u00fc", 2), "&")}, {mPut, item("pen", 1<<63-1)}, {mFile, httpBody("a/b", "\x00\xff")}} {
			id := g.shop.newCase()
			c := rpc{by: by, service: sLoop, method: m.method, header: asCase(id), msgs: []string{m.msg}}
			o := g.invoke(t, p, c)
			want := replies(m.method, c.msgs)
			switch m.method {
			case mPut:
				// The path holds the name, and a body stands ahead of it in the message.
				want = []string{tagged(counted(1<<63-1)+named("pen"), mPut)}
			case mFile:
				// A response has no place for a field that the descriptors do not declare.
				want = c.msgs
			}
			c.wantReplies(t, o, want)
			if got := binaryValue(t, o.trailer.Get(tailName+binaryTag)); got != binaryOne || !slices.Equal(o.header.Values(leadName), []string{"one", "two"}) {
				t.Errorf("%v: the client got the metadata %v and %v, want that of the shop", c, o.header, o.trailer)
			}
			if v := g.shop.only(t, id); v.Procedure != "/"+shopPackage+"."+sLoop+"/"+m.method {
				t.Errorf("%v: the shop got %s", c, v.Procedure)
			}
		}
		for code := range connectCodes() {
			if code == int(codes.OK) {
				continue
			}
			c := rpc{by: by, service: sLoop, method: mGet, header: asCase(g.shop.newCase(), doEnd+strconv.Itoa(code)), msgs: []string{named("pen")}}
			o := g.invoke(t, p, c)
			if want := []detail{{"google.protobuf.StringValue", "\x0a\x07" + failureDetail}}; int(o.code) != code || o.message != failureText || !slices.Equal(o.details, want) {
				t.Errorf("%v: the call ended with %v, want the status %d of the shop", c, o, code)
			}
		}
	})
}
