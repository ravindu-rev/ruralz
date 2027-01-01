// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package ai

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream/sse"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

const (
	// maxErrorBody is how much of an error answer the Node reads, and classifyRoom
	// what reading it takes (dialect.Format.Classify).
	maxErrorBody = 64 << 10
	classifyRoom = 1 << 20
)

// errCoded reports an answer in a content coding.
var errCoded = errors.New("ai: the provider answers in a content coding that nobody has asked for")

// read reads as much of resp as says whether it is an answer: answer is it then, and
// else failure says why it is none. given is the header as the provider sent it.
func (r *run) read(ctx context.Context, resp *http.Response, given http.Header) {
	framing := r.made.Format.Framing(resp.Header.Get("Content-Type"))
	switch {
	case resp.StatusCode/100 != 2:
		r.rejected(resp, given)
	case sse.Coded(resp.Header):
		r.fail(errCoded, false)
	case framing != dialect.FramingNone:
		r.stream(resp, framing)
	case r.madeOf.Facade:
		r.translate(ctx, resp)
	default:
		r.pass(ctx, resp)
	}
}

// rejected reads an answer with an error status, whose header is given. The Policies
// of the Upstream see its status and its header, but not its body.
func (r *run) rejected(resp *http.Response, given http.Header) {
	var text []byte
	full := r.memory.Reserve(maxErrorBody + classifyRoom)
	if full == nil {
		defer r.memory.Release(maxErrorBody + classifyRoom)
		text = make([]byte, maxErrorBody)
		n, _ := io.ReadFull(resp.Body, text)
		text = text[:n]
	}
	f := r.made.Format.Classify(resp.StatusCode, given, text)
	if r.failure = modelcall.FailureOf(f, r.env.Clock.Now()); full != nil && f.Class == dialect.FailureInvalid {
		// Only the words that nobody has read say whether the request is at fault.
		r.fail(full, false)
	}
	resp.ContentLength = 0
	resize(resp.Header, 0)
}

// fail notes err as why the answer goes to nobody, that of a whole document when
// whole is set. Whatever the Node itself ends the call for is no failure of the
// candidate, and no other one makes it good.
func (r *run) fail(err error, whole bool) {
	f := &modelcall.Failure{Class: dialect.FailureInvalid, Status: r.attempt.Status, Err: err}
	_, coded := errcode.CodeOf(err)
	switch {
	case coded:
	case errors.Is(err, filter.ErrBudget):
		f.Err = errcode.Wrap(codeMemory, err)
	case errors.Is(err, filter.ErrTooLarge), whole && tooLarge(err) && !errors.Is(err, dialect.ErrFrameTooLarge):
		f.Err = errcode.Wrap(r.tooLong(), err)
	case tooLarge(err):
		f.Class, f.Err = dialect.FailurePreContent, errcode.Wrap(codeFrame, err)
	default:
		f.Class = dialect.FailurePreContent
	}
	r.failure = f
	r.cut = errors.Is(err, errCoded) || errors.Is(err, dialect.ErrMalformed) || tooLarge(err) || f.Class == dialect.FailureInvalid
}

// early judges the last answer where over ends it before the client gets any of it, for
// the Node or a Policy of the Upstream reads it whole first, and asks the routing what
// follows where it has failed (docs/architecture/06-ai-llm-gateway.md "Streaming"). Who
// closes one before its end knows why.
func (r *run) early(ctx context.Context, over error) {
	if errors.Is(over, errClosed) {
		return
	}
	said, _ := r.answer.result()
	_, r.held = r.answer.(*events)
	r.judge(over, said, r.answer.reported(), !r.held)
	r.spoil(ctx)
}

// judge says of an answer that ends with over before the client has got any of it
// whether it is one: said is what the provider has said, failure what it reports.
func (r *run) judge(over error, said *dialect.Outcome, failure *dialect.Failure, whole bool) {
	switch {
	case failure != nil:
		r.failure = modelcall.FailureOf(failure, r.env.Clock.Now())
		r.failure.Err = errProvider
	case !errors.Is(over, io.EOF):
		r.fail(over, whole)
	case r.declines() && said.Refused():
		r.failure = r.policyRefusal(said)
	}
}

// errRefused is why an answer that says nothing but that the provider declines goes
// to the next candidate.
var errRefused = errors.New("ai: the content policy of the provider refuses the request")

// policyRefusal returns the failure of an answer that says is all of.
func (r *run) policyRefusal(says *dialect.Outcome) *modelcall.Failure {
	return &modelcall.Failure{Class: dialect.FailureContentPolicy, Status: r.attempt.Status, Code: says.Reason, Err: errRefused}
}

