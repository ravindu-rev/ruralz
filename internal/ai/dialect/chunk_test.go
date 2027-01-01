// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"bytes"
	"encoding/base64"
	"errors"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/ai/dialect/eventstream"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// invokeDocument is the format of an answer of InvokeModel that is a document.
func invokeDocument() Format {
	return Format{Dialect: v1alpha1.AIDialectBedrock, API: APIInvoke, Operation: OpGenerate}
}

// chunkMessage returns the message of a stream of InvokeModel with the payload as it is.
func chunkMessage(tb testing.TB, payload string) []byte {
	tb.Helper()
	return []byte(awsMessage(tb, payload, eventstream.HeaderMessageType, "event", eventstream.HeaderEventType, chunkEvent))
}

// inChunks writes a stream of Anthropic Messages as one of InvokeModel, with padding of
// several lengths.
func inChunks(tb testing.TB, stream []byte) []byte {
	tb.Helper()
	const pads = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	var out []byte
	for i, frame := range frames(tb, FramingSSE, stream) {
		f, err := openFrame(FramingSSE, frame, new(budget))
		if err != nil {
			tb.Fatal(err)
		}
		if len(bytes.TrimSpace(f.payload)) > 0 {
			out = append(out, encodeEvents(tb, slices.Concat([]byte(chunkEvent+" "+pads[:1+i%len(pads)]+" "), f.payload))...)
		}
	}
	return out
}

// TestInvokeReadsAsMessages: InvokeModel gives the answers of Anthropic Messages, a stream of
// them in chunks. So a Reader says of one what it says of the same answer of Messages: its
// texts, what commits, its stored IDs, its runs, the reason to stop and the usage. It has the
// same document for the Semantic Cache.
func TestInvokeReadsAsMessages(t *testing.T) {
	names := regexp.MustCompile(`(?m)^(frame \d+) \w*`)
	for _, f := range answerFixtures() {
		if f.api != APIMessages {
			continue
		}
		t.Run(f.file, func(t *testing.T) {
			body := f.body(t)
			invoke, framing, wrapped := invokeStream(), FramingEvents, body
			if f.framing() == FramingNone {
				invoke, framing = invokeDocument(), FramingNone
			} else {
				wrapped = inChunks(t, body)
			}
			o := AnswerOptions{Tag: tagOf}
			want := names.ReplaceAllString(dumpFrames(t, f.format(), f.framing(), body, o), "$1")
			if got := names.ReplaceAllString(dumpFrames(t, invoke, framing, wrapped, o), "$1"); got != want {
				t.Errorf("in InvokeModel the answer is\n%s\nand in Messages\n%s", got, want)
			}
			if got, want := endsOf(t, invoke, framing, wrapped), endsOf(t, f.format(), f.framing(), body); got != want {
				t.Errorf("in InvokeModel the runs end as\n%s\nand in Messages as\n%s", got, want)
			}
			doc, failed := assembled(f.format(), f.framing(), body, 1<<20, bounds())
			if got, err := assembled(invoke, framing, wrapped, 1<<20, bounds()); !bytes.Equal(got, doc) || (err == nil) != (failed == nil) {
				t.Errorf("in InvokeModel the document is\n%s, %v\nand in Messages\n%s, %v", got, err, doc, failed)
			}
		})
	}
}

// endsOf writes down the runs that end with each event of an answer, and the JSON text of the
// late piece of each.
func endsOf(tb testing.TB, f Format, framing Framing, body []byte) string {
	tb.Helper()
	var b strings.Builder
	r := NewReader(f, framing, AnswerOptions{Runs: true})
	for i, frame := range frames(tb, framing, body) {
		e, err := r.Read(frame)
		if err != nil {
			tb.Fatal(err)
		}
		for run := range e.Ends() {
			late, err := e.Late(run, []byte("x"), 1<<16)
			if err != nil {
				tb.Fatal(err)
			}
			b.WriteString(writeRun(i, run) + " " + string(late.Body) + "\n")
		}
	}
	return b.String()
}

