// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package ai

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"net/url"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/cel/celtest"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/composition"
	"github.com/ravindu-rev/ruralz/internal/gateway/exchange"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockai"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Tests for the memory of a model call, from the body of the client to the last byte of
// the answer: whatever the Node builds of the two is reserved before it is there, and goes
// back once it is gone (docs/architecture/06-ai-llm-gateway.md "Memory of AI traffic").

// silent is a span that nobody reads. It takes the text of a call, and lets go of it at
// once, as if it were exported.
type silent struct{}

var _ emit.ContentSpan = silent{}

// SetAttr, Event, SpanID, End, Await and SetContent implement emit.ContentSpan.
func (silent) SetAttr(string, slog.Value) {}
func (silent) Event(string, string)       {}
func (silent) SpanID() [8]byte            { return [8]byte{} }
func (silent) End(int, string, string)    {}
func (silent) Await()                     {}
func (silent) SetContent(c emit.Content) {
	if c.Release != nil {
		c.Release()
	}
}

// reply is an answer of a provider, and over how its body ends, nil for its last byte.
type reply struct {
	status int
	header http.Header
	body   string
	over   error
}

// saying is the body of a reply, which comes in pieces of 16 KiB at most.
type saying struct {
	rest string
	over error
}

// Read implements io.Reader.
func (s *saying) Read(b []byte) (int, error) {
	if len(s.rest) == 0 {
		return 0, s.over
	}
	n := copy(b[:min(len(b), 16<<10)], s.rest)
	s.rest = s.rest[n:]
	return n, nil
}

// Close implements io.Closer.
func (s *saying) Close() error {
	s.rest, s.over = "", http.ErrBodyReadAfterClose
	return nil
}

// spoken is the runtime of a candidate whose provider answers in process. It makes one
// attempt for each leg, in the order that upstream.Caller has, and takes nothing for it
// but a few words.
type spoken struct {
	says reply
	// look is called wherever the Node is at work on the call, and buffers are what the
	// provider reads the requests into, one for each that there is at once.
	look    func()
	buffers chan []byte
}

// Open implements Runtime.
func (*spoken) Open() bool { return false }

// Leg implements Runtime.
func (s *spoken) Leg(ctx context.Context, o *snapshot.Outbound, t upstream.Target) (*snapshot.UpstreamResponse, error) {
	c, number := t.Caller, t.Attempts+1
	failed := func(err error) (*snapshot.UpstreamResponse, error) {
		return nil, &upstream.LegError{Upstream: "llm", Endpoint: "provider", Attempts: 1, Kind: resilience.KindReset, Err: err}
	}
	leg := &filter.Leg{
		Upstream: "llm", Step: t.Step, Attempt: number, Endpoint: "provider", MaxBodyBytes: t.MaxBodyBytes,
		Request: c.Request(ctx, upstream.CallAttempt{Number: number, Span: silent{}}),
	}
	hooks := c.Hooks(ctx)
	if hooks != nil {
		if g := hooks.OnUpstreamRequest(ctx, leg); g != nil {
			c.Ended(silent{}, 0, "")
			return &snapshot.UpstreamResponse{Status: g.Status, Generated: g, Upstream: "llm", Attempts: 1}, nil
		}
	}
	s.look()
	sent, err := c.Send(ctx, leg.Request)
	if err != nil {
		c.Ended(silent{}, 0, "")
		return failed(err)
	}
	s.look()
	o.Reached.Store(true)
	if sent.Body != nil {
		buffer := <-s.buffers
		_, _ = io.CopyBuffer(struct{ io.Writer }{io.Discard}, struct{ io.Reader }{sent.Body}, buffer)
		s.buffers <- buffer
		_ = sent.Body.Close()
	}
	says := &s.says
	over := says.over
	if over == nil {
		over = io.EOF
	}
	length := int64(-1)
	if says.header["Content-Length"] != nil {
		length = int64(len(says.body))
	}
	resp, err := c.Receive(ctx, &http.Response{
		StatusCode: says.status, Header: says.header.Clone(), ContentLength: length, Body: &saying{says.body, over},
	})
	s.look()
	if err != nil {
		c.Fail(resilience.KindReset, err)
		c.Retry(false)
		c.Done(false)
		c.Ended(silent{}, says.status, "")
		return failed(err)
	}
	leg.Response = resp
	asked := false
	if hooks != nil {
		var g *filter.Response
		if asked, g = hooks.OnUpstreamResponseHeaders(ctx, leg); g != nil {
			_ = resp.Body.Close()
			c.Ended(silent{}, says.status, "")
			return &snapshot.UpstreamResponse{Status: g.Status, Generated: g, Upstream: "llm", Attempts: 1}, nil
		}
	}
	c.Retry(asked)
	if !c.Done(false) {
		c.Ended(silent{}, says.status, "")
		return failed(upstream.ErrUnanswered)
	}
	ended := &endingBody{ReadCloser: resp.Body, end: func() { c.Ended(silent{}, says.status, "") }}
	resp.Body = ended
	if hooks != nil {
		if g := hooks.OnUpstreamResponseBody(ctx, leg); g != nil {
			_ = ended.Close()
			return &snapshot.UpstreamResponse{Status: g.Status, Generated: g, Upstream: "llm", Attempts: 1}, nil
		}
	}
	u := &snapshot.UpstreamResponse{
		Status: resp.StatusCode, Header: resp.Header, Body: resp.Body, Upstream: "llm", Endpoint: "provider", Attempts: 1,
	}
	if hooks != nil && hooks.Keep(leg, silent{}) {
		u.Leg = snapshot.NewLegStream(hooks, nil)
	}
	s.look()
	return u, nil
}

// endingBody is the body of the response of a leg, with whose end the attempt ends.
type endingBody struct {
	io.ReadCloser
	end func()
}

// Read implements io.Reader.
func (b *endingBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil {
		b.over()
	}
	return n, err
}

// Close implements io.Closer.
func (b *endingBody) Close() error {
	err := b.ReadCloser.Close()
	b.over()
	return err
}

// over ends the attempt, once.
func (b *endingBody) over() {
	if end := b.end; end != nil {
		b.end = nil
		end()
	}
}

// measured is a Node whose buffer budget says what is reserved from it, with a Route of
// the rig g whose candidates answer in process.
type measured struct {
	*rig
	gauge *allocs.Gauge[emit.Stripe]
	pool  *exchange.Pool
	route *Route
	legs  []*spoken
	// decoder and forwarder are what the request goes through: the Route, or the steps of
	// a composition and that.
	decoder   snapshot.Decoder
	forwarder snapshot.Forwarder
	// buffer is what the client reads into.
	buffer []byte
	// impatient says that the client goes away once its stream waits for memory, which
	// it may do as long as the client stays.
	impatient bool
	// why says more of a refusal than its code.
	why string
}