// declines reports whether an answer has to be read to its end, since a refusal for
// the content policy of the provider goes to the next candidate.
func (r *run) declines() bool {
	return !r.taken && r.request.Operation == dialect.OpGenerate && r.call.Model().ContentPolicyFallback()
}

// largest is how long an answer may be that the Node holds.
func (r *run) largest() int64 {
	if r.most > 0 {
		return r.most
	}
	return r.env.Limits.ResponseBody
}

// tooLong is the code of an answer that is longer. That of a step is over maxBodyBytes,
// which fails any step of a composition alike.
func (r *run) tooLong() string {
	if r.step != "" {
		return codeStep
	}
	return codeOversized
}

// options returns how to read the answer, for which each frame may take most bytes.
func (r *run) options(most int64) dialect.AnswerOptions {
	o := dialect.AnswerOptions{StoredIDs: r.known.back, Runs: r.chunks(), MaxCost: most}
	if r.own != nil {
		o.StoredIDs = r.own.known.back
	}
	if r.o.Isolated {
		o.Tag = r.env.Keeper.Tagger(r.principal, r.to.Provider.Name)
	}
	return o
}

// chunks reports whether the Policies read the texts of a stream event by event.
func (r *run) chunks() bool { return r.o.Chunks && !r.o.HoldStreams }

// flow returns the flow of an answer that raw has in the framing. What the answer repeats
// of the request may be there longer than the call that has it, as the names are.
func (r *run) flow(raw io.Reader, framing dialect.Framing, read parser) *flow {
	f := &flow{
		names: r.names() + echoed(r.made),
		clock: r.env.Clock, memory: &r.memory, raw: raw, read: read, longest: r.env.Limits.Chunk,
		frames: splitter{s: dialect.NewSplitter(framing, int(r.env.Limits.Chunk))},
	}
	if c, capped := r.call.Output(); capped && r.made.Format.Stream && r.madeOf.Operation == dialect.OpGenerate {
		f.guard = r.env.Estimator.Guard(r.to.Ratio, c)
	}
	return f
}

// translator returns what makes an answer of the candidate one of OpenAI, for which
// each frame may take most bytes.
func (r *run) translator(framing dialect.Framing, most int64) *dialect.Translator {
	return dialect.NewTranslator(r.made.Format, framing, dialect.TranslatorOptions{
		AnswerOptions: r.options(most), MaxBody: r.largest(), ID: r.id, Created: r.env.Clock.Now(),
		Echo: r.made.Echo, MaxEvent: r.env.Limits.Chunk, Now: r.env.Clock.Now,
	})
}

// stream reads the head of resp, a stream in the framing.
func (r *run) stream(resp *http.Response, framing dialect.Framing) {
	most, form := filter.DecodedLimitFactor*r.env.Limits.Chunk, framing
	var read parser
	if r.madeOf.Facade {
		t := r.translator(framing, most)
		read, form = facade{t}, t.Framing()
	} else {
		read = newNative(r.made.Format, framing, r.options(most))
	}
	f := r.flow(resp.Body, framing, read)
	f.pace = r.pace()
	// Without content the stream is held as long as that is not too much, beside what the
	// two events in front of it repeat of the request. One that the Node holds anyway goes on
	// to its end.
	limit := int64(maxHeld + 2*len(r.made.Echo))
	if r.o.HoldStreams {
		limit = r.env.Limits.ResponseBody
	}
	for f.over == nil && f.first.IsZero() && f.waits <= limit {
		f.fill()
	}
	r.answer = r.events(f, form, resp.Body)
	if f.over != nil && f.first.IsZero() {
		r.judge(f.over, read.outcome(), f.failure, false)
	}
	if r.failure == nil || r.declined() {
		r.streamed(resp, form)
	}
}

// events returns the answer that f reads, in the framing form for the client.
func (r *run) events(f *flow, form dialect.Framing, raw io.Closer) *events {
	s := &events{f: f, form: form, room: r.largest(), raw: raw, off: r.off}
	if r.chunks() {
		s.shown = r.call.NewStream(s.again)
	}
	return s
}

// streamed makes the header of resp that of a stream in the framing form.
func (r *run) streamed(resp *http.Response, form dialect.Framing) {
	if r.madeOf.Facade && r.made.Format.Dialect != v1alpha1.AIDialectOpenAI {
		// The fields of another API say nothing of the answer that the client gets.
		resp.Header = http.Header{}
	}
	resize(resp.Header, -1)
	if resp.ContentLength = -1; r.madeOf.Facade {
		resp.Header["Content-Type"] = []string{form.String()}
	}
}

