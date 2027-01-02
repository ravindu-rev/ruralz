// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package genai

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// message is a message as a receiver of the span reads it.
type message struct {
	Role  string           `json:"role"`
	Parts []map[string]any `json:"parts"`
}

// read reads the text of an attribute.
func read[T any](tb testing.TB, text []byte) (out []T) {
	tb.Helper()
	if len(text) == 0 {
		return nil
	}
	if err := json.Unmarshal(text, &out); err != nil {
		tb.Fatal(err)
	}
	return out
}

// quote returns s as a JSON string.
func quote(s string) string {
	b, err := json.Marshal(s)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// user returns a message of the user in the form of Chat Completions.
func user(text string) string { return `{"role":"user","content":` + quote(text) + `}` }

// TestRequestContent: of every part that an API documents for a prompt, the span
// shows what the design says: texts, reasoning, tool calls and results as they
// are, media and references by their kind.
func TestRequestContent(t *testing.T) {
	for name, g := range prompts(t) {
		t.Run(name, func(t *testing.T) {
			golden(t, "request-"+name, record(t, g.request(t), dialect.FramingNone))
		})
	}
}

// TestAnswerContent: of every answer of an API, whole or in a stream, the span
// shows one message, whose parts are those that the events of a stream make
// together, whether they come one by one or at once.
func TestAnswerContent(t *testing.T) {
	for _, file := range answers(t) {
		t.Run(file, func(t *testing.T) {
			g, framing, body := asked(t, file)
			one := record(t, g.request(t), framing, frames(t, framing, body)...)
			golden(t, "answer-"+file, one)
			if at := record(t, g.request(t), framing, body); !bytes.Equal(at.OutputMessages, one.OutputMessages) {
				t.Errorf("at once the answer shows as\n%s\nand event by event as\n%s", at.OutputMessages, one.OutputMessages)
			}
		})
	}
}

// TestRequestParts: each part of a prompt on its own, where the fixtures do not
// tell why it shows as it does.
func TestRequestParts(t *testing.T) {
	for _, c := range []struct {
		name string
		g    generation
		want string
	}{
		{"a text with escapes", chat(`{"role":"user","content":"a \"b\"\n\u00e9 \ud83d\ude00 \/"}`), `[{"role":"user","parts":[{"type":"text","content":"a \"b\"\n\u00e9 \ud83d\ude00 \/"}]}]`},
		{"an empty text", chat(user("")), `[{"role":"user","parts":[]}]`},
		{"a role that the API does not have", generation{dialect: v1alpha1.AIDialectOllama, path: "/api/chat", body: `{"model":"m","messages":[{"role":"judge","content":"a"}]}`}, `[{"role":"unknown","parts":[{"type":"text","content":"a"}]}]`},
		{"an image", chat(`{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,aGk="}}]}`), `[{"role":"user","parts":[{"type":"blob","modality":"image"}]}]`},
		{"an image by its URL", chat(`{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://example.com/a.png?key=k1"}}]}`), `[{"role":"user","parts":[{"type":"openai.image_url"}]}]`},
		{"a file by its ID", chat(`{"role":"user","content":[{"type":"file","file":{"file_id":"file-1"}}]}`), `[{"role":"user","parts":[{"type":"openai.file"}]}]`},
		{"a part of a type to come", chat(`{"role":"user","content":[{"type":"hologram","hologram":{"data":"aGk="}}]}`), `[{"role":"user","parts":[{"type":"openai.hologram"}]}]`},
		{"a part whose type is no word", chat(`{"role":"user","content":[{"type":"a \"b\"","data":"aGk="}]}`), `[{"role":"user","parts":[{"type":"openai.unknown"}]}]`},
		{"arguments that are a JSON text", chat(`{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"f","arguments":" { \"a\" : [1, true, null, \"x\\ty\"] } "}}]}`), `[{"role":"assistant","parts":[{"type":"tool_call","id":"c","name":"f","arguments":{"a":[1,true,null,"x\ty"]}}]}]`},
		{"arguments that are none", chat(`{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"f","arguments":"{\"a\":"}}]}`), `[{"role":"assistant","parts":[{"type":"tool_call","id":"c","name":"f","arguments":"{\"a\":"}]}]`},
		{"arguments with half a character", chat(`{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"f","arguments":"\"\\ud83d\""}}]}`), `[{"role":"assistant","parts":[{"type":"tool_call","id":"c","name":"f","arguments":"\"\\ud83d\""}]}]`},
		{"a call without arguments", chat(`{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"f","arguments":""}}]}`), `[{"role":"assistant","parts":[{"type":"tool_call","id":"c","name":"f"}]}]`},
		{"an ID and a name without an end", chat(`{"role":"assistant","tool_calls":[{"id":"` + strings.Repeat("i", 300) + `","type":"function","function":{"name":"` + strings.Repeat("n", 300) + `","arguments":"{}"}}]}`), `[{"role":"assistant","parts":[{"type":"tool_call","id":"` + strings.Repeat("i", maxLabel) + `","name":"` + strings.Repeat("n", maxLabel) + `","arguments":{}}]}]`},
		{"two results without an ID, one of them empty", generation{dialect: v1alpha1.AIDialectGemini, path: "/v1beta/models/m:generateContent", body: `{"contents":[{"role":"user","parts":[{"functionResponse":{"name":"a","response":{"ok":true}}},{"functionResponse":{"name":"b"}}]}]}`}, `[{"role":"user","parts":[{"type":"tool_call_response","response":{"ok":true}},{"type":"tool_call_response","response":""}]}]`},
		{"a result that is an image", generation{dialect: v1alpha1.AIDialectAnthropic, path: "/v1/messages", body: `{"model":"m","max_tokens":1,"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"t","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"aGk="}}]}]}]}`}, `[{"role":"user","parts":[{"type":"blob","modality":"image"},{"type":"tool_call_response","id":"t","response":""}]}]`},
		{"arguments with a member twice", generation{dialect: v1alpha1.AIDialectOllama, path: "/api/chat", body: `{"model":"m","messages":[{"role":"assistant","tool_calls":[{"function":{"name":"f","arguments":{"type":"a b","n":-1.5e3}}}]}]}`}, `[{"role":"assistant","parts":[{"type":"tool_call","name":"f","arguments":{"type":"a b","n":-1.5e3}}]}]`},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := record(t, c.g.request(t), dialect.FramingNone)
			if string(got.InputMessages) != c.want || got.SystemInstructions != nil || got.OutputMessages != nil {
				t.Errorf("the messages are\n%s\nwant\n%s", got.InputMessages, c.want)
			}
		})
	}
}

// TestValueLimits: a JSON value shows as one up to 16 levels and 256 entries in
// one array or object, and as its text past that.
func TestValueLimits(t *testing.T) {
	nested := func(n int) string { return strings.Repeat("[", n) + strings.Repeat("]", n) }
	list := func(n int) string { return "[" + strings.TrimSuffix(strings.Repeat("1,", n), ",") + "]" }
	object := func(n int) string {
		var b strings.Builder
		for i := range n {
			fmt.Fprintf(&b, `,"m%d":1`, i)
		}
		return "{" + b.String()[1:] + "}"
	}
	for _, c := range []struct {
		name, value string
		whole       bool
	}{
		{"16 levels", nested(16), true},
		{"17 levels", nested(17), false},
		{"256 elements", list(256), true},
		{"257 elements", list(257), false},
		{"256 members", object(256), true},
		{"257 members", object(257), false},
		{"many short lists", "[" + strings.TrimSuffix(strings.Repeat(list(200)+",", 20), ",") + "]", true},
	} {
		for form, g := range map[string]generation{
			"a value":          {dialect: v1alpha1.AIDialectOllama, path: "/api/chat", body: `{"model":"m","messages":[{"role":"assistant","tool_calls":[{"function":{"name":"f","arguments":` + c.value + `}}]}]}`},
			"text in a string": chat(`{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"f","arguments":` + quote(c.value) + `}}]}`),
		} {
			got := read[message](t, record(t, g.request(t), dialect.FramingNone).InputMessages)[0].Parts[0]["arguments"]
			if text, ok := got.(string); ok == c.whole || ok && text != c.value {
				t.Errorf("%s as %s shows as %.80v", c.name, form, got)
			}
		}
	}
}

