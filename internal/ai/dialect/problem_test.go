// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect/eventstream"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/problem"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// requestID is the one of every problem in these tests.
const requestID = "4bf92f3577b34da6a3ce929d0e0e4736"

// problemOf returns the problem of a code that has several statuses, or none.
func problemOf(code string, status int, detail string) problem.Problem {
	return problem.Problem{
		Title: http.StatusText(status), Status: status, Code: code, RequestID: requestID, Detail: detail,
	}
}

// surfaces returns an endpoint for every shape of an error.
func surfaces() map[string]Endpoint {
	return map[string]Endpoint{
		"openai":    {Dialect: v1alpha1.AIDialectOpenAI, API: APIChat},
		"responses": {Dialect: v1alpha1.AIDialectOpenAI, API: APIResponses},
		"mistral":   {Dialect: v1alpha1.AIDialectMistral, API: APIChat},
		"anthropic": {Dialect: v1alpha1.AIDialectAnthropic, API: APIMessages},
		"gemini":    {Dialect: v1alpha1.AIDialectGemini, API: APIGemini},
		"bedrock":   {Dialect: v1alpha1.AIDialectBedrock, API: APIConverse},
		"invoke":    {Dialect: v1alpha1.AIDialectBedrock, API: APIInvoke},
		"ollama":    {Dialect: v1alpha1.AIDialectOllama, API: APIOllama},
	}
}

// TestProblem: the body of an error is a problem document with the members in
// front that the clients of the API read, and they say the field that a refusal
// is about where the API has a place for it.
func TestProblem(t *testing.T) {
	const (
		field = `messages[0].name`
		said  = `Bad Request: messages[0].name has \"no\" place (RZ-AI-002)`
		doc   = `"title":"Bad Request","status":400,"code":"RZ-AI-002","requestId":"` + requestID + `","detail":"messages[0].name has \"no\" place"}`
		chat  = `{"error":{"message":"` + said + `","type":"invalid_request_error","param":"messages[0].name","code":"RZ-AI-002"},`
	)
	want := map[string]string{
		"openai":    chat + doc,
		"responses": chat + doc,
		"mistral":   chat + `"object":"error","message":"` + said + `","type":"invalid_request_error","param":"messages[0].name","raw_status_code":400,` + doc,
		"anthropic": `{"type":"error","error":{"type":"invalid_request_error","message":"` + said + `","details":{"error_code":"RZ-AI-002"}},"request_id":"` + requestID + `",` + doc,
		"gemini":    `{"error":{"code":400,"message":"` + said + `","status":"INVALID_ARGUMENT"},` + doc,
		"bedrock":   `{"message":"` + said + `",` + doc,
		"invoke":    `{"message":"` + said + `",` + doc,
		"ollama":    `{"error":"` + said + `",` + doc,
	}
	p := problemOf("RZ-AI-002", http.StatusBadRequest, `messages[0].name has "no" place`)
	for name, e := range surfaces() {
		header, body := e.Problem(p, field)
		if string(body) != want[name] {
			t.Errorf("%s: the body is\n%s, want\n%s", name, body, want[name])
		}
		if !strictJSON(string(body)) {
			t.Errorf("%s: the body is no strict JSON", name)
		}
		var wanted http.Header
		if e.Dialect == v1alpha1.AIDialectBedrock {
			wanted = http.Header{"X-Amzn-Errortype": {"ValidationException"}}
		}
		if !maps.EqualFunc(header, wanted, slices.Equal[[]string]) {
			t.Errorf("%s: the header fields are %v, want %v", name, header, wanted)
		}
	}
	// Without a field and a detail there is nothing to say of them, and a client
	// of the façade gets what one of OpenAI gets.
	_, body := (Endpoint{Dialect: v1alpha1.AIDialectOpenAI, API: APIChat}).Problem(problem.New("RZ-AI-001", requestID), "")
	if want := `{"error":{"message":"Not Found (RZ-AI-001)","type":"invalid_request_error","param":null,"code":"RZ-AI-001"},` +
		`"title":"Not Found","status":404,"code":"RZ-AI-001","requestId":"` + requestID + `"}`; string(body) != want {
		t.Errorf("the body is\n%s, want\n%s", body, want)
	}
}

