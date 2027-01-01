// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"bytes"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/testkit/aiclient"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// FuzzTranslatorResponses gives a client of the Responses API the answers of every dialect,
// whatever is in them. A client as strict as the state machines of the SDKs finds nothing
// wrong with the events, no event is longer than the bound, and the client has all the text
// that the provider has written for it, the same however the answer comes in, and from a
// stream the same as from one document, and from a Semantic Cache that has kept it. What it
// sends back of that in its next request the same candidate takes, with all of its
// reasoning. The memory for it is what the Translator has reserved.
func FuzzTranslatorResponses(f *testing.F) {
	type source struct {
		dialect v1alpha1.AIDialect
		framing Framing
		// body is the request.
		body string
	}
	var all []source
	// A character that a stream cuts in two, and halves that have no other one.
	halves := strings.NewReplacer(`\n`, `\ud83d`, `\ud83c\udf24`, `\udf24`, "\U0001f324", "\xf0\x9f", "Let me see.", "Let me \xf0\x9f")
	add := func(d v1alpha1.AIDialect, framing Framing, answer []byte) {
		fields := reasoned
		switch d {
		case v1alpha1.AIDialectGemini, v1alpha1.AIDialectMistral, v1alpha1.AIDialectOllama:
			fields += `,"include":["message.output_text.logprobs"]`
		default:
			// The others have no log probabilities.
		}
		if framing != FramingNone {
			fields += asStream
		}
		for _, answer := range []string{string(answer), halves.Replace(string(answer))} {
			f.Add(uint8(len(all)), uint16(100*len(all)), uint16(0), []byte(answer)) //nolint:gosec // a few dozen answers
		}
		all = append(all, source{d, framing, weather(fields)})
	}
	for _, fx := range responsesAnswers() {
		add(fx.dialect, fx.framing(), readTestdata(f, "answers", fx.file))
	}
	for _, a := range answers() {
		framing := answerOf(a.dialect, true).Framing("")
		body := "data: " + strings.Join(a.stream, "\n\ndata: ") + "\n\n"
		if framing == FramingEvents {
			body = "event " + strings.Join(a.stream, "\nevent ")
		}
		add(a.dialect, framing, []byte(body))
		add(a.dialect, FramingNone, []byte(a.document))
	}
	f.Fuzz(func(t *testing.T, which uint8, cut, most uint16, body []byte) {
		s := all[int(which)%len(all)]
		if s.framing == FramingEvents {
			events, err := tryEvents(body)
			if err != nil {
				return
			}
			body = events
		}
		frames := checkSplits(t, answerFixture{file: map[Framing]string{
			FramingNone: ".json", FramingSSE: ".sse", FramingEvents: ".events",
		}[s.framing]}, int(cut), body)
		format, o := responding(t, targetOf(s.dialect), s.body)
		o.MaxEvent = int64(most)
		got, tr := checkTranslation(t, format, s.framing, frames, o)
		first := checkResponder(t, got, tr)
		if first != nil && s.dialect != v1alpha1.AIDialectOpenAI {
			checkGoesBack(t, s.dialect, s.body, first)
			checkFromCache(t, got, format.Stream, first)
		}
		if s.framing != FramingNone || got.err != nil || len(frames) == 0 {
			return
		}
		format.Stream = true
		again, tr := checkTranslation(t, format, s.framing, frames, o)
		if second := checkResponder(t, again, tr); again.err == nil && s.dialect != v1alpha1.AIDialectOpenAI && !reflect.DeepEqual(first, second) {
			t.Fatalf("the document says\n%v, and the end of its stream\n%v", first, second)
		}
	})
}