// TestChunk: the event in a chunk is what its base64 stands for, whatever else is in the
// payload that says nothing: padding of any length, numbers and plain words. A chunk without
// a text has no event, and goes to the client as it is.
func TestChunk(t *testing.T) {
	const ping = "eyJ0eXBlIjoicGluZyJ9"
	// The text whose base64 has a slash.
	slash := `{"type":"ping","a":"???"}`
	for name, c := range map[string]struct{ payload, want string }{
		"a text":                        {`{"bytes":"` + ping + `"}`, `{"type":"ping"}`},
		"a text and padding":            {`{"bytes":"` + ping + `","p":"abc"}`, `{"type":"ping"}`},
		"padding in front":              {`{"p":"abc","bytes":"` + ping + `"}`, `{"type":"ping"}`},
		"long padding":                  {`{"bytes":"` + ping + `","p":"` + strings.Repeat("aB3", 5000) + `"}`, `{"type":"ping"}`},
		"space":                         {" { \"bytes\" :\t\"" + ping + "\" }\r\n", `{"type":"ping"}`},
		"space around the event":        {`{"bytes":"` + base64.StdEncoding.EncodeToString([]byte(" {\"type\":\"ping\"}\n")) + `"}`, `{"type":"ping"}`},
		"plain words beside it":         {`{"bytes":"` + ping + `","n":7,"more":{"a":["b",true,null,-1.5e3],"bytes":"x"}}`, `{"type":"ping"}`},
		"an escape in its name":         {`{"byt\u0065s":"` + ping + `"}`, `{"type":"ping"}`},
		"an escape in a slash":          {`{"bytes":"` + strings.ReplaceAll(base64.StdEncoding.EncodeToString([]byte(slash)), "/", `\/`) + `"}`, slash},
		"an escape in a letter":         {`{"bytes":"\u0065yJ0eXBlIjoicGluZyJ9"}`, `{"type":"ping"}`},
		"a text that ends in padding":   {`{"bytes":"` + base64.StdEncoding.EncodeToString([]byte(`{"a":1}`)) + `"}`, `{"a":1}`},
		"no text":                       {`{"p":"abc"}`, ""},
		"null":                          {`{"bytes":null,"p":"abc"}`, ""},
		"an empty text":                 {`{"bytes":"","p":"abc"}`, ""},
		"a text of space":               {`{"bytes":"IAog"}`, ""},
		"no payload":                    {``, ""},
		"a payload of space":            {" \n", ""},
		"what the call cost, by itself": {`{"bytes":"` + base64.StdEncoding.EncodeToString([]byte(`{"amazon-bedrock-invocationMetrics":{"inputTokenCount":3}}`)) + `"}`, `{"amazon-bedrock-invocationMetrics":{"inputTokenCount":3}}`},
	} {
		frame := chunkMessage(t, c.payload)
		r := NewReader(invokeStream(), FramingEvents, AnswerOptions{Runs: true})
		e, err := r.Read(frame)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if got := strings.TrimSpace(string(e.Body)); got != c.want {
			t.Errorf("%s: the event is %q, want %q", name, got, c.want)
		}
		if e.Commits || e.Failure != nil || r.HasContent || r.Ended || len(e.Texts) > 0 && !strings.Contains(c.want, "???") {
			t.Errorf("%s: it commits: %t, has the failure %+v and the texts %+v, and the answer is %+v", name, e.Commits, e.Failure, e.Texts, r.Outcome)
		}
		if got, err := e.Bytes(); err != nil || &got[0] != &frame[0] || len(got) != len(frame) {
			t.Errorf("%s: the client gets %q, %v, want the frame itself", name, got, err)
		}
	}
}

