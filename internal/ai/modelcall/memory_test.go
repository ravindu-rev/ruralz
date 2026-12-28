// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package modelcall_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall/modelcalltest"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
)

// message is a request, or an answer to it, whose body has the word that a Policy
// replaces.
type message struct {
	name string
	// request asks for the answer, whose Content-Type is contentType, or is empty for a
	// message that is a request itself.
	request, contentType, body string
}

// messages are requests and answers of some 200 KiB, among them those that take most
// memory for their length.
func messages() []message {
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
	stream := chatStream().request.Body
	var runs strings.Builder
	for i := range 2000 {
		runs.WriteString(piece(i%500, "a secret "))
	}
	return []message{
		{"a long text", "", "", turns(turn(`"` + strings.Repeat(long, 200) + `"`))},
		{"a text with escape sequences", "", "", turns(turn(`"` + strings.Repeat(escaped, 14<<10) + `"`))},
		{"many short messages", "", "", turns(strings.Repeat(turn(`"secret"`)+",", 5000) + turn(`"a"`))},
		{"many parts", "", "", turns(turn(`[` + strings.Repeat(`{"type":"text","text":"secret"},`, 6000) + `{"type":"text","text":"a"}]`))},
		{"an answer", chat, "application/json", `{"choices":[` + choice(strings.Repeat(escaped, 14<<10)) + `]}`},
		{"an answer with many texts", chat, "application/json", `{"choices":[` + strings.Repeat(choice("secret")+",", 3000) + choice("a") + `]}`},
		{"a stream of one run", stream, sse, strings.Repeat(piece(0, long), 200) + "data: [DONE]\n\n"},
		{"a stream of one event", stream, sse, piece(0, strings.Repeat(long, 200)) + "data: [DONE]\n\n"},
		{"a stream with escape sequences", stream, sse, strings.Repeat(piece(0, strings.Repeat(escaped, 80)), 200)},
		{"a stream of many runs", stream, sse, runs.String()},
		{"a stream with texts that are no pieces", stream, sse, strings.Repeat(`data: {"choices":[],"added":["`+escaped+`",`+strings.Repeat(" ", 1<<10)+"\ndata: 1]}\n\n", 150)},
	}
}

// exchange returns the Exchange with the message, all of whose body is on the budget.
func (m message) exchange(tb testing.TB, body string) *modelcalltest.Exchange {
	tb.Helper()
	request := m.request
	if request == "" {
		request = chat
	}
	x := modelcalltest.New(tb, modelcalltest.Request{Body: request})
	if m.request != "" {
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
	if m.request == "" {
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
// for it, as a Policy does. Without room for one it gives up, and left is then the
// most that the list of the changes before that one takes.
func (m message) police(tb testing.TB, x *modelcalltest.Exchange) (left int64, err error) {
	tb.Helper()
	texts, err := m.read(tb, x)
	if err != nil {
		return 0, err
	}
	changes, made := 0, int64(0)
	defer func() { x.Release(made) }()
	for text := range texts.All() {
		if !bytes.Contains(text.Bytes(), []byte("secret")) {
			continue
		}
		n := jsonval.AllocSize(int64(len(text.Bytes())), false)
		if err := x.Reserve(n); err != nil {
			return max(int64(changes)*2*32*5/4, 8*32), err
		}
		made += n
		text.Set(bytes.ReplaceAll(text.Bytes(), []byte("secret"), []byte("[X]")))
		changes++
	}
	return 0, texts.Apply(tb.Context(), x)
}

// changed checks that every word of the message is replaced, in what somebody reads who
// puts the pieces of a stream together.
func (m message) changed(tb testing.TB, x *modelcalltest.Exchange) {
	tb.Helper()
	texts, err := m.read(tb, x)
	if err != nil {
		tb.Fatal(err)
	}
	var all bytes.Buffer
	for text := range texts.All() {
		all.Write(text.Bytes())
	}
	if n, want := bytes.Count(all.Bytes(), []byte("[X]")), strings.Count(m.body, "secret"); n != want || bytes.Contains(all.Bytes(), []byte("secret")) {
		tb.Errorf("%d words are replaced, want %d, in %.200q", n, want, all.Bytes())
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
	for _, m := range messages() {
		t.Run(m.name, func(t *testing.T) {
			x := m.exchange(t, m.body)
			// What is there counts as reserved: what goes of it is below nothing.
			x.Budget.Reserved, x.Budget.Heap = 0, allocs.Watch()
			// The second Policy reads what the first one has made.
			for range 2 {
				if _, err := m.police(t, x); err != nil {
					t.Fatal(err)
				}
				x.Budget.Heap.Compare(x.Budget.Reserved)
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
// that nobody has changed, but for the list of changes that a Policy has not applied.
func TestMessageWithoutMemory(t *testing.T) {
	for _, m := range messages() {
		t.Run(m.name, func(t *testing.T) {
			whole := m.exchange(t, m.body)
			whole.Budget.Calls = 0
			if _, err := m.police(t, whole); err != nil {
				t.Fatal(err)
			}
			for after := 1; after < whole.Budget.Calls; after += 1 + after/8 {
				x := m.exchange(t, m.body)
				x.Budget.Calls, x.Budget.After = 0, after
				left, err := m.police(t, x)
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
				if more := x.Budget.Reserved - same.Budget.Reserved; more < 0 || more > left {
					t.Errorf("with %d grants of memory %d bytes stay reserved, want %d and %d for changes at most", after, x.Budget.Reserved, same.Budget.Reserved, left)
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
	for _, m := range messages() {
		t.Run(m.name, func(t *testing.T) {
			x := m.exchange(t, m.body)
			answer := m.request != ""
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
				if heap.Compare(0); x.Budget.Reserved != nothing || heap.Over > 2<<10 {
					t.Errorf("%d bytes stay reserved, and %d in use, of what the body read as", x.Budget.Reserved-nothing, heap.Over)
				}
			}
		})
	}
	modelcalltest.Aggregate(map[string]modelcall.Share{"a": {}}, "a").LetGo(nil, false)
}

// TestChunkMemory: what the Policies of onChunk have made of an event, the pieces that
// they give out behind their runs included, is reserved until the next event comes, and
// goes back then.
func TestChunkMemory(t *testing.T) {
	if modelcall.RaceEnabled {
		t.Skip("small allocations take more under the race detector")
	}
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	const runs, pieces = 100, 1000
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
	masked, late := []byte("secret[X]"), []byte("[X]")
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
		x.Budget.Heap.Compare(x.Budget.Reserved - before + int64(cap(x2.Chunk().Data())))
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
	if n, m := strings.Count(out.Sent[0], "secret[X]"), strings.Count(out.Sent[1], "[X]"); n != pieces || m != runs {
		t.Errorf("%d pieces and %d last ones have changed, want %d and %d", n, m, pieces, runs)
	}
	if x.Budget.Reserved != before {
		t.Errorf("%d bytes stay reserved behind the stream, want %d", x.Budget.Reserved, before)
	}
}