// checkResponder reads what a client of the Responses API gets as such a client does, and
// returns the whole answer, or nil where it has no end.
func checkResponder(t *testing.T, got clientEvents, tr *Translator) map[string]any {
	t.Helper()
	c := aiclient.Reader{Odd: true}
	failed := got.err != nil
	for _, e := range got.events {
		failed = failed || e.Failure != nil
		if e.Hidden {
			continue
		}
		frame, err := e.Bytes()
		if err != nil {
			t.Fatal(err)
		}
		if most := tr.o.MaxEvent; most > 0 && tr.in.format.Stream && (!tr.passes() || tr.whole()) && int64(len(frame)) > most {
			t.Fatalf("an event of %d bytes is over the bound of %d: %q", len(frame), most, frame)
		}
		if !tr.passes() {
			c.Read(frame)
			continue
		}
		if !tr.whole() || !tr.in.format.Stream {
			if !bytes.Equal(frame, e.framed.frame) {
				t.Fatalf("the client gets %q for %q", frame, e.framed.frame)
			}
			continue
		}
		if _, data, ok := bytes.Cut(frame, []byte("\ndata: ")); !ok || !bytes.HasSuffix(data, []byte("}\n\n")) || bytes.ContainsAny(data[:len(data)-2], "\r\n") {
			t.Fatalf("%q is no event of one line", frame)
		}
	}
	if len(c.Wrong) > 0 {
		t.Fatalf("the client finds: %s", strings.Join(c.Wrong, "\n"))
	}
	switch {
	case tr.passes():
		return nil
	case !failed && tr.Outcome().Complete() != (c.Final != nil):
		t.Fatalf("the answer is complete: %v, and that of the client: %v", tr.Outcome().Complete(), c.Final != nil)
	case c.Final == nil || !got.whole:
		return c.Final
	}
	text := ""
	for _, item := range aiclient.List(c.Final, "output") {
		for _, part := range aiclient.List(item.(map[string]any), "content") {
			text += aiclient.String(part.(map[string]any), "text")
		}
	}
	if text != got.text {
		t.Fatalf("the client has the text %q, and the provider has written %q", text, got.text)
	}
	return c.Final
}

// checkFromCache has a Semantic Cache keep what a client has got of an answer, in a stream or not,
// and give it to two others, one of whom wants it in the other form: both have the same answer.
func checkFromCache(t *testing.T, got clientEvents, stream bool, answer map[string]any) {
	t.Helper()
	const room = 1 << 30
	f, body := responsesStream(), bytesOf(t, got.events)
	f.Stream = stream
	kept, err := assembled(f, f.Framing(""), body, max(len(body), 1), AssemblyOptions{MaxDocument: room, MaxFrame: room, MaxCost: room})
	if err != nil {
		if errors.Is(err, jsonval.ErrTooLarge) {
			return
		}
		t.Fatalf("a cache does not keep the answer: %v: %s", err, body)
	}
	for _, f.Stream = range []bool{false, true} {
		out, err := f.Replay(kept, ReplayOptions{MaxEvent: room, MaxCost: room}, nil)
		if err != nil {
			t.Fatalf("a cache has no answer: %v: %s", err, kept)
		}
		c := aiclient.Reader{Odd: true}
		for _, frame := range frames(t, f.Framing(""), out) {
			c.Read(frame)
		}
		if len(c.Wrong) > 0 || !reflect.DeepEqual(c.Final, answer) {
			t.Fatalf("from a cache the client has\n%v, want\n%v\n%s", c.Final, answer, strings.Join(c.Wrong, "\n"))
		}
	}
}

// checkGoesBack has the client go on behind the answer: with all of its items, a result for
// each call and one more question. The candidate that has made the answer takes that, unless
// the model has written what no request may have, and finds all of its reasoning in it.
func checkGoesBack(t *testing.T, d v1alpha1.AIDialect, body string, answer map[string]any) {
	t.Helper()
	r := requestOf(t, body)
	output := aiclient.List(answer, "output")
	r.say(output...)
	// A message of the model may not end with reasoning.
	ends := false
	for _, v := range output {
		item := v.(map[string]any)
		switch aiclient.String(item, "type") {
		case "reasoning":
			ends = true
		case "function_call":
			ends = false
			r.say(map[string]any{"type": "function_call_output", "call_id": item["call_id"], "output": "done"})
		default:
			for _, part := range aiclient.List(item, "content") {
				ends = ends && strings.TrimSpace(aiclient.String(part.(map[string]any), "text")+aiclient.String(part.(map[string]any), "refusal")) == ""
			}
		}
	}
	r.say(map[string]any{"role": "user", "content": "Thanks."})
	c, err := facadeCallOf(responsesPath, r.body(t), targetOf(d), nil)
	if err != nil {
		var refusal *Refusal
		if !errors.As(err, &refusal) && !errors.Is(err, jsonval.ErrTooLarge) {
			t.Fatalf("the next request is %v: %s", err, r.body(t))
		}
		return
	}
	if withheld := strings.Contains(string(c.Echo), `"input_transformations"`); withheld && !ends {
		t.Fatalf("the model does not get all of its reasoning: %s, from %s", c.Echo, r.body(t))
	}
}

// speech is an answer that a model gives block by block.
type speech struct {
	// stream and document are the same answer in both ways, and back is what the model has
	// to find of it in the next request, in the order of the blocks.
	stream   []string
	document string
	back     []string
}

