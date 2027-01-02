// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package modelcall_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall/modelcalltest"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
)

// message is a request, or an answer to it, whose texts have the word that a Policy
// replaces.
type message struct {
	name string
	// request asks for the answer, or for something of the same API where the message is
	// a request itself.
	request modelcalltest.Request
	// contentType is that of an answer, and empty for a request.
	contentType, body string
}

// messages are requests and answers of some 200 KiB, among them those that take most
// memory for their length.
func messages(tb testing.TB) []message {
	tb.Helper()
	turn := func(content string) string { return `{"role":"user","content":` + content + `}` }
	turns := func(all string) string { return `{"model":"chat","messages":[` + all + `]}` }
	choice := func(content string) string {
		return `{"index":0,"message":{"role":"assistant","content":"` + content + `"}}`
	}
	piece := func(choice int, text string) string {
		return fmt.Sprintf(`data: {"choices":[{"index":%d,"delta":{"content":"%s"},"finish_reason":null}]}`+"\n\n", choice, text)
	}
	const escaped = `a \"secret\"\n`
	long := strings.Repeat("a secret ", 100)
	asked, stream, calling := modelcalltest.Request{Body: chat}, chatStream().request, pathed().request
	var runs strings.Builder
	for i := range 2000 {
		runs.WriteString(piece(i%500, "a secret "))
	}
	// The strings of the arguments of a call, in pieces that cut the word in two, and
	// under paths that have it.
	called := func(entries string) string {
		return `{"contents":[{"role":"model","parts":[{"functionCall":{"name":"f","partialArgs":[` + entries + `]}}]}]}`
	}
	var paths strings.Builder
	var strewn []string
	for i := range 500 {
		path := fmt.Sprintf("$['the secret'][%d]", i)
		paths.WriteString(strings.Repeat(partial(path, "a")+",", 5))
		strewn = append(strewn, partial(path, "a sec"), partial(path, "ret"))
	}
	return []message{
		{"a long text", asked, "", turns(turn(`"` + strings.Repeat(long, 200) + `"`))},
		{"a text with escape sequences", asked, "", turns(turn(`"` + strings.Repeat(escaped, 14<<10) + `"`))},
		{"many short messages", asked, "", turns(strings.Repeat(turn(`"secret"`)+",", 5000) + turn(`"a"`))},
		{"many parts", asked, "", turns(turn(`[` + strings.Repeat(`{"type":"text","text":"secret"},`, 6000) + `{"type":"text","text":"a"}]`))},
		{"a string in many pieces", calling, "", called(strings.Repeat(partial("$.a", "a sec")+","+partial("$.a", "ret ")+",", 1500) + partial("$.a", "b"))},
		{"many strings with paths", calling, "", called(paths.String() + partial("$.a", "b"))},
		{"an answer", asked, "application/json", `{"choices":[` + choice(strings.Repeat(escaped, 14<<10)) + `]}`},
		{"an answer with many texts", asked, "application/json", `{"choices":[` + strings.Repeat(choice("secret")+",", 3000) + choice("a") + `]}`},
		{
			"an answer in a list of pieces", asked, "application/json",
			`{"choices":[{"index":0,"message":{"role":"assistant","content":[` +
				strings.Repeat(`{"type":"text","text":"some more of a sec"},{"type":"text","text":"ret, and so on "},`, 2000) + `{"type":"text","text":"b"}]}}]}`,
		},
		{"a stream of one run", stream, sse, strings.Repeat(piece(0, long), 200) + "data: [DONE]\n\n"},
		{"a stream of one event", stream, sse, piece(0, strings.Repeat(long, 200)) + "data: [DONE]\n\n"},
		{"a stream of one event with many texts", stream, sse, `data: {"choices":[],"added":[` + strings.Repeat(`"secret",`, 10_000) + "1]}\n\ndata: [DONE]\n\n"},
		{"a stream with escape sequences", stream, sse, strings.Repeat(piece(0, strings.Repeat(escaped, 80)), 200)},
		{"a stream of many runs", stream, sse, runs.String()},
		{"a stream of strings with paths", calling, sse, pathed(strewn...).body(tb)},
		{"a stream with texts that are no pieces", stream, sse, strings.Repeat(`data: {"choices":[],"added":["`+escaped+`",`+strings.Repeat(" ", 1<<10)+"\ndata: 1]}\n\n", 150)},
		{"a stream of InvokeModel", invoked().request, events, invoked(slices.Repeat([]string{long}, 150)...).body(tb)},
		{"a stream of InvokeModel with one long piece", invoked().request, events, invoked(strings.Repeat(escaped, 10<<10)).body(tb)},
	}
}

