// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package guardrail

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/ai/dialect/eventstream"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall/modelcalltest"
	"github.com/ravindu-rev/ruralz/internal/ai/price"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/ai/guardrail/detect"
	"github.com/ravindu-rev/ruralz/internal/filter/filtertest"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

const (
	block  = v1alpha1.GuardrailActionBlock
	redact = v1alpha1.GuardrailActionRedact
	flag   = v1alpha1.GuardrailActionFlag

	closed = v1alpha1.FailureModeClosed
	open   = v1alpha1.FailureModeOpen

	// mark is what stands in the place of a match.
	mark = detect.Marker
	// secret is what the detector words finds, and card what the detector card
	// does.
	secret = "nightjar"
	card   = "4111 1111 1111 1111"
)

// ptr returns a pointer to v.
func ptr[T any](v T) *T { return &v }

// detectors returns a config with the detectors words, a deny list, and card, a
// pattern.
func detectors(action v1alpha1.GuardrailAction) *v1alpha1.AIGuardrailConfig {
	return &v1alpha1.AIGuardrailConfig{Action: &action, Detectors: []v1alpha1.GuardrailDetector{
		{Name: "words", DenyList: []string{secret}},
		{Name: "card", Pattern: `\b(?:[0-9][ -]?){13,16}\b`},
	}}
}

// moderated returns a config with a moderation detector for each of the names,
// which asks the AIProvider of its own name.
func moderated(action v1alpha1.GuardrailAction, names ...string) *v1alpha1.AIGuardrailConfig {
	return asking(&v1alpha1.AIGuardrailConfig{Action: &action}, names...)
}

// asking returns cfg with those of moderated behind its own detectors.
func asking(cfg *v1alpha1.AIGuardrailConfig, names ...string) *v1alpha1.AIGuardrailConfig {
	for _, name := range names {
		cfg.Detectors = append(cfg.Detectors, v1alpha1.GuardrailDetector{Name: name, Moderation: &v1alpha1.GuardrailModeration{Provider: name}})
	}
	return cfg
}

// env returns the environment that a Policy with the name is built in.
func env(name string, mode v1alpha1.FailureMode, cfg *v1alpha1.AIGuardrailConfig) filter.BuildEnv {
	return filter.BuildEnv{
		Policy: &v1alpha1.Policy{Metadata: v1alpha1.ObjectMeta{Name: name}, Spec: v1alpha1.PolicySpec{Type: Type, FailureMode: &mode}},
		Config: cfg, Scope: phase.ScopeRoute, Phases: phase.Of(phase.OnRequestBody, phase.OnChunk, phase.OnResponse),
	}
}

// policy runs a Filter as the executor does: with a slot of its own for its state,
// and with its failureMode. It counts and logs into itself.
//
// counts has the decisions by Phase and action, and what the calls of the moderation
// detectors record by the name of the detector.
type policy struct {
	*Filter
	state any
	// failed are the calls in which the Policy could not decide, and skipped is
	// set once it has failed open before commit, which takes it out of the request.
	failed  []filter.Result
	skipped bool
	counts  map[string]uint64
	logs    *bytes.Buffer
	clock   *clocktest.Fake
	route   emit.RouteMetrics
}

// counter counts into a map.
type counter struct {
	counts map[string]uint64
	name   string
}

// Add implements emit.Counter.
func (c counter) Add(_ emit.Stripe, n uint64) { c.counts[c.name] += n }

// Record implements emit.Histogram: it adds up.
func (c counter) Record(_ emit.Stripe, n uint64) { c.counts[c.name] += n }

// RecordExemplar implements emit.Histogram.
func (c counter) RecordExemplar(s emit.Stripe, n uint64, _ emit.Exemplar) { c.Record(s, n) }

// money counts an amount into a map, in millionths.
type money counter

// Add implements emit.MoneyCounter.
func (m money) Add(_ emit.Stripe, c price.Cost) {
	whole, _ := c.Fixed()
	m.counts[m.name] += uint64(whole) //nolint:gosec // G115: a cost is not negative.
}