// TestChunkRefuses: a chunk whose text nobody can read, or that says something outside of its
// text, where no detector sees it, ends the answer. So does one with two texts, of which two
// readers could take another one.
func TestChunkRefuses(t *testing.T) {
	const ping = "eyJ0eXBlIjoicGluZyJ9"
	in := func(text string) string {
		return `{"bytes":"` + base64.StdEncoding.EncodeToString([]byte(text)) + `"}`
	}
	for name, payload := range map[string]string{
		"no JSON":                     `ping`,
		"an array":                    `["` + ping + `"]`,
		"a string":                    `"` + ping + `"`,
		"null":                        `null`,
		"half an object":              `{"bytes":"` + ping,
		"two objects":                 `{"bytes":"` + ping + `"}{}`,
		"two texts":                   `{"bytes":"` + ping + `","bytes":"` + ping + `"}`,
		"two texts, one of them null": `{"bytes":null,"bytes":"` + ping + `"}`,
		"two texts by an escape":      `{"bytes":"` + ping + `","byt\u0065s":"` + ping + `"}`,
		"a text that is a number":     `{"bytes":7}`,
		"a text that is an object":    `{"bytes":{"a":"` + ping + `"}}`,
		"a text that is a list":       `{"bytes":["` + ping + `"]}`,
		"a text that is no base64":    `{"bytes":"a b?"}`,
		"base64 without its padding":  `{"bytes":"eyJhIjoxfQ"}`,
		"base64 with a text behind":   `{"bytes":"` + ping + `="}`,
		"base64 of a URL":             `{"bytes":"eyJhIjoiPz8_In0="}`,
		"a sentence beside the text":  `{"bytes":"` + ping + `","note":"two words"}`,
		"a sentence for a name":       `{"bytes":"` + ping + `","two words":1}`,
		"a sentence further in":       `{"bytes":"` + ping + `","a":{"b":["two words"]}}`,
		"a sentence as the padding":   `{"bytes":"` + ping + `","p":"two words"}`,
		"a long word":                 `{"bytes":"` + ping + `","a":"` + strings.Repeat("a", maxWord+1) + `"}`,
		"a long word for a name":      `{"bytes":"` + ping + `","` + strings.Repeat("a", maxWord+1) + `":1}`,
		"padding further in":          `{"bytes":"` + ping + `","a":{"p":"` + strings.Repeat("a", maxWord+1) + `"}}`,
		"a sentence and no text":      `{"note":"two words"}`,
		"an event that is no JSON":    in("ping"),
		"an event that is an array":   in(`[{"type":"ping"}]`),
		"half an event":               in(`{"type":`),
		"two events":                  in(`{"type":"ping"}{"type":"ping"}`),
	} {
		frame := chunkMessage(t, payload)
		if e, err := NewReader(invokeStream(), FramingEvents, AnswerOptions{}).Read(frame); !errors.Is(err, ErrMalformed) || e != nil {
			t.Errorf("%s: Read = %+v, %v, want %v", name, e, err, ErrMalformed)
		}
		if _, err := assembled(invokeStream(), FramingEvents, frame, 1<<20, bounds()); !errors.Is(err, ErrMalformed) {
			t.Errorf("%s: an Assembly says %v, want %v", name, err, ErrMalformed)
		}
	}
	// To Converse a message with this name is one like any other.
	if _, err := NewReader(converseStream(), FramingEvents, AnswerOptions{}).Read(chunkMessage(t, `{"bytes":"a b?"}`)); err != nil {
		t.Errorf("Converse: %v", err)
	}
}

