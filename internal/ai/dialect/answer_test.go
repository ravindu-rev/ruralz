// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect/eventstream"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// answerFixture is one answer of testdata/answers. The extension of the file
// says how it splits into frames; an AWS event stream is written there as
// lines of text, each with the type, the name and the payload of a message, or
// with the padding of a chunk of InvokeModel and the event in it.
type answerFixture struct {
	file      string
	dialect   v1alpha1.AIDialect
	api       API
	operation Operation
}

// answerFixtures returns one stream and one whole answer per API, those that
// end in another way, and the answers of the embedding operations.
func answerFixtures() []answerFixture {
	const (
		openai    = v1alpha1.AIDialectOpenAI
		anthropic = v1alpha1.AIDialectAnthropic
		gemini    = v1alpha1.AIDialectGemini
		bedrock   = v1alpha1.AIDialectBedrock
		mistral   = v1alpha1.AIDialectMistral
		ollama    = v1alpha1.AIDialectOllama
	)
	return []answerFixture{
		{"openai-chat.sse", openai, APIChat, OpGenerate},
		{"openai-chat-tools.sse", openai, APIChat, OpGenerate},
		{"openai-chat-audio.sse", openai, APIChat, OpGenerate},
		{"openai-chat.json", openai, APIChat, OpGenerate},
		{"openai-chat-refusal.json", openai, APIChat, OpGenerate},
		{"openai-chat-filtered.json", openai, APIChat, OpGenerate},
		{"openai-embeddings.json", openai, APIChat, OpEmbed},
		{"openai-responses.sse", openai, APIResponses, OpGenerate},
		{"openai-responses-tools.sse", openai, APIResponses, OpGenerate},
		{"openai-responses-failed.sse", openai, APIResponses, OpGenerate},
		{"openai-responses-error.sse", openai, APIResponses, OpGenerate},
		{"openai-responses.json", openai, APIResponses, OpGenerate},
		{"openai-responses-filtered.json", openai, APIResponses, OpGenerate},
		{"anthropic-messages.sse", anthropic, APIMessages, OpGenerate},
		{"anthropic-messages-refusal.sse", anthropic, APIMessages, OpGenerate},
		{"anthropic-messages-late-refusal.sse", anthropic, APIMessages, OpGenerate},
		{"anthropic-messages-error.sse", anthropic, APIMessages, OpGenerate},
		{"anthropic-messages.json", anthropic, APIMessages, OpGenerate},
		{"anthropic-messages-refusal.json", anthropic, APIMessages, OpGenerate},
		{"anthropic-messages-fallback.json", anthropic, APIMessages, OpGenerate},
		{"gemini-generate.sse", gemini, APIGemini, OpGenerate},
		{"gemini-generate-blocked.sse", gemini, APIGemini, OpGenerate},
		{"gemini-generate-partial.sse", gemini, APIGemini, OpGenerate},
		{"gemini-generate.array", gemini, APIGemini, OpGenerate},
		{"gemini-generate-error.array", gemini, APIGemini, OpGenerate},
		{"gemini-generate.json", gemini, APIGemini, OpGenerate},
		{"gemini-generate-blocked.json", gemini, APIGemini, OpGenerate},
		{"gemini-embed.json", gemini, APIGemini, OpEmbed},
		{"gemini-batch-embed.json", gemini, APIGemini, OpEmbed},
		{"bedrock-converse.events", bedrock, APIConverse, OpGenerate},
		{"bedrock-converse-exception.events", bedrock, APIConverse, OpGenerate},
		{"bedrock-converse-broken.events", bedrock, APIConverse, OpGenerate},
		{"bedrock-converse-error.events", bedrock, APIConverse, OpGenerate},
		{"bedrock-converse.json", bedrock, APIConverse, OpGenerate},
		{"bedrock-converse-filtered.json", bedrock, APIConverse, OpGenerate},
		{"bedrock-converse-guardrail.events", bedrock, APIConverse, OpGenerate},
		{"bedrock-converse-guardrail.json", bedrock, APIConverse, OpGenerate},
		{"bedrock-converse-masked.json", bedrock, APIConverse, OpGenerate},
		{"bedrock-invoke.events", bedrock, APIInvoke, OpGenerate},
		{"bedrock-invoke-guardrail.events", bedrock, APIInvoke, OpGenerate},
		{"bedrock-invoke-exception.events", bedrock, APIInvoke, OpGenerate},
		{"bedrock-invoke-broken.events", bedrock, APIInvoke, OpGenerate},
		{"bedrock-invoke-error.events", bedrock, APIInvoke, OpGenerate},
		{"bedrock-invoke.json", bedrock, APIInvoke, OpGenerate},
		{"bedrock-invoke-guardrail.json", bedrock, APIInvoke, OpGenerate},
		{"mistral-chat.sse", mistral, APIChat, OpGenerate},
		{"mistral-chat.json", mistral, APIChat, OpGenerate},
		{"mistral-embeddings.json", mistral, APIChat, OpEmbed},
		{"ollama-chat.ndjson", ollama, APIOllama, OpGenerate},
		{"ollama-chat-error.ndjson", ollama, APIOllama, OpGenerate},
		{"ollama-chat.json", ollama, APIOllama, OpGenerate},
		{"ollama-embed.json", ollama, APIOllama, OpEmbed},
		{"ollama-facade-chat.sse", ollama, APIChat, OpGenerate},
		{"ollama-facade-chat-error.sse", ollama, APIChat, OpGenerate},
	}
}

