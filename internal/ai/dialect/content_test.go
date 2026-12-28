// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// find returns replacements of every match of word in the texts of c.
func find(c *Content, word, with string) []Replacement {
	var rs []Replacement
	for i, t := range c.Texts {
		s := string(c.TextBytes(nil, t))
		for at := 0; ; {
			n := strings.Index(s[at:], word)
			if n < 0 {
				break
			}
			at += n
			rs = append(rs, Replacement{Text: i, From: at, To: at + len(word), With: with})
			at += len(word)
		}
	}
	return rs
}

// TestRedact: a redaction changes the match and nothing else, and leaves
// the JSON around it, and the JSON inside of a string, valid.
func TestRedact(t *testing.T) {
	const (
		openai    = v1alpha1.AIDialectOpenAI
		anthropic = v1alpha1.AIDialectAnthropic
	)
	user := func(text string) string { return `{"model":"m","messages":[{"role":"user","content":"` + text + `"}]}` }
	call := func(args string) string {
		return `{"model":"m","messages":[{"role":"assistant","tool_calls":[{"type":"function","function":{"name":"f","arguments":"` + args + `"}}]}]}`
	}
	input := func(value string) string {
		return `{"model":"m","messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t","name":"f","input":` + value + `}]}]}`
	}
	for _, c := range []struct {
		name       string
		dialect    v1alpha1.AIDialect
		path       string
		body       string
		word, with string
		want       string
	}{
		{"a word", openai, chatPath, user(`tell 4711 to nobody`), "4711", "[ID]", user(`tell [ID] to nobody`)},
		{"twice in one text", openai, chatPath, user(`4711 and 4711`), "4711", "#", user(`# and #`)},
		{"all of a text", openai, chatPath, user(`4711`), "4711", "", user(``)},
		{"beside escapes", openai, chatPath, user(`\u00e9\n4711\"\/`), "4711", "#", user(`\u00e9\n#\"\/`)},
		{"across escapes", openai, chatPath, user(`a\u0034\u0037\u0031\u0031b`), "4711", "#", user(`a#b`)},
		{"beside a surrogate pair", openai, chatPath, user(`\ud83d\ude004711\ud83d\ude00`), "4711", "#", user(`\ud83d\ude00#\ud83d\ude00`)},
		{"with text that needs escapes", openai, chatPath, user(`4711`), "4711", "\"\\\n\x01é", user(`\"\\\n\u0001é`)},

		{"in arguments", openai, chatPath, call(`{\"id\": \"4711\", \"n\": 1}`), "4711", "#", call(`{\"id\": \"#\", \"n\": 1}`)},
		{"with a quote in arguments", openai, chatPath, call(`{\"id\": \"4711\"}`), "4711", `"`, call(`{\"id\": \"\\\"\"}`)},
		{"a number in arguments", openai, chatPath, call(`{\"id\": 4711}`), "4711", "#", call(`{\"id\": \"#\"}`)},
		{"a name in arguments", openai, chatPath, call(`{\"4711\": 1}`), "4711", "#", call(`{\"#\": 1}`)},
		{"across the syntax of arguments", openai, chatPath, call(`{\"a\":\"47\",\"b\":\"11\"}`), `47","b":"11`, "#", call(`{\"a\":\"#\"}`)},
		{"against the syntax of arguments", openai, chatPath, call(`{\"a\":\"47\",\"b\":11}`), `7","b":1`, "#", call(`{\"a\":\"4#\",\"#\":\"#\"}`)},
		{"in arguments that are no JSON", openai, chatPath, call(`id 4711`), "4711", `"`, call(`id \"`)},

		{"in an object", anthropic, messagesPath, input(`{"id": "x4711", "4711": null}`), "4711", "#", input(`{"id": "x#", "#": null}`)},
		{"a number", anthropic, messagesPath, input(`{"id": 14711}`), "4711", "#", input(`{"id": "#"}`)},
		{"twice in a number", anthropic, messagesPath, input(`{"id": 47114711}`), "4711", "#", input(`{"id": "#"}`)},
	} {
		t.Run(c.name, func(t *testing.T) {
			body := []byte(c.body)
			r, err := Decode(c.dialect, Input{Method: "POST", Path: c.path, Body: body}, Options{})
			if err != nil {
				t.Fatal(err)
			}
			rs := find(&r.Content, c.word, c.with)
			if len(rs) == 0 {
				t.Fatalf("no text has %q", c.word)
			}
			out, err := r.Redact(rs, 0)
			if err != nil {
				t.Fatal(err)
			}
			if string(out) != c.want {
				t.Errorf("got  %s\nwant %s", out, c.want)
			}
			if string(body) != c.body {
				t.Errorf("the client's body has changed to %s", body)
			}
		})
	}
}

