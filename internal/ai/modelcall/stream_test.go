// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package modelcall_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"weak"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/ai/dialect/eventstream"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall/modelcalltest"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/filtertest"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// The media types of the streams.
const (
	sse    = "text/event-stream"
	lines  = "application/x-ndjson"
	array  = "application/json"
	events = "application/vnd.amazon.eventstream"
)

// streamed is a streamed answer of one API, with a word cut in two.
type streamed struct {
	name        string
	request     modelcalltest.Request
	contentType string
	// frames are the payloads of the events, for an AWS event stream behind the
	// name of the event.
	frames []string
	// runs are what the runs of the answer read as, in the order in which they
	// begin.
	runs []string
}

// streams returns one for each API and framing. A client that puts the pieces
// together reads the word secret in every run.
func streams() []streamed {
	const messages = `{"model":"chat","stream":true,"messages":[{"role":"user","content":"hello"}]}`
	const converse = `{"messages":[{"role":"user","content":[{"text":"hello"}]}]}`
	const invoke = `{"anthropic_version":"bedrock-2023-05-31","max_tokens":5,"messages":[{"role":"user","content":"hello"}]}`
	const gemini = `{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}`
	generate := []string{
		`{"candidates":[{"content":{"parts":[{"text":"think se","thought":true}],"role":"model"},"index":0}],"modelVersion":"m"}`,
		`{"candidates":[{"content":{"parts":[{"text":"cret","thought":true}],"role":"model"},"index":0}],"modelVersion":"m"}`,
		`{"candidates":[{"content":{"parts":[{"text":"a sec"}],"role":"model"},"index":0}],"modelVersion":"m"}`,
		`{"candidates":[{"content":{"parts":[{"text":"ret b"}],"role":"model"},"index":0}],"modelVersion":"m"}`,
		`{"candidates":[{"content":{"parts":[{"text":" secre"}],"role":"model"},"index":0}],"modelVersion":"m"}`,
		`{"candidates":[{"content":{"parts":[{"text":"t"}],"role":"model"},"finishReason":"STOP","index":0}],"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":2},"modelVersion":"m"}`,
	}
	generated := []string{"think secret", "a secret b secret"}
	// Vertex AI gives the strings of arguments in pieces, each with its place.
	calling := func(call string) string {
		return `{"candidates":[{"content":{"parts":[{"functionCall":{` + call + `}}],"role":"model"},"index":0}],"modelVersion":"m"}`
	}
	pieces := []string{
		calling(`"name":"f","willContinue":true`),
		calling(`"partialArgs":[{"jsonPath":"$.q","stringValue":"a sec","willContinue":true}],"willContinue":true`),
		calling(`"partialArgs":[{"jsonPath":"$.q","stringValue":"ret b se","willContinue":true},{"jsonPath":"$.n","numberValue":5}],"willContinue":true`),
		calling(`"partialArgs":[{"jsonPath":"$.q","stringValue":"cret"},{"jsonPath":"$['the secret'][0]","stringValue":"sec","willContinue":true}],"willContinue":true`),
		calling(`"partialArgs":[{"jsonPath":"$['the secret'][0]","stringValue":"ret or se","willContinue":true}],"willContinue":true`),
		calling(""),
		calling(`"name":"g","partialArgs":[{"stringValue":"secret or sec","willContinue":true}],"willContinue":true`),
		`{"candidates":[{"finishReason":"STOP","index":0}],"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":2},"modelVersion":"m"}`,
	}
	pieced := []string{"a secret b secret", "secret or se", "secret or sec"}
	chatFrames := []string{
		`{"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":null}]}`,
		`{"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"content":"a sec"},"finish_reason":null}]}`,
		`{"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"content":"ret b secr"},"finish_reason":null}]}`,
		`{"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"content":"et"},"finish_reason":null}]}`,
		`{"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"t1","type":"function","function":{"name":"f","arguments":"{\"q\":\"se"}}]},"finish_reason":null}]}`,
		`{"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"cret\"}"}}]},"finish_reason":null}]}`,
		`{"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		"[DONE]",
	}
	chatRuns := []string{"a secret b secret", `{"q":"secret"}`}
	anthropic := []string{
		`{"type":"message_start","message":{"id":"m1","type":"message","role":"assistant","model":"m","content":[],"stop_reason":null,"usage":{"input_tokens":1,"output_tokens":1}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"think secr"}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"et"}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"a sec"}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"ret b secret"}}`,
		`{"type":"content_block_stop","index":1}`,
		`{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"t1","name":"f","input":{}}}`,
		`{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"q\":\"se"}}`,
		`{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"cret\"}"}}`,
		`{"type":"content_block_stop","index":2}`,
		`{"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"output_tokens":9}}`,
		`{"type":"message_stop"}`,
	}
	anthropicRuns := []string{"think secret", "a secret b secret", `{"q":"secret"}`}
	responsesFrames := []string{
		`{"type":"response.created","sequence_number":0,"response":{"id":"r1","object":"response","status":"in_progress","model":"m","output":[]}}`,
		`{"type":"response.output_item.added","sequence_number":1,"output_index":0,"item":{"id":"m1","type":"message","status":"in_progress","role":"assistant","content":[]}}`,
		`{"type":"response.output_text.delta","sequence_number":2,"item_id":"m1","output_index":0,"content_index":0,"delta":"a sec"}`,
		`{"type":"response.output_text.delta","sequence_number":3,"item_id":"m1","output_index":0,"content_index":0,"delta":"ret b secret"}`,
		`{"type":"response.output_text.done","sequence_number":4,"item_id":"m1","output_index":0,"content_index":0,"text":"a secret b secret"}`,
		`{"type":"response.output_item.added","sequence_number":5,"output_index":1,"item":{"id":"f1","type":"function_call","call_id":"t1","name":"f","arguments":""}}`,
		`{"type":"response.function_call_arguments.delta","sequence_number":6,"item_id":"f1","output_index":1,"delta":"{\"q\":\"se"}`,
		`{"type":"response.function_call_arguments.delta","sequence_number":7,"item_id":"f1","output_index":1,"delta":"cret\"}"}`,
		`{"type":"response.function_call_arguments.done","sequence_number":8,"item_id":"f1","output_index":1,"arguments":"{\"q\":\"secret\"}"}`,
		`{"type":"response.completed","sequence_number":9,"response":{"id":"r1","object":"response","status":"completed","model":"m","output":[{"id":"m1","type":"message","role":"assistant","content":[{"type":"output_text","text":"a secret b secret","annotations":[]}]},{"id":"f1","type":"function_call","call_id":"t1","name":"f","arguments":"{\"q\":\"secret\"}"}],"usage":{"input_tokens":1,"output_tokens":2,"total_tokens":3}}}`,
	}
	const input = `{"model":"chat","stream":true,"input":"hello"}`
	return []streamed{
		{"the façade", modelcalltest.Request{Body: messages}, sse, chatFrames, chatRuns},
		{"Chat Completions", modelcalltest.Request{Dialect: v1alpha1.AIDialectOpenAI, Body: messages}, sse, chatFrames, chatRuns},
		{"Responses", modelcalltest.Request{Dialect: v1alpha1.AIDialectOpenAI, Path: "/v1/responses", Body: input}, sse, responsesFrames, chatRuns},
		{"the façade, Responses", modelcalltest.Request{Path: "/v1/responses", Body: input}, sse, responsesFrames, chatRuns},
		{
			"Messages",
			modelcalltest.Request{Dialect: v1alpha1.AIDialectAnthropic, Body: `{"model":"chat","max_tokens":5,"stream":true,"messages":[{"role":"user","content":"hello"}]}`},
			sse, anthropic, anthropicRuns,
		},
		{"generateContent", modelcalltest.Request{Dialect: v1alpha1.AIDialectGemini, Stream: true, Body: gemini}, sse, generate, generated},
		{
			"generateContent as an array",
			modelcalltest.Request{Dialect: v1alpha1.AIDialectGemini, Path: "/v1beta/models/chat:streamGenerateContent", Body: gemini},
			array, generate, generated,
		},
		{"generateContent with arguments in pieces", modelcalltest.Request{Dialect: v1alpha1.AIDialectGemini, Stream: true, Body: gemini}, sse, pieces, pieced},
		{
			"generateContent with arguments in pieces as an array",
			modelcalltest.Request{Dialect: v1alpha1.AIDialectGemini, Path: "/v1beta/models/chat:streamGenerateContent", Body: gemini},
			array, pieces, pieced,
		},
		{
			"Converse",
			modelcalltest.Request{Dialect: v1alpha1.AIDialectBedrock, Stream: true, Body: converse},
			events,
			[]string{
				`messageStart {"role":"assistant"}`,
				`contentBlockDelta {"contentBlockIndex":0,"delta":{"text":"a sec"}}`,
				`contentBlockDelta {"contentBlockIndex":0,"delta":{"text":"ret b secret"}}`,
				`contentBlockStop {"contentBlockIndex":0}`,
				`contentBlockStart {"contentBlockIndex":1,"start":{"toolUse":{"toolUseId":"t1","name":"f"}}}`,
				`contentBlockDelta {"contentBlockIndex":1,"delta":{"toolUse":{"input":"{\"q\":\"se"}}}`,
				`contentBlockDelta {"contentBlockIndex":1,"delta":{"toolUse":{"input":"cret\"}"}}}`,
				`contentBlockStop {"contentBlockIndex":1}`,
				`messageStop {"stopReason":"tool_use"}`,
				`metadata {"usage":{"inputTokens":1,"outputTokens":2,"totalTokens":3}}`,
			},
			[]string{"a secret b secret", `{"q":"secret"}`},
		},
		{
			"Ollama",
			modelcalltest.Request{Dialect: v1alpha1.AIDialectOllama, Body: messages},
			lines,
			[]string{
				`{"model":"m","created_at":"2026-01-01T00:00:00Z","message":{"role":"assistant","content":"","thinking":"think sec"},"done":false}`,
				`{"model":"m","created_at":"2026-01-01T00:00:00Z","message":{"role":"assistant","content":"a sec","thinking":"ret"},"done":false}`,
				`{"model":"m","created_at":"2026-01-01T00:00:00Z","message":{"role":"assistant","content":"ret b secret"},"done":false}`,
				`{"model":"m","created_at":"2026-01-01T00:00:00Z","message":{"role":"assistant","content":""},"done":true,"done_reason":"stop","prompt_eval_count":1,"eval_count":2}`,
			},
			[]string{"think secret", "a secret b secret"},
		},
		{"InvokeModel", modelcalltest.Request{Dialect: v1alpha1.AIDialectBedrock, Path: "/model/chat/invoke-with-response-stream", Body: invoke}, events, chunks(anthropic), anthropicRuns},
	}
}