// calling is one model call and all that takes part in it.
type calling struct {
	name string
	// dialect is that of the provider, and native says that the client speaks it too.
	dialect v1alpha1.AIDialect
	native  bool
	options Options
	spec    v1alpha1.AIModelSpec
	q       request
	// read says that a CEL field of the Route reads the body of the request.
	read bool
	// policy is a Policy of the Route that reads the request, answered one that reads the
	// answer whole, and chunk one that reads it event by event.
	policy, answered, chunk func(ctx context.Context, x filter.Exchange) error
	// says are the answers, one for each candidate.
	says func(g *rig) []reply
	// mode is that of a composition whose steps call the model, and "" without one.
	mode  v1alpha1.CompositionMode
	steps []v1alpha1.CompositionStep
	// code is that of a request that gets another one than an answer.
	code string
}

// over replaces the budget of g with one of total bytes that a gauge watches.
func (g *rig) over(total int64) *measured {
	g.t.Helper()
	m := &measured{rig: g, gauge: &allocs.Gauge[emit.Stripe]{}, buffer: make([]byte, 32<<10)}
	g.budget = body.NewBudget(total, m.gauge)
	g.env.Budget = g.budget
	m.pool = exchange.NewPool(exchange.Deps{Budget: g.budget, Decoder: celtest.Compiler(g.t)})
	return m
}

// serves makes the Route for c.
func (m *measured) serves(c *calling) {
	m.t.Helper()
	says := []reply{{status: http.StatusOK}}
	m.env.Limits = modelcall.Limits{RequestBody: 4 << 20, ResponseBody: 4 << 20, Chunk: 1 << 20}
	var names []string
	m.provider("acme", c.dialect)
	if c.says != nil {
		says = c.says(m.rig)
	}
	for i := range says {
		name := "acme"
		if i > 0 {
			name += string(rune('0' + i))
			m.provider(name, c.dialect)
		}
		names = append(names, name)
	}
	spec := c.spec
	if spec.CaptureContent == nil {
		spec.CaptureContent = ptr(false)
	}
	if spec.Limits == nil {
		spec.Limits = &v1alpha1.AIModelLimits{MaxOutputTokens: ptr(int64(1 << 20))}
	}
	q := setup{options: c.options, models: []*modelcall.Model{m.model("chat", spec, names...)}}
	if c.native {
		q.native = c.dialect
	}
	m.route = m.rig.route(q)
	if !*spec.CaptureContent {
		clear(m.env.Telemetry)
	}
	// To compare what they count with the calls, these would have to stay.
	clear(m.metrics)
	m.legs = nil
	for i, to := range m.route.up.Models[0].Candidates {
		leg := &spoken{says: says[i], buffers: make(chan []byte, max(len(c.steps), 1))}
		for range cap(leg.buffers) {
			leg.buffers <- make([]byte, 16<<10)
		}
		m.route.up.Targets[to].Runtime = leg
		m.legs = append(m.legs, leg)
	}
	if m.decoder, m.forwarder = m.route, m.route; c.mode != "" {
		m.composes(c)
	}
}

// composes makes the Route for c one whose composition calls the model in each step.
func (m *measured) composes(c *calling) {
	m.t.Helper()
	steps := NewSteps(&m.env, c.options)
	for _, st := range c.steps {
		steps.Add(Step{Name: st.Name, Upstream: m.route.up, Method: st.Method, Path: st.Path})
	}
	compiler := celtest.Compiler(m.t)
	engine := composition.New(composition.Deps{Clock: m.clk, Budget: m.budget, Decoder: compiler})
	composed, err := engine.Compile(composition.Input{
		Route: "chat", Composition: &v1alpha1.Composition{Mode: c.mode, Steps: c.steps}, Methods: []string{http.MethodPost},
		Upstream: func(string) (composition.Leg, bool) { return steps, true }, Builder: compiler.NewBuilder(nil, expr.InputCaps{}),
		Limits: snapshot.Limits{MaxRequestBodyBytes: m.env.Limits.RequestBody, MaxResponseBodyBytes: m.env.Limits.ResponseBody},
	})
	if err != nil {
		m.t.Fatal(err)
	}
	m.decoder, m.forwarder = steps, composed
}

// arrives returns the request of the client.
func (c *calling) arrives() *http.Request {
	method, path := c.q.method, c.q.path
	if method == "" {
		method = http.MethodPost
	}
	if path == "" {
		path = "/v1/chat/completions"
	}
	r := &http.Request{
		Method: method, URL: &url.URL{Path: path, RawQuery: c.q.query}, Host: "api.example.com", Header: c.q.header.Clone(),
		Body: io.NopCloser(strings.NewReader(c.q.body)), ContentLength: int64(len(c.q.body)),
	}
	if r.Header == nil {
		r.Header = http.Header{}
	}
	r.Header["Content-Type"] = []string{"application/json"}
	return r
}

// chunked is the stream.Chain of an onChunk Policy.
type chunked struct {
	x *exchange.Request
	f func(ctx context.Context, x filter.Exchange) error
}

// Run implements stream.Chain.
func (c chunked) Run(ctx context.Context, chunk *stream.Chunk) error {
	c.x.SetChunk(chunk)
	defer c.x.SetChunk(nil)
	return c.f(ctx, c.x.Exchange())
}

// Close implements stream.Chain.
func (chunked) Close() {}

