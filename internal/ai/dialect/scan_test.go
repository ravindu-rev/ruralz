// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// scan sends the pieces of an answer through a Scanner, and returns what the
// client gets.
func scan(tb testing.TB, f Format, o AnswerOptions, pieces ...[]byte) ([]byte, *Scanner, error) {
	tb.Helper()
	s := NewScanner(f, o)
	var out []byte
	for _, p := range pieces {
		out = append(out, s.Feed(p)...)
		checkScannerBounds(tb, s)
	}
	err := s.Close()
	if again := s.Close(); again != err { //nolint:errorlint // the very same error
		tb.Fatalf("Close returns %v, and then %v", err, again)
	}
	return out, s, err
}

// checkScannerBounds checks that a Scanner keeps no more than its bounds.
func checkScannerBounds(tb testing.TB, s *Scanner) {
	tb.Helper()
	if len(s.text) > scanText || len(s.digest) > digestLimit+scanText+len(s.levels) || len(s.levels) > jsonval.MaxDepthLimit ||
		len(s.path) > digestPath+digestText+len(".[]") {
		tb.Fatalf("a Scanner keeps a text of %d bytes, a digest of %d, %d levels and a path of %d", len(s.text), len(s.digest), len(s.levels), len(s.path))
	}
}

// wholeAnswers returns the fixtures that are one JSON document.
func wholeAnswers() []answerFixture {
	var out []answerFixture
	for _, f := range answerFixtures() {
		if f.framing() == FramingNone {
			out = append(out, f)
		}
	}
	return out
}

// checkScanner checks that a Scanner says of an answer what a Reader says of
// it, wherever the body is cut in two, and puts the same tags into it.
func checkScanner(tb testing.TB, f Format, body []byte, cuts ...int) {
	tb.Helper()
	o := AnswerOptions{Tag: tagOf, StoredIDs: []string{"resp_0", "mcpr_4"}}
	strict := len(body) < digestBytes && jsonval.Validate(body, jsonval.ScanOptions{MaxDepth: jsonval.MaxDepthLimit}) == nil
	r := NewReader(f, FramingNone, o)
	e, failed := r.Read(body)
	for _, cut := range cuts {
		cut = min(cut, len(body))
		out, s, err := scan(tb, f, o, body[:cut], body[cut:])
		if !strict {
			// A Scanner looks at no more of the syntax than it needs to.
			continue
		}
		if (err == nil) != (failed == nil) || err != nil && !errors.Is(err, ErrMalformed) {
			tb.Fatalf("cut at %d: a Scanner returns %v and a Reader %v", cut, err, failed)
		}
		if err != nil {
			continue
		}
		if s.Outcome != r.Outcome {
			tb.Fatalf("cut at %d, %q: a Scanner says %+v and a Reader %+v", cut, body, s.Outcome, r.Outcome)
		}
		if (s.Failure == nil) != (e.Failure == nil) || s.Failure != nil && *s.Failure != *e.Failure {
			tb.Fatalf("cut at %d, %q: a Scanner reports %+v and a Reader %+v", cut, body, s.Failure, e.Failure)
		}
		want, err := e.Bytes()
		if err != nil {
			tb.Fatal(err)
		}
		if !bytes.Equal(out, want) && !bytes.Contains(body, []byte("container_id")) {
			// The tag of a container needs the type of its item in front of it.
			tb.Fatalf("cut at %d: a Scanner sends %q and a Reader %q", cut, out, want)
		}
	}
}

// TestScannerReadsLikeAReader cuts every documented answer at every byte, and
// feeds it byte by byte.
func TestScannerReadsLikeAReader(t *testing.T) {
	for _, f := range wholeAnswers() {
		t.Run(f.file, func(t *testing.T) {
			body := f.body(t)
			cuts := make([]int, len(body)+1)
			for i := range cuts {
				cuts[i] = i
			}
			checkScanner(t, f.format(), body, cuts...)

			o := AnswerOptions{Tag: tagOf, StoredIDs: []string{"resp_0", "mcpr_4"}}
			e, err := NewReader(f.format(), FramingNone, o).Read(body)
			if err != nil {
				t.Fatal(err)
			}
			want, err := e.Bytes()
			if err != nil {
				t.Fatal(err)
			}
			out, _, err := scan(t, f.format(), o, bytes.SplitAfter(body, nil)...)
			if err != nil || !bytes.Equal(out, want) {
				t.Errorf("byte by byte a Scanner sends %q, %v, want %q", out, err, want)
			}
		})
	}
}

