// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// streaming is a stream that a Reader follows the runs of.
type streaming struct {
	name     string
	format   Format
	payloads []string
	// ends are the runs that end, with the number of the event that ends them.
	ends []string
	// late is the frame that Late makes of the text x"y for the first run that
	// ends.
	late string
}

func streamings() []streaming {
	const (
		openai    = v1alpha1.AIDialectOpenAI
		anthropic = v1alpha1.AIDialectAnthropic
		gemini    = v1alpha1.AIDialectGemini
		bedrock   = v1alpha1.AIDialectBedrock
		ollama    = v1alpha1.AIDialectOllama
	)
	return []streaming{
		{
			"Chat", streamOf(openai, APIChat),
			[]string{
				`{"id":"c","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"content":"a"}}]}`,
				`{"id":"c","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{"}}]}}]}`,
				`{"id":"c","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
			},
			[]string{"2 text 0/0 text", "2 tool call 0/0 function JSON"},
			`data: {"id":"c","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"content":"x\"y"},"finish_reason":null}]}` + "\n\n",
		},
		{
			"Responses", streamOf(openai, APIResponses),
			[]string{
				`{"type":"response.output_text.delta","sequence_number":4,"item_id":"msg","output_index":1,"content_index":0,"delta":"a"}`,
				`{"type":"response.output_text.done","sequence_number":5,"item_id":"msg","output_index":1,"content_index":0,"text":"a"}`,
			},
			[]string{"1 text 0/" + strconv.Itoa(itemBlocks) + " output_text"},
			"event: response.output_text.delta\n" +
				`data: {"type":"response.output_text.delta","sequence_number":5,"item_id":"msg` + tagOf("msg") + `","output_index":1,"content_index":0,"delta":"x\"y","logprobs":[]}` + "\n\n",
		},
		{
			"Messages", streamOf(anthropic, APIMessages),
			[]string{
				`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{"}}`,
				`{"type":"content_block_stop","index":1}`,
			},
			[]string{"1 tool call 0/1 input_json JSON"},
			"event: content_block_delta\n" + `data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"x\"y"}}` + "\n\n",
		},
		{
			// The signature is the end of the thinking of its own block alone.
			"Messages, thinking", streamOf(anthropic, APIMessages),
			[]string{
				`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`,
				`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"a"}}`,
				`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"a"}}`,
				`{"type":"content_block_delta","index":2,"delta":{"type":"thinking_delta","thinking":"a"}}`,
				`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"c2ln"}}`,
				`{"type":"content_block_stop","index":0}`,
				`{"type":"content_block_stop","index":1}`,
				`{"type":"content_block_stop","index":2}`,
			},
			[]string{"4 reasoning 0/0 thinking", "6 text 0/1 text", "7 reasoning 0/2 thinking"},
			"event: content_block_delta\n" + `data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"x\"y"}}` + "\n\n",
		},
		{
			"Gemini", streamOf(gemini, APIGemini),
			[]string{
				`{"candidates":[{"content":{"parts":[{"text":"a","thought":true}],"role":"model"}}],"modelVersion":"g","responseId":"r"}`,
				`{"candidates":[{"content":{"parts":[{"text":"b"}],"role":"model"}}],"modelVersion":"g","responseId":"r"}`,
				`{"candidates":[{"content":{"parts":[{"text":"c"}],"role":"model"},"finishReason":"STOP"}],"modelVersion":"g","responseId":"r"}`,
			},
			[]string{"1 reasoning 0/0 text", "2 text 0/1 text"},
			`data: {"candidates":[{"content":{"parts":[{"text":"x\"y","thought":true}],"role":"model"},"index":0}],"modelVersion":"g","responseId":"r"}` + "\n\n",
		},
		{
			"Ollama", streamOf(ollama, APIOllama),
			[]string{
				`{"model":"o","created_at":"2026-01-01T00:00:00Z","message":{"role":"assistant","content":"a"},"done":false}`,
				`{"model":"o","created_at":"2026-01-01T00:00:01Z","message":{"role":"assistant","content":""},"done":true,"done_reason":"stop"}`,
			},
			[]string{"1 text 0/0 content"},
			`{"model":"o","created_at":"2026-01-01T00:00:00Z","message":{"role":"assistant","content":"x\"y"},"done":false}` + "\n",
		},
		{
			"Converse", streamOf(bedrock, APIConverse),
			[]string{
				`contentBlockDelta {"contentBlockIndex":2,"delta":{"text":"a"}}`,
				`contentBlockStop {"contentBlockIndex":2}`,
			},
			[]string{"1 text 0/2 text"},
			`event contentBlockDelta {"contentBlockIndex":2,"delta":{"text":"x\"y"}}` + "\n",
		},
		{
			"InvokeModel", streamOf(bedrock, APIInvoke),
			chunksOf(
				`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"a"}}`,
				`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{"}}`,
				`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"c2ln"}}`,
				`{"type":"content_block_stop","index":1,"amazon-bedrock-guardrailAction":"NONE"}`,
			),
			[]string{"2 reasoning 0/0 thinking", "3 tool call 0/1 input_json JSON"},
			`chunk - {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"x\"y"}}` + "\n",
		},
	}
}

