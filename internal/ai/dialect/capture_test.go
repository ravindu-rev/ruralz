// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// eachPart calls f with every part of the requests and of the answers under
// testdata.
func eachPart(t *testing.T, f func(where string, p *Part)) {
	t.Helper()
	for _, x := range fixtures() {
		r, err := x.decode(x.body(t))
		if err != nil {
			t.Fatalf("%s: %v", x.name, err)
		}
		for i := range r.Parts {
			f(x.name, &r.Parts[i])
		}
	}
	for _, x := range answerFixtures() {
		r := NewReader(x.format(), x.framing(), AnswerOptions{})
		for i, frame := range frames(t, x.framing(), x.body(t)) {
			e, err := r.Read(frame)
			if err != nil {
				t.Fatalf("%s, frame %d: %v", x.file, i, err)
			}
			for j := range e.Parts {
				f(fmt.Sprintf("%s, frame %d", x.file, i), &e.Parts[j])
			}
		}
	}
}

// TestModality: media of every API tell whether they are an image, a sound, a
// video or a document, and nothing else does.
func TestModality(t *testing.T) {
	seen := map[string]bool{}
	eachPart(t, func(where string, p *Part) {
		got := p.Modality()
		if (got != "") != (p.Kind == KindMedia) {
			t.Errorf("%s: a %s of type %s has the modality %q", where, p.Kind, p.Type, got)
		}
		seen[got] = true
	})
	for _, want := range []string{"image", "audio", "video", "document"} {
		if !seen[want] {
			t.Errorf("no fixture has the modality %s", want)
		}
	}
	for _, c := range []struct{ name, blob, want string }{
		{"an image", `{"mimeType":"image/png","data":"aGk="}`, "image"},
		{"a sound, the data first", `{"data":"aGk=","mimeType":"audio/wav"}`, "audio"},
		{"a video under the other name of the field", `{"mime_type":"video/mp4","data":"aGk="}`, "video"},
		{"a document", `{"mimeType":"application/pdf","data":"aGk="}`, "document"},
		{"a text file", `{"mimeType":"text/plain","data":"aGk="}`, "document"},
		{"in upper case", `{"mimeType":"IMAGE/PNG","data":"aGk="}`, "image"},
		{"no media type", `{"data":"aGk="}`, ""},
		{"an empty media type", `{"mimeType":"","data":"aGk="}`, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			body := `{"contents":[{"role":"user","parts":[{"inlineData":` + c.blob + `},{"text":"hi"}]}]}`
			r, err := Decode(v1alpha1.AIDialectGemini, Input{Method: "POST", Path: "/v1beta/models/m:generateContent", Body: []byte(body)}, Options{})
			if err != nil {
				t.Fatal(err)
			}
			if r.Parts[0].Kind != KindMedia || r.Parts[0].Modality() != c.want || r.Parts[1].Modality() != "" {
				t.Errorf("%s has the modality %q, want %q; the text beside it %q", r.Parts[0].Kind, r.Parts[0].Modality(), c.want, r.Parts[1].Modality())
			}
		})
	}
}

// TestServerTool: a call of a tool that the client runs is told from one of a
// tool that the provider runs, and so are the results: a client sends those of its
// own tools, and an answer has those of the provider's.
func TestServerTool(t *testing.T) {
	for _, c := range []struct {
		kind Kind
		role Role
		typ  string
		want bool
	}{
		{KindToolCall, RoleAssistant, "function", false},
		{KindToolCall, RoleAssistant, "function_call_arguments", false},
		{KindToolCall, RoleAssistant, "computer_call", false},
		{KindToolCall, RoleAssistant, "toolUse", false},
		{KindToolCall, RoleAssistant, "input_json_delta", false},
		{KindToolCall, RoleAssistant, "server_tool_use", true},
		{KindToolCall, RoleAssistant, "mcp_call_arguments", true},
		{KindToolCall, RoleAssistant, "mcp_approval_request", true},
		{KindToolCall, RoleAssistant, "web_search_call", true},
		{KindToolCall, RoleAssistant, "a_call_of_next_year", true},
		{KindToolResult, RoleTool, "text", false},
		{KindToolResult, RoleUser, "tool_result", false},
		{KindToolResult, RoleAssistant, "web_search_tool_result", true},
		{KindText, RoleAssistant, "text", false},
		{KindReference, RoleAssistant, "server_tool_use", false},
	} {
		if got := (&Part{Kind: c.kind, Role: c.role, Type: c.typ}).ServerTool(); got != c.want {
			t.Errorf("the %s of type %s in a message of role %q is one of the provider: %t, want %t", c.kind, c.typ, c.role, got, c.want)
		}
	}
	// The end of an answer that waits for its client says that there is a call of
	// a tool of the client's.
	for _, x := range answerFixtures() {
		r := NewReader(x.format(), x.framing(), AnswerOptions{})
		client := false
		for _, frame := range frames(t, x.framing(), x.body(t)) {
			e, err := r.Read(frame)
			if err != nil {
				t.Fatalf("%s: %v", x.file, err)
			}
			for i := range e.Parts {
				p := &e.Parts[i]
				client = client || p.Kind == KindToolCall && !p.ServerTool() && p.Type != messagesCallPiece
			}
		}
		if r.Stop == StopTool && !client {
			t.Errorf("%s: the answer waits for a tool, and every call in it is one of the provider", x.file)
		}
	}
}

// TestHead: the start of a text ends between two characters, however the body
// writes them.
func TestHead(t *testing.T) {
	for _, c := range []struct {
		name, raw string
		n         int
		want      string
	}{
		{"short enough", `abc`, 3, `abc`},
		{"longer", `abcd`, 3, `abc`},
		{"empty", ``, 0, ``},
		{"nothing wanted", `abc`, 0, ``},
		{"less than nothing wanted", `abc`, -1, ``},
		{"inside of a character", "a\u00e9b", 2, `a`},
		{"behind a character", "a\u00e9b", 3, "a\u00e9"},
		{"inside of an escape", `a\nb`, 2, `a`},
		{"inside of a \\u escape", `a\u00e9b`, 6, `a`},
		{"behind a \\u escape", `a\u00e9b`, 7, `a\u00e9`},
		{"between two surrogates", `a\ud83d\ude00b`, 7, `a`},
		{"behind both", `a\ud83d\ude00b`, 13, `a\ud83d\ude00`},
	} {
		if got := string(Head([]byte(c.raw), c.n)); got != c.want {
			t.Errorf("%s: Head(%q, %d) = %q, want %q", c.name, c.raw, c.n, got, c.want)
		}
	}
}

// TestReaderLimit: the bound of a read can change from one frame to the next.
func TestReaderLimit(t *testing.T) {
	r := NewReader(streamOf(v1alpha1.AIDialectOpenAI, APIChat), FramingSSE, AnswerOptions{})
	frame := frameOf(t, FramingSSE, `{"choices":[{"delta":{"content":"a"}}],"added":[`+strings.Repeat("1,", 5000)+`1]}`)
	r.Limit(1 << 10)
	if _, err := r.Read(frame); !errors.Is(err, jsonval.ErrTooLarge) {
		t.Errorf("a read over the limit = %v, want %v", err, jsonval.ErrTooLarge)
	}
	r.Limit(1 << 20)
	if _, err := r.Read(frame); err != nil {
		t.Errorf("a read within the limit = %v", err)
	}
}