// chunks returns the payloads of a stream of Messages as the messages of one of
// InvokeModel.
func chunks(payloads []string) []string {
	out := make([]string, len(payloads))
	for i, payload := range payloads {
		out[i] = `chunk {"bytes":"` + base64.StdEncoding.EncodeToString([]byte(payload)) + `","p":"abcdef"}`
	}
	return out
}

// body returns the bytes of the stream.
func (s streamed) body(t testing.TB) string {
	t.Helper()
	var b strings.Builder
	for i, frame := range s.frames {
		switch s.contentType {
		case sse:
			if name, ok := strings.CutPrefix(frame, `{"type":"`); ok {
				name, _, _ = strings.Cut(name, `"`)
				b.WriteString("event: " + name + "\n")
			}
			b.WriteString("data: " + frame + "\n\n")
		case lines:
			b.WriteString(frame + "\n")
		case array:
			b.WriteString(map[bool]string{true: "[", false: ",\n"}[i == 0] + frame)
		default:
			name, payload, _ := strings.Cut(frame, " ")
			m := eventstream.Message{Payload: []byte(payload)}
			for _, h := range [][2]string{{eventstream.HeaderEventType, name}, {eventstream.HeaderContentType, "application/json"}, {eventstream.HeaderMessageType, "event"}} {
				block, err := eventstream.AppendHeader(m.HeaderBlock, h[0], h[1])
				if err != nil {
					t.Fatal(err)
				}
				m.HeaderBlock = block
			}
			message, err := eventstream.Append(nil, m)
			if err != nil {
				t.Fatal(err)
			}
			b.Write(message)
		}
	}
	if s.contentType == array {
		b.WriteString("]\n")
	}
	return b.String()
}

// client is what a client makes of a stream: every run put together, the texts
// that come whole, how many of the pieces say where they stand, and how it ended.
type client struct {
	runs    []string
	whole   []string
	paths   int
	outcome *dialect.Outcome
}

// read reads the bytes of a stream as the client of x does.
func read(t testing.TB, x *modelcalltest.Exchange, contentType, body string) client {
	t.Helper()
	format := x.Format()
	framing := format.Framing(contentType)
	r := dialect.NewReader(format, framing, dialect.AnswerOptions{Runs: true})
	f := dialect.NewFramer(framing, 1<<20)
	var out client
	at := map[dialect.Run]int{}
	event := func(frame []byte, err error) {
		if err != nil {
			t.Fatalf("split %q: %v", body, err)
		}
		if len(frame) == 0 {
			return
		}
		e, err := r.Read(frame)
		if err != nil {
			t.Fatalf("read the frame %q: %v", frame, err)
		}
		for i := range e.Texts {
			text := string(e.TextBytes(nil, e.Texts[i]))
			run, ok := e.Run(i)
			if !ok {
				if _, _, place := e.Place(i); place {
					out.paths++
				} else {
					out.whole = append(out.whole, text)
				}
				continue
			}
			n, open := at[run]
			if !open {
				n = len(out.runs)
				at[run], out.runs = n, append(out.runs, "")
			}
			out.runs[n] += text
		}
		for run := range e.Ends() {
			delete(at, run)
		}
	}
	for frame, err := range f.Feed([]byte(body)) {
		event(frame, err)
	}
	event(f.Close())
	if out.outcome = &r.Outcome; !out.outcome.Complete() {
		t.Errorf("the stream is not whole: %q", body)
	}
	if len(at) > 0 {
		t.Errorf("the runs %v do not end", slices.Collect(maps.Keys(at)))
	}
	return out
}

// handler is a Filter of one function.
type handler func(ctx context.Context, x filter.Exchange) filter.Result

// Handle implements filter.Filter.
func (h handler) Handle(ctx context.Context, _ phase.Phase, x filter.Exchange) filter.Result {
	return h(ctx, x)
}

// onChunk returns a Filter that does something with the texts of every event.
func onChunk(do func(text *modelcall.Text)) filter.Filter {
	return handler(func(ctx context.Context, x filter.Exchange) filter.Result {
		c, err := modelcall.ChunkOf(x)
		if err != nil {
			return filter.Undecided("RZ-AI-014", err)
		}
		texts := c.Texts()
		for text := range texts.All() {
			do(text)
		}
		if err := texts.Apply(ctx, x); err != nil {
			return filter.Undecided("RZ-AI-014", err)
		}
		return filter.Next()
	})
}

// masking returns a Filter that writes [X] for each secret of a stream, and holds
// back the end of each run while that may be the start of one.
func masking() filter.Filter {
	const word = "secret"
	held := map[dialect.Run][]byte{}
	return onChunk(func(text *modelcall.Text) {
		if text.Name {
			return
		}
		all := slices.Concat(held[text.Run], text.Bytes())
		all = bytes.ReplaceAll(all, []byte(word), []byte("[X]"))
		if !text.Last {
			keep := min(len(all), len(word)-1)
			for !bytes.HasPrefix([]byte(word), all[len(all)-keep:]) {
				keep--
			}
			held[text.Run] = slices.Clone(all[len(all)-keep:])
			all = all[:len(all)-keep]
		} else {
			delete(held, text.Run)
		}
		text.Set(all)
	})
}