// writeRun writes down a run that ends with the event at.
func writeRun(at int, r Run) string {
	s := strconv.Itoa(at) + " " + r.Kind.String() + " " + strconv.Itoa(r.Message) + "/" + strconv.Itoa(r.Block) + " " + r.Type
	if r.JSON {
		s += " JSON"
	}
	return s
}

// TestRunsEnd: every run of a stream ends once, with the event that says so, and
// Late makes an event of the API for a piece that was held back, which reads as
// one more piece of the run. A Reader that does not follow the runs ends none.
func TestRunsEnd(t *testing.T) {
	for _, s := range streamings() {
		framing := s.format.Framing("")
		r := NewReader(s.format, framing, AnswerOptions{Tag: tagOf, Runs: true})
		quiet := NewReader(s.format, framing, AnswerOptions{})
		var got []string
		late := ""
		for i, p := range s.payloads {
			frame := frameOf(t, framing, p)
			if framing == FramingLines {
				frame = append(frame, '\n')
			}
			if e, err := quiet.Read(frame); err != nil || len(slices.Collect(e.Ends())) > 0 {
				t.Errorf("%s: without Runs event %d ends some, %v", s.name, i, err)
			}
			e, err := r.Read(frame)
			if err != nil {
				t.Fatal(err)
			}
			for run := range e.Ends() {
				got = append(got, writeRun(i, run))
				piece, err := e.Late(run, []byte(`x"y`), 1<<16)
				if err != nil {
					t.Errorf("%s: Late(%+v): %v", s.name, run, err)
					continue
				}
				if again, ok := piece.Run(0); !ok || again != run || string(piece.TextBytes(nil, piece.Texts[0])) != `x"y` || !piece.Commits {
					t.Errorf("%s: a late piece %q is of the run %+v, %t, want %+v", s.name, piece.TextBytes(nil, piece.Texts[0]), again, ok, run)
				}
				out, err := piece.Bytes()
				if err != nil {
					t.Fatal(err)
				}
				if late == "" {
					if late = string(out); framing == FramingEvents {
						late = string(decodeEvents(t, out))
					}
				}
				fresh := NewReader(s.format, framing, AnswerOptions{})
				if e, err := fresh.Read(out); err != nil || !e.Commits || len(e.Texts) != 1 {
					t.Errorf("%s: the late event %q reads as %d texts, %v", s.name, out, len(e.Texts), err)
				}
			}
		}
		if !slices.Equal(got, s.ends) {
			t.Errorf("%s: the runs end as %q, want %q", s.name, got, s.ends)
		}
		if late != s.late {
			t.Errorf("%s: the late event is\n%q, want\n%q", s.name, late, s.late)
		}
	}
}