// speak returns the answer of a model of the dialect d with one block for each letter of
// kinds: t is a text, e a blank one, w one with a character that a stream cuts in two, l one
// that ends with half a character, c a call, d a call without arguments, s one of a tool
// that the provider runs itself, h a thought with a signature, k one that ends with half a
// character, o one whose text the provider keeps to itself, u one without a signature and r
// one that is redacted. Gemini has other signatures: that of a call is d, that of a text r,
// and o is one in a part of its own.
func speak(d v1alpha1.AIDialect, kinds string) speech {
	switch d {
	case v1alpha1.AIDialectAnthropic:
		return speakMessages(kinds)
	case v1alpha1.AIDialectBedrock:
		return speakConverse(kinds)
	default:
		return speakGemini(kinds)
	}
}

// spokenText returns what a text of this kind, the block n, has: in two pieces of a stream,
// in a document, and as the model gets it back. A blank one it does not get.
func spokenText(kind rune, n string) (pieces [2]string, all, back string) {
	switch kind {
	case 'w':
		return [2]string{`w\ud83d`, `\ude80` + n}, `w\ud83d\ude80` + n, "w\U0001f680" + n
	case 'l':
		return [2]string{"l" + n, `\ud83d`}, "l" + n + `\ud83d`, "l" + n + "\ufffd"
	case 'e':
		return [2]string{" ", " "}, "  ", ""
	default:
		return [2]string{"t", n}, "t" + n, "t" + n
	}
}

func speakMessages(kinds string) (s speech) {
	var content []string
	for i, kind := range kinds {
		n := strconv.Itoa(i)
		// What the block starts with, what comes behind that, and all of it.
		start, block := "", ""
		var deltas []string
		switch kind {
		case 't', 'e', 'w', 'l':
			pieces, all, back := spokenText(kind, n)
			start, block = `{"type":"text","text":""}`, `{"type":"text","text":"`+all+`"}`
			for _, piece := range pieces {
				deltas = append(deltas, `{"type":"text_delta","text":"`+piece+`"}`)
			}
			if back != "" {
				s.back = append(s.back, `{"type":"text","text":"`+back+`"}`)
			}
		case 'c':
			start, block = `{"type":"tool_use","id":"c`+n+`","name":"f","input":{}}`, `{"type":"tool_use","id":"c`+n+`","name":"f","input":{"n":`+n+`}}`
			deltas = []string{`{"type":"input_json_delta","partial_json":""}`, `{"type":"input_json_delta","partial_json":"{\"n\""}`, `{"type":"input_json_delta","partial_json":":` + n + `}"}`}
			s.back = append(s.back, block)
		case 'd':
			start = `{"type":"tool_use","id":"c` + n + `","name":"g","input":{}}`
			block, s.back = start, append(s.back, start)
		case 's':
			start = `{"type":"server_tool_use","id":"s` + n + `","name":"web_search","input":{}}`
			block = start
		case 'h', 'o', 'u', 'k':
			text, sign := "h"+n, "sig"+n
			switch kind {
			case 'o':
				text = ""
			case 'u':
				sign = ""
			case 'k':
				text += "\xf0\x9f"
			}
			start, block = `{"type":"thinking","thinking":"","signature":""}`, `{"type":"thinking","thinking":"`+text+`","signature":"`+sign+`"}`
			if text != "" {
				deltas = append(deltas, `{"type":"thinking_delta","thinking":"`+text+`"}`)
			}
			if sign != "" {
				deltas = append(deltas, `{"type":"signature_delta","signature":"`+sign+`"}`)
				s.back = append(s.back, `{"type":"thinking","thinking":"","signature":"`+sign+`"}`)
			}
		default:
			start = `{"type":"redacted_thinking","data":"red` + n + `"}`
			block, s.back = start, append(s.back, start)
		}
		content = append(content, block)
		s.stream = append(s.stream, `{"type":"content_block_start","index":`+n+`,"content_block":`+start+`}`)
		for _, delta := range deltas {
			s.stream = append(s.stream, `{"type":"content_block_delta","index":`+n+`,"delta":`+delta+`}`)
		}
		s.stream = append(s.stream, `{"type":"content_block_stop","index":`+n+`}`)
	}
	s.stream = append(s.stream, `{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`, `{"type":"message_stop"}`)
	s.document = `{"content":[` + strings.Join(content, ",") + `],"stop_reason":"end_turn"}`
	return s
}