// TestProblemSaysTheStatus: every API names an error by its status in words of
// its own, and there is one for each status that a registered code has.
func TestProblemSaysTheStatus(t *testing.T) {
	for _, c := range []struct {
		status                                          int
		openai, mistral, anthropic, google, aws, stream string
	}{
		{400, "invalid_request_error", "invalid_request_error", "invalid_request_error", "INVALID_ARGUMENT", "ValidationException", "validationException"},
		{401, "invalid_request_error", "invalid_request_error", "authentication_error", "UNAUTHENTICATED", "AccessDeniedException", "validationException"},
		{402, "invalid_request_error", "invalid_request_error", "billing_error", "RESOURCE_EXHAUSTED", "ValidationException", "validationException"},
		{403, "invalid_request_error", "invalid_request_error", "permission_error", "PERMISSION_DENIED", "AccessDeniedException", "validationException"},
		{404, "invalid_request_error", "invalid_request_error", "not_found_error", "NOT_FOUND", "ResourceNotFoundException", "validationException"},
		{405, "invalid_request_error", "invalid_request_error", "invalid_request_error", "INVALID_ARGUMENT", "ValidationException", "validationException"},
		{408, "invalid_request_error", "invalid_request_error", "invalid_request_error", "INVALID_ARGUMENT", "ModelTimeoutException", "validationException"},
		{409, "invalid_request_error", "invalid_request_error", "conflict_error", "ABORTED", "ValidationException", "validationException"},
		{413, "invalid_request_error", "invalid_request_error", "request_too_large", "INVALID_ARGUMENT", "ValidationException", "validationException"},
		{416, "invalid_request_error", "invalid_request_error", "invalid_request_error", "INVALID_ARGUMENT", "ValidationException", "validationException"},
		{421, "invalid_request_error", "invalid_request_error", "invalid_request_error", "INVALID_ARGUMENT", "ValidationException", "validationException"},
		{426, "invalid_request_error", "invalid_request_error", "invalid_request_error", "INVALID_ARGUMENT", "ValidationException", "validationException"},
		{429, "rate_limit_error", "rate_limited", "rate_limit_error", "RESOURCE_EXHAUSTED", "ThrottlingException", "throttlingException"},
		{431, "invalid_request_error", "invalid_request_error", "invalid_request_error", "INVALID_ARGUMENT", "ValidationException", "validationException"},
		{500, "server_error", "internal_server_error", "api_error", "INTERNAL", "InternalServerException", "internalServerException"},
		{501, "server_error", "internal_server_error", "api_error", "INTERNAL", "InternalServerException", "internalServerException"},
		{502, "server_error", "internal_server_error", "api_error", "UNAVAILABLE", "ModelErrorException", "modelStreamErrorException"},
		{503, "service_unavailable_error", "internal_server_error", "overloaded_error", "UNAVAILABLE", "ServiceUnavailableException", "serviceUnavailableException"},
		{504, "server_error", "internal_server_error", "timeout_error", "DEADLINE_EXCEEDED", "ModelTimeoutException", "modelStreamErrorException"},
	} {
		p := problemOf("RZ-AI-005", c.status, "")
		read := func(name string) (doc struct {
			Error struct{ Type, Status string }
			Type  string
		},
		) {
			_, body := surfaces()[name].Problem(p, "")
			if err := json.Unmarshal(body, &doc); err != nil {
				t.Fatalf("%s: %v", body, err)
			}
			return doc
		}
		for name, want := range map[string]string{"openai": c.openai, "responses": c.openai, "mistral": c.mistral, "anthropic": c.anthropic} {
			if doc := read(name); doc.Error.Type != want {
				t.Errorf("%s names a %d %s, want %s", name, c.status, doc.Error.Type, want)
			}
		}
		if doc := read("mistral"); doc.Type != c.mistral {
			t.Errorf("mistral names a %d %s beside the error, want %s", c.status, doc.Type, c.mistral)
		}
		if doc := read("gemini"); doc.Error.Status != c.google {
			t.Errorf("gemini names a %d %s, want %s", c.status, doc.Error.Status, c.google)
		}
		for _, name := range []string{"bedrock", "invoke"} {
			header, body := surfaces()[name].Problem(p, "")
			if got := header.Get("x-amzn-errortype"); got != c.aws {
				t.Errorf("%s names a %d %s, want %s", name, c.status, got, c.aws)
			}
			m, err := eventstream.Parse(NewReader(streamOf(v1alpha1.AIDialectBedrock, surfaces()[name].API), FramingEvents, AnswerOptions{}).Problem(p))
			if err != nil {
				t.Fatal(err)
			}
			want := c.stream
			if name == "invoke" && c.aws == "ModelTimeoutException" {
				// A stream of InvokeModel has an exception for a model that took too long.
				want = "modelTimeoutException"
			}
			if got := string(m.Text(eventstream.HeaderExceptionType)); got != want || !bytes.Equal(m.Payload, body) {
				t.Errorf("a stream of %s names a %d %s, want %s, with %s", name, c.status, got, want, m.Payload)
			}
		}
	}
	for _, code := range errcode.All() {
		if s := code.Status; s != 0 && http.StatusText(s) == "" {
			t.Errorf("%s has the status %d", code.ID, s)
		}
	}
}

