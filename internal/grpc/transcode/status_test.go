// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package transcode_test

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"

	"github.com/ravindu-rev/ruralz/internal/grpc/transcode"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// TestCodes holds the names and the HTTP statuses of the codes to
// google/rpc/code.proto.
func TestCodes(t *testing.T) {
	for _, tt := range []struct {
		code   transcode.Code
		number uint32
		name   string
		http   int
	}{
		{transcode.OK, 0, "OK", 200},
		{transcode.Canceled, 1, "CANCELLED", 499}, //nolint:misspell // gRPC spells it with two letters l.
		{transcode.Unknown, 2, "UNKNOWN", 500},
		{transcode.InvalidArgument, 3, "INVALID_ARGUMENT", 400},
		{transcode.DeadlineExceeded, 4, "DEADLINE_EXCEEDED", 504},
		{transcode.NotFound, 5, "NOT_FOUND", 404},
		{transcode.AlreadyExists, 6, "ALREADY_EXISTS", 409},
		{transcode.PermissionDenied, 7, "PERMISSION_DENIED", 403},
		{transcode.ResourceExhausted, 8, "RESOURCE_EXHAUSTED", 429},
		{transcode.FailedPrecondition, 9, "FAILED_PRECONDITION", 400},
		{transcode.Aborted, 10, "ABORTED", 409},
		{transcode.OutOfRange, 11, "OUT_OF_RANGE", 400},
		{transcode.Unimplemented, 12, "UNIMPLEMENTED", 501},
		{transcode.Internal, 13, "INTERNAL", 500},
		{transcode.Unavailable, 14, "UNAVAILABLE", 503},
		{transcode.DataLoss, 15, "DATA_LOSS", 500},
		{transcode.Unauthenticated, 16, "UNAUTHENTICATED", 401},
		{17, 17, "UNKNOWN", 500},
		{math.MaxUint32, math.MaxUint32, "UNKNOWN", 500},
	} {
		if uint32(tt.code) != tt.number || tt.code.String() != tt.name || tt.code.HTTPStatus() != tt.http {
			t.Errorf("code %d is %d %s with HTTP status %d, want %s with %d", tt.number, tt.code, tt.code, tt.code.HTTPStatus(), tt.name, tt.http)
		}
	}
}

// TestCodeFromHTTP has every HTTP status that says something of its own.
func TestCodeFromHTTP(t *testing.T) {
	want := map[int]transcode.Code{
		200: transcode.OK, 204: transcode.OK, 299: transcode.OK,
		400: transcode.InvalidArgument, 401: transcode.Unauthenticated, 403: transcode.PermissionDenied, 404: transcode.NotFound,
		408: transcode.DeadlineExceeded, 409: transcode.Aborted, 412: transcode.FailedPrecondition, 413: transcode.ResourceExhausted,
		416: transcode.OutOfRange, 422: transcode.InvalidArgument, 429: transcode.ResourceExhausted, 499: transcode.Canceled,
		500: transcode.Internal, 501: transcode.Unimplemented, 502: transcode.Unavailable, 503: transcode.Unavailable, 504: transcode.DeadlineExceeded,
		100: transcode.Unknown, 199: transcode.Unknown, 300: transcode.Unknown, 302: transcode.Unknown, 402: transcode.Unknown, 418: transcode.Unknown, 505: transcode.Unknown, 0: transcode.Unknown,
	}
	for status, code := range want {
		if got := transcode.CodeFromHTTP(status); got != code {
			t.Errorf("CodeFromHTTP(%d) = %v, want %v", status, got, code)
		}
	}
	// The inverse of HTTPStatus, but where several codes have one status.
	for code := transcode.OK; code <= transcode.Unauthenticated; code++ {
		if status := code.HTTPStatus(); transcode.CodeFromHTTP(status).HTTPStatus() != status {
			t.Errorf("HTTP status %d of %v is that of %v, which has another one", status, code, transcode.CodeFromHTTP(status))
		}
	}
}

// broken is a service that has a detail of its own.
const broken = `
	service S { rpc Do(Problem) returns (Problem) { option (google.api.http) = { get: "/" }; } }
	message Problem { string item = 1; google.protobuf.Any cause = 2; }`

