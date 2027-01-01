// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package genai

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/ai/dialect/eventstream"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

var update = flag.Bool("update", false, "rewrite the golden files under testdata")

// contentSpan is an emit.ContentSpan that keeps its text.
type contentSpan struct {
	fakeSpan
	content emit.Content
	// waits says that the span waits for its text, sets is how often it got one,
	// and empties how often it was told that there is none.
	waits         bool
	sets, empties int
}

// newContentSpan returns the span of a sampled request on a Node that exports
// spans.
func newContentSpan() *contentSpan { return &contentSpan{fakeSpan: *newSpan()} }

func (s *contentSpan) Await() { s.waits = true }

func (s *contentSpan) SetContent(c emit.Content) {
	s.content, s.waits = c, false
	if c.Empty() {
		s.empties++
	} else {
		s.sets++
	}
}

// budget is a Budget that counts what is reserved.
type budget struct {
	held, most int64
	// calls is the number of reservations, and full the first one that has no
	// room, or 0.
	calls, full int
}

func (b *budget) ReserveCapture(n int64, _ emit.Stripe) error {
	if b.calls++; b.full > 0 && b.calls >= b.full {
		return errors.New("no room")
	}
	b.held += n
	b.most = max(b.most, b.held)
	return nil
}

func (b *budget) ReleaseCapture(n int64, _ emit.Stripe) { b.held -= n }

// capturing is an AIModel that sets captureContent.
func capturing() *Model { return &Model{capture: true} }

// lost are the calls whose span lacks text, by the emit.AICapture* reason.
type lost [emit.NumAICaptureLossReasons]counter

// counter is an emit.Counter that a test compares.
type counter struct{ n uint64 }

func (c *counter) Add(_ emit.Stripe, n uint64) { c.n += n }

// capturing is an AIModel that sets captureContent, whose calls l counts.
func (l *lost) capturing() *Model {
	m := capturing()
	for i := range l {
		m.losses[i] = &l[i]
	}
	return m
}

// generation is one kind of request for an answer.
type generation struct {
	dialect v1alpha1.AIDialect
	facade  bool
	path    string
	query   string
	body    string
}

// request decodes the generation.
func (g generation) request(tb testing.TB) *dialect.Request {
	tb.Helper()
	in := dialect.Input{Method: http.MethodPost, Path: g.path, Query: g.query, Body: []byte(g.body)}
	decode := func(in dialect.Input, o dialect.Options) (*dialect.Request, error) {
		return dialect.Decode(g.dialect, in, o)
	}
	if g.facade {
		decode = dialect.DecodeFacade
	}
	r, err := decode(in, dialect.Options{})
	if err != nil {
		tb.Fatal(err)
	}
	return r
}

// chat returns a request to Chat Completions with these messages.
func chat(messages string) generation {
	return generation{dialect: v1alpha1.AIDialectOpenAI, path: "/v1/chat/completions", body: `{"model":"m","messages":[` + messages + `]}`}
}

// prompts are the requests under testdata of the dialects that ask for an
// answer: each has every field and every part that its provider documents.
func prompts(tb testing.TB) map[string]generation {
	tb.Helper()
	out := map[string]generation{
		"openai-chat":        {dialect: v1alpha1.AIDialectOpenAI, path: "/v1/chat/completions"},
		"openai-responses":   {dialect: v1alpha1.AIDialectOpenAI, path: "/v1/responses"},
		"anthropic-messages": {dialect: v1alpha1.AIDialectAnthropic, path: "/v1/messages"},
		"gemini-generate":    {dialect: v1alpha1.AIDialectGemini, path: "/v1beta/models/assistant:generateContent"},
		"bedrock-converse":   {dialect: v1alpha1.AIDialectBedrock, path: "/model/assistant/converse"},
		"bedrock-invoke":     {dialect: v1alpha1.AIDialectBedrock, path: "/model/assistant/invoke"},
		"mistral-chat":       {dialect: v1alpha1.AIDialectMistral, path: "/v1/chat/completions"},
		"ollama-chat":        {dialect: v1alpha1.AIDialectOllama, path: "/api/chat"},
		"facade-chat":        {dialect: v1alpha1.AIDialectOpenAI, facade: true, path: "/v1/chat/completions"},
		"facade-responses":   {dialect: v1alpha1.AIDialectOpenAI, facade: true, path: "/v1/responses"},
	}
	for name, g := range out {
		g.body = string(dialectFile(tb, "requests", name+".json"))
		out[name] = g
	}
	return out
}

// answers are the files under testdata of the dialects that hold an answer.
func answers(tb testing.TB) []string {
	tb.Helper()
	files, err := os.ReadDir(filepath.Join(dialectData, "answers"))
	if err != nil {
		tb.Fatal(err)
	}
	var out []string
	for _, f := range files {
		if name := f.Name(); !strings.HasSuffix(name, ".out.txt") && !strings.Contains(name, ".redacted.") && !strings.Contains(name, "embed") {
			out = append(out, name)
		}
	}
	if len(out) < 30 {
		tb.Fatalf("%d answers", len(out))
	}
	return out
}

