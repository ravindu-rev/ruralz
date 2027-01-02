// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/testkit/aiclient"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// bytesOf returns what the events give the client.
func bytesOf(tb testing.TB, events []*Event) []byte {
	tb.Helper()
	var all []byte
	for _, e := range events {
		out, err := e.Bytes()
		if err != nil {
			tb.Fatal(err)
		}
		if !e.Hidden {
			all = append(all, out...)
		}
	}
	return all
}

// TestResponsesPassOpenAI: what a provider of dialect openai gives a client of the
// Responses API passes byte for byte, wherever the stream breaks off. Nothing is put behind
// it, for its last event says that it ends, and nothing that comes behind that passes.
func TestResponsesPassOpenAI(t *testing.T) {
	openai := targetOf(v1alpha1.AIDialectOpenAI)
	f, o := responding(t, openai, weather(asStream))
	if len(o.Echo) > 0 {
		t.Errorf("for a provider that gets the client's own body the Node has the echo %s", o.Echo)
	}
	// Its events have the bound of the Framer alone.
	o.MaxEvent = 1
	for _, file := range []string{"openai-responses.sse", "openai-responses-tools.sse"} {
		all := frames(t, FramingSSE, readTestdata(t, "answers", file))
		for n := range len(all) + 1 {
			sent := bytes.Join(all[:n], nil)
			events, tr := frameByFrame(t, f, FramingSSE, sent, o)
			if got := bytesOf(t, events); !bytes.Equal(got, sent) {
				t.Fatalf("%s: of %d events the client gets\n%s, want\n%s", file, n, got, sent)
			}
			if got, want := tr.Outcome().Complete(), n == len(all); got != want {
				t.Errorf("%s: behind %d of %d events the answer is complete: %v", file, n, len(all), got)
			}
		}
		whole := bytes.Join(all, nil)
		events, _ := frameByFrame(t, f, FramingSSE, slices.Concat(whole, all[0], []byte("data: [DONE]\n\n")), o)
		if got := bytesOf(t, events); !bytes.Equal(got, whole) {
			t.Errorf("%s: behind its end the client gets %s", file, got[min(len(whole), len(got)):])
		}
	}
	f, o = responding(t, openai, weather(""))
	document := readTestdata(t, "answers", "openai-responses.json")
	if events, _ := translation(t, f, FramingNone, o, string(document)); !bytes.Equal(bytesOf(t, events), document) {
		t.Errorf("a document: the client gets %s", bytesOf(t, events))
	}
}

// TestResponsesReplay: a document of OpenAI that answers a request for a stream becomes the
// stream that Format.Replay makes of it, within the bound of an event, and every event of an
// answer that has content commits.
func TestResponsesReplay(t *testing.T) {
	f, o := responding(t, targetOf(v1alpha1.AIDialectOpenAI), weather(asStream))
	for file, commits := range map[string]bool{"openai-responses.json": true, "openai-responses-filtered.json": false} {
		document := string(readTestdata(t, "answers", file))
		want, err := f.Replay([]byte(document), ReplayOptions{MaxEvent: 1 << 20, MaxCost: 1 << 24}, nil)
		if err != nil {
			t.Fatal(err)
		}
		longest := 0
		o.MaxEvent = 1 << 20
		events, tr := translation(t, f, FramingNone, o, document)
		for _, e := range events {
			if longest = max(longest, len(e.framed.frame)); e.Commits != commits {
				t.Errorf("%s: %s commits: %v", file, e.framed.frame, e.Commits)
			}
		}
		if got := bytesOf(t, events); !bytes.Equal(got, want) {
			t.Errorf("%s: the client gets\n%s, want\n%s", file, got, want)
		}
		if !tr.Outcome().Complete() {
			t.Errorf("%s: the answer is not complete", file)
		}
		for _, more := range []int{0, -1} {
			o.MaxEvent = int64(longest + more)
			events, err := NewTranslator(f, FramingNone, o).Read([]byte(document))
			if over := more < 0; over != errors.Is(err, ErrFrameTooLarge) || over != (len(events) == 0) {
				t.Errorf("%s: with %d bytes for an event of %d: %d events, %v", file, o.MaxEvent, longest, len(events), err)
			}
		}
	}
	// What is no answer makes no stream.
	for _, document := range []string{`{}`, `{"object":"response"}`, `{"output":7,"status":"completed"}`} {
		if events, err := NewTranslator(f, FramingNone, o).Read([]byte(document)); err == nil || len(events) > 0 {
			t.Errorf("for %s the client gets %d events, %v", document, len(events), err)
		}
	}
}