// invoked is a streamed answer of InvokeModel, whose text comes in the pieces, which are
// the insides of JSON strings.
func invoked(pieces ...string) streamed {
	s := streams()[len(streams())-1]
	payloads := []string{
		`{"type":"message_start","message":{"id":"m1","type":"message","role":"assistant","model":"m","content":[],"stop_reason":null,"usage":{"input_tokens":1,"output_tokens":1}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
	}
	for _, piece := range pieces {
		payloads = append(payloads, `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"`+piece+`"}}`)
	}
	s.frames = chunks(append(
		payloads,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":9}}`,
		`{"type":"message_stop"}`,
	))
	return s
}

// exchange returns the Exchange with the message, all of whose body is on the budget.
func (m message) exchange(tb testing.TB, body string) *modelcalltest.Exchange {
	tb.Helper()
	x := modelcalltest.New(tb, m.request)
	if m.contentType != "" {
		x.Answer(m.contentType, "")
	}
	if err := x.Msg.SetBody(tb.Context(), []byte(body)); err != nil {
		tb.Fatal(err)
	}
	return x
}

// read returns the texts of the message, as a Policy asks for them.
func (m message) read(tb testing.TB, x *modelcalltest.Exchange) (*modelcall.Texts, error) {
	tb.Helper()
	if m.contentType == "" {
		r, err := x.Call.Request(tb.Context(), x)
		if err != nil {
			return nil, err
		}
		return r.Texts(), nil
	}
	a, err := x.Call.Answer(tb.Context(), x)
	if err != nil {
		return nil, err
	}
	return a.Texts(), nil
}

// police gives every text with the word another content, with memory from the budget
// for it, as a Policy does. Without room for one it gives up.
func (m message) police(tb testing.TB, x *modelcalltest.Exchange) error {
	tb.Helper()
	texts, err := m.read(tb, x)
	if err != nil {
		return err
	}
	defer texts.Drop()
	made := int64(0)
	defer func() { x.Release(made) }()
	for text := range texts.All() {
		if !bytes.Contains(text.Bytes(), []byte("secret")) {
			continue
		}
		n := jsonval.AllocSize(int64(len(text.Bytes())), false)
		if err := x.Reserve(n); err != nil {
			return err
		}
		made += n
		text.Set(bytes.ReplaceAll(text.Bytes(), []byte("secret"), []byte("[X]")))
	}
	return texts.Apply(tb.Context(), x)
}

// all returns what somebody reads of the message who puts the pieces of each text
// together.
func (m message) all(tb testing.TB, x *modelcalltest.Exchange) []byte {
	tb.Helper()
	texts, err := m.read(tb, x)
	if err != nil {
		tb.Fatal(err)
	}
	var all bytes.Buffer
	for text := range texts.All() {
		all.Write(text.Bytes())
	}
	return all.Bytes()
}

// changed checks that every word of the message is replaced.
func (m message) changed(tb testing.TB, x *modelcalltest.Exchange) {
	tb.Helper()
	all, want := m.all(tb, x), bytes.Count(m.all(tb, m.exchange(tb, m.body)), []byte("secret"))
	if n := bytes.Count(all, []byte("[X]")); n != want || want == 0 || bytes.Contains(all, []byte("secret")) {
		tb.Errorf("%d words are replaced, want %d, in %.200q", n, want, all)
	}
}