// TestLateErrors: Late refuses a run that does not end with the event, a text that
// is no UTF-8, and one that needs more than its bound, and takes no more than the
// bound that it documents.
func TestLateErrors(t *testing.T) {
	s := streamings()[0]
	r := NewReader(s.format, FramingSSE, AnswerOptions{Runs: true})
	var e *Event
	for _, p := range s.payloads {
		var err error
		if e, err = r.Read(frameOf(t, FramingSSE, p)); err != nil {
			t.Fatal(err)
		}
	}
	run := slices.Collect(e.Ends())[0]
	other := run
	other.Message = 7
	if _, err := e.Late(other, []byte("a"), 1<<16); !errors.Is(err, errRun) {
		t.Errorf("a run that does not end: %v, want %v", err, errRun)
	}
	if _, err := e.Late(run, []byte("a\xff"), 1<<16); !errors.Is(err, jsonval.ErrInvalidUTF8) {
		t.Errorf("a text that is no UTF-8: %v, want %v", err, jsonval.ErrInvalidUTF8)
	}
	long := []byte(strings.Repeat("\n", 10_000))
	if _, err := e.Late(run, long, 10_000); !errors.Is(err, jsonval.ErrTooLarge) {
		t.Errorf("a text over the bound: %v, want %v", err, jsonval.ErrTooLarge)
	}
	if _, err := e.Late(run, long, int64(2*jsonval.EscapedLen(long)+8<<10)); err != nil {
		t.Errorf("with the bound that Late documents: %v", err)
	}
}

// TestRunsAreBounded: a stream with more open runs than a Reader follows ends as
// one with too many parts does.
func TestRunsAreBounded(t *testing.T) {
	r := NewReader(streamOf(v1alpha1.AIDialectOpenAI, APIChat), FramingSSE, AnswerOptions{Runs: true})
	for i := range maxEntries + 1 {
		_, err := r.Read(frameOf(t, FramingSSE, `{"choices":[{"index":`+strconv.Itoa(i)+`,"delta":{"content":"a"}}]}`))
		if over := i == maxEntries; over != errors.Is(err, jsonval.ErrTooLarge) {
			t.Fatalf("run %d: %v", i, err)
		}
	}
}

// TestRunsOfToolResults: the pieces that a stream gives of what a tool of the
// provider has answered make runs of their own, two of them side by side in a
// shell of Responses.
func TestRunsOfToolResults(t *testing.T) {
	r := NewReader(streamOf(v1alpha1.AIDialectOpenAI, APIResponses), FramingSSE, AnswerOptions{Runs: true})
	e, err := r.Read(frameOf(t, FramingSSE, `{"type":"response.shell_call_output_content.delta","item_id":"i","output_index":0,"command_index":0,"delta":{"stdout":"a","stderr":"b"}}`))
	if err != nil {
		t.Fatal(err)
	}
	var types []string
	for i := range e.Texts {
		if run, ok := e.Run(i); ok && run.Kind == KindToolResult {
			types = append(types, run.Type)
		}
	}
	if want := []string{"shell_call_output_content.stdout", "shell_call_output_content.stderr"}; !slices.Equal(types, want) {
		t.Errorf("the runs of a shell are %q, want %q", types, want)
	}
}