// TestPromptOverTheLimit: what is left out of a prompt that is longer than an
// attribute.
func TestPromptOverTheLimit(t *testing.T) {
	texts := func(m message) (out []string) {
		for _, p := range m.Parts {
			out = append(out, fmt.Sprint(p["content"]))
		}
		return out
	}
	long := strings.Repeat("caf\u00e9 \U0001f600 \"b\"\n", 5000)

	t.Run("the oldest messages go first, each as a whole", func(t *testing.T) {
		const n = 100
		var all []string
		for i := range n {
			all = append(all, user(strconv.Itoa(i)+strings.Repeat("a", 1000+i)))
		}
		c := record(t, chat(strings.Join(all, ",")).request(t), dialect.FramingNone)
		got := read[message](t, c.InputMessages)
		for i, m := range got {
			if want := n - len(got) + i; texts(m)[0] != strconv.Itoa(want)+strings.Repeat("a", 1000+want) {
				t.Errorf("message %d is %.20s, want message %d as it was sent", i, texts(m)[0], want)
			}
		}
		next := len(`{"role":"user","parts":[{"type":"text","content":""}]},`) + len(texts(got[0])[0])
		if len(c.InputMessages)+next <= maxText {
			t.Errorf("%d messages in %d bytes: there is room for one more", len(got), len(c.InputMessages))
		}
	})
	t.Run("one text loses its end", func(t *testing.T) {
		c := record(t, chat(user("the question before it")+","+user(long)).request(t), dialect.FramingNone)
		got := read[message](t, c.InputMessages)
		if len(got) != 1 || !strings.HasPrefix(long, texts(got[0])[0]) {
			t.Fatalf("%d messages, the last one %.40q", len(got), texts(got[len(got)-1]))
		}
		if len(c.InputMessages) < maxText-16 {
			t.Errorf("%d bytes of %d are used", len(c.InputMessages), maxText)
		}
	})
	t.Run("a long document leaves the question behind it whole", func(t *testing.T) {
		body := `{"role":"user","content":[{"type":"text","text":` + quote(long) + `},{"type":"text","text":"What is it about?"}]}`
		got := read[message](t, record(t, chat(body).request(t), dialect.FramingNone).InputMessages)
		if parts := texts(got[0]); len(parts) != 2 || !strings.HasPrefix(long, parts[0]) || len(parts[0]) < 20_000 || parts[1] != "What is it about?" {
			t.Errorf("the parts are %.40q", parts)
		}
	})
	t.Run("two long texts have the same length", func(t *testing.T) {
		body := `{"role":"user","content":[{"type":"text","text":` + quote(long) + `},{"type":"text","text":` + quote(long[1:]) + `}]}`
		got := read[message](t, record(t, chat(body).request(t), dialect.FramingNone).InputMessages)
		if parts := texts(got[0]); len(parts) != 2 || len(quote(parts[0]))-len(quote(parts[1])) > 24 || len(quote(parts[0]))+len(quote(parts[1])) < maxText-200 {
			t.Errorf("the parts have %d and %d bytes", len(quote(parts[0])), len(quote(parts[1])))
		}
	})
	t.Run("of a message of many parts the oldest go", func(t *testing.T) {
		var parts []string
		for i := range 100 {
			parts = append(parts, `{"type":"text","text":"`+strconv.Itoa(i)+strings.Repeat(" b", 1000)+`"}`)
		}
		got := texts(read[message](t, record(t, chat(`{"role":"user","content":[`+strings.Join(parts, ",")+`]}`).request(t), dialect.FramingNone).InputMessages)[0])
		if len(got) < 25 || len(got) > 32 {
			t.Fatalf("%d parts", len(got))
		}
		for i, text := range got {
			if want := strconv.Itoa(100 - len(got) + i); !strings.HasPrefix(text, want+" b") || len(text) < 1000 {
				t.Errorf("part %d is %.10q of %d bytes, want the start of part %s", i, text, len(text), want)
			}
		}
	})
	t.Run("the arguments of a call show as text without its end", func(t *testing.T) {
		value := `{"a":` + quote(long) + `}`
		for form, args := range map[string]string{"openai": quote(value), "ollama": value} {
			g := chat(`{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"f","arguments":` + args + `}}]}`)
			if form == "ollama" {
				g.dialect, g.path = v1alpha1.AIDialectOllama, "/api/chat"
			}
			c := record(t, g.request(t), dialect.FramingNone)
			got, ok := read[message](t, c.InputMessages)[0].Parts[0]["arguments"].(string)
			if !ok || !strings.HasPrefix(value, got) || len(c.InputMessages) < maxText-16 {
				t.Errorf("%s: the arguments are %.40q in %d bytes", form, got, len(c.InputMessages))
			}
		}
	})
	t.Run("an older message with such arguments goes as a whole", func(t *testing.T) {
		g := chat(`{"role":"assistant","tool_calls":[{"function":{"name":"f","arguments":{"a":` + quote(long) + `}}}]},` + user("And?"))
		g.dialect, g.path = v1alpha1.AIDialectOllama, "/api/chat"
		if got := record(t, g.request(t), dialect.FramingNone).InputMessages; string(got) != `[{"role":"user","parts":[{"type":"text","content":"And?"}]}]` {
			t.Errorf("the messages are %.200s", got)
		}
	})
	t.Run("a system prompt has a limit of its own", func(t *testing.T) {
		g := generation{dialect: v1alpha1.AIDialectAnthropic, path: "/v1/messages", body: `{"model":"m","max_tokens":1,"system":` + quote(long) + `,"messages":[` + user("Hi") + `]}`}
		c := record(t, g.request(t), dialect.FramingNone)
		if got := read[map[string]any](t, c.SystemInstructions); len(got) != 1 || !strings.HasPrefix(long, got[0]["content"].(string)) || len(c.SystemInstructions) < maxText-16 {
			t.Errorf("the system prompt has %d parts in %d bytes", len(got), len(c.SystemInstructions))
		}
		if string(c.InputMessages) != `[{"role":"user","parts":[{"type":"text","content":"Hi"}]}]` {
			t.Errorf("the messages are %s", c.InputMessages)
		}
	})
	t.Run("a prompt of nothing but parts by reference", func(t *testing.T) {
		part := `{"type":"file","file":{"file_id":"file-1"}}`
		c := record(t, chat(`{"role":"user","content":[`+strings.Repeat(part+",", 5000)+part+`]}`).request(t), dialect.FramingNone)
		if n := len(read[message](t, c.InputMessages)[0].Parts); n < 1000 || n > 1500 {
			t.Errorf("%d parts", n)
		}
	})
}

// delta returns an event of a Chat Completions stream.
func delta(d string) []byte { return []byte(`data: {"choices":[{"index":0,"delta":` + d + "}]}\n\n") }