// masked returns the texts as masking leaves them.
func masked(texts []string) []string {
	out := make([]string, len(texts))
	for i, s := range texts {
		out[i] = strings.ReplaceAll(s, "secret", "[X]")
	}
	return out
}

// TestStreamOfEveryAPI holds back the ends of the runs over the events of each API
// and gives them out before the event that ends the run, so what a client puts
// together has the replacement and lacks nothing.
func TestStreamOfEveryAPI(t *testing.T) {
	for _, s := range streams() {
		t.Run(s.name, func(t *testing.T) {
			x := modelcalltest.New(t, s.request)
			before := read(t, x, s.contentType, s.body(t))
			if !slices.Equal(before.runs, s.runs) {
				t.Fatalf("the runs of the fixture are %q, want %q", before.runs, s.runs)
			}
			var seen []string
			out := x.Stream(t.Context(), t, s.contentType, s.body(t), masking(), onChunk(func(text *modelcall.Text) {
				seen = append(seen, string(text.Bytes()))
			}))
			if out.Undecided != nil || out.Ended {
				t.Fatalf("the stream ended with %+v", out)
			}
			after := read(t, x, s.contentType, strings.Join(out.Sent, ""))
			if want := masked(s.runs); !slices.Equal(after.runs, want) {
				t.Errorf("the client reads %q, want %q", after.runs, want)
			}
			if want := masked(before.whole); !slices.Equal(after.whole, want) {
				t.Errorf("the client reads the whole texts %q, want %q", after.whole, want)
			}
			if got := strings.Join(seen, " "); strings.Contains(got, "secret") || !strings.Contains(got, "[X]") {
				t.Errorf("the next Policy reads %q", got)
			}
			if use, state := after.outcome.Usage(); after.outcome.Stop != before.outcome.Stop || state != dialect.UsageFinal && s.name != "the façade" && s.name != "Chat Completions" {
				t.Errorf("the stream stops with %v and has the usage %+v, %v", after.outcome.Stop, use, state)
			}
			if held := x.Budget.Reserved; held != kept(t, x) {
				t.Errorf("%d bytes stay reserved, want the %d of the request", held, kept(t, x))
			}
		})
	}
}

// TestLastPieces: exactly one piece of each run is the last, and it is an empty
// text of its own where the event that ends the run has none.
func TestLastPieces(t *testing.T) {
	for _, s := range streams() {
		t.Run(s.name, func(t *testing.T) {
			x := modelcalltest.New(t, s.request)
			last := map[dialect.Run]int{}
			joined := map[dialect.Run]string{}
			x.Stream(t.Context(), t, s.contentType, s.body(t), onChunk(func(text *modelcall.Text) {
				if !text.Piece {
					if text.Run != (dialect.Run{}) || !text.Last {
						t.Errorf("the whole text %q has the run %+v, last %v", text.Bytes(), text.Run, text.Last)
					}
					return
				}
				if last[text.Run] > 0 {
					t.Errorf("the run %+v goes on behind its last piece with %q", text.Run, text.Bytes())
				}
				if joined[text.Run] += string(text.Bytes()); text.Last {
					last[text.Run]++
				}
				if text.Role != dialect.RoleAssistant || text.Kind != text.Run.Kind || text.JSON != text.Run.JSON {
					t.Errorf("the piece %q is of %v, %v, JSON %v, and its run %+v", text.Bytes(), text.Role, text.Kind, text.JSON, text.Run)
				}
			}))
			if got := slices.Sorted(maps.Values(joined)); !slices.Equal(got, slices.Sorted(slices.Values(s.runs))) {
				t.Errorf("the pieces make %q, want %q", got, s.runs)
			}
			if len(last) != len(s.runs) {
				t.Errorf("%d runs have a last piece, want %d", len(last), len(s.runs))
			}
		})
	}
}

// chatStream is the stream of the façade.
func chatStream() streamed { return streams()[0] }

// TestChunkWithoutAChange stays byte for byte what the provider sent.
func TestChunkWithoutAChange(t *testing.T) {
	for _, s := range streams() {
		x := modelcalltest.New(t, s.request)
		out := x.Stream(t.Context(), t, s.contentType, s.body(t), onChunk(func(text *modelcall.Text) { text.Set(text.Bytes()) }))
		if got := strings.Join(out.Sent, ""); got != s.body(t) {
			t.Errorf("%s: the client gets\n%q\nwant\n%q", s.name, got, s.body(t))
		}
	}
}

// TestChunkAfterAFailedPolicy: where the executor puts the event back that a
// Policy had before it failed, the next one reads that again.
func TestChunkAfterAFailedPolicy(t *testing.T) {
	s := chatStream()
	x := modelcalltest.New(t, s.request)
	var before []byte
	var got, again []string
	x.Stream(
		t.Context(), t, s.contentType, s.body(t),
		handler(func(_ context.Context, x filter.Exchange) filter.Result {
			before = bytes.Clone(x.Chunk().Data())
			return filter.Next()
		}),
		onChunk(func(text *modelcall.Text) { text.Set([]byte("changed")) }),
		handler(func(_ context.Context, x filter.Exchange) filter.Result {
			if err := x.Chunk().Replace(before); err != nil {
				t.Error(err)
			}
			return filter.Next()
		}),
		onChunk(func(text *modelcall.Text) { got = append(got, string(text.Bytes())) }),
	)
	x.Stream(t.Context(), t, s.contentType, s.body(t), onChunk(func(text *modelcall.Text) { again = append(again, string(text.Bytes())) }))
	if !slices.Equal(got, again) || len(got) == 0 {
		t.Errorf("the next Policy reads %q, want %q", got, again)
	}
}

// TestChunkOfAPlugin: what a Plugin makes of an event is read anew, whether it is
// one event, two, or none, and what is no event of the API stops a Policy that has
// to read it.
func TestChunkOfAPlugin(t *testing.T) {
	first := `{"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"content":"one"},"finish_reason":null}]}`
	last := `{"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`
	s := chatStream()
	s.frames = []string{first, last, "[DONE]"}
	event := func(text string) string { return "data: " + strings.Replace(first, "one", text, 1) + "\n\n" }
	for _, c := range []struct {
		name    string
		with    string
		read    []string
		sent    string
		invalid bool
	}{
		{"another text", event("two"), []string{"two", ""}, event("two!"), false},
		{"without the line ends", strings.TrimSpace(event("two")), []string{"two", ""}, strings.TrimSpace(event("two!")), false},
		{"two events", event("two") + event("three"), []string{"two", "three", ""}, event("two!") + event("three!"), false},
		{"nothing", "", []string{""}, "", false},
		{"white space", "\n\n", []string{""}, "\n\n", false},
		{"no JSON", "data: {\n\n", nil, "", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			x := modelcalltest.New(t, s.request)
			at := 0
			var read []string
			out := x.Stream(
				t.Context(), t, s.contentType, s.body(t),
				handler(func(_ context.Context, x filter.Exchange) filter.Result {
					if at++; at == 1 {
						if err := x.Chunk().Replace([]byte(c.with)); err != nil {
							t.Error(err)
						}
					}
					return filter.Next()
				}),
				onChunk(func(text *modelcall.Text) {
					read = append(read, string(text.Bytes()))
					if len(text.Bytes()) > 0 {
						text.Set(append(slices.Clone(text.Bytes()), '!'))
					}
				}),
			)
			if c.invalid {
				if out.Undecided == nil || out.Undecided.Code != "RZ-AI-014" {
					t.Errorf("the Policy decided about it: %+v", out)
				}
				return
			}
			if out.Undecided != nil {
				t.Fatalf("the Policy cannot decide: %v", out.Undecided.Err)
			}
			if !slices.Equal(read, c.read) || out.Sent[0] != c.sent {
				t.Errorf("the next Policy reads %q and the client gets %q, want %q and %q", read, out.Sent[0], c.read, c.sent)
			}
		})
	}
}