// TestResponsesKeptForOthers: what a Semantic Cache keeps of a translated answer, be that a
// stream or a document, gives each client that gets it later the same answer, in either form.
func TestResponsesKeptForOthers(t *testing.T) {
	stream := responsesStream()
	document := stream
	document.Stream = false
	o := AssemblyOptions{MaxDocument: 64 << 10, MaxFrame: 1 << 20, MaxCost: 1 << 22}
	for _, a := range answers() {
		to := targetOf(a.dialect)
		for name, c := range map[string]struct {
			format  Format
			framing Framing
			events  []*Event
		}{
			"a stream":               {stream, FramingSSE, respondTo(t, to, weather(reasoned+asStream), a.stream...)},
			"a document as a stream": {stream, FramingSSE, respondWith(t, to, weather(reasoned+asStream), a.document)},
			"a document":             {document, FramingNone, respondWith(t, to, weather(reasoned), a.document)},
		} {
			name = string(a.dialect) + ", " + name
			want := readEvents(t, c.events)
			kept, err := assembled(c.format, c.framing, bytesOf(t, c.events), 1000, o)
			if err != nil {
				t.Errorf("%s: a cache keeps nothing of it: %v", name, err)
				continue
			}
			for _, f := range []Format{document, stream} {
				out, err := f.Replay(kept, ReplayOptions{MaxEvent: 1 << 20, MaxCost: 1 << 22}, nil)
				if err != nil {
					t.Errorf("%s: the next client gets %v", name, err)
					continue
				}
				r := &aiclient.Reader{}
				for _, frame := range frames(t, f.Framing(""), out) {
					r.Read(frame)
				}
				r.Check(t, name+", again")
				if !reflect.DeepEqual(r.Final, want.Final) || !slices.Equal(linesOf(r), linesOf(want)) {
					t.Errorf("%s: the next client has\n\t%s\nwant\n\t%s", name, strings.Join(linesOf(r), "\n\t"), strings.Join(linesOf(want), "\n\t"))
				}
			}
		}
	}
}

// TestResponsesTags: the IDs that OpenAI gives to what it may keep have the tag of the caller
// in every event, also where a document becomes a stream, and so has one that the answer
// repeats from the input if the request has named it. What the Node translates names nothing
// that is stored, so nothing asks for a tag.
func TestResponsesTags(t *testing.T) {
	openai := targetOf(v1alpha1.AIDialectOpenAI)
	ids := regexp.MustCompile(`"(?:id|item_id)":\s*"((?:resp|msg|rs|fc|ws)_[^"]*)"`)
	for name, c := range map[string]struct{ fields, file string }{
		"a stream":               {asStream, "openai-responses.sse"},
		"a document":             {"", "openai-responses.json"},
		"a document as a stream": {asStream, "openai-responses.json"},
	} {
		f, o := responding(t, openai, weather(c.fields))
		o.Tag = tagOf
		framing := FramingNone
		if strings.HasSuffix(c.file, ".sse") {
			framing = FramingSSE
		}
		// That of the reasoning in the input which the fixture says was left out.
		const withheld = "rs_0"
		for _, named := range [][]string{nil, {"rs_9", withheld}} {
			o.StoredIDs = named
			events, _ := frameByFrame(t, f, framing, readTestdata(t, "answers", c.file), o)
			found := ids.FindAllStringSubmatch(string(bytesOf(t, events)), -1)
			if len(found) < 4 {
				t.Errorf("%s: %d events have %d IDs", name, len(events), len(found))
			}
			for _, id := range found {
				bare, _, tagged := strings.Cut(id[1], "~")
				if want := bare != withheld || named != nil; tagged != want || tagged && id[1] != bare+tagOf(bare) {
					t.Errorf("%s: the client gets the ID %s, and the request has named %q", name, id[1], named)
				}
			}
		}
	}
	for _, a := range answers() {
		for _, fields := range []string{"", asStream} {
			f, o := responding(t, targetOf(a.dialect), weather(reasoned+fields))
			o.Tag = func(id string) string {
				t.Errorf("%s: the ID %q wants a tag", a.dialect, id)
				return ""
			}
			translation(t, f, FramingNone, o, a.document)
			if fields != "" {
				translation(t, f, f.Framing(""), o, a.stream...)
			}
		}
	}
}