// TestScannerPassesTheBody: without a tag to put into it, a piece of the body
// goes on as it came, without a copy.
func TestScannerPassesTheBody(t *testing.T) {
	for _, f := range wholeAnswers() {
		body := f.body(t)
		s := NewScanner(f.format(), AnswerOptions{})
		for at := 0; at < len(body); at += 100 {
			p := body[at:min(at+100, len(body))]
			if out := s.Feed(p); len(out) != len(p) || &out[0] != &p[0] {
				t.Fatalf("%s: %q becomes %q", f.file, p, out)
			}
		}
		if err := s.Close(); err != nil {
			t.Errorf("%s: %v", f.file, err)
		}
	}
}

// longAnswer is an answer with many parts, and what a Scanner is to say of it.
type longAnswer struct {
	name   string
	format Format
	body   []byte
	stop   Stop
	usage  ai.Usage
}

// longAnswers returns an answer of every API with n parts of some length
// before its end.
func longAnswers(n int) []longAnswer {
	whole := func(d v1alpha1.AIDialect, a API, op Operation) Format {
		return Format{Dialect: d, API: a, Operation: op}
	}
	many := func(part string) string { return strings.Repeat(part+",", n-1) + part }
	const long = `a text that is longer than any word of an API, so that nobody takes it for one, with \"quotes\" and other escapes \ud83d\ude00\n`
	return []longAnswer{
		{
			"Chat", whole(v1alpha1.AIDialectOpenAI, APIChat, OpGenerate),
			[]byte(`{"choices":[{"index":0,"logprobs":{"content":[` + many(`{"token":"a","logprob":-1}`) + `]},"message":{"content":"` + long +
				`","tool_calls":[` + many(`{"function":{"name":"f","arguments":"{}"}}`) + `]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":7,"completion_tokens":5}}`),
			StopTool,
			ai.Usage{Input: 7, Output: 5},
		},
		{
			"Responses", whole(v1alpha1.AIDialectOpenAI, APIResponses, OpGenerate),
			[]byte(`{"status":"completed","instructions":[` + many(`{"type":"message","content":"`+long+`"}`) + `],"tools":[` + many(`{"type":"function","name":"f"}`) +
				`],"output":[` + many(`{"type":"web_search_call","action":{"type":"search","query":"`+long+`"}}`) +
				`,{"type":"function_call","name":"f","arguments":"{}"}],"usage":{"input_tokens":7,"output_tokens":5}}`),
			StopTool,
			ai.Usage{Input: 7, Output: 5, WebSearches: int64(n)},
		},
		{
			"Messages", whole(v1alpha1.AIDialectAnthropic, APIMessages, OpGenerate),
			[]byte(`{"content":[` + many(`{"type":"text","text":"`+long+`","citations":[{"cited_text":"a"}]}`) +
				`],"stop_reason":"max_tokens","usage":{"input_tokens":7,"output_tokens":5}}`),
			StopLength,
			ai.Usage{Input: 7, Output: 5},
		},
		{
			"Gemini", whole(v1alpha1.AIDialectGemini, APIGemini, OpGenerate),
			[]byte(`{"candidates":[{"content":{"parts":[` + many(`{"text":"`+long+`","thought":true}`) +
				`]},"finishReason":"MAX_TOKENS"}],"usageMetadata":{"promptTokenCount":7,"candidatesTokenCount":5}}`),
			StopLength,
			ai.Usage{Input: 7, Output: 5},
		},
		{
			"Converse", whole(v1alpha1.AIDialectBedrock, APIConverse, OpGenerate),
			[]byte(`{"trace":{"guardrail":{"modelOutput":[` + many(`"`+long+`"`) + `]}},"output":{"message":{"content":[` + many(`{"toolUse":{"toolUseId":"a","name":"f","input":{"a":[1,2,3],"b":"`+long+`"}}}`) +
				`]}},"stopReason":"tool_use","usage":{"inputTokens":7,"outputTokens":5}}`),
			StopTool,
			ai.Usage{Input: 7, Output: 5},
		},
		{
			"Ollama", whole(v1alpha1.AIDialectOllama, APIOllama, OpGenerate),
			[]byte(`{"logprobs":[` + many(`{"token":"a","logprob":-1}`) + `],"message":{"content":"` + long + `","images":[` + many(`"AAAA"`) +
				`]},"done":true,"done_reason":"length","prompt_eval_count":7,"eval_count":5}`),
			StopLength,
			ai.Usage{Input: 7, Output: 5},
		},
		{
			"embeddings", whole(v1alpha1.AIDialectOpenAI, APIChat, OpEmbed),
			[]byte(`{"data":[` + many(`{"index":0,"embedding":[`+strings.Repeat("-0.017,", 30)+`1]}`) + `],"usage":{"prompt_tokens":7}}`),
			StopNone,
			ai.Usage{Input: 7},
		},
		{
			"InvokeModel", whole(v1alpha1.AIDialectBedrock, APIInvoke, OpGenerate),
			[]byte(`{"amazon-bedrock-trace":{"guardrail":{"outputs":[` + many(`{"g":{"wordPolicy":{"customWords":[{"match":"`+long+`","action":"BLOCKED"}]}}}`) +
				`]}},"content":[` + many(`{"type":"text","text":"`+long+`"}`) +
				`],"stop_reason":"end_turn","usage":{"input_tokens":7,"output_tokens":5},"amazon-bedrock-guardrailAction":"INTERVENED"}`),
			StopGuardrail,
			ai.Usage{Input: 7, Output: 5},
		},
	}
}