// TestRepeatStays: an event that says again what the stream has given keeps the
// mark when a Plugin has written it anew.
func TestRepeatStays(t *testing.T) {
	s := streams()[2]
	x := modelcalltest.New(t, s.request)
	var repeats []string
	x.Stream(
		t.Context(), t, s.contentType, s.body(t),
		handler(func(_ context.Context, x filter.Exchange) filter.Result {
			if data := x.Chunk().Data(); bytes.Contains(data, []byte("output_text.done")) {
				if err := x.Chunk().Replace(bytes.Replace(data, []byte("a secret"), []byte("another"), 1)); err != nil {
					t.Error(err)
				}
			}
			return filter.Next()
		}),
		onChunk(func(text *modelcall.Text) {
			if text.Repeat && !text.Name {
				repeats = append(repeats, string(text.Bytes()))
			}
		}),
	)
	if len(repeats) == 0 || repeats[0] != "another b secret" {
		t.Errorf("the repeats are %q, want the one of the Plugin first", repeats)
	}
}

// TestChunkTakesMemory: a change of an event is refused where the budget has no
// room, and nothing has changed then.
func TestChunkTakesMemory(t *testing.T) {
	s := chatStream()
	x := modelcalltest.New(t, s.request)
	x.Budget.Limit = x.Budget.Reserved + 1
	out := x.Stream(t.Context(), t, s.contentType, s.body(t), onChunk(func(text *modelcall.Text) { text.Set([]byte("other")) }))
	if out.Undecided == nil || !errors.Is(out.Undecided.Err, filter.ErrBudget) || x.Budget.Reserved != x.Budget.Limit-1 {
		t.Errorf("Apply without room = %+v, and %d bytes are reserved", out.Undecided, x.Budget.Reserved)
	}
}

// TestChunkIsTooLarge: so is one that would make a small event a very large one.
func TestChunkIsTooLarge(t *testing.T) {
	s := chatStream()
	x := modelcalltest.New(t, s.request)
	out := x.Stream(t.Context(), t, s.contentType, s.body(t), onChunk(func(text *modelcall.Text) { text.Set(bytes.Repeat([]byte("x"), 1<<20)) }))
	if out.Undecided == nil || out.Undecided.Err == nil || errors.Is(out.Undecided.Err, filter.ErrBudget) {
		t.Errorf("Apply of a very large text = %+v, want an error", out.Undecided)
	}
}

// TestChunkGivesOutHeldText: what a Policy has held back of a run goes to the client in
// one chunk with the event that ends the run, however short that is and however much
// longer a JSON string makes the text.
func TestChunkGivesOutHeldText(t *testing.T) {
	held := bytes.Repeat([]byte("a \"word\"\n"), 30<<10)
	for _, s := range streams() {
		x := modelcalltest.New(t, s.request)
		out := x.Stream(t.Context(), t, s.contentType, s.body(t), onChunk(func(text *modelcall.Text) {
			switch {
			case !text.Piece:
			case text.Last:
				text.Set(held)
			default:
				text.Set(nil)
			}
		}))
		if out.Undecided != nil {
			t.Errorf("%s: the text does not go on: %v", s.name, out.Undecided.Err)
			continue
		}
		if got := read(t, x, s.contentType, strings.Join(out.Sent, "")).runs; !slices.Equal(got, slices.Repeat([]string{string(held)}, len(s.runs))) {
			t.Errorf("%s: the client reads %d runs, want what was held in each of %d", s.name, len(got), len(s.runs))
		}
		if x.Budget.Reserved != kept(t, x) {
			t.Errorf("%s: %d bytes stay reserved, want the %d of the request", s.name, x.Budget.Reserved, kept(t, x))
		}
	}
}

// TestChunkEnds gives the code of a Policy that ends the stream.
func TestChunkEnds(t *testing.T) {
	s := chatStream()
	x := modelcalltest.New(t, s.request)
	out := x.Stream(t.Context(), t, s.contentType, s.body(t), handler(func(_ context.Context, x filter.Exchange) filter.Result {
		if bytes.Contains(x.Chunk().Data(), []byte("a sec")) {
			if err := x.Chunk().Replace(nil); err != nil {
				t.Error(err)
			}
			x.Chunk().End("RZ-AI-010")
		}
		return filter.Next()
	}))
	if !out.Ended || out.Code != "RZ-AI-010" || len(out.Sent) != 2 || out.Sent[1] != "" {
		t.Errorf("the stream ends with %+v", out)
	}
}

// TestChunkOf finds no event outside of onChunk, and none in a chunk of another
// protocol.
func TestChunkOf(t *testing.T) {
	x := modelcalltest.New(t, modelcalltest.Request{Body: chat})
	if _, err := modelcall.ChunkOf(x); !errors.Is(err, filter.ErrNotAvailable) {
		t.Errorf("ChunkOf in onRequestBody = %v, want filter.ErrNotAvailable", err)
	}
	for _, value := range []any{nil, "event", (*modelcall.Chunk)(nil)} {
		if _, err := modelcall.ChunkOf(&filtertest.Exchange{ChunkV: &filtertest.Chunk{Decoded: value}}); !errors.Is(err, filter.ErrNotAvailable) {
			t.Errorf("ChunkOf a chunk with the value %v = %v, want filter.ErrNotAvailable", value, err)
		}
	}
	if c := x.Call.NewStream(nil).Value([]byte("data: 1\n\n")); c == nil {
		t.Error("a Stream without an event has no value")
	}
}

// TestStreamLetsGo: after Clear a Stream refers to nothing of the last event any more,
// neither to its bytes nor to what a Plugin has made of it, and has no value for one.
// Until then it holds all of that.
func TestStreamLetsGo(t *testing.T) {
	s := chatStream()
	x := modelcalltest.New(t, s.request)
	for _, cleared := range []bool{false, true} {
		data := []byte(`data: {"choices":[{"index":0,"delta":{"content":"` + strings.Repeat("a", 1<<10) + `"}}]}` + "\n\n")
		reader := dialect.NewReader(x.Format(), dialect.FramingSSE, dialect.AnswerOptions{Runs: true})
		e, err := reader.Read(data)
		if err != nil {
			t.Fatal(err)
		}
		var made weak.Pointer[dialect.Event]
		stream := x.Call.NewStream(func(data []byte) ([]*dialect.Event, error) {
			again, err := reader.Again(data, 1<<20)
			if err == nil {
				made = weak.Make(again[0])
			}
			return again, err
		})
		event, sent := weak.Make(e), weak.Make(&data[0])
		stream.Next(e, data)
		value := weak.Make(stream.Value(bytes.ReplaceAll(data, []byte("a"), []byte("b"))))
		if cleared {
			stream.Clear()
		}
		runtime.GC()
		for name, held := range map[string]bool{
			"the event": event.Value() != nil, "its bytes": sent.Value() != nil,
			"the event of a Plugin": made.Value() != nil, "the value of that": value.Value() != nil,
		} {
			if held == cleared {
				t.Errorf("after Clear: %t, the Stream holds %s: %t", cleared, name, held)
			}
		}
		chunk := &filtertest.Exchange{ChunkV: &filtertest.Chunk{Decoded: stream.Value([]byte("data: 1\n\n"))}}
		if _, err := modelcall.ChunkOf(chunk); errors.Is(err, filter.ErrNotAvailable) != cleared {
			t.Errorf("after Clear: %t, ChunkOf = %v", cleared, err)
		}
	}
}