// TestResponsesRedact: a detector reads all that a client of the Responses API gets of what
// the model wrote, each time that it comes, and what it puts in the place of that makes an
// answer that an SDK still reads as one.
func TestResponsesRedact(t *testing.T) {
	for _, a := range answers() {
		for name, c := range map[string]struct {
			fields   string
			framing  Framing
			payloads []string
		}{
			"a stream":               {reasoned + asStream, answerOf(a.dialect, true).Framing(""), a.stream},
			"a document":             {reasoned, FramingNone, []string{a.document}},
			"a document as a stream": {reasoned + asStream, FramingNone, []string{a.document}},
		} {
			name = string(a.dialect) + ", " + name
			f, o := responding(t, targetOf(a.dialect), weather(c.fields))
			events, _ := translation(t, f, c.framing, o, c.payloads...)
			before := readEvents(t, events)
			before.Check(t, name)
			r := &aiclient.Reader{}
			for _, e := range events {
				if e.Hidden {
					continue
				}
				var all []Replacement
				for word, with := range map[string]string{"Porto": "[CITY]", "days": "#", "get_time": "g", "Let me": "L"} {
					all = append(all, find(&e.Content, word, with)...)
				}
				out, err := e.Redact(all, 0)
				if err != nil {
					t.Fatal(err)
				}
				r.Read(out)
			}
			r.Check(t, name)
			var want []string
			for _, line := range linesOf(before) {
				want = append(want, strings.NewReplacer("Porto", "[CITY]", "days", "#", " get_time ", " g ", "Let me", "L").Replace(line))
			}
			if got := linesOf(r); !slices.Equal(got, want) || slices.Equal(got, linesOf(before)) {
				t.Errorf("%s: the client has\n\t%s\nwant\n\t%s", name, strings.Join(got, "\n\t"), strings.Join(want, "\n\t"))
			}
		}
	}
}

// TestResponsesManyParts: an item has room for so many parts that no event is about another
// one than it says, and what a provider gives beyond that is in the next item.
func TestResponsesManyParts(t *testing.T) {
	const n = 2*summaryBlock + 7
	var content []string
	for i := range n {
		content = append(content, fmt.Sprintf(`{"type":"text","text":"%d"}`, i))
	}
	document := `{"content":[` + strings.Join(content, ",") + `],"stop_reason":"end_turn"}`
	for _, fields := range []string{"", asStream} {
		r := readEvents(t, respondWith(t, targetOf(v1alpha1.AIDialectAnthropic), weather(fields), document))
		r.Check(t, "many parts"+fields)
		var sizes []int
		next := 0
		for _, item := range aiclient.List(r.Final, "output") {
			parts := aiclient.List(item.(map[string]any), "content")
			sizes = append(sizes, len(parts))
			for _, p := range parts {
				if text := aiclient.String(p.(map[string]any), "text"); text != fmt.Sprint(next) {
					t.Fatalf("part %d has the text %s", next, text)
				}
				next++
			}
		}
		if want := []int{summaryBlock, summaryBlock, 7}; !slices.Equal(sizes, want) {
			t.Errorf("the items have %v parts, want %v", sizes, want)
		}
	}
}

