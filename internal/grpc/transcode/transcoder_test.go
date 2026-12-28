// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package transcode_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor/descriptortest"
	"github.com/ravindu-rev/ruralz/internal/grpc/httprule"
	"github.com/ravindu-rev/ruralz/internal/grpc/message"
	"github.com/ravindu-rev/ruralz/internal/grpc/transcode"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// forms is a service with a method of every sort that has no HTTP form, or
// has one in one direction only.
const forms = `
	service S {
		rpc Do(Request) returns (Request) { option (google.api.http) = { get: "/do/{name}" }; }
		rpc Client(stream Request) returns (Request) { option (google.api.http) = { post: "/client" body: "*" }; }
		rpc Server(Request) returns (stream Request) { option (google.api.http) = { get: "/server" }; }
		rpc Both(stream Request) returns (stream Request) { option (google.api.http) = { post: "/both" body: "*" }; }
		rpc Free(Request) returns (Request) { option (google.api.http) = { get: "/free/*/{name}" }; }
		rpc Bare(Request) returns (Request);
	}
	message Request { string name = 1; }`

// TestNewRefusesABrokenRule has a set of which one rule breaks the
// specification, which no Transcoder is made of.
func TestNewRefusesABrokenRule(t *testing.T) {
	set := descriptortest.Parse(t, descriptortest.Text(imports+`
		service S {
			rpc Good(Request) returns (Request) { option (google.api.http) = { get: "/a/{name}" }; }
			rpc Bad(Request) returns (Request) { option (google.api.http) = { get: "/b/{nobody}" }; }
		}
		message Request { string name = 1; }`))
	got, err := transcode.New(t.Context(), set)
	checkError(t, err, "RZ-CFG-061", `the google.api.http rule of method "t.S.Bad" binds the field "nobody" in the path, and message "t.Request" has no field "nobody"`)
	var e *httprule.Error
	if got != nil || !errors.As(err, &e) || e.Method != "t.S.Bad" {
		t.Errorf("New() = %v, %#v, want an error of the method t.S.Bad", got, err)
	}
}

// TestNewEnds stops with the context.
func TestNewEnds(t *testing.T) {
	set := descriptortest.Parse(t, descriptortest.Text(imports+forms))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got, err := transcode.New(ctx, set); got != nil || !errors.Is(err, context.Canceled) {
		t.Errorf("New() = %v, %v, want the error of the context", got, err)
	}
}

// TestSetWithoutRules has a Transcoder for calls whose messages are JSON.
func TestSetWithoutRules(t *testing.T) {
	set := descriptortest.Parse(t, descriptortest.Text(`syntax = "proto3"; package t; service S { rpc Do(M) returns (M); } message M { string a = 1; }`))
	tr, err := transcode.New(t.Context(), set)
	if err != nil || len(tr.Bindings()) != 0 {
		t.Fatalf("New() = %v, %v", tr, err)
	}
	if err := tr.CheckSend(set.Method("t.S", "Do")); !errors.Is(err, transcode.ErrNoRule) {
		t.Errorf("CheckSend() = %v, want %v", err, transcode.ErrNoRule)
	}
	text, err := tr.Codec().AppendJSON(nil, set.Message("t.M"), []byte("\x0a\x01x"), noLimit)
	if err != nil || string(text) != `{"a":"x"}` {
		t.Errorf("AppendJSON() = %s, %v", text, err)
	}
}

// binding returns the first rule of a method.
func (s *service) binding(tb testing.TB, method string) *httprule.Binding {
	tb.Helper()
	i := slices.IndexFunc(s.t.Bindings(), func(b *httprule.Binding) bool { return b.Method().Name() == method })
	if i < 0 {
		tb.Fatalf("method %s has no rule", method)
	}
	return s.t.Bindings()[i]
}