// TestReplayed: the chunk of an answer that was read whole has no text for a
// Policy, and is no error.
func TestReplayed(t *testing.T) {
	x := &filtertest.Exchange{ChunkV: &filtertest.Chunk{Bytes: []byte("data: 1\n\n"), Decoded: modelcall.Replayed()}}
	c, err := modelcall.ChunkOf(x)
	if err != nil {
		t.Fatal(err)
	}
	texts := c.Texts()
	for text := range texts.All() {
		t.Errorf("a replayed chunk has the text %q", text.Bytes())
	}
	if err := texts.Apply(t.Context(), x); err != nil {
		t.Errorf("Apply = %v", err)
	}
}

// TestAnswerOfEveryAPI reads a stream that the Node holds: each run is one text,
// and a change of it is spread over the events that it came in.
func TestAnswerOfEveryAPI(t *testing.T) {
	for _, s := range streams() {
		t.Run(s.name, func(t *testing.T) {
			x := modelcalltest.New(t, s.request)
			body := s.body(t)
			before := read(t, x, s.contentType, body)
			x.Answer(s.contentType, body)
			a, err := x.Call.Answer(t.Context(), x)
			if err != nil || a == nil {
				t.Fatalf("Answer = %v, %v", a, err)
			}
			texts := a.Texts()
			got := mask(texts)
			for _, run := range s.runs {
				if !slices.Contains(got, run) {
					t.Errorf("the answer reads as %q, without the run %q", got, run)
				}
			}
			if len(got) != len(before.runs)+len(before.whole)+before.paths {
				t.Errorf("the answer has the texts %q, want %q and %q", got, before.runs, before.whole)
			}
			if err := texts.Apply(t.Context(), x); err != nil {
				t.Fatal(err)
			}
			after := read(t, x, s.contentType, x.Body(t))
			if want := masked(s.runs); !slices.Equal(after.runs, want) {
				t.Errorf("the client reads %q, want %q", after.runs, want)
			}
			if want := masked(before.whole); !slices.Equal(after.whole, want) {
				t.Errorf("the client reads the whole texts %q, want %q", after.whole, want)
			}

			next, err := x.Call.Answer(t.Context(), x)
			if err != nil {
				t.Fatal(err)
			}
			unchanged := next.Texts()
			if got := strings.Join(mask(unchanged), " "); strings.Contains(got, "secret") || !strings.Contains(got, "[X]") || unchanged.Changed() {
				t.Errorf("the next Policy reads %q", got)
			}
			if same, err := x.Call.Answer(t.Context(), x); err != nil || same != next {
				t.Error("an answer that nobody has changed is read again")
			}
		})
	}
}

// TestAnswerInOneEvent: a stream may have all of its answer in one event, and a text that
// is there gets another one of up to twice the length of the body and 32 KiB
// (docs/architecture/06-ai-llm-gateway.md "Memory of AI traffic"), or a thousand of them
// one each. What would be longer is refused, and changes nothing.
func TestAnswerInOneEvent(t *testing.T) {
	const n = 300 << 10
	long := `data: {"choices":[{"index":0,"delta":{"content":"` + strings.Repeat("a", n) + `"},"finish_reason":"stop"}]}` + "\n\ndata: [DONE]\n\n"
	many := `data: {"choices":[],"added":[` + strings.Repeat(`"a",`, 1000) + `"a"]}` + "\n\ndata: [DONE]\n\n"
	for _, c := range []struct {
		name, body string
		with       int
		refused    bool
	}{
		{"a text as long", long, n, false},
		{"a shorter one", long, 1, false},
		{"a longer one", long, n + 30<<10, false},
		{"one that is too long", long, n + 40<<10, true},
		{"many texts", many, 1, false},
		{"many longer ones", many, 30, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			x := modelcalltest.New(t, chatStream().request)
			x.Answer(sse, c.body)
			a, err := x.Call.Answer(t.Context(), x)
			if err != nil {
				t.Fatal(err)
			}
			texts, held, with := a.Texts(), x.Budget.Reserved, strings.Repeat("b", c.with)
			for text := range texts.All() {
				if !text.Name {
					text.Set([]byte(with))
				}
			}
			err = texts.Apply(t.Context(), x)
			if c.refused {
				if texts.Drop(); !errors.Is(err, jsonval.ErrTooLarge) || x.Body(t) != c.body || x.Budget.Reserved != held {
					t.Errorf("Apply = %v, with %d bytes reserved and %d before, want %v and no change", err, x.Budget.Reserved, held, jsonval.ErrTooLarge)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			want := strings.NewReplacer(strings.Repeat("a", n), with, `"a"`, `"`+with+`"`).Replace(c.body)
			if got := x.Body(t); got != want {
				t.Errorf("the client gets %.200q of %d bytes, want %.200q of %d", got, len(got), want, len(want))
			}
		})
	}
}

// TestAnswerKeepsTheOtherEvents: only the events change that have something of the
// change in them.
func TestAnswerKeepsTheOtherEvents(t *testing.T) {
	s := chatStream()
	x := modelcalltest.New(t, s.request)
	x.Answer(s.contentType, s.body(t))
	a, err := x.Call.Answer(t.Context(), x)
	if err != nil {
		t.Fatal(err)
	}
	texts := a.Texts()
	for text := range texts.All() {
		if text.Run.Kind == dialect.KindText {
			text.Set([]byte("a [X] b secret"))
		}
	}
	if err := texts.Apply(t.Context(), x); err != nil {
		t.Fatal(err)
	}
	want := strings.Replace(strings.Replace(s.body(t), `"a sec"`, `"a [X]"`, 1), `"ret b secr"`, `" b secr"`, 1)
	if got := x.Body(t); got != want {
		t.Errorf("the client gets\n%s\nwant\n%s", got, want)
	}
}

// TestAnswerDocument reads and changes an answer that is one document, of every
// API.
func TestAnswerDocument(t *testing.T) {
	for _, c := range []struct {
		name    string
		request modelcalltest.Request
		body    string
		read    []string
	}{
		{
			"the façade",
			modelcalltest.Request{Body: chat},
			`{"id":"c1","choices":[{"index":0,"message":{"role":"assistant","content":"a \"secret\"","tool_calls":[{"id":"t1","type":"function","function":{"name":"f","arguments":"{\"q\":\"secret\"}"}}]},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":2}}`,
			[]string{`a "secret"`, "f", `{"q":"secret"}`},
		},
		{
			"Responses",
			modelcalltest.Request{Dialect: v1alpha1.AIDialectOpenAI, Path: "/v1/responses", Body: `{"model":"chat","input":"hello"}`},
			`{"id":"r1","object":"response","status":"completed","output":[{"id":"m1","type":"message","role":"assistant","content":[{"type":"output_text","text":"a secret","annotations":[]}]}]}`,
			[]string{"a secret"},
		},
		{
			"the façade, Responses",
			modelcalltest.Request{Path: "/v1/responses", Body: `{"model":"chat","input":"hello"}`},
			`{"id":"r1","object":"response","status":"completed","output":[{"id":"rs1","type":"reasoning","summary":[{"type":"summary_text","text":"think secret"}],"encrypted_content":"c2VjcmV0"},` +
				`{"id":"m1","type":"message","role":"assistant","content":[{"type":"output_text","text":"a secret","annotations":[]},{"type":"refusal","refusal":"no secret"}]},` +
				`{"id":"f1","type":"function_call","call_id":"t1","name":"f","arguments":"{\"q\":\"secret\"}"}]}`,
			[]string{"think secret", "a secret", "no secret", "f", `{"q":"secret"}`},
		},
		{
			"Messages",
			modelcalltest.Request{Dialect: v1alpha1.AIDialectAnthropic, Body: `{"model":"chat","max_tokens":5,"messages":[{"role":"user","content":"hello"}]}`},
			`{"id":"m1","type":"message","role":"assistant","content":[{"type":"text","text":"a secret"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":2}}`,
			[]string{"a secret"},
		},
		{
			"generateContent",
			modelcalltest.Request{Dialect: v1alpha1.AIDialectGemini, Body: `{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}`},
			`{"candidates":[{"content":{"parts":[{"text":"a secret"}],"role":"model"},"finishReason":"STOP"}]}`,
			[]string{"a secret"},
		},
		{
			"generateContent with arguments in pieces",
			modelcalltest.Request{Dialect: v1alpha1.AIDialectGemini, Body: `{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}`},
			`{"candidates":[{"content":{"parts":[{"functionCall":{"name":"f","partialArgs":[{"jsonPath":"$.q","stringValue":"secret, <secret>"}],"willContinue":true}},{"functionCall":{"partialArgs":[{"jsonPath":"$.q","stringValue":" and \u00e9"}]}}],"role":"model"},"finishReason":"STOP"}]}`,
			[]string{"f", "$.q", "secret, <secret> and é", "$.q"},
		},
		{
			"Converse",
			modelcalltest.Request{Dialect: v1alpha1.AIDialectBedrock, Body: `{"messages":[{"role":"user","content":[{"text":"hello"}]}]}`},
			`{"output":{"message":{"role":"assistant","content":[{"text":"a secret"}]}},"stopReason":"end_turn","usage":{"inputTokens":1,"outputTokens":2,"totalTokens":3}}`,
			[]string{"a secret"},
		},
		{
			"Ollama",
			modelcalltest.Request{Dialect: v1alpha1.AIDialectOllama, Body: `{"model":"chat","stream":false,"messages":[{"role":"user","content":"hello"}]}`},
			`{"model":"m","message":{"role":"assistant","content":"a secret"},"done":true,"done_reason":"stop"}`,
			[]string{"a secret"},
		},
		{
			"InvokeModel",
			modelcalltest.Request{Dialect: v1alpha1.AIDialectBedrock, Path: "/model/chat/invoke", Body: `{"anthropic_version":"bedrock-2023-05-31","max_tokens":5,"messages":[{"role":"user","content":"hello"}]}`},
			`{"id":"m1","type":"message","role":"assistant","content":[{"type":"text","text":"a secret"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":2},` +
				`"amazon-bedrock-guardrailAction":"NONE","amazon-bedrock-trace":{"guardrail":{"modelOutput":["the secret"]}}}`,
			[]string{"a secret", "the secret"},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			x := modelcalltest.New(t, c.request)
			x.Answer("application/json", c.body)
			held := x.Budget.Reserved
			a, err := x.Call.Answer(t.Context(), x)
			if err != nil || a == nil {
				t.Fatalf("Answer = %v, %v", a, err)
			}
			if x.Budget.Reserved <= held {
				t.Error("nothing is reserved for the answer")
			}
			texts := a.Texts()
			if got := mask(texts); !slices.Equal(got, c.read) {
				t.Errorf("the texts are %q, want %q", got, c.read)
			}
			if err := texts.Apply(t.Context(), x); err != nil {
				t.Fatal(err)
			}
			if got, want := x.Body(t), strings.ReplaceAll(c.body, "secret", "[X]"); got != want {
				t.Errorf("the client gets %s\nwant %s", got, want)
			}
		})
	}
}