// TestProblemOfAnyText: what the caller puts into a problem does not break the
// JSON text, nor the lines of the stream around it.
func TestProblemOfAnyText(t *testing.T) {
	p := problemOf("RZ-AI-002", http.StatusBadRequest, "a\"b\\c\r\nd\xff\u2028e")
	const want = "Bad Request: a\"b\\c\r\nd?\u2028e (RZ-AI-002)"
	for name, e := range surfaces() {
		_, body := e.Problem(p, "f\xff\n")
		if !strictJSON(string(body)) || bytes.ContainsAny(body, "\r\n") {
			t.Errorf("%s: %s", name, body)
		}
		var doc struct {
			Error   json.RawMessage
			Message string
		}
		if err := json.Unmarshal(body, &doc); err != nil {
			t.Fatal(err)
		}
		said := struct{ Message string }{doc.Message}
		if name == "ollama" {
			if err := json.Unmarshal(doc.Error, &said.Message); err != nil {
				t.Fatal(err)
			}
		} else if len(doc.Error) > 0 {
			if err := json.Unmarshal(doc.Error, &said); err != nil {
				t.Fatal(err)
			}
		}
		if said.Message != want {
			t.Errorf("%s says %q, want %q", name, said.Message, want)
		}
	}
}

// TestReaderProblem: the frame that ends a stream is what the clients of the API
// take for an error, in the framing of the stream.
func TestReaderProblem(t *testing.T) {
	const (
		said = `Bad Gateway (RZ-AI-009)`
		doc  = `"title":"Bad Gateway","status":502,"code":"RZ-AI-009","requestId":"` + requestID + `"}`
		chat = `{"error":{"message":"` + said + `","type":"server_error","param":null,"code":"RZ-AI-009"},`
	)
	p := problemOf("RZ-AI-009", http.StatusBadGateway, "")
	stream := func(name string) Format { return streamOf(surfaces()[name].Dialect, surfaces()[name].API) }
	array := stream("gemini")
	array.Array = true
	for _, c := range []struct {
		name   string
		format Format
		want   string
	}{
		{"openai", stream("openai"), "event: error\ndata: " + chat + doc + "\n\n"},
		{
			"responses", stream("responses"),
			"event: error\ndata: " + chat + `"type":"error","sequence_number":0,"message":"` + said + `","param":null,` + doc + "\n\n",
		},
		{
			"mistral", stream("mistral"),
			"event: error\ndata: " + strings.Replace(chat, "server_error", "internal_server_error", 1) +
				`"object":"error","message":"` + said + `","type":"internal_server_error","param":null,"raw_status_code":502,` + doc + "\n\n",
		},
		{
			"anthropic", stream("anthropic"),
			`event: error` + "\n" + `data: {"type":"error","error":{"type":"api_error","message":"` + said +
				`","details":{"error_code":"RZ-AI-009"}},"request_id":"` + requestID + `",` + doc + "\n\n",
		},
		{"gemini", stream("gemini"), `data: {"error":{"code":502,"message":"` + said + `","status":"UNAVAILABLE"},` + doc + "\n\n"},
		{"gemini array", array, `,{"error":{"code":502,"message":"` + said + `","status":"UNAVAILABLE"},` + doc + "]"},
		{"ollama", stream("ollama"), `{"error":"` + said + `",` + doc + "\n"},
		{"ollama of the façade", streamOf(v1alpha1.AIDialectOllama, APIChat), "event: error\ndata: " + chat + doc + "\n\n"},
	} {
		if got := NewReader(c.format, c.format.Framing(""), AnswerOptions{}).Problem(p); string(got) != c.want {
			t.Errorf("%s: the frame is\n%s, want\n%s", c.name, got, c.want)
		}
	}
	if got := NewReader(stream("openai"), FramingNone, AnswerOptions{}).Problem(p); got != nil {
		t.Errorf("behind the start of a document stands %s", got)
	}
}