// serve takes the call c through the Route as the request handler does, and returns the
// code that it ends with, "" for an answer, and how much of that the client got. look is
// called wherever a Policy, a leg or the client could be at work on it, and leaves says
// that the client goes away behind so many of these times.
func (m *measured) serve(c *calling, look func(), leaves int) (code string, got int) {
	m.t.Helper()
	ctx, end := context.WithCancelCause(m.t.Context())
	defer end(nil)
	var gone atomic.Bool
	leave := func() {
		gone.Store(true)
		end(context.Canceled)
	}
	if m.impatient {
		defer m.waits(leave)()
	}
	// The steps of a composition are at work at the same time.
	var at sync.Mutex
	looked := 0
	looks := func() {
		at.Lock()
		defer at.Unlock()
		if looked++; looked == leaves {
			leave()
		}
		look()
	}
	for _, leg := range m.legs {
		leg.look = looks
	}
	of := func(err error) string {
		if m.why = err.Error(); gone.Load() && errors.Is(err, context.Canceled) {
			return "gone"
		}
		if code, _ := errcode.CodeOf(err); code != "" {
			return code
		}
		if code := body.Code(err, body.SideRequest); code != "" {
			return code
		}
		return err.Error()
	}

	x := m.pool.Get()
	defer m.pool.Put(x)
	arrived := c.arrives()
	x.Begin(arrived, &exchange.Start{
		Time: epoch(), Listener: "public", Scheme: "https", Path: arrived.URL.Path,
		Source: filter.Source{IP: netip.MustParseAddr("203.0.113.7"), Peer: netip.MustParseAddrPort("203.0.113.7:51000")},
		Limits: snapshot.Limits{
			MaxRequestBodyBytes: m.env.Limits.RequestBody, MaxResponseBodyBytes: m.env.Limits.ResponseBody,
			MaxChunkBytes: m.env.Limits.Chunk, MaxBufferedBytes: m.budget.Total(),
		},
	})
	x.SetRoute(&snapshot.Route{
		Name: "chat", View: &expr.Route{Name: "chat"}, Protocol: v1alpha1.UpstreamProtocolAI, Decoder: m.decoder,
		Body: snapshot.BodyNeeds{RequestGate: true, DecodedJSON: c.read, ResponseGate: c.answered != nil},
	}, nil)
	if err := x.PrepareBody(ctx); err != nil {
		return of(err), 0
	}
	if c.q.principal != "" {
		x.Enter(&snapshot.Policy{}, phase.OnRequestHeaders, nil)
		if err := x.Exchange().SetIdentity(&filter.Identity{Principal: c.q.principal}); err != nil {
			return of(err), 0
		}
	}
	x.Enter(nil, phase.OnRequestBody, nil)
	looks()
	v, refused := m.decoder.Decode(ctx, x.Exchange())
	x.SetProtocol(v)
	if refused != nil {
		m.why = refused.Detail
		return refused.Code, 0
	}
	looks()
	if c.policy != nil {
		if err := c.policy(ctx, x.Exchange()); err != nil {
			return of(err), 0
		}
		looks()
	}
	o := x.Outbound()
	o.Deadline, o.Gates, o.Gone = m.clk.Now().Add(time.Minute), x, gone.Load
	if c.q.hooks != nil {
		o.Hooks = c.q.hooks
	}
	x.Enter(nil, phase.OnRoute, nil)
	u, err := m.forwarder.Forward(ctx, o)
	if err != nil {
		return of(err), 0
	}
	looks()
	x.SetResponse(u)
	if u.Sent == nil {
		u.Sent = func([]byte, bool) {}
	}
	if u.Generated != nil {
		m.why = u.Generated.Detail
		return u.Generated.Code, 0
	}
	defer func() {
		u.Leg.End(context.WithoutCancel(ctx))
		_ = u.Body.Close()
	}()
	if u.Source != nil && c.answered == nil {
		return m.streams(ctx, c, x, u, looks, of)
	}
	if c.answered != nil {
		if err := x.GateResponse(ctx); err != nil {
			return of(err), 0
		}
		looks()
		x.Enter(nil, phase.OnResponse, nil)
		if err := c.answered(ctx, x.Exchange()); err != nil {
			return of(err), 0
		}
		looks()
		reply := x.Reply()
		if m.route.Streams(x.Exchange(), reply.Header) {
			u.Source = m.route.Replay(x.Exchange(), reply.Header, reply.Body)
			return m.streams(ctx, c, x, u, looks, of)
		}
		u.Sent(reply.Body, true)
		return "", len(reply.Body)
	}
	for {
		n, err := u.Body.Read(m.buffer)
		got += n
		u.Sent(m.buffer[:n], false)
		looks()
		if errors.Is(err, io.EOF) {
			u.Sent(nil, true)
			return "", got
		}
		if err != nil {
			return of(err), got
		}
	}
}

// waits calls leave as soon as a stream waits for memory, until its result is called.
func (m *measured) waits(leave func()) (stop func()) {
	done, over := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(over)
		for m.budget.Waiting() == 0 {
			select {
			case <-done:
				return
			case <-time.After(100 * time.Microsecond):
			}
		}
		leave()
	}()
	return func() {
		close(done)
		<-over
	}
}

// streams gives the client the events of u.
func (m *measured) streams(ctx context.Context, c *calling, x *exchange.Request, u *snapshot.UpstreamResponse, look func(), of func(error) string) (code string, got int) {
	var chain stream.Chain
	if c.chunk != nil {
		chain = chunked{x, c.chunk}
	}
	s, err := x.OpenStream(chain, u.Source)
	if err != nil {
		return of(err), 0
	}
	defer s.Close()
	h := s.Half(stream.ToClient)
	for {
		p, err := u.Source.Next(ctx, h)
		if err != nil {
			if errors.Is(err, io.EOF) {
				u.Sent(nil, true)
				return "", got
			}
			return of(err), got
		}
		x.Enter(nil, phase.OnChunk, nil)
		out, err := h.Run(ctx, p)
		look()
		got += len(out)
		u.Sent(out, false)
		u.Source.Sent(out)
		h.Done()
		if err != nil {
			return of(err), got
		}
	}
}

// longText is the length of the long texts of the calls.
const longText = 300 << 10

// list returns n values of a JSON array, as value writes each.
func list(n int, value func(i int) string) string {
	var b strings.Builder
	for i := range n {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(value(i))
	}
	return b.String()
}

// always returns a value for list that is the same each time.
func always(value string) func(int) string { return func(int) string { return value } }

// docReply returns the answer of one provider, a document with the status 200.
func docReply(document string) func(*rig) []reply {
	return func(*rig) []reply {
		return []reply{{status: http.StatusOK, header: http.Header{"Content-Type": {"application/json"}}, body: document}}
	}
}

// streamReply is docReply for an event stream.
func streamReply(events string) func(*rig) []reply {
	return func(*rig) []reply {
		return []reply{{status: http.StatusOK, header: http.Header{"Content-Type": {"text/event-stream"}}, body: events}}
	}
}

// eventsOf returns the event stream of the data.
func eventsOf(data ...string) string { return "data: " + strings.Join(data, "\n\ndata: ") + "\n\n" }

// Answers of the APIs to a prompt, whose content is what their name says, in JSON.
func chatAnswer(message, reason string) string {
	return `{"id":"c1","object":"chat.completion","created":7,"model":"m","choices":[{"index":0,"message":{"role":"assistant",` + message +
		`},"finish_reason":"` + reason + `"}],"usage":{"prompt_tokens":2,"completion_tokens":3,"total_tokens":5}}`
}

func anthropicAnswer(blocks string) string {
	return `{"id":"m1","type":"message","role":"assistant","model":"m","content":[` + blocks +
		`],"stop_reason":"end_turn","usage":{"input_tokens":2,"output_tokens":3}}`
}

