// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"bytes"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// declaredAPIs returns the names of the constants of type API that api.go declares, the
// first of which is 1.
func declaredAPIs(tb testing.TB) []string {
	tb.Helper()
	file, err := parser.ParseFile(token.NewFileSet(), "api.go", nil, parser.SkipObjectResolution)
	if err != nil {
		tb.Fatal(err)
	}
	var names []string
	for _, d := range file.Decls {
		constants, ok := d.(*ast.GenDecl)
		if !ok || constants.Tok != token.CONST {
			continue
		}
		typed := false
		for _, s := range constants.Specs {
			v := s.(*ast.ValueSpec) //nolint:forcetypeassert // a declaration of constants has no others
			if typ, ok := v.Type.(*ast.Ident); ok {
				typed = typ.Name == "API"
			}
			for _, name := range v.Names {
				if typed {
					names = append(names, name.Name)
				}
			}
		}
	}
	if !slices.Contains(names, "APIChat") || !slices.Contains(names, "APIInvoke") {
		tb.Fatalf("api.go declares the APIs %q", names)
	}
	return names
}

// apiAnswer is an answer that says abc, has used 7 tokens of input and 3 of output and ends
// as the model chose, as an API gives it at once and as a stream.
type apiAnswer struct {
	dialect v1alpha1.AIDialect
	framing Framing
	// document is the answer at once, and stream are the events of the other, which say ab
	// and then c.
	document string
	stream   []string
}