// TestMessageMemory: whatever a request or an answer is made of, what a Policy reads of
// it, the list of its changes and the body that is made of them are reserved before
// they are there. What the message was read as goes, with its body, when another one
// takes its place, and its bytes go back to the budget.
func TestMessageMemory(t *testing.T) {
	if modelcall.RaceEnabled {
		t.Skip("small allocations take more under the race detector")
	}
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	for _, m := range messages(t) {
		t.Run(m.name, func(t *testing.T) {
			x := m.exchange(t, m.body)
			// What is there counts as reserved: what goes of it is below nothing.
			x.Budget.Reserved, x.Budget.Heap = 0, allocs.Watch()
			// The second Policy reads what the first one has made.
			for range 2 {
				if err := m.police(t, x); err != nil {
					t.Fatal(err)
				}
				x.Budget.Heap.Measure(x.Budget.Reserved)
			}
			if over := x.Budget.Heap.Over; over > 4<<10 {
				t.Errorf("the heap is %d bytes above what is reserved", over)
			}
			m.changed(t, x)
		})
	}
}

// TestMessageWithoutMemory: wherever the budget has no room, the error is that of the
// budget, the body is as it was, and nothing more stays reserved than for a message
// that nobody has changed.
func TestMessageWithoutMemory(t *testing.T) {
	for _, m := range messages(t) {
		t.Run(m.name, func(t *testing.T) {
			whole := m.exchange(t, m.body)
			whole.Budget.Calls = 0
			if err := m.police(t, whole); err != nil {
				t.Fatal(err)
			}
			for after := 1; after < whole.Budget.Calls; after += 1 + after/8 {
				x := m.exchange(t, m.body)
				x.Budget.Calls, x.Budget.After = 0, after
				err := m.police(t, x)
				x.Budget.After = 0
				if err == nil {
					// What was refused in the end was more room than the body needs.
					m.changed(t, x)
					continue
				}
				if !errors.Is(err, filter.ErrBudget) {
					t.Fatalf("with %d grants of memory: %v, want %v", after, err, filter.ErrBudget)
				}
				if body := x.Body(t); body != m.body {
					t.Fatalf("with %d grants of memory the body is %.200q", after, body)
				}
				same := m.exchange(t, m.body)
				for _, y := range []*modelcalltest.Exchange{x, same} {
					if _, err := m.read(t, y); err != nil {
						t.Fatal(err)
					}
				}
				if x.Budget.Reserved != same.Budget.Reserved {
					t.Errorf("with %d grants of memory %d bytes stay reserved, want %d", after, x.Budget.Reserved, same.Budget.Reserved)
				}
			}
		})
	}
}

// TestLetGo: what a call keeps of a request or of an answer goes, and its memory with
// it, when the data plane says that another body takes its place. Whoever asks next
// gets what the body reads as then. The calls of a composition keep nothing of the
// Route's own messages.
func TestLetGo(t *testing.T) {
	if modelcall.RaceEnabled {
		t.Skip("small allocations take more under the race detector")
	}
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	for _, m := range messages(t) {
		t.Run(m.name, func(t *testing.T) {
			x := m.exchange(t, m.body)
			answer := m.contentType != ""
			x.Calls.LetGo(x, false)
			x.Calls.LetGo(x, true)
			nothing := x.Budget.Reserved
			heap := allocs.Watch()
			var kept int64
			for range 2 {
				if _, err := m.read(t, x); err != nil {
					t.Fatal(err)
				}
				if more := x.Budget.Reserved - nothing; more <= 0 || kept != 0 && more != kept {
					t.Errorf("%d bytes are reserved for what the body reads as, and %d the first time", more, kept)
				}
				kept = x.Budget.Reserved - nothing
				x.Calls.LetGo(x, !answer)
				if more := x.Budget.Reserved - nothing; more != kept {
					t.Errorf("%d bytes are reserved after the other body has gone, want %d", more, kept)
				}
				x.Calls.LetGo(x, answer)
				if heap.Measure(0); x.Budget.Reserved != nothing || heap.Over > 2<<10 {
					t.Errorf("%d bytes stay reserved, and %d in use, of what the body read as", x.Budget.Reserved-nothing, heap.Over)
				}
			}
		})
	}
	modelcalltest.Aggregate(map[string]modelcall.Share{"a": {}}, "a").LetGo(nil, false)
}

