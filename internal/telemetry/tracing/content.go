// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package tracing

import (
	"bytes"
	"cmp"
	"context"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"

	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"

	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

var _ emit.ContentSpan = (*span)(nil)

// Await implements emit.ContentSpan.
func (s *span) Await() { s.awaits = !s.ended }

// SetContent gives the span its text. It stays beside the SDK's span, whose
// limit of a few hundred characters holds for every string in a structured
// value too.
func (s *span) SetContent(c emit.Content) {
	s.forget()
	awaited := s.awaits && s.ended
	s.awaits = false
	switch text := (&content{Content: c}); {
	case c.Empty(), s.ended && !awaited:
		text.release()
	default:
		s.content = text
	}
	if awaited {
		s.finish()
	}
}

// end ends the span, or has it wait for its text as it is now.
func (s *span) end() {
	s.ended = true
	if s.awaits {
		s.stamp()
		return
	}
	s.finish()
}

// finish sends the span on its way: to the spans that wait for the end of their
// attempt, or out.
func (s *span) finish() {
	if !s.out.takes(s) {
		s.export()
	}
}

// export ends the SDK's span, and its text goes with it: the processor finds
// the text under the span's ID while the SDK hands it the ended span.
func (s *span) export() {
	c := s.content
	s.content = nil
	if c != nil {
		s.out.proc.texts.put(s.id, c)
	}
	if s.over.IsZero() {
		s.sdk.End()
	} else {
		s.sdk.End(trace.WithTimestamp(s.over))
	}
	if c == nil {
		return
	}
	// A tracer provider that is shut down hands an ended span to nobody.
	if c = s.out.proc.texts.take(s.id); c != nil {
		c.release()
	}
}

// content is the text of one span with the memory reserved for it.
type content struct{ emit.Content }

// release gives the memory back.
func (c *content) release() {
	if c.Release != nil {
		c.Release()
	}
}

// texts holds the text of the spans that are ending right now, by their IDs. A
// span without text costs its end one atomic load.
type texts struct {
	n  atomic.Int64
	mu sync.Mutex
	m  map[[8]byte]*content
}

// put holds c for the span id.
func (t *texts) put(id [8]byte, c *content) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.m == nil {
		t.m = map[[8]byte]*content{}
	}
	t.m[id] = c
	t.n.Store(int64(len(t.m)))
}