// asked returns a request that the answer in file is one to, how the answer
// splits into frames, and its bytes.
func asked(tb testing.TB, file string) (generation, dialect.Framing, []byte) {
	tb.Helper()
	const (
		messages = `"messages":[{"role":"user","content":"Hi"}]`
		contents = `{"contents":[{"role":"user","parts":[{"text":"Hi"}]}]}`
		converse = `{"messages":[{"role":"user","content":[{"text":"Hi"}]}]}`
		invoke   = `{"anthropic_version":"bedrock-2023-05-31","max_tokens":9,` + messages + `}`
	)
	data := dialectFile(tb, "answers", file)
	framing := map[string]dialect.Framing{
		".json": dialect.FramingNone, ".sse": dialect.FramingSSE, ".ndjson": dialect.FramingLines,
		".array": dialect.FramingArray, ".events": dialect.FramingEvents,
	}[filepath.Ext(file)]
	if framing == dialect.FramingEvents {
		data = encodeEvents(tb, data)
	}
	streams := framing != dialect.FramingNone
	stream := `,"stream":false}`
	if streams {
		stream = `,"stream":true}`
	}
	var g generation
	switch {
	case strings.HasPrefix(file, "openai-responses"):
		g = generation{dialect: v1alpha1.AIDialectOpenAI, path: "/v1/responses", body: `{"model":"m","input":"Hi"` + stream}
	case strings.HasPrefix(file, "openai-"):
		g = generation{dialect: v1alpha1.AIDialectOpenAI, path: "/v1/chat/completions", body: `{"model":"m",` + messages + stream}
	case strings.HasPrefix(file, "ollama-facade-"):
		g = generation{dialect: v1alpha1.AIDialectOpenAI, facade: true, path: "/v1/chat/completions", body: `{"model":"m",` + messages + stream}
	case strings.HasPrefix(file, "ollama-"):
		g = generation{dialect: v1alpha1.AIDialectOllama, path: "/api/chat", body: `{"model":"m",` + messages + stream}
	case strings.HasPrefix(file, "mistral-"):
		g = generation{dialect: v1alpha1.AIDialectMistral, path: "/v1/chat/completions", body: `{"model":"m",` + messages + stream}
	case strings.HasPrefix(file, "anthropic-"):
		g = generation{dialect: v1alpha1.AIDialectAnthropic, path: "/v1/messages", body: `{"model":"m","max_tokens":9,` + messages + stream}
	case strings.HasPrefix(file, "gemini-"):
		g = generation{dialect: v1alpha1.AIDialectGemini, path: "/v1beta/models/m:generateContent", body: contents}
		if streams {
			g.path = "/v1beta/models/m:streamGenerateContent"
		}
		if framing == dialect.FramingSSE {
			g.query = "alt=sse"
		}
	case strings.HasPrefix(file, "bedrock-invoke"):
		g = generation{dialect: v1alpha1.AIDialectBedrock, path: "/model/m/invoke", body: invoke}
		if streams {
			g.path += "-with-response-stream"
		}
	case strings.HasPrefix(file, "bedrock-"):
		g = generation{dialect: v1alpha1.AIDialectBedrock, path: "/model/m/converse", body: converse}
		if streams {
			g.path += "-stream"
		}
	default:
		tb.Fatalf("no request for %s", file)
	}
	return g, framing, data
}

// dialectData is where the dialects have their requests and answers.
var dialectData = filepath.Join("..", "..", "ai", "dialect", "testdata")

// dialectFile returns a file of dialectData.
func dialectFile(tb testing.TB, path ...string) []byte {
	tb.Helper()
	b, err := os.ReadFile(filepath.Join(append([]string{dialectData}, path...)...))
	if err != nil {
		tb.Fatal(err)
	}
	return b
}

// encodeEvents turns the lines of a fixture into an AWS event stream: each has the
// type, the name and the payload of a message, or the word chunk, the padding, - for
// none, and the event that a chunk of InvokeModel holds.
func encodeEvents(tb testing.TB, lines []byte) []byte {
	tb.Helper()
	var out []byte
	for line := range bytes.Lines(lines) {
		typ, rest, _ := strings.Cut(strings.TrimSuffix(string(line), "\n"), " ")
		name, payload, _ := strings.Cut(rest, " ")
		if typ == "chunk" {
			typ, name, payload = "event", typ, `{"bytes":"`+base64.StdEncoding.EncodeToString([]byte(payload))+`","p":"`+strings.Trim(name, "-")+`"}`
		}
		header := [][2]string{{eventstream.HeaderMessageType, typ}}
		switch typ {
		case "event":
			header = append(header, [2]string{eventstream.HeaderEventType, name})
		case "exception":
			header = append(header, [2]string{eventstream.HeaderExceptionType, name})
		default:
			header = append(header, [2]string{eventstream.HeaderErrorCode, name}, [2]string{eventstream.HeaderErrorMessage, payload})
			payload = ""
		}
		var block []byte
		var err error
		for _, h := range header {
			if block, err = eventstream.AppendHeader(block, h[0], h[1]); err != nil {
				tb.Fatal(err)
			}
		}
		if out, err = eventstream.Append(out, eventstream.Message{HeaderBlock: block, Payload: []byte(payload)}); err != nil {
			tb.Fatal(err)
		}
	}
	return out
}