// newPolicy builds the Policy with the name.
func newPolicy(t testing.TB, name string, mode v1alpha1.FailureMode, cfg *v1alpha1.AIGuardrailConfig) *policy {
	t.Helper()
	p := &policy{counts: map[string]uint64{}, logs: new(bytes.Buffer), clock: clocktest.New(time.Unix(1, 0))}
	e := env(name, mode, cfg)
	e.Clock = p.clock
	e.Metrics = &emit.PolicyMetrics{AI: emit.NoopPolicyAI()}
	for _, ph := range phases() {
		for i, a := range catalog.AIGuardrailActions() {
			e.Metrics.AI.Guardrail[ph][i] = counter{p.counts, ph.String() + " " + a}
		}
	}
	p.route.AI = emit.NoopRouteAI()
	for i, d := range cfg.Detectors {
		if d.Moderation == nil {
			continue
		}
		m := emit.NoopAICall()
		m.Tokens[emit.AITokensInput] = counter{p.counts, d.Name + " input"}
		m.Duration, m.Settled = counter{p.counts, d.Name + " duration"}, counter{p.counts, d.Name + " settled"}
		m.UsageMissing[emit.AIUsageInterrupted] = counter{p.counts, d.Name + " interrupted"}
		m.Cost = []emit.MoneyCounter{money{p.counts, d.Name + " cost 0"}, money{p.counts, d.Name + " cost 1"}}
		// The IDs of a Plan are any that are not those of another call.
		id := emit.AICallID(100 - i)
		e.Metrics.AI.Calls = append(e.Metrics.AI.Calls, id)
		p.route.AI.PolicyCalls = append(p.route.AI.PolicyCalls, emit.AIPolicyCall{ID: id, Metrics: m})
	}
	e.Logger = slog.New(slog.NewTextHandler(p.logs, &slog.HandlerOptions{Level: slog.LevelDebug, ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
		if a.Key == slog.TimeKey {
			return slog.Attr{}
		}
		return a
	}}))
	f, err := Factory{}.Build(t.Context(), e)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	p.Filter = f.(*Filter)
	return p
}

// Handle implements filter.Filter.
func (p *policy) Handle(ctx context.Context, ph phase.Phase, x filter.Exchange) filter.Result {
	if p.skipped {
		return filter.Next()
	}
	o := x.(*modelcalltest.Exchange)
	o.State, p.state, o.RouteMetricsV = p.state, o.State, &p.route
	defer func() { o.State, p.state = p.state, o.State }()
	var before []byte
	if c := x.Chunk(); c != nil {
		before = bytes.Clone(c.Data())
	}
	r := p.Filter.Handle(ctx, ph, x)
	if o.Replaced != nil && !o.Msg.Generated() {
		o.Msg = &filtertest.Message{Code: o.Replaced.Status, Gen: true}
	}
	if r.Outcome != filter.CannotDecide {
		return r
	}
	p.failed = append(p.failed, r)
	early := errors.Is(r.Err, filter.ErrBudget) && ph != phase.OnChunk
	if !p.open || early || errors.Is(r.Err, filter.ErrTooLarge) {
		return r
	}
	if ph != phase.OnChunk {
		p.skipped = true
	} else if !r.Passed && !bytes.Equal(x.Chunk().Data(), before) {
		if err := x.Chunk().Replace(before); err != nil {
			panic(err)
		}
	}
	return filter.Next()
}

// finish is Finish with the state of the Policy.
func (p *policy) finish(ctx context.Context, x *modelcalltest.Exchange) {
	x.State = p.state
	p.Finish(ctx, x)
	p.state = x.State
}

// code returns the code with which the executor answers for r in the Phase.
func code(ph phase.Phase, r filter.Result) string {
	switch {
	case errors.Is(r.Err, filter.ErrBudget):
		return "RZ-RT-004"
	case errors.Is(r.Err, filter.ErrTooLarge) && ph == phase.OnChunk:
		return "RZ-RT-013"
	case errors.Is(r.Err, filter.ErrTooLarge):
		return "RZ-RT-003"
	case r.Code != "":
		return r.Code
	case ph == phase.OnRequestBody:
		return "RZ-RT-011"
	default:
		return "RZ-RT-012"
	}
}

// outOfTime reports whether the Policy cannot decide since the request is over.
func outOfTime(err error) bool {
	var r *reason
	return errors.As(err, &r) && r.ErrorType() == errTypeDeadline
}

// ask takes x through onRequestBody of the Policies, in the order of the chain. It
// returns the response that ends the request, and nil where it goes on.
func ask(ctx context.Context, x *modelcalltest.Exchange, ps ...*policy) *filter.Response {
	for _, p := range ps {
		switch r := p.Handle(ctx, phase.OnRequestBody, x); r.Outcome {
		case filter.Respond:
			return r.Response
		case filter.CannotDecide:
			return &filter.Response{Status: http.StatusServiceUnavailable, Code: code(phase.OnRequestBody, r)}
		default:
		}
	}
	return nil
}

// respond takes x through onResponse of the Policies, the last of the chain first.
// It returns the response that takes the place of the answer, and nil where that
// goes on.
func respond(ctx context.Context, x *modelcalltest.Exchange, ps ...*policy) *filter.Response {
	for _, p := range slices.Backward(ps) {
		if r := p.Handle(ctx, phase.OnResponse, x); r.Outcome == filter.CannotDecide && x.Replaced == nil {
			x.Replaced = &filter.Response{Status: http.StatusBadGateway, Code: code(phase.OnResponse, r)}
			x.Msg = &filtertest.Message{Code: x.Replaced.Status, Gen: true}
		}
	}
	return x.Replaced
}

