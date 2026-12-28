// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// One target reads the answers of each dialect
// (docs/engineering/03-testing-and-quality-strategy.md "Fuzzing").

func FuzzAnswerOpenAI(f *testing.F)    { fuzzAnswer(f, v1alpha1.AIDialectOpenAI) }
func FuzzAnswerAnthropic(f *testing.F) { fuzzAnswer(f, v1alpha1.AIDialectAnthropic) }
func FuzzAnswerGemini(f *testing.F)    { fuzzAnswer(f, v1alpha1.AIDialectGemini) }
func FuzzAnswerBedrock(f *testing.F)   { fuzzAnswer(f, v1alpha1.AIDialectBedrock) }
func FuzzAnswerMistral(f *testing.F)   { fuzzAnswer(f, v1alpha1.AIDialectMistral) }
func FuzzAnswerOllama(f *testing.F)    { fuzzAnswer(f, v1alpha1.AIDialectOllama) }

// fuzzAnswer reads bodies as every kind of answer of dialect d. The input of
// an AWS event stream is the lines of its fixtures, since hardly any
// mutation of a stream keeps its checksums.
func fuzzAnswer(f *testing.F, d v1alpha1.AIDialect) {
	all := slices.DeleteFunc(answerFixtures(), func(fx answerFixture) bool { return fx.dialect != d })
	for i, fx := range all {
		f.Add(uint8(i), uint16(100*i), readTestdata(f, "answers", fx.file))
		if fx.framing() == FramingNone && fx.operation == OpGenerate {
			for _, l := range answersInLists() {
				if l.api == fx.api {
					f.Add(uint8(i), uint16(len(l.whole)/2), []byte(l.whole)) //nolint:gosec // one of a few fixtures, and a short body
				}
			}
		}
		if d != v1alpha1.AIDialectGemini || fx.framing() != FramingSSE {
			continue
		}
		for _, parts := range strewn() {
			body := ""
			for _, p := range parts {
				body += "data: " + geminiChunk(p, "") + "\n\n"
			}
			f.Add(uint8(i), uint16(len(body)/2), []byte(body)) //nolint:gosec // one of a few fixtures, and a short body
		}
	}
	f.Fuzz(func(t *testing.T, which uint8, cut uint16, body []byte) {
		fx := all[int(which)%len(all)]
		if fx.framing() == FramingEvents {
			checkSplits(t, fx, int(cut), body)
			events, err := tryEvents(body)
			if err != nil {
				return
			}
			body = events
		}
		checkAnswer(t, fx, checkSplits(t, fx, int(cut), body))
		if fx.framing() == FramingNone {
			checkScanner(t, fx.format(), body, int(cut))
		}
		if fx.operation == OpGenerate {
			checkAssembled(t, fx.format(), fx.framing(), body, int(cut))
		}
	})
}

// split returns the frames of an answer that arrives in pieces, the rest
// after the last one included, and the error that ends it.
func split(t *testing.T, fx answerFixture, limit int, pieces ...[]byte) ([][]byte, error) {
	t.Helper()
	var out [][]byte
	f := NewFramer(fx.framing(), limit)
	for _, p := range pieces {
		for frame, err := range f.Feed(p) {
			if err != nil {
				return out, err
			}
			if len(frame) == 0 || len(frame) > limit {
				t.Fatalf("a frame of %d bytes with a limit of %d", len(frame), limit)
			}
			out = append(out, bytes.Clone(frame))
		}
		if len(f.buf) > limit {
			t.Fatalf("a Framer holds %d bytes with a limit of %d", len(f.buf), limit)
		}
	}
	rest, err := f.Close()
	if err == nil && len(rest) > 0 {
		out = append(out, bytes.Clone(rest))
	}
	return out, err
}

