// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"bytes"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// translateCounted is Translator.next, or Translator.end without a frame, and
// checks that it takes no more memory than it reserves, beside what the Translator
// keeps of open calls. cost is what the frame has on its budget.
func translateCounted(tb testing.TB, tr *Translator, frame []byte) (events []*Event, cost int64, err error) {
	tb.Helper()
	all := ledger{most: 1 << 40}
	b := budget{memory: all.reserve}
	open := tr.in.entries
	took := allocated(func() {
		if frame == nil {
			events, err = tr.end(&b)
		} else {
			events, err = tr.next(frame, &b)
		}
		tr.release()
	})
	// Both Readers remember where the arguments of a call stand.
	calls := max(tr.in.entries-open, 0)
	for _, e := range events {
		for _, p := range e.Parts {
			if p.Kind == KindToolCall {
				calls += 2
			}
		}
	}
	bound := all.reserved + fewKiB + 128*int64(calls)
	if tr.in.format.Operation == OpEmbed {
		// What a Scanner takes for an answer of any size.
		bound += 2 << 20
	}
	if took > bound {
		tb.Errorf("a frame of %d bytes takes %d, over %d", len(frame), took, bound)
	}
	return events, b.cost, err
}

// clientEvents are what a client gets for the frames of an answer.
type clientEvents struct {
	events []*Event
	// text is what the provider has written for it, and whole reports that the
	// provider has cut no character in two.
	text  string
	whole bool
	err   error
}

// checkTranslation translates the frames of an answer, whatever is in them, and
// checks each event that comes of it.
func checkTranslation(t *testing.T, format Format, framing Framing, frames [][]byte, o TranslatorOptions) (out clientEvents, tr *Translator) {
	t.Helper()
	tr = NewTranslator(format, framing, o)
	native := NewReader(format, framing, AnswerOptions{})
	redacted := NewReader(tr.out.format, tr.Framing(), AnswerOptions{})
	out.whole = true
	take := func(frame []byte) bool {
		before := bytes.Clone(frame)
		events, _, err := translateCounted(t, tr, frame)
		if !bytes.Equal(frame, before) {
			t.Fatalf("the frame %q has changed to %q", before, frame)
		}
		if out.err = err; err != nil {
			if !errors.Is(err, ErrMalformed) && !errors.Is(err, jsonval.ErrTooLarge) || events != nil {
				t.Fatalf("%q: %d events, %v", frame, len(events), err)
			}
			return false
		}
		size := 0
		for i, e := range events {
			if e.Commits != events[0].Commits {
				t.Fatalf("%q: event %d commits: %v", frame, i, e.Commits)
			}
			n := 0
			for piece := range e.Output() {
				n += len(piece)
			}
			if size += n; i > 0 && n > 0 || size > len(frame) {
				t.Fatalf("%q: event %d has %d bytes of output", frame, i, n)
			}
			if e.Hidden {
				if e.Failure == nil && len(e.framed.frame) > 0 && !tr.passes() {
					t.Fatalf("%q: a hidden event has %q", frame, e.framed.frame)
				}
				continue
			}
			checkContent(t, &e.Content)
			checkRedacted(t, redacted, e, e.framed.frame)
		}
		out.events = append(out.events, events...)
		return true
	}
	for _, frame := range frames {
		if tr.over {
			break
		}
		if !take(frame) {
			break
		}
		e, err := native.Read(frame)
		if err != nil {
			t.Fatalf("%q: the Reader says %v", frame, err)
		}
		if n := len(out.events); n > 0 && out.events[n-1].Failure != nil {
			break
		}
		if len(e.Body) > 0 && &e.Body[0] != &e.framed.payload[0] {
			out.whole = false
		}
		for i := range e.Parts {
			if q := &e.Parts[i]; q.Kind == KindText && q.Message == 0 {
				out.text += string(jsonval.AppendUnescaped(nil, inside(e.Raw(q.Value))))
			}
		}
	}
	if !tr.over {
		take(nil)
	}
	for _, frame := range append(slices.Clone(frames), nil) {
		var events []*Event
		var err error
		if tr.over {
			events, err = tr.Read(frame)
		} else {
			events, err = tr.Close()
		}
		if len(events) > 0 || err != nil {
			t.Fatalf("behind its end an answer has %d events, %v", len(events), err)
		}
	}
	return out, tr
}