// flowed is what became of a stream: what the client reads, and the code that it
// ends with.
type flowed struct {
	client
	sent []string
	code string
}

// flow takes a stream of the surface through onChunk of the Policies, the last of
// the chain first.
func flow(ctx context.Context, t testing.TB, x *modelcalltest.Exchange, s surface, frames []string, ps ...*policy) flowed {
	t.Helper()
	var fs []filter.Filter
	for _, p := range slices.Backward(ps) {
		fs = append(fs, p)
	}
	out := x.Stream(ctx, t, s.media, s.frame(t, frames), fs...)
	f := flowed{sent: out.Sent, code: out.Code}
	if out.Undecided != nil {
		f.code = code(phase.OnChunk, *out.Undecided)
	}
	f.client = s.read(t, x.Format(), strings.Join(out.Sent, ""), f.code == "")
	return f
}

// The media types of the streams.
const (
	sse    = "text/event-stream"
	lines  = "application/x-ndjson"
	array  = "application/json"
	events = "application/vnd.amazon.eventstream"
)

// surface is one API as a client calls it, native or as the façade.
type surface struct {
	name    string
	dialect v1alpha1.AIDialect
	path    string
	// ask is a request and answer a whole answer, with an @ in each text that the
	// document names for the API, and fields are the paths of those of the request.
	ask, answer string
	fields      []string
	// media is the media type of a stream, and stream returns the payloads of its
	// events, for an AWS event stream behind the name of the event: a text in the
	// pieces of text, and then a tool call whose arguments have the pieces of args.
	media  string
	stream func(text, args []string) []string
	// calls says that arguments come in pieces, those of a JSON text, and pieced that
	// each string of them does, which is a text of its own then.
	calls, pieced bool
}