// TestCallsWithoutAForm refuses the calls of methods that stream, of methods
// that have no rule to be sent by, and by rules of another set, with an error
// that has no code.
func TestCallsWithoutAForm(t *testing.T) {
	s, other := newService(t, forms), newService(t, forms)
	check := func(name string, err, want error) {
		t.Helper()
		if _, coded := errcode.CodeOf(err); !errors.Is(err, want) || coded {
			t.Errorf("%s: the error is %v, want %v", name, err, want)
		}
	}
	for _, tt := range []struct {
		method string
		want   error
	}{
		{"Do", nil},
		{"Client", transcode.ErrStreams},
		{"Server", transcode.ErrStreams},
		{"Both", transcode.ErrStreams},
		{"Free", transcode.ErrNoRule},
		{"Bare", transcode.ErrNoRule},
	} {
		m := s.set.Method("t.S", tt.method)
		check("CheckSend of "+tt.method, s.t.CheckSend(m), tt.want)
		b, req, err := writeRequest(t, s.t, m, []byte("\x0a\x01a"), noLimit)
		check("WriteRequest of "+tt.method, err, tt.want)
		if (b == nil) != (tt.want != nil) || (req == nil) != (tt.want != nil) {
			t.Errorf("WriteRequest of %s = %v, %v, %v", tt.method, b, req, err)
		}
	}
	for _, tt := range []struct {
		name string
		b    *httprule.Binding
		path string
		want error
	}{
		{"a method that is sent", s.binding(t, "Do"), "/do/a", nil},
		{"a method with a wildcard outside a variable", s.binding(t, "Free"), "/free/x/a", nil},
		{"a method whose client streams", s.binding(t, "Client"), "/client", transcode.ErrStreams},
		{"a method whose server streams", s.binding(t, "Server"), "/server", transcode.ErrStreams},
		{"a method that streams both ways", s.binding(t, "Both"), "/both", transcode.ErrStreams},
		{"a rule of another set", other.binding(t, "Do"), "/do/a", transcode.ErrNoRule},
	} {
		_, err := readRequest(t, s.t, nil, tt.b, &transcode.Request{Method: "GET", Path: tt.path}, noLimit)
		check("ReadRequest of "+tt.name, err, tt.want)
		res, err := writeResponse(t, s.t, tt.b, nil, noLimit)
		check("WriteResponse of "+tt.name, err, tt.want)
		if (res == nil) != (tt.want != nil) {
			t.Errorf("WriteResponse of %s = %v, %v", tt.name, res, err)
		}
		for _, status := range []int{200, 500} {
			_, st, err := readResponse(t, s.t, nil, tt.b, &transcode.Response{Status: status}, noLimit)
			check(fmt.Sprintf("ReadResponse of %s with HTTP status %d", tt.name, status), err, tt.want)
			if (st != nil) != (tt.want == nil && status == 500) {
				t.Errorf("ReadResponse of %s with HTTP status %d = %+v", tt.name, status, st)
			}
		}
	}
}

// TestPathOfAnotherRule refuses a request whose path is none of the rule.
func TestPathOfAnotherRule(t *testing.T) {
	s := newService(t, forms)
	for _, path := range []string{"", "/", "/do", "/do/", "/do/a/b", "/free/x/a"} {
		_, err := readRequest(t, s.t, nil, s.binding(t, "Do"), &transcode.Request{Method: "GET", Path: path}, noLimit)
		checkError(t, err, "RZ-RT-029", "the path of the request is none of the rule of the method")
	}
}

// TestLimitOfAMessage gives a message exactly the bytes that it takes, and one
// less, whichever part of the request it is from.
func TestLimitOfAMessage(t *testing.T) {
	s := newService(t, refusing)
	for _, tt := range []struct{ name, line, body string }{
		{"a path", "GET /get/hello", ""},
		{"a parameter", "GET /get/a?left=hello", ""},
		{"a body", "POST /all/a", `{"left":"hello"}`},
		{"a field as the body", "POST /field/1", `{"text":"hello"}`},
		{"raw content", "POST /raw", "a/b\nhello"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			b, data, err := s.call(t, tt.line, tt.body)
			if err != nil {
				t.Fatal(err)
			}
			req := request(t, tt.line, tt.body)
			if got, err := readRequest(t, s.t, nil, b, req, len(data)); err != nil || !slices.Equal(got, data) {
				t.Errorf("with a limit of %d bytes: %x, %v, want %x", len(data), got, err, data)
			}
			_, err = readRequest(t, s.t, nil, b, req, len(data)-1)
			if code, _ := errcode.CodeOf(err); code != "RZ-RT-003" {
				t.Errorf("with a limit of %d bytes: %v, want an error under RZ-RT-003", len(data)-1, err)
			}
		})
	}
}