// TestResponsesMaxEvent: no event of a stream is longer than TranslatorOptions.MaxEvent. The
// last one has the whole answer, so one that is too long for it fails as soon as that is
// certain. A document has no such bound.
func TestResponsesMaxEvent(t *testing.T) {
	for _, a := range answers() {
		to := targetOf(a.dialect)
		for name, payloads := range map[string][]string{"a stream": a.stream, "a document as a stream": {a.document}} {
			f, o := responding(t, to, weather(reasoned+asStream))
			framing := f.Framing("")
			if len(payloads) == 1 {
				framing = FramingNone
			}
			name = string(a.dialect) + ", " + name
			all, _ := translation(t, f, framing, o, payloads...)
			longest := int64(0)
			for _, e := range all {
				longest = max(longest, int64(len(e.framed.frame)))
			}
			o.MaxEvent = longest
			if again, _ := translation(t, f, framing, o, payloads...); !bytes.Equal(bytesOf(t, again), bytesOf(t, all)) {
				t.Errorf("%s: with %d bytes for an event the client gets another answer", name, longest)
			}
			for limit := longest - 1; limit > 0; limit -= 1 + longest/20 {
				o.MaxEvent = limit
				tr := NewTranslator(f, framing, o)
				var err error
				for i := 0; i <= len(payloads) && err == nil; i++ {
					var events []*Event
					if i < len(payloads) {
						events, err = tr.Read(frameOf(t, framing, payloads[i]))
					} else {
						events, err = tr.Close()
					}
					for _, e := range events {
						if n := int64(len(e.framed.frame)); n > limit || err != nil {
							t.Errorf("%s: with %d bytes for an event there is one of %d, %v", name, limit, n, err)
						}
					}
				}
				var size *SizeError
				if !errors.Is(err, ErrFrameTooLarge) || errors.As(err, &size) {
					t.Errorf("%s: with %d of %d bytes for an event: %v, want %v", name, limit, longest, err, ErrFrameTooLarge)
				}
				if events, err := tr.Close(); len(events) > 0 || err != nil {
					t.Errorf("%s: behind that the client gets %d events, %v", name, len(events), err)
				}
			}
		}
		f, o := responding(t, to, weather(reasoned))
		o.MaxEvent = 1
		checkResponse(t, string(a.dialect)+", a document", respondWith(t, to, weather(reasoned), a.document),
			linesOf(readEvents(t, func() []*Event { events, _ := translation(t, f, FramingNone, o, a.document); return events }()))...)
	}
	// Each event of this stream is short, and the answer is not.
	f, o := responding(t, targetOf(v1alpha1.AIDialectAnthropic), weather(asStream))
	o.MaxEvent = 8 << 10
	tr := NewTranslator(f, FramingSSE, o)
	var err error
	given := 0
	for err == nil && given < 100 {
		if _, err = tr.Read(frameOf(t, FramingSSE, `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"`+strings.Repeat("a", 1<<10)+`"}}`)); err == nil {
			given++
		}
	}
	if most := (8<<10 - len(o.Echo)) >> 10; !errors.Is(err, ErrFrameTooLarge) || given > most || given < most-1 {
		t.Errorf("an answer of 1 KiB at a time fails behind %d, want %d: %v", given, most, err)
	}
}