// checkSplits checks that an answer has the same frames however it is cut
// into pieces, and that they are the body. It returns them.
func checkSplits(t *testing.T, fx answerFixture, cut int, body []byte) [][]byte {
	t.Helper()
	const limit = 16 << 10
	want, failed := split(t, fx, limit, body)
	single := make([][]byte, len(body))
	for i := range body {
		single[i] = body[i : i+1]
	}
	cut = min(cut, len(body))
	for name, pieces := range map[string][][]byte{"in two pieces": {body[:cut], body[cut:]}, "byte by byte": single} {
		got, err := split(t, fx, limit, pieces...)
		if !slices.EqualFunc(got, want, bytes.Equal) || errors.Is(err, ErrFrameTooLarge) != errors.Is(failed, ErrFrameTooLarge) ||
			errors.Is(err, ErrMalformed) != errors.Is(failed, ErrMalformed) {
			t.Fatalf("%s the frames are %q, %v, want %q, %v", name, got, err, want, failed)
		}
	}
	joined := bytes.Join(want, nil)
	if !bytes.HasPrefix(body, joined) || failed == nil && len(joined) != len(body) {
		t.Fatalf("the frames are %q, not the body %q", joined, body)
	}
	return want
}

// checkAnswer reads the frames of an answer, whatever is in them. No frame
// makes a Reader panic, take more than it counts or keep more than its bounds,
// one that nothing changes is the provider's own, a redaction of every text
// leaves a frame that reads, every run that ends takes one more piece, and the
// counts stay in the range of ai.Usage.
func checkAnswer(t *testing.T, fx answerFixture, frames [][]byte) {
	t.Helper()
	format, framing := fx.format(), fx.framing()
	r := NewReader(format, framing, AnswerOptions{})
	tagging := NewReader(format, framing, AnswerOptions{Tag: tagOf})
	redacted := NewReader(format, framing, AnswerOptions{})
	following := NewReader(format, framing, AnswerOptions{Runs: true})
	state := UsageNone
	for _, frame := range frames {
		before := bytes.Clone(frame)
		e, _, err := readCounted(t, r, frame)
		if err != nil {
			if !errors.Is(err, ErrMalformed) && !errors.Is(err, jsonval.ErrTooLarge) || e != nil {
				t.Fatalf("%q: %v", frame, err)
			}
			return
		}
		checkContent(t, &e.Content)
		if out, err := e.Bytes(); err != nil || !bytes.Equal(out, frame) {
			t.Fatalf("Bytes() = %q, %v, want the frame %q", out, err, frame)
		}
		size := 0
		for piece := range e.Output() {
			size += len(piece)
		}
		if size > len(frame) {
			t.Fatalf("%q has %d bytes of output", frame, size)
		}
		checkTags(t, tagging, frame)
		checkRedacted(t, redacted, e, frame)
		if following != nil && !checkRuns(t, following, frame) {
			following = nil
		}
		if !bytes.Equal(frame, before) {
			t.Fatalf("the frame %q has changed to %q", before, frame)
		}

		u, s := r.Usage()
		if s < state || s == UsageNone && u != (ai.Usage{}) {
			t.Fatalf("%q: usage %+v, %s after %s", frame, u, s, state)
		}
		state = s
		for _, n := range []int64{u.Input, u.CacheRead, u.CacheWrite, u.ExtendedCacheWrite, u.Output, u.Reasoning, u.WebSearches, u.WebFetches} {
			if n < 0 || n > jsonval.MaxSafeInteger {
				t.Fatalf("%q: a count is out of range: %+v", frame, u)
			}
		}
		if u.Reasoning > u.Output {
			t.Fatalf("%q: more reasoning than output: %+v", frame, u)
		}
		checkEntries(t, r)
	}
}