// TestTypesOfSeveralSets has the messages and the statuses of a Route to several
// Upstreams hold what any of their sets declares, by the first one that does.
func TestTypesOfSeveralSets(t *testing.T) {
	const holder = `
		service S { rpc Do(Holder) returns (Holder) { option (google.api.http) = { post: "/do" body: "*" }; } }
		message Holder { google.protobuf.Any any = 1; }`
	first := newService(t, holder+`message Both { string of_first = 1; }`)
	second := newService(t, holder+`message Both { string of_second = 1; } message Own { string name = 1; }`)
	both := first.t.With(second.set, first.set)
	b := first.binding(t, "Do")
	if got := both.Bindings(); len(got) != 1 || got[0] != b {
		t.Fatalf("the rules are %v, want those of the first set", got)
	}
	for _, tt := range []struct {
		name string
		t    *transcode.Transcoder
		any  string
		want string
	}{
		{"a type of the second set", both, `{"@type":"x/t.Own","name":"a"}`, `{"@type":"x/t.Own","name":"a"}`},
		{"a type of both", both, `{"@type":"x/t.Both","ofFirst":"a"}`, `{"@type":"x/t.Both","ofFirst":"a"}`},
		{"a type of the second set without it", first.t, `{"@type":"x/t.Own","value":"CgFh"}`, `{"@type":"x/t.Own","value":"CgFh"}`},
	} {
		data, err := readRequest(t, tt.t, nil, b, request(t, "POST /do", `{"any":`+tt.any+`}`), noLimit)
		if err != nil {
			t.Errorf("%s: ReadRequest() = %v", tt.name, err)
			continue
		}
		if res, err := writeResponse(t, tt.t, b, data, noLimit); err != nil || string(res.Body) != `{"any":`+tt.want+`}` {
			t.Errorf("%s: WriteResponse() = %+v, %v, want %s", tt.name, res, err, tt.want)
		}
		if text, err := tt.t.Codec().AppendJSON(nil, first.set.Message("t.Holder"), data, noLimit); err != nil || string(text) != `{"any":`+tt.want+`}` {
			t.Errorf("%s: the codec has %s, %v, want %s", tt.name, text, err, tt.want)
		}
	}
	status := &transcode.Status{Code: transcode.NotFound, Details: []transcode.Detail{
		{TypeURL: "x/t.Own", Value: []byte("\x0a\x01a")},
		{TypeURL: "x/google.rpc.ErrorInfo", Value: []byte("\x0a\x01R")},
	}}
	const want = `{"code":5,"details":[{"@type":"x/t.Own","name":"a"},{"@type":"x/google.rpc.ErrorInfo","reason":"R"}]}`
	res, whole := writeStatus(t, both, status, noLimit)
	if string(res.Body) != want || !whole {
		t.Errorf("WriteStatus() = %s, %v, want %s", res.Body, whole, want)
	}
	if _, back, err := readResponse(t, both, nil, b, res, noLimit); err != nil || !equalStatus(*back, *status) {
		t.Errorf("ReadResponse(%s) = %+v, %v, want %+v", res.Body, back, err, status)
	}
	if first.t.With() != first.t || first.t.With(first.set, first.set) != first.t {
		t.Error("With() of no other set makes another Transcoder")
	}
}

// TestCodesOfErrors puts the error of each kind under the code of a request
// and of a reply, and leaves alone what is no fault of either.
func TestCodesOfErrors(t *testing.T) {
	own := &transcode.Error{Msg: "m"}
	coded := errcode.Wrap("RZ-RT-004", own)
	for _, tt := range []struct {
		name           string
		err            error
		request, reply string
	}{
		{"no strict JSON", &message.Error{Kind: message.NotJSON}, "RZ-RT-028", "RZ-UP-004"},
		{"a value that does not fit", &message.Error{Kind: message.Mismatch}, "RZ-RT-029", "RZ-UP-004"},
		{"too large", &message.Error{Kind: message.TooLarge}, "RZ-RT-003", "RZ-UP-010"},
		{"no message", &message.Error{Kind: message.NotMessage}, "RZ-RT-029", "RZ-UP-004"},
		{"no JSON form", &message.Error{Kind: message.NoJSON}, "RZ-RT-029", "RZ-UP-004"},
		{"no request", &message.Error{Kind: message.NoRequest}, "RZ-RT-029", "RZ-UP-004"},
		{"an error of the package", own, "RZ-RT-029", "RZ-UP-004"},
		{"an error of the package inside another one", fmt.Errorf("call: %w", own), "RZ-RT-029", "RZ-UP-004"},
		{"a change of a Policy", &message.Error{Kind: message.Unplaced}, "", ""},
		{"an error with a code", coded, "RZ-RT-004", "RZ-RT-004"},
		{"a method that streams", transcode.ErrStreams, "", ""},
		{"the end of a context", context.Canceled, "", ""},
		{"no error", nil, "", ""},
	} {
		for direction, of := range map[string]struct {
			got  error
			want string
		}{
			"request": {transcode.RequestError(tt.err), tt.request},
			"reply":   {transcode.ReplyError(tt.err), tt.reply},
		} {
			if code, _ := errcode.CodeOf(of.got); code != of.want || !errors.Is(of.got, tt.err) {
				t.Errorf("%s: the error of a %s is %v, want the code %q", tt.name, direction, of.got, of.want)
			}
		}
	}
	if got := transcode.RequestError(coded); got != coded { //nolint:errorlint // The error comes back as it is.
		t.Errorf("RequestError(%v) = %v", coded, got)
	}
}