func geminiAnswer(parts string) string {
	return `{"candidates":[{"content":{"role":"model","parts":[` + parts +
		`]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":2,"candidatesTokenCount":3,"totalTokenCount":5}}`
}

func responsesAnswer(items string) string {
	return `{"id":"resp_1","object":"response","created_at":7,"status":"completed","model":"m","output":[` + items +
		`],"usage":{"input_tokens":2,"output_tokens":3,"total_tokens":5}}`
}

// streamOf has the mock of the provider say the answer in the stream of the operation of
// this name.
func streamOf(name string, answer mockai.Answer) func(*rig) []reply {
	return func(g *rig) []reply {
		o := named(name)
		mediaType := "text/event-stream"
		switch name {
		case bedrockStream, invokeStream:
			mediaType = "application/vnd.amazon.eventstream"
		case ollamaStream:
			mediaType = "application/x-ndjson"
		case geminiArray:
			mediaType = "application/json"
		default:
		}
		g.enqueue("acme", answer)
		from, _ := g.recorded(o)
		return []reply{{status: http.StatusOK, header: http.Header{"Content-Type": {mediaType}}, body: string(from)}}
	}
}

// The names of the operations that stream.
const (
	openaiStream, responsesStream = "chat, streamed", "responses, streamed"
	anthropicStream               = "messages, streamed"
	geminiArray, geminiStream     = "streamGenerateContent as an array", "streamGenerateContent as SSE"
	bedrockStream, invokeStream   = "converse-stream", "invoke-with-response-stream"
	mistralStream                 = "chat of mistral, streamed"
	ollamaStream                  = "chat of ollama, streamed"
)

// changes returns a Policy that reads the texts which of gives, and that gives those that
// are longer than a few words others as long as they are.
func changes(of func(ctx context.Context, x filter.Exchange) (*modelcall.Texts, error)) func(ctx context.Context, x filter.Exchange) error {
	return func(ctx context.Context, x filter.Exchange) error {
		texts, err := of(ctx, x)
		if err != nil || texts == nil {
			return err
		}
		defer texts.Drop()
		held := int64(0)
		defer func() { x.Release(held) }()
		for text := range texts.All() {
			n := int64(len(text.Bytes()))
			if n == 0 || text.Name || text.JSON {
				continue
			}
			if err := x.Reserve(jsonval.AllocSize(n, false)); err != nil {
				return err
			}
			held += jsonval.AllocSize(n, false)
			text.Set(bytes.Repeat([]byte("*"), int(n)))
		}
		return texts.Apply(ctx, x)
	}
}

// Policies that change the texts of the request, of a whole answer, and of an event.
func changesRequest() func(ctx context.Context, x filter.Exchange) error {
	return changes(func(ctx context.Context, x filter.Exchange) (*modelcall.Texts, error) {
		r, err := modelcall.Of(x).One().Request(ctx, x)
		if err != nil {
			return nil, err
		}
		return r.Texts(), nil
	})
}

func changesAnswer() func(ctx context.Context, x filter.Exchange) error {
	return changes(func(ctx context.Context, x filter.Exchange) (*modelcall.Texts, error) {
		a, err := modelcall.Of(x).One().Answer(ctx, x)
		if err != nil || a == nil {
			return nil, err
		}
		return a.Texts(), nil
	})
}

func changesEvents() func(ctx context.Context, x filter.Exchange) error {
	return changes(func(_ context.Context, x filter.Exchange) (*modelcall.Texts, error) {
		c, err := modelcall.ChunkOf(x)
		if err != nil {
			return nil, err
		}
		return c.Texts(), nil
	})
}

// replacedBy returns q with a Policy of the Upstream that puts body in the place of its own.
func replacedBy(q request, body string) request {
	q.hooks = &hooks{request: func(leg *filter.Leg) *filter.Response {
		swap(leg.Request, body)
		return nil
	}}
	return q
}

// keeps is a Policy that changes nothing.
func keeps(context.Context, filter.Exchange) error { return nil }

// chatOf returns the request for a chat with the messages, or whatever else stands in
// their place, and more members.
func chatOf(messages, more string) request {
	return request{body: `{"model":"chat","messages":[` + messages + `]` + more + `}`}
}

// invokeOf is chatOf for the operation of InvokeModel that streams or not.
func invokeOf(messages string, stream bool) request {
	return request{path: invocation(stream).q.path, body: `{"anthropic_version":"bedrock-2023-05-31","max_tokens":1000000,"messages":[` + messages + `]}`}
}

// saysUser returns the message of a user with the text, as JSON writes it.
func saysUser(text string) string { return `{"role":"user","content":"` + text + `"}` }

