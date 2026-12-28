// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package transcode_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/grpc/httprule"
	"github.com/ravindu-rev/ruralz/internal/grpc/transcode"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
)

// both is a service whose messages have a form in every part of a request and of a
// response.
const both = `
	service S {
		rpc Path(M) returns (M) { option (google.api.http) = { get: "/path/{name=**}" }; }
		rpc Tries(M) returns (M) { option (google.api.http) = {
			get: "/tries/{name=x/**}" additional_bindings { get: "/tries/{name=**}" } additional_bindings { post: "/tries" body: "*" }
		}; }
		rpc Query(M) returns (M) { option (google.api.http) = { get: "/query" }; }
		rpc All(M) returns (M) { option (google.api.http) = { post: "/all/{note}" body: "*" }; }
		rpc Part(M) returns (M) { option (google.api.http) = { post: "/part/{note}" body: "in" response_body: "in" }; }
		rpc Raw(M) returns (M) { option (google.api.http) = { post: "/raw/{note}" body: "raw" response_body: "raw" }; }
		rpc Whole(google.api.HttpBody) returns (google.api.HttpBody) { option (google.api.http) = { post: "/whole" body: "*" }; }
	}
	message M {
		string name = 1;
		string note = 2;
		repeated int32 numbers = 3;
		M in = 4;
		google.api.HttpBody raw = 5;
		bytes data = 6;
		google.protobuf.Any any = 7;
	}`

// conversions returns the ways of a request and of a response through a Transcoder, with
// about n bytes in each. Those of broken end one byte early or have a byte at their end
// that does not belong there.
func conversions(tb testing.TB, s *service, n int, broken bool) []allocs.Work {
	tb.Helper()
	repeat := strings.Repeat
	var all []allocs.Work
	add := func(name string, do func(b *allocs.Ledger) (any, int64, error)) {
		all = append(all, allocs.Work{Name: name, Do: do, Refused: broken})
	}
	writing := func(name string, write func(to *jsonval.Buffer) error) {
		add(name, func(b *allocs.Ledger) (any, int64, error) {
			var to jsonval.Buffer
			to.Reset(b, 0)
			defer to.Drop()
			if err := write(&to); err != nil {
				return nil, 0, err
			}
			return to.Take()
		})
	}
	end := ""
	if broken {
		end = "%"
	}
	for _, tt := range []struct{ name, line, body string }{
		{"a long path", "GET /path/" + repeat("a/", n/2) + "a", ""},
		{"a path of escapes", "GET /path/" + repeat("%2F", n/3) + "a", ""},
		{"many parameters", "GET /query?" + repeat("numbers=12345678&", n/16) + "name=a" + end, ""},
		{"a long parameter of escapes", "GET /query?name=" + repeat("%41+", n/4) + end, ""},
		{"a long parameter of base64", "GET /query?data=" + repeat("AAAA", n/4) + end, ""},
		{"a body", "POST /all/a", `{"numbers":[` + repeat("1,", n/2) + `1],"name":"` + repeat("x", n) + `"}`},
		{"a body of escapes", "POST /all/a", `{"name":"` + repeat(`\u00e9`, n/6) + `"}`},
		{"a field as the body", "POST /part/a?name=" + repeat("b", n/2), `{"name":"` + repeat("x", n) + `"}`},
		{"raw content", "POST /raw/a", "a/b\n" + repeat("x", n)},
		{"a message of raw content", "POST /whole", "a/b\n" + repeat("x", n)},
		{"no body where there is none", "GET /query", repeat(" ", n) + "{}"},
	} {
		req := request(tb, tt.line, tt.body)
		b, answer := s.table.Find(req.Method, req.Path)
		if answer != httprule.Found {
			tb.Fatalf("no rule has %.40s: %v", tt.line, answer)
		}
		if broken && len(req.Body) > 0 {
			req.Body = req.Body[:len(req.Body)-1]
		}
		writing("a request with "+tt.name, func(to *jsonval.Buffer) error { return s.t.ReadRequest(to, b, req, noLimit) })
	}
	for _, tt := range []struct{ name, method, typ, text string }{
		{"a long path", "Path", "M", `name: "` + repeat("a/", 3<<10) + `a"`},
		{"rules that are tried", "Tries", "M", `name: "` + repeat("a%", 1<<10) + `" data: "` + repeat("x", n) + `"`},
		{"many parameters", "Query", "M", repeat("numbers: 1 ", 6000)},
		{"a long parameter", "Query", "M", `name: "` + repeat("&", 21000) + `"`},
		{"a body", "All", "M", `note: "a" name: "` + repeat("x", n) + `"` + repeat("numbers: 1 ", n/4)},
		{"a field", "Part", "M", `note: "a" in { name: "` + repeat(`\n`, n) + `"}`},
		{"raw content", "Raw", "M", `note: "a" raw { content_type: "a/b" data: "` + repeat("x", n) + `" }`},
		{"a message of raw content", "Whole", "google.api.HttpBody", `content_type: "a/b" data: "` + repeat("x", n) + `"`},
	} {
		typ := tt.typ
		if typ == "M" {
			typ = "t.M"
		}
		m, msg := s.set.Method("t.S", tt.method), s.wire(tb, typ, tt.text)
		if broken {
			msg = msg[:len(msg)-1]
		}
		add("the request for "+tt.name, func(b *allocs.Ledger) (any, int64, error) {
			_, req, err := s.t.WriteRequest(b, m, msg, noLimit)
			if err != nil {
				return nil, 0, err
			}
			return req, req.Held + req.Beside, nil
		})
		if tt.method == "Tries" {
			continue
		}
		rule := s.binding(tb, tt.method)
		reply := func(b *allocs.Ledger) (*transcode.Response, error) { return s.t.WriteResponse(b, rule, msg, noLimit) }
		add("the response with "+tt.name, func(b *allocs.Ledger) (any, int64, error) {
			res, err := reply(b)
			if err != nil {
				return nil, 0, err
			}
			return res, res.Held, nil
		})
		res, err := reply(new(allocs.Ledger))
		if err != nil {
			continue // Of a message that is broken.
		}
		writing("a response with "+tt.name, func(to *jsonval.Buffer) error {
			_, err := s.t.ReadResponse(to, rule, res, noLimit)
			return err
		})
	}
	return append(all, statuses(tb, s, n)...)
}