// replaced is a message that calls at when another body is about to take the place of its
// own.
type replaced struct {
	filter.Message
	at func()
}

// SetReservedBody implements filter.Message.
func (m replaced) SetReservedBody(ctx context.Context, b []byte, held int64) error {
	m.at()
	return m.Message.SetReservedBody(ctx, b, held)
}

// replacing is an Exchange with such a message.
type replacing struct {
	*modelcalltest.Exchange
	m replaced
}

// Message implements filter.Exchange.
func (x replacing) Message() filter.Message { return x.m }

// TestApplyLetsGo: the data plane gives the memory back of what a message reads as before
// another body takes its place, so Texts.Apply, which has made that body, holds nothing of
// it any more by then.
func TestApplyLetsGo(t *testing.T) {
	if modelcall.RaceEnabled {
		t.Skip("small allocations take more under the race detector")
	}
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	with := []byte("[X]")
	for _, m := range messages(t) {
		t.Run(m.name, func(t *testing.T) {
			x := m.exchange(t, m.body)
			x.Calls.LetGo(x, false)
			x.Calls.LetGo(x, true)
			before, heap, asked := x.Budget.Reserved, allocs.Watch(), 0
			y := replacing{x, replaced{x.Msg, func() {
				asked++
				x.Calls.LetGo(x, m.contentType != "")
				heap.Measure(x.Budget.Reserved - before)
			}}}
			var texts *modelcall.Texts
			if m.contentType == "" {
				r, err := x.Call.Request(t.Context(), y)
				if err != nil {
					t.Fatal(err)
				}
				texts = r.Texts()
			} else {
				a, err := x.Call.Answer(t.Context(), y)
				if err != nil {
					t.Fatal(err)
				}
				texts = a.Texts()
			}
			defer texts.Drop()
			for text := range texts.All() {
				if bytes.Contains(text.Bytes(), []byte("secret")) {
					text.Set(with)
				}
			}
			if err := texts.Apply(t.Context(), y); err != nil || asked != 1 {
				t.Fatalf("Apply() = %v, which puts %d bodies in", err, asked)
			}
			if over := heap.Over; over > 4<<10 {
				t.Errorf("the heap is %d bytes above what is reserved as the new body takes its place", over)
			}
			if all := m.all(t, x); bytes.Contains(all, []byte("secret")) || !bytes.Contains(all, with) {
				t.Errorf("the message reads as %.200q behind that", all)
			}
		})
	}
}

// TestChunkMemory: what the Policies of onChunk have made of an event, the pieces that
// they give out behind their runs included, is reserved until the next event comes, and
// goes back then: many short ones, and one long text that was held back.
func TestChunkMemory(t *testing.T) {
	if modelcall.RaceEnabled {
		t.Skip("small allocations take more under the race detector")
	}
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	for _, c := range []struct {
		runs, pieces int
		late         string
	}{{100, 1000, "[X]"}, {1, 1, strings.Repeat("[X] \"b\" ", 40<<10)}} {
		t.Run(fmt.Sprintf("%d runs", c.runs), func(t *testing.T) { checkChunkMemory(t, c.runs, c.pieces, c.late) })
	}
}