// TestAnswerOverTheLimit: what is left out of an answer that is longer than an
// attribute.
func TestAnswerOverTheLimit(t *testing.T) {
	g := generation{dialect: v1alpha1.AIDialectOpenAI, path: "/v1/chat/completions", body: `{"model":"m","stream":true,"messages":[` + user("Hi") + `]}`}
	stream := func(events ...[]byte) []message {
		return read[message](t, record(t, g.request(t), dialect.FramingSSE, events...).OutputMessages)
	}
	word := "\u00e9t\u00e9 \"lamp\"\n "

	t.Run("a long reasoning leaves the answer whole", func(t *testing.T) {
		var events [][]byte
		for range 5000 {
			events = append(events, delta(`{"reasoning_content":`+quote(word)+`}`))
		}
		answer := ""
		for range 100 {
			events = append(events, delta(`{"content":`+quote(word)+`}`))
			answer += word
		}
		got := stream(events...)[0].Parts
		if len(got) != 2 || got[0]["type"] != "reasoning" || got[1]["content"] != answer {
			t.Fatalf("the parts are %.200v", got)
		}
		if text := got[0]["content"].(string); !strings.HasPrefix(strings.Repeat(word, 5000), text) || len(text) < 20_000 {
			t.Errorf("the reasoning has %d bytes", len(text))
		}
	})
	t.Run("a text that is cut takes no more", func(t *testing.T) {
		var events [][]byte
		all := ""
		for i := range 8000 {
			piece := strconv.Itoa(i) + " "
			events = append(events, delta(`{"content":`+quote(piece)+`}`))
			all += piece
		}
		text := stream(events...)[0].Parts[0]["content"].(string)
		if !strings.HasPrefix(all, text) || len(text) < maxText-1000 {
			t.Errorf("a text of %d bytes, which ends in %q", len(text), text[len(text)-20:])
		}
	})
	t.Run("of many long calls the first show", func(t *testing.T) {
		var events [][]byte
		for i := range 100 {
			events = append(events,
				delta(fmt.Sprintf(`{"tool_calls":[{"index":%d,"id":"call_%d","function":{"name":"f","arguments":"{\"a\":\""}}]}`, i, i)),
				delta(fmt.Sprintf(`{"tool_calls":[{"index":%d,"function":{"arguments":"%s\"}"}}]}`, i, strings.Repeat("b", 1500))))
		}
		parts, long := stream(events...)[0].Parts, 0
		for i, p := range parts {
			args, _ := p["arguments"].(string)
			if p["id"] != fmt.Sprintf("call_%d", i) || p["name"] != "f" || !strings.HasPrefix(args, `{"a":"`) {
				t.Errorf("call %d is %.80v", i, p)
			}
			if len(args) >= 1000 {
				long++
			}
		}
		if long < 25 || len(parts) == 100 {
			t.Errorf("%d calls show, %d of them with their arguments", len(parts), long)
		}
	})
	t.Run("many short parts", func(t *testing.T) {
		var events [][]byte
		for i := range 3000 {
			events = append(events, delta(fmt.Sprintf(`{"tool_calls":[{"index":%d,"id":"call_%d","function":{"name":"f","arguments":"{}"}}]}`, i, i)))
		}
		if n := len(stream(events...)[0].Parts); n < 300 {
			t.Errorf("%d calls", n)
		}
	})
}

// calling returns an event of a Gemini stream with a part of a call.
func calling(call string) string {
	return `data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":` + call + `}]}}]}` + "\n\n"
}

// TestPiecesOverTheLimit: the arguments of a call that came in pieces show as one
// value and, where they are more than a span shows as one or than it has room for, as
// the text of it.
func TestPiecesOverTheLimit(t *testing.T) {
	g := generation{dialect: v1alpha1.AIDialectGemini, path: "/v1beta/models/m:streamGenerateContent", query: "alt=sse", body: `{"contents":[{"role":"user","parts":[{"text":"Hi"}]}]}`}
	for _, c := range []struct {
		name   string
		pieces int
		text   string
		// whole and value say that all of the pieces show, and as a JSON value.
		whole, value bool
	}{
		{"as many as an array shows", maxEntries, "a b", true, true},
		{"one more", maxEntries + 1, "a b", true, false},
		{"longer than the span shows", 60, strings.Repeat("a\"b", 300), false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			piece := `{"jsonPath":"$.a","stringValue":` + quote(c.text) + `,"willContinue":true}`
			events := [][]byte{[]byte(calling(`{"name":"f","willContinue":true}`))}
			for range c.pieces {
				events = append(events, []byte(calling(`{"partialArgs":[`+piece+`],"willContinue":true}`)))
			}
			events = append(events, []byte(calling(`{}`)))
			messages := read[message](t, record(t, g.request(t), dialect.FramingSSE, events...).OutputMessages)
			if len(messages) != 1 || len(messages[0].Parts) != 1 {
				t.Fatalf("%d messages: %.200v", len(messages), messages)
			}
			args := messages[0].Parts[0]["arguments"]
			all := "[" + strings.Repeat(piece+",", c.pieces-1) + piece + "]"
			text, isText := args.(string)
			if _, isList := args.([]any); isList != c.value || isText == c.value {
				t.Fatalf("the arguments are %.200v", args)
			}
			if !isText {
				b, err := json.Marshal(args)
				if err != nil {
					t.Fatal(err)
				}
				text = string(b)
			}
			if c.whole != (text == all) || !strings.HasPrefix(all, strings.TrimSuffix(text, "]")) || len(text) < min(len(all), maxText/2) {
				t.Errorf("%d bytes of the arguments show, of %d: %.200s", len(text), len(all), text)
			}
		})
	}
}