// TestResponsesProblem: the event with which the Node ends a stream of the Responses API has
// the number behind that of the last event that the client has got, whoever has made that.
func TestResponsesProblem(t *testing.T) {
	p := problemOf("RZ-AI-009", http.StatusBadGateway, "")
	openai := targetOf(v1alpha1.AIDialectOpenAI)
	check := func(name string, tr *Translator, want int64) {
		t.Helper()
		fresh := NewReader(responsesStream(), FramingSSE, AnswerOptions{})
		if want > 0 {
			fresh.Sent(&Event{sequence: want - 1})
		}
		if got, want := string(tr.Problem(p)), string(fresh.Problem(p)); got != want {
			t.Errorf("%s: the frame is\n%s, want\n%s", name, got, want)
		}
	}
	for _, a := range answers() {
		f, o := responding(t, targetOf(a.dialect), weather(reasoned+asStream))
		for framing, payloads := range map[Framing][]string{f.Framing(""): a.stream, FramingNone: {a.document}} {
			name := fmt.Sprintf("%s, %s", a.dialect, framing)
			tr := NewTranslator(f, framing, o)
			check(name+", at the start", tr, 0)
			next := int64(0)
			for _, payload := range payloads {
				events, err := tr.Read(frameOf(t, framing, payload))
				if err != nil {
					t.Fatal(err)
				}
				for _, e := range events {
					if e.Hidden {
						continue
					}
					// Nobody has sent it yet.
					check(name, tr, next)
					tr.Sent(e)
					next++
					check(name, tr, next)
				}
			}
			if next < 10 {
				t.Errorf("%s: there are %d events", name, next)
			}
		}
		f, o = responding(t, targetOf(a.dialect), weather(reasoned))
		tr := NewTranslator(f, FramingNone, o)
		if got := tr.Problem(p); got != nil {
			t.Errorf("%s: behind a document stands %s", a.dialect, got)
		}
	}
	// The numbers of OpenAI are its own, and those of a document that becomes a stream are
	// the Node's.
	f, o := responding(t, openai, weather(asStream))
	tr := NewTranslator(f, FramingSSE, o)
	check("openai, at the start", tr, 0)
	for _, number := range []int64{4, 9} {
		events, err := tr.Read(frameOf(t, FramingSSE, fmt.Sprintf(`{"type":"response.output_text.delta","sequence_number":%d,"item_id":"m","output_index":0,"content_index":0,"delta":"a"}`, number)))
		if err != nil || len(events) != 1 {
			t.Fatalf("%d events, %v", len(events), err)
		}
		tr.Sent(events[0])
		check("openai", tr, number+1)
	}
	tr = NewTranslator(f, FramingNone, o)
	events, err := tr.Read(readTestdata(t, "answers", "openai-responses.json"))
	if err != nil {
		t.Fatal(err)
	}
	for i, e := range events {
		tr.Sent(e)
		check("a document of openai as a stream", tr, int64(i+1))
	}
}

// TestResponsesRuns: what a Policy has held back of a text goes out in front of the event
// that ends it, with the place of that and its number, and an event that a Policy has
// written anew reads as what it says.
func TestResponsesRuns(t *testing.T) {
	a := answeringOf(v1alpha1.AIDialectAnthropic)
	f, o := responding(t, targetOf(a.dialect), weather(reasoned+asStream))
	o.Runs = true
	tr := NewTranslator(f, FramingSSE, o)
	var got []string
	again := false
	for _, payload := range a.stream {
		events, err := tr.Read(frameOf(t, FramingSSE, payload))
		if err != nil {
			t.Fatal(err)
		}
		for i, e := range events {
			for run := range e.Ends() {
				late, err := e.Late(run, []byte("x"), 1<<16)
				if err != nil {
					t.Fatal(err)
				}
				out, err := late.Bytes()
				if err != nil {
					t.Fatal(err)
				}
				x := index(t, e.Body)
				number, place := x.Raw(x.Get(0, "sequence_number")), x.Text(x.Get(0, "item_id"))
				if !bytes.Contains(out, []byte(`"sequence_number":`+string(number)+`,"item_id":"`+place+`"`)) {
					t.Errorf("in front of %s goes %s", e.Body, out)
				}
				got = append(got, run.Kind.String()+" "+x.Text(x.Get(0, "type")))
			}
			if out := e.framed.frame; i == len(events)-1 && bytes.Contains(out, []byte(`"delta":"Let me see."`)) {
				other, err := tr.Again(bytes.Replace(out, []byte("Let me see."), []byte("Well."), 1), 1<<20)
				if err != nil || len(other) != 1 || !other[0].Commits || string(other[0].TextBytes(nil, other[0].Texts[len(other[0].Texts)-1])) != "Well." {
					t.Errorf("an event that is written anew reads as %d, %v", len(other), err)
				}
				again = true
			}
		}
	}
	want := []string{
		"reasoning response.reasoning_summary_text.done", "text response.output_text.done", "text response.output_text.done",
		"tool call response.function_call_arguments.done", "tool call response.function_call_arguments.done",
	}
	if !slices.Equal(got, want) || !again {
		t.Errorf("the runs end as %q, want %q", got, want)
	}
}

