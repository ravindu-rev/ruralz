// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package transcode_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor/descriptortest"
	"github.com/ravindu-rev/ruralz/internal/grpc/transcode"
)

// The bound of the package comment on the memory that a function allocates: that
// many bytes for each byte of its input and its result, and a base.
const (
	costBase    = 16 << 10
	costPerByte = 64
	// allowance is what a function holds beside its result without a charge.
	allowance = 64 << 10
)

// checkCost holds the memory that f allocates to the bound for the bytes of
// input and result that it returns. What f allocates once is not counted.
func checkCost(t *testing.T, f func() (size int)) {
	t.Helper()
	size := f()
	got := descriptortest.Allocated(func() { size = f() })
	if most := int64(costBase + costPerByte*size); got > most {
		t.Errorf("%d bytes of input and result take %d bytes of memory, more than %d", size, got, most)
	}
}

// checkLimit holds the memory that f allocates to what limit has room for. A
// slice that grows was held before in a few smaller ones.
func checkLimit(t *testing.T, limit int, f func()) {
	t.Helper()
	f()
	if got, most := descriptortest.Allocated(f), int64(5*(limit+allowance)); got > most {
		t.Errorf("a limit of %d bytes lets %d bytes of memory go, more than %d", limit, got, most)
	}
}

// costly is a service whose messages take much of everything.
const costly = `
	service S {
		rpc Get(Request) returns (Request) { option (google.api.http) = { get: "/get/{name=**}" additional_bindings { post: "/post" body: "*" } }; }
		rpc Many(Request) returns (Request) { option (google.api.http) = { get: "/many" }; }
		rpc Put(Request) returns (google.api.HttpBody) { option (google.api.http) = { put: "/put" body: "raw" additional_bindings { post: "/raw" body: "raw" } }; }
	}
	message Request {
		string name = 1;
		repeated string s = 2;
		repeated bool b = 3;
		Request in = 4;
		repeated Request list = 5;
		google.api.HttpBody raw = 6;
		bytes data = 7;
	}`