// TestChunkEdits: an edit writes the event in a chunk, its base64 and the checksums of the
// message anew, and leaves everything else in the frame: the header fields, the padding, the
// space and the order of the members.
func TestChunkEdits(t *testing.T) {
	const event = `{"type":"message_start","message":{"id":"msg_1","content":[{"type":"text","text":"tell AMBER"}]}}`
	b64 := func(text string) string { return base64.StdEncoding.EncodeToString([]byte(text)) }
	headers := []string{"x-first", "1", eventstream.HeaderEventType, chunkEvent, eventstream.HeaderContentType, "application/json", eventstream.HeaderMessageType, "event", "x-last", "a b"}
	for name, c := range map[string]struct {
		// before and behind stand around the base64 in the payload.
		before, text, behind string
	}{
		"a plain chunk":    {`{"bytes":"`, b64(event), `"}`},
		"padding":          {`{"bytes":"`, b64(event), `","p":"abcdefgh"}`},
		"padding in front": {" {\"p\" : \"ab\",\n \"bytes\" : \"", b64(event), "\" , \"n\":1.50 } "},
		"escaped slashes":  {`{"bytes":"`, strings.ReplaceAll(b64(event), "Q", `\u0051`), `"}`},
	} {
		frame := []byte(awsMessage(t, c.before+c.text+c.behind, headers...))
		e, err := NewReader(invokeStream(), FramingEvents, AnswerOptions{Tag: func(string) string { return "~TAG" }}).Read(frame)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		check := func(what string, got []byte, err error, want string) {
			t.Helper()
			if err != nil || string(got) != awsMessage(t, c.before+b64(want)+c.behind, headers...) {
				t.Errorf("%s: %s is %q, %v, want the event %s", name, what, got, err, want)
			}
		}
		tagged := strings.Replace(event, "msg_1", "msg_1~TAG", 1)
		got, err := e.Bytes()
		check("the frame with its tag", got, err, tagged)
		got, err = e.Redact(find(&e.Content, "AMBER", `"#"`), 0)
		check("the redacted frame", got, err, strings.Replace(tagged, "AMBER", `\"#\"`, 1))
		got, err = e.Rewrite([]Rewrite{{Text: 0, With: []byte(strings.Repeat("long ", 1000))}}, 0)
		check("the rewritten frame", got, err, strings.Replace(tagged, "tell AMBER", strings.Repeat("long ", 1000), 1))
		got, err = e.Rewrite([]Rewrite{{Text: 0, With: nil}}, 0)
		check("the frame without its text", got, err, strings.Replace(tagged, "tell AMBER", "", 1))
	}
}

// TestInvokeMetrics: what the call cost, as Bedrock counts it, is no text for a detector and
// not what the attempt is settled with, wherever it stands: the usage is that of Messages.
func TestInvokeMetrics(t *testing.T) {
	const (
		start   = `{"type":"message_start","message":{"content":[],"usage":{"input_tokens":7,"output_tokens":1}}}`
		end     = `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":3}}`
		metrics = `"amazon-bedrock-invocationMetrics":{"inputTokenCount":70,"outputTokenCount":30,"invocationLatency":4111,"firstByteLatency":5,"cacheReadInputTokenCount":2,"cacheWriteInputTokenCount":1}`
	)
	with := func(event string) string { return strings.TrimSuffix(event, "}") + "," + metrics + "}" }
	for name, events := range map[string][]string{
		"in the last event": {start, end, with(`{"type":"message_stop"}`)},
		"with the reason":   {start, with(end), `{"type":"message_stop"}`},
		"by themselves":     {start, end, `{"type":"message_stop"}`, `{` + metrics + `}`},
		"at the start":      {with(start), end, `{"type":"message_stop"}`},
	} {
		r := NewReader(invokeStream(), FramingEvents, AnswerOptions{})
		for _, event := range events {
			e, err := r.Read(frameOf(t, FramingEvents, chunkOf(event)))
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if len(e.Texts) > 0 || len(e.Parts) > 0 {
				t.Errorf("%s: %s has the texts %+v", name, event, e.Texts)
			}
		}
		if u, state := r.Usage(); state != UsageFinal || u != (ai.Usage{Input: 7, Output: 3}) || !r.Complete() || r.Stop != StopEnd {
			t.Errorf("%s: the usage is %+v, %s, and the answer %+v", name, u, state, r.Outcome)
		}
	}
	// A sentence among them is one for a detector, as it is anywhere.
	e, err := NewReader(invokeStream(), FramingEvents, AnswerOptions{}).Read(frameOf(t, FramingEvents, chunkOf(`{"amazon-bedrock-invocationMetrics":{"note":"two words"}}`)))
	if err != nil || len(e.Texts) != 1 || string(e.TextBytes(nil, e.Texts[0])) != "two words" {
		t.Errorf("a sentence among the metrics: %+v, %v", e, err)
	}
}

