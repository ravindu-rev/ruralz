// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package ai

import (
	"errors"
	"io"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/ai/usage"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/telemetry/genai"
)

// Telemetry is what a Node tells of the calls that one Route makes to one AIModel
// (docs/architecture/10-observability.md "AI observability").
type Telemetry struct {
	// Spans says what stands on the spans of the attempts, and records the text of the
	// call where the AIModel wants it.
	Spans *genai.Model
	// Metrics are those of the candidates.
	Metrics *emit.AIModelMetrics
}

// watch is what a run keeps for the telemetry of its call.
type watch struct {
	// tier is the index of the Tier of the Consumer, by which costs are counted.
	tier int
	// format is that of the last attempt, whose call may be gone when its span ends.
	format dialect.Format
	// counted is how many attempts the metrics have.
	counted int
	// text records for the span of the last attempt, or of the one whose answer the
	// client gets, and is nil where no span shows a text. worded says that a Policy of
	// the Upstream has worded its request, which no other attempt sends.
	text   *genai.Recorder
	worded bool
}

// tierOf returns the index of the Tier of the Consumer of x, and 0 for a request
// without one.
func tierOf(x filter.Exchange) int {
	if id := x.Identity(); id != nil && id.Consumer != nil {
		return id.Consumer.TierIndex
	}
	return 0
}

// telemetry returns what is told of the call, and nil where nobody asks.
func (r *run) telemetry() *Telemetry { return r.env.Telemetry[r.call.Model()] }

// begun tells of the attempt that begins with the call r.made on the span r.span.
func (r *run) begun() {
	// Nothing changes the settlement of the attempts before it any more.
	r.count()
	r.format = r.made.Format
	t := r.telemetry()
	if t == nil {
		return
	}
	t.Spans.Candidate(r.to.Index).Start(r.span, r.format)
	if n := r.made.DroppedMarkers; n > 0 {
		t.Metrics.Candidates[r.to.Index].MarkersDropped.Add(r.out.Stripe, uint64(n))
	}
	worded := r.madeOf != r.request
	if r.text != nil && !worded && !r.worded {
		r.text.Follow(r.span)
		return
	}
	r.text.Drop()
	r.text, r.worded = t.Spans.Record(r.span, r.env.Budget, r.out.Stripe, r.madeOf), worded
}

// over tells s, the span of the last attempt, what came of that. An attempt whose
// request never went out, for its candidate cannot express it or a Policy has
// answered, says nothing of a call.
func (r *run) over(s emit.Span) {
	t := r.telemetry()
	if t == nil || r.attempt == nil {
		return
	}
	a := r.attempt.Record()
	t.Spans.Candidate(r.attempt.Candidate.Index).End(s, r.format, &a, r.outcome())
}

// outcome returns what the provider has said of the answer of the last attempt, nil
// where none came, and an error for one that failed or broke off.
func (r *run) outcome() *dialect.Outcome {
	if r.attempt.Status/100 != 2 {
		return nil
	}
	if r.answer != nil {
		if said, over := r.answer.result(); errors.Is(over, io.EOF) {
			return said
		}
	}
	return &dialect.Outcome{Stop: dialect.StopError}
}

// count has the metrics count each attempt that is settled for good, once
// (docs/architecture/10-observability.md "AI metrics"): those before the one that
// begins, and all of them once no other one follows.
func (r *run) count() {
	t := r.telemetry()
	if t == nil {
		return
	}
	attempts := r.call.Attempts()
	for ; r.counted < len(attempts) && attempts[r.counted].Settlement != ""; r.counted++ {
		a := attempts[r.counted]
		m, used := t.Metrics.Candidates[a.Candidate.Index], a.Record()
		r.observe(m.Duration, a.Started, a.Ended)
		m.Settle(r.out.Stripe, r.tier, &used)
		if n, estimated := r.call.Input(); estimated && a.Settlement == usage.SettlementReported {
			m.Estimated(r.out.Stripe, n, a.Usage.AllInput())
		}
	}
}

// observe records in h the time from start to end, with the trace of a sampled request.
func (r *run) observe(h emit.Histogram, start, end time.Time) {
	n := uint64(max(end.Sub(start), 0))
	if t := r.out.Trace; t != nil && t.Sampled {
		h.RecordExemplar(r.out.Stripe, n, emit.Exemplar{TraceID: t.TraceID, SpanID: t.ServerSpanID, Time: end})
		return
	}
	h.Record(r.out.Stripe, n)
}

// pace returns what measures the content events of the stream that the last attempt
// answers with: how long the first one took since the request was sent, and each
// other one since the one before.
func (r *run) pace() func(now time.Time) {
	t := r.telemetry()
	if t == nil {
		return nil
	}
	m, since := t.Metrics.Candidates[r.to.Index], r.attempt.Started
	h := m.FirstToken
	return func(now time.Time) {
		r.observe(h, since, now)
		h, since = m.PerOutputChunk, now
	}
}

// overhear has the copy that a Policy makes of the answer, and the text of the call,
// take what the client gets of u, the response with it. No Policy copies the answer of
// a step (modelcall.Calls.One).
func (r *run) overhear(u *snapshot.UpstreamResponse) {
	if r.text == nil && r.step != "" {
		return
	}
	framing := dialect.FramingNone
	switch a := r.answer.(type) {
	case *events:
		framing = a.form
	case *document:
		framing = a.form
	}
	calls, x := modelcall.Of(r.out.X), r.out.X
	u.Sent = func(b []byte, last bool) {
		calls.Sent(x, b, last)
		r.text.Sent(framing, b, last)
	}
}

// overheard is the body of the answer of a step, which the Node holds whole: the
// composition has got all of it, whether it reads that or not.
type overheard struct {
	io.ReadCloser
	sent func(b []byte, last bool)
	// over is set once sent has got all that there is.
	over bool
}

// Read implements io.Reader.
func (o *overheard) Read(b []byte) (int, error) {
	n, err := o.ReadCloser.Read(b)
	if !o.over {
		o.over = err != nil
		o.sent(b[:n], errors.Is(err, io.EOF))
	}
	return n, err
}

// Close implements io.Closer. The end of the body ends the call, so sent gets before
// that what nobody has read.
func (o *overheard) Close() error {
	if !o.over {
		_, _ = io.Copy(io.Discard, o)
	}
	return o.ReadCloser.Close()
}