// inResponses returns the answers of replies for a client of the Responses API, with the
// options of the Node for each, those alone that the façade translates.
func inResponses(tb testing.TB, replies []longReply) (out []longReply, options []TranslatorOptions) {
	tb.Helper()
	for _, c := range replies {
		if c.format.Dialect == v1alpha1.AIDialectOpenAI {
			continue
		}
		fields := reasoned
		switch c.format.Dialect {
		case v1alpha1.AIDialectAnthropic, v1alpha1.AIDialectBedrock:
			// They have no log probabilities.
		default:
			fields += `,"include":["message.output_text.logprobs"]`
		}
		if c.format.Stream {
			fields += asStream
		}
		f, o := responding(tb, targetOf(c.format.Dialect), weather(fields))
		c.format = f
		out, options = append(out, c), append(options, o)
	}
	return out, options
}

// shortReplies returns the answers of every dialect, each in the three ways in which it may
// come.
func shortReplies() []longReply {
	var all []longReply
	for _, a := range answers() {
		stream := answerOf(a.dialect, true)
		all = append(all,
			longReply{string(a.dialect) + ", a stream", stream, stream.Framing(""), a.stream},
			longReply{string(a.dialect) + ", a document", answerOf(a.dialect, false), FramingNone, []string{a.document}},
			longReply{string(a.dialect) + ", a document as a stream", stream, FramingNone, []string{a.document}},
		)
	}
	return all
}

// TestResponsesTakeWhatTheySay: a Translator has all memory reserved that it takes for a
// client of the Responses API, whatever the answer holds, before it takes that, and Kept says
// what of it stays in use behind a frame.
func TestResponsesTakeWhatTheySay(t *testing.T) {
	replies, options := inResponses(t, append(shortReplies(), longReplies(maxEntries/2)...))
	for i, c := range replies {
		t.Run(c.name, func(t *testing.T) {
			all := make([][]byte, 0, len(c.frames)+1)
			for _, p := range c.frames {
				all = append(all, frameOf(t, c.framing, p))
			}
			all = append(all, nil)
			tr := NewTranslator(c.format, c.framing, options[i])
			for _, frame := range all {
				if _, _, err := translateCounted(t, tr, frame); err != nil {
					t.Fatal(err)
				}
			}
			// The frame at which there is no memory left is the last one, and nothing is
			// taken beyond what there was.
			for n := range all {
				var most int64
				for _, part := range []int64{0, 2, 1} {
					tr := NewTranslator(c.format, c.framing, options[i])
					for _, frame := range all[:n] {
						if _, err := tr.Read(frame); err != nil {
							t.Fatal(err)
						}
					}
					some := ledger{most: 1 << 40}
					if part > 0 {
						some.most = most/part - 1
					}
					var err error
					took := allocated(func() {
						if all[n] == nil {
							_, err = tr.CloseWith(some.reserve)
						} else {
							_, err = tr.ReadWith(all[n], some.reserve)
						}
					})
					if part == 0 {
						most = some.reserved
					}
					if want := part > 0 && most > 0; want != errors.Is(err, errNone) || !want && err != nil {
						t.Errorf("frame %d with %d of %d bytes: %v", n, some.most, most, err)
					}
					if took > some.reserved+fewKiB+128*maxEntries {
						t.Errorf("frame %d with %d of %d bytes: takes %d and got %d", n, some.most, most, took, some.reserved)
					}
					if most == 0 {
						break
					}
				}
			}
		})
	}
}