// statuses returns the ways of a status from its fields to a response and back, with
// about n bytes in each.
func statuses(tb testing.TB, s *service, n int) []allocs.Work {
	tb.Helper()
	var all []allocs.Work
	detail := func(url, text string) transcode.Detail {
		return transcode.Detail{TypeURL: url, Value: s.wire(tb, "t.M", text)}
	}
	repeat := strings.Repeat
	long := detail("x/t.M", `name: "`+repeat("x", n)+`"`)
	for _, tt := range []struct {
		name   string
		status transcode.Status
		limit  int
	}{
		{"a message", transcode.Status{Message: repeat("x", n)}, noLimit},
		{"a message that is no text", transcode.Status{Message: repeat("\xffa", n/2)}, noLimit},
		{"a message of runs that are no text", transcode.Status{Message: "a" + repeat("\xff", n)}, noLimit},
		{"a long detail", transcode.Status{Message: "m", Details: []transcode.Detail{long}}, noLimit},
		{"many details", transcode.Status{Details: slices.Repeat([]transcode.Detail{detail("x/t.M", `name: "a" numbers: 1`)}, n/20)}, noLimit},
		{"a detail of no type", transcode.Status{Details: []transcode.Detail{{TypeURL: "x/none", Value: make([]byte, n)}}}, noLimit},
		{"details over the limit", transcode.Status{Message: "m", Details: []transcode.Detail{long}}, n / 2},
		{"all over the limit", transcode.Status{Message: repeat("\x01", n/3), Details: []transcode.Detail{long}}, n / 2},
	} {
		tt.status.Code = transcode.NotFound
		all = append(all, allocs.Work{Name: "the response for " + tt.name, Do: func(b *allocs.Ledger) (any, int64, error) {
			res, _, err := s.t.WriteStatus(b, &tt.status, tt.limit)
			if err != nil {
				return nil, 0, err
			}
			return res, res.Held, nil
		}})
	}
	rule := s.binding(tb, "Query")
	for _, tt := range []struct{ name, body string }{
		{"a message of escapes", `{"code":5,"message":"` + repeat(`\u0061`, n/6) + `"}`},
		{"a long name", `{"` + repeat(`\u0061`, n/6) + `":1,"code":5}`},
		{"many details", `{"code":5,"details":[` + repeat(`{"@type":"x/t.M","name":"a"},`, n/29) + `{}]}`},
		{"long details", `{"error":{"status":"NOT_FOUND","details":[` + repeat(`{"@type":"x/t.M","name":"`+repeat("x", n/8)+`"},`, 8) + `{}]}}`},
	} {
		res := &transcode.Response{Status: 404, ContentType: []string{"application/json"}, Body: []byte(tt.body)}
		// The status itself is not reserved, but what trailer fields carry of it is all
		// that there is, in as many pieces as it has details.
		const beside = 2 * maxTrailers
		all = append(all, allocs.Work{Name: "the status of a response with " + tt.name, Beside: beside, Do: func(b *allocs.Ledger) (any, int64, error) {
			var to jsonval.Buffer
			to.Reset(b, 0)
			defer to.Drop()
			status, err := s.t.ReadResponse(&to, rule, res, noLimit)
			return status, 0, err
		}})
	}
	return all
}

// TestConversionsReserveFirst: whatever a request, a response or a status is made of is
// reserved before it is there, and what comes of it is all that stays so, the same where
// the input is broken at its end.
func TestConversionsReserveFirst(t *testing.T) {
	s := newService(t, both)
	t.Run("whole", func(t *testing.T) { allocs.CheckFirst(t, conversions(t, s, 1<<20, false)...) })
	t.Run("broken", func(t *testing.T) { allocs.CheckFirst(t, conversions(t, s, 1<<20, true)...) })
}

// TestConversionsWithoutRoom: wherever the memory of a conversion ends, its error is that
// of the budget, and nothing stays reserved.
func TestConversionsWithoutRoom(t *testing.T) {
	allocs.CheckRefusals(t, conversions(t, newService(t, both), 100<<10, false)...)
}