// checkChunkMemory is TestChunkMemory for an event with the pieces of the runs, each of
// which ends with the text last.
func checkChunkMemory(t *testing.T, runs, pieces int, last string) {
	t.Helper()
	call := func(i int) string {
		return fmt.Sprintf(`{"index":%d,"function":{"arguments":"secre"}}`, i%runs)
	}
	var starts strings.Builder
	for i := range pieces - 1 {
		starts.WriteString(call(i) + ",")
	}
	event := func(delta, reason string) string {
		return `data: {"choices":[{"index":0,"delta":` + delta + `,"finish_reason":` + reason + "}]}\n\n"
	}
	body := event(`{"tool_calls":[`+starts.String()+call(pieces-1)+`]}`, "null") + event(`{}`, `"tool_calls"`) + "data: [DONE]\n\n"

	x := modelcalltest.New(t, chatStream().request)
	// The Policies' own content is there before anything is counted.
	masked, late := []byte("secret[X]"), []byte(last)
	first := onChunk(func(text *modelcall.Text) {
		switch {
		case text.Name:
		case !text.Last:
			text.Set(masked)
		default:
			text.Set(late)
		}
	})
	var before int64
	measured := 0
	start := handler(func(context.Context, filter.Exchange) filter.Result {
		if measured == 0 {
			before = x.Budget.Reserved
		}
		if x.Budget.Reserved != before {
			t.Errorf("%d bytes are reserved at the start of an event, want %d", x.Budget.Reserved, before)
		}
		x.Budget.Heap = allocs.Watch()
		return filter.Next()
	})
	end := handler(func(_ context.Context, x2 filter.Exchange) filter.Result {
		// The bytes of the event itself are those of the source of the stream.
		x.Budget.Heap.Measure(x.Budget.Reserved - before + int64(cap(x2.Chunk().Data())))
		if over := x.Budget.Heap.Over; over > 2<<10 {
			t.Errorf("the heap is %d bytes above what is reserved in event %d", over, measured)
		}
		x.Budget.Heap = nil
		measured++
		return filter.Next()
	})
	out := x.Stream(t.Context(), t, sse, body, start, first, first, end)
	if out.Undecided != nil || measured != 3 {
		t.Fatalf("the stream has %d events and ended with %+v", measured, out.Undecided)
	}
	wantLast := runs * strings.Count(last, "[X]")
	if n, m := strings.Count(out.Sent[0], "secret[X]"), strings.Count(out.Sent[1], "[X]"); n != pieces || m != wantLast {
		t.Errorf("%d pieces have changed, and the last ones have %d markers, want %d and %d", n, m, pieces, wantLast)
	}
	if x.Budget.Reserved != before {
		t.Errorf("%d bytes stay reserved behind the stream, want %d", x.Budget.Reserved, before)
	}
}

// TestPathsTakeMemory: the runs that end with an event, their paths, and what the
// Policies have made of these before a Plugin has written the event anew, take no more
// memory than is reserved for them.
func TestPathsTakeMemory(t *testing.T) {
	if modelcall.RaceEnabled {
		t.Skip("small allocations take more under the race detector")
	}
	const strs = 500
	var starts, ends []string
	for i := range strs {
		entry := partial(fmt.Sprintf(`$['the secret \u00e9'][%d]`, i), "a")
		starts, ends = append(starts, entry), append(ends, strings.Replace(entry, `,"willContinue":true`, "", 1))
	}
	s := pathed(strings.Join(starts, ","), strings.Join(ends, ","), strings.Join(starts, ","))
	x := modelcalltest.New(t, s.request)
	most := int64(0)
	measured := handler(func(_ context.Context, y filter.Exchange) filter.Result {
		// The source of the stream reads what a Plugin has written, with memory of its own.
		y.Chunk().Value()
		asked := int64(0)
		x.Budget.Full = func(n int64) bool {
			asked += n
			return false
		}
		var err error
		took := int64(allocs.Bytes(func() { _, err = modelcall.ChunkOf(y) })) //nolint:gosec // a test allocates less than MaxInt64 bytes
		if x.Budget.Full = nil; err != nil {
			return filter.Undecided("RZ-AI-014", err)
		}
		if took > asked+1<<10 || asked > 2*took+4<<10 {
			t.Errorf("the chunk takes %d bytes, and %d are reserved", took, asked)
		}
		most = max(most, took)
		return filter.Next()
	})
	spaced := rewriting(func(data []byte) []byte { return bytes.ReplaceAll(data, []byte(`"parts":[`), []byte(`"parts": [`)) })
	out := x.Stream(t.Context(), t, sse, s.body(t), measured, renaming("secret", "[X]"), measured, spaced, measured, measured)
	if out.Undecided != nil {
		t.Fatalf("a Policy cannot decide: %v", out.Undecided.Err)
	}
	if all := strings.Join(out.Sent, ""); strings.Contains(all, "secret") || strings.Count(all, "[X]") != 3*strs {
		t.Errorf("the client gets %.500q", all)
	}
	if most < strs*int64(len("$['the [X]'][100]")) {
		t.Errorf("no chunk takes more than %d bytes for %d paths", most, strs)
	}
	if held := x.Budget.Reserved; held != kept(t, x) {
		t.Errorf("%d bytes stay reserved, want the %d of the request", held, kept(t, x))
	}
}