// TestCostOfRequests reads requests that make the most of their bytes in every
// way there is.
func TestCostOfRequests(t *testing.T) {
	s := newService(t, costly)
	const n = 20_000
	repeat := strings.Repeat
	for _, tt := range []struct{ name, line, body string }{
		{"the smallest parameters", "GET /many?" + repeat("s&", n), ""},
		{"parameters with values", "GET /many?" + repeat("b=true&", n), ""},
		{"empty segments of the query", "GET /many?" + repeat("&", n), ""},
		{"parameters inside messages", "GET /many?" + repeat("in.in.in.in.s&", n), ""},
		{"a long value", "GET /many?name=" + repeat("a", n), ""},
		{"a value of escapes", "GET /many?name=" + repeat("%41", n), ""},
		{"base64 text", "GET /many?data=" + repeat("AAAA", n), ""},
		{"a long name", "GET /many?" + repeat("a", n), ""},
		{"a parameter that is wrong behind many", "GET /many?" + repeat("s&", n) + "x", ""},
		{"an escape that is wrong behind many", "GET /many?" + repeat("s&", n) + "s=%", ""},
		{"a long path", "GET /get/" + repeat("a/", n), ""},
		{"a path of escapes", "GET /get/" + repeat("%2F", n), ""},
		{"a list of empty messages", "POST /post", `{"list":[` + repeat("{},", n) + `{}]}`},
		{"objects in objects", "POST /post", repeat(`{"in":`, 63) + `{"name":"` + repeat("a", n) + `"}` + repeat("}", 63)},
		{"members of no field", "POST /post", `{"` + repeat("a", n) + `":1}`},
		{"white space", "POST /post", repeat(" ", n) + "{}"},
		{"raw content", "PUT /put", "a/b\n" + repeat("a", n)},
		{"JSON for a rule without a body", "GET /many", `{"list":[` + repeat("{},", n) + `{}]}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			req := request(t, tt.line, tt.body)
			b, _ := s.table.Find(req.Method, req.Path)
			size := len(req.Path) + len(req.Query) + len(req.Body)
			checkCost(t, func() int {
				data, _ := readRequest(t, s.t, nil, b, req, noLimit)
				return size + len(data)
			})
		})
	}
}

// TestLimitOfRequests gives requests that are much larger than the limit, of
// which each part counts what it takes in the message.
func TestLimitOfRequests(t *testing.T) {
	s := newService(t, costly)
	const (
		n     = 200_000
		limit = 32 << 10
	)
	repeat := strings.Repeat
	for _, tt := range []struct{ name, line, body string }{
		{"the smallest parameters", "GET /many?" + repeat("s&", n), ""},
		{"parameters with values", "GET /many?" + repeat("b=true&", n), ""},
		{"parameters inside messages", "GET /many?" + repeat("in.in.in.in.s&", n), ""},
		{"a long path", "GET /get/" + repeat("a/", n), ""},
		{"a list of empty messages", "POST /post", `{"list":[` + repeat("{},", n) + `{}]}`},
		{"raw content", "PUT /put", "a/b\n" + repeat("a", n)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			req := request(t, tt.line, tt.body)
			b, _ := s.table.Find(req.Method, req.Path)
			var err error
			checkLimit(t, limit, func() { _, err = readRequest(t, s.t, nil, b, req, limit) })
			if code, _ := errcode.CodeOf(err); code != "RZ-RT-003" {
				t.Errorf("ReadRequest() = %v, want an error under RZ-RT-003", err)
			}
		})
	}
}

// TestQueryThatIsTooLong sends a message by the next rule of its method when
// its query would be longer than one may be, however short the message is.
func TestQueryThatIsTooLong(t *testing.T) {
	s := newService(t, costly)
	many := func(n int) []byte { return bytes.Repeat([]byte("\x12\x00"), n) }
	// Each element takes "s=" and a separator but for the last one.
	const most = (64<<10 + 1) / 3
	get, list := s.set.Method("t.S", "Get"), s.set.Method("t.S", "Many")
	for _, tt := range []struct {
		n    int
		want string
	}{
		{most, "GET /get?s="},
		{most + 1, `POST /post application/json {"s":["",`},
	} {
		_, req, err := writeRequest(t, s.t, get, many(tt.n), noLimit)
		if err != nil || !strings.HasPrefix(describe(req), tt.want) {
			t.Errorf("a message with %d elements gives %.100v, %v, want %s", tt.n, req, err, tt.want)
			continue
		}
		b, _ := s.table.Find(req.Method, req.Path)
		if data, err := readRequest(t, s.t, nil, b, req, noLimit); err != nil || !bytes.Equal(data, many(tt.n)) {
			t.Errorf("the request for %d elements reads back as %d bytes, %v", tt.n, len(data), err)
		}
	}
	_, _, err := writeRequest(t, s.t, list, many(most+1), noLimit)
	checkError(t, err, "RZ-RT-029", `field "s" takes the query of the request over 65536 bytes at byte 43692`)
	// A query that has no end is made no further than its bound.
	large := many(1 << 20)
	checkCost(t, func() int {
		_, _, err := writeRequest(t, s.t, list, large, noLimit)
		if err == nil {
			t.Error("a message of a million elements has a query")
		}
		return 2 * 64 << 10
	})
}

// TestCostOfResponses reads the bodies of failed responses that make the most
// of their bytes. What is left out of a status costs no more than a look at it.
func TestCostOfResponses(t *testing.T) {
	s := newService(t, broken)
	b, _ := s.table.Find("GET", "/")
	const size = 1 << 20
	fill := func(before, element, after string) string {
		return before + strings.Repeat(element+",", size/(len(element)+1)) + element + after
	}
	const status = `{"code":5,"details":[`
	for _, tt := range []struct{ name, body string }{
		{"elements without a type", fill(status, `{}`, `]}`)},
		{"elements with a type of no name", fill(status, `{"@type":""}`, `]}`)},
		{"elements that are no object", fill(status, `0`, `]}`)},
		{"elements that do not fit their type", fill(status, `{"@type":"/t.Problem","item":0}`, `]}`)},
		{"elements of a type that nobody declares", fill(status, `{"@type":"x","a":0}`, `]}`)},
		{"details of no content", fill(status, `{"@type":"x"}`, `]}`)},
		{"details with content", fill(status, `{"@type":"/t.Problem","item":"a"}`, `]}`)},
		{"one detail of much content", fill(status+`{"@type":"/t.Problem","item":"`, `a`, `"}]}`)},
		{"one detail of many members", fill(status+`{"@type":"/t.Problem","a":[`, `{}`, `]}]}`)},
		{"a long message", `{"code":5,"message":"` + strings.Repeat("a", size) + `"}`},
		{"a long message of escapes", `{"code":5,"message":"` + strings.Repeat(`\u0061`, size/6) + `"}`},
		{"members of a problem document", fill(`{"code":5,"a":[`, `{}`, `]}`)},
		{"members of an error of another API", fill(`{"error":{"status":"NOT_FOUND","errors":[`, `{"a":1}`, `]}}`)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			res := &transcode.Response{Status: 404, ContentType: []string{"application/json"}, Body: []byte(tt.body)}
			var status *transcode.Status
			var err error
			read := func() { _, status, err = readResponse(t, s.t, nil, b, res, noLimit) }
			read()
			// A string of the body is read as a whole before it is cut.
			most := int64(costBase + costPerByte*maxTrailers)
			if strings.HasPrefix(tt.name, "one ") || strings.HasPrefix(tt.name, "a long") {
				most += 2 * size
			}
			if got := descriptortest.Allocated(read); got > most {
				t.Errorf("a body of %d bytes takes %d bytes of memory, more than %d", len(tt.body), got, most)
			}
			if err != nil || status.Code != transcode.NotFound {
				t.Fatalf("ReadResponse() = %+v, %v", status, err)
			}
			if n := trailerFields(status); n > maxTrailers {
				t.Errorf("the status takes %d bytes of trailer fields, more than %d", n, maxTrailers)
			}
		})
	}
}

// TestCostOfStatuses writes statuses with thousands of details that are the
// smallest there are, or that have no JSON form by their type. Each of them is
// in the body.
func TestCostOfStatuses(t *testing.T) {
	s := newService(t, broken)
	const n = 20_000
	late := embed(2, embed(1, []byte("/t.Problem")), embed(2, []byte{0x0a}))
	for _, tt := range []struct {
		name   string
		detail transcode.Detail
		want   string
	}{
		{"nothing", transcode.Detail{}, `{}`},
		{"a type", transcode.Detail{TypeURL: "/t.Problem"}, `{"@type":"/t.Problem"}`},
		{"a type that nobody declares", transcode.Detail{TypeURL: "x"}, `{"@type":"x"}`},
		{"a type that is no text", transcode.Detail{TypeURL: "\xff"}, `{"@type":"` + "\uFFFD" + `"}`},
		{"a byte without a type", transcode.Detail{Value: []byte{0}}, `{"@type":"","value":"AA=="}`},
		{"a value that is not of its type", transcode.Detail{TypeURL: "/t.Problem", Value: []byte{0x0a}}, `{"@type":"/t.Problem","value":"Cg=="}`},
		{"a value in a value that is not of its type", transcode.Detail{TypeURL: "/t.Problem", Value: late}, `{"@type":"/t.Problem","cause":{"@type":"/t.Problem","value":"Cg=="}}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			status := &transcode.Status{Code: transcode.NotFound, Details: slices.Repeat([]transcode.Detail{tt.detail}, n)}
			encoded := 2 + n*len(embed(3, slices.Concat(embed(1, []byte(tt.detail.TypeURL)), embed(2, tt.detail.Value))))
			all := `{"code":5,"details":[` + strings.Repeat(tt.want+",", n-1) + tt.want + `]}`
			check := func(limit int) (size int) {
				res, whole := writeStatus(t, s.t, status, limit)
				want := all
				if !whole {
					want = `{"code":5}`
				}
				if string(res.Body) != want || whole != (len(all)+max(0, encoded-allowance) <= limit) {
					t.Errorf("WriteStatus() with a limit of %d bytes = %.100s, %t, want %.100s", limit, res.Body, whole, all)
				}
				return encoded + len(res.Body)
			}
			checkCost(t, func() int { return check(noLimit) })
			for _, limit := range []int{0, 1, 32 << 10, 128 << 10} {
				checkLimit(t, limit, func() { check(limit) })
			}
		})
	}
}