// framing returns how the answer splits into frames.
func (f answerFixture) framing() Framing {
	switch path.Ext(f.file) {
	case ".sse":
		return FramingSSE
	case ".ndjson":
		return FramingLines
	case ".array":
		return FramingArray
	case ".events":
		return FramingEvents
	default:
		return FramingNone
	}
}

// format returns what the Request behind the answer says of it.
func (f answerFixture) format() Format {
	return Format{
		Dialect: f.dialect, API: f.api, Operation: f.operation,
		Stream: f.framing() != FramingNone, Array: f.framing() == FramingArray,
	}
}

// body returns the bytes that the provider sends.
func (f answerFixture) body(tb testing.TB) []byte {
	tb.Helper()
	data := readTestdata(tb, "answers", f.file)
	if f.framing() == FramingEvents {
		return encodeEvents(tb, data)
	}
	return data
}

// encodeEvents turns lines of text into an AWS event stream.
func encodeEvents(tb testing.TB, lines []byte) []byte {
	tb.Helper()
	out, err := tryEvents(lines)
	if err != nil {
		tb.Fatal(err)
	}
	return out
}

// tryEvents is encodeEvents for lines that may be anything.
func tryEvents(lines []byte) ([]byte, error) {
	var out []byte
	for line := range bytes.Lines(lines) {
		line = bytes.TrimSuffix(line, []byte("\n"))
		typ, rest, _ := bytes.Cut(line, []byte(" "))
		name, payload, _ := bytes.Cut(rest, []byte(" "))
		if string(typ) == chunkEvent {
			typ, name, payload = []byte("event"), typ, chunkPayload(string(name), payload)
		}
		var headers []byte
		var failed error
		add := func(name, value string) {
			var err error
			headers, err = eventstream.AppendHeader(headers, name, value)
			failed = errors.Join(failed, err)
		}
		add(eventstream.HeaderMessageType, string(typ))
		switch string(typ) {
		case "event":
			add(eventstream.HeaderEventType, string(name))
		case "exception":
			add(eventstream.HeaderExceptionType, string(name))
		case "error":
			add(eventstream.HeaderErrorCode, string(name))
			add(eventstream.HeaderErrorMessage, string(payload))
			payload = nil
		default:
			return nil, fmt.Errorf("a message of type %q", typ)
		}
		if payload != nil {
			add(eventstream.HeaderContentType, "application/json")
		}
		if failed != nil {
			return nil, failed
		}
		var err error
		if out, err = eventstream.Append(out, eventstream.Message{HeaderBlock: headers, Payload: payload}); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// decodeEvents turns an AWS event stream back into lines of text.
func decodeEvents(tb testing.TB, body []byte) []byte {
	tb.Helper()
	var out []byte
	for _, frame := range frames(tb, FramingEvents, body) {
		f, err := openFrame(FramingEvents, frame, new(budget))
		if err != nil {
			tb.Fatal(err)
		}
		m, err := eventstream.Parse(frame)
		if err != nil {
			tb.Fatal(err)
		}
		typ, name, payload := string(m.Text(eventstream.HeaderMessageType)), f.name, string(m.Payload)
		if sentence := m.Text(eventstream.HeaderErrorMessage); len(sentence) > 0 {
			payload = string(sentence)
		}
		if pad, text, ok := chunkParts(m.Payload); ok && name == chunkEvent {
			typ, name, payload = name, pad, text
		}
		out = fmt.Appendf(out, "%s %s %s\n", typ, name, payload)
	}
	return out
}

// noPad stands in a line for a chunk without padding.
const noPad = "-"

// chunkPayload returns the payload of a chunk of InvokeModel with the event text in it.
func chunkPayload(pad string, text []byte) []byte {
	payload := fmt.Appendf(nil, `{"bytes":"%s"`, base64.StdEncoding.EncodeToString(text))
	if pad != noPad {
		payload = fmt.Appendf(payload, `,"p":"%s"`, pad)
	}
	return append(payload, '}')
}

// chunkParts returns the padding and the text of a payload that chunkPayload can have
// written, on one line.
func chunkParts(payload []byte) (pad, text string, ok bool) {
	var parts struct {
		Bytes []byte
		P     *string
	}
	if json.Unmarshal(payload, &parts) != nil || bytes.ContainsRune(parts.Bytes, '\n') {
		return "", "", false
	}
	if pad = noPad; parts.P != nil {
		pad = *parts.P
	}
	return pad, string(parts.Bytes), bytes.Equal(chunkPayload(pad, parts.Bytes), payload)
}

// chunkOf writes an event of Anthropic Messages as the name and the payload of a message of
// a stream of InvokeModel, for frameOf.
func chunkOf(text string) string { return chunkEvent + " " + string(chunkPayload(noPad, []byte(text))) }

// chunksOf is chunkOf for several events.
func chunksOf(texts ...string) []string {
	out := make([]string, len(texts))
	for i, text := range texts {
		out[i] = chunkOf(text)
	}
	return out
}

// frames splits body into frames, the rest after the last one included.
func frames(tb testing.TB, framing Framing, body []byte) [][]byte {
	tb.Helper()
	var out [][]byte
	f := NewFramer(framing, 1<<20)
	for frame, err := range f.Feed(body) {
		if err != nil {
			tb.Fatal(err)
		}
		out = append(out, bytes.Clone(frame))
	}
	rest, err := f.Close()
	if err != nil {
		tb.Fatal(err)
	}
	if len(rest) > 0 {
		out = append(out, bytes.Clone(rest))
	}
	return out
}

// tagOf is an AnswerOptions.Tag for tests, of the length of a real one.
func tagOf(id string) string { return "~" + strings.Repeat("T", 22-len(id)%2) }

// dumpAnswer writes down everything a Reader says of the frames of an
// answer.
func dumpAnswer(tb testing.TB, f answerFixture, o AnswerOptions) string {
	tb.Helper()
	return dumpFrames(tb, f.format(), f.framing(), f.body(tb), o)
}

// dumpFrames is dumpAnswer for any answer.
func dumpFrames(tb testing.TB, f Format, framing Framing, body []byte, o AnswerOptions) string {
	tb.Helper()
	var b strings.Builder
	r := NewReader(f, framing, o)
	for i, frame := range frames(tb, framing, body) {
		e, err := r.Read(frame)
		if err != nil {
			tb.Fatalf("frame %d: %v", i, err)
		}
		fmt.Fprintf(&b, "frame %d %s", i, e.Name())
		if e.Commits {
			b.WriteString(", commits")
		}
		if e.Hidden {
			b.WriteString(", hidden")
		}
		b.WriteByte('\n')
		if e.Failure != nil {
			fmt.Fprintf(&b, "failure %s, status %d, code %q\n", e.Failure.Class, e.Failure.Status, e.Failure.Code)
		}
		dumpContent(&b, &e.Content)
		for piece, end := range e.Output() {
			fmt.Fprintf(&b, "\toutput %q, end %v\n", piece, end)
		}
		for _, id := range taggedIDs(e) {
			fmt.Fprintf(&b, "\ttag behind %q at %s\n", id.ID, e.Field(id.Value))
		}
	}
	dumpOutcome(&b, &r.Outcome)
	return b.String()
}

// taggedIDs returns the IDs of an event that get a tag, in the order of the
// frame.
func taggedIDs(e *Event) []StoredID {
	x, err := jsonval.NewIndex(e.Body, jsonval.IndexOptions{MaxDepth: jsonval.MaxDepthLimit, AllowDuplicateNames: true})
	if err != nil || len(e.tags) == 0 {
		return nil
	}
	var ids []StoredID
	for p := range x.All(0) {
		s := x.Token(p)
		if x.Kind(p) == jsonval.KindString && slices.ContainsFunc(e.tags, func(t edit) bool { return t.start == s.End-1 }) {
			ids = append(ids, StoredID{ID: x.Text(p), Value: Span{s.Offset, s.End}})
		}
	}
	return ids
}

// dumpOutcome writes down how an answer ended.
func dumpOutcome(b *strings.Builder, o *Outcome) {
	fmt.Fprintf(b, "content %v, ended %v, complete %v, refused %v\n", o.HasContent, o.Ended, o.Complete(), o.Refused())
	fmt.Fprintf(b, "stop %s %q\n", o.Stop, o.Reason)
	u, state := o.Usage()
	fmt.Fprintf(b, "usage %s: %+v\n", state, u)
}

// TestAnswerFixtures reads the documented answers of every API and compares
// all that the Node takes from them with golden files.
func TestAnswerFixtures(t *testing.T) {
	for _, f := range answerFixtures() {
		t.Run(f.file, func(t *testing.T) {
			// The requests had two of the IDs that the answers repeat.
			o := AnswerOptions{Tag: tagOf, StoredIDs: []string{"resp_0", "mcpr_4"}}
			golden(t, []byte(dumpAnswer(t, f, o)), "answers", f.file+".out.txt")
		})
	}
}

// TestAnswerBytes: an event that nothing changes is the very bytes of the
// provider, and all of them together are the body.
func TestAnswerBytes(t *testing.T) {
	for _, f := range answerFixtures() {
		t.Run(f.file, func(t *testing.T) {
			body := f.body(t)
			r := NewReader(f.format(), f.framing(), AnswerOptions{})
			var out []byte
			for _, frame := range frames(t, f.framing(), body) {
				e, err := r.Read(frame)
				if err != nil {
					t.Fatal(err)
				}
				got, err := e.Bytes()
				if err != nil {
					t.Fatal(err)
				}
				if len(got) > 0 && &got[0] != &frame[0] {
					t.Errorf("a frame was copied: %q", got)
				}
				out = append(out, got...)
			}
			if !bytes.Equal(out, body) {
				t.Errorf("the frames are not the body:\n got %q\nwant %q", out, body)
			}
		})
	}
}

// TestAnswerTags: a tag goes behind every stored ID and changes nothing
// else.
func TestAnswerTags(t *testing.T) {
	for _, f := range answerFixtures() {
		t.Run(f.file, func(t *testing.T) {
			body := f.body(t)
			r := NewReader(f.format(), f.framing(), AnswerOptions{Tag: func(string) string { return "~TAG" }})
			var out []byte
			for _, frame := range frames(t, f.framing(), body) {
				e, err := r.Read(frame)
				if err != nil {
					t.Fatal(err)
				}
				got, err := e.Bytes()
				if err != nil {
					t.Fatal(err)
				}
				out = append(out, got...)
			}
			if f.framing() == FramingEvents {
				out, body = decodeEvents(t, out), decodeEvents(t, body)
			}
			if got := bytes.ReplaceAll(out, []byte("~TAG"), nil); !bytes.Equal(got, body) {
				t.Errorf("without the tags the answer is another:\n got %q\nwant %q", got, body)
			}
		})
	}
}

// TestAnswerRedact takes two words and a number out of every documented
// answer, wherever a detector finds them, and compares what the client gets
// with golden files.
func TestAnswerRedact(t *testing.T) {
	for _, f := range answerFixtures() {
		t.Run(f.file, func(t *testing.T) {
			r := NewReader(f.format(), f.framing(), AnswerOptions{})
			again := NewReader(f.format(), f.framing(), AnswerOptions{})
			var out []byte
			for _, frame := range frames(t, f.framing(), f.body(t)) {
				e, err := r.Read(frame)
				if err != nil {
					t.Fatal(err)
				}
				rs := slices.Concat(find(&e.Content, "amber", "[COLOR]"), find(&e.Content, "lamp", ""), find(&e.Content, "11", "[N]"))
				got, err := e.Redact(rs, 0)
				if err != nil {
					t.Fatalf("%q: %v", frame, err)
				}
				// The client reads what is left like any other answer.
				if _, err = again.Read(got); err != nil {
					t.Fatalf("%q: %v", got, err)
				}
				out = append(out, got...)
			}
			if again.Stop != r.Stop || again.HasContent != r.HasContent || again.Ended != r.Ended {
				t.Errorf("the redacted answer ends as %+v, not %+v", again.Outcome, r.Outcome)
			}
			if f.framing() == FramingEvents {
				out = decodeEvents(t, out)
			}
			name := strings.TrimSuffix(f.file, path.Ext(f.file)) + ".redacted" + path.Ext(f.file)
			golden(t, out, "answers", name)
		})
	}
}

// TestFramerSplits: however an answer is cut into pieces, its frames are the
// same, and together they are the body.
func TestFramerSplits(t *testing.T) {
	for _, f := range answerFixtures() {
		t.Run(f.file, func(t *testing.T) {
			body := f.body(t)
			want := frames(t, f.framing(), body)
			check := func(name string, pieces ...[]byte) {
				t.Helper()
				got := feed(t, NewFramer(f.framing(), 1<<20), pieces...)
				if !slices.EqualFunc(got, want, bytes.Equal) {
					t.Fatalf("%s: %d frames %q, want %d", name, len(got), got, len(want))
				}
			}
			for i := range len(body) + 1 {
				check(fmt.Sprintf("cut at %d", i), body[:i], body[i:])
			}
			single := make([][]byte, len(body))
			for i := range body {
				single[i] = body[i : i+1]
			}
			check("byte by byte", single...)
			if joined := bytes.Join(want, nil); !bytes.Equal(joined, body) {
				t.Errorf("the frames are not the body: %q", joined)
			}
			at := 0
			for frame, err := range Frames(f.framing(), body) {
				if err != nil || len(want) == 0 || !bytes.Equal(frame, want[0]) {
					t.Fatalf("Frames yields %q, %v at %d, want %q", frame, err, at, want)
				}
				if &frame[0] != &body[at] {
					t.Errorf("Frames yields a copy at %d", at)
				}
				at, want = at+len(frame), want[1:]
			}
			if len(want) > 0 {
				t.Errorf("Frames leaves out %q", want)
			}
		})
	}
}

// feed returns the frames of an answer that arrives in pieces.
func feed(tb testing.TB, f *Framer, pieces ...[]byte) [][]byte {
	tb.Helper()
	var out [][]byte
	for _, p := range pieces {
		for frame, err := range f.Feed(p) {
			if err != nil {
				tb.Fatal(err)
			}
			out = append(out, bytes.Clone(frame))
		}
	}
	rest, err := f.Close()
	if err != nil {
		tb.Fatal(err)
	}
	if len(rest) > 0 {
		out = append(out, bytes.Clone(rest))
	}
	return out
}