// TestRedactTakesWholeCharacters: a match that starts or ends inside a
// character or an escape sequence takes all of it.
func TestRedactTakesWholeCharacters(t *testing.T) {
	body := `{"model":"m","messages":[{"role":"user","content":"a\u00e9b\ud83d\ude00c€d"}]}`
	r, err := Decode(v1alpha1.AIDialectOpenAI, Input{Method: "POST", Path: chatPath, Body: []byte(body)}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	// a at 0, é at 1 to 3, b at 3, the emoji at 4 to 8, c at 8, € at 9 to 12.
	for _, c := range []struct {
		from, to int
		want     string
	}{
		{0, 0, `#a\u00e9b\ud83d\ude00c€d`},
		{2, 3, `a#b\ud83d\ude00c€d`},
		{1, 2, `a#b\ud83d\ude00c€d`},
		{3, 5, `a\u00e9#c€d`},
		{6, 7, `a\u00e9b#c€d`},
		{8, 10, `a\u00e9b\ud83d\ude00#d`},
		{11, 13, `a\u00e9b\ud83d\ude00c#`},
	} {
		out, err := r.Redact([]Replacement{{Text: 0, From: c.from, To: c.to, With: "#"}}, 0)
		if err != nil {
			t.Fatal(err)
		}
		if want := strings.Replace(body, `a\u00e9b\ud83d\ude00c€d`, c.want, 1); string(out) != want {
			t.Errorf("%d to %d:\ngot  %s\nwant %s", c.from, c.to, out, want)
		}
	}
	// The second of two matches in one character finds nothing left of it.
	out, err := r.Redact([]Replacement{{Text: 0, From: 5, To: 6, With: "x"}, {Text: 0, From: 6, To: 9, With: "y"}}, 0)
	if want := strings.Replace(body, `\ud83d\ude00c`, "xy", 1); err != nil || string(out) != want {
		t.Errorf("two matches in one character: got %s, %v, want %s", out, err, want)
	}
	// Whether a match breaks the syntax of arguments is a question about whole
	// characters too.
	body = `{"model":"m","messages":[{"role":"assistant","tool_calls":[{"type":"function","function":{"name":"f","arguments":"{\"é\":2,\"c\":1}"}}]}]}`
	if r, err = Decode(v1alpha1.AIDialectOpenAI, Input{Method: "POST", Path: chatPath, Body: []byte(body)}, Options{}); err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(r.Texts, func(t Text) bool { return t.Form == FormJSON })
	from := strings.Index(`{"é":2,"c":1}`, `é`)
	out, err = r.Redact([]Replacement{{Text: i, From: from + 1, To: strings.Index(`{"é":2,"c":1}`, `c"`), With: "#"}}, 0)
	if want := strings.Replace(body, `é\":2,\"c`, "#c", 1); err != nil || string(out) != want {
		t.Errorf("a match from inside a character in arguments: got %s, %v, want %s", out, err, want)
	}
}

// TestRedactRefuses: a redaction that cannot be made as it was asked for
// fails, and none is made in part.
func TestRedactRefuses(t *testing.T) {
	body := `{"model":"m","messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t","name":"f","input":{"ab":1,"cd":2}}]}]}`
	r, err := Decode(v1alpha1.AIDialectAnthropic, Input{Method: "POST", Path: messagesPath, Body: []byte(body)}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	// Both names become one, which no two parsers read alike.
	_, err = r.Redact(append(find(&r.Content, "ab", "x"), find(&r.Content, "cd", "x")...), 0)
	checkRefusal(t, err, "")

	for name, rs := range map[string][]Replacement{
		"a text that is not there":   {{Text: len(r.Texts), To: 1}},
		"a text before the first":    {{Text: -1, To: 1}},
		"past the end of a text":     {{Text: 0, From: 0, To: 100}},
		"an end before its start":    {{Text: 0, From: 1, To: 0}},
		"two that share a character": {{Text: 2, From: 0, To: 2}, {Text: 2, From: 1, To: 2}},
	} {
		if out, err := r.Redact(rs, 0); !errors.Is(err, errReplacement) || out != nil {
			t.Errorf("%s: got %s, %v, want %v", name, out, err, errReplacement)
		}
	}
	if out, err := r.Redact([]Replacement{{Text: 0, To: 1, With: "\xff"}}, 0); err == nil || out != nil {
		t.Errorf("text that is no UTF-8: got %s, %v, want an error", out, err)
	}
}

// TestRedactionEmptiesLogProbabilities: the tokens of log probabilities
// repeat the text beside them, so a redaction of a text takes them out.
func TestRedactionEmptiesLogProbabilities(t *testing.T) {
	body := `{"model":"m","input":[{"role":"assistant","content":[{"type":"output_text","text":"tell 4711","logprobs":[{"token":"47","logprob":-1},{"token":"11","logprob":-1}]},{"type":"output_text","text":"x","logprobs":[]}]}]}`
	r, err := Decode(v1alpha1.AIDialectOpenAI, Input{Method: "POST", Path: responsesPath, Body: []byte(body)}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	out, err := r.Redact(find(&r.Content, "4711", "#"), 0)
	want := `{"model":"m","input":[{"role":"assistant","content":[{"type":"output_text","text":"tell #","logprobs":[]},{"type":"output_text","text":"x","logprobs":[]}]}]}`
	if err != nil || string(out) != want {
		t.Errorf("got %s, %v, want %s", out, err, want)
	}
}

// TestPieces: what an estimator counts is every text once, tool
// definitions and structured values as they are written, and neither media
// nor references nor what repeats.
func TestPieces(t *testing.T) {
	for _, c := range []struct {
		name    string
		dialect v1alpha1.AIDialect
		path    string
		body    string
		want    []string
	}{
		{
			"text, a tool call and its result", v1alpha1.AIDialectAnthropic, messagesPath,
			`{"model":"m","system":"be\nbrief","messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"f","input":{"a": 1}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"},{"type":"image","source":{"type":"base64","data":"aaaa"}},{"type":"document","source":{"type":"file","file_id":"f"}}]}],"metadata":{"user_id":"u v"},"tools":[{"name":"f","input_schema":{"type": "object"}}]}`,
			[]string{"be\nbrief", "f", `{"a": 1}`, "ok", `{"name":"f","input_schema":{"type": "object"}}`, "metadata", "user_id", "u v"},
		},
		{
			"a value that holds a part of its own", v1alpha1.AIDialectOpenAI, responsesPath,
			`{"model":"m","prompt":{"id":"p","variables":{"pic":{"type":"input_image","image_url":"data:,aaaa","new":"a b"}}}}`,
			[]string{"pic", "new", "a b"},
		},
		{
			"log probabilities", v1alpha1.AIDialectOpenAI, responsesPath,
			`{"model":"m","input":[{"role":"assistant","content":[{"type":"output_text","text":"one two","logprobs":[{"token":"one two"}]}]}]}`,
			[]string{"one two"},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, err := Decode(c.dialect, Input{Method: "POST", Path: c.path, Body: []byte(c.body)}, Options{})
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			text := ""
			for piece, end := range r.Pieces() {
				if text += string(piece); end {
					got, text = append(got, text), ""
				}
			}
			if text != "" {
				t.Errorf("the last text %q has no end", text)
			}
			if strings.Join(got, "|") != strings.Join(c.want, "|") {
				t.Errorf("got %q, want %q", got, c.want)
			}
		})
	}
}

// TestPiecesOfALongText: a text with escapes comes in pieces of at most
// 4 KiB that split no character.
func TestPiecesOfALongText(t *testing.T) {
	want := strings.Repeat("a\"é😀€", 3000)
	escaped := strings.Repeat(`a\"\u00e9\ud83d\ude00€`, 3000)
	body := `{"model":"m","messages":[{"role":"user","content":"` + escaped + `"}]}`
	r, err := Decode(v1alpha1.AIDialectOpenAI, Input{Method: "POST", Path: chatPath, Body: []byte(body)}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	var got strings.Builder
	ends := 0
	for piece, end := range r.Pieces() {
		if len(piece) > pieceBytes {
			t.Errorf("a piece has %d bytes", len(piece))
		}
		if s := string(piece); strings.ToValidUTF8(s, "") != s {
			t.Errorf("a piece splits a character: %q", s)
		}
		got.Write(piece)
		if end {
			ends++
		}
	}
	if got.String() != want || ends != 1 {
		t.Errorf("the pieces make %d bytes with %d ends, want %d with one", got.Len(), ends, len(want))
	}
	// A caller may stop at any piece.
	for range r.Pieces() {
		break
	}
}