// TestAnswerParts: how the events of a stream make parts, where the fixtures do
// not show it.
func TestAnswerParts(t *testing.T) {
	const ollama = v1alpha1.AIDialectOllama
	for _, c := range []struct {
		name    string
		g       generation
		framing dialect.Framing
		events  []string
		want    string
	}{
		{
			"calls that come whole, without numbers and IDs",
			generation{dialect: ollama, path: "/api/chat", body: `{"model":"m","messages":[` + user("Hi") + `]}`},
			dialect.FramingLines,
			[]string{
				`{"message":{"role":"assistant","content":"","tool_calls":[{"function":{"name":"f","arguments":{"a":1}}}]},"done":false}` + "\n",
				`{"message":{"role":"assistant","content":"","tool_calls":[{"function":{"name":"f","arguments":{"a":2}}}]},"done":false}` + "\n",
			},
			`[{"role":"assistant","parts":[{"type":"tool_call","name":"f","arguments":{"a":1}},{"type":"tool_call","name":"f","arguments":{"a":2}}]}]`,
		},
		{
			"calls of one number and two IDs",
			generation{dialect: v1alpha1.AIDialectOpenAI, path: "/v1/chat/completions", body: `{"model":"m","stream":true,"messages":[` + user("Hi") + `]}`},
			dialect.FramingSSE,
			[]string{
				string(delta(`{"tool_calls":[{"index":0,"id":"a","function":{"name":"f","arguments":"{\"x\":"}}]}`)),
				string(delta(`{"tool_calls":[{"index":0,"id":"a","function":{"name":"f","arguments":"1}"}}]}`)),
				string(delta(`{"tool_calls":[{"index":0,"id":"b","function":{"name":"f","arguments":"{}"}}]}`)),
			},
			`[{"role":"assistant","parts":[{"type":"tool_call","id":"a","name":"f","arguments":{"x":1}},{"type":"tool_call","id":"b","name":"f","arguments":{}}]}]`,
		},
		{
			"two choices that take turns",
			generation{dialect: v1alpha1.AIDialectOpenAI, path: "/v1/chat/completions", body: `{"model":"m","stream":true,"messages":[` + user("Hi") + `]}`},
			dialect.FramingSSE,
			[]string{
				`data: {"choices":[{"index":1,"delta":{"content":"c"}}]}` + "\n\n",
				`data: {"choices":[{"index":0,"delta":{"content":"a"}},{"index":1,"delta":{"content":"d"}}]}` + "\n\n",
				`data: {"choices":[{"index":0,"delta":{"content":"b"}}]}` + "\n\n",
			},
			`[{"role":"assistant","parts":[{"type":"text","content":"ab"}]},{"role":"assistant","parts":[{"type":"text","content":"cd"}]}]`,
		},
		{
			"arguments that end early",
			generation{dialect: v1alpha1.AIDialectOpenAI, path: "/v1/chat/completions", body: `{"model":"m","stream":true,"messages":[` + user("Hi") + `]}`},
			dialect.FramingSSE,
			[]string{string(delta(`{"tool_calls":[{"index":0,"id":"a","function":{"name":"f","arguments":"{\"x\":"}}]}`))},
			`[{"role":"assistant","parts":[{"type":"tool_call","id":"a","name":"f","arguments":"{\"x\":"}]}]`,
		},
		{
			"an answer that is broken off by what is no event",
			generation{dialect: v1alpha1.AIDialectOpenAI, path: "/v1/chat/completions", body: `{"model":"m","stream":true,"messages":[` + user("Hi") + `]}`},
			dialect.FramingSSE,
			[]string{string(delta(`{"content":"a"}`)), "data: {\n\n", string(delta(`{"content":"b"}`))},
			`[{"role":"assistant","parts":[{"type":"text","content":"a"}]}]`,
		},
		{
			"the pieces of an array",
			generation{dialect: v1alpha1.AIDialectGemini, path: "/v1beta/models/m:streamGenerateContent", body: `{"contents":[{"role":"user","parts":[{"text":"Hi"}]}]}`},
			dialect.FramingArray,
			[]string{
				`[{"candidates":[{"content":{"role":"model","parts":[{"text":"a"}]}}]}`,
				"\r\n," + `{"candidates":[{"content":{"role":"model","parts":[{"text":"b"}]}}]}`,
				`,{"candidates":[{"content":{"parts":[{"text":"c"}]}}]},{"candidates":[{"content":{"parts":[{"text":"d"}]}}]}`,
				"]",
			},
			`[{"role":"assistant","parts":[{"type":"text","content":"abcd"}]}]`,
		},
		{
			"a call in pieces, some of them none",
			generation{dialect: v1alpha1.AIDialectGemini, path: "/v1beta/models/m:streamGenerateContent", query: "alt=sse", body: `{"contents":[{"role":"user","parts":[{"text":"Hi"}]}]}`},
			dialect.FramingSSE,
			[]string{
				calling(`{"id":"a","name":"f","willContinue":true}`),
				calling(`{"partialArgs":[],"willContinue":true}`),
				calling(`{"partialArgs":[{"jsonPath":"$.a","stringValue":"b","willContinue":true}],"willContinue":true}`),
				calling(`{"partialArgs":[],"willContinue":true}`),
				calling(`{"partialArgs":[{"stringValue":"\"c","jsonPath":"$.a"},{"jsonPath":"$.d","numberValue":1}],"willContinue":true}`),
				calling(`{}`),
				calling(`{"name":"g","willContinue":true}`),
				calling(`{}`),
				calling(`{"name":"h"}`),
			},
			`[{"role":"assistant","parts":[{"type":"tool_call","id":"a","name":"f","arguments":[{"jsonPath":"$.a","stringValue":"b","willContinue":true},{"stringValue":"\"c","jsonPath":"$.a"},{"jsonPath":"$.d","numberValue":1}]},{"type":"tool_call","name":"g"},{"type":"tool_call","name":"h"}]}]`,
		},
		{
			"a call with whole arguments that goes on, with nothing and with pieces",
			generation{dialect: v1alpha1.AIDialectGemini, path: "/v1beta/models/m:streamGenerateContent", query: "alt=sse", body: `{"contents":[{"role":"user","parts":[{"text":"Hi"}]}]}`},
			dialect.FramingSSE,
			[]string{
				calling(`{"name":"f","args":{"a":1},"willContinue":true}`),
				calling(`{}`),
				calling(`{"name":"g","args":{"a":2},"willContinue":true}`),
				calling(`{"partialArgs":[{"jsonPath":"$.a","stringValue":"b"}]}`),
			},
			`[{"role":"assistant","parts":[{"type":"tool_call","name":"f","arguments":{"a":1}},{"type":"tool_call","name":"g","arguments":{"a":2}},{"type":"tool_call","name":"functionCall","arguments":[{"jsonPath":"$.a","stringValue":"b"}]}]}]`,
		},
		{
			"events that say nothing",
			generation{dialect: v1alpha1.AIDialectOpenAI, path: "/v1/chat/completions", body: `{"model":"m","stream":true,"messages":[` + user("Hi") + `]}`},
			dialect.FramingSSE,
			[]string{": keep-alive\n\n", "", string(delta(`{"role":"assistant","content":""}`)), "data: [DONE]\n\n"},
			"",
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			var events [][]byte
			for _, e := range c.events {
				events = append(events, []byte(e))
			}
			if got := record(t, c.g.request(t), c.framing, events...).OutputMessages; string(got) != c.want {
				t.Errorf("the answer is\n%s\nwant\n%s", got, c.want)
			}
		})
	}
}

// TestGuardedContent: the span has the text that the guardrails left, and
// nothing of what they took out.
func TestGuardedContent(t *testing.T) {
	const secret = "4111 1111 1111 1111"
	t.Run("a prompt that is redacted", func(t *testing.T) {
		r := chat(`{"role":"system","content":"Mind card ` + secret + `."},{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"pay","arguments":"{\"card\":\"` + secret + `\"}"}}]},` + user("Pay with "+secret+", please")).request(t)
		var rs []dialect.Replacement
		for i, text := range r.Texts {
			if at := bytes.Index(r.TextBytes(nil, text), []byte(secret)); at >= 0 {
				rs = append(rs, dialect.Replacement{Text: i, From: at, To: at + len(secret), With: "[CARD]"})
			}
		}
		body, err := r.Redact(rs, 0)
		if err != nil || len(rs) != 3 {
			t.Fatalf("%d matches: %v", len(rs), err)
		}
		g := chat("")
		g.body = string(body)
		got := record(t, g.request(t), dialect.FramingNone).InputMessages
		if want := `[{"role":"system","parts":[{"type":"text","content":"Mind card [CARD]."}]},{"role":"assistant","parts":[{"type":"tool_call","id":"c","name":"pay","arguments":{"card":"[CARD]"}}]},{"role":"user","parts":[{"type":"text","content":"Pay with [CARD], please"}]}]`; string(got) != want {
			t.Errorf("the messages are\n%s\nwant\n%s", got, want)
		}
	})
	t.Run("answers that are redacted", func(t *testing.T) {
		seen := 0
		for _, file := range answers(t) {
			g, framing, body := asked(t, file)
			ext := filepath.Ext(file)
			redacted := dialectFile(t, "answers", strings.TrimSuffix(file, ext)+".redacted"+ext)
			if framing == dialect.FramingEvents {
				redacted = encodeEvents(t, redacted)
			}
			before := record(t, g.request(t), framing, frames(t, framing, body)...).OutputMessages
			after := record(t, g.request(t), framing, frames(t, framing, redacted)...).OutputMessages
			if bytes.Contains(before, []byte("amber")) {
				seen++
				if !bytes.Contains(after, []byte("[COLOR]")) {
					t.Errorf("%s: the replacement is not in %s", file, after)
				}
			}
			// The arguments of one call have the word in two events, and what
			// redacted the fixtures looked at one event at a time.
			after = bytes.ReplaceAll(after, []byte(`"city":"amber"`), nil)
			for _, word := range []string{"amber", "lamp"} {
				if bytes.Contains(after, []byte(word)) {
					t.Errorf("%s: %q is in %s", file, word, after)
				}
			}
		}
		if seen < 10 {
			t.Errorf("only %d answers have the word", seen)
		}
	})
	t.Run("a stream that a guardrail ended", func(t *testing.T) {
		g, framing, body := asked(t, "openai-chat.sse")
		all := frames(t, framing, body)
		got := read[message](t, record(t, g.request(t), framing, all[:3]...).OutputMessages)
		if text := got[0].Parts[0]["content"]; text != "The code is" && !strings.HasPrefix("The code is amber", fmt.Sprint(text)) || text == "" { //nolint:gocritic // the text is a part of the whole answer.
			t.Errorf("after 3 events the answer is %q", text)
		}
	})
	t.Run("an answer that a guardrail blocked", func(t *testing.T) {
		got := record(t, chat(user("Hi")).request(t), dialect.FramingNone)
		if got.OutputMessages != nil || got.InputMessages == nil {
			t.Errorf("the answer is %s after the prompt %s", got.OutputMessages, got.InputMessages)
		}
	})
}