// TestAnswerInLists: an answer that is one document may have a text in several strings
// of a list. A Policy reads it as one, at the place of the first, and what changes goes
// into the strings that had it (docs/architecture/06-ai-llm-gateway.md "Pattern and
// deny-list detectors").
func TestAnswerInLists(t *testing.T) {
	for _, c := range []struct {
		name    string
		dialect v1alpha1.AIDialect
		request string
		// body has the strings of one text in the places of the @, at the field that the
		// first has, and others are its other texts.
		body, field string
		others      []string
	}{
		{
			"the parts of Gemini", v1alpha1.AIDialectGemini, `{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}`,
			`{"candidates":[{"content":{"parts":[{"text":"I see","thought":true},{"text":"@"},{"text":"@"},{"text":"@","thoughtSignature":"QQ=="}],"role":"model"},"finishReason":"STOP"}]}`,
			"candidates[0].content.parts[1].text",
			[]string{"I see"},
		},
		{
			"the content of Mistral", v1alpha1.AIDialectMistral, chat,
			`{"choices":[{"index":0,"message":{"role":"assistant","content":[{"type":"text","text":"@"},{"type":"thinking","thinking":[{"type":"text","text":"I see"}]},{"type":"text","text":"@"},{"type":"text","text":"@"}]},"finish_reason":"stop"}]}`,
			"choices[0].message.content[0].text",
			[]string{"I see"},
		},
		{
			"the entries of a choice", v1alpha1.AIDialectOpenAI, chat,
			`{"choices":[{"index":0,"message":{"role":"assistant","content":"@","reasoning":"I ","reasoning_content":"it "}},{"index":0,"message":{"content":"@","reasoning":"see","reasoning_content":"is"}},` +
				`{"index":0,"message":{"content":"@"},"finish_reason":"stop"}]}`,
			"choices[0].message.content",
			[]string{"I see", "it is"},
		},
		{
			"the citations of Converse", v1alpha1.AIDialectBedrock, `{"messages":[{"role":"user","content":[{"text":"hello"}]}]}`,
			`{"output":{"message":{"role":"assistant","content":[{"citationsContent":{"content":[{"text":"@"},{"text":"@"},{"text":"@"}],"citations":[]}},{"text":"I see"}]}},"stopReason":"end_turn"}`,
			"output.message.content[0].citationsContent.content[0].text",
			[]string{"I see"},
		},
		{
			"the result of a tool of Converse", v1alpha1.AIDialectBedrock, `{"messages":[{"role":"user","content":[{"text":"hello"}]}]}`,
			`{"output":{"message":{"role":"assistant","content":[{"toolResult":{"toolUseId":"t1","content":[{"text":"@"},{"json":4},{"json":"I see"},{"text":"@"},` +
				`{"searchResult":{"source":"s","title":"t","content":[{"text":"I see"},{"text":"too"}]}},{"json":{"text":"no"}},{"text":"@"}]}}]}},"stopReason":"end_turn"}`,
			"output.message.content[0].toolResult.content[0].text",
			[]string{"4", "I see", "s", "t", "I see", "too", "text", "no", "t1"},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			filled := func(texts ...string) string {
				body := c.body
				for _, text := range texts {
					body = strings.Replace(body, "@", text, 1)
				}
				return body
			}
			x := modelcalltest.New(t, modelcalltest.Request{Dialect: c.dialect, Body: c.request})
			x.Answer("application/json", filled(`caf\u00e9 se`, `cr`, `et, and \"more\"`))
			a, err := x.Call.Answer(t.Context(), x)
			if err != nil {
				t.Fatal(err)
			}
			const want = `café secret, and "more"`
			texts, found := a.Texts(), 0
			var others []string
			for text := range texts.All() {
				if text.Piece || text.Repeat {
					t.Errorf("the text %q is a piece: %t, or comes again: %t", text.Bytes(), text.Piece, text.Repeat)
				}
				if got := string(text.Bytes()); got != want || text.Field(0) != c.field {
					others = append(others, got)
					continue
				}
				found++
				text.Set([]byte("café [X], and \"more\""))
			}
			if found != 1 || !slices.Equal(others, c.others) {
				t.Errorf("the text at %s is there %d times beside %q, want it once beside %q", c.field, found, others, c.others)
			}
			if err := texts.Apply(t.Context(), x); err != nil {
				t.Fatal(err)
			}
			if got, want := x.Body(t), filled("café [X", "]", `, and \"more\"`); got != want {
				t.Errorf("the client gets %s\nwant %s", got, want)
			}
		})
	}
}