// TestInvokeGuardrail: a guardrail of the request that has stepped in ends the answer for that
// reason, whatever the model says of its end, which knows nothing of the guardrail, and
// wherever in the stream Bedrock says so. That is no refusal of the provider's, which would go
// to another candidate. The action is a word of the API, and no text for a detector.
func TestInvokeGuardrail(t *testing.T) {
	const (
		start = `{"type":"message_start","message":{"content":[]}}`
		text  = `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"a"}}`
		over  = `{"type":"content_block_stop","index":0}`
		stop  = `{"type":"message_stop"}`
	)
	end := func(reason string) string {
		return `{"type":"message_delta","delta":{"stop_reason":"` + reason + `"},"usage":{"output_tokens":3}}`
	}
	says := func(action, event string) string {
		return strings.TrimSuffix(event, "}") + `,"amazon-bedrock-guardrailAction":"` + action + `"}`
	}
	const done, none = "INTERVENED", "NONE"
	for name, c := range map[string]struct {
		events []string
		stop   Stop
		reason string
	}{
		"no guardrail":             {[]string{start, text, over, end("end_turn"), stop}, StopEnd, "end_turn"},
		"one that let it pass":     {[]string{says(none, start), says(none, text), says(none, over), says(none, end("end_turn")), says(none, stop)}, StopEnd, "end_turn"},
		"in every event":           {[]string{says(done, start), says(done, text), says(done, over), says(done, end("end_turn")), says(done, stop)}, StopGuardrail, done},
		"from the first text on":   {[]string{says(none, start), says(done, text), says(done, over), says(done, end("end_turn")), says(done, stop)}, StopGuardrail, done},
		"in the text alone":        {[]string{start, says(done, text), over, end("max_tokens"), stop}, StopGuardrail, done},
		"with the reason":          {[]string{start, text, over, says(done, end("tool_use")), stop}, StopGuardrail, done},
		"in the last event":        {[]string{start, text, over, end("end_turn"), says(done, stop)}, StopGuardrail, done},
		"behind the last event":    {[]string{start, text, over, end("end_turn"), stop, `{"amazon-bedrock-guardrailAction":"INTERVENED"}`}, StopGuardrail, done},
		"over a refusal":           {[]string{start, says(done, end("refusal")), stop}, StopGuardrail, done},
		"without a reason to stop": {[]string{start, says(done, text), stop}, StopGuardrail, done},
		"before an error":          {[]string{says(done, start), `{"type":"error","error":{"type":"overloaded_error","message":"x"}}`}, StopError, "overloaded_error"},
		"a word of tomorrow":       {[]string{start, text, over, says("ANONYMIZED", end("end_turn")), stop}, StopEnd, "end_turn"},
	} {
		r := NewReader(invokeStream(), FramingEvents, AnswerOptions{Runs: true})
		ends := ""
		for i, event := range c.events {
			e, err := r.Read(frameOf(t, FramingEvents, chunkOf(event)))
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			for _, s := range e.Texts {
				if got := string(e.TextBytes(nil, s)); got == done || got == none {
					t.Errorf("%s: the action is a text of event %d", name, i)
				}
			}
			for run := range e.Ends() {
				ends += writeRun(i, run)
			}
		}
		if r.Stop != c.stop || r.Reason != c.reason || r.Refused() || !r.Complete() {
			t.Errorf("%s: the answer is %+v, refused: %t, want the stop %s and %q", name, r.Outcome, r.Refused(), c.stop, c.reason)
		}
		// The text ends with its block, not with the action, behind which more of it may come.
		if want := slices.Index(c.events, over); want > 0 && ends != writeRun(want, Run{Kind: KindText, Type: "text"}) {
			t.Errorf("%s: the runs end as %q, want one with event %d", name, ends, want)
		}
	}
	for body, want := range map[string]Stop{
		`{"content":[{"type":"text","text":"a"}],"stop_reason":"end_turn","amazon-bedrock-guardrailAction":"NONE"}`:             StopEnd,
		`{"content":[{"type":"text","text":"a"}],"stop_reason":"end_turn","amazon-bedrock-guardrailAction":"INTERVENED"}`:       StopGuardrail,
		`{"amazon-bedrock-guardrailAction":"INTERVENED","content":[{"type":"text","text":"a"}],"stop_reason":"refusal"}`:        StopGuardrail,
		`{"content":[{"type":"text","text":"a"}],"amazon-bedrock-guardrailAction":"INTERVENED"}`:                                StopGuardrail,
		`{"content":[{"type":"text","text":"a"}],"stop_reason":"end_turn","amazon-bedrock-guardrailAction":["INTERVENED",1.5]}`: StopEnd,
	} {
		r := NewReader(invokeDocument(), FramingNone, AnswerOptions{})
		if _, err := r.Read([]byte(body)); err != nil || r.Stop != want || r.Refused() {
			t.Errorf("%s: the answer is %+v, %v, want the stop %s", body, r.Outcome, err, want)
		}
		if _, s, err := scan(t, invokeDocument(), AnswerOptions{}, []byte(body)); err != nil || s.Stop != want {
			t.Errorf("%s: a Scanner says %+v, %v, want the stop %s", body, s.Outcome, err, want)
		}
	}
}