// declared returns the length that resp declares, and -1 without one. An empty answer
// is read like any other, for it is none.
func declared(resp *http.Response) int64 {
	if resp.ContentLength == 0 {
		return -1
	}
	return resp.ContentLength
}

// begun reports whether b holds any of a JSON document. Blank lines hold none: some
// providers send them while their model works
// (https://api-docs.deepseek.com/quick_start/rate_limit).
func begun(b []byte) bool { return len(unblank(b)) > 0 }

// unblank returns b from the first byte on that is no blank of JSON.
func unblank(b []byte) []byte { return bytes.TrimLeft(b, " \t\r\n") }

// stamped notes when the first bytes of a document come out of r.
type stamped struct {
	r     io.Reader
	clock clock.Clock
	first time.Time
}

// Read implements io.Reader.
func (s *stamped) Read(b []byte) (int, error) {
	n, err := s.r.Read(b)
	if s.first.IsZero() && begun(b[:n]) {
		s.first = s.clock.Now()
	}
	return n, err
}

// translate reads resp, one JSON document, and makes of it what OpenAI answers: a
// document, or a stream where the client has asked for one.
func (r *run) translate(ctx context.Context, resp *http.Response) {
	in := stamped{r: resp.Body, clock: r.env.Clock}
	if err := r.gate(ctx, &in, declared(resp), r.largest()); err != nil {
		// There is no answer that could say so later.
		r.attempt.FirstContent = in.first
		r.fail(err, true)
		return
	}
	_ = resp.Body.Close()
	t := r.translator(dialect.FramingNone, filter.DecodedLimitFactor*r.largest())
	f := r.flow(http.NoBody, dialect.FramingNone, facade{t})
	if f.take(r.buffer.Bytes(), f.reserve, false); f.over == nil {
		f.close(f.reserve)
	}
	if err := f.settle(); err != nil {
		f.end(err)
	}
	f.first = in.first
	form := t.Framing()
	if form != dialect.FramingNone {
		s := r.events(f, form, http.NoBody)
		r.answer, s.buffer, r.buffer = s, r.buffer, nil
	} else {
		r.answer = r.document(f)
	}
	said, _ := r.answer.result()
	if r.judge(f.over, said, f.failure, true); r.failure != nil && !r.declined() {
		return
	}
	r.streamed(resp, form)
	if d, ok := r.answer.(*document); ok {
		resp.ContentLength = d.r.Size()
		resize(resp.Header, resp.ContentLength)
	}
}

// document returns the one document that f has made of the answer in r.buffer, and
// lets go of all else that f has read of that, which nobody asks for any more.
func (r *run) document(f *flow) *document {
	said := *f.read.outcome()
	d := &document{out: &said, first: f.first, memory: &r.memory}
	var data []byte
	if f.wait() {
		data = f.pending[f.gone].data
	}
	f.clear()
	if d.r = bytes.NewReader(data); same(data, r.buffer.Bytes()) {
		d.buffer, r.buffer = r.buffer, nil
	} else {
		d.charged = jsonval.AllocSize(int64(cap(data)), false)
		r.release()
	}
	f.give(d.charged)
	return d
}

// pass reads the first bytes of resp, a document that the client gets as the
// provider has made it, or all of it where something has to see it whole.
func (r *run) pass(ctx context.Context, resp *http.Response) {
	o := r.options(0)
	s := &scanned{
		clock: r.env.Clock, memory: &r.memory, raw: resp.Body, tagged: o.Tag != nil, off: r.off,
		scan: dialect.NewScanner(r.made.Format, o),
	}
	r.answer = s
	if err := s.reserve(r.names()); err != nil {
		s.finish(err)
	}
	if s.tagged {
		resize(resp.Header, -1)
		resp.ContentLength = -1
	}
	if !r.o.HoldDocuments && r.step == "" && !r.declines() {
		blank := s.start(r.largest())
		if s.over != nil {
			r.judge(s.over, &s.scan.Outcome, s.scan.Failure, false)
		}
		if blank > 0 {
			if resp.ContentLength >= 0 {
				resp.ContentLength -= blank
			}
			resize(resp.Header, resp.ContentLength)
		}
		return
	}
	if err := r.gate(ctx, s, declared(resp), r.largest()); err != nil {
		if s.over != nil {
			err = s.over
		}
		r.fail(err, true)
		return
	}
	_ = s.Close()
	said := s.saw
	d := &document{r: bytes.NewReader(r.buffer.Bytes()), out: &said, first: s.first, buffer: r.buffer}
	r.answer, r.buffer = d, nil
	r.judge(s.over, &said, s.broke, true)
	resp.ContentLength = d.r.Size()
	resize(resp.Header, resp.ContentLength)
}