// take returns what is held for the span id, once, and nil for a span without
// text.
func (t *texts) take(id [8]byte) *content {
	if t.n.Load() == 0 {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	c := t.m[id]
	delete(t.m, id)
	t.n.Store(int64(len(t.m)))
	return c
}

// contentSpan is an ended span with its text.
type contentSpan struct {
	sdktrace.ReadOnlySpan
	content *content
}

// releaseText gives back the memory of the text of an ended span, once that is
// exported or dropped.
func releaseText(s sdktrace.ReadOnlySpan) {
	if c, ok := s.(*contentSpan); ok {
		c.content.release()
	}
}

// Attributes returns the attributes of the span with those of its text. An
// exporter asks for them while it writes a message and keeps none, so a text is
// a structured value in no more than one message at a time.
func (s *contentSpan) Attributes() []attribute.KeyValue {
	out := slices.Clip(s.ReadOnlySpan.Attributes())
	for _, a := range [...]struct {
		key  string
		text []byte
	}{
		{catalog.AttrGenAISystemInstructions, s.content.SystemInstructions},
		{catalog.AttrGenAIInputMessages, s.content.InputMessages},
		{catalog.AttrGenAIOutputMessages, s.content.OutputMessages},
	} {
		if len(a.text) > 0 {
			out = append(out, attribute.KeyValue{Key: attribute.Key(a.key), Value: structured(a.text)})
		}
	}
	return out
}

// messageWeight bounds the text of one export message. A gRPC server refuses a
// message of more than 4 MiB unless it is told to take more
// (https://pkg.go.dev/google.golang.org/grpc#MaxRecvMsgSize), and what a message
// holds is in memory more than once while it is written.
const messageWeight = 1 << 20

// valueBytes is what one value of a structured attribute takes while a message
// is written, beside its text.
const valueBytes = 256

// weight returns what the text of s takes in an export message: 0 for a span
// without text.
func weight(s sdktrace.ReadOnlySpan) int {
	c, ok := s.(*contentSpan)
	if !ok {
		return 0
	}
	n := 0
	for _, text := range [...][]byte{c.content.SystemInstructions, c.content.InputMessages, c.content.OutputMessages} {
		n += len(text)
		for _, mark := range []string{",", "{", "["} {
			n += valueBytes * bytes.Count(text, []byte(mark))
		}
	}
	return n
}

// send exports batch in as many messages as its text needs: one where no span
// has any. It counts the spans of each message that fails as export_error drops
// and returns the first error. Once ctx is done the rest is not sent.
func (p *Processor) send(ctx context.Context, e sdktrace.SpanExporter, batch []sdktrace.ReadOnlySpan) error {
	var first error
	for len(batch) > 0 {
		n, sum := 1, weight(batch[0])
		for ; n < len(batch); n++ {
			if sum += weight(batch[n]); sum > messageWeight {
				break
			}
		}
		message, err := batch[:n:n], first
		if err == nil || ctx.Err() == nil {
			err = goroutine.Try(func() error { return e.ExportSpans(ctx, message) })
		}
		if err != nil {
			p.dropExport.Add(0, uint64(len(message)))
			if first == nil {
				first = err
			}
		}
		for _, s := range message {
			releaseText(s)
		}
		batch = batch[n:]
	}
	return first
}

// structured returns the JSON text data as an attribute value: a string, a
// number, a boolean or null as itself, an array as a slice and an object as a
// map (docs/architecture/10-observability.md "Content capture"). An integer
// that fits no 64 bits is a floating-point number, and a number that fits
// neither is its text.
func structured(data []byte) attribute.Value {
	r := valueReader{s: jsonval.NewScanner(data, jsonval.ScanOptions{MaxDepth: jsonval.MaxDepthLimit, AllowDuplicateNames: true})}
	v, ok := r.next()
	if !ok || r.err != nil {
		// No writer of a text gives one that is no JSON; what it is shows as
		// the string it is, and never keeps the span from being exported.
		return attribute.StringValue(string(bytes.ToValidUTF8(data, []byte("\uFFFD"))))
	}
	return v
}

// valueReader reads a JSON text as attribute values.
type valueReader struct {
	s   *jsonval.Scanner
	err error
}

// next returns the next value, or false at the end of the array or the object
// that it is in and after an error.
func (r *valueReader) next() (attribute.Value, bool) {
	t, err := r.s.Next()
	if err != nil {
		r.err = err
		return attribute.Value{}, false
	}
	switch t.Kind {
	case jsonval.KindArrayStart:
		var list []attribute.Value
		for v, ok := r.next(); ok; v, ok = r.next() {
			list = append(list, v)
		}
		return attribute.SliceValue(list...), r.err == nil
	case jsonval.KindObjectStart:
		return r.object()
	case jsonval.KindString:
		return attribute.StringValue(r.s.Text(t)), true
	case jsonval.KindNumber:
		return number(string(r.s.Bytes(t))), true
	case jsonval.KindTrue, jsonval.KindFalse:
		return attribute.BoolValue(t.Kind == jsonval.KindTrue), true
	case jsonval.KindNull:
		return attribute.Value{}, true
	default: // the end of an array
		return attribute.Value{}, false
	}
}

// object returns the object whose start was read.
func (r *valueReader) object() (attribute.Value, bool) {
	var members []attribute.KeyValue
	for {
		t, err := r.s.Next()
		if err != nil {
			r.err = err
			return attribute.Value{}, false
		}
		if t.Kind != jsonval.KindName {
			return attribute.MapValue(distinct(members)...), true
		}
		key := attribute.Key(r.s.Text(t))
		v, ok := r.next()
		if !ok {
			return attribute.Value{}, false
		}
		members = append(members, attribute.KeyValue{Key: key, Value: v})
	}
}

// distinct returns members in the order of their names, of those with one name
// the last, since a receiver may do anything with an attribute that has two.
func distinct(members []attribute.KeyValue) []attribute.KeyValue {
	slices.SortStableFunc(members, func(a, b attribute.KeyValue) int { return cmp.Compare(a.Key, b.Key) })
	out := members[:0]
	for i, m := range members {
		if i+1 == len(members) || members[i+1].Key != m.Key {
			out = append(out, m)
		}
	}
	return out
}

// number returns the JSON number text.
func number(text string) attribute.Value {
	if n, err := strconv.ParseInt(text, 10, 64); err == nil {
		return attribute.Int64Value(n)
	}
	if f, err := strconv.ParseFloat(text, 64); err == nil {
		return attribute.Float64Value(f)
	}
	return attribute.StringValue(text)
}