// TestRewrite: Rewrite puts new content in the place of a text and leaves every
// other byte: a number stays one where the content is one, a member name becomes
// another, the log probabilities go.
func TestRewrite(t *testing.T) {
	r, err := Decode(v1alpha1.AIDialectOpenAI, Input{
		Method: "POST", Path: "/v1/chat/completions",
		Body: []byte(`{"model": "m", "messages": [{"role":"user","content":"call 555"},{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"f","arguments":"{\"n\":5}"}}]}]}`),
	}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	find := func(c *Content, text string) int {
		i := slices.IndexFunc(c.Texts, func(x Text) bool { return string(c.TextBytes(nil, x)) == text })
		if i < 0 {
			t.Fatalf("there is no text %q", text)
		}
		return i
	}
	out, err := r.Rewrite([]Rewrite{
		{Text: find(&r.Content, "call 555"), With: []byte("call \"me\"\n")},
		{Text: find(&r.Content, `{"n":5}`), With: []byte(`{"n":0}`)},
	}, 1<<16)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"model": "m", "messages": [{"role":"user","content":"call \"me\"\n"},{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"f","arguments":"{\"n\":0}"}}]}]}`
	if string(out) != want {
		t.Errorf("Rewrite = %s, want %s", out, want)
	}
	if _, err := r.Rewrite([]Rewrite{{Text: 0, With: []byte("\xff")}}, 1<<16); err == nil {
		t.Error("Rewrite takes a text that is no UTF-8")
	}
	if _, err := r.Rewrite([]Rewrite{{Text: 0, With: []byte("b")}}, 100); !errors.Is(err, jsonval.ErrTooLarge) {
		t.Errorf("Rewrite with 100 bytes: %v, want %v", err, jsonval.ErrTooLarge)
	}

	// Values that no API gives are texts too.
	reader := NewReader(streamOf(v1alpha1.AIDialectOpenAI, APIChat), FramingSSE, AnswerOptions{})
	e, err := reader.Read(frameOf(t, FramingSSE, `{"choices":[{"index":0,"delta":{"content":"ab"},"logprobs":{"content":[{"token":"ab"}]}}],"note":{"a b":4111111111}}`))
	if err != nil {
		t.Fatal(err)
	}
	frame, err := e.Rewrite([]Rewrite{
		{Text: find(&e.Content, "ab"), With: []byte("")},
		{Text: find(&e.Content, "a b"), With: []byte("c d")},
		{Text: find(&e.Content, "4111111111"), With: []byte("12")},
	}, 1<<16)
	if err != nil {
		t.Fatal(err)
	}
	if want := `data: {"choices":[{"index":0,"delta":{"content":""},"logprobs":{"content":[]}}],"note":{"c d":12}}` + "\n\n"; string(frame) != want {
		t.Errorf("Rewrite = %q, want %q", frame, want)
	}
	frame, err = e.Rewrite([]Rewrite{{Text: find(&e.Content, "4111111111"), With: []byte("[card]")}}, 1<<16)
	if err != nil || !strings.Contains(string(frame), `"a b":"[card]"`) {
		t.Errorf("Rewrite of a number to a text = %q, %v", frame, err)
	}
}

// TestRedactJSON: a JSON text stays one when a match in it is replaced, whether it
// is there at once or in pieces that are cut anywhere.
func TestRedactJSON(t *testing.T) {
	const text = `{"card":"4111 1111","n":[41111111,true],"4111":null}`
	var all []Replacement
	for at := 0; ; {
		i := strings.Index(text[at:], "4111")
		if i < 0 {
			break
		}
		all = append(all, Replacement{From: at + i, To: at + i + 4, With: "[x]"})
		at += i + 4
	}
	out, err := RedactJSON([]byte(text), all, 1<<16, nil)
	if err != nil || !json.Valid(out) || strings.Contains(string(out), "4111") {
		t.Errorf("RedactJSON = %s, %v", out, err)
	}
	in := []byte(text)
	if same, err := RedactJSON(in, nil, 1<<10, nil); err != nil || &same[0] != &in[0] {
		t.Errorf("RedactJSON without a match = %s, %v, want the text itself", same, err)
	}
	if _, err := RedactJSON([]byte(text), []Replacement{{From: 5, To: 100}}, 1<<16, nil); !errors.Is(err, errReplacement) {
		t.Errorf("RedactJSON behind the text: %v, want %v", err, errReplacement)
	}
	for cut := range len(text) + 1 {
		var a Arguments
		joined := redactArguments(t, &a, text[:cut], 0, all)
		joined += redactArguments(t, &a, text[cut:], cut, all)
		if !json.Valid([]byte(joined)) || strings.Contains(joined, "4111") {
			t.Errorf("cut at %d the pieces make %s", cut, joined)
		}
	}
}

// redactArguments gives a the piece of a text that starts at from, with what of the
// replacements is in it.
func redactArguments(t *testing.T, a *Arguments, piece string, from int, all []Replacement) string {
	t.Helper()
	var in []Replacement
	for _, r := range all {
		start, end := max(r.From-from, 0), min(r.To-from, len(piece))
		if start < end {
			in = append(in, Replacement{From: start, To: end, With: r.With})
		}
	}
	out, err := a.Redact([]byte(piece), in, false, 1<<16, nil)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

// TestEventCost: what an event holds beside its frame is no more than its Cost.
func TestEventCost(t *testing.T) {
	const n = 200
	for _, f := range answerFixtures() {
		for i, frame := range frames(t, f.framing(), f.body(t)) {
			var e *Event
			got := allocs.Held(func() any {
				kept := make([]*Event, n)
				for j := range kept {
					r := NewReader(f.format(), f.framing(), AnswerOptions{Tag: tagOf})
					var err error
					if e, err = r.Read(frame); err != nil {
						t.Skip(err)
					}
					kept[j] = e
				}
				return kept
			})
			if got > n*(e.Cost()+64)+fewKiB {
				t.Errorf("%s: %d events of frame %d hold %d bytes each, and say %d", f.file, n, i, got/n, e.Cost())
			}
		}
	}
}
