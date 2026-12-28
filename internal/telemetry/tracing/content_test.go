// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package tracing

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// textOf returns a Content that is the message list with one text, and counts
// its release in n.
func textOf(n *atomic.Int64, text string) emit.Content {
	return emit.Content{
		InputMessages: []byte(`[{"role":"user","parts":[{"type":"text","content":"` + text + `"}]}]`),
		Release:       func() { n.Add(1) },
	}
}

// attempt starts the span of an attempt at a provider under a server span of
// its own, and returns both.
func attempt(tb testing.TB, tr *Tracer) (server emit.Span, up emit.ContentSpan) {
	tb.Helper()
	var d emit.Decision
	tr.Decide(nil, 1, &d)
	ctx, server := tr.StartServer(context.Background(), &d, http.MethodPost, emit.ServerAttrs{})
	_, s := tr.StartUpstream(ctx, catalog.UpstreamSpanName("ai-chat"), emit.UpstreamAttrs{Attempt: 1})
	up, ok := s.(emit.ContentSpan)
	if !ok {
		tb.Fatalf("the span of an attempt is a %T, which takes no text", s)
	}
	return server, up
}

// TestContentAttributes: a span is exported with its text, whole and in the
// structure of its JSON, and no other span of the request has any of it.
func TestContentAttributes(t *testing.T) {
	tr, mem := newMemTracer(t, Options{})
	server, up := attempt(t, tr)
	long := strings.Repeat("a long prompt ", 2000)
	var released atomic.Int64
	up.SetContent(emit.Content{
		SystemInstructions: []byte(`[{"type":"text","content":"be brief"}]`),
		InputMessages:      []byte(`[{"role":"user","parts":[{"type":"text","content":"` + long + `"}]}]`),
		OutputMessages:     []byte(`[{"role":"assistant","parts":[{"type":"tool_call","id":"c1","name":"f","arguments":{"n":1}}]}]`),
		Release:            func() { released.Add(1) },
	})
	up.End(http.StatusOK, "", "")
	server.End(http.StatusOK, "", "")
	if n := released.Load(); n != 0 {
		t.Fatalf("the text was released %d times before its export", n)
	}
	spans := flushed(t.Context(), t, tr, mem)
	if n := released.Load(); n != 1 {
		t.Errorf("the text was released %d times, want once", n)
	}
	got, ok := byName(spans, catalog.UpstreamSpanName("ai-chat"))
	if !ok {
		t.Fatalf("spans %v", names(spans))
	}
	str, kv := attribute.StringValue, func(k string, v attribute.Value) attribute.KeyValue {
		return attribute.KeyValue{Key: attribute.Key(k), Value: v}
	}
	text := func(s string) attribute.Value {
		return attribute.MapValue(kv("type", str("text")), kv("content", str(s)))
	}
	message := func(role string, parts ...attribute.Value) attribute.Value {
		return attribute.MapValue(kv("role", str(role)), kv("parts", attribute.SliceValue(parts...)))
	}
	for key, want := range map[attribute.Key]attribute.Value{
		catalog.AttrGenAISystemInstructions: attribute.SliceValue(text("be brief")),
		catalog.AttrGenAIInputMessages:      attribute.SliceValue(message("user", text(long))),
		catalog.AttrGenAIOutputMessages: attribute.SliceValue(message("assistant", attribute.MapValue(
			kv("type", str("tool_call")), kv("id", str("c1")), kv("name", str("f")),
			kv("arguments", attribute.MapValue(kv("n", attribute.Int64Value(1)))),
		))),
	} {
		if v := attrs(got)[key]; v != want {
			t.Errorf("%s = %s, want %s", key, v.String(), want.String())
		}
	}
	if v := attrs(got)[catalog.AttrAttempt]; v.AsInt64() != 1 {
		t.Errorf("the span lost its other attributes: %v", got.Attributes)
	}
	srv, _ := byName(spans, http.MethodPost)
	for _, a := range srv.Attributes {
		if a.Value.Type() == attribute.SLICE || a.Value.Type() == attribute.MAP {
			t.Errorf("the server span has %s", a.Key)
		}
	}
}