// TestEscapedEventTakesMemory: what the longest text of an event with escape sequences
// reads as is reserved before a Policy reads it, once for all Policies, and goes back
// with the event. Without room for it no Policy gets the event.
func TestEscapedEventTakesMemory(t *testing.T) {
	const escaped = `a \"word\"\n`
	event := func(n int) string {
		return `data: {"choices":[{"index":0,"delta":{"content":"` + strings.Repeat(escaped, n) + `"}}]}` + "\n\n"
	}
	body := event(10_000) + event(3) + event(5000) + "data: [DONE]\n\n"
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))

	x := modelcalltest.New(t, chatStream().request)
	before, seen := x.Budget.Reserved, []int64(nil)
	reads := handler(func(_ context.Context, y filter.Exchange) filter.Result {
		c, err := modelcall.ChunkOf(y)
		if err != nil {
			return filter.Undecided("RZ-AI-014", err)
		}
		if held := x.Budget.Reserved - before; len(seen) == 0 || seen[len(seen)-1] != held {
			seen = append(seen, held)
		}
		var most int
		took := int64(allocs.Bytes(func() { //nolint:gosec // a test allocates less than MaxInt64 bytes
			for text := range c.Texts().All() {
				most = max(most, len(text.Bytes()))
			}
		}))
		if held := x.Budget.Reserved - before; took > held+2<<10 && !modelcall.RaceEnabled {
			t.Errorf("a text of %d bytes takes %d to read, and %d are reserved", most, took, held)
		}
		return filter.Next()
	})
	if out := x.Stream(t.Context(), t, sse, body, reads, reads); out.Undecided != nil {
		t.Fatalf("a Policy cannot read an event: %v", out.Undecided.Err)
	}
	long := int64(10_000 * len(escaped))
	if len(seen) < 3 || seen[0] < long || seen[1] != 0 || seen[2] < long/2 || seen[2] >= long {
		t.Errorf("%d bytes are reserved for the events, want %d for the first, none for the second and half for the third", seen, long)
	}
	if x.Budget.Reserved != before {
		t.Errorf("%d bytes stay reserved behind the stream", x.Budget.Reserved-before)
	}

	x = modelcalltest.New(t, chatStream().request)
	x.Budget.Exhausted = true
	if out := x.Stream(t.Context(), t, sse, body, reads); out.Undecided == nil || !errors.Is(out.Undecided.Err, filter.ErrBudget) {
		t.Errorf("without memory the Policy gets %+v, want %v", out.Undecided, filter.ErrBudget)
	}
	if x.Budget.Reserved != before {
		t.Errorf("%d bytes stay reserved without memory", x.Budget.Reserved-before)
	}
}