// quote returns s as a JSON string.
func quote(s string) string {
	b, err := json.Marshal(s)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// fill returns the template with the text i in the place of each @, as a JSON
// string has it.
func fill(template string, texts ...string) string {
	var b strings.Builder
	parts := strings.Split(template, "@")
	for i, part := range parts {
		if b.WriteString(part); i < len(parts)-1 {
			text := quote(texts[min(i, len(texts)-1)])
			b.WriteString(text[1 : len(text)-1])
		}
	}
	return b.String()
}

// only returns texts for fill: text in the place n of those of the template, and
// other in the rest.
func only(template string, n int, text, other string) []string {
	out := slices.Repeat([]string{other}, strings.Count(template, "@"))
	out[n] = text
	return out
}

// plain returns the streams in which the pieces are those of a text, by their names: of
// the answer and, where the API gives them so, of a string in the arguments of a call.
func (s surface) plain(pieces []string) map[string][]string {
	out := map[string][]string{s.name: s.stream(pieces, nil)}
	if s.pieced {
		out[s.name+", in a call"] = s.stream(nil, pieces)
	}
	return out
}

// request returns the request of the surface with the body.
func (s surface) request(body string) modelcalltest.Request {
	return modelcalltest.Request{Dialect: s.dialect, Path: s.path, Body: body}
}

// chunked reports InvokeModel, whose stream has each event of Messages in a chunk, in
// base64.
func (s surface) chunked() bool { return strings.HasSuffix(s.path, "/invoke") }

// versioned returns a body of Messages as one of InvokeModel, which has the version in the
// place of the model.
func versioned(body string) string {
	return strings.Replace(body, `"model":"chat"`, `"anthropic_version":"bedrock-2023-05-31"`, 1)
}

// opened returns the bytes of a stream in which a text can be looked for: the events of
// InvokeModel out of their chunks, each on a line, and the bytes themselves of every other
// API.
func (s surface) opened(t testing.TB, body string) string {
	t.Helper()
	if !s.chunked() {
		return body
	}
	var b strings.Builder
	f := dialect.NewFramer(dialect.FramingEvents, 1<<24)
	for frame, err := range f.Feed([]byte(body)) {
		if err != nil {
			t.Fatalf("split %q: %v", body, err)
		}
		m, err := eventstream.Parse(frame)
		if err != nil {
			t.Fatalf("parse %q: %v", frame, err)
		}
		var chunk struct{ Bytes []byte }
		if err := json.Unmarshal(m.Payload, &chunk); err != nil {
			t.Fatalf("the payload %q: %v", m.Payload, err)
		}
		b.Write(append(chunk.Bytes, '\n'))
	}
	return b.String()
}

// streaming returns a request of the surface for a stream.
func (s surface) streaming() modelcalltest.Request {
	r := modelcalltest.Request{Dialect: s.dialect, Path: s.path, Stream: true}
	switch {
	case s.chunked():
		r.Path += "-with-response-stream"
		r.Body = versioned(`{"model":"chat","max_tokens":5,"messages":[{"role":"user","content":"hello"}]}`)
	case s.dialect == v1alpha1.AIDialectGemini:
		r.Body = `{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}`
	case s.dialect == v1alpha1.AIDialectBedrock:
		r.Body = `{"messages":[{"role":"user","content":[{"text":"hello"}]}]}`
	case s.path == "/v1/responses":
		r.Body = `{"model":"chat","stream":true,"input":"hello"}`
	default:
		r.Body = `{"model":"chat","max_tokens":5,"stream":true,"messages":[{"role":"user","content":"hello"}]}`
	}
	return r
}

// frame returns the bytes of a stream whose events have the payloads.
func (s surface) frame(t testing.TB, payloads []string) string {
	t.Helper()
	var b strings.Builder
	for i, p := range payloads {
		switch s.media {
		case sse:
			if name, ok := strings.CutPrefix(p, `{"type":"`); ok {
				name, _, _ = strings.Cut(name, `"`)
				b.WriteString("event: " + name + "\n")
			}
			b.WriteString("data: " + p + "\n\n")
		case lines:
			b.WriteString(p + "\n")
		case array:
			b.WriteString(map[bool]string{true: "[", false: ",\n"}[i == 0] + p)
		default:
			name, payload, _ := strings.Cut(p, " ")
			if s.chunked() {
				name, payload = "chunk", `{"bytes":"`+base64.StdEncoding.EncodeToString([]byte(p))+`","p":"abc"}`
			}
			m := eventstream.Message{Payload: []byte(payload)}
			for _, h := range [][2]string{{eventstream.HeaderEventType, name}, {eventstream.HeaderContentType, "application/json"}, {eventstream.HeaderMessageType, "event"}} {
				h, err := eventstream.AppendHeader(m.HeaderBlock, h[0], h[1])
				if err != nil {
					t.Fatal(err)
				}
				m.HeaderBlock = h
			}
			message, err := eventstream.Append(nil, m)
			if err != nil {
				t.Fatal(err)
			}
			b.Write(message)
		}
	}
	if s.media == array {
		b.WriteString("]\n")
	}
	return b.String()
}

// client is what a client makes of a stream: every run put together, in the order
// in which they begin, and the texts that come whole. What says with each piece of a
// string where that stands is there once.
type client struct{ runs, whole []string }

// read reads the bytes of a stream as a client does. One that is complete has to
// say so itself, and to end each of its runs.
func (s surface) read(t testing.TB, format dialect.Format, body string, complete bool) client {
	t.Helper()
	framing := format.Framing(s.media)
	r := dialect.NewReader(format, framing, dialect.AnswerOptions{Runs: true})
	f := dialect.NewFramer(framing, 1<<24)
	var out client
	at, placed := map[dialect.Run]int{}, map[dialect.Run]bool{}
	event := func(frame []byte, err error) {
		if err != nil {
			t.Fatalf("split %q: %v", body, err)
		}
		if len(frame) == 0 {
			return
		}
		e, err := r.Read(frame)
		if err != nil {
			t.Fatalf("read the frame %q: %v", frame, err)
		}
		for i := range e.Texts {
			text := string(e.TextBytes(nil, e.Texts[i]))
			run, ok := e.Run(i)
			if !ok {
				of, _, place := e.Place(i)
				if !place || !placed[of] {
					out.whole = append(out.whole, text)
				}
				placed[of] = place
				continue
			}
			n, there := at[run]
			if !there {
				n = len(out.runs)
				at[run], out.runs = n, append(out.runs, "")
			}
			out.runs[n] += text
		}
		for run := range e.Ends() {
			delete(at, run)
		}
	}
	for frame, err := range f.Feed([]byte(body)) {
		event(frame, err)
	}
	rest, err := f.Close()
	if !complete {
		return out
	}
	event(rest, err)
	if !r.Complete() || len(at) > 0 {
		t.Errorf("the stream is not whole, with %d runs open: %q", len(at), body)
	}
	return out
}

// chunkOf returns the payload of a chunk of Chat Completions with the delta.
func chunkOf(delta, finish string) string {
	return `{"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":` + delta + `,"finish_reason":` + finish + `}]}`
}

// chatStream is the stream of Chat Completions.
func chatStream(text, args []string) []string {
	out := []string{chunkOf(`{"role":"assistant","content":""}`, "null")}
	for _, p := range text {
		out = append(out, chunkOf(`{"content":`+quote(p)+`}`, "null"))
	}
	for i, p := range args {
		id := ""
		if i == 0 {
			id = `"id":"t1","type":"function",`
		}
		name := ""
		if i == 0 {
			name = `"name":"f",`
		}
		out = append(out, chunkOf(`{"tool_calls":[{"index":0,`+id+`"function":{`+name+`"arguments":`+quote(p)+`}}]}`, "null"))
	}
	return append(out, chunkOf(`{}`, map[bool]string{true: `"tool_calls"`, false: `"stop"`}[len(args) > 0]), "[DONE]")
}

// responsesStream is the stream of Responses, which gives each text again when it
// has ended.
func responsesStream(text, args []string) []string {
	var out []string
	add := func(event string) {
		kind, rest, _ := strings.Cut(event, " ")
		out = append(out, `{"type":"`+kind+`","sequence_number":`+strconv.Itoa(len(out))+`,`+rest+`}`)
	}
	add(`response.created "response":{"id":"r1","object":"response","status":"in_progress","model":"m","output":[]}`)
	var output []string
	if len(text) > 0 {
		all := quote(strings.Join(text, ""))
		add(`response.output_item.added "output_index":0,"item":{"id":"m1","type":"message","status":"in_progress","role":"assistant","content":[]}`)
		for _, p := range text {
			add(`response.output_text.delta "item_id":"m1","output_index":0,"content_index":0,"delta":` + quote(p))
		}
		add(`response.output_text.done "item_id":"m1","output_index":0,"content_index":0,"text":` + all)
		output = append(output, `{"id":"m1","type":"message","role":"assistant","content":[{"type":"output_text","text":`+all+`,"annotations":[]}]}`)
	}
	if len(args) > 0 {
		all, at := quote(strings.Join(args, "")), strconv.Itoa(len(output))
		add(`response.output_item.added "output_index":` + at + `,"item":{"id":"f1","type":"function_call","call_id":"t1","name":"f","arguments":""}`)
		for _, p := range args {
			add(`response.function_call_arguments.delta "item_id":"f1","output_index":` + at + `,"delta":` + quote(p))
		}
		add(`response.function_call_arguments.done "item_id":"f1","output_index":` + at + `,"arguments":` + all)
		output = append(output, `{"id":"f1","type":"function_call","call_id":"t1","name":"f","arguments":`+all+`}`)
	}
	add(`response.completed "response":{"id":"r1","object":"response","status":"completed","model":"m","output":[` + strings.Join(output, ",") +
		`],"usage":{"input_tokens":1,"output_tokens":2,"total_tokens":3}}`)
	return out
}

// messagesStream is the stream of Messages.
func messagesStream(text, args []string) []string {
	out := []string{`{"type":"message_start","message":{"id":"m1","type":"message","role":"assistant","model":"m","content":[],"stop_reason":null,"usage":{"input_tokens":1,"output_tokens":1}}}`}
	at := 0
	add := func(start, member string, pieces []string) {
		if len(pieces) == 0 {
			return
		}
		index := `"index":` + strconv.Itoa(at)
		out = append(out, `{"type":"content_block_start",`+index+`,"content_block":`+start+`}`)
		for _, p := range pieces {
			out = append(out, `{"type":"content_block_delta",`+index+`,"delta":{`+member+`:`+quote(p)+`}}`)
		}
		out = append(out, `{"type":"content_block_stop",`+index+`}`)
		at++
	}
	add(`{"type":"text","text":""}`, `"type":"text_delta","text"`, text)
	add(`{"type":"tool_use","id":"t1","name":"f","input":{}}`, `"type":"input_json_delta","partial_json"`, args)
	return append(out, `{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":9}}`, `{"type":"message_stop"}`)
}

// invoked returns Messages as Bedrock has it in InvokeModel: with the same events, each in
// a chunk of an AWS event stream.
func invoked(s surface) surface {
	s.name, s.dialect, s.path, s.media = "InvokeModel", v1alpha1.AIDialectBedrock, "/model/chat/invoke", events
	s.ask = versioned(s.ask)
	return s
}

// converseStream is the stream of Converse.
func converseStream(text, args []string) []string {
	out := []string{`messageStart {"role":"assistant"}`}
	at := 0
	add := func(start, before, after string, pieces []string) {
		if len(pieces) == 0 {
			return
		}
		index := `{"contentBlockIndex":` + strconv.Itoa(at)
		if start != "" {
			out = append(out, `contentBlockStart `+index+`,"start":`+start+`}`)
		}
		for _, p := range pieces {
			out = append(out, `contentBlockDelta `+index+`,"delta":`+before+quote(p)+after+`}`)
		}
		out = append(out, `contentBlockStop `+index+`}`)
		at++
	}
	add("", `{"text":`, `}`, text)
	add(`{"toolUse":{"toolUseId":"t1","name":"f"}}`, `{"toolUse":{"input":`, `}}`, args)
	return append(out, `messageStop {"stopReason":"end_turn"}`, `metadata {"usage":{"inputTokens":1,"outputTokens":2,"totalTokens":3}}`)
}

// generateStream is the stream of generateContent, in which a call comes as one
// value.
func generateStream(text, args []string) []string {
	part := func(part, rest string) string {
		return `{"candidates":[{"content":{"parts":[` + part + `],"role":"model"}` + rest + `,"index":0}],"modelVersion":"m"}`
	}
	var out []string
	for _, p := range text {
		out = append(out, part(`{"text":`+quote(p)+`}`, ""))
	}
	if len(args) > 0 {
		out = append(out, part(`{"functionCall":{"name":"f","args":`+strings.Join(args, "")+`}}`, ""))
	}
	return append(out, `{"candidates":[{"content":{"parts":[{"text":""}],"role":"model"},"finishReason":"STOP","index":0}],"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":2},"modelVersion":"m"}`)
}

// piecedStream is the stream of generateContent in which Vertex AI gives a string of
// the arguments, whose place is $.q, in the pieces of args.
func piecedStream(text, args []string) []string {
	out := generateStream(text, nil)
	if len(args) == 0 {
		return out
	}
	out = append(out[:len(out)-1], generated(begun))
	for _, p := range args {
		out = append(out, generated(called(piece("$.q", p, true))))
	}
	return append(out, generated(over), stopped)
}

const (
	// begun starts a call whose arguments follow in pieces, and over ends one.
	begun = `{"functionCall":{"name":"f","willContinue":true}}`
	over  = `{"functionCall":{}}`
	// stopped is the last chunk of generateContent, with nothing in it.
	stopped = `{"candidates":[{"finishReason":"STOP","index":0}],"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":2},"modelVersion":"m"}`
)

// generated returns the payload of a chunk of generateContent with the parts.
func generated(parts ...string) string {
	return `{"candidates":[{"content":{"parts":[` + strings.Join(parts, ",") + `],"role":"model"},"index":0}],"modelVersion":"m"}`
}

// called returns a part of generateContent that gives the entries of the arguments of a
// call and goes on in the next one.
func called(entries ...string) string {
	return `{"functionCall":{"partialArgs":[` + strings.Join(entries, ",") + `],"willContinue":true}}`
}

// piece returns an entry for called: a piece of the string at the path, which more says
// is not the last.
func piece(path, text string, more bool) string {
	out := `{"jsonPath":` + quote(path) + `,"stringValue":` + quote(text)
	if more {
		out += `,"willContinue":true`
	}
	return out + "}"
}

// ollamaStream is the stream of /api/chat, in which a call comes as one value.
func ollamaStream(text, args []string) []string {
	line := func(message, rest string) string {
		return `{"model":"m","created_at":"2026-01-01T00:00:00Z","message":{"role":"assistant",` + message + `},` + rest + `}`
	}
	var out []string
	for _, p := range text {
		out = append(out, line(`"content":`+quote(p), `"done":false`))
	}
	if len(args) > 0 {
		out = append(out, line(`"content":"","tool_calls":[{"function":{"name":"f","arguments":`+strings.Join(args, "")+`}}]`, `"done":false`))
	}
	return append(out, line(`"content":""`, `"done":true,"done_reason":"stop","prompt_eval_count":1,"eval_count":2`))
}

// surfaces returns every API, native and as the façade.
func surfaces() []surface {
	const chat = `{"model":"chat","messages":[{"role":"system","content":"@"},{"role":"user","content":[{"type":"text","text":"@"}]},` +
		`{"role":"assistant","content":[{"type":"refusal","refusal":"@"}],"tool_calls":[{"id":"t1","type":"function","function":{"name":"f","arguments":"{\"q\":\"@\"}"}}]},` +
		`{"role":"tool","tool_call_id":"t1","content":"@"}],"tools":[{"type":"function","function":{"name":"f","description":"@"}}]}`
	chatFields := []string{
		"messages[0].content", "messages[1].content[0].text", "messages[2].content[0].refusal",
		"messages[2].tool_calls[0].function.arguments", "messages[3].content", "tools[0].function.description",
	}
	const chatAnswer = `{"id":"c1","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"@",` +
		`"tool_calls":[{"id":"t1","type":"function","function":{"name":"f","arguments":"{\"q\":\"@\"}"}}]},"finish_reason":"tool_calls"}],` +
		`"usage":{"prompt_tokens":1,"completion_tokens":2,"total_tokens":3}}`
	out := []surface{
		{name: "the façade", ask: chat, fields: chatFields, answer: chatAnswer, media: sse, stream: chatStream, calls: true},
		{
			name: "Chat Completions", dialect: v1alpha1.AIDialectOpenAI,
			ask: chat, fields: chatFields, answer: chatAnswer, media: sse, stream: chatStream, calls: true,
		},
		{
			name: "Mistral", dialect: v1alpha1.AIDialectMistral,
			ask: `{"model":"chat","messages":[{"role":"user","content":[{"type":"text","text":"@"}]},` +
				`{"role":"assistant","content":[{"type":"thinking","thinking":[{"type":"text","text":"@"}]}],"tool_calls":[{"id":"t1","function":{"name":"f","arguments":"{\"q\":\"@\"}"}}]},` +
				`{"role":"tool","tool_call_id":"t1","content":"@"}]}`,
			fields: []string{
				"messages[0].content[0].text", "messages[1].content[0].thinking[0].text",
				"messages[1].tool_calls[0].function.arguments", "messages[2].content",
			},
			answer: chatAnswer, media: sse, stream: chatStream, calls: true,
		},
		{
			name: "Responses", dialect: v1alpha1.AIDialectOpenAI, path: "/v1/responses",
			ask: `{"model":"chat","instructions":"@","input":[{"role":"user","content":"@"},{"role":"user","content":[{"type":"input_text","text":"@"}]},` +
				`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"@","annotations":[]},{"type":"refusal","refusal":"@"}]},` +
				`{"type":"function_call","call_id":"t1","name":"f","arguments":"{\"q\":\"@\"}"},{"type":"function_call_output","call_id":"t1","output":"@"},` +
				`{"type":"custom_tool_call","call_id":"t2","name":"g","input":"@"},{"type":"custom_tool_call_output","call_id":"t2","output":"@"}]}`,
			fields: []string{
				"instructions", "input[0].content", "input[1].content[0].text", "input[2].content[0].text", "input[2].content[1].refusal",
				"input[3].arguments", "input[4].output", "input[5].input", "input[6].output",
			},
			answer: `{"id":"r1","object":"response","status":"completed","model":"m","output":[{"id":"m1","type":"message","role":"assistant","status":"completed",` +
				`"content":[{"type":"output_text","text":"@","annotations":[]}]},{"id":"f1","type":"function_call","call_id":"t1","name":"f","arguments":"{\"q\":\"@\"}"}],` +
				`"usage":{"input_tokens":1,"output_tokens":2,"total_tokens":3}}`,
			media: sse, stream: responsesStream, calls: true,
		},
		{
			name: "Messages", dialect: v1alpha1.AIDialectAnthropic,
			ask: `{"model":"chat","max_tokens":5,"system":"@","messages":[{"role":"user","content":"@"},` +
				`{"role":"assistant","content":[{"type":"thinking","thinking":"@","signature":"c2ln"},{"type":"text","text":"@"},{"type":"tool_use","id":"t1","name":"f","input":{"q":"@"}}]},` +
				`{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"@"},{"type":"tool_result","tool_use_id":"t2","content":[{"type":"text","text":"@"}]},` +
				`{"type":"search_result","source":"s","title":"t","content":[{"type":"text","text":"@"}]},` +
				`{"type":"document","source":{"type":"text","media_type":"text/plain","data":"@"}},{"type":"document","source":{"type":"content","content":"@"}}]}]}`,
			fields: []string{
				"system", "messages[0].content", "messages[1].content[0].thinking", "messages[1].content[1].text", "messages[1].content[2].input.q",
				"messages[2].content[0].content", "messages[2].content[1].content[0].text", "messages[2].content[2].content[0].text",
				"messages[2].content[3].source.data", "messages[2].content[4].source.content",
			},
			answer: `{"id":"m1","type":"message","role":"assistant","model":"m","content":[{"type":"thinking","thinking":"@","signature":"c2ln"},` +
				`{"type":"text","text":"@"},{"type":"tool_use","id":"t1","name":"f","input":{"q":"@"}}],"stop_reason":"tool_use","usage":{"input_tokens":1,"output_tokens":2}}`,
			media: sse, stream: messagesStream, calls: true,
		},
		{
			name: "generateContent", dialect: v1alpha1.AIDialectGemini,
			ask: `{"systemInstruction":{"parts":[{"text":"@"}]},"contents":[{"role":"user","parts":[{"text":"@"}]},` +
				`{"role":"model","parts":[{"functionCall":{"name":"f","args":{"q":"@"}}}]},{"role":"user","parts":[{"functionResponse":{"name":"f","response":{"r":"@"}}}]}]}`,
			fields: []string{
				"systemInstruction.parts[0].text", "contents[0].parts[0].text", "contents[1].parts[0].functionCall.args.q",
				"contents[2].parts[0].functionResponse.response.r",
			},
			answer: `{"candidates":[{"content":{"role":"model","parts":[{"text":"@","thought":true},{"text":"@"},{"functionCall":{"name":"f","args":{"q":"@"}}}]},` +
				`"finishReason":"STOP","index":0}],"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":2},"modelVersion":"m"}`,
			media: sse, stream: generateStream,
		},
		{
			name: "generateContent, in pieces", dialect: v1alpha1.AIDialectGemini,
			ask: `{"contents":[{"role":"user","parts":[{"text":"@"}]},{"role":"model","parts":[{"functionCall":{"name":"f","partialArgs":[{"jsonPath":"$['@']","stringValue":"@"}]}}]}]}`,
			fields: []string{
				"contents[0].parts[0].text", "contents[1].parts[0].functionCall.partialArgs[0].jsonPath",
				"contents[1].parts[0].functionCall.partialArgs[0].stringValue",
			},
			answer: `{"candidates":[{"content":{"role":"model","parts":[{"text":"@"},{"functionCall":{"name":"f","partialArgs":[{"stringValue":"@","jsonPath":"$['@']"}]}}]},` +
				`"finishReason":"STOP","index":0}],"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":2},"modelVersion":"m"}`,
			media: sse, stream: piecedStream, pieced: true,
		},
		{
			name: "Converse", dialect: v1alpha1.AIDialectBedrock,
			ask: `{"system":[{"text":"@"}],"messages":[{"role":"user","content":[{"text":"@"}]},` +
				`{"role":"assistant","content":[{"reasoningContent":{"reasoningText":{"text":"@","signature":"c2ln"}}},` +
				`{"citationsContent":{"content":[{"text":"@"}],"citations":[]}},{"toolUse":{"toolUseId":"t1","name":"f","input":{"q":"@"}}}]},` +
				`{"role":"user","content":[{"toolResult":{"toolUseId":"t1","content":[{"text":"@"},{"json":{"k":"@"}}]}},` +
				`{"searchResult":{"source":"s","title":"t","content":[{"text":"@"}]}},{"guardContent":{"text":{"text":"@"}}},` +
				`{"document":{"format":"txt","name":"d","source":{"text":"@"}}},{"document":{"format":"txt","name":"e","source":{"content":[{"text":"@"}]}}}]}]}`,
			fields: []string{
				"system[0].text", "messages[0].content[0].text", "messages[1].content[0].reasoningContent.reasoningText.text",
				"messages[1].content[1].citationsContent.content[0].text", "messages[1].content[2].toolUse.input.q",
				"messages[2].content[0].toolResult.content[0].text", "messages[2].content[0].toolResult.content[1].json.k",
				"messages[2].content[1].searchResult.content[0].text", "messages[2].content[2].guardContent.text.text",
				"messages[2].content[3].document.source.text", "messages[2].content[4].document.source.content[0].text",
			},
			answer: `{"output":{"message":{"role":"assistant","content":[{"reasoningContent":{"reasoningText":{"text":"@","signature":"c2ln"}}},{"text":"@"},` +
				`{"toolUse":{"toolUseId":"t1","name":"f","input":{"q":"@"}}}]}},"stopReason":"tool_use","usage":{"inputTokens":1,"outputTokens":2,"totalTokens":3},"metrics":{"latencyMs":1}}`,
			media: events, stream: converseStream, calls: true,
		},
		{
			name: "Ollama", dialect: v1alpha1.AIDialectOllama,
			ask: `{"model":"chat","stream":false,"messages":[{"role":"user","content":"@"},{"role":"assistant","content":"","thinking":"@","tool_calls":[{"function":{"name":"f","arguments":{"q":"@"}}}]},` +
				`{"role":"tool","content":"@"}]}`,
			fields: []string{
				"messages[0].content", "messages[1].thinking", "messages[1].tool_calls[0].function.arguments.q", "messages[2].content",
			},
			answer: `{"model":"m","created_at":"2026-01-01T00:00:00Z","message":{"role":"assistant","content":"@","thinking":"@",` +
				`"tool_calls":[{"function":{"name":"f","arguments":{"q":"@"}}}]},"done":true,"done_reason":"stop","prompt_eval_count":1,"eval_count":2}`,
			media: lines, stream: ollamaStream,
		},
	}
	named := func(name string) surface {
		return out[slices.IndexFunc(out, func(s surface) bool { return s.name == name })]
	}
	return append(out, responsesAPI(named("Responses")), invoked(named("Messages")))
}