// TestReaderProblemReadsAsOne: wherever a stream breaks off between two frames,
// and also where the last one has lost the line ends behind it, the client gets
// every frame before and then one that it reads as a failure with the status of
// the problem. A client is a Reader here, as it is where one Node calls another.
func TestReaderProblemReadsAsOne(t *testing.T) {
	p := problemOf("RZ-AI-009", http.StatusBadGateway, "")
	for _, f := range answerFixtures() {
		if f.framing() == FramingNone {
			continue
		}
		t.Run(f.file, func(t *testing.T) {
			all := frames(t, f.framing(), f.body(t))
			for n := 1; n <= len(all); n++ {
				ends := []string{""}
				switch f.framing() {
				case FramingSSE:
					ends = append(ends, "\n", "\n\n")
				case FramingLines:
					ends = append(ends, "\n")
				default:
				}
				for _, end := range ends {
					sent := slices.Clone(all[:n])
					if last := bytes.TrimRight(sent[n-1], "\r\n"); end != "" {
						sent[n-1] = append(slices.Clone(last), "\n\n"[len(end):]...)
						if f.framing() == FramingLines {
							sent[n-1] = last
						}
					}
					r := NewReader(f.format(), f.framing(), AnswerOptions{})
					for _, frame := range sent {
						if _, err := r.Read(frame); err != nil {
							t.Fatal(err)
						}
					}
					last := r.Problem(p)
					if slices.ContainsFunc(sent, func(frame []byte) bool { return string(bytes.TrimSpace(frame)) == "]" }) {
						if last != nil {
							t.Fatalf("behind the array stands %s", last)
						}
						continue
					}
					got := frames(t, f.framing(), slices.Concat(slices.Concat(sent...), last))
					want := n + 1
					if f.framing() == FramingArray {
						// The bracket that ends the array is a frame of its own.
						want++
					}
					if len(got) != want {
						t.Fatalf("%d frames without %q at the end and a problem are %d:\n%q", n, end, len(got), got)
					}
					client := NewReader(f.format(), f.framing(), AnswerOptions{})
					for i, frame := range got {
						e, err := client.Read(frame)
						if err != nil {
							t.Fatalf("frame %d is %v:\n%s", i, err, frame)
						}
						if i == n && (e.Failure == nil || e.Failure.Status != p.Status) {
							t.Fatalf("the client reads %+v in\n%s", e.Failure, frame)
						}
					}
				}
			}
		})
	}
}