// TestRecordsNothing: no text is read where no span would show it, and every
// method of the Recorder that is not there does nothing. No such call lacks a text.
func TestRecordsNothing(t *testing.T) {
	embeddings := generation{dialect: v1alpha1.AIDialectOpenAI, path: "/v1/embeddings", body: `{"model":"m","input":"secret"}`}
	models, err := dialect.Decode(v1alpha1.AIDialectOpenAI, dialect.Input{Method: "GET", Path: "/v1/models"}, dialect.Options{})
	if err != nil {
		t.Fatal(err)
	}
	sampled := newContentSpan()
	var missed lost
	quiet := missed.capturing()
	quiet.capture = false
	long := chat(user(strings.Repeat("a", maxText)))
	for _, c := range []struct {
		name  string
		m     *Model
		s     emit.Span
		r     *dialect.Request
		empty bool
	}{
		{"an AIModel that does not ask for it", quiet, sampled, long.request(t), true},
		{"a span that takes no text, as that of a request that is not sampled", missed.capturing(), newSpan(), long.request(t), true},
		{"embeddings", missed.capturing(), sampled, embeddings.request(t), true},
		{"the list of models", missed.capturing(), sampled, models, true},
		{"a prompt that all of them ask for", missed.capturing(), sampled, chat(user("Hi")).request(t), false},
	} {
		b := new(budget)
		rec := c.m.Record(c.s, b, 0, c.r)
		if (rec == nil) != c.empty || c.empty && b.calls > 0 {
			t.Errorf("%s: recorded %v with %d reservations", c.name, rec != nil, b.calls)
		}
		rec.Sent(dialect.FramingNone, []byte(`{"choices":[{"message":{"content":"a"}}]}`), true)
		if sampled.waits == c.empty {
			t.Errorf("%s: the span waits for a text: %v", c.name, sampled.waits)
		}
		if c.empty {
			if rec.Follow(sampled) {
				t.Errorf("%s: another span takes over what is not there", c.name)
			}
			rec.Attach()
		}
		rec.Drop()
		if b.held != 0 || sampled.sets != 0 || sampled.waits || sampled.empties > 0 == c.empty {
			t.Errorf("%s: %d bytes are reserved, and the span got %d texts and %d empty ones", c.name, b.held, sampled.sets, sampled.empties)
		}
	}
	if missed != (lost{}) {
		t.Errorf("%v calls count as ones whose span lacks text", missed)
	}
}

// TestLosses: a call whose span lacks text counts once, for a text over the limit of an
// attribute or, whatever else the span lacks, for a budget without room, which leaves it
// none. No other call counts, nor an attempt whose text nobody wants in the end.
func TestLosses(t *testing.T) {
	tooLong, noRoom := lost{emit.AICaptureSizeLimit: {1}}, lost{emit.AICaptureBufferBudget: {1}}
	long := strings.Repeat("a", maxText)
	answer := func(text string) []byte { return []byte(`{"choices":[{"message":{"content":` + quote(text) + `}}]}`) }
	calling := func(arguments string) generation {
		return generation{dialect: v1alpha1.AIDialectOllama, path: "/api/chat", body: `{"model":"m","messages":[{"role":"assistant","tool_calls":[{"function":{"name":"f","arguments":` + arguments + `}}]}]}`}
	}
	streamed := chat(user("Hi"))
	streamed.body = strings.TrimSuffix(streamed.body, "}") + `,"stream":true}`
	for _, c := range []struct {
		name    string
		g       generation
		framing dialect.Framing
		answer  [][]byte
		want    lost
	}{
		{"texts that fit", chat(user("Hi")), dialect.FramingNone, [][]byte{answer("a")}, lost{}},
		{"a prompt without a text", chat(""), dialect.FramingNone, nil, lost{}},
		{"an image, whose bytes no span shows", chat(`{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,` + long + `"}}]}`), dialect.FramingNone, nil, lost{}},
		{"a value that shows as its text", calling(strings.Repeat("[", maxLevels+1) + strings.Repeat("]", maxLevels+1)), dialect.FramingNone, nil, lost{}},
		{"a document that the client has not got whole", chat(user("Hi")), dialect.FramingNone, [][]byte{answer(long)[:maxText], nil}, lost{}},
		{"a long message", chat(user(long)), dialect.FramingNone, nil, tooLong},
		{"a long value", calling(`{"a":` + quote(long) + `}`), dialect.FramingNone, nil, tooLong},
		{"an older message that has no room", chat(user(long) + "," + user("Hi")), dialect.FramingNone, nil, tooLong},
		{"a long system prompt", generation{dialect: v1alpha1.AIDialectAnthropic, path: "/v1/messages", body: `{"model":"m","max_tokens":1,"system":` + quote(long) + `,"messages":[` + user("Hi") + `]}`}, dialect.FramingNone, nil, tooLong},
		{"a long answer", chat(user("Hi")), dialect.FramingNone, [][]byte{answer(long)}, tooLong},
		{"a long stream", streamed, dialect.FramingSSE, slices.Repeat([][]byte{delta(`{"content":` + quote(long[:maxText/8]) + `}`)}, 9), tooLong},
		{"a long message and a long answer", chat(user(long)), dialect.FramingNone, [][]byte{answer(long)}, tooLong},
	} {
		t.Run(c.name, func(t *testing.T) {
			var got lost
			s := newContentSpan()
			rec := got.capturing().Record(s, new(budget), 0, c.g.request(t))
			for i, piece := range c.answer {
				rec.Sent(c.framing, piece, len(piece) > 0 && i == len(c.answer)-1)
			}
			if got != (lost{}) {
				t.Errorf("%v calls count before the call is over", got)
			}
			rec.Attach()
			rec.Attach()
			if got != c.want {
				t.Errorf("%v calls lack a text, want %v; the span has the prompt %.80s and the answer %.80s", got, c.want, s.content.InputMessages, s.content.OutputMessages)
			}
		})
	}

	t.Run("another attempt takes over a long message", func(t *testing.T) {
		var got lost
		rec := got.capturing().Record(newContentSpan(), new(budget), 0, chat(user(long)).request(t))
		if !rec.Follow(newContentSpan()) {
			t.Error("the span of the next attempt does not take the text over")
		}
		if rec.Attach(); got != tooLong {
			t.Errorf("%v calls lack a text, want %v", got, tooLong)
		}
	})
	t.Run("nobody wants the text of the attempt", func(t *testing.T) {
		var got lost
		for _, b := range []*budget{{}, {full: 1}} {
			rec := got.capturing().Record(newContentSpan(), b, 0, chat(user(long)).request(t))
			rec.Drop()
			rec.Attach()
		}
		if got != (lost{}) {
			t.Errorf("%v calls lack a text", got)
		}
	})
	t.Run("no room for a long message", func(t *testing.T) {
		for full := 1; ; full++ {
			var got lost
			b := &budget{full: full}
			rec := got.capturing().Record(newContentSpan(), b, 0, chat(user(long)).request(t))
			if b.calls < full {
				rec.Drop()
				break
			}
			rec.Sent(dialect.FramingNone, answer("a"), true)
			rec.Attach()
			if rec.Attach(); got != noRoom {
				t.Fatalf("without room for reservation %d, %v calls lack a text, want %v", full, got, noRoom)
			}
		}
	})
	t.Run("no room for the answer to a long message", func(t *testing.T) {
		var got lost
		b, s := new(budget), newContentSpan()
		rec := got.capturing().Record(s, b, 0, chat(user(long)).request(t))
		b.full = b.calls + 1
		rec.Sent(dialect.FramingNone, answer("a"), true)
		if rec.Attach(); got != noRoom || s.sets != 0 || b.held != 0 {
			t.Errorf("%v calls lack a text, want %v; the span has got %d texts, and %d bytes are reserved", got, noRoom, s.sets, b.held)
		}
	})
	t.Run("room for the next attempt", func(t *testing.T) {
		var got lost
		b, first, second := &budget{full: 1}, newContentSpan(), newContentSpan()
		m, r := got.capturing(), chat(user("Hi")).request(t)
		rec := m.Record(first, b, 0, r)
		if rec.Follow(second) || second.waits {
			t.Fatal("the next attempt takes over a text that is not there")
		}
		rec.Drop()
		b.full = 0
		rec = m.Record(second, b, 0, r)
		if rec.Attach(); got != (lost{}) || second.sets != 1 || first.sets != 0 {
			t.Errorf("%v calls lack a text, and the spans have got %d and %d texts", got, first.sets, second.sets)
		}
	})
}