func speakConverse(kinds string) (s speech) {
	var content []string
	for i, kind := range kinds {
		n := strconv.Itoa(i)
		block := ""
		var events []string
		delta := func(what string) {
			events = append(events, `contentBlockDelta {"contentBlockIndex":`+n+`,"delta":`+what+`}`)
		}
		switch kind {
		case 't', 'e', 'w', 'l':
			pieces, all, back := spokenText(kind, n)
			block = `{"text":"` + all + `"}`
			for _, piece := range pieces {
				delta(`{"text":"` + piece + `"}`)
			}
			if back != "" {
				s.back = append(s.back, `{"text":"`+back+`"}`)
			}
		case 'c', 'd', 's':
			name, input := "f", `{"n":`+n+`}`
			if kind != 'c' {
				name, input = "g", "{}"
			}
			use := `"toolUseId":"c` + n + `","name":"` + name + `"`
			if kind == 's' {
				use += `,"type":"server_tool_use"`
			}
			block = `{"toolUse":{` + use + `,"input":` + input + `}}`
			events = append(events, `contentBlockStart {"contentBlockIndex":`+n+`,"start":{"toolUse":{`+use+`}}}`)
			if kind == 'c' {
				delta(`{"toolUse":{"input":"{\"n\""}}`)
				delta(`{"toolUse":{"input":":` + n + `}"}}`)
			}
			if kind != 's' {
				s.back = append(s.back, block)
			}
		case 'h', 'o', 'u', 'k':
			text, sign := "h"+n, `,"signature":"sig`+n+`"`
			switch kind {
			case 'o':
				text = ""
			case 'u':
				sign = ""
			case 'k':
				text += "\xf0\x9f"
			}
			block = `{"reasoningContent":{"reasoningText":{"text":"` + text + `"` + sign + `}}}`
			if text != "" {
				delta(`{"reasoningContent":{"text":"` + text + `"}}`)
			}
			if sign != "" {
				delta(`{"reasoningContent":{` + sign[1:] + `}}`)
				s.back = append(s.back, strings.ReplaceAll(block, "\xf0\x9f", "??"))
			}
		default:
			block = `{"reasoningContent":{"redactedContent":"red` + n + `"}}`
			delta(block[len(`{"reasoningContent":`) : len(block)-1])
			events[len(events)-1] = `contentBlockDelta {"contentBlockIndex":` + n + `,"delta":` + block + `}`
			s.back = append(s.back, block)
		}
		content = append(content, block)
		s.stream = append(append(s.stream, events...), `contentBlockStop {"contentBlockIndex":`+n+`}`)
	}
	s.stream = append(s.stream, `messageStop {"stopReason":"end_turn"}`, `metadata {}`)
	s.document = `{"output":{"message":{"role":"assistant","content":[` + strings.Join(content, ",") + `]}},"stopReason":"end_turn"}`
	return s
}

func speakGemini(kinds string) (s speech) {
	var parts []string
	for i, kind := range kinds {
		n := strconv.Itoa(i)
		part, back := "", true
		switch kind {
		case 'w', 'l':
			pieces, all, whole := spokenText(kind, n)
			for _, piece := range pieces {
				s.stream = append(s.stream, `{"candidates":[{"content":{"role":"model","parts":[{"text":"`+piece+`"}]}}]}`)
			}
			parts, s.back = append(parts, `{"text":"`+all+`"}`), append(s.back, `{"text":"`+whole+`"}`)
			continue
		case 't':
			part = `{"text":"t` + n + `"}`
		case 'e':
			part = `{"text":"  "}`
		case 'c':
			part = `{"functionCall":{"id":"c` + n + `","name":"f","args":{"n":` + n + `}}}`
		case 'd':
			part = `{"functionCall":{"id":"c` + n + `","name":"g","args":{}},"thoughtSignature":"sig` + n + `"}`
		case 's':
			part, back = `{"toolCall":{"toolType":"GOOGLE_SEARCH","args":{},"id":"s`+n+`"}}`, false
		case 'o':
			part = `{"text":"","thoughtSignature":"sig` + n + `"}`
		case 'r':
			part = `{"text":"r` + n + `","thoughtSignature":"sig` + n + `"}`
		default:
			part, back = `{"text":"h`+n+`","thought":true}`, false
		}
		if parts = append(parts, part); back {
			s.back = append(s.back, part)
		}
		s.stream = append(s.stream, `{"candidates":[{"content":{"role":"model","parts":[`+part+`]}}]}`)
	}
	s.stream = append(s.stream, `{"candidates":[{"finishReason":"STOP"}]}`)
	s.document = `{"candidates":[{"content":{"role":"model","parts":[` + strings.Join(parts, ",") + `]},"finishReason":"STOP"}]}`
	return s
}