// apiAnswers returns such an answer of every API.
func apiAnswers() map[API]apiAnswer {
	const (
		messages = `{"id":"m","type":"message","role":"assistant","content":[{"type":"text","text":"abc"}],"stop_reason":"end_turn","stop_sequence":null,"usage":{"input_tokens":7,"output_tokens":3}}`
		response = `{"id":"r","status":"completed","output":[{"id":"i","type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","text":"abc","annotations":[]}]}],"usage":{"input_tokens":7,"output_tokens":3}}`
	)
	events := []string{
		`{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":7,"output_tokens":1}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ab"}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"c"}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":3}}`,
		`{"type":"message_stop"}`,
	}
	return map[API]apiAnswer{
		APIChat: {
			v1alpha1.AIDialectOpenAI, FramingSSE,
			`{"id":"c","object":"chat.completion","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"abc"},"finish_reason":"stop"}],"usage":{"prompt_tokens":7,"completion_tokens":3}}`,
			[]string{
				`{"id":"c","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":"ab"},"finish_reason":null}]}`,
				`{"id":"c","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":{"content":"c"},"finish_reason":null}]}`,
				`{"id":"c","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
				`{"id":"c","object":"chat.completion.chunk","model":"m","choices":[],"usage":{"prompt_tokens":7,"completion_tokens":3}}`,
				`[DONE]`,
			},
		},
		APIResponses: {
			v1alpha1.AIDialectOpenAI, FramingSSE, response,
			[]string{
				`{"type":"response.created","sequence_number":0,"response":{"id":"r","status":"in_progress","output":[]}}`,
				`{"type":"response.output_text.delta","sequence_number":1,"item_id":"i","output_index":0,"content_index":0,"delta":"ab"}`,
				`{"type":"response.output_text.delta","sequence_number":2,"item_id":"i","output_index":0,"content_index":0,"delta":"c"}`,
				`{"type":"response.output_text.done","sequence_number":3,"item_id":"i","output_index":0,"content_index":0,"text":"abc"}`,
				`{"type":"response.completed","sequence_number":4,"response":` + response + `}`,
			},
		},
		APIMessages: {v1alpha1.AIDialectAnthropic, FramingSSE, messages, events},
		APIInvoke:   {v1alpha1.AIDialectBedrock, FramingEvents, messages, chunksOf(events...)},
		APIGemini: {
			v1alpha1.AIDialectGemini, FramingSSE,
			`{"candidates":[{"content":{"parts":[{"text":"abc"}],"role":"model"},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":7,"candidatesTokenCount":3}}`,
			[]string{
				`{"candidates":[{"content":{"parts":[{"text":"ab"}],"role":"model"}}]}`,
				`{"candidates":[{"content":{"parts":[{"text":"c"}],"role":"model"}}]}`,
				`{"candidates":[{"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":7,"candidatesTokenCount":3}}`,
			},
		},
		APIConverse: {
			v1alpha1.AIDialectBedrock, FramingEvents,
			`{"output":{"message":{"role":"assistant","content":[{"text":"abc"}]}},"stopReason":"end_turn","usage":{"inputTokens":7,"outputTokens":3}}`,
			[]string{
				`messageStart {"role":"assistant"}`,
				`contentBlockDelta {"contentBlockIndex":0,"delta":{"text":"ab"}}`,
				`contentBlockDelta {"contentBlockIndex":0,"delta":{"text":"c"}}`,
				`contentBlockStop {"contentBlockIndex":0}`,
				`messageStop {"stopReason":"end_turn"}`,
				`metadata {"usage":{"inputTokens":7,"outputTokens":3}}`,
			},
		},
		APIOllama: {
			v1alpha1.AIDialectOllama, FramingLines,
			`{"model":"m","message":{"role":"assistant","content":"abc"},"done":true,"done_reason":"stop","prompt_eval_count":7,"eval_count":3}`,
			[]string{
				`{"model":"m","message":{"role":"assistant","content":"ab"},"done":false}`,
				`{"model":"m","message":{"role":"assistant","content":"c"},"done":false}`,
				`{"model":"m","message":{"role":"assistant","content":""},"done":true,"done_reason":"stop","prompt_eval_count":7,"eval_count":3}`,
			},
		},
	}
}

// TestEveryAPIHasItsAnswerSide goes through all APIs that api.go declares. The Node reads
// requests of each, and of its answers, a document and a stream: the text for a guardrail, the
// usage for a budget and the reason to stop. It writes a piece of a text late, ends a stream
// with an error, redacts, scans a long document, and has the document of a stream for the
// Semantic Cache and the stream of a document. An API that lacks any of it fails here.
func TestEveryAPIHasItsAnswerSide(t *testing.T) {
	answers := apiAnswers()
	for i, name := range declaredAPIs(t) {
		api := API(i + 1)
		t.Run(name, func(t *testing.T) {
			c, ok := answers[api]
			if !ok || api.String() == API(0).String() {
				t.Fatalf("the API %q has an answer here: %t", api, ok)
			}
			if !slices.ContainsFunc(fixtures(), func(f fixture) bool {
				e, err := Match(f.dialect, http.MethodPost, f.path)
				return err == nil && e.API == api
			}) {
				t.Error("no fixture is a request of the API")
			}
			stream := streamOf(c.dialect, api)
			document := stream
			document.Stream = false
			if got := stream.Framing(""); got != c.framing {
				t.Fatalf("a stream has the framing %s, want %s", got, c.framing)
			}
			body := streamed(t, c.framing, c.stream...)
			checkAPIAnswer(t, document, FramingNone, []byte(c.document))
			checkAPIAnswer(t, stream, c.framing, body)

			checkScanner(t, document, []byte(c.document), 0, len(c.document)/2, len(c.document))
			if !slices.ContainsFunc(longAnswers(1), func(l longAnswer) bool { return l.format.API == api }) {
				t.Error("no long answer is one of the API")
			}
			if doc, err := assembled(stream, c.framing, body, 1<<20, bounds()); err != nil || !sameAnswer(t, doc, []byte(c.document)) {
				t.Errorf("the document of the stream, %v:\n got %s\nwant %s", err, doc, c.document)
			}
			checkReplay(t, stream, []byte(c.document))
		})
	}
}

// checkAPIAnswer reads an apiAnswer, and checks that each of its texts, one that is late and
// one of the Node's own errors are what they are to a client.
func checkAPIAnswer(t *testing.T, f Format, framing Framing, body []byte) {
	t.Helper()
	all := frames(t, framing, body)
	checkAnswer(t, answerFixture{"x" + extension(framing), f.Dialect, f.API, f.Operation}, all)
	texts := func(e *Event) (text string) {
		for _, s := range e.Texts {
			if p := e.Parts[s.Part]; p.Kind == KindText && !p.Repeat {
				text += string(e.TextBytes(nil, s))
			}
		}
		return text
	}
	r := NewReader(f, framing, AnswerOptions{Runs: true})
	text, ends := "", 0
	for _, frame := range all {
		e, err := r.Read(frame)
		if err != nil {
			t.Fatal(err)
		}
		if f.Stream && e.Commits != (texts(e) != "") {
			t.Errorf("%s: %q commits: %t", framing, frame, e.Commits)
		}
		text += texts(e)
		for run := range e.Ends() {
			ends++
			late, err := e.Late(run, []byte("d"), 1<<16)
			if err != nil {
				t.Fatalf("%s: %v", framing, err)
			}
			out, err := late.Bytes()
			if err != nil {
				t.Fatal(err)
			}
			if again, err := NewReader(f, framing, AnswerOptions{}).Read(out); err != nil || texts(again) != "d" || !again.Commits {
				t.Errorf("%s: a late piece reads as %+v, %v:\n%s", framing, again, err, out)
			}
		}
	}
	if u, state := r.Usage(); state != UsageFinal || u != (ai.Usage{Input: 7, Output: 3}) {
		t.Errorf("%s: the usage is %+v, %s", framing, u, state)
	}
	if text != "abc" || r.Stop != StopEnd || !r.HasContent || !r.Complete() || f.Stream != (ends == 1) {
		t.Errorf("%s: the answer says %q, ends %d runs and is %+v", framing, text, ends, r.Outcome)
	}
	if !f.Stream {
		return
	}
	e, err := NewReader(f, framing, AnswerOptions{}).Read(r.Problem(problemOf("RZ-AI-009", http.StatusBadGateway, "")))
	if err != nil || e.Failure == nil || e.Failure.Status != http.StatusBadGateway {
		t.Errorf("%s: an error of the Node reads as %+v, %v", framing, e, err)
	}
}

// TestUnknownAPI: of an API without a reader of its own nobody can say what is in an answer. So
// that ends with an error, wherever it is read, and never as one that has no text and has used
// nothing.
func TestUnknownAPI(t *testing.T) {
	next := API(len(declaredAPIs(t)) + 1) //nolint:gosec // one more than a few constants
	malformed := func(what string, err error) {
		t.Helper()
		if !errors.Is(err, ErrMalformed) {
			t.Errorf("%s: %v, want %v", what, err, ErrMalformed)
		}
	}
	for api, c := range apiAnswers() {
		for framing, body := range map[Framing][]byte{FramingNone: []byte(c.document), c.framing: streamed(t, c.framing, c.stream...)} {
			f := Format{Dialect: c.dialect, API: next, Operation: OpGenerate, Stream: framing != FramingNone}
			for _, frame := range frames(t, framing, body) {
				if bytes.Contains(frame, []byte("[DONE]")) {
					// It holds nothing, whatever the API.
					continue
				}
				for _, operation := range []Operation{OpGenerate, OpEmbed} {
					f.Operation = operation
					r := NewReader(f, framing, AnswerOptions{Runs: true})
					e, err := r.Read(frame)
					if malformed("a Reader of an answer of "+api.String(), err); e != nil {
						t.Errorf("%s: %q reads as %+v", api, frame, e)
					}
					if _, state := r.Usage(); state != UsageNone || r.Complete() {
						t.Errorf("%s: after %q the answer is %+v", api, frame, r.Outcome)
					}
				}
				f.Operation = OpGenerate
				events, err := NewTranslator(f, framing, options()).Read(frame)
				if malformed("a Translator of an answer of "+api.String(), err); len(events) > 0 {
					t.Errorf("%s: %q becomes %d events", api, frame, len(events))
				}
			}
			_, err := assembled(f, framing, body, 1<<20, bounds())
			malformed("an Assembly of "+api.String(), err)
		}
		f := Format{Dialect: c.dialect, API: next, Operation: OpGenerate}
		_, s, err := scan(t, f, AnswerOptions{}, []byte(c.document))
		malformed("a Scanner of "+api.String(), err)
		if _, state := s.Usage(); state != UsageNone {
			t.Errorf("%s: a Scanner has the usage %s", api, state)
		}
		f.Stream = true
		_, err = f.Replay([]byte(c.document), replays(), nil)
		malformed("a replay of "+api.String(), err)

		// A piece that comes late is in the form of its API.
		r := NewReader(streamOf(c.dialect, api), c.framing, AnswerOptions{Runs: true})
		for _, frame := range frames(t, c.framing, streamed(t, c.framing, c.stream...)) {
			e, err := r.Read(frame)
			if err != nil {
				t.Fatal(err)
			}
			for run := range e.Ends() {
				e.api = next
				late, err := e.Late(run, []byte("d"), 1<<16)
				if malformed("a late piece of "+api.String(), err); late != nil {
					t.Errorf("%s: a late piece is %q", api, late.Body)
				}
			}
		}
	}
	// So does a request, before anything of it goes to a provider.
	e := Endpoint{Dialect: v1alpha1.AIDialectOpenAI, API: next, Operation: OpGenerate, ModelInPath: true, Model: "m"}
	_, err := decode(e, false, Input{Method: http.MethodPost, Body: []byte(`{"messages":[{"role":"user","content":"a b"}]}`)}, Options{})
	checkRefusal(t, err, "path")
}

// TestNoEmbeddings: an API without embeddings has no answer to a request for some.
func TestNoEmbeddings(t *testing.T) {
	const doc = `{"data":[{"index":0,"embedding":[0.5]}],"usage":{"prompt_tokens":7},"usageMetadata":{"promptTokenCount":7},"prompt_eval_count":7}`
	for api, c := range apiAnswers() {
		_, err := NewReader(Format{Dialect: c.dialect, API: api, Operation: OpEmbed}, FramingNone, AnswerOptions{}).Read([]byte(doc))
		known := slices.Contains([]API{APIChat, APIGemini, APIOllama}, api)
		if known != (err == nil) || !known && (!errors.Is(err, ErrMalformed) || !strings.Contains(err.Error(), api.String())) {
			t.Errorf("%s: %v", api, err)
		}
	}
}