// requestCalls returns the model calls whose request takes the most memory for what it is.
func requestCalls(t *testing.T) []calling {
	const (
		openai, anthropic, gemini = v1alpha1.AIDialectOpenAI, v1alpha1.AIDialectAnthropic, v1alpha1.AIDialectGemini
		bedrock, mistral, ollama  = v1alpha1.AIDialectBedrock, v1alpha1.AIDialectMistral, v1alpha1.AIDialectOllama
	)
	long := strings.Repeat("a word ", longText/7)
	short := map[v1alpha1.AIDialect]func(*rig) []reply{
		openai: docReply(chatAnswer(`"content":"Hello."`, "stop")), mistral: docReply(chatAnswer(`"content":"Hello."`, "stop")),
		anthropic: docReply(anthropicAnswer(`{"type":"text","text":"Hello."}`)), gemini: docReply(geminiAnswer(`{"text":"Hello."}`)),
		bedrock: docReply(`{"output":{"message":{"role":"assistant","content":[{"text":"Hello."}]}},"stopReason":"end_turn","usage":{"inputTokens":2,"outputTokens":3,"totalTokens":5},"metrics":{"latencyMs":1}}`),
		ollama:  docReply(`{"model":"m","created_at":"2026-10-01T12:00:00Z","message":{"role":"assistant","content":"Hello."},"done":true,"done_reason":"stop","prompt_eval_count":2,"eval_count":3}`),
	}
	many := list(8000, func(i int) string {
		if i%2 == 0 {
			return saysUser("a")
		}
		return `{"role":"assistant","content":"b"}`
	})
	manyMessages := `{"model":"chat","messages":[` + many + `]}`
	tools := `,"tools":[` + list(1500, func(i int) string {
		return `{"type":"function","function":{"name":"f` + strconv.Itoa(i) + `","description":"d","parameters":{"type":"object","properties":{"a":{"type":"string"}}}}}`
	}) + `]`
	turns := saysUser("a") + `,{"role":"assistant","tool_calls":[` + list(3000, func(i int) string {
		return `{"id":"t` + strconv.Itoa(i) + `","type":"function","function":{"name":"f","arguments":"{\"a\":\"\\n\"}"}}`
	}) + `]},` + list(3000, func(i int) string { return `{"role":"tool","tool_call_id":"t` + strconv.Itoa(i) + `","content":"r"}` })
	stored := `{"model":"chat","input":[` + list(3000, func(i int) string {
		return `{"type":"item_reference","id":"` + tagged(t, "rs_"+strconv.Itoa(i), "alice", "acme") + `"}`
	}) + `]}`
	restores := replacedBy(request{path: "/v1/responses", principal: "alice", body: `{"model":"chat","input":"a"}`}, stored)
	manyItems := docReply(responsesAnswer(list(3000, func(i int) string { return `{"type":"reasoning","id":"rs_` + strconv.Itoa(i) + `","summary":[]}` })))
	image := `{"role":"user","content":[{"type":"text","text":"a"},{"type":"image_url","image_url":{"url":"data:image/png;base64,` + strings.Repeat("iVBORw0KGgoA", longText/12) + `"}}]}`

	out := []calling{
		{name: "a common request", dialect: openai, native: true, q: chatOf(saysUser("Say hello."), "")},
		{name: "a long text", dialect: openai, native: true, q: chatOf(saysUser(long), "")},
		{name: "many messages", dialect: openai, native: true, q: chatOf(many, "")},
		{name: "many messages that a CEL field reads", dialect: openai, native: true, q: chatOf(many, ""), read: true},
		{name: "many tools", dialect: openai, native: true, q: chatOf(saysUser("a"), tools)},
		{name: "many tool calls", dialect: openai, native: true, q: chatOf(turns, "")},
		{name: "many numbers", dialect: openai, native: true, q: chatOf(saysUser("a"), `,"x":[`+list(100_000, always("0"))+`]`)},
		{name: "many members", dialect: openai, native: true, q: chatOf(saysUser("a"), `,"x":{`+list(30_000, func(i int) string { return `"` + strconv.Itoa(i) + `":0` })+`}`)},
		{name: "a text that a Policy of the Route changes", dialect: anthropic, q: chatOf(saysUser(long), ""), policy: changesRequest()},
		{name: "many texts that a Policy of the Route changes", dialect: anthropic, q: chatOf(many, ""), policy: changesRequest()},
		{name: "a text with escapes that a Policy of the Route changes", dialect: anthropic, q: chatOf(saysUser(strings.Repeat(`\n`, longText)), ""), policy: changesRequest()},
		{
			name: "a long text of InvokeModel that a Policy of the Route changes", dialect: bedrock, native: true, q: invokeOf(saysUser(long), false),
			policy: changesRequest(), says: short[anthropic],
		},
		{name: "many messages of InvokeModel", dialect: bedrock, native: true, q: invokeOf(many, false), says: short[anthropic]},
		{name: "a body of a Policy of the Upstream", dialect: anthropic, q: replacedBy(chatOf(saysUser("a"), ""), manyMessages)},
		{
			name: "a body of a Policy of the Upstream with many stored items", dialect: openai, native: true, options: Options{Isolated: true},
			q: restores, says: manyItems,
		},
		{
			name: "a body of a Policy of the Upstream with many stored items, whose answer a Policy reads", dialect: openai, native: true,
			options: Options{Isolated: true, HoldDocuments: true}, q: restores, says: manyItems, answered: keeps,
		},
		{name: "a body that ends early", dialect: anthropic, q: request{body: strings.TrimSuffix(chatOf(many, "").body, "}")}, code: "RZ-AI-002"},
		{name: "a long body with a member twice", dialect: anthropic, q: chatOf(many, `,"model":"chat"`), code: "RZ-AI-002"},
		{name: "a long body for another model", dialect: anthropic, q: request{body: strings.Replace(chatOf(many, "").body, "chat", "other", 1)}, code: "RZ-AI-001"},
		{
			name: "more than the model accepts", dialect: anthropic, q: chatOf(saysUser(long), ""), code: "RZ-AI-003",
			spec: limits(v1alpha1.AIModelLimits{MaxOutputTokens: ptr(int64(40)), MaxInputTokens: ptr(int64(1000))}),
		},
		{
			name: "many stored items", dialect: openai, native: true, options: Options{Isolated: true},
			q:    request{path: "/v1/responses", principal: "alice", body: stored},
			says: docReply(responsesAnswer(`{"type":"message","id":"msg_1","status":"completed","role":"assistant","content":[{"type":"output_text","text":"Hello.","annotations":[]}]}`)),
		},
		{
			name: "many texts to embed", dialect: openai, native: true, q: request{path: "/v1/embeddings", body: `{"model":"chat","input":[` + list(2000, always(`"a"`)) + `]}`},
			says: docReply(`{"object":"list","data":[{"object":"embedding","index":0,"embedding":[0.5]}],"model":"m","usage":{"prompt_tokens":2,"total_tokens":2}}`),
		},
		{
			name: "many texts to embed for another API", dialect: gemini, q: request{path: "/v1/embeddings", body: `{"model":"chat","input":[` + list(100, always(`"a"`)) + `]}`},
			says: docReply(`{"embeddings":[` + list(100, always(`{"values":[0.5]}`)) + `]}`),
		},
	}
	for _, d := range []v1alpha1.AIDialect{openai, anthropic, gemini, bedrock, mistral, ollama} {
		of := func(what string, q request) calling {
			return calling{name: what + ", from the façade to " + string(d), dialect: d, q: q}
		}
		out = append(out,
			of("a common request", chatOf(saysUser("Say hello."), "")),
			of("a long text", chatOf(saysUser(long), "")),
			of("a text of escapes", chatOf(saysUser(strings.Repeat(`\"`, longText)), "")),
			of("a text of code points", chatOf(saysUser(strings.Repeat(`\u00e9`, longText/6)), "")),
			of("many messages", chatOf(many, "")),
			of("many tools", chatOf(saysUser("a"), tools)),
			of("many tool calls", chatOf(turns, `,"tools":[{"type":"function","function":{"name":"f"}}]`)),
			of("an image", chatOf(image, "")),
		)
	}
	for i := range out {
		if out[i].says == nil {
			out[i].says = short[out[i].dialect]
		}
	}
	return out
}