// TestAnswerValues: the result of a tool may have any values of JSON. Each number and each
// string of them is a text of its own, however many stand in one list. What a Policy puts in
// the place of one is a string there, and all the others stay as they are. So does a number
// that stands where the API has the string of a text, and is none.
func TestAnswerValues(t *testing.T) {
	const (
		converse = `{"output":{"message":{"role":"assistant","content":[*]}},"stopReason":"end_turn"}`
		result   = `{"toolResult":{"content":[*]}}`
		generate = `{"candidates":[{"content":{"role":"model","parts":[*]},"finishReason":"STOP"}]}`
	)
	in := func(templates ...string) string {
		out := "*"
		for _, template := range templates {
			out = strings.Replace(out, "*", template, 1)
		}
		return out
	}
	bedrock := modelcalltest.Request{Dialect: v1alpha1.AIDialectBedrock, Body: `{"messages":[{"role":"user","content":[{"text":"hello"}]}]}`}
	gemini := modelcalltest.Request{Dialect: v1alpha1.AIDialectGemini, Body: `{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}`}
	mixed := []string{`4`, `"abc"`, `1`, `"caf\u00e9"`, `-3.5e1`}
	for _, c := range []struct {
		name    string
		request modelcalltest.Request
		// body has the values in the places of the @, and texts are the numbers of those that
		// make each text. A value that is no text is in none.
		body   string
		values []string
		texts  [][]int
	}{
		{
			"JSON of Converse", bedrock,
			in(converse, result, `{"json":@},{"json":@},{"json":@},{"json":@},{"json":@},{"json":@}`),
			[]string{`4`, `1`, `true`, `4111`, `null`, `-3.5e1`},
			[][]int{{0}, {1}, {3}, {5}},
		},
		{
			"strings of JSON of Converse", bedrock,
			in(converse, result, `{"json":@},{"json":@},{"json":@}`),
			[]string{`"se"`, `"cret"`, `"caf\u00e9"`},
			[][]int{{0}, {1}, {2}},
		},
		{
			"texts of Converse with both between them", bedrock,
			in(converse, result, `{"text":@},{"json":@},{"text":@},{"json":@},{"text":@},{"searchResult":{"content":[{"text":@},{"text":@}]}},{"text":@}`),
			[]string{`"caf\u00e9 se"`, `7`, `"cr"`, `"secret"`, `"et"`, `"x"`, `"y"`, `" b"`},
			[][]int{{0, 2, 4, 7}, {1}, {3}, {5}, {6}},
		},
		{
			"numbers between the texts of a result", bedrock,
			in(converse, result, `{"text":@},{"text":@},{"text":@},{"text":@},{"text":@}`), mixed,
			[][]int{{1, 3}},
		},
		{
			"numbers between the texts of citations", bedrock,
			in(converse, `{"citationsContent":{"content":[*],"citations":[]}}`, `{"text":@},{"text":@},{"text":@},{"text":@},{"text":@}`), mixed,
			[][]int{{1, 3}},
		},
		{
			"numbers between the parts of Gemini", gemini,
			in(generate, `{"text":@},{"text":@},{"text":@},{"text":@},{"text":@}`), mixed,
			[][]int{{1, 3}},
		},
		{
			"results of the tools of Gemini", gemini,
			in(generate, `{"codeExecutionResult":{"output":@}},{"codeExecutionResult":{"output":@}},{"toolResponse":{"response":@}},{"toolResponse":{"response":@}},{"toolResponse":{"response":[@,@,@]}}`),
			[]string{`4`, `1`, `4111`, `"se"`, `"cret"`, `0.5`, `"x"`},
			[][]int{{0}, {1}, {2}, {3}, {4}, {5}, {6}},
		},
		{
			"numbers between the parts of Mistral",
			modelcalltest.Request{Dialect: v1alpha1.AIDialectMistral, Body: chat},
			`{"choices":[{"index":0,"message":{"role":"assistant","content":[{"type":"text","text":@},{"type":"text","text":@},{"type":"text","text":@},{"type":"text","text":@},{"type":"text","text":@}]},"finish_reason":"stop"}]}`,
			mixed,
			[][]int{{1, 3}},
		},
		{
			"results of the tools of Responses",
			modelcalltest.Request{Dialect: v1alpha1.AIDialectOpenAI, Path: "/v1/responses", Body: `{"model":"chat","input":"hello"}`},
			`{"object":"response","status":"completed","output":[{"type":"mcp_call","name":"f","output":@},{"type":"mcp_call","name":"f","output":@},` +
				`{"type":"shell_call_output","call_id":"s1","output":[{"stdout":@,"stderr":@},{"stdout":@,"stderr":@}]},{"type":"code_interpreter_call","outputs":[{"logs":@},{"logs":@}]}]}`,
			[]string{`4`, `1`, `"se"`, `2`, `"cret"`, `3`, `5`, `"x"`},
			[][]int{{0}, {1}, {2}, {3}, {4}, {5}, {6}, {7}},
		},
		{
			"results of the tools of Messages",
			modelcalltest.Request{Dialect: v1alpha1.AIDialectAnthropic, Body: `{"model":"chat","max_tokens":5,"messages":[{"role":"user","content":"hello"}]}`},
			`{"type":"message","role":"assistant","content":[{"type":"mcp_tool_result","tool_use_id":"t1","content":[{"type":"text","text":@},{"type":"text","text":@}]},` +
				`{"type":"code_execution_tool_result","tool_use_id":"t2","content":{"type":"code_execution_result","stdout":@,"stderr":@,"return_code":0}}],"stop_reason":"end_turn"}`,
			[]string{`4`, `1`, `"se"`, `"cret"`},
			[][]int{{0}, {1}, {2}, {3}},
		},
		{
			"arguments of Ollama",
			modelcalltest.Request{Dialect: v1alpha1.AIDialectOllama, Body: `{"model":"chat","stream":false,"messages":[{"role":"user","content":"hello"}]}`},
			`{"model":"m","message":{"role":"assistant","content":"","tool_calls":[{"function":{"name":"f","arguments":{"a":@,"b":@,"c":[@,@]}}}]},"done":true,"done_reason":"stop"}`,
			[]string{`4`, `1`, `"se"`, `"cret"`},
			[][]int{{0}, {1}, {2}, {3}},
		},
	} {
		filled := func(values []string) string {
			body := c.body
			for _, v := range values {
				body = strings.Replace(body, "@", v, 1)
			}
			return body
		}
		// The text n changes, and at the end all of them.
		for n := range len(c.texts) + 1 {
			t.Run(c.name+"/"+strconv.Itoa(n), func(t *testing.T) {
				x := modelcalltest.New(t, c.request)
				x.Answer("application/json", filled(c.values))
				a, err := x.Call.Answer(t.Context(), x)
				if err != nil {
					t.Fatal(err)
				}
				values, texts := slices.Clone(c.values), a.Texts()
				var read, want []string
				for text := range texts.All() {
					if text.Name || len(text.Bytes()) == 0 {
						continue
					}
					if at := len(read); at < len(c.texts) && (at == n || n == len(c.texts)) {
						text.Set([]byte("[X]"))
						for i, v := range c.texts[at] {
							values[v] = map[bool]string{true: `"[X]"`, false: `""`}[i == 0]
						}
					}
					read = append(read, string(text.Bytes()))
				}
				for _, of := range c.texts {
					text := ""
					for _, i := range of {
						s, err := strconv.Unquote(c.values[i])
						if err != nil {
							s = c.values[i]
						}
						text += s
					}
					want = append(want, text)
				}
				if !slices.Equal(read, want) {
					t.Fatalf("the texts are %q, want %q", read, want)
				}
				if err := texts.Apply(t.Context(), x); err != nil {
					t.Fatal(err)
				}
				if got, want := x.Body(t), filled(values); got != want {
					t.Errorf("the client gets %s\nwant %s", got, want)
				}
			})
		}
	}
}