// TestScannerIsBounded: of an answer of any length a Scanner keeps a bounded
// digest, and still finds how it ends, what it used and that it has content.
func TestScannerIsBounded(t *testing.T) {
	for _, c := range longAnswers(20_000) {
		var pieces [][]byte
		for at := 0; at < len(c.body); at += 32 << 10 {
			pieces = append(pieces, c.body[at:min(at+32<<10, len(c.body))])
		}
		out, s, err := scan(t, c.format, AnswerOptions{Tag: tagOf}, pieces...)
		if err != nil || !bytes.Equal(out, c.body) {
			t.Errorf("%s: %d bytes of %d go on, %v", c.name, len(out), len(c.body), err)
			continue
		}
		u, state := s.Usage()
		if s.Stop != c.stop || u != c.usage || state != UsageFinal || s.HasContent != (c.format.Operation == OpGenerate) || !s.Ended {
			t.Errorf("%s: after %d bytes %+v with usage %+v, %s; want the stop %s and %+v", c.name, len(c.body), s.Outcome, u, state, c.stop, c.usage)
		}
	}
	// Names, texts, numbers and nesting without an end, and a path of long
	// names.
	const n = 1 << 20
	generate := Format{Dialect: v1alpha1.AIDialectOpenAI, API: APIResponses, Operation: OpGenerate}
	for name, body := range map[string]string{
		"a name":           `{"` + strings.Repeat("a", n),
		"a text":           `{"id":"` + strings.Repeat("a", n),
		"a text of quotes": `{"id":"` + strings.Repeat(`\"`, n),
		"a number":         `{"id":` + strings.Repeat("1", n),
		"arrays":           strings.Repeat("[", n),
		"objects":          strings.Repeat(`{"output":`, n/10),
		"long names":       strings.Repeat(`{"`+strings.Repeat("a", digestText)+`":`, n/200),
		"errors":           `{"error":[` + strings.Repeat(`"`+strings.Repeat("a", 2000)+`",`, n/2000),
		"items":            `{"output":[{"type":"message","content":[` + strings.Repeat(`{"type":"output_text","text":"a"},`, n/30),
	} {
		var pieces [][]byte
		for at := 0; at < len(body); at += 1000 {
			pieces = append(pieces, []byte(body[at:min(at+1000, len(body))]))
		}
		if out, _, err := scan(t, generate, AnswerOptions{Tag: tagOf}, pieces...); string(out) != body || !errors.Is(err, ErrMalformed) {
			t.Errorf("%s: %d bytes of %d go on, %v, want %v", name, len(out), len(body), err, ErrMalformed)
		}
	}
}