// TestContentSpans: the spans of a request that is not sampled, and of any
// request while nothing exports them, take no text, so nobody makes one for
// them.
func TestContentSpans(t *testing.T) {
	tr := newTracer(t, Options{})
	spans := func(d *emit.Decision) []emit.Span {
		ctx, server := tr.StartServer(context.Background(), d, http.MethodPost, emit.ServerAttrs{})
		_, up := tr.StartUpstream(ctx, "u", emit.UpstreamAttrs{})
		return []emit.Span{server, up}
	}
	var sampled, unsampled emit.Decision
	tr.Decide(nil, 1, &sampled)
	tr.Decide(nil, 0, &unsampled)
	for _, s := range spans(&sampled) {
		if _, ok := s.(emit.ContentSpan); ok {
			t.Errorf("without an exporter: a %T takes text", s)
		}
	}
	tr.SetExporter(discardExporter{})
	for _, s := range spans(&unsampled) {
		if _, ok := s.(emit.ContentSpan); ok {
			t.Errorf("a request that is not sampled: a %T takes text", s)
		}
	}
}

// TestAwaitedContent: a span that waits for its text is exported once it has ended
// and the text is there, whichever comes first, as it was at its end.
func TestAwaitedContent(t *testing.T) {
	const text = "a late answer"
	for _, c := range []struct {
		name string
		// before and after are the texts that come before the end of the span and
		// behind it, nil for none.
		before, after *emit.Content
		exported      bool
		want          string
	}{
		{"a text behind the end", nil, &emit.Content{InputMessages: []byte(`[{"content":"` + text + `"}]`)}, true, text},
		{"a text before the end", &emit.Content{InputMessages: []byte(`[{"content":"` + text + `"}]`)}, nil, true, text},
		{"no text behind the end", nil, &emit.Content{}, true, ""},
		{"no text before the end", &emit.Content{}, nil, true, ""},
		{"nobody has said yet", nil, nil, false, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			tr, mem := newMemTracer(t, Options{})
			_, up := attempt(t, tr)
			up.Await()
			if c.before != nil {
				up.SetContent(*c.before)
			}
			up.SetAttr(catalog.AttrAICandidate, slog.StringValue("backup"))
			up.End(http.StatusBadGateway, "", "reset")
			ended := time.Now()
			if got := flushed(t.Context(), t, tr, mem); (len(got) > 0) != (c.before != nil) {
				t.Errorf("%d spans are exported before the text comes", len(got))
			}
			for !time.Now().After(ended) {
				// The text comes later than the end, by the clock of the span.
				runtime.Gosched()
			}
			if c.after != nil {
				up.SetContent(*c.after)
			}
			spans := flushed(t.Context(), t, tr, mem)
			if (len(spans) == 1) != c.exported || len(spans) > 1 {
				t.Fatalf("%d spans are exported", len(spans))
			}
			if !c.exported {
				return
			}
			s := spans[0]
			if s.EndTime.After(ended) || s.EndTime.Before(s.StartTime) {
				t.Errorf("the span runs from %s to %s, and ended before %s", s.StartTime, s.EndTime, ended)
			}
			got := attrs(s)
			if got[catalog.AttrAICandidate].AsString() != "backup" || got["error.type"].AsString() != "reset" || s.Status.Code != codes.Error {
				t.Errorf("the span has the attributes %v and the status %v", s.Attributes, s.Status)
			}
			if v, ok := got[catalog.AttrGenAIInputMessages]; ok != (c.want != "") || !strings.Contains(v.String(), c.want) {
				t.Errorf("the span has the text %s, want %q", v.String(), c.want)
			}
		})
	}
}