// TestLacks: a line may end with a line feed, a carriage return or both, and an
// event needs an empty one behind it. A blank rest of lines needs nothing more,
// for a line of nothing but space is no JSON text.
func TestLacks(t *testing.T) {
	for _, c := range []struct {
		framing     Framing
		frame, want string
	}{
		{FramingSSE, "data: a\n\n", ""},
		{FramingSSE, "data: a\r\n\r\n", ""},
		{FramingSSE, "data: a\r\r", ""},
		{FramingSSE, "data: a\n\r\n", ""},
		{FramingSSE, "data: a\n", "\n"},
		{FramingSSE, "data: a\r\n", "\n"},
		{FramingSSE, "data: a\r", "\n"},
		{FramingSSE, "data: a", "\n\n"},
		{FramingLines, "{}\n", ""},
		{FramingLines, "{}\r\n", ""},
		{FramingLines, "{}", "\n"},
		{FramingLines, "{} ", "\n"},
		{FramingLines, "  ", ""},
		{FramingArray, "]", ""},
		{FramingEvents, "a", ""},
		{FramingNone, "{}", ""},
	} {
		if got := lacks(c.framing, []byte(c.frame)); got != c.want {
			t.Errorf("a frame %q of %s lacks %q, want %q", c.frame, c.framing, got, c.want)
		}
	}
}

// TestReaderProblemBehindAnArray: once the bracket that ends the array is out,
// also with a line end after it, nothing can be said any more.
func TestReaderProblemBehindAnArray(t *testing.T) {
	f := streamOf(v1alpha1.AIDialectGemini, APIGemini)
	f.Array = true
	r := NewReader(f, FramingArray, AnswerOptions{})
	for _, frame := range []string{`[{"candidates":[{"content":{"parts":[{"text":"a]"}]}}]}`, "\n]", "\r\n"} {
		open := r.Problem(problemOf("RZ-AI-009", http.StatusBadGateway, "")) != nil
		if open != (frame != "\r\n") {
			t.Errorf("before %q a problem can be said: %v", frame, open)
		}
		if _, err := r.Read([]byte(frame)); err != nil {
			t.Fatal(err)
		}
	}
	if got := r.Problem(problemOf("RZ-AI-009", http.StatusBadGateway, "")); got != nil {
		t.Errorf("behind the array stands %s", got)
	}
}

// TestReaderProblemCountsOn: the events of Responses have numbers, and that of
// the Node has the one behind the last event that the client has got. One that the
// provider has sent and nobody passes on, for it is over the cap or a Policy blocks
// it, is no reason to leave a number out.
func TestReaderProblemCountsOn(t *testing.T) {
	r := NewReader(streamOf(v1alpha1.AIDialectOpenAI, APIResponses), FramingSSE, AnswerOptions{})
	read := func(number string, sent bool) int64 {
		t.Helper()
		e, err := r.Read(frameOf(t, FramingSSE, `{"type":"response.output_text.delta","output_index":0,"content_index":0,"delta":"a"`+number+`}`))
		if err != nil {
			t.Fatal(err)
		}
		if sent {
			r.Sent(e)
		}
		var event struct {
			Number *int64 `json:"sequence_number"`
		}
		_, data, _ := bytes.Cut(r.Problem(problemOf("RZ-AI-008", http.StatusBadGateway, "")), []byte("data: "))
		if err := json.Unmarshal(data, &event); err != nil || event.Number == nil {
			t.Fatalf("%s: %v", data, err)
		}
		return *event.Number
	}
	for _, c := range []struct {
		number string
		sent   bool
		want   int64
	}{
		{"", true, 0},
		{`,"sequence_number":0`, false, 0},
		{"", true, 1},
		{`,"sequence_number":1`, true, 2},
		{`,"sequence_number":7`, true, 8},
		{"", true, 8},
		{`,"sequence_number":"9"`, true, 8},
		{`,"sequence_number":8`, false, 8},
		{`,"sequence_number":9`, false, 8},
		{`,"sequence_number":` + strconv.FormatInt(math.MaxInt64, 10), true, math.MaxInt64},
	} {
		if got := read(c.number, c.sent); got != c.want {
			t.Errorf("behind an event with %q, which the client got: %t, the number is %d, want %d", c.number, c.sent, got, c.want)
		}
	}
}

