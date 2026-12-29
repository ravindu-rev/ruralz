// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package modelcalltest makes the values of package modelcall for a test, so that
// a Policy or a Router is tested without a Node: a request that the decoder of the
// dialect library has read, with an Exchange around it, the events of a streamed
// answer one by one, a whole answer, and provider accounts that a test scripts.
package modelcalltest

import (
	"cmp"
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/ai/usage"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/filtertest"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Limits returns the limits of a Gateway that sets none.
func Limits() modelcall.Limits {
	return modelcall.Limits{RequestBody: 10 << 20, ResponseBody: 10 << 20, Chunk: 1 << 20}
}

// Provider returns the AIProvider with the name and the spec.
func Provider(t testing.TB, name string, spec v1alpha1.AIProviderSpec) *modelcall.Provider {
	t.Helper()
	p, err := modelcall.NewProvider(name, &spec)
	if err != nil {
		t.Fatalf("AIProvider %s: %v", name, err)
	}
	return p
}

// Priced returns the spec of an AIProvider of dialect d that prices the model in
// the currency, for each million of input and of output tokens.
func Priced(d v1alpha1.AIDialect, model, currency, input, output string) v1alpha1.AIProviderSpec {
	return v1alpha1.AIProviderSpec{Dialect: d, Pricing: &v1alpha1.Pricing{
		Currency: currency, Version: "2026-01-01",
		Models: []v1alpha1.ModelPrice{{
			Model: model, InputPerMillionTokens: v1alpha1.Decimal(input), OutputPerMillionTokens: v1alpha1.Decimal(output),
		}},
	}}
}

// Model returns the AIModel with the name and the spec, whose candidates name the
// providers. conditions are the programs of their when, nil for those without one.
func Model(t testing.TB, name string, spec v1alpha1.AIModelSpec, providers []*modelcall.Provider, conditions ...expr.Program) *modelcall.Model {
	t.Helper()
	byName := make(map[string]*modelcall.Provider, len(providers))
	for _, p := range providers {
		byName[p.Name] = p
	}
	m, err := modelcall.NewModel(name, &spec, byName, conditions)
	if err != nil {
		t.Fatalf("AIModel %s: %v", name, err)
	}
	return m
}

// Request describes the request of a call. What it leaves out is that of a request
// of the façade for the model that it names.
type Request struct {
	// Upstream is the name of the ai Upstream that the request goes through. "" is
	// llm.
	Upstream string
	// Dialect makes the surface native, with the API of the dialect. "" is the
	// façade.
	Dialect v1alpha1.AIDialect
	// Method, Path and Query are those of the request: POST and
	// /v1/chat/completions, or the first operation of the dialect in the table
	// "Native APIs, caps and events" of docs/architecture/06-ai-llm-gateway.md.
	// Stream asks for the streaming one where the path tells the two apart.
	Method, Path, Query string
	Stream              bool
	Header              http.Header
	Body                string
	// Models are those of the Upstream. Without any it has the one that the request
	// names, with one candidate named primary, at the AIProvider primary.
	Models []*modelcall.Model
	// Input is E, and Output C, in the place of what the client and the model say.
	Input  int64
	Output *int64
	// Options are those of the Calls, with Limits for limits that are not set.
	Options modelcall.Options
}

// Exchange is the Exchange of a request with one model call, in onRequestBody
// until Answer or Stream takes it on.
type Exchange struct {
	*filtertest.Exchange
	Calls *modelcall.Calls
	Call  *modelcall.Call

	limits modelcall.Limits
	format dialect.Format
	chunk  *chunk
	// source is what the source of a stream has in use, and sent what the test keeps of
	// what the client has got.
	source, sent int64
}

var _ filter.Exchange = (*Exchange)(nil)

// Chunk implements filter.Exchange.
func (x *Exchange) Chunk() filter.Chunk {
	if x.chunk == nil {
		return nil
	}
	return x.chunk
}

// path returns the path of the first operation of the dialect for a model called
// chat.
func path(d v1alpha1.AIDialect, stream bool) string {
	switch d {
	case v1alpha1.AIDialectAnthropic:
		return "/v1/messages"
	case v1alpha1.AIDialectGemini:
		if stream {
			return "/v1beta/models/chat:streamGenerateContent"
		}
		return "/v1beta/models/chat:generateContent"
	case v1alpha1.AIDialectBedrock:
		if stream {
			return "/model/chat/converse-stream"
		}
		return "/model/chat/converse"
	case v1alpha1.AIDialectOllama:
		return "/api/chat"
	default:
		return "/v1/chat/completions"
	}
}

// New returns the Exchange of the request, decoded as a Node decodes it. The test
// fails for one that the decoder refuses.
func New(t testing.TB, r Request) *Exchange {
	t.Helper()
	if r.Method == "" {
		r.Method = http.MethodPost
	}
	if r.Path == "" {
		r.Path = path(r.Dialect, r.Stream)
		if r.Dialect == v1alpha1.AIDialectGemini && r.Stream && r.Query == "" {
			r.Query = "alt=sse"
		}
	}
	if r.Header == nil {
		r.Header = http.Header{"Content-Type": {"application/json"}}
	}
	if r.Options.Limits == (modelcall.Limits{}) {
		r.Options.Limits = Limits()
	}
	u := &modelcall.Upstream{Name: cmp.Or(r.Upstream, "llm"), Surface: v1alpha1.AISurfaceOpenAI, Dialect: v1alpha1.AIDialectOpenAI, Models: r.Models}
	if r.Dialect != "" {
		u.Surface, u.Dialect = v1alpha1.AISurfaceNative, r.Dialect
	}
	in := dialect.Input{Method: r.Method, Path: r.Path, Query: r.Query, Header: r.Header, Body: []byte(r.Body)}
	decoded, err := u.Decode(in, dialect.Options{MaxCost: filter.DecodedLimitFactor * r.Options.Limits.RequestBody})
	if err != nil {
		t.Fatalf("decode the request: %v", err)
	}
	if len(u.Models) == 0 {
		u.Models = []*modelcall.Model{Model(t, decoded.Model, v1alpha1.AIModelSpec{
			Candidates: []v1alpha1.AIModelCandidate{{Name: "primary", Provider: "primary", Model: "provider-model"}},
		}, []*modelcall.Provider{Provider(t, "primary", v1alpha1.AIProviderSpec{Dialect: u.Dialect})})}
	}
	d := modelcall.Decoded{In: in, Request: decoded, Model: u.Model(decoded.Model), Input: r.Input, Estimated: r.Input != 0, Output: r.Output}
	if d.Model != nil && d.Output == nil {
		d.Output = decoded.CapOutput(d.Model.MaxOutputTokens())
	}
	calls := modelcall.New(r.Options)
	call := calls.Add("", u)
	call.Decode(d)
	x := &Exchange{
		Exchange: &filtertest.Exchange{
			MethodV: r.Method, PathV: r.Path, Hdr: r.Header, ProtocolV: calls,
			VarsV: &expr.Vars{AI: call.Vars()},
		},
		Calls: calls, Call: call, limits: r.Options.Limits, format: decoded.Format(),
	}
	// A body that a Policy puts in the place of the client's is on the budget too.
	x.Msg = &filtertest.Message{Hdr: r.Header, Raw: in.Body, PathV: r.Path, Query: r.Query, Budget: &x.Budget}
	if err := x.Reserve(decoded.Cost()); err != nil {
		t.Fatalf("reserve the decoded request: %v", err)
	}
	return x
}

// Aggregate returns the Calls of a composition in mode aggregate at the start of
// onRequestBody: one call for each step, with its share and no request yet.
func Aggregate(steps map[string]modelcall.Share, order ...string) *modelcall.Calls {
	calls := modelcall.New(modelcall.Options{Limits: Limits(), Budgeted: true, Composition: true})
	for _, name := range order {
		calls.Add(name, &modelcall.Upstream{Name: name}).Reserve(steps[name])
	}
	return calls
}

// Attempted adds an attempt of a second at the candidate to the call, which ends
// as e says.
func Attempted(c *modelcall.Call, to *modelcall.Candidate, e modelcall.End) *modelcall.Attempt {
	start := time.Unix(1, 0)
	a := c.Begin(to, start)
	a.End(start.Add(time.Second), e)
	return a
}

// Body returns the body of the message at hand: the request that goes to a
// provider, or after Answer what the client gets.
func (x *Exchange) Body(t testing.TB) string {
	t.Helper()
	b, err := x.Msg.Body(t.Context())
	if err != nil {
		t.Fatalf("body: %v", err)
	}
	return string(b)
}

// Beside returns how many bytes a stream takes beside what its Policies do, as a test of
// their memory has to know: the event at hand and what the Reader keeps, which a Node
// reserves, the bytes of all of the stream, which are there from the start, and those that
// the client has got (Streamed.Sent).
func (x *Exchange) Beside() int64 { return x.source + x.sent }

// Format returns the format in which the client gets the answer.
func (x *Exchange) Format() dialect.Format { return x.format }

// Answer takes x to onResponse with a whole answer in the format of the client: a
// JSON document, or for a contentType of a stream one that the Node holds.
func (x *Exchange) Answer(contentType, body string) {
	x.Call.Passes(false)
	x.Msg = &filtertest.Message{Hdr: http.Header{"Content-Type": {contentType}}, Raw: []byte(body), Code: http.StatusOK, Budget: &x.Budget}
	x.chunk = nil
}

// Streamed is what became of a stream.
type Streamed struct {
	// Sent is what the client got of each event, "" for one that a Policy has taken
	// out.
	Sent []string
	// Ended reports a stream that a Policy has ended, with Code, or a Policy that
	// could not decide, with Undecided.
	Ended     bool
	Code      string
	Undecided *filter.Result
}

// Stream takes x to onChunk with every event of a streamed answer, in the format of
// the client, and runs the Filters on each in the order in which they are given,
// which is the reverse of the chain in a Node.
func (x *Exchange) Stream(ctx context.Context, t testing.TB, contentType, body string, filters ...filter.Filter) Streamed {
	t.Helper()
	most := int(x.limits.Chunk)
	reader := dialect.NewReader(x.format, x.format.Framing(contentType), dialect.AnswerOptions{Runs: true, MaxCost: filter.DecodedLimitFactor * x.limits.Chunk})
	stream := x.Call.NewStream(func(data []byte) ([]*dialect.Event, error) { return reader.Again(data, most) })
	defer stream.Clear()
	x.Call.Passes(true)
	// The event at hand is there until the next one is read, whatever takes its place.
	var e *dialect.Event
	next := func(frame []byte) bool {
		var err error
		if e, err = reader.Read(frame); err != nil {
			t.Fatalf("read an event: %v", err)
		}
		x.source = jsonval.AllocSize(int64(len(body)), false) + reader.Kept() + e.Cost()
		if !e.Hidden {
			stream.Next(e, frame)
		}
		return !e.Hidden
	}
	return x.events(ctx, t, contentType, body, next, stream.Value, filters)
}

// Replay takes x to onChunk with every event of the stream that Answer has given it,
// as the Policies of onResponse have left that: so a Node gives out a stream that it
// has held, or one of the Semantic Cache. They have read all of it there, so no event
// has a text for them.
func (x *Exchange) Replay(ctx context.Context, t testing.TB, filters ...filter.Filter) Streamed {
	t.Helper()
	body, err := x.Msg.Body(ctx)
	if err != nil {
		t.Fatalf("body: %v", err)
	}
	next := func([]byte) bool { return true }
	value := func([]byte) *modelcall.Chunk { return modelcall.Replayed() }
	return x.events(ctx, t, x.Msg.Header().Get("Content-Type"), string(body), next, value, filters)
}

// events takes x to onChunk with every frame of body which next says is for the
// client. value returns the value of a chunk with the bytes that it has.
func (x *Exchange) events(ctx context.Context, t testing.TB, contentType, body string, next func(frame []byte) bool, value func(data []byte) *modelcall.Chunk, filters []filter.Filter) Streamed {
	t.Helper()
	most := int(x.limits.Chunk)
	defer func() { x.chunk = nil }()
	x.sent = 0

	var out Streamed
	event := func(frame []byte) bool {
		if !next(frame) {
			return true
		}
		x.chunk = &chunk{Chunk: filtertest.Chunk{Bytes: frame, Client: true}, value: value, most: most}
		for _, f := range filters {
			if r := f.Handle(ctx, phase.OnChunk, x); r.Outcome != filter.Continue {
				out.Undecided = &r
				return false
			}
		}
		out.Sent = append(out.Sent, string(x.chunk.Bytes))
		x.sent += jsonval.StringSize(int64(len(x.chunk.Bytes))) + 2*jsonval.SizeOf[string]()
		out.Ended, out.Code = x.chunk.Ended, x.chunk.Code
		return !out.Ended
	}
	framer := dialect.NewFramer(x.format.Framing(contentType), most)
	for frame, err := range framer.Feed([]byte(body)) {
		if err != nil {
			t.Fatalf("split the stream: %v", err)
		}
		if !event(frame) {
			return out
		}
	}
	rest, err := framer.Close()
	if err != nil {
		t.Fatalf("split the stream: %v", err)
	}
	if len(rest) > 0 {
		event(rest)
	}
	return out
}

// chunk is a filter.Chunk whose value is that of its stream, and which holds at most
// limits.maxChunkBytes.
type chunk struct {
	filtertest.Chunk
	value func(data []byte) *modelcall.Chunk
	most  int
}

// Value implements filter.Chunk.
func (c *chunk) Value() any { return c.value(c.Bytes) }

// Replace implements filter.Chunk.
func (c *chunk) Replace(b []byte) error {
	if len(b) > c.most {
		return filter.ErrTooLarge
	}
	return c.Chunk.Replace(b)
}

// Accounts is a modelcall.Accounts that a test scripts. It keeps what it was asked,
// and serves one goroutine.
type Accounts struct {
	// Flagged and Vectors answer a call, or Err does. Block, when not nil, runs
	// first: a test ends its context there, or waits for that to end.
	Flagged bool
	Vectors [][]float32
	Err     error
	Block   func(ctx context.Context) error
	// Usage is what each call has used.
	Usage ai.Usage

	// Moderations and Embeddings are the calls, and Moderated the texts of each
	// moderation.
	Moderations []modelcall.Moderation
	Moderated   [][]string
	Embeddings  []modelcall.Embedding
}

var _ modelcall.Accounts = (*Accounts)(nil)

// Moderate implements modelcall.Accounts.
func (a *Accounts) Moderate(ctx context.Context, _ filter.Exchange, m modelcall.Moderation) (bool, *usage.Attempt, error) {
	var texts []string
	for text := range m.Texts {
		texts = append(texts, string(text))
	}
	a.Moderations, a.Moderated = append(a.Moderations, m), append(a.Moderated, texts)
	attempt, err := a.call(ctx, m.Provider, m.Model)
	return a.Flagged && err == nil, attempt, err
}

// Embed implements modelcall.Accounts.
func (a *Accounts) Embed(ctx context.Context, _ filter.Exchange, e modelcall.Embedding) ([][]float32, *usage.Attempt, error) {
	a.Embeddings = append(a.Embeddings, e)
	attempt, err := a.call(ctx, e.Provider, e.Model)
	if err != nil {
		return nil, attempt, err
	}
	return a.Vectors, attempt, nil
}

// call returns the attempt of a call and how it went.
func (a *Accounts) call(ctx context.Context, provider, model string) (*usage.Attempt, error) {
	attempt := &usage.Attempt{Provider: provider, Model: model, Settlement: usage.SettlementReported, Usage: a.Usage}
	err := a.Err
	if a.Block != nil && err == nil {
		err = a.Block(ctx)
	}
	if err != nil {
		attempt.Settlement, attempt.Usage = usage.SettlementInterrupted, ai.Usage{}
	}
	return attempt, err
}