// TestInvokeTrace: the trace of a guardrail quotes the prompt and what the model wrote before
// the guardrail took that out. All of it is text for a detector, and none of it content that
// the client is charged for or that commits the stream.
func TestInvokeTrace(t *testing.T) {
	const trace = `"amazon-bedrock-trace":{"guardrail":{"modelOutput":["the AMBER code"],"input":{"gr1":{"wordPolicy":{"customWords":[{"match":"AMBER","action":"BLOCKED"}]}}}}}`
	read := func(framing Framing, frame []byte) {
		t.Helper()
		r := NewReader(invokeStream(), framing, AnswerOptions{})
		e, err := r.Read(frame)
		if err != nil {
			t.Fatal(err)
		}
		var texts []string
		for _, s := range e.Texts {
			texts = append(texts, string(e.TextBytes(nil, s)))
		}
		if want := []string{"the AMBER code", "AMBER", "BLOCKED"}; !slices.Equal(texts, want) {
			t.Errorf("%s: the texts are %q, want %q", framing, texts, want)
		}
		for piece := range e.Output() {
			t.Errorf("%s: %q is output", framing, piece)
		}
		if e.Commits || r.HasContent {
			t.Errorf("%s: the trace commits: %t, and is content: %t", framing, e.Commits, r.HasContent)
		}
		out, err := e.Redact(find(&e.Content, "AMBER", "#"), 0)
		if err != nil {
			t.Fatal(err)
		}
		if framing == FramingEvents {
			out = decodeEvents(t, out)
		}
		if bytes.Contains(out, []byte("AMBER")) || !bytes.Contains(out, []byte(`["the # code"]`)) || !bytes.Contains(out, []byte(`"match":"#"`)) {
			t.Errorf("%s: with the word taken out the client gets %s", framing, out)
		}
	}
	read(FramingEvents, frameOf(t, FramingEvents, chunkOf(`{"type":"message_stop",`+trace+`}`)))
	read(FramingNone, []byte(`{"type":"message","content":[],"stop_reason":"end_turn",`+trace+`}`))
}

// TestInvokeOtherMessages: a message of a stream of InvokeModel that has another name than its
// chunks says nothing of the answer that the Node knows. The client gets it, and a detector
// what is in it.
func TestInvokeOtherMessages(t *testing.T) {
	for payload, want := range map[string][]string{
		`initial-response {}`: nil,
		`contentBlockDelta {"contentBlockIndex":0,"delta":{"text":"a b"}}`:                              {"a b"},
		`message_delta {"type":"message_delta","delta":{"stop_reason":"end_turn"}}`:                     {"message_delta", "end_turn"},
		`chunkSummary {"bytes":"` + base64.StdEncoding.EncodeToString([]byte(`{"type":"ping"}`)) + `"}`: {"eyJ0eXBlIjoicGluZyJ9"},
	} {
		r := NewReader(invokeStream(), FramingEvents, AnswerOptions{Runs: true})
		e, err := r.Read(frameOf(t, FramingEvents, payload))
		if err != nil {
			t.Errorf("%s: %v", payload, err)
			continue
		}
		var texts []string
		for _, s := range e.Texts {
			texts = append(texts, string(e.TextBytes(nil, s)))
		}
		if !slices.Equal(texts, want) {
			t.Errorf("%s: the texts are %q, want %q", payload, texts, want)
		}
		if e.Commits || r.HasContent || r.Complete() {
			t.Errorf("%s: it commits: %t, and the answer is %+v", payload, e.Commits, r.Outcome)
		}
	}
}