// answerCalls returns the model calls whose answer takes the most memory for what it is.
func answerCalls() []calling {
	const (
		openai, anthropic, gemini = v1alpha1.AIDialectOpenAI, v1alpha1.AIDialectAnthropic, v1alpha1.AIDialectGemini
		bedrock, mistral, ollama  = v1alpha1.AIDialectBedrock, v1alpha1.AIDialectMistral, v1alpha1.AIDialectOllama
	)
	long := strings.Repeat("a word ", longText/7)
	asks, streamed := chatOf(saysUser("a"), ""), chatOf(saysUser("a"), `,"stream":true`)
	toolCalls := `"content":null,"tool_calls":[` + list(3000, func(i int) string {
		return `{"id":"t` + strconv.Itoa(i) + `","type":"function","function":{"name":"f","arguments":"{\"a\":1}"}}`
	}) + `]`
	hold := Options{HoldStreams: true, HoldDocuments: true}
	fails := func(status int, body string) func(*rig) []reply {
		return func(*rig) []reply {
			return []reply{{status: status, header: http.Header{"Content-Type": {"application/json"}}, body: body}}
		}
	}
	cut := func(of func(*rig) []reply) func(*rig) []reply {
		return func(g *rig) []reply {
			r := of(g)
			r[0].body = r[0].body[:len(r[0].body)-len(r[0].body)/8]
			r[0].over = io.ErrUnexpectedEOF
			return r
		}
	}
	both := func(first, second func(*rig) []reply) func(*rig) []reply {
		return func(g *rig) []reply { return append(first(g), second(g)...) }
	}
	manyEvents := func(n int) string {
		return eventsOf(list(1, always(strings.Repeat("{\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"created\":7,\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"a\"},\"finish_reason\":null}]}\n\ndata: ", n)))+
			`{"id":"c1","object":"chat.completion.chunk","created":7,"model":"m","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`, "[DONE]")
	}
	longAnswer := docReply(chatAnswer(`"content":"`+long+`"`, "stop"))
	oneWord := mockai.Answer{Text: []string{"one ", long, "two "}}
	return []calling{
		{name: "a document that passes", dialect: openai, native: true, q: asks, says: longAnswer},
		{name: "a document that a Policy reads", dialect: openai, native: true, options: hold, q: asks, says: longAnswer, answered: changesAnswer()},
		{name: "many tool calls that a Policy reads", dialect: openai, native: true, options: hold, q: asks, says: docReply(chatAnswer(toolCalls, "tool_calls")), answered: changesAnswer()},
		{name: "a document of the façade", dialect: openai, q: asks, says: longAnswer},
		{name: "a translated document", dialect: anthropic, q: asks, says: docReply(anthropicAnswer(`{"type":"text","text":"` + long + `"}`))},
		{name: "a translated document of escapes", dialect: anthropic, q: asks, says: docReply(anthropicAnswer(`{"type":"text","text":"` + strings.Repeat(`\u0001`, longText/6) + `"}`))},
		{name: "a translated document of many texts", dialect: anthropic, q: asks, says: docReply(anthropicAnswer(list(8000, always(`{"type":"text","text":"a"}`))))},
		{name: "a translated document of many tool calls", dialect: anthropic, q: asks, says: docReply(anthropicAnswer(list(3000, func(i int) string {
			return `{"type":"tool_use","id":"t` + strconv.Itoa(i) + `","name":"f","input":{"a":1}}`
		})))},
		{name: "a translated document of many parts", dialect: gemini, q: asks, says: docReply(geminiAnswer(list(3000, always(`{"functionCall":{"name":"f","args":{"a":1}}}`))))},
		{name: "a translated document that a Policy reads", dialect: anthropic, options: hold, q: asks, says: docReply(anthropicAnswer(`{"type":"text","text":"` + long + `"}`)), answered: changesAnswer()},
		{name: "vectors", dialect: openai, native: true, q: request{path: "/v1/embeddings", body: `{"model":"chat","input":"a"}`}, says: docReply(
			`{"object":"list","data":[{"object":"embedding","index":0,"embedding":[` + list(60_000, always("0.25")) + `]}],"model":"m","usage":{"prompt_tokens":2,"total_tokens":2}}`)},
		{name: "translated vectors", dialect: gemini, q: request{path: "/v1/embeddings", body: `{"model":"chat","input":"a"}`}, says: docReply(`{"embeddings":[{"values":[` + list(60_000, always("0.25")) + `]}]}`)},
		{name: "translated vectors in base64", dialect: gemini, q: request{path: "/v1/embeddings", body: `{"model":"chat","input":"a","encoding_format":"base64"}`}, says: docReply(`{"embeddings":[{"values":[` + list(60_000, always("1")) + `]}]}`)},
		{name: "a long error", dialect: anthropic, q: asks, says: fails(http.StatusInternalServerError, `{"type":"error","error":{"type":"api_error","message":"`+long+`"}}`), code: "RZ-AI-005"},
		{name: "a document that breaks off", dialect: openai, native: true, options: hold, q: asks, says: cut(longAnswer), code: "RZ-AI-005"},
		{name: "a translated document that breaks off", dialect: anthropic, q: asks, says: cut(docReply(anthropicAnswer(`{"type":"text","text":"` + long + `"}`))), code: "RZ-AI-005"},
		{name: "a translated document with a fault in its last byte", dialect: anthropic, q: asks, says: docReply(strings.TrimSuffix(anthropicAnswer(list(8000, always(`{"type":"text","text":"a"}`))), "}") + "]"), code: "RZ-AI-005"},
		{name: "stored items that get tags", dialect: openai, native: true, options: Options{Isolated: true}, q: request{path: "/v1/responses", principal: "alice", body: `{"model":"chat","input":"a"}`}, says: docReply(responsesAnswer(list(4000, func(i int) string {
			return `{"type":"reasoning","id":"rs_` + strconv.Itoa(i) + `","summary":[]}`
		})))},
		{name: "a document for a stream", dialect: anthropic, q: streamed, says: docReply(anthropicAnswer(`{"type":"text","text":"` + long + `"}`))},
		{name: "a document of many tool calls for a stream", dialect: anthropic, q: streamed, says: docReply(anthropicAnswer(list(500, func(i int) string {
			return `{"type":"tool_use","id":"t` + strconv.Itoa(i) + `","name":"f","input":{"a":1}}`
		})))},

		{name: "a document of many choices for a stream", dialect: openai, q: streamed, says: docReply(`{"id":"c1","object":"chat.completion","created":7,"model":"m","choices":[` + list(512, func(i int) string {
			return `{"index":` + strconv.Itoa(i) + `,"message":{"role":"assistant","content":"a"},"finish_reason":"stop"}`
		}) + `]}`)},

		{name: "a stream with a long event", dialect: openai, native: true, q: streamed, says: streamOf(openaiStream, oneWord)},
		{name: "a stream with a long name of an event", dialect: openai, native: true, q: streamed, says: streamReply("event: " + long + "\n" + manyEvents(3))},
		{name: "a stream that begins with many comments", dialect: openai, native: true, q: streamed, says: streamReply(strings.Repeat(":\n\n", 20_000) + manyEvents(3))},
		{name: "a stream that begins with many events without content", dialect: openai, q: streamed, says: streamReply(strings.Repeat("data: {\"choices\":[]}\n\n", 3000) + manyEvents(3))},
		{name: "a stream of the Responses API with a long event", dialect: openai, native: true, says: streamOf(responsesStream, oneWord), q: request{
			path: "/v1/responses", body: `{"model":"chat","input":"a","stream":true}`,
		}},
		{name: "a stream with a long event of the façade", dialect: openai, q: streamed, says: streamOf(openaiStream, oneWord)},
		{name: "a stream with a long event from anthropic", dialect: anthropic, q: streamed, says: streamOf(anthropicStream, oneWord)},
		{name: "a stream with a long event from gemini", dialect: gemini, q: streamed, says: streamOf(geminiStream, oneWord)},
		{name: "a stream with a long event from bedrock", dialect: bedrock, q: streamed, says: streamOf(bedrockStream, oneWord)},
		{name: "a stream with a long event from mistral", dialect: mistral, q: streamed, says: streamOf(mistralStream, oneWord)},
		{name: "a stream with a long event of the API of ollama", dialect: ollama, native: true, says: streamOf(ollamaStream, oneWord), q: request{
			path: "/api/chat", body: `{"model":"chat",` + `"messages":[{"role":"user","content":"a"}]}`,
		}},
		{name: "a stream with a long chunk of InvokeModel", dialect: bedrock, native: true, q: invokeOf(saysUser("a"), true), says: streamOf(invokeStream, oneWord)},
		{name: "a stream that begins with a long chunk of InvokeModel", dialect: bedrock, native: true, q: invokeOf(saysUser("a"), true), says: streamOf(invokeStream, mockai.Answer{Text: []string{long, "two "}})},
		{name: "a stream that begins with a long event", dialect: anthropic, q: streamed, says: streamOf(anthropicStream, mockai.Answer{Text: []string{long, "two "}})},
		{name: "a stream of many events", dialect: openai, native: true, q: streamed, says: streamReply(manyEvents(3000))},
		{name: "a stream with an event of many tool calls", dialect: gemini, q: streamed, says: streamReply(eventsOf(geminiAnswer(list(500, always(`{"functionCall":{"name":"f","args":{"a":1}}}`)))))},
		{name: "a stream with an event of many texts", dialect: gemini, q: streamed, says: streamReply(eventsOf(geminiAnswer(list(1000, always(`{"text":"a"},{"thought":true,"text":"b"}`)))))},
		{name: "an array of a gemini API", dialect: gemini, native: true, says: streamOf(geminiArray, oneWord), q: request{
			path: "/v1beta/models/chat:streamGenerateContent", body: `{"contents":[{"parts":[{"text":"Say hello."}]}]}`,
		}},
		{name: "a stream that a Policy changes event by event", dialect: anthropic, options: Options{Chunks: true}, q: streamed, says: streamOf(anthropicStream, oneWord), chunk: changesEvents()},
		{name: "a stream of the client's API that a Policy changes event by event", dialect: openai, native: true, options: Options{Chunks: true}, q: streamed, says: streamOf(openaiStream, oneWord), chunk: changesEvents()},
		{name: "a stream of InvokeModel that a Policy changes chunk by chunk", dialect: bedrock, native: true, options: Options{Chunks: true}, q: invokeOf(saysUser("a"), true), says: streamOf(invokeStream, oneWord), chunk: changesEvents()},
		{name: "a stream of InvokeModel that a Policy reads whole", dialect: bedrock, native: true, options: hold, q: invokeOf(saysUser("a"), true), says: streamOf(invokeStream, oneWord), answered: changesAnswer()},
		{name: "a document of InvokeModel that a Policy reads", dialect: bedrock, native: true, options: hold, q: invokeOf(saysUser("a"), false), says: docReply(anthropicAnswer(`{"type":"text","text":"` + long + `"}`)), answered: changesAnswer()},
		{name: "a stream that a Policy reads whole", dialect: anthropic, options: hold, q: streamed, says: streamOf(anthropicStream, oneWord), answered: changesAnswer()},
		{name: "a stream of many events that a Policy reads whole", dialect: openai, native: true, options: hold, q: streamed, says: streamReply(manyEvents(3000)), answered: changesAnswer()},
		{name: "a stream that a Policy reads whole and leaves", dialect: openai, native: true, options: hold, q: streamed, says: streamOf(openaiStream, oneWord), answered: keeps},
		{name: "a stream that breaks off", dialect: anthropic, options: hold, q: streamed, says: cut(streamOf(anthropicStream, oneWord)), answered: keeps, code: "RZ-AI-005"},
		{name: "a long answer that breaks off before another one", dialect: anthropic, q: asks, says: both(cut(docReply(anthropicAnswer(`{"type":"text","text":"`+long+`"}`))), docReply(anthropicAnswer(`{"type":"text","text":"Hello."}`)))},
		{
			name: "a long refusal before another answer", dialect: openai, q: asks, spec: v1alpha1.AIModelSpec{ContentPolicyFallback: ptr(true)},
			says: both(docReply(chatAnswer(`"content":null,"x":"`+long+`"`, "content_filter")), longAnswer),
		},
		{name: "a long prompt and a long answer that a span shows", dialect: anthropic, spec: v1alpha1.AIModelSpec{CaptureContent: ptr(true)}, q: chatOf(saysUser(long), ""), says: docReply(anthropicAnswer(`{"type":"text","text":"` + long + `"}`))},
		{name: "a long stream that a span shows", dialect: anthropic, spec: v1alpha1.AIModelSpec{CaptureContent: ptr(true)}, q: streamed, says: streamOf(anthropicStream, mockai.Answer{Text: []string{long, long}})},
	}
}