// TestCaptureContent: only an AIModel that sets captureContent to true asks for
// its text.
func TestCaptureContent(t *testing.T) {
	yes, no := true, false
	for _, c := range []struct {
		name string
		set  *bool
		want bool
	}{{"not set", nil, false}, {"false", &no, false}, {"true", &yes, true}} {
		m := NewModel(&v1alpha1.AIModelSpec{CaptureContent: c.set}, nil, losses{})
		if rec := m.Record(newContentSpan(), new(budget), 0, chat(user("Hi")).request(t)); (rec != nil) != c.want {
			t.Errorf("captureContent %s: recorded %v", c.name, rec != nil)
		}
	}
}

// TestAttach: a span gets the text once, with a reservation that nobody else gives
// back, and one span at a time waits for it.
func TestAttach(t *testing.T) {
	const answer = `{"choices":[{"message":{"content":"a"}}]}`
	start := func() (*budget, *contentSpan, *Recorder) {
		b, s := new(budget), newContentSpan()
		return b, s, capturing().Record(s, b, 0, chat(user("Hi")).request(t))
	}
	t.Run("once", func(t *testing.T) {
		b, s, rec := start()
		rec.Sent(dialect.FramingNone, []byte(answer), true)
		rec.Attach()
		held := b.held
		other := newContentSpan()
		rec.Attach()
		rec.Sent(dialect.FramingNone, []byte(`{"choices":[{"message":{"content":"b"}}]}`), true)
		if rec.Follow(other) {
			t.Error("another span takes over a text that a span has")
		}
		rec.Attach()
		rec.Drop()
		if s.sets != 1 || s.empties != 0 || other.waits || other.sets+other.empties != 0 || held == 0 || b.held != held {
			t.Errorf("the spans got %d and %d texts, and %d of %d bytes are reserved", s.sets, other.sets, b.held, held)
		}
		if !strings.Contains(string(s.content.OutputMessages), `"content":"a"`) {
			t.Errorf("the answer is %s", s.content.OutputMessages)
		}
		if s.content.Release(); b.held != 0 {
			t.Errorf("%d bytes are reserved after the release", b.held)
		}
	})
	t.Run("the span of the next attempt takes it over", func(t *testing.T) {
		b, s, rec := start()
		held, next := b.held, newContentSpan()
		if !rec.Follow(next) || s.waits || s.sets != 0 || s.empties != 1 || !next.waits || b.held != held {
			t.Errorf("the first span waits: %v, with %d texts, the second one waits: %v, and %d of %d bytes are reserved", s.waits, s.sets, next.waits, b.held, held)
		}
		rec.Sent(dialect.FramingNone, []byte(answer), true)
		if rec.Attach(); next.waits || next.sets != 1 || s.sets != 0 || !strings.Contains(string(next.content.OutputMessages), `"content":"a"`) {
			t.Errorf("the spans got %d and %d texts, the second one %s", s.sets, next.sets, next.content.OutputMessages)
		}
		if next.content.Release(); b.held != 0 {
			t.Errorf("%d bytes are reserved after the release", b.held)
		}
	})
	t.Run("the span of the next attempt takes no text", func(t *testing.T) {
		b, s, rec := start()
		if rec.Follow(newSpan()) {
			t.Error("a span that takes no text takes it over")
		}
		rec.Attach()
		if b.held != 0 || s.waits || s.sets != 0 {
			t.Errorf("%d bytes are reserved, and the span before waits: %v, with %d texts", b.held, s.waits, s.sets)
		}
	})
	t.Run("nobody gets the answer", func(t *testing.T) {
		b, s, rec := start()
		rec.Drop()
		rec.Attach()
		if b.held != 0 || s.waits || s.sets != 0 || s.empties != 1 {
			t.Errorf("%d bytes are reserved, and the span waits: %v, with %d texts and %d empty ones", b.held, s.waits, s.sets, s.empties)
		}
	})
	t.Run("a prompt without a message", func(t *testing.T) {
		b, s := new(budget), newContentSpan()
		rec := capturing().Record(s, b, 0, chat("").request(t))
		if rec.Attach(); b.held != 0 || s.sets != 0 || s.waits {
			t.Errorf("%d bytes are reserved, and the span got %d texts and waits: %v", b.held, s.sets, s.waits)
		}
	})
}