// TestCostOfRulesThatAreTried sends a message with a long value by a method of
// which no rule takes it.
func TestCostOfRulesThatAreTried(t *testing.T) {
	var rules strings.Builder
	rules.WriteString(`get: "/{a}/{b}/{c}/{name=x}"`)
	for i := range 999 {
		fmt.Fprintf(&rules, ` additional_bindings { get: "/%d/{a}/{b}/{c}/{name=x}" }`, i)
	}
	s := newService(t, `service S { rpc Do(Request) returns (Request) { option (google.api.http) = { `+rules.String()+` }; } }
		message Request { string a = 1; string b = 2; string c = 3; string name = 4; }`)
	m := s.set.Method("t.S", "Do")
	long := strings.Repeat("%", 2000)
	msg := s.wire(t, "t.Request", fmt.Sprintf("a: %q b: 'b' c: 'c' name: 'y'", long))
	checkCost(t, func() int {
		_, _, err := writeRequest(t, s.t, m, msg, noLimit)
		if err == nil {
			t.Error("a rule takes the message")
		}
		// Each of the 256 rules that are considered makes its path anew.
		return len(msg) + 256
	})
}

// TestSizeOfATranscoder holds the memory of a Transcoder beside its set to what
// its documentation says: 1 KiB for each rule, and 160 bytes for each path
// segment and field name.
func TestSizeOfATranscoder(t *testing.T) {
	const (
		perRule = 1 << 10
		perPart = 160
		noise   = 64 << 10
	)
	names := func(n int, format string) string {
		var b strings.Builder
		for i := range n {
			fmt.Fprintf(&b, format, i, i+1, i+2)
		}
		return b.String()
	}
	methods := func(n int, rule func(i int) string) string {
		var b strings.Builder
		b.WriteString("service S {\n")
		for i := range n {
			fmt.Fprintf(&b, "rpc Do%d(M) returns (M) { option (google.api.http) = { %s }; }\n", i, rule(i))
		}
		return b.String() + "}\n"
	}
	additional := func(n int, rule func(i int) string) string {
		var b strings.Builder
		for i := range n {
			fmt.Fprintf(&b, "additional_bindings { %s }\n", rule(i))
		}
		return b.String()
	}
	for _, tt := range []struct {
		name string
		// rules is how many rules text has, and parts how many path segments and
		// field names.
		rules, parts int
		text         string
	}{
		{"a literal", 4000, 4000, methods(4000, func(i int) string { return fmt.Sprintf(`get: "/a%d"`, i) }) + `message M {}`},
		{"a variable", 4000, 4000 * 3, methods(4000, func(i int) string { return fmt.Sprintf(`get: "/a%d/{a}"`, i) }) + `message M { string a = 1; }`},
		{
			"rules of one method", 4000, 4000 * 5,
			methods(1, func(int) string {
				return `get: "/{a}/{b}/x"` + additional(3999, func(i int) string { return fmt.Sprintf(`post: "/a%d/{a}/{b}" body: "c"`, i) })
			}) + `message M { string a = 1; string b = 2; string c = 3; }`,
		},
		{
			"4 rules for each method", 4000, 4000 * 5,
			methods(1000, func(i int) string {
				return fmt.Sprintf(`get: "/a%d/{a}/{b}"`, i) + additional(3, func(n int) string { return fmt.Sprintf(`post: "/a%d/{a}/{b}/x%d" body: "*"`, i, n) })
			}) + `message M { string a = 1; string b = 2; }`,
		},
		{
			"a path of 64 names", 500, 500 * 66,
			methods(500, func(i int) string { return fmt.Sprintf(`get: "/a%d/{%sa}"`, i, strings.Repeat("m.", 63)) }) +
				`message M { M1 m = 1; }` + names(62, "message M%[2]d { M%[3]d m = 1; }") + `message M63 { string a = 1; }`,
		},
		{
			"100 variables", 500, 500 * 201,
			methods(500, func(i int) string { return fmt.Sprintf(`get: "/a%d%s"`, i, names(100, "/{f%[1]d}")) }) + `message M {` + names(100, "string f%[1]d = %[2]d;") + `}`,
		},
		{"400 literals", 500, 500 * 401, methods(500, func(i int) string { return fmt.Sprintf(`get: "%s/%d"`, strings.Repeat("/a", 400), i) }) + `message M {}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			set := descriptortest.Parse(t, descriptortest.Text(imports+tt.text))
			var before, after runtime.MemStats
			runtime.GC()
			runtime.ReadMemStats(&before)
			transcoder, err := transcode.New(t.Context(), set)
			if err != nil {
				t.Fatal(err)
			}
			runtime.GC()
			runtime.ReadMemStats(&after)
			held := int64(after.HeapAlloc) - int64(before.HeapAlloc) //nolint:gosec // G115: no heap has 2^63 bytes.
			if n := len(transcoder.Bindings()); n != tt.rules {
				t.Fatalf("the set has %d rules, want %d", n, tt.rules)
			}
			if most := int64(perRule*tt.rules + perPart*tt.parts + noise); held > most {
				t.Errorf("%d rules with %d segments and names take %d bytes, more than %d", tt.rules, tt.parts, held, most)
			}
			runtime.KeepAlive(set)
			runtime.KeepAlive(transcoder)
		})
	}
}

// TestDepthOfAStatus writes a detail that holds others in one another, of which
// each has a string that is no UTF-8 behind the one that it holds, so that each
// becomes base64 text, and the one around it again.
func TestDepthOfAStatus(t *testing.T) {
	s := newService(t, `
		service S { rpc Do(Late) returns (Late) { option (google.api.http) = { get: "/" }; } }
		message Late { google.protobuf.Any cause = 1; string item = 2; bytes data = 3; }`)
	content := embed(3, bytes.Repeat([]byte("a"), 100_000))
	for range 60 {
		content = slices.Concat(embed(1, embed(1, []byte("/t.Late")), embed(2, content)), embed(2, []byte{0xFF}))
	}
	status := &transcode.Status{Code: transcode.Internal, Details: []transcode.Detail{{TypeURL: "/t.Late", Value: content}}}
	checkCost(t, func() int {
		res, whole := writeStatus(t, s.t, status, noLimit)
		var got struct {
			Details []struct{ Value []byte }
		}
		if err := json.Unmarshal(res.Body, &got); err != nil || !whole || len(got.Details) != 1 || !bytes.Equal(got.Details[0].Value, content) {
			t.Fatalf("WriteStatus() = %.200s, %t, %v", res.Body, whole, err)
		}
		return len(content) + protowire.SizeBytes(len(res.Body))
	})
}