// stepCalls returns the calls of several models for one request, whose bodies are there at
// the same time.
func stepCalls() []calling {
	const openai, anthropic, gemini = v1alpha1.AIDialectOpenAI, v1alpha1.AIDialectAnthropic, v1alpha1.AIDialectGemini
	long := strings.Repeat("a word ", longText/7)
	many := list(4000, func(i int) string {
		if i%2 == 0 {
			return saysUser("a")
		}
		return `{"role":"assistant","content":"b"}`
	})
	// ask is a step that has the model of the Upstream chat.
	ask := func(name string, change ...func(*v1alpha1.CompositionStep)) v1alpha1.CompositionStep {
		st := v1alpha1.CompositionStep{Name: name, Upstream: "llm", Path: "/v1/chat/completions", Group: name}
		for _, f := range change {
			f(&st)
		}
		return st
	}
	three := []v1alpha1.CompositionStep{ask("one"), ask("two"), ask("three")}
	hello, longAnswer := docReply(anthropicAnswer(`{"type":"text","text":"Hello."}`)), docReply(anthropicAnswer(`{"type":"text","text":"`+long+`"}`))
	manyTexts := docReply(anthropicAnswer(list(4000, always(`{"type":"text","text":"a"}`))))
	aggregate, sequential := v1alpha1.CompositionModeAggregate, v1alpha1.CompositionModeSequential
	// The first step is there for the second one alone, whose answer is that of the Route.
	reads := []v1alpha1.CompositionStep{
		ask("one", func(s *v1alpha1.CompositionStep) { s.Group = "" }),
		ask("two", func(s *v1alpha1.CompositionStep) { s.Group, s.When = "", "steps.one.body != null" }),
	}
	manyMessages := chatOf(many, "").body
	replaced := func() *hooks {
		return &hooks{request: func(leg *filter.Leg) *filter.Response {
			swap(leg.Request, manyMessages)
			return nil
		}}
	}
	return []calling{
		{name: "three models", dialect: anthropic, mode: aggregate, steps: three, q: chatOf(saysUser("a"), ""), says: hello},
		{name: "three models get a long text", dialect: anthropic, mode: aggregate, steps: three, q: chatOf(saysUser(long), ""), says: hello},
		{name: "three models get many messages", dialect: anthropic, mode: aggregate, steps: three, q: chatOf(many, ""), says: hello},
		{name: "three models of the client's API get many messages", dialect: openai, native: true, mode: aggregate, steps: three, q: chatOf(many, ""), says: docReply(chatAnswer(`"content":"Hello."`, "stop"))},
		{name: "three models get many messages beside a Token Budget", dialect: anthropic, options: Options{Budgeted: true}, mode: aggregate, steps: three, q: chatOf(many, ""), says: hello},
		{name: "three models get many messages of a Policy of the Upstream", dialect: anthropic, mode: aggregate, steps: three, q: request{body: chatOf(saysUser("a"), "").body, hooks: replaced()}, says: hello},
		{name: "three models say a long text", dialect: anthropic, mode: aggregate, steps: three, q: chatOf(saysUser("a"), ""), says: longAnswer},
		{name: "three models say many texts", dialect: anthropic, mode: aggregate, steps: three, q: chatOf(saysUser("a"), ""), says: manyTexts},
		{name: "three models get a body that ends early", dialect: anthropic, mode: aggregate, steps: three, q: request{body: strings.TrimSuffix(manyMessages, "}")}, says: hello, code: "RZ-AI-002"},
		{name: "a model after another that says a long text", dialect: anthropic, mode: sequential, steps: reads, q: chatOf(saysUser("a"), ""), says: longAnswer},
		{name: "a model after another that says many texts", dialect: gemini, mode: sequential, steps: reads, q: chatOf(saysUser("a"), ""), says: docReply(geminiAnswer(list(1000, always(`{"text":"a"},{"thought":true,"text":"b"}`))))},
	}
}