// checkEntries checks that a Reader knows how much it keeps, and keeps no
// more than its bounds.
func checkEntries(t *testing.T, r *Reader) {
	t.Helper()
	n := len(r.flow.open)
	for _, o := range r.open {
		n += len(o.states) + len(o.given)
		if len(o.states)+len(o.given) == 0 {
			t.Fatal("a Reader keeps a part of an answer without anything in it")
		}
	}
	if n != r.entries || n > maxEntries || len(r.ended.ahead) > maxEntries || 8*cap(r.known) > keptBytes {
		t.Fatalf("a Reader keeps %d entries, which it counts as %d, %d items and %d bytes", n, r.entries, len(r.ended.ahead), 8*cap(r.known))
	}
}

// checkRuns checks that a Reader which follows the runs reads the frame, and that
// each of those that end with it takes one more piece, in an event that reads as
// one of the same text. It reports false for a stream with more open runs than the
// Reader follows, which ends there.
func checkRuns(t *testing.T, r *Reader, frame []byte) bool {
	t.Helper()
	e, err := r.Read(frame)
	if err != nil {
		if !errors.Is(err, jsonval.ErrTooLarge) {
			t.Fatalf("%q: a Reader that follows the runs: %v", frame, err)
		}
		return false
	}
	for run := range e.Ends() {
		late, err := e.Late(run, []byte("zq"), 1<<20)
		if err != nil {
			t.Fatalf("%q: Late(%+v): %v", frame, run, err)
		}
		out, err := late.Bytes()
		if err != nil {
			t.Fatal(err)
		}
		got, err := NewReader(r.format, r.framing, AnswerOptions{}).Read(out)
		if err != nil {
			t.Fatalf("%q: the late event of %+v is %q: %v", frame, run, out, err)
		}
		same := Run{}
		for i, s := range got.Texts {
			if string(got.TextBytes(nil, s)) == "zq" && s.Form != FormName {
				same, _ = got.Run(i)
			}
		}
		if r.format.API == APIGemini || r.format.API == APIOllama {
			// They do not number their blocks.
			same.Block = run.Block
		}
		if same != run {
			t.Fatalf("%q: the late event %q is a piece of %+v, want one of %+v", frame, out, same, run)
		}
	}
	return true
}

// checkTags checks that the frame with its tags reads as the frame, with
// each of the IDs that get one that much longer.
func checkTags(t *testing.T, r *Reader, frame []byte) {
	t.Helper()
	e, err := r.Read(frame)
	if err != nil {
		t.Fatal(err)
	}
	out, err := e.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	ids := taggedIDs(e)
	if len(ids) != len(e.tags) {
		t.Fatalf("%q: %d tags behind %d IDs", frame, len(e.tags), len(ids))
	}
	if len(ids) == 0 {
		return
	}
	again, err := NewReader(r.format, r.framing, AnswerOptions{Tag: tagOf}).Read(out)
	if err != nil {
		t.Fatalf("with its tags %q reads as %v", out, err)
	}
	for i, id := range taggedIDs(again) {
		if want := ids[i].ID + tagOf(ids[i].ID); id.ID != want {
			t.Fatalf("the stored ID is %q, want %q", id.ID, want)
		}
	}
}

// checkRedacted redacts every text of e and checks that the frame still
// reads and has none of them.
func checkRedacted(t *testing.T, r *Reader, e *Event, frame []byte) {
	t.Helper()
	var rs []Replacement
	for i, s := range e.Texts {
		if n := len(e.TextBytes(nil, s)); n > 0 {
			rs = append(rs, Replacement{Text: i, To: n, With: fmt.Sprintf("zq-%d", i)})
		}
	}
	out, _ := redactCounted(t, func(b *budget) ([]byte, error) { return e.redact(rs, b) })
	again, err := r.Read(out)
	if err != nil {
		t.Fatalf("%q without its texts is %q: %v", frame, out, err)
	}
	for _, s := range again.Texts {
		text := again.TextBytes(nil, s)
		if s.Form != FormJSON && s.Form != FormPartial && len(text) > 0 && !bytes.HasPrefix(text, []byte("zq-")) {
			t.Fatalf("%q without its texts still has %q", frame, text)
		}
	}
}