// FuzzTranslator gives the client of the façade the answers of every dialect,
// whatever is in them. It finds nothing wrong with what it gets, which is all
// the text that the provider has written for it, the same however the answer
// comes in, and as a stream the same as in one document. The memory for it is
// what the budget says.
func FuzzTranslator(f *testing.F) {
	type source struct {
		format  Format
		framing Framing
	}
	var all []source
	add := func(format Format, framing Framing, body []byte) {
		f.Add(uint8(len(all)), uint16(100*len(all)), body) //nolint:gosec // a few dozen answers
		all = append(all, source{format, framing})
	}
	for _, fx := range facadeAnswers() {
		if fx.operation == OpGenerate {
			add(fx.asked(fx.framing() != FramingNone), fx.framing(), readTestdata(f, "answers", fx.file))
		}
	}
	for _, a := range answers() {
		stream := answerOf(a.dialect, true)
		body := "data: " + strings.Join(a.stream, "\n\ndata: ") + "\n\n"
		if stream.Framing("") == FramingEvents {
			body = "event " + strings.Join(a.stream, "\nevent ")
		}
		add(stream, stream.Framing(""), []byte(body))
		add(answerOf(a.dialect, false), FramingNone, []byte(a.document))
	}
	add(answerOf(v1alpha1.AIDialectOllama, false), FramingNone,
		[]byte(`{"choices":[{"message":{"content":"a"},"logprobs":{"content":[{"token":"a","logprob":-1e999,"bytes":[0.0]}]}}]}`))
	f.Fuzz(func(t *testing.T, which uint8, cut uint16, body []byte) {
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
		got, tr := checkTranslation(t, s.format, s.framing, frames, options())
		first := checkClient(t, got, tr)
		if s.framing != FramingNone || got.err != nil || len(frames) == 0 {
			return
		}
		s.format.Stream = true
		again, tr := checkTranslation(t, s.format, s.framing, frames, options())
		if second := checkClient(t, again, tr); s.format.Dialect != v1alpha1.AIDialectOpenAI && !reflect.DeepEqual(first, second) {
			t.Fatalf("the document says\n%+v, and its chunks\n%+v", first, second)
		}
	})
}

// checkClient reads what a client gets as a client does, and returns what it
// makes of that.
func checkClient(t *testing.T, got clientEvents, tr *Translator) reply {
	t.Helper()
	c := client{loose: true}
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
		if !tr.passes() {
			c.read(frame)
			continue
		}
		if payload, ok := bytes.CutPrefix(frame, []byte("data: ")); ok && tr.whole() {
			c.done = string(payload) == "[DONE]\n\n"
			if payload, ok = bytes.CutSuffix(payload, []byte("\n\n")); !ok || bytes.ContainsAny(payload, "\r\n") {
				t.Fatalf("%q is no event of one line", frame)
			}
		}
	}
	if len(c.said) > 0 {
		t.Fatalf("the client finds: %s", strings.Join(c.said, "\n"))
	}
	switch {
	case tr.passes():
		if tr.whole() && tr.in.format.Stream && !failed && !c.done {
			t.Fatal("the chunks of a document have no end")
		}
	case !failed && tr.Outcome().Complete() != (c.done || c.document):
		t.Fatalf("the answer is complete: %v, and that of the client: %v", tr.Outcome().Complete(), c.done || c.document)
	case got.whole && c.Text != got.text:
		t.Fatalf("the client has the text %q, and the provider has written %q", c.Text, got.text)
	}
	return c.reply
}