// TestResponsesKept: what a Translator has in use of an answer between two frames is what
// Kept says, and behind the last one it has nothing of it any more.
func TestResponsesKept(t *testing.T) {
	a := answeringOf(v1alpha1.AIDialectAnthropic)
	f, o := responding(t, targetOf(a.dialect), weather(reasoned+asStream))
	text := strings.Repeat("a b ", 1<<10)
	frame := func(i int) []byte {
		if i%4 == 3 {
			return frameOf(t, FramingSSE, fmt.Sprintf(`{"type":"content_block_start","index":%d,"content_block":{"type":"tool_use","id":"t%d","name":"f","input":{"a":"%s"}}}`, i, i, text))
		}
		return frameOf(t, FramingSSE, fmt.Sprintf(`{"type":"content_block_delta","index":%d,"delta":{"type":"text_delta","text":"%s"}}`, i/2, text))
	}
	const n = 256
	var tr *Translator
	held := allocs.Held(func() any {
		tr = NewTranslator(f, FramingSSE, o)
		for i := range n {
			if _, err := tr.Read(frame(i)); err != nil {
				t.Fatal(err)
			}
		}
		return tr
	})
	// Kept counts the Reader of the frames as the largest that it may be.
	if kept := tr.Kept(); held > kept || held < int64(n*len(text)) || kept > 4*held+1<<20 {
		t.Errorf("a Translator has %d bytes in use for %d of text, and says %d", held, n*len(text), kept)
	}
	before := tr.Kept()
	for _, payload := range []string{`{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`, `{"type":"message_stop"}`} {
		if _, err := tr.Read(frameOf(t, FramingSSE, payload)); err != nil {
			t.Fatal(err)
		}
	}
	if after := tr.Kept(); before-after < int64(n*len(text)) {
		t.Errorf("behind its end a Translator keeps %d bytes, and before it %d", after, before)
	}
}

// TestResponsesKeepLittle: what a Translator keeps of an answer until its last event is at most
// 5 times what that has of it, whatever the answer is made of, and so 5 times the limit of an
// event.
func TestResponsesKeepLittle(t *testing.T) {
	for _, c := range []struct {
		name string
		// frames are what the provider gives for the part i of the answer.
		frames func(i int) []string
	}{
		{"calls", func(i int) []string {
			return []string{
				fmt.Sprintf(`{"type":"content_block_start","index":%d,"content_block":{"type":"tool_use","id":"%x","name":"f","input":{}}}`, i, i),
				fmt.Sprintf(`{"type":"content_block_stop","index":%d}`, i),
			}
		}},
		{"texts", func(i int) []string {
			return []string{fmt.Sprintf(`{"type":"content_block_delta","index":%d,"delta":{"type":"text_delta","text":"a"}}`, i)}
		}},
		{"reasoning", func(i int) []string {
			return []string{
				fmt.Sprintf(`{"type":"content_block_delta","index":%d,"delta":{"type":"thinking_delta","thinking":"a"}}`, i),
				fmt.Sprintf(`{"type":"content_block_delta","index":%d,"delta":{"type":"signature_delta","signature":"a"}}`, i),
			}
		}},
		{"texts and signatures", func(i int) []string {
			return []string{
				fmt.Sprintf(`{"type":"content_block_delta","index":%d,"delta":{"type":"text_delta","text":"a"}}`, 2*i),
				fmt.Sprintf(`{"type":"content_block_delta","index":%d,"delta":{"type":"signature_delta","signature":"a"}}`, 2*i+1),
			}
		}},
		{"one text", func(int) []string {
			return []string{`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"` + strings.Repeat("a", 64) + `"}}`}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, o := responding(t, targetOf(v1alpha1.AIDialectAnthropic), weather(reasoned+asStream))
			o.MaxEvent = 256 << 10
			tr := NewTranslator(f, FramingSSE, o)
			for i := 0; ; i++ {
				for _, payload := range c.frames(i) {
					_, err := tr.Read(frameOf(t, FramingSSE, payload))
					if errors.Is(err, ErrFrameTooLarge) && i > 1<<10 {
						return
					}
					if err != nil {
						t.Fatalf("part %d: %v", i, err)
					}
				}
				// No event has a lower limit than 32 KiB.
				if r := tr.response; r.kept > 5*max(r.size, 32<<10) {
					t.Fatalf("behind part %d a Translator keeps %d bytes for %d of the last event", i, r.kept, r.size)
				}
			}
		})
	}
}