// frames splits an answer into what a client gets at a time.
func frames(tb testing.TB, f dialect.Framing, body []byte) [][]byte {
	tb.Helper()
	if f == dialect.FramingNone {
		return [][]byte{body}
	}
	var out [][]byte
	framer := dialect.NewFramer(f, len(body))
	for frame, err := range framer.Feed(body) {
		if err != nil {
			tb.Fatal(err)
		}
		out = append(out, bytes.Clone(frame))
	}
	rest, err := framer.Close()
	if err != nil {
		tb.Fatal(err)
	}
	if len(rest) > 0 {
		out = append(out, bytes.Clone(rest))
	}
	return out
}

// record records a request and the bytes of its answer, piece by piece, and
// returns the text that the span got. It checks what holds for every text: that it
// is as the conventions say and within its limit, that nothing is reserved once it
// is released, and that it does not use the memory of the request or the answer.
func record(tb testing.TB, r *dialect.Request, f dialect.Framing, answer ...[]byte) emit.Content {
	tb.Helper()
	b, s := new(budget), newContentSpan()
	rec := capturing().Record(s, b, 0, r)
	if rec == nil {
		tb.Fatal("nothing is recorded")
	}
	body := bytes.Clone(r.Body)
	for i, piece := range answer {
		// The bytes of a chunk are gone once the client has it.
		sent := bytes.Clone(piece)
		rec.Sent(f, sent, i == len(answer)-1)
		clear(sent)
	}
	clear(r.Body)
	if !s.waits {
		tb.Error("the span does not wait for its text")
	}
	rec.Attach()
	copy(r.Body, body)
	checkContent(tb, s.content)
	if s.waits || s.sets+s.empties != 1 {
		tb.Errorf("the span got %d texts and %d empty ones", s.sets, s.empties)
	}
	if s.sets == 0 {
		return emit.Content{}
	}
	if used := int64(cap(s.content.SystemInstructions) + cap(s.content.InputMessages) + cap(s.content.OutputMessages)); b.held < used {
		tb.Errorf("%d bytes are reserved for texts of %d", b.held, used)
	}
	s.content.Release()
	if b.held != 0 {
		tb.Errorf("%d bytes are reserved after the release", b.held)
	}
	return s.content
}

// attributesOf returns the texts of c by the names of their attributes.
func attributesOf(c emit.Content) map[string][]byte {
	return map[string][]byte{
		catalog.AttrGenAISystemInstructions: c.SystemInstructions,
		catalog.AttrGenAIInputMessages:      c.InputMessages,
		catalog.AttrGenAIOutputMessages:     c.OutputMessages,
	}
}

// checkContent checks each text of c against the schema of its attribute and the
// limit.
func checkContent(tb testing.TB, c emit.Content) {
	tb.Helper()
	schemas := messageSchemas(tb)
	for key, text := range attributesOf(c) {
		if len(text) == 0 {
			continue
		}
		if wrong := schemas[key].check(text); wrong != "" {
			tb.Errorf("%s is not as the conventions say: %s\n%s", key, wrong, text)
		}
		if len(text) > maxText {
			tb.Errorf("%s has %d bytes, more than %d", key, len(text), maxText)
		}
		var small bytes.Buffer
		if err := json.Compact(&small, text); err != nil || !bytes.Equal(small.Bytes(), text) {
			tb.Errorf("%s has space around its tokens: %v", key, err)
		}
	}
}

// golden compares the texts of c with a file under testdata/content, or rewrites
// that with -update.
func golden(t *testing.T, name string, c emit.Content) {
	t.Helper()
	var got bytes.Buffer
	for _, key := range []string{catalog.AttrGenAISystemInstructions, catalog.AttrGenAIInputMessages, catalog.AttrGenAIOutputMessages} {
		if text := attributesOf(c)[key]; len(text) > 0 {
			got.WriteString(key + " ")
			if err := json.Indent(&got, text, "", "  "); err != nil {
				t.Fatal(err)
			}
			got.WriteByte('\n')
		}
	}
	path := filepath.Join("testdata", "content", name+".txt")
	if *update {
		if err := os.WriteFile(path, got.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path) //nolint:gosec // a golden file that the test names
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got.Bytes(), want) {
		t.Errorf("%s:\n%s\nwant\n%s\n(go test -update rewrites it)", path, got.Bytes(), want)
	}
}