// TestScannerOfBrokenAnswers: an answer that breaks off, or is no JSON, goes
// to the client as it is. What it has said of its usage counts, but not as
// the final usage.
func TestScannerOfBrokenAnswers(t *testing.T) {
	for _, f := range wholeAnswers() {
		body := bytes.TrimSpace(f.body(t))
		full := NewReader(f.format(), FramingNone, AnswerOptions{})
		if _, err := full.Read(body); err != nil {
			t.Fatal(err)
		}
		u, _ := full.Usage()
		for i := range body {
			out, s, err := scan(t, f.format(), AnswerOptions{}, body[:i])
			if !errors.Is(err, ErrMalformed) || !bytes.Equal(out, body[:i]) {
				t.Fatalf("%s: %d bytes: %q, %v, want %v", f.file, i, out, err, ErrMalformed)
			}
			got, state := s.Usage()
			if state == UsageFinal || s.Ended && s.Failure == nil || got.Output > u.Output {
				t.Fatalf("%s: after %d bytes the usage is %+v, %s, and the answer %+v", f.file, i, got, state, s.Outcome)
			}
		}
		if _, s, err := scan(t, f.format(), AnswerOptions{}, body, []byte(" x")); !errors.Is(err, ErrMalformed) {
			t.Errorf("%s: with text behind it: %v, %+v", f.file, err, s.Outcome)
		} else if _, state := s.Usage(); state == UsageFinal {
			t.Errorf("%s: with text behind it the usage is final", f.file)
		}
	}
	chat := Format{Dialect: v1alpha1.AIDialectOpenAI, API: APIChat, Operation: OpGenerate}
	for _, body := range []string{
		"", " ", "<html>gone</html>", `"a"`, "7", "[]", "null", "{", "}", "]", ":", ",", `{"a"}`, `{"a":}`, `{"a":1,}`, `{,}`, `{1:2}`,
		`{"a":[1 2]}`, `{"a":[1,]}`, `{"a":[,1]}`, `{"a":1]`, `{"a":[1}`, `{"a" 1}`, `{"a"::1}`, `{"a":1:2}`, `{"a":1"b":2}`, `{"a":1{}}`,
		`{"usage":{"prompt_tokens":x}}`, `{"error":"a\"}`, `{"error":"\u12"}`, `{"error":"\`, `{"\u12":1}`, `{"id":"\q"}`, "{\"error\":\"\xff\\ud800\"", `{} {}`, `{}}`,
	} {
		if out, _, err := scan(t, chat, AnswerOptions{Tag: tagOf}, []byte(body)); !errors.Is(err, ErrMalformed) || string(out) != body {
			t.Errorf("%q: %q, %v, want %v", body, out, err, ErrMalformed)
		}
	}
	// A list of models has nothing to read.
	if out, _, err := scan(t, Format{Dialect: v1alpha1.AIDialectOpenAI, API: APIChat, Operation: OpModels}, AnswerOptions{}, []byte("[")); err != nil || string(out) != "[" {
		t.Errorf("a list of models: %q, %v", out, err)
	}
}

// TestScannerOfAnError: an error in an answer has the class that a Reader
// gives it, also one with a sentence of any length.
func TestScannerOfAnError(t *testing.T) {
	const context = "This model's maximum context length is 8192 tokens. "
	for _, c := range []struct {
		name, body string
		class      FailureClass
	}{
		{"a code", `{"error":{"message":"x","type":"server_error","code":"rate_limit_exceeded"}}`, FailureRateLimit},
		{"a sentence", `{"error":{"message":"` + context + `","type":"invalid_request_error","code":null}}`, FailureContextWindow},
		{"a long sentence", `{"error":{"message":"` + context + strings.Repeat(`\ud83d\ude00`, 1<<12) + `","type":"invalid_request_error"}}`, FailureContextWindow},
		{"a sentence that comes too late", `{"error":{"message":"` + strings.Repeat("a", 1<<12) + context + `","type":"invalid_request_error"}}`, FailureInvalid},
		{"a long sentence alone", `{"error":"` + context + strings.Repeat("a", 1<<12) + `"}`, FailureContextWindow},
	} {
		f := Format{Dialect: v1alpha1.AIDialectOpenAI, API: APIChat, Operation: OpGenerate}
		checkScanner(t, f, []byte(c.body), 0, len(c.body)/2, 1070, 1075)
		if _, s, err := scan(t, f, AnswerOptions{}, []byte(c.body)); err != nil || s.Failure == nil || s.Failure.Class != c.class {
			t.Errorf("%s: %+v, %v, want the class %s", c.name, s.Failure, err, c.class)
		}
	}
}

// TestScannerOfAContainer: the container of an output item gets its tag
// behind the type of the item, which says whose word the ID is, and none in
// front of it.
func TestScannerOfAContainer(t *testing.T) {
	f := Format{Dialect: v1alpha1.AIDialectOpenAI, API: APIResponses, Operation: OpGenerate}
	for _, c := range []struct{ body, want string }{
		{
			`{"output":[{"type":"code_interpreter_call","container_id":"a"},{"container_id":"b"},{"type":"message","container_id":"c"}]}`,
			`{"output":[{"type":"code_interpreter_call","container_id":"a~TAG"},{"container_id":"b"},{"type":"message","container_id":"c"}]}`,
		},
		{
			`{"output":[{"container_id":"a","type":"code_interpreter_call"}]}`,
			`{"output":[{"container_id":"a","type":"code_interpreter_call"}]}`,
		},
		{
			`{"output":[{"type":"shell_call","container_id":"a","environment":{"container_id":"b"}},{"type":"code_interpreter_call","environment":{"container_id":"c"}}]}`,
			`{"output":[{"type":"shell_call","container_id":"a","environment":{"container_id":"b~TAG"}},{"type":"code_interpreter_call","environment":{"container_id":"c"}}]}`,
		},
	} {
		out, _, err := scan(t, f, AnswerOptions{Tag: func(string) string { return "~TAG" }}, []byte(c.body))
		if err != nil || string(out) != c.want {
			t.Errorf("got  %s, %v\nwant %s", out, err, c.want)
		}
	}
}

// TestScannerBudget: a digest over the memory of the read is an error, and
// the client still gets the body.
func TestScannerBudget(t *testing.T) {
	c := longAnswers(1000)[2]
	out, s, err := scan(t, c.format, AnswerOptions{MaxCost: 1 << 10}, c.body)
	if !errors.Is(err, jsonval.ErrTooLarge) || !bytes.Equal(out, c.body) {
		t.Errorf("%d bytes of %d go on, %v, want %v", len(out), len(c.body), err, jsonval.ErrTooLarge)
	}
	if u, state := s.Usage(); state != UsageNone {
		t.Errorf("the usage is %+v, %s", u, state)
	}
}

// TestScanIsLinear: an answer with twice the parts costs no more than twice
// the steps.
func TestScanIsLinear(t *testing.T) {
	steps := func(n, which int) int64 {
		c := longAnswers(n)[which]
		_, s, err := scan(t, c.format, AnswerOptions{}, c.body)
		if err != nil {
			t.Fatal(err)
		}
		return s.r.index.Visits()
	}
	for i, c := range longAnswers(1) {
		t.Run(c.name, func(t *testing.T) {
			once, twice := steps(1000, i), steps(2000, i)
			if twice > 2*once+100 {
				t.Errorf("1000 parts take %d steps, 2000 parts %d", once, twice)
			}
		})
	}
}