// TestTranslatorProblem: the client of the façade gets the error event of Chat
// Completions, whatever the provider speaks, and none in an answer that is one
// document.
func TestTranslatorProblem(t *testing.T) {
	p := problemOf("RZ-AI-009", http.StatusBadGateway, "")
	want := string(NewReader(streamOf(v1alpha1.AIDialectOpenAI, APIChat), FramingSSE, AnswerOptions{}).Problem(p))
	for _, to := range targets() {
		d := to.dialect
		f := answerOf(d, true)
		tr := NewTranslator(f, f.Framing(""), options())
		if got := string(tr.Problem(p)); got != want {
			t.Errorf("%s: the frame is\n%s, want\n%s", d, got, want)
		}
		if got := NewTranslator(f, FramingNone, options()).Problem(p); string(got) != want {
			t.Errorf("%s: behind chunks of a document the frame is\n%s, want\n%s", d, got, want)
		}
		if got := NewTranslator(answerOf(d, false), FramingNone, options()).Problem(p); got != nil {
			t.Errorf("%s: behind a document stands %s", d, got)
		}
	}
	// A frame of OpenAI passes with the line ends it has.
	f := answerOf(v1alpha1.AIDialectOpenAI, true)
	tr := NewTranslator(f, FramingSSE, options())
	if _, err := tr.Read([]byte(`data: {"choices":[{"index":0,"delta":{"content":"a"}}]}`)); err != nil {
		t.Fatal(err)
	}
	if got := string(tr.Problem(p)); got != "\n\n"+want {
		t.Errorf("behind an event without its end the frame is\n%q, want\n%q", got, "\n\n"+want)
	}
}

// TestMatchSaysTheAPI: a request that names no operation still gets an error in
// the shape of the API of its dialect.
func TestMatchSaysTheAPI(t *testing.T) {
	for _, c := range []struct {
		dialect      v1alpha1.AIDialect
		method, path string
		want         API
	}{
		{v1alpha1.AIDialectOpenAI, "POST", "/v1/files", APIChat},
		{v1alpha1.AIDialectOpenAI, "GET", responsesPath, APIResponses},
		{v1alpha1.AIDialectMistral, "POST", responsesPath, APIChat},
		{v1alpha1.AIDialectAnthropic, "POST", chatPath, APIMessages},
		{v1alpha1.AIDialectGemini, "POST", "/v1beta/files", APIGemini},
		{v1alpha1.AIDialectBedrock, "POST", "/model/m/invoke-with-bidirectional-stream", APIConverse},
		{v1alpha1.AIDialectBedrock, "GET", invokePath, APIInvoke},
		{v1alpha1.AIDialectOllama, "DELETE", "/api/chat", APIOllama},
	} {
		e, err := Match(c.dialect, c.method, c.path)
		var refusal *Refusal
		if !errors.As(err, &refusal) || e.Dialect != c.dialect || e.API != c.want {
			t.Errorf("Match(%s, %s, %s) = %+v, %v, want the API %s", c.dialect, c.method, c.path, e, err, c.want)
		}
	}
}

// TestRefusalDetail: the client learns the field and what is wrong with it. The
// cause may quote the request and is for nobody but the caller.
func TestRefusalDetail(t *testing.T) {
	for _, c := range []struct {
		refusal       Refusal
		detail, whole string
	}{
		{Refusal{Field: "query.alt", Reason: "is unknown"}, "query.alt is unknown", "RZ-AI-002: query.alt is unknown"},
		{
			Refusal{Reason: "is not strict JSON", Err: fmt.Errorf("a %q", "secret")},
			"the body is not strict JSON", `RZ-AI-002: the body is not strict JSON: a "secret"`,
		},
	} {
		if got := c.refusal.Detail(); got != c.detail {
			t.Errorf("Detail() = %q, want %q", got, c.detail)
		}
		if got := c.refusal.Error(); got != c.whole {
			t.Errorf("Error() = %q, want %q", got, c.whole)
		}
	}
}