// TestLonger: a frame gets no longer than an Event says of a longer text, and in a chunk that
// is a third more than in any other frame.
func TestLonger(t *testing.T) {
	text := func(n int) string {
		return `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"` + strings.Repeat("a", n) + `"}}`
	}
	for _, f := range []Format{messagesStream(), invokeStream()} {
		framing := f.Framing("")
		frame := func(n int) []byte {
			if f.API == APIInvoke {
				return frameOf(t, framing, chunkOf(text(n)))
			}
			return frameOf(t, framing, text(n))
		}
		e, err := NewReader(f, framing, AnswerOptions{}).Read(frame(1))
		if err != nil {
			t.Fatal(err)
		}
		if e.Longer(0) != 0 {
			t.Errorf("%s: with the same text the frame gets %d bytes longer", f.API, e.Longer(0))
		}
		for _, n := range []int{1, 2, 3, 4, 100, 10_000} {
			grown := len(frame(1+n)) - len(frame(1))
			if most := e.Longer(n); grown > most || most > n+n/3+4 {
				t.Errorf("%s: %d bytes more make the frame %d longer, and Longer says %d", f.API, n, grown, most)
			}
		}
	}
	// A late piece is a text in an event of its own.
	r := NewReader(invokeStream(), FramingEvents, AnswerOptions{Runs: true})
	var e *Event
	for _, event := range []string{text(1), `{"type":"content_block_stop","index":0}`} {
		var err error
		if e, err = r.Read(frameOf(t, FramingEvents, chunkOf(event))); err != nil {
			t.Fatal(err)
		}
	}
	run := slices.Collect(e.Ends())[0]
	with := []byte(strings.Repeat("a\n", 10_000))
	late, err := e.Late(run, with, int64(5*jsonval.EscapedLen(with)+8<<10))
	if err != nil {
		t.Fatalf("with the bound that Late documents: %v", err)
	}
	out, err := late.Bytes()
	if err != nil || len(out) > e.Longer(jsonval.EscapedLen(with))+lateHeaders+1<<8 {
		t.Errorf("a late frame of %d bytes, %v, and Longer says %d", len(out), err, e.Longer(jsonval.EscapedLen(with)))
	}
}

// TestInvokeLimits: a frame over limits.maxChunkBytes ends the stream whatever is in it, and
// one with an event that takes more than its budget ends it too, before the event is read.
func TestInvokeLimits(t *testing.T) {
	frame := frameOf(t, FramingEvents, chunkOf(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"`+strings.Repeat("a", 10_000)+`"}}`))
	for limit, fits := range map[int]bool{len(frame): true, len(frame) - 1: false} {
		f := NewFramer(FramingEvents, limit)
		for _, err := range f.Feed(frame) {
			if fits != (err == nil) || !fits && !errors.Is(err, ErrFrameTooLarge) {
				t.Errorf("a frame of %d bytes with a limit of %d: %v", len(frame), limit, err)
			}
		}
	}
	for cost, fits := range map[int64]bool{4 * int64(len(frame)): true, int64(len(frame)) / 2: false, 1: false} {
		e, err := NewReader(invokeStream(), FramingEvents, AnswerOptions{MaxCost: cost}).Read(frame)
		if fits != (err == nil) || !fits && (!errors.Is(err, jsonval.ErrTooLarge) || e != nil) {
			t.Errorf("with a budget of %d bytes: %+v, %v", cost, e, err)
		}
	}
}