// TestNoAnswer: what no model wrote, and what onChunk has already shown, has no
// texts in onResponse. Passing tells the last one apart.
func TestNoAnswer(t *testing.T) {
	for _, c := range []struct {
		name    string
		request modelcalltest.Request
		message filtertest.Message
		passing bool
	}{
		{"an error of a provider", modelcalltest.Request{Body: chat}, filtertest.Message{Raw: []byte(`{"error":{"message":"secret"}}`), Code: http.StatusTooManyRequests}, false},
		{"an error of the Node", modelcalltest.Request{Body: chat}, filtertest.Message{Raw: []byte(`{}`), Code: http.StatusOK, Gen: true}, false},
		{"vectors", modelcalltest.Request{Path: "/v1/embeddings", Body: `{"model":"chat","input":"a"}`}, filtertest.Message{Raw: []byte(`{"data":[]}`), Code: http.StatusOK}, false},
		{"a stream that passes", modelcalltest.Request{Body: chat}, filtertest.Message{Unavailable: true, Code: http.StatusOK}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			x := modelcalltest.New(t, c.request)
			x.Call.Passes(c.passing)
			x.Msg = &c.message
			if a, err := x.Call.Answer(t.Context(), x); a != nil || err != nil {
				t.Errorf("Answer = %v, %v, want none", a, err)
			}
			if got := x.Call.Passing(); got != c.passing {
				t.Errorf("Passing = %v, want %v", got, c.passing)
			}
		})
	}
}

// TestAnswerIsTooLarge: an answer that takes more memory than the Node allows for
// one is RZ-AI-013 with 502, and nothing of it stays reserved.
func TestAnswerIsTooLarge(t *testing.T) {
	limits := modelcalltest.Limits()
	limits.ResponseBody = 2 << 10
	document := `{"choices":[{"index":0,"message":{"role":"assistant","content":[` + strings.Repeat(`{"type":"text","text":"a"},`, 80) + `{"type":"text","text":"a"}]}}]}`
	stream := strings.Repeat("data: "+`{"choices":[{"index":0,"delta":{"role":"assistant","content":"a"}}]}`+"\n\n", 80) +
		strings.Repeat("data: "+`{"choices":[{"index":1,"delta":{"tool_calls":[{"index":0,"function":{"name":"f"}}]}}]}`+"\n\n", 20)
	for _, c := range []struct{ request, contentType, body string }{
		{chat, "application/json", document}, {chatStream().request.Body, sse, stream},
	} {
		x := modelcalltest.New(t, modelcalltest.Request{Body: c.request, Options: modelcall.Options{Limits: limits}})
		x.Answer(c.contentType, c.body)
		held := x.Budget.Reserved
		_, err := x.Call.Answer(t.Context(), x)
		if r, ok := x.Call.Refuse(err); !ok || r.Status != http.StatusBadGateway || r.Code != "RZ-AI-013" {
			t.Errorf("%s: Answer = %v, answered with %+v, want 502 RZ-AI-013", c.contentType, err, r)
		}
		if x.Budget.Reserved != held {
			t.Errorf("%s: %d bytes stay reserved, want %d", c.contentType, x.Budget.Reserved, held)
		}
	}
}

// TestPlacesRepeat: what says where a string of the arguments stands comes with each
// piece of it. Where it is what the piece before has said, letter for letter, it is
// marked so, in a request, in a document and in a stream that the Node holds, and nobody
// has to read it again.
func TestPlacesRepeat(t *testing.T) {
	parts := []string{
		`{"functionCall":{"name":"f","partialArgs":[{"jsonPath":"$.a","stringValue":"x","willContinue":true},{"stringValue":"y","jsonPath":"$.b","willContinue":true}],"willContinue":true}}`,
		`{"functionCall":{"partialArgs":[{"jsonPath":"$.a","stringValue":"z"},{"stringValue":"w","jsonPath":"$.b"},{"jsonPath":"$.n","numberValue":1},{"jsonPath":"$.a","stringValue":""}],"willContinue":true}}`,
		`{"functionCall":{}}`,
		`{"functionCall":{"name":"g","partialArgs":[{"jsonPath":"$.a","stringValue":"v"}]}}`,
		`{"functionCall":{"name":"h","partialArgs":[{"jsonPath":"$.a","stringValue":"1","willContinue":true},{"jsonPath":"$['a']","stringValue":"2","willContinue":true}],"willContinue":true}}`,
		`{"functionCall":{"partialArgs":[{"jsonPath":"$['a']","stringValue":"3","willContinue":true},{"jsonPath":"$.a","stringValue":"4"}]}}`,
	}
	want := []string{
		"f", "$.a", "xz", "yw", "$.b", "$.a again", "$.b again", "$.n", "1", "$.a again", "g", "$.a", "v",
		"h", "$.a", "1234", "$['a']", "$['a'] again", "$.a",
	}
	marked := func(texts *modelcall.Texts) (out []string) {
		for text := range texts.All() {
			s := string(text.Bytes())
			if text.Repeat {
				s += " again"
			}
			out = append(out, s)
		}
		return out
	}
	content := func(role string, parts ...string) string {
		return `{"content":{"role":"` + role + `","parts":[` + strings.Join(parts, ",") + `]}}`
	}
	x := modelcalltest.New(t, modelcalltest.Request{
		Dialect: v1alpha1.AIDialectGemini, Stream: true,
		Body: `{"contents":[` + strings.TrimSuffix(strings.TrimPrefix(content("model", parts...), `{"content":`), "}") + `]}`,
	})
	r, err := x.Call.Request(t.Context(), x)
	if err != nil {
		t.Fatal(err)
	}
	if got := marked(r.Texts()); !slices.Equal(got, want) {
		t.Errorf("the request has the texts %q, want %q", got, want)
	}
	stream := ""
	for _, p := range parts {
		stream += `data: {"candidates":[` + content("model", p) + "]}\n\n"
	}
	for contentType, body := range map[string]string{
		"application/json": `{"candidates":[` + content("model", parts...) + `]}`,
		sse:                stream,
	} {
		x.Answer(contentType, body)
		a, err := x.Call.Answer(t.Context(), x)
		if err != nil {
			t.Fatal(err)
		}
		if got := marked(a.Texts()); !slices.Equal(got, want) {
			t.Errorf("the answer as %s has the texts %q, want %q", contentType, got, want)
		}
	}
}

// TestAnswerTakesMemory: a change of an answer is refused where the budget has no
// room, and nothing has changed then.
func TestAnswerTakesMemory(t *testing.T) {
	for _, s := range streams()[:3] {
		x := modelcalltest.New(t, s.request)
		x.Answer(s.contentType, s.body(t))
		x.Budget.Limit = x.Budget.Reserved + 1
		if _, err := x.Call.Answer(t.Context(), x); !errors.Is(err, filter.ErrBudget) || x.Budget.Reserved != x.Budget.Limit-1 {
			t.Errorf("Answer without room = %v, and %d bytes are reserved", err, x.Budget.Reserved)
		}
		x.Budget.Limit = 0
		a, err := x.Call.Answer(t.Context(), x)
		if err != nil {
			t.Fatal(err)
		}
		held := x.Budget.Reserved
		x.Budget.Limit = held + 1<<10
		texts := a.Texts()
		mask(texts)
		if err := texts.Apply(t.Context(), x); !errors.Is(err, filter.ErrBudget) || x.Body(t) != s.body(t) || x.Budget.Reserved != held {
			t.Errorf("Apply without room = %v, and %d bytes are reserved, want filter.ErrBudget and %d", err, x.Budget.Reserved, held)
		}
	}
}

// kept returns what the request of x keeps in memory.
func kept(t testing.TB, x *modelcalltest.Exchange) int64 {
	t.Helper()
	r, err := x.Call.Request(t.Context(), x)
	if err != nil {
		t.Fatal(fmt.Errorf("the request: %w", err))
	}
	return r.Decoded.Cost()
}