// TestDocumentInPieces: an answer that is one document shows as it does at once,
// whatever pieces it goes to the client in, and not at all where the client never
// got its end. What came of it is reserved until then.
func TestDocumentInPieces(t *testing.T) {
	const answer = `{"choices":[{"message":{"content":"an \u00e9t\u00e9 \"b\""},"finish_reason":"stop"}]}`
	r := chat(user("Hi")).request(t)
	want := record(t, r, dialect.FramingNone, []byte(answer))
	if want.OutputMessages == nil {
		t.Fatal("the answer does not show")
	}
	for n := range len(answer) + 1 {
		got := record(t, r, dialect.FramingNone, []byte(answer[:n]), []byte(answer[n:]))
		if !bytes.Equal(got.OutputMessages, want.OutputMessages) || !bytes.Equal(got.InputMessages, want.InputMessages) {
			t.Errorf("cut behind %d bytes the answer shows as %s, want %s", n, got.OutputMessages, want.OutputMessages)
		}
	}
	if got := record(t, r, dialect.FramingNone, append(slices.Collect(slices.Chunk([]byte(answer), 1)), nil)...); !bytes.Equal(got.OutputMessages, want.OutputMessages) {
		t.Errorf("byte by byte, and its end alone, the answer shows as %s, want %s", got.OutputMessages, want.OutputMessages)
	}

	b, s := new(budget), newContentSpan()
	rec := capturing().Record(s, b, 0, r)
	held := b.held
	rec.Sent(dialect.FramingNone, []byte(answer), false)
	if b.held < held+int64(len(answer)) {
		t.Errorf("%d bytes are reserved for an answer of %d that is not over", b.held-held, len(answer))
	}
	if rec.Attach(); s.content.OutputMessages != nil || !bytes.Equal(s.content.InputMessages, want.InputMessages) {
		t.Errorf("an answer without its end shows as %s behind the prompt %s", s.content.OutputMessages, s.content.InputMessages)
	}
	if s.content.Release(); b.held != 0 {
		t.Errorf("%d bytes are reserved after the release", b.held)
	}
}

// TestNoRoom: whichever reservation the budget refuses, the span gets no text at
// all, nothing stays reserved, and the call counts as one without room.
func TestNoRoom(t *testing.T) {
	g := prompts(t)["anthropic-messages"]
	_, framing, body := asked(t, "anthropic-messages.sse")
	events := frames(t, framing, body)
	// Long texts that have to be cut for each other.
	for range 40 {
		events = append(events, []byte(`data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"`+strings.Repeat("a", 2000)+`"}}`+"\n\n"),
			[]byte(`data: {"type":"content_block_start","index":9,"content_block":{"type":"web_search_tool_result","tool_use_id":"t","content":[{"title":"`+strings.Repeat("b", 9000)+`"}]}}`+"\n\n"))
	}
	document := []byte(`{"content":[{"type":"text","text":"` + strings.Repeat("a", 20_000) + `"}],"stop_reason":"end_turn"}`)
	for _, c := range []struct {
		name    string
		framing dialect.Framing
		pieces  [][]byte
		// least is how many reservations there are at the least.
		least int
	}{
		{"a stream", framing, events, 100},
		{"a document in pieces", dialect.FramingNone, slices.Collect(slices.Chunk(document, 500)), 15},
	} {
		t.Run(c.name, func(t *testing.T) {
			for full := 1; ; full++ {
				var missed lost
				b, s := &budget{full: full}, newContentSpan()
				rec := missed.capturing().Record(s, b, 0, g.request(t))
				for i, p := range c.pieces {
					rec.Sent(c.framing, p, i == len(c.pieces)-1)
				}
				rec.Attach()
				if b.calls < full {
					if s.sets != 1 || full < c.least || missed[emit.AICaptureBufferBudget].n != 0 {
						t.Errorf("with room for all %d reservations the span gets %d texts, and %v calls lack one", b.calls, s.sets, missed)
					}
					return
				}
				if s.sets != 0 || s.waits || b.held != 0 || missed != (lost{emit.AICaptureBufferBudget: {1}}) {
					t.Fatalf("without room for reservation %d the span gets %d texts, waits: %v, %d bytes stay reserved, and %v calls lack a text", full, s.sets, s.waits, b.held, missed)
				}
			}
		})
	}
}

// allocated returns the bytes that f allocates, whether they are in use at its
// end or not.
func allocated(f func()) int64 {
	return int64(allocs.Bytes(f)) //nolint:gosec // a test allocates less than MaxInt64 bytes
}

// sums is a budget that adds up every reservation.
type sums struct {
	budget
	all int64
}

func (s *sums) ReserveCapture(n int64, e emit.Stripe) error {
	s.all += n
	return s.budget.ReserveCapture(n, e)
}

// TestReservesWhatItTakes: every byte that a Recorder allocates was reserved
// before, but for a few KiB of each call, and what it has reserved at a time does
// not follow the length of the prompt.
func TestReservesWhatItTakes(t *testing.T) {
	const few = 12 << 10
	long := strings.Repeat("a \"b\" ", 1<<20)
	many := strings.Repeat(user("a")+",", 50_000) + user("b")
	calls := strings.Repeat(`{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"f","arguments":"{\"a\":\"b\"}"}}]},`, 20_000) + user("b")
	value := `{"role":"assistant","tool_calls":[{"function":{"name":"f","arguments":{"a":[` + strings.Repeat(`"b\"",`, 500_000) + `1]}}}]}`
	ollama := chat(value)
	ollama.dialect, ollama.path = v1alpha1.AIDialectOllama, "/api/chat"
	for _, c := range []struct {
		name string
		g    generation
	}{
		{"a short prompt", chat(user("Hi"))},
		{"a long text", chat(user(long))},
		{"many messages", chat(many)},
		{"many calls", chat(calls)},
		{"a long JSON value", ollama},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, b, s := c.g.request(t), new(sums), newContentSpan()
			var rec *Recorder
			if took := allocated(func() { rec = capturing().Record(s, b, 0, r) }); took > b.all+few {
				t.Errorf("a prompt of %d bytes takes %d, and %d were reserved", len(r.Body), took, b.all)
			}
			if b.most > 16*maxText {
				t.Errorf("a prompt of %d bytes has %d reserved at a time", len(r.Body), b.most)
			}
			held := b.held
			b.all = 0
			if took := allocated(rec.Attach); took > b.all+few || b.held > held {
				t.Errorf("the span takes %d bytes, and %d were reserved", took, b.all)
			}
			if b.held > 3*maxText+recorderBytes {
				t.Errorf("%d bytes are reserved for the span", b.held)
			}
		})
	}
	for _, file := range answers(t) {
		g, framing, body := asked(t, file)
		b, s := new(sums), newContentSpan()
		rec := capturing().Record(s, b, 0, g.request(t))
		for i, f := range frames(t, framing, body) {
			b.all = 0
			if took := allocated(func() { rec.Sent(framing, f, true) }); took > b.all+few {
				t.Errorf("%s: event %d of %d bytes takes %d, and %d were reserved", file, i, len(f), took, b.all)
			}
			if rec.ended {
				t.Errorf("%s: event %d ends the record", file, i)
			}
		}
		b.all = 0
		if took := allocated(rec.Attach); took > b.all+few {
			t.Errorf("%s: the span takes %d bytes, and %d were reserved", file, took, b.all)
		}
	}
}

// watched is a budget that compares what is reserved with the heap in use, before each
// reservation and behind each release.
type watched struct {
	budget
	heap *allocs.Heap
}

func (w *watched) ReserveCapture(n int64, s emit.Stripe) error {
	w.heap.Compare(w.held)
	return w.budget.ReserveCapture(n, s)
}

func (w *watched) ReleaseCapture(n int64, s emit.Stripe) {
	w.budget.ReleaseCapture(n, s)
	w.heap.Compare(w.held)
}