// TestContentIsReleased: whatever becomes of a span, the memory of its text is
// given back, and once.
func TestContentIsReleased(t *testing.T) {
	newTracerOf := func(t *testing.T, o Options, exp sdktrace.SpanExporter) *Tracer {
		tr, err := New(o)
		if err != nil {
			t.Fatal(err)
		}
		tr.SetExporter(exp)
		return tr
	}
	stop := func(tr *Tracer) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = tr.Shutdown(ctx)
	}
	for _, c := range []struct {
		name string
		// run ends spans with the texts that n counts and returns how many
		// texts there were.
		run func(t *testing.T, n *atomic.Int64) int64
	}{
		{"exported", func(t *testing.T, n *atomic.Int64) int64 {
			tr := newTracerOf(t, Options{}, discardExporter{})
			_, up := attempt(t, tr)
			up.SetContent(textOf(n, "a"))
			up.End(0, "", "")
			stop(tr)
			return 1
		}},
		{"the export fails", func(t *testing.T, n *atomic.Int64) int64 {
			exp := newRecordExporter()
			exp.fail.Store(true)
			tr := newTracerOf(t, Options{}, exp)
			_, up := attempt(t, tr)
			up.SetContent(textOf(n, "a"))
			up.End(0, "", "")
			stop(tr)
			return 1
		}},
		{"the exporter is gone", func(t *testing.T, n *atomic.Int64) int64 {
			tr := newTracerOf(t, Options{}, discardExporter{})
			_, up := attempt(t, tr)
			up.SetContent(textOf(n, "a"))
			tr.SetExporter(nil)
			up.End(0, "", "")
			stop(tr)
			return 1
		}},
		{"the queue is full", func(t *testing.T, n *atomic.Int64) int64 {
			exp := newRecordExporter()
			exp.block = make(chan struct{})
			tr := newTracerOf(t, Options{QueueSize: 1, BatchSize: 1}, exp)
			for range 5 {
				_, up := attempt(t, tr)
				up.SetContent(textOf(n, "a"))
				up.End(0, "", "")
			}
			// One is in the export that waits and one in the queue, at the most.
			if got := n.Load(); got < 3 {
				t.Errorf("%d texts of dropped spans released, want 3 or more", got)
			}
			close(exp.block)
			stop(tr)
			return 5
		}},
		{"the Node has stopped", func(t *testing.T, n *atomic.Int64) int64 {
			tr := newTracerOf(t, Options{}, discardExporter{})
			_, up := attempt(t, tr)
			up.SetContent(textOf(n, "a"))
			stop(tr)
			up.End(0, "", "")
			return 1
		}},
		{"the Processor has stopped", func(t *testing.T, n *atomic.Int64) int64 {
			tr := newTracerOf(t, Options{}, discardExporter{})
			_, up := attempt(t, tr)
			up.SetContent(textOf(n, "a"))
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := tr.proc.Shutdown(ctx); err != nil {
				t.Fatal(err)
			}
			up.End(0, "", "")
			return 1
		}},
		{"left in the queue when the Node stops", func(t *testing.T, n *atomic.Int64) int64 {
			tr := newTracerOf(t, Options{}, discardExporter{})
			for range 3 {
				_, up := attempt(t, tr)
				up.SetContent(textOf(n, "a"))
				up.End(0, "", "")
			}
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			_ = tr.Shutdown(ctx)
			return 3
		}},
		{"replaced", func(t *testing.T, n *atomic.Int64) int64 {
			tr := newTracerOf(t, Options{}, discardExporter{})
			_, up := attempt(t, tr)
			up.SetContent(textOf(n, "a"))
			up.SetContent(textOf(n, "b"))
			if got := n.Load(); got != 1 {
				t.Errorf("%d texts released once the second has replaced the first, want 1", got)
			}
			up.End(0, "", "")
			stop(tr)
			return 2
		}},
		{"awaited and set after the end", func(t *testing.T, n *atomic.Int64) int64 {
			tr := newTracerOf(t, Options{}, discardExporter{})
			_, up := attempt(t, tr)
			up.Await()
			up.End(0, "", "")
			up.SetContent(textOf(n, "a"))
			stop(tr)
			// Nothing waits for another one.
			up.SetContent(textOf(n, "b"))
			return 2
		}},
		{"awaited and set once the Node has stopped", func(t *testing.T, n *atomic.Int64) int64 {
			tr := newTracerOf(t, Options{}, discardExporter{})
			_, up := attempt(t, tr)
			up.Await()
			up.End(0, "", "")
			stop(tr)
			up.SetContent(textOf(n, "a"))
			return 1
		}},
		{"awaited and empty", func(t *testing.T, n *atomic.Int64) int64 {
			tr := newTracerOf(t, Options{}, discardExporter{})
			_, up := attempt(t, tr)
			up.Await()
			up.SetContent(emit.Content{Release: func() { n.Add(1) }})
			up.End(0, "", "")
			stop(tr)
			return 1
		}},
		{"set after the end", func(t *testing.T, n *atomic.Int64) int64 {
			tr := newTracerOf(t, Options{}, discardExporter{})
			_, up := attempt(t, tr)
			up.End(0, "", "")
			up.SetContent(textOf(n, "a"))
			if got := n.Load(); got != 1 {
				t.Errorf("the text of an ended span is released %d times, want once", got)
			}
			stop(tr)
			return 1
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			var n atomic.Int64
			if want := c.run(t, &n); n.Load() != want {
				t.Errorf("released %d times, want %d", n.Load(), want)
			}
		})
	}
	t.Run("no release to call", func(t *testing.T) {
		tr := newTracerOf(t, Options{}, discardExporter{})
		_, up := attempt(t, tr)
		up.SetContent(emit.Content{InputMessages: []byte(`[]`)})
		up.End(0, "", "")
		stop(tr)
	})
}