// TestResponsesAreLinear: twice the parts of an answer cost at most twice the work, and give
// a client of the Responses API at most twice the bytes, though a stream says each text
// several times.
func TestResponsesAreLinear(t *testing.T) {
	const n = maxEntries / 4
	work := func(c longReply, o TranslatorOptions) (steps int64, size int) {
		events, tr := translation(t, c.format, c.framing, o, c.frames...)
		for _, e := range events {
			size += len(e.framed.frame)
		}
		return tr.in.index.Visits() + tr.out.index.Visits(), size
	}
	short, options := inResponses(t, longReplies(n))
	long, _ := inResponses(t, longReplies(2*n))
	for i, c := range short {
		once, size := work(c, options[i])
		// The numbers of the events, the items and the parts have more digits.
		if twice, more := work(long[i], options[i]); twice > 2*once || more > 2*size+40*n*len(c.frames) {
			t.Errorf("%s: %d parts take %d steps and make %d bytes, %d parts %d and %d", c.name, n, once, size, 2*n, twice, more)
		}
	}
}

// TestResponsesSay: what a client of the Responses API reads of an answer counts once as the
// output of the provider, however often the stream says it.
func TestResponsesSay(t *testing.T) {
	for _, c := range shortReplies() {
		f, o := responding(t, targetOf(c.format.Dialect), weather(reasoned+map[bool]string{true: asStream}[c.format.Stream]))
		say := func(tr *Translator) (out []string) {
			for _, p := range c.frames {
				events, err := tr.Read(frameOf(t, c.framing, p))
				if err != nil {
					t.Fatal(err)
				}
				for _, e := range events {
					for piece := range e.Output() {
						out = append(out, string(piece))
					}
				}
			}
			return out
		}
		chat, responses := say(NewTranslator(c.format, c.framing, options())), say(NewTranslator(f, c.framing, o))
		if a, b := strings.Join(chat, ""), strings.Join(responses, ""); a != b || !strings.Contains(b, "Porto") {
			t.Errorf("%s: the output is %q, want %q", c.name, b, a)
		}
	}
}

// TestResponsesEchoEveryField: the events say of the request what the client has sent, and
// the defaults of the API for the rest.
func TestResponsesEchoEveryField(t *testing.T) {
	r := readEvents(t, respondWith(t, targetOf(v1alpha1.AIDialectAnthropic), weather(reasoned+
		`,"metadata":{"a":"b"},"max_output_tokens":200,"temperature":0.5,"parallel_tool_calls":false,"user":"u","prompt_cache_key":"k","tool_choice":"required"`),
		`{"content":[{"type":"text","text":"a"}],"stop_reason":"end_turn"}`))
	r.Check(t, "a request with fields")
	got, err := json.Marshal(map[string]any{
		"metadata": r.Final["metadata"], "max": r.Final["max_output_tokens"], "temperature": r.Final["temperature"], "parallel": r.Final["parallel_tool_calls"],
		"user": r.Final["user"], "key": r.Final["prompt_cache_key"], "choice": r.Final["tool_choice"], "instructions": r.Final["instructions"],
		"reasoning": r.Final["reasoning"], "text": r.Final["text"], "store": r.Final["store"], "truncation": r.Final["truncation"],
	})
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"choice":"required","instructions":"Be brief.","key":"k","max":200,"metadata":{"a":"b"},"parallel":false,"reasoning":{"effort":"high","summary":"auto"},` +
		`"store":false,"temperature":0.5,"text":{"format":{"type":"text"},"verbosity":"medium"},"truncation":"disabled","user":"u"}`
	if string(got) != want {
		t.Errorf("the answer says\n%s, want\n%s", got, want)
	}
}
