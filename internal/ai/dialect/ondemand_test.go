// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"bytes"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// errNone is what a Memory says that has none left.
var errNone = errors.New("no memory left")

// ledger is a Memory that counts, up to a bound of its own.
type ledger struct {
	reserved, most int64
	calls          int
}

func (l *ledger) reserve(n int64) error {
	if l.calls++; l.reserved+n > l.most {
		return errNone
	}
	l.reserved += n
	return nil
}

// checkMemory runs the work that prepare returns with a Memory, and checks that
// this has reserved what the work takes, that a Memory of less ends the work with
// its own error, and that the work takes no more than it got till then.
func checkMemory(t *testing.T, name string, prepare func() func(m Memory) error) {
	t.Helper()
	all := ledger{most: 1 << 40}
	work := prepare()
	var err error
	if took := allocated(func() { err = work(all.reserve) }); err != nil || took > all.reserved+fewKiB {
		t.Errorf("%s: takes %d bytes, reserved are %d, and ends with %v", name, took, all.reserved, err)
	}
	for _, most := range []int64{0, all.reserved / 2, all.reserved - 1} {
		some, work := ledger{most: most}, prepare()
		took := allocated(func() { err = work(some.reserve) })
		if !errors.Is(err, errNone) || errors.Is(err, jsonval.ErrTooLarge) || errors.Is(err, ErrMalformed) {
			t.Errorf("%s: with %d of %d bytes: %v, want %v", name, most, all.reserved, err, errNone)
		}
		if took > some.reserved+fewKiB {
			t.Errorf("%s: with %d of %d bytes: takes %d and got %d", name, most, all.reserved, took, some.reserved)
		}
	}
}