// embed encodes a field that holds content.
func embed(n protowire.Number, content ...[]byte) []byte {
	return protowire.AppendBytes(protowire.AppendTag(nil, n, protowire.BytesType), slices.Concat(content...))
}

// TestStatuses writes statuses as responses and reads them back.
func TestStatuses(t *testing.T) {
	s := newService(t, broken)
	text := func(n protowire.Number, v string) []byte { return embed(n, []byte(v)) }
	varint := func(n protowire.Number, v uint64) []byte {
		return protowire.AppendVarint(protowire.AppendTag(nil, n, protowire.VarintType), v)
	}
	entry := func(n protowire.Number, key, value string) []byte { return embed(n, text(1, key), text(2, value)) }
	const rpc = "type.googleapis.com/google.rpc."
	detail := func(typ string, content ...[]byte) transcode.Detail {
		return transcode.Detail{TypeURL: rpc + typ, Value: slices.Concat(content...)}
	}
	for _, tt := range []struct {
		name   string
		status transcode.Status
		body   string
	}{
		{"a code", transcode.Status{Code: transcode.NotFound}, `{"code":5}`},
		{"a message", transcode.Status{Code: transcode.Unavailable, Message: "a \"b\"\né"}, `{"code":14,"message":"a \"b\"\né"}`},
		{
			"a detail of the set",
			transcode.Status{Code: transcode.NotFound, Message: "m", Details: []transcode.Detail{{TypeURL: "x/t.Problem", Value: text(1, "a")}}},
			`{"code":5,"message":"m","details":[{"@type":"x/t.Problem","item":"a"}]}`,
		},
		{
			"details of types that nobody declares",
			transcode.Status{Code: transcode.NotFound, Details: []transcode.Detail{{TypeURL: "x/y.Z", Value: []byte("\xff")}, {TypeURL: "x/y.Z"}}},
			`{"code":5,"details":[{"@type":"x/y.Z","value":"/w=="},{"@type":"x/y.Z"}]}`,
		},
		{
			"a detail in a detail",
			transcode.Status{Code: transcode.Aborted, Details: []transcode.Detail{{TypeURL: "x/t.Problem", Value: embed(2, text(1, rpc+"RequestInfo"), embed(2, text(1, "r")))}}},
			`{"code":10,"details":[{"@type":"x/t.Problem","cause":{"@type":"type.googleapis.com/google.rpc.RequestInfo","requestId":"r"}}]}`,
		},
		{"ErrorInfo", transcode.Status{Code: 7, Details: []transcode.Detail{detail("ErrorInfo", text(1, "R"), text(2, "d"), entry(3, "k", "v"))}}, `{"code":7,"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"R","domain":"d","metadata":{"k":"v"}}]}`},
		{"RetryInfo", transcode.Status{Code: 14, Details: []transcode.Detail{detail("RetryInfo", embed(1, varint(1, 1), varint(2, 5e8)))}}, `{"code":14,"details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"1.500s"}]}`},
		{"DebugInfo", transcode.Status{Code: 13, Details: []transcode.Detail{detail("DebugInfo", text(1, "a"), text(1, "b"), text(2, "d"))}}, `{"code":13,"details":[{"@type":"type.googleapis.com/google.rpc.DebugInfo","stackEntries":["a","b"],"detail":"d"}]}`},
		{
			"QuotaFailure",
			transcode.Status{Code: 8, Details: []transcode.Detail{detail("QuotaFailure", embed(1, text(1, "s"), text(2, "d"), text(3, "a"), text(4, "m"), text(5, "i"), entry(6, "k", "v"), varint(7, 5), varint(8, 0)))}},
			`{"code":8,"details":[{"@type":"type.googleapis.com/google.rpc.QuotaFailure","violations":[{"subject":"s","description":"d","apiService":"a","quotaMetric":"m","quotaId":"i","quotaDimensions":{"k":"v"},"quotaValue":"5","futureQuotaValue":"0"}]}]}`,
		},
		{"PreconditionFailure", transcode.Status{Code: 9, Details: []transcode.Detail{detail("PreconditionFailure", embed(1, text(1, "t"), text(2, "s"), text(3, "d")))}}, `{"code":9,"details":[{"@type":"type.googleapis.com/google.rpc.PreconditionFailure","violations":[{"type":"t","subject":"s","description":"d"}]}]}`},
		{
			"BadRequest",
			transcode.Status{Code: 3, Details: []transcode.Detail{detail("BadRequest", embed(1, text(1, "f"), text(2, "d"), text(3, "r"), embed(4, text(1, "en"), text(2, "m"))))}},
			`{"code":3,"details":[{"@type":"type.googleapis.com/google.rpc.BadRequest","fieldViolations":[{"field":"f","description":"d","reason":"r","localizedMessage":{"locale":"en","message":"m"}}]}]}`,
		},
		{"RequestInfo", transcode.Status{Code: 13, Details: []transcode.Detail{detail("RequestInfo", text(1, "r"), text(2, "d"))}}, `{"code":13,"details":[{"@type":"type.googleapis.com/google.rpc.RequestInfo","requestId":"r","servingData":"d"}]}`},
		{"ResourceInfo", transcode.Status{Code: 5, Details: []transcode.Detail{detail("ResourceInfo", text(1, "t"), text(2, "n"), text(3, "o"), text(4, "d"))}}, `{"code":5,"details":[{"@type":"type.googleapis.com/google.rpc.ResourceInfo","resourceType":"t","resourceName":"n","owner":"o","description":"d"}]}`},
		{"Help", transcode.Status{Code: 3, Details: []transcode.Detail{detail("Help", embed(1, text(1, "d"), text(2, "u")))}}, `{"code":3,"details":[{"@type":"type.googleapis.com/google.rpc.Help","links":[{"description":"d","url":"u"}]}]}`},
		{"LocalizedMessage", transcode.Status{Code: 3, Details: []transcode.Detail{detail("LocalizedMessage", text(1, "en"), text(2, "m"))}}, `{"code":3,"details":[{"@type":"type.googleapis.com/google.rpc.LocalizedMessage","locale":"en","message":"m"}]}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			res, whole := writeStatus(t, s.t, &tt.status, noLimit)
			if !whole || res.Status != tt.status.Code.HTTPStatus() || !slices.Equal(res.ContentType, []string{"application/json"}) || string(res.Body) != tt.body {
				t.Errorf("WriteStatus() = %d %q\n%s, %t, want %d\n%s", res.Status, res.ContentType, res.Body, whole, tt.status.Code.HTTPStatus(), tt.body)
			}
			b, _ := s.table.Find("GET", "/")
			_, back, err := readResponse(t, s.t, nil, b, res, noLimit)
			if err != nil || back == nil || !equalStatus(*back, tt.status) {
				t.Errorf("ReadResponse(%s) = %+v, %v, want %+v", res.Body, back, err, tt.status)
			}
		})
	}
}

// equalStatus reports whether two statuses are equal.
func equalStatus(a, b transcode.Status) bool {
	return a.Code == b.Code && a.Message == b.Message && slices.EqualFunc(a.Details, b.Details, func(x, y transcode.Detail) bool {
		return x.TypeURL == y.TypeURL && bytes.Equal(x.Value, y.Value)
	})
}

// TestStatusesInPart has a response for every status, whatever is wrong with
// it.
func TestStatusesInPart(t *testing.T) {
	s := newService(t, broken)
	item := func(v string) transcode.Detail {
		return transcode.Detail{TypeURL: "x/t.Problem", Value: embed(1, []byte(v))}
	}
	// within returns content inside n messages, each a detail of the one around
	// it. The first detail is at level 3 of the body, the one 61 messages below it
	// at level 64, and what that one holds has no level left.
	within := func(n int, content []byte) []byte {
		for range n {
			content = embed(2, embed(1, []byte("x/t.Problem")), embed(2, content))
		}
		return content
	}
	last := within(1, embed(1, []byte("a")))
	deep := strings.Repeat(`{"@type":"x/t.Problem","cause":`, 61) + `{"@type":"x/t.Problem","value":"` +
		base64.StdEncoding.EncodeToString(last) + `"}` + strings.Repeat("}", 61)
	long := strings.Repeat("a", 100)
	for _, tt := range []struct {
		name   string
		status transcode.Status
		limit  int
		body   string
		whole  bool
	}{
		{"a code beyond those of JSON", transcode.Status{Code: math.MaxUint32}, noLimit, `{"code":2}`, true},
		{"a code of no name", transcode.Status{Code: 99}, noLimit, `{"code":99}`, true},
		{"a message that is no UTF-8", transcode.Status{Code: 5, Message: "a\xff\xfeb\xc3"}, noLimit, `{"code":5,"message":"a` + "\uFFFD" + `b` + "\uFFFD" + `"}`, true},
		{"a value that is not of its type", transcode.Status{Code: 5, Details: []transcode.Detail{{TypeURL: "x/t.Problem", Value: []byte{0x0a}}, item("a")}}, noLimit, `{"code":5,"details":[{"@type":"x/t.Problem","value":"Cg=="},{"@type":"x/t.Problem","item":"a"}]}`, true},
		{"a value that is too deep", transcode.Status{Code: 5, Details: []transcode.Detail{{TypeURL: "x/t.Problem", Value: within(61, last)}, item("a")}}, noLimit, `{"code":5,"details":[` + deep + `,{"@type":"x/t.Problem","item":"a"}]}`, true},
		{"a value in a value that is not of its type", transcode.Status{Code: 5, Details: []transcode.Detail{{TypeURL: "x/t.Problem", Value: slices.Concat(embed(1, []byte("a")), within(1, []byte{0x0a}))}}}, noLimit, `{"code":5,"details":[{"@type":"x/t.Problem","item":"a","cause":{"@type":"x/t.Problem","value":"Cg=="}}]}`, true},
		{"a time out of range", transcode.Status{Code: 5, Details: []transcode.Detail{{TypeURL: "/google.rpc.RetryInfo", Value: embed(1, []byte("\x10\xff\xff\xff\xff\x07"))}}}, noLimit, `{"code":5,"details":[{"@type":"/google.rpc.RetryInfo","value":"CgYQ/////wc="}]}`, true},
		{"a type that is no text", transcode.Status{Code: 5, Details: []transcode.Detail{item("a"), {TypeURL: "\xff/x\xfe", Value: []byte{1}}, item("b")}}, noLimit, `{"code":5,"details":[{"@type":"x/t.Problem","item":"a"},{"@type":"` + "\uFFFD/x\uFFFD" + `","value":"AQ=="},{"@type":"x/t.Problem","item":"b"}]}`, true},
		{"details without a type", transcode.Status{Code: 5, Message: "m", Details: []transcode.Detail{{}, {Value: []byte{1}}}}, noLimit, `{"code":5,"message":"m","details":[{},{"@type":"","value":"AQ=="}]}`, true},
		{"as long as the limit", transcode.Status{Code: 5, Message: long, Details: []transcode.Detail{item(long)}}, 275, `{"code":5,"message":"` + long + `","details":[{"@type":"x/t.Problem","item":"` + long + `"}]}`, true},
		{"details over the limit", transcode.Status{Code: 5, Message: long, Details: []transcode.Detail{item("a"), item(long)}}, 274, `{"code":5,"message":"` + long + `"}`, false},
		{"a message as long as the limit", transcode.Status{Code: 5, Message: long}, 123, `{"code":5,"message":"` + long + `"}`, true},
		{"a message over the limit", transcode.Status{Code: 5, Message: long}, 122, `{"code":5}`, false},
		{"a message over the limit, and a detail within", transcode.Status{Code: 5, Message: long, Details: []transcode.Detail{item("a")}}, 122, `{"code":5,"details":[{"@type":"x/t.Problem","item":"a"}]}`, false},
		{"no limit that holds a status", transcode.Status{Code: 5, Message: long, Details: []transcode.Detail{item("a")}}, 0, `{"code":5}`, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			res, whole := writeStatus(t, s.t, &tt.status, tt.limit)
			if string(res.Body) != tt.body || whole != tt.whole {
				t.Errorf("WriteStatus() = %s, %t, want %s, %t", res.Body, whole, tt.body, tt.whole)
			}
			if err := jsonval.Validate(res.Body, jsonval.ScanOptions{}); err != nil {
				t.Errorf("%s is not strict JSON: %v", res.Body, err)
			}
		})
	}
}

// TestStatusOfAResponse reads the bodies of failed responses.
func TestStatusOfAResponse(t *testing.T) {
	s := newService(t, broken)
	b, _ := s.table.Find("GET", "/")
	by := func(code transcode.Code, status string) transcode.Status {
		return transcode.Status{Code: code, Message: "the Upstream answered with HTTP status " + status}
	}
	item := transcode.Detail{TypeURL: "x/t.Problem", Value: []byte("\x0a\x01a")}
	const problem = `{"@type":"x/t.Problem","item":"a"}`
	long := strings.Repeat("é", 5000)
	for _, tt := range []struct {
		name   string
		status int
		body   string
		want   transcode.Status
	}{
		{"nothing", 503, "", by(transcode.Unavailable, "503")},
		{"text", 404, "text/plain\nsecret", by(transcode.NotFound, "404")},
		{"a status of another type", 404, "text/plain\n{\"code\":5}", by(transcode.NotFound, "404")},
		{"a problem document", 404, "application/problem+json\n{\"title\":\"secret\",\"status\":404}", by(transcode.NotFound, "404")},
		{"a redirect", 302, "", by(transcode.Unknown, "302")},
		{"a status", 404, `{"code":5,"message":"m","details":[` + problem + `]}`, transcode.Status{Code: transcode.NotFound, Message: "m", Details: []transcode.Detail{item}}},
		{"a status of another code with the HTTP status", 409, `{"code":6,"message":"m"}`, transcode.Status{Code: transcode.AlreadyExists, Message: "m"}},
		{"a status with null members", 404, `{"code":5,"message":null,"details":null}`, transcode.Status{Code: transcode.NotFound}},
		{"a code of another HTTP status", 401, `{"code":5,"message":"secret"}`, by(transcode.Unauthenticated, "401")},
		{"a code that is none", 500, `{"code":17,"message":"secret"}`, by(transcode.Internal, "500")},
		{"the code OK", 500, `{"code":0,"message":"secret"}`, by(transcode.Internal, "500")},
		{"a code that is a name", 404, `{"code":"NOT_FOUND","message":"secret"}`, by(transcode.NotFound, "404")},
		{"a code beyond a byte", 404, `{"code":261,"message":"secret"}`, by(transcode.NotFound, "404")},
		{"a code of many digits", 404, `{"code":` + strings.Repeat("5", 100) + `}`, by(transcode.NotFound, "404")},
		{"another member", 404, `{"code":5,"message":"secret","path":"/"}`, by(transcode.NotFound, "404")},
		{"a member twice", 404, `{"code":5,"code":5}`, by(transcode.NotFound, "404")},
		{"a message that is no string", 404, `{"code":5,"message":["secret"]}`, by(transcode.NotFound, "404")},
		{"details that are no list", 404, `{"code":5,"details":{}}`, by(transcode.NotFound, "404")},
		{"no JSON", 404, `{"code":5`, by(transcode.NotFound, "404")},
		{"another JSON value", 404, `[{"code":5}]`, by(transcode.NotFound, "404")},
		{"details of types that nobody declares", 404, `{"code":5,"details":[{"@type":"x/y.Z","a":1},` + problem + `,5,{"item":"a"}]}`, transcode.Status{Code: transcode.NotFound, Details: []transcode.Detail{item}}},
		{"a detail with members of a newer version", 404, `{"code":5,"details":[{"@type":"x/t.Problem","item":"a","new":{"a":[]}}]}`, transcode.Status{Code: transcode.NotFound, Details: []transcode.Detail{item}}},
		{"the member error", 404, `{"error":{"code":404,"message":"m","status":"NOT_FOUND","details":[` + problem + `],"errors":[{"reason":"notFound"}]}}`, transcode.Status{Code: transcode.NotFound, Message: "m", Details: []transcode.Detail{item}}},
		{"the member error with others beside it", 429, `{"kind":"error","error":{"status":"RESOURCE_EXHAUSTED"}}`, transcode.Status{Code: transcode.ResourceExhausted}},
		{"the member error of another HTTP status", 500, `{"error":{"status":"NOT_FOUND","message":"secret"}}`, by(transcode.Internal, "500")},
		{"the member error without the name of a code", 404, `{"error":{"code":5,"message":"secret"}}`, by(transcode.NotFound, "404")},
		{"the member error with no name of a code", 404, `{"error":{"status":"MISSING","message":"secret"}}`, by(transcode.NotFound, "404")},
		{"the member error that is text", 404, `{"error":"secret"}`, by(transcode.NotFound, "404")},
		{"the member error in the member error", 404, `{"error":{"error":{"status":"NOT_FOUND","message":"secret"}}}`, by(transcode.NotFound, "404")},
		{"a code beside the member error", 404, `{"error":"secret","code":5,"message":"secret"}`, by(transcode.NotFound, "404")},
		// Each é takes 6 bytes of grpc-message, beside 45 bytes of grpc-status and
		// 44 for the name of the field.
		{"a message that is too long", 404, `{"code":5,"message":"` + long + `","details":[` + problem + `]}`, transcode.Status{Code: transcode.NotFound, Message: strings.Repeat("é", (7<<10-45-44)/6)}},
		{"a message that is too long, of one byte for each character", 404, `{"code":5,"message":"` + strings.Repeat("a", 8<<10) + `"}`, transcode.Status{Code: transcode.NotFound, Message: strings.Repeat("a", 7<<10-45-44)}},
		{"a message that is too long, of percent signs", 404, `{"code":5,"message":"` + strings.Repeat("%", 8<<10) + `"}`, transcode.Status{Code: transcode.NotFound, Message: strings.Repeat("%", (7<<10-45-44)/3)}},
		{
			"a detail that is too long", 404, `{"code":5,"message":"m","details":[` + problem + `,{"@type":"x/t.Problem","item":"` + strings.Repeat("a", 8<<10) + `"},` + problem + `]}`,
			transcode.Status{Code: transcode.NotFound, Message: "m", Details: []transcode.Detail{item, item}},
		},
		{"details without a type", 404, `{"code":5,"details":[{},{"@type":""},{"@type":"","value":"AA=="},{"@type":"/"},{"@type":"x/"},` + problem + `]}`, transcode.Status{Code: transcode.NotFound, Details: []transcode.Detail{item}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			req := request(t, "GET /", tt.body)
			data, got, err := readResponse(t, s.t, nil, b, &transcode.Response{Status: tt.status, ContentType: req.ContentType, Body: req.Body}, noLimit)
			if err != nil || len(data) > 0 || got == nil || !equalStatus(*got, tt.want) {
				t.Errorf("ReadResponse(%d %.200s) = %x, %+v, %v, want %+v", tt.status, tt.body, data, got, err, tt.want)
			}
		})
	}
}

// trailerFields returns how many bytes the trailer fields of a gRPC response
// take that carry s, each with its name, its value and 32 bytes
// (https://github.com/grpc/grpc/blob/master/doc/PROTOCOL-HTTP2.md, "Responses").
func trailerFields(s *transcode.Status) int {
	field := func(name, value string) int { return len(name) + len(value) + 32 }
	var escaped strings.Builder
	for i := range len(s.Message) {
		if c := s.Message[i]; c >= 0x20 && c <= 0x7E && c != '%' {
			escaped.WriteByte(c)
		} else {
			fmt.Fprintf(&escaped, "%%%02X", c)
		}
	}
	n := field("grpc-status", strconv.Itoa(int(s.Code)))
	if s.Message != "" {
		n += field("grpc-message", escaped.String())
	}
	if len(s.Details) == 0 {
		return n
	}
	encoded := protowire.AppendVarint([]byte{0x08}, uint64(s.Code))
	if s.Message != "" {
		encoded = append(encoded, embed(2, []byte(s.Message))...)
	}
	for _, d := range s.Details {
		detail := embed(1, []byte(d.TypeURL))
		if len(d.Value) > 0 {
			detail = append(detail, embed(2, d.Value)...)
		}
		encoded = append(encoded, embed(3, detail)...)
	}
	return n + field("grpc-status-details-bin", base64.RawStdEncoding.EncodeToString(encoded))
}

// maxTrailers is how many bytes the trailer fields of a status that is read
// from a response take at the most.
const maxTrailers = 7 << 10

// TestStatusFitsTheTrailers reads statuses with more of everything than the
// trailer fields of a response carry.
func TestStatusFitsTheTrailers(t *testing.T) {
	s := newService(t, broken)
	b, _ := s.table.Find("GET", "/")
	read := func(t *testing.T, body string) *transcode.Status {
		t.Helper()
		res := &transcode.Response{Status: 503, ContentType: []string{"application/json"}, Body: []byte(body)}
		_, got, err := readResponse(t, s.t, nil, b, res, noLimit)
		if err != nil || got.Code != transcode.Unavailable {
			t.Fatalf("ReadResponse(%.200s) = %+v, %v", body, got, err)
		}
		if n := trailerFields(got); n > maxTrailers {
			t.Errorf("the status of %.200s takes %d bytes of trailer fields, more than %d", body, n, maxTrailers)
		}
		return got
	}
	list := func(n int, element string) string { return strings.Repeat(element+",", n-1) + element }
	const problem = `{"@type":"x/t.Problem","item":"a"}`
	for _, tt := range []struct {
		name, message, details string
		// want is how many details there are.
		want int
	}{
		{"thousands of empty elements", "m", list(50_000, `{}`), 0},
		{"thousands of elements without a type", "m", list(50_000, `{"@type":""}`), 0},
		{"thousands of elements that are no object", "m", list(50_000, `0`), 0},
		{"thousands of elements of a type that nobody declares", "m", list(50_000, `{"@type":"x","a":0}`), 0},
		{"thousands of the smallest details", "m", list(50_000, `{"@type":"/t.Problem"}`), 64},
		{"thousands of the smallest details of any type", "m", list(50_000, `{"@type":"x"}`), 64},
		{"a detail behind 63 elements that are left out", "m", list(63, `{}`) + "," + problem, 1},
		{"a detail behind 64 elements that are left out", "m", list(64, `{}`) + "," + problem, 0},
		// 5,267 bytes of the encoded status have room in base64, of which the code
		// and the message take 5 and each detail 119.
		{"no room for all of 64 details", "m", list(64, `{"@type":"x/t.Problem","item":"`+strings.Repeat("a", 100)+`"}`), 44},
		// 3,168 bytes have room, of which the message takes 2,803 and each detail 20.
		{"no room for all details beside the message", strings.Repeat("a", 2800), list(64, problem), 18},
		{"no room beside a message that is cut", strings.Repeat("a", 8000), problem, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := read(t, `{"code":14,"message":"`+tt.message+`","details":[`+tt.details+`]}`)
			if len(got.Details) != tt.want {
				t.Errorf("the status has %d details, want %d", len(got.Details), tt.want)
			}
		})
	}
	t.Run("a detail that ends at the bound, and one a byte over", func(t *testing.T) {
		exact := 0
		for message := range 4 {
			for size := 5200; size < 5400; size++ {
				status := transcode.Status{
					Code: transcode.Unavailable, Message: strings.Repeat("m", message),
					Details: []transcode.Detail{{TypeURL: "x/t.Problem", Value: embed(1, bytes.Repeat([]byte("a"), size))}},
				}
				n := trailerFields(&status)
				if n == maxTrailers {
					exact++
				}
				got := read(t, `{"code":14,"message":"`+status.Message+`","details":[{"@type":"x/t.Problem","item":"`+strings.Repeat("a", size)+`"}]}`)
				if kept := len(got.Details) == 1; kept != (n <= maxTrailers) {
					t.Errorf("a detail that takes the trailer fields to %d bytes is in the status: %t", n, kept)
				}
			}
		}
		if exact == 0 {
			t.Error("no detail ends at the bound")
		}
	})
	t.Run("a message that ends at the bound, and one a byte over", func(t *testing.T) {
		const room = maxTrailers - 45 - 44
		for _, tt := range []struct{ message, want string }{
			{strings.Repeat("a", room), strings.Repeat("a", room)},
			{strings.Repeat("a", room+1), strings.Repeat("a", room)},
			{strings.Repeat("a", room-3) + "%", strings.Repeat("a", room-3) + "%"},
			{strings.Repeat("a", room-2) + "%", strings.Repeat("a", room-2)},
			{strings.Repeat("a", room-9) + "\u2028", strings.Repeat("a", room-9) + "\u2028"},
			{strings.Repeat("a", room-8) + "\u2028", strings.Repeat("a", room-8)},
		} {
			if got := read(t, `{"code":14,"message":"`+tt.message+`"}`); got.Message != tt.want {
				t.Errorf("a message of %d bytes has %d in the status, want %d", len(tt.message), len(got.Message), len(tt.want))
			}
		}
	})
}