// TestContentOfConcurrentSpans: each of many spans that end at once is exported
// with its own text.
func TestContentOfConcurrentSpans(t *testing.T) {
	tr, mem := newMemTracer(t, Options{BatchSize: 7})
	var (
		released atomic.Int64
		wg       sync.WaitGroup
	)
	for g := range 8 {
		wg.Go(func() {
			for i := range 25 {
				_, up := attempt(t, tr)
				id := up.SpanID()
				up.SetContent(textOf(&released, attributeID(id)))
				if (g+i)%5 == 0 {
					// Its neighbors have none.
					_, plain := attempt(t, tr)
					plain.End(0, "", "")
				}
				up.End(0, "", "")
			}
		})
	}
	wg.Wait()
	texts := 0
	for _, s := range flushed(t.Context(), t, tr, mem) {
		v, ok := attrs(s)[catalog.AttrGenAIInputMessages]
		if !ok {
			continue
		}
		texts++
		if id := attributeID(s.SpanContext.SpanID()); !strings.Contains(v.String(), id) {
			t.Fatalf("the span %s has the text %s", id, v.String())
		}
	}
	if texts != 200 || released.Load() != 200 {
		t.Errorf("%d spans with text, %d released, want 200 of each", texts, released.Load())
	}
	if n := tr.proc.texts.n.Load(); n != 0 || len(tr.proc.texts.m) != 0 {
		t.Errorf("%d texts of ended spans are still held", n)
	}
}

// attributeID writes a span ID as letters.
func attributeID(id [8]byte) string {
	const hex = "0123456789abcdef"
	out := make([]byte, 0, 2*len(id))
	for _, b := range id {
		out = append(out, hex[b>>4], hex[b&15])
	}
	return string(out)
}

// withText returns an ended span whose text weighs about weight, counted in n.
func withText(n *atomic.Int64, size int) sdktrace.ReadOnlySpan {
	return &contentSpan{
		ReadOnlySpan: tracetest.SpanStub{Name: "text"}.Snapshot(),
		content:      &content{textOf(n, strings.Repeat("a", size))},
	}
}

// TestExportMessages: a batch leaves in messages of at most about 1 MiB of text,
// a span with more in one of its own, and a batch without text in one.
func TestExportMessages(t *testing.T) {
	const size = messageWeight / 4
	for _, c := range []struct {
		name  string
		texts []int
		want  []int
	}{
		{"no text", []int{0, 0, 0, 0, 0, 0}, []int{6}},
		{"little text", []int{100, 0, 100, 0}, []int{4}},
		{"text for two messages", []int{size, size, size, size, 0, size}, []int{3, 3}},
		{"spans without text ride along", []int{0, size, 0, size, 0, size, 0, size, 0}, []int{7, 2}},
		{"one too large for any", []int{10, 5 * size, 10}, []int{1, 1, 1}},
		{"all too large", []int{5 * size, 5 * size}, []int{1, 1}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newProcFixture(t, ProcessorOptions{})
			var released atomic.Int64
			texts := int64(0)
			for _, n := range c.texts {
				if n == 0 {
					f.end(ended(1, "plain"))
					continue
				}
				texts++
				f.end([]sdktrace.ReadOnlySpan{withText(&released, n)})
			}
			f.flush(t)
			if got, _ := f.exp.got(); !slices.Equal(got, c.want) {
				t.Errorf("messages of %v spans, want %v", got, c.want)
			}
			if released.Load() != texts || f.c.export.Load() != 0 {
				t.Errorf("%d of %d texts released, %d spans dropped", released.Load(), texts, f.c.export.Load())
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if len(f.errs) != 1 || f.errs[0] != nil {
				t.Errorf("OnExport was told of %v, want one export without an error", f.errs)
			}
		})
	}
}

// TestExportWeight: many small values count, since each takes memory of its own
// while a message is written, however short its text is.
func TestExportWeight(t *testing.T) {
	list := "[" + strings.Repeat("1,", 1000) + "1]"
	s := &contentSpan{content: &content{emit.Content{OutputMessages: []byte(list)}}}
	if got, want := weight(s), len(list)+1001*valueBytes; got != want {
		t.Errorf("weight = %d, want %d", got, want)
	}
	if got := weight(ended(1, "plain")[0]); got != 0 {
		t.Errorf("a span without text weighs %d, want 0", got)
	}
}

// failAt is an exporter that fails some of its messages.
type failAt struct {
	fail  map[int]error
	spans []int
}

func (e *failAt) ExportSpans(ctx context.Context, spans []sdktrace.ReadOnlySpan) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	e.spans = append(e.spans, len(spans))
	return e.fail[len(e.spans)]
}

func (*failAt) Shutdown(context.Context) error { return nil }