// TestGivesBackWhatIsGone: at no time is more in use of what a Recorder holds than what
// is reserved, but for a few KiB: nothing refers any more to what it gives back.
func TestGivesBackWhatIsGone(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	long := strings.Repeat("a", 400<<10)
	document := []byte(`{"choices":[{"message":{"content":"` + long + `"},"finish_reason":"stop"}]}`)
	event := []byte(`data: {"choices":[{"delta":{"content":"` + long + `"}}]}` + "\n\n")
	request := chat(user(long)).request(t)
	for _, c := range []struct {
		name    string
		framing dialect.Framing
		pieces  [][]byte
		// whole says that the end of the answer comes, and end is what becomes of the text.
		whole bool
		end   func(r *Recorder)
	}{
		{"a document in pieces", dialect.FramingNone, slices.Collect(slices.Chunk(document, 50_000)), true, (*Recorder).Attach},
		{"a document that nobody gets", dialect.FramingNone, slices.Collect(slices.Chunk(document[:300<<10], 50_000)), false, (*Recorder).Drop},
		{"a document without its end", dialect.FramingNone, slices.Collect(slices.Chunk(document[:300<<10], 50_000)), false, (*Recorder).Attach},
		{"a stream", dialect.FramingSSE, [][]byte{event, event, event}, true, (*Recorder).Attach},
		{"a stream that nobody gets", dialect.FramingSSE, [][]byte{event, event}, true, (*Recorder).Drop},
	} {
		t.Run(c.name, func(t *testing.T) {
			b, s := &watched{heap: allocs.Watch()}, newContentSpan()
			r := capturing().Record(s, b, 0, request)
			for i, p := range c.pieces {
				r.Sent(c.framing, p, c.whole && i == len(c.pieces)-1)
			}
			c.end(r)
			b.heap.Measure(b.held)
			if b.heap.Over > 32<<10 {
				t.Errorf("the heap was %d bytes above what was reserved, which was %d at most", b.heap.Over, b.most)
			}
			if s.content.Release != nil {
				s.content.Release()
			}
			if b.held != 0 {
				t.Errorf("%d bytes stay reserved", b.held)
			}
		})
	}
}

// TestAnswersOfAnyShape: no answer is left out for its shape alone, whatever it takes to
// read one of its length.
func TestAnswersOfAnyShape(t *testing.T) {
	stream := func(d v1alpha1.AIDialect, path, body string) generation {
		return generation{dialect: d, path: path, body: body}
	}
	openai := stream(v1alpha1.AIDialectOpenAI, "/v1/chat/completions", `{"model":"m","messages":[`+user("Hi")+`]}`)
	gemini := stream(v1alpha1.AIDialectGemini, "/v1beta/models/m:generateContent", `{"contents":[{"parts":[{"text":"Hi"}]}]}`)
	messages := stream(v1alpha1.AIDialectAnthropic, "/v1/messages", `{"model":"m","max_tokens":1,"messages":[`+user("Hi")+`]}`)
	converse := stream(v1alpha1.AIDialectBedrock, "/model/m/converse", `{"messages":[{"role":"user","content":[{"text":"Hi"}]}]}`)
	invoke := stream(v1alpha1.AIDialectBedrock, "/model/m/invoke-with-response-stream", `{"anthropic_version":"v","max_tokens":1,"messages":[`+user("Hi")+`]}`)
	for _, c := range []struct {
		name                 string
		g                    generation
		before, block, after string
	}{
		{"fields that the API does not have", openai, `{"added":0,`, `"a":"b c"`, `}`},
		{"such fields of the message", openai, `{"choices":[{"message":{"content":"a",`, `"a":"b c"`, `}}]}`},
		{"log probabilities", openai, `{"choices":[{"message":{"content":"a"},"logprobs":{"content":[`, `{"token":"a b","bytes":[1,2],"top_logprobs":[{"token":"c d"}]}`, `]}}]}`},
		{"short texts of Gemini", gemini, `{"candidates":[{"content":{"parts":[`, `{"text":"a"}`, `]}}]}`},
		{"citations of Gemini", gemini, `{"candidates":[{"citationMetadata":{"citationSources":[`, `{"uri":"a b"}`, `]}}]}`},
		{"pieces of arguments", gemini, `{"candidates":[{"content":{"parts":[{"functionCall":{"partialArgs":[`, `{"jsonPath":"$.a","stringValue":"b"}`, `]}}]}}]}`},
		{"pieces of arguments that have no place", gemini, `{"candidates":[{"content":{"parts":[{"functionCall":{"partialArgs":[`, `{"stringValue":""}`, `]}}]}}]}`},
		{"calls in pieces", gemini, `{"candidates":[{"content":{"parts":[`, `{"functionCall":{"partialArgs":[{"stringValue":""}],"willContinue":true}}`, `]}}]}`},
		{"short texts of Messages", messages, `{"content":[`, `{"type":"text","text":"a"}`, `]}`},
		{"numbers in arguments", messages, `{"content":[{"type":"tool_use","id":"a","name":"b","input":[`, `1`, `]}]}`},
		{"short texts of Converse", converse, `{"output":{"message":{"content":[`, `{"text":"a"}`, `]}}}`},
		{"short texts in a chunk of InvokeModel", invoke, `{"type":"content_block_start","index":0,"content_block":{"type":"web_search_tool_result","tool_use_id":"t","content":[`, `{"type":"text","text":"a"}`, `]}}`},
		{"fields that no API has in a chunk of InvokeModel", invoke, `{"type":"ping","added":0,`, `"a":"b c"`, `}`},
	} {
		for _, n := range []int{1, 2, 3, 5, 9, 17, 33, 65, 129, 257, 513, 1025, 5000} {
			b := new(budget)
			request := c.g.request(t)
			rec := capturing().Record(newContentSpan(), b, 0, request)
			body := []byte(c.before + strings.Join(slices.Repeat([]string{c.block}, n), ",") + c.after)
			framing := dialect.FramingNone
			if request.Stream {
				framing, body = dialect.FramingEvents, encodeEvents(t, slices.Concat([]byte("chunk - "), body))
			}
			rec.Sent(framing, body, true)
			if rec.ended {
				t.Errorf("%s: an answer with %d of them cannot be read", c.name, n)
			}
			rec.Drop()
			if b.held != 0 {
				t.Errorf("%s: %d bytes stay reserved for an answer with %d of them", c.name, b.held, n)
			}
		}
	}
}

// TestTextsInOrder: the texts in the value of a part are in the order of their
// places, which is how a span finds those that it shows.
func TestTextsInOrder(t *testing.T) {
	check := func(name string, c *dialect.Content) {
		for i := range c.Parts {
			texts := textsOf(c, i)
			for n := 1; n < len(texts); n++ {
				if texts[n].Start < texts[n-1].End {
					t.Errorf("%s: text %d of part %d starts at %d, before the end of the one before it", name, n, i, texts[n].Start)
				}
			}
		}
	}
	for name, g := range prompts(t) {
		check(name, &g.request(t).Content)
	}
	for _, file := range answers(t) {
		g, framing, body := asked(t, file)
		reader := dialect.NewReader(g.request(t).Format(), framing, dialect.AnswerOptions{})
		for _, f := range frames(t, framing, body) {
			e, err := reader.Read(f)
			if err != nil {
				t.Fatal(err)
			}
			check(file, &e.Content)
		}
	}
}

// TestSizes: a piece takes no more than what is reserved for it, and a Recorder
// too.
func TestSizes(t *testing.T) {
	if n := reflect.TypeFor[piece]().Size(); n > pieceBytes {
		t.Errorf("a piece takes %d bytes, and %d are reserved", n, pieceBytes)
	}
	if n := reflect.TypeFor[Recorder]().Size(); n > recorderBytes {
		t.Errorf("a Recorder takes %d bytes, and %d are reserved", n, recorderBytes)
	}
}