// TestCallReservesFirst covers the way of a model call: the heap is never above what the
// budget gave out for it but for the few KiB of a request, wherever it is on that way, and
// all of it has gone back in the end.
func TestCallReservesFirst(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector changes what small allocations take")
	}
	// What a call takes that does not grow with its bodies, which shows in full where these
	// take all of the last increment that the budget gave out for them.
	const ofACall = 12 << 10
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	for _, c := range slices.Concat(requestCalls(t), answerCalls(), stepCalls()) {
		t.Run(c.name, func(t *testing.T) {
			m := newRig(t).over(256 << 20)
			m.serves(&c)
			serve := func(look func()) {
				if code, got := m.serve(&c, look, 0); code != c.code || (got == 0) != (code != "") {
					t.Errorf("the call ends with %q after %d bytes, want %q: %s", code, got, c.code, m.why)
				}
			}
			// The first time leaves what is made once.
			serve(func() {})
			m.gauge.Watch()
			looks := 0
			serve(func() {
				// A stream of thousands of events is alike everywhere.
				if looks++; looks < 32 || looks%256 == 0 {
					m.gauge.Measure()
				}
			})
			m.gauge.Measure()
			t.Logf("%8d over, %9d reserved at most", m.gauge.Heap.Over, m.gauge.Peak)
			if over := m.gauge.Heap.Over; over > int64(max(len(c.steps), 1))*ofACall {
				t.Errorf("the heap was %d bytes above what was reserved, which was %d bytes at most", over, m.gauge.Peak)
			}
			m.gauge.Heap = nil
			if n := m.budget.Used(); n != 0 {
				t.Errorf("%d bytes stay reserved", n)
			}
		})
	}
}

// TestCallWithoutMemory covers a model call on a Node whose budget has no room for it, or
// runs out of it anywhere on the way: it ends with the code for that and no other, before
// the client has got anything of an answer or where a stream has to wait for memory, and
// nothing stays reserved, whether the client waits for that or goes away meanwhile.
func TestCallWithoutMemory(t *testing.T) {
	for _, c := range slices.Concat(requestCalls(t), answerCalls(), stepCalls()) {
		t.Run(c.name, func(t *testing.T) {
			m := newRig(t).over(256 << 20)
			m.serves(&c)
			m.impatient = true
			refused, waited := 0, 0
			for least, room, done := int64(0), int64(1), 0; done < 2 && !t.Failed(); room += 1 + (room-least)/4 {
				// Gates have three quarters of a budget at most.
				m.budget.SetTotal((room*4 + 2) / 3 * body.Increment)
				for _, leaves := range []int{0, 1 + int(room%7)} {
					code, _ := m.serve(&c, func() {}, leaves)
					switch code {
					case c.code:
						if leaves == 0 {
							done++
						}
					case body.CodeBudget:
						refused++
					case "gone":
						waited++
					default:
						t.Errorf("with room for %d bytes the call ends with %q, want %q or %q: %s", room*body.Increment, code, body.CodeBudget, c.code, m.why)
					}
					if n := m.budget.Used(); n != 0 {
						t.Errorf("with room for %d bytes %d of them stay reserved behind a call that ends with %q", room*body.Increment, n, code)
					}
				}
				if done == 0 && refused > 0 && room < int64(len(c.q.body))/body.Increment {
					least = room
				}
			}
			t.Logf("%d refused, %d waited", refused, waited)
			if refused == 0 {
				t.Error("no call is refused for want of memory")
			}
		})
	}
}