// FuzzReasoningGoesBack has a model that signs its reasoning answer with blocks of any kind
// in any order. However the answer comes in, the client gets the same of it, and sends back
// with its next question what it has got: the model finds there each block that it can read
// again, in the order in which it has written them, and its thoughts unless they are the end
// of the answer, where no message may have them.
func FuzzReasoningGoesBack(f *testing.F) {
	const letters = "tewlcdshkour"
	var seeds []string
	for _, a := range "tchre" {
		seeds = append(seeds, string(a))
		for _, b := range "tchre" {
			seeds = append(seeds, string(a)+string(b))
			for _, c := range "tchre" {
				seeds = append(seeds, string(a)+string(b)+string(c))
			}
		}
	}
	for _, kinds := range append(seeds, "", "hthchdt", "hrhtu", "hsthec", "odotrtdc", "uthsct", "ohrtdehtc", "hthhh", "khlhwht", "lwlckt") {
		for which := range thinkers() {
			f.Add(uint8(which), kinds)
		}
	}
	f.Fuzz(func(t *testing.T, which uint8, kinds string) {
		if len(kinds) > 64 || strings.Trim(kinds, letters) != "" {
			return
		}
		d := thinkers()[int(which)%len(thinkers())]
		s := speak(d, kinds)
		want, gemini := s.back, d == v1alpha1.AIDialectGemini
		thought := func(block string) bool { return strings.Contains(block, "sig") || strings.Contains(block, "red") }
		if !gemini && len(want) > 0 && thought(want[len(want)-1]) {
			want = slices.DeleteFunc(slices.Clone(want), thought)
		}
		to, first := targetOf(d), []any(nil)
		for _, way := range []string{"a document", "a document as a stream", "a stream"} {
			name := string(d) + ", " + kinds + ", " + way
			fields, payloads := reasoned+asStream, []string{s.document}
			framing := FramingNone
			switch way {
			case "a document":
				fields = reasoned
			case "a stream":
				framing, payloads = answerOf(d, true).Framing(""), s.stream
			}
			r := requestOf(t, weather(fields))
			format, o := responding(t, to, r.body(t))
			events, _ := translation(t, format, framing, o, payloads...)
			c := readEvents(t, events)
			c.Check(t, name)
			switch output := aiclient.List(c.Final, "output"); {
			case way == "a document":
				first = output
			case !reflect.DeepEqual(output, first):
				t.Fatalf("%s: the client has\n%v, want\n%v", name, output, first)
			}
			r.goesOn(t, name, events)
			r.say(map[string]any{"role": "user", "content": "Thanks."})
			call, err := facadeCallOf(responsesPath, r.body(t), to, nil)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			got := ""
			if turn := turnOf(t, call, 1); strings.Contains(turn, `"role":"assistant"`) || strings.Contains(turn, `"role":"model"`) {
				got = turn
			}
			checkSpoken(t, name, got, want, gemini)
		}
	})
}

// checkSpoken compares what the model gets back of its answer, one message, with the blocks
// that it has to have. With joined two texts of it may be one, for a part of Gemini is what
// of a text has come at once.
func checkSpoken(t *testing.T, name, got string, want []string, joined bool) {
	t.Helper()
	_, list, _ := strings.Cut(got, `":[`)
	list = strings.TrimSuffix(list, "]}")
	if all := strings.Join(want, ","); !joined {
		if list != all {
			t.Fatalf("%s: the model gets back\n%s, want\n%s", name, list, all)
		}
		return
	}
	plain := func(list string) string {
		// What a part says, then its signature.
		out := ""
		for _, v := range aiclient.List(requestOf(t, `{"parts":[`+list+`]}`), "parts") {
			part := v.(map[string]any)
			out += aiclient.String(part, "text")
			if call, ok := part["functionCall"].(map[string]any); ok {
				out += fmt.Sprintf("{%v %v}", call["id"], call["args"])
			}
			if sign := aiclient.String(part, "thoughtSignature"); sign != "" {
				out += "<" + sign + ">"
			}
		}
		return out
	}
	if a, b := plain(list), plain(strings.Join(want, ",")); a != b {
		t.Fatalf("%s: the model gets back\n%s, want\n%s", name, a, b)
	}
}