// TestExportMessageFails: a message that the collector refuses loses its own
// spans, and the others of the batch are sent.
func TestExportMessageFails(t *testing.T) {
	const size = messageWeight * 3 / 4
	f := newProcFixture(t, ProcessorOptions{})
	refused := errors.New("refused")
	exp := &failAt{fail: map[int]error{2: refused}}
	f.p.SetExporter(exp)
	var released atomic.Int64
	for range 3 {
		f.end([]sdktrace.ReadOnlySpan{withText(&released, size), ended(1, "plain")[0]})
	}
	f.flush(t)
	if !slices.Equal(exp.spans, []int{2, 2, 2}) || f.c.export.Load() != 2 || released.Load() != 3 {
		t.Errorf("messages %v, %d spans dropped, %d texts released; want three messages of 2, 2 dropped, 3 released",
			exp.spans, f.c.export.Load(), released.Load())
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.errs) != 1 || !errors.Is(f.errs[0], refused) {
		t.Errorf("OnExport was told of %v, want %v once", f.errs, refused)
	}
}

// TestExportMessagesShareOneBound: a collector that does not answer holds the
// worker for one export timeout and not for one per message.
func TestExportMessagesShareOneBound(t *testing.T) {
	const size = messageWeight * 3 / 4
	f := newProcFixture(t, ProcessorOptions{ExportTimeout: 20 * time.Millisecond})
	f.exp.block = make(chan struct{})
	var released atomic.Int64
	for range 4 {
		f.end([]sdktrace.ReadOnlySpan{withText(&released, size)})
	}
	done := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		done <- f.p.ForceFlush(ctx)
	}()
	// The batch interval timer is always armed; the export's bound is the
	// second timer.
	deadline := time.Now().Add(5 * time.Second)
	for f.fake.Pending() < 2 {
		if time.Now().After(deadline) {
			t.Fatal("the export never started")
		}
		time.Sleep(time.Millisecond)
	}
	f.fake.Advance(20 * time.Millisecond)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("ForceFlush: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the messages behind the first one have a bound of their own")
	}
	if f.c.export.Load() != 4 || released.Load() != 4 {
		t.Errorf("%d spans dropped, %d texts released, want 4 of each", f.c.export.Load(), released.Load())
	}
}

// TestStructured: a JSON text is an attribute value of its own structure.
func TestStructured(t *testing.T) {
	str, kv := attribute.StringValue, func(k string, v attribute.Value) attribute.KeyValue {
		return attribute.KeyValue{Key: attribute.Key(k), Value: v}
	}
	for _, c := range []struct {
		name, text string
		want       attribute.Value
	}{
		{"a string", `"caf\u00e9 \"x\"\n\ud83d\ude00"`, str("caf\u00e9 \"x\"\n\U0001F600")},
		{"an integer", `-42`, attribute.Int64Value(-42)},
		{"the largest integer", `9223372036854775807`, attribute.Int64Value(9223372036854775807)},
		{"an integer over 64 bits", `9223372036854775808`, attribute.Float64Value(9223372036854775808)},
		{"a fraction", `1.5e3`, attribute.Float64Value(1500)},
		{"a number no float holds", `1e999`, str("1e999")},
		{"true", `true`, attribute.BoolValue(true)},
		{"false", `false`, attribute.BoolValue(false)},
		{"null", `null`, attribute.Value{}},
		{"an empty array", `[]`, attribute.SliceValue()},
		{"an empty object", `{}`, attribute.MapValue()},
		{"values in an array", `[1, null, ["a"], {}]`, attribute.SliceValue(
			attribute.Int64Value(1), attribute.Value{}, attribute.SliceValue(str("a")), attribute.MapValue(),
		)},
		{"members in any order", `{"b":[],"a":{"c":1}}`, attribute.MapValue(
			kv("a", attribute.MapValue(kv("c", attribute.Int64Value(1)))), kv("b", attribute.SliceValue()),
		)},
		{"the last of two members with one name", `{"a":1,"b":2,"a":3}`, attribute.MapValue(
			kv("a", attribute.Int64Value(3)), kv("b", attribute.Int64Value(2)),
		)},
		{"no JSON", "[\"a\xff\"", str("[\"a\uFFFD\"")},
		{"an array that does not end", `[1,2`, str(`[1,2`)},
		{"an object that does not end", `{"a":{"b":1}`, str(`{"a":{"b":1}`)},
		{"nothing", ``, str("")},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := structured([]byte(c.text)); got != c.want {
				t.Errorf("structured(%s) = %s %s, want %s %s", c.text, got.Type(), got.String(), c.want.Type(), c.want.String())
			}
		})
	}
}