// TestReadReservesBeforeItTakes: a Reader and a Translator ask for the memory of
// a frame before they take it, whatever is in the frame.
func TestReadReservesBeforeItTakes(t *testing.T) {
	const n = 1 << 18
	openai, bedrock := v1alpha1.AIDialectOpenAI, v1alpha1.AIDialectBedrock
	chat, responses, converse := streamOf(openai, APIChat), streamOf(openai, APIResponses), streamOf(bedrock, APIConverse)
	calls := func(state string) string {
		var b strings.Builder
		for i := range 500 {
			b.WriteString(`{"index":` + strconv.Itoa(i) + `,"id":"c","function":{"name":"f","arguments":"` + state + `"}},`)
		}
		return `{"choices":[{"delta":{"tool_calls":[` + strings.TrimSuffix(b.String(), ",") + `]}}]}`
	}
	many := strings.Repeat(`"k","v",`, 50)
	for _, c := range []struct {
		name   string
		format Format
		// before are frames that open what the last one ends.
		before []string
		frame  string
		// headers are those of an AWS message that is no event.
		headers []string
	}{
		{name: "a word", format: chat, frame: `{"choices":[{"delta":{"content":"Hello"}}]}`},
		{name: "a long text", format: chat, frame: `{"choices":[{"delta":{"content":"` + strings.Repeat("a, b: [", n/7) + `"}}]}`},
		{name: "half characters", format: chat, frame: `{"choices":[{"delta":{"content":"` + strings.Repeat("a\xff", n/2) + `"}}]}`},
		{name: "many values", format: chat, frame: `{"a":[` + strings.Repeat("1,", n/2) + `1]}`},
		{name: "many texts", format: chat, frame: `{"a":[` + strings.Repeat(`"a b",`, n/6) + `1]}`},
		{name: "many calls", format: chat, frame: calls(`{\"a`)},
		{name: "the end of many calls", format: chat, before: []string{calls(`{\"a`)}, frame: `{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`},
		{name: "many data lines", format: chat, frame: "{\"a\":[\ndata: " + strings.Repeat("1,\ndata: ", n/10) + "1]}"},
		{name: "many stored IDs", format: responses, frame: `{"type":"response.completed","response":{"id":"r","output":[` + strings.Repeat(`{"type":"reasoning","id":"a"},`, n/30) + `{}]}}`},
		{name: "an error that is no JSON", format: chat, frame: strings.Repeat("slow ", n/5)},
		{name: "a message", format: converse, frame: `contentBlockDelta {"contentBlockIndex":0,"delta":{"text":"Hello"}}`},
		{name: "a chunk", format: invokeStream(), frame: chunkOf(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hello"}}`)},
		{name: "a long chunk with a stored ID", format: invokeStream(), frame: chunkOf(`{"type":"message_start","message":{"id":"m","content":[{"type":"text","text":"` + strings.Repeat("a, b: [", n/7) + `"}]}}`)},
		{name: "a message with many headers", format: converse, frame: `{"message":"` + many[:0] + `slow"}`, headers: []string{":message-type", "exception", ":exception-type", "throttlingException"}},
	} {
		framing := c.format.Framing("")
		frame := frameOf(t, framing, c.frame)
		if c.headers != nil {
			frame = []byte(awsMessage(t, c.frame, c.headers...))
		}
		if c.name == "an error that is no JSON" {
			frame = append([]byte("event: error\n"), frame...)
		}
		checkMemory(t, c.name+", read", func() func(m Memory) error {
			r := NewReader(c.format, framing, AnswerOptions{Tag: tagOf, Runs: true})
			for _, before := range c.before {
				if _, err := r.Read(frameOf(t, framing, before)); err != nil {
					t.Fatal(err)
				}
			}
			return func(m Memory) error {
				e, err := r.ReadWith(frame, m)
				if err == nil {
					_, err = e.Bytes()
				}
				return err
			}
		})
		if c.format.API == APIResponses || c.format.API == APIInvoke {
			// The façade asks for neither.
			continue
		}
		checkMemory(t, c.name+", translated", func() func(m Memory) error {
			tr := NewTranslator(answerOf(c.format.Dialect, true), framing, options())
			for _, before := range c.before {
				if _, err := tr.Read(frameOf(t, framing, before)); err != nil {
					t.Fatal(err)
				}
			}
			return func(m Memory) error {
				_, err := tr.ReadWith(frame, m)
				return err
			}
		})
	}
}

// TestOtherWorkReservesBeforeItTakes: what a frame is read a second time with, the
// end of a translation, a document that becomes another one and a Scanner ask for
// their memory first too.
func TestOtherWorkReservesBeforeItTakes(t *testing.T) {
	chat := streamOf(v1alpha1.AIDialectOpenAI, APIChat)
	piece := frameOf(t, FramingSSE, `{"choices":[{"delta":{"content":"`+strings.Repeat("a, ", 40_000)+`"}}]}`)
	r := NewReader(chat, FramingSSE, AnswerOptions{})
	if _, err := r.Read(piece); err != nil {
		t.Fatal(err)
	}
	two := append(slices.Clone(piece), piece...)
	checkMemory(t, "two frames again", func() func(m Memory) error {
		return func(m Memory) error {
			_, err := r.AgainWith(two, 1<<20, m)
			return err
		}
	})

	texts := strings.Repeat(`{"type":"text","text":"`+strings.Repeat("a", 100)+`"},`, 2000)
	document := []byte(`{"id":"m","type":"message","role":"assistant","content":[` + texts + `{"type":"text","text":"b"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":2}}`)
	for _, stream := range []bool{false, true} {
		checkMemory(t, "a document, a stream "+strconv.FormatBool(stream), func() func(m Memory) error {
			return func(m Memory) error {
				tr := NewTranslator(answerOf(v1alpha1.AIDialectAnthropic, stream), FramingNone, options())
				if _, err := tr.ReadWith(document, m); err != nil {
					return err
				}
				_, err := tr.CloseWith(m)
				return err
			}
		})
	}

	vectors := []byte(`{"embeddings":[{"values":[` + strings.Repeat("0.5,", 100_000) + `1]}]}`)
	embeds := Format{Dialect: v1alpha1.AIDialectGemini, API: APIGemini, Operation: OpEmbed, model: "m", texts: 1}
	checkMemory(t, "embeddings", func() func(m Memory) error {
		return func(m Memory) error {
			_, err := NewTranslator(embeds, FramingNone, options()).ReadWith(vectors, m)
			return err
		}
	})
}

// TestChangesReserveBeforeTheyTake: other content for the texts of a body or of an event,
// markers in a JSON text, an event of its own for the last text of a run, and a
// moderation with its answer ask for their memory first.
func TestChangesReserveBeforeTheyTake(t *testing.T) {
	const n, most = 20_000, 1 << 30
	with := []byte(strings.Repeat("a \"b\"\n", 5))
	rewrites := func(c *Content) []Rewrite {
		var rs []Rewrite
		for i, text := range c.Texts {
			if text.Form == FormString {
				rs = append(rs, Rewrite{Text: i, With: with})
			}
		}
		if len(rs) == 0 {
			t.Fatal("there is no text")
		}
		return rs
	}
	check := func(name string, work func(m Memory) error) {
		checkMemory(t, name, func() func(m Memory) error { return work })
	}

	user := func(text string) string { return `{"role":"user","content":"` + text + `"}` }
	for name, messages := range map[string]string{
		"a long text":              user(strings.Repeat("a b ", n)),
		"a long text with escapes": user(strings.Repeat(`a\n`, n)),
		"many texts":               strings.Repeat(user(`a\n`)+",", n) + user("a"),
	} {
		r, err := Decode(v1alpha1.AIDialectOpenAI, Input{Method: http.MethodPost, Path: "/v1/chat/completions", Body: []byte(`{"model":"m","messages":[` + messages + `]}`)}, Options{})
		if err != nil {
			t.Fatal(err)
		}
		rs := rewrites(&r.Content)
		check(name, func(m Memory) error { _, err := r.RewriteWith(rs, most, m); return err })
	}

	chat, converse := streamOf(v1alpha1.AIDialectOpenAI, APIChat), streamOf(v1alpha1.AIDialectBedrock, APIConverse)
	choices := func(text string) string {
		return `{"choices":[` + strings.TrimSuffix(numbered(500, func(i string) string { return `{"index":` + i + `,"delta":{"content":"` + text + `"}},` }), ",") + `]}`
	}
	for _, c := range []struct {
		name    string
		format  Format
		payload string
	}{
		{"an event with a long text", chat, `{"choices":[{"index":0,"delta":{"content":"` + strings.Repeat(`a\n`, n) + `"}}]}`},
		{"an event with many texts", chat, choices(`a\n`)},
		{"an event in many lines", chat, "{\"choices\":[{\"index\":0,\"delta\":{\"content\":\"a\"}}],\"added\":[\ndata: " + strings.Repeat("1,\ndata: ", n) + "1]}"},
		{"a message", converse, `contentBlockDelta {"contentBlockIndex":0,"delta":{"text":"` + strings.Repeat(`a\n`, n) + `"}}`},
		{"a chunk", invokeStream(), chunkOf(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"` + strings.Repeat(`a\n`, n) + `"}}`)},
	} {
		framing := c.format.Framing("")
		e, err := NewReader(c.format, framing, AnswerOptions{}).Read(frameOf(t, framing, c.payload))
		if err != nil {
			t.Fatal(err)
		}
		rs := rewrites(&e.Content)
		check(c.name, func(m Memory) error { _, err := e.RewriteWith(rs, most, m); return err })
	}

	last := bytes.Repeat([]byte("a\n"), n)
	for _, s := range streamings() {
		framing := s.format.Framing("")
		r := NewReader(s.format, framing, AnswerOptions{Runs: true})
		for _, p := range s.payloads {
			e, err := r.Read(frameOf(t, framing, p))
			if err != nil {
				t.Fatal(err)
			}
			for run := range e.Ends() {
				check(s.name+", a last text", func(m Memory) error {
					late, err := e.LateWith(run, last, most, m)
					if err == nil {
						_, err = late.Bytes()
					}
					return err
				})
			}
		}
	}

	text := []byte(`{"q":"` + strings.Repeat("secret, ", n) + `"}`)
	var rs []Replacement
	for at := 6; at < 6+8*n; at += 8 {
		rs = append(rs, Replacement{From: at, To: at + 6, With: "[gone]"})
	}
	check("a JSON text", func(m Memory) error { _, err := RedactJSON(text, rs, most, m); return err })
	check("a piece of arguments", func(m Memory) error { _, err := new(Arguments).Redact(text, rs, false, most, m); return err })

	texts := slices.Repeat([][]byte{with}, n)
	check("a moderation", func(m Memory) error {
		_, err := ModerationCall(Attempt{Provider: &v1alpha1.AIProviderSpec{Dialect: v1alpha1.AIDialectOpenAI}, Model: "m", Memory: m}, slices.Values(texts))
		return err
	})
	answer := []byte(`{"results":[` + strings.Repeat(`{"flagged":false,"categories":{"hate":false}},`, n-1) + `{"flagged":true}]}`)
	check("the answer to a moderation", func(m Memory) error {
		flagged, _, _, err := Format{Dialect: v1alpha1.AIDialectOpenAI, API: APIChat, texts: n}.Flagged(answer, most, m)
		if err == nil && !flagged {
			t.Error("the answer flags nothing")
		}
		return err
	})
}

// TestScannerReservesBeforeItTakes: a Scanner takes no more for a piece of an
// answer than what it has reserved in all, and holds no more either, whatever the
// size of the pieces. It ends with the error of a Memory that has none left.
func TestScannerReservesBeforeItTakes(t *testing.T) {
	for _, c := range longAnswers(2000) {
		for _, size := range []int{100, 1000} {
			var l ledger
			run := func(most int64) error {
				s := NewScanner(c.format, AnswerOptions{Tag: tagOf})
				l = ledger{most: most}
				step := func(work func() error) (err error) {
					if took := allocated(func() { err = work() }); took > l.reserved+fewKiB {
						t.Errorf("%s by %d: takes %d bytes, and has %d", c.name, size, took, l.reserved)
					}
					return err
				}
				for p := range slices.Chunk(c.body, size) {
					if err := step(func() error { _, err := s.FeedWith(p, l.reserve); return err }); err != nil {
						return err
					}
				}
				return step(func() error { return s.CloseWith(l.reserve) })
			}
			if err := run(1 << 40); err != nil || l.reserved > 2<<20 {
				t.Errorf("%s by %d: %v, reserved are %d", c.name, size, err, l.reserved)
			}
			for all := l.reserved; l.most > 0; {
				if err := run(min(all, l.most) / 3); !errors.Is(err, errNone) || errors.Is(err, ErrMalformed) {
					t.Errorf("%s by %d: with %d of %d bytes: %v, want %v", c.name, size, l.most, all, err, errNone)
				}
			}
		}
	}
}

// TestScannerReservesCopies: the copy of a piece with the tags of its stored IDs is
// reserved before it is made, also of a piece that is full of them, and the next one
// takes the memory of the last. The client gets each ID with its tag.
func TestScannerReservesCopies(t *testing.T) {
	responses := Format{Dialect: v1alpha1.AIDialectOpenAI, API: APIResponses, Operation: OpGenerate}
	const n = 20_000
	body := []byte(`{"output":[` + strings.Repeat(`{"id":"a"},`, n) + `{}]}`)
	want := []byte(`{"output":[` + strings.Repeat(`{"id":"a`+tagOf("a")+`"},`, n) + `{}]}`)
	var works []allocs.Work
	for _, size := range []int{100, 4 << 10, 64 << 10, len(body)} {
		works = append(works, allocs.Work{
			Name: "pieces of " + strconv.Itoa(size) + " bytes",
			// The Scanner is there before the first piece.
			Beside: 2 << 10,
			Do: func(b *allocs.Ledger) (any, int64, error) {
				s, rest := NewScanner(responses, AnswerOptions{Tag: tagOf}), want
				var out []byte
				for p := range slices.Chunk(body, size) {
					var err error
					if out, err = s.FeedWith(p, b.Reserve); err != nil {
						b.Release(b.Reserved)
						return nil, 0, err
					}
					if !bytes.HasPrefix(rest, out) {
						t.Fatalf("pieces of %d bytes: the client gets %.80q, want %.80q", size, out, rest)
					}
					rest = rest[len(out):]
				}
				if len(rest) > 0 {
					t.Errorf("pieces of %d bytes: the client does not get the last %d bytes", size, len(rest))
				}
				return []any{s, out}, b.Reserved, nil
			},
		})
	}
	allocs.CheckFirst(t, works...)
	allocs.CheckRefusals(t, works...)
}

// TestTagsOfManyIDs: an ID that an answer repeats from its request gets a tag where the
// request has named it, however many it has named and in whatever order. What it takes
// to find one among many is reserved first, and counts in Reader.Kept, but an answer
// that repeats none takes nothing for them.
func TestTagsOfManyIDs(t *testing.T) {
	const n = 20_000
	all := make([]string, n)
	for i := range all {
		all[i] = "resp_" + strconv.Itoa(i*7919%n)
	}
	whole := Format{Dialect: v1alpha1.AIDialectOpenAI, API: APIResponses, Operation: OpGenerate}
	repeats := func(id string) []byte { return []byte(`{"id":"r","previous_response_id":"` + id + `","output":[]}`) }
	read := func(t *testing.T, body []byte, o AnswerOptions) string {
		t.Helper()
		e, err := NewReader(whole, FramingNone, o).Read(body)
		if err != nil {
			t.Fatal(err)
		}
		out, err := e.Bytes()
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}
	for _, named := range [][]string{nil, all[:1], all[:fewIDs], all[:fewIDs+1], all} {
		order := slices.Clone(named)
		for _, id := range []string{"resp_-1", "resp_", "resp_" + strconv.Itoa(n), all[0], all[fewIDs-1], all[fewIDs], all[n/2], all[n-1]} {
			o, want := AnswerOptions{Tag: tagOf, StoredIDs: named}, `{"id":"r`+tagOf("r")+`","previous_response_id":"`+id
			if slices.Contains(named, id) {
				want += tagOf(id)
			}
			want += `","output":[]}`
			if got := read(t, repeats(id), o); got != want {
				t.Errorf("of %d IDs, a Reader makes %s of %q, want %s", len(named), got, id, want)
			}
			if got := string(NewScanner(whole, o).Feed(repeats(id))); got != want {
				t.Errorf("of %d IDs, a Scanner makes %s of %q, want %s", len(named), got, id, want)
			}
		}
		if !slices.Equal(named, order) {
			t.Errorf("of %d IDs, the list of the request is in another order", len(named))
		}
	}

	o := AnswerOptions{Tag: tagOf, StoredIDs: all}
	stream := streamOf(v1alpha1.AIDialectOpenAI, APIResponses)
	first := frameOf(t, FramingSSE, `{"type":"response.created","response":`+string(repeats(all[1]))+`}`)
	for name, work := range map[string]func() any{
		"a Reader":  func() any { return NewReader(stream, FramingSSE, o) },
		"a Scanner": func() any { return NewScanner(whole, o) },
	} {
		if took := allocated(func() { work() }); took > fewKiB {
			t.Errorf("%s takes %d bytes for %d IDs that the answer does not repeat", name, took, n)
		}
	}
	works := []allocs.Work{
		{Name: "a Reader", Beside: 2 << 10, Do: func(b *allocs.Ledger) (any, int64, error) {
			r := NewReader(stream, FramingSSE, o)
			for range 3 {
				if _, err := r.ReadWith(first, b.Reserve); err != nil {
					b.Release(b.Reserved)
					return nil, 0, err
				}
				if kept := r.Kept(); kept > b.Reserved {
					t.Errorf("a Reader keeps %d bytes, and has reserved %d", kept, b.Reserved)
				} else {
					b.Release(b.Reserved - kept)
				}
			}
			return r, b.Reserved, nil
		}},
		{Name: "a Scanner", Beside: 2 << 10, Do: func(b *allocs.Ledger) (any, int64, error) {
			s := NewScanner(whole, o)
			_, err := s.FeedWith(repeats(all[1]), b.Reserve)
			if err == nil {
				err = s.CloseWith(b.Reserve)
			}
			if err != nil {
				b.Release(b.Reserved)
				return nil, 0, err
			}
			return s, b.Reserved, nil
		}},
	}
	allocs.CheckFirst(t, works...)
	allocs.CheckRefusals(t, works...)
}

// TestShortFramesTakeLittle: the memory that a usual frame of a stream asks for is
// a few KiB, and that of a short answer through a Scanner too, however many output
// items it has: each is read in the memory of the last one.
func TestShortFramesTakeLittle(t *testing.T) {
	const most = 40 << 10
	for _, f := range answerFixtures() {
		if f.framing() == FramingNone {
			continue
		}
		r := NewReader(f.format(), f.framing(), AnswerOptions{Tag: tagOf, Runs: true})
		for i, frame := range frames(t, f.framing(), f.body(t)) {
			if l := (ledger{most: 1 << 40}); len(frame) < 1000 {
				if _, err := r.ReadWith(frame, l.reserve); err != nil || l.reserved > most {
					t.Errorf("%s: frame %d of %d bytes asks for %d, %v", f.file, i, len(frame), l.reserved, err)
				}
			}
		}
	}
	item := `{"type":"message","id":"m","content":[{"type":"output_text","text":"` + strings.Repeat("a", 500) + `"}]},`
	body := []byte(`{"id":"r","output":[` + strings.Repeat(item, 200) + `{}],"status":"completed"}`)
	s, l := NewScanner(Format{Dialect: v1alpha1.AIDialectOpenAI, API: APIResponses, Operation: OpGenerate}, AnswerOptions{}), ledger{most: 1 << 40}
	for p := range slices.Chunk(body, 1000) {
		if _, err := s.FeedWith(p, l.reserve); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.CloseWith(l.reserve); err != nil || l.reserved > 80<<10 {
		t.Errorf("an answer of %d bytes in 200 items asks for %d, %v", len(body), l.reserved, err)
	}
}

// TestKept: a Reader and a Translator hold no more between two frames than Kept
// says, which is little for a usual stream, and nothing of the last frame. With
// the runs of an answer it counts what their maps have grown to.
func TestKept(t *testing.T) {
	const slack = 2 << 10
	for _, c := range openings() {
		framing := c.format.Framing("")
		var r *Reader
		if got := allocs.Held(func() any {
			r = NewReader(c.format, framing, AnswerOptions{Runs: true})
			for i := range maxEntries / 2 {
				if _, err := r.Read(frameOf(t, framing, c.begin(i))); err != nil {
					t.Fatal(err)
				}
			}
			return r
		}); got > r.Kept()+slack {
			t.Errorf("%s: a Reader with open parts holds %d bytes, and says %d", c.name, got, r.Kept())
		}
		for i := range maxEntries / 2 {
			if _, err := r.Read(frameOf(t, framing, c.end(i))); err != nil {
				t.Fatal(err)
			}
		}
		if r.Kept() < entryBytes*maxEntries/2 {
			t.Errorf("%s: with %d parts that have ended a Reader says %d bytes, and a map keeps its room", c.name, maxEntries/2, r.Kept())
		}
	}
	large := frameOf(t, FramingSSE, `{"choices":[{"index":0,"delta":{"content":"`+strings.Repeat("a", 1<<20)+`"}}],"added":[`+strings.Repeat("1,", 1<<17)+`1]}`)
	var r *Reader
	var tr *Translator
	for name, read := range map[string]func() any{
		"Reader": func() any {
			r = NewReader(streamOf(v1alpha1.AIDialectOpenAI, APIChat), FramingSSE, AnswerOptions{Runs: true})
			if _, err := r.Read(bytes.Clone(large)); err != nil {
				t.Fatal(err)
			}
			return r
		},
		"Translator": func() any {
			tr = NewTranslator(answerOf(v1alpha1.AIDialectMistral, true), FramingSSE, options())
			if _, err := tr.Read(bytes.Clone(large)); err != nil {
				t.Fatal(err)
			}
			return tr
		},
	} {
		if got := allocs.Held(read); got > 40<<10 {
			t.Errorf("a %s that has let go of a frame of %d bytes holds %d", name, len(large), got)
		}
	}
	if r.Kept() > 40<<10 || tr.Kept() > 60<<10 {
		t.Errorf("Kept says %d for a Reader and %d for a Translator that have little open", r.Kept(), tr.Kept())
	}
}