// TestOneTranscoderForAll has goroutines share a Transcoder, as the Routes with
// one descriptor set do.
func TestOneTranscoderForAll(t *testing.T) {
	s := newService(t, refusing)
	status := &transcode.Status{Code: transcode.NotFound, Message: "m", Details: []transcode.Detail{{TypeURL: "x/t.Inner", Value: []byte("\x08\x05")}}}
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			for n := range 50 {
				id := fmt.Sprintf("g%d-%d", i, n)
				b, data, err := s.call(t, "POST /all/"+id, `{"labels":{"k":"`+id+`"},"raw":{"data":"AA=="}}`)
				if err != nil {
					t.Error(err)
					return
				}
				_, req, err := writeRequest(t, s.t, b.Method(), data, noLimit)
				if err != nil || describe(req) != `POST /all/`+id+` application/json {"labels":{"k":"`+id+`"},"raw":{"data":"AA=="}}` {
					t.Errorf("WriteRequest() = %v, %v", req, err)
				}
				res, err := writeResponse(t, s.t, b, data, noLimit)
				if err != nil {
					t.Error(err)
					return
				}
				if back, _, err := readResponse(t, s.t, nil, b, res, noLimit); err != nil || !slices.Equal(back, data) {
					t.Errorf("ReadResponse(%s) = %x, %v, want %x", res.Body, back, err, data)
				}
				res, _ = writeStatus(t, s.t, status, noLimit)
				if _, back, err := readResponse(t, s.t, nil, b, res, noLimit); err != nil || !equalStatus(*back, *status) {
					t.Errorf("ReadResponse(%s) = %+v, %v", res.Body, back, err)
				}
			}
		})
	}
	wg.Wait()
}

// TestUnplacedChange leaves the error of an edit that a Policy is at fault for
// without a code, for the caller to put it under that of the Policy.
func TestUnplacedChange(t *testing.T) {
	s := newService(t, refusing)
	m := s.set.Message("t.Request")
	// The first element of the list has a field that the set does not declare.
	data := slices.Concat(embed(4, []byte("\x08\x01\xc0\x3e\x01")), embed(4, []byte("\x08\x02")))
	_, err := into(t, "WriteEdited", nil, func(to *jsonval.Buffer) error {
		return s.t.Codec().WriteEdited(to, m, data, []byte(`{"list":[{"id":"3"}]}`), noLimit)
	})
	var e *message.Error
	if !errors.As(err, &e) || e.Kind != message.Unplaced {
		t.Fatalf("WriteEdited() = %v, want an error of the kind Unplaced", err)
	}
	if _, coded := errcode.CodeOf(transcode.RequestError(err)); coded {
		t.Errorf("RequestError(%v) has a code", err)
	}
}

// TestLimitsOfTheSet makes a Transcoder of a set that was parsed with the
// limits of a Bundle, whose own types for the details of a status count toward
// none of them.
func TestLimitsOfTheSet(t *testing.T) {
	data := descriptortest.Encode(t, descriptortest.Files(t, descriptortest.Text(`syntax = "proto3"; package t; message M {}`)))
	set, err := descriptor.Parse(t.Context(), data, descriptor.Limits{Files: 1, Messages: 1, Fields: 1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := transcode.New(t.Context(), set); err != nil {
		t.Error(err)
	}
}
