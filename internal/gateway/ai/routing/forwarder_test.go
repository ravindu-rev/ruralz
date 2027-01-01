// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package routing

import (
	"bytes"
	"cmp"
	"fmt"
	"math/rand/v2"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall/modelcalltest"
	"github.com/ravindu-rev/ruralz/internal/ai/usage"
	"github.com/ravindu-rev/ruralz/internal/cel/celtest"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

const (
	fallback = v1alpha1.AIModelStrategyFallback
	weighted = v1alpha1.AIModelStrategyWeighted
	latency  = v1alpha1.AIModelStrategyLatency
	cost     = v1alpha1.AIModelStrategyCost

	openai    = v1alpha1.AIDialectOpenAI
	anthropic = v1alpha1.AIDialectAnthropic
	gemini    = v1alpha1.AIDialectGemini
	bedrock   = v1alpha1.AIDialectBedrock
	mistral   = v1alpha1.AIDialectMistral
	ollama    = v1alpha1.AIDialectOllama
)

// ptr returns a pointer to v.
func ptr[T any](v T) *T { return &v }

// candidate is one candidate of the AIModel of a test, and what its AIProvider
// needs. Only the name has to be there: it is that of the account too then, one of
// the dialect openai without prices that knows the model as gpt.
type candidate struct {
	name, provider, model string
	dialect               v1alpha1.AIDialect
	weight                *int32
	when                  string
	// input and output are what a million tokens cost in USD, both "" where the
	// account does not price the model.
	input, output string
}

// aimodel returns the AIModel chat with the spec and the candidates. Candidates that
// name the same provider share its account.
func aimodel(t testing.TB, spec v1alpha1.AIModelSpec, candidates ...candidate) *modelcall.Model {
	t.Helper()
	accounts := map[string]*v1alpha1.AIProviderSpec{}
	conditions := make([]expr.Program, len(candidates))
	spec.Candidates = nil
	for i, c := range candidates {
		c.provider, c.model = cmp.Or(c.provider, c.name), cmp.Or(c.model, "gpt")
		account := accounts[c.provider]
		if account == nil {
			account = &v1alpha1.AIProviderSpec{
				Dialect: cmp.Or(c.dialect, openai),
				Pricing: &v1alpha1.Pricing{Currency: "USD", Version: "2026-01-01"},
			}
			accounts[c.provider] = account
		}
		if c.input != "" {
			account.Pricing.Models = append(account.Pricing.Models, v1alpha1.ModelPrice{
				Model: c.model, InputPerMillionTokens: v1alpha1.Decimal(c.input), OutputPerMillionTokens: v1alpha1.Decimal(c.output),
			})
		}
		if c.when != "" {
			conditions[i] = celtest.Program(t, celtest.At(expr.PlaceCandidateWhen), c.when)
		}
		spec.Candidates = append(spec.Candidates, v1alpha1.AIModelCandidate{Name: c.name, Provider: c.provider, Model: c.model, Weight: c.weight, When: c.when})
	}
	providers := make([]*modelcall.Provider, 0, len(accounts))
	for name, account := range accounts {
		providers = append(providers, modelcalltest.Provider(t, name, *account))
	}
	return modelcalltest.Model(t, "chat", spec, providers, conditions...)
}

// named returns candidates of which only the names matter.
func named(names ...string) []candidate {
	out := make([]candidate, len(names))
	for i, n := range names {
		out[i].name = n
	}
	return out
}

// node is a Node as far as its routing goes: what it knows of the candidates of one
// AIModel, the Router of its current snapshot, and in the place of the Forwarder the
// loop of modelcall.Routing, whose attempts go to providers that answer from a
// script.
type node struct {
	clk    *clocktest.Fake
	state  *State
	set    *Set
	model  *modelcall.Model
	router modelcall.Router

	// openDuration, retries and buffered are circuitBreaker.openDuration,
	// retries.attempts and streaming: buffer of the ai Upstream.
	openDuration time.Duration
	retries      int
	buffered     bool
	// budgeted reports an ai.token-budget Policy on the Route, and region is that
	// of the Node.
	budgeted bool
	region   string
	// open has the candidates whose circuit breaker is open.
	open map[string]bool
	// answers has what the attempts at a candidate get, one after the other. All
	// attempts after the last one get that too, and a candidate without any answers
	// well.
	answers map[string][]answer
}

// start is when every node starts.
func start() time.Time { return time.Date(2026, time.March, 1, 12, 0, 0, 0, time.UTC) }

// newNode returns a Node that has just started with the AIModel. What it draws is the
// same in every run.
func newNode(m *modelcall.Model) *node {
	clk := clocktest.New(start())
	n := &node{
		clk: clk, state: New(Options{Clock: clk, Rand: rand.NewPCG(1, 2)}), openDuration: resilience.DefaultOpenDuration,
		open: map[string]bool{}, answers: map[string][]answer{},
	}
	n.publish(m)
	return n
}

// publish puts a snapshot with the AIModel in the place of the current one, whose Set
// it returns: requests that started before use it until they end.
func (n *node) publish(m *modelcall.Model) *Set {
	before := n.set
	n.set, n.model = n.state.NewSet(), m
	n.router = n.set.Router(m, n.openDuration)
	return before
}

// answer is what an attempt gets from its provider. The zero value is a good answer at
// once.
type answer struct {
	// after is how long the attempt waits for it, and pace how long for each event
	// of a stream behind the first one.
	after, pace time.Duration
	// lost says why there is no answer at all: a connection that fails, a credential
	// that the Node cannot obtain, or a timeout.
	lost *modelcall.Failure
	// status is 200 where it is 0, and body the one of a good answer where it is "".
	status int
	header http.Header
	body   string
	// early has the Forwarder commit a stream behind its first event, as it does with
	// one that has sent too much without any content.
	early bool
	// cut breaks the connection off behind the body, and stalls keeps it open there
	// until the deadline of the attempt ends that.
	cut, stalls bool
	// leaves is a client that goes away while it waits for this answer.
	leaves bool
	// meanwhile runs while the attempt waits.
	meanwhile func()
}

// lost is an attempt without an answer, for a failure of the class.
func lost(class dialect.FailureClass) answer { return answer{lost: &modelcall.Failure{Class: class}} }

// status is an answer with an error status.
func status(code int, body string, fields ...string) answer {
	return answer{status: code, body: body, header: header(fields...)}
}

// header returns the header with the fields, a name and a value in turn.
func header(fields ...string) http.Header {
	h := http.Header{"Content-Type": {"application/json"}}
	for i := 0; i < len(fields); i += 2 {
		h.Set(fields[i], fields[i+1])
	}
	return h
}

// events is an answer that is a stream of server-sent events with the data.
func events(data ...string) answer {
	var b strings.Builder
	for _, d := range data {
		fmt.Fprintf(&b, "data: %s\n\n", d)
	}
	return answer{body: b.String(), header: http.Header{"Content-Type": {"text/event-stream"}}}
}

// The events of a stream of Chat Completions: one without a choice, which some
// providers send first, one with content, and those at its end.
const (
	chatOpens   = `{"id":"c1","object":"chat.completion.chunk","created":1,"model":"gpt","choices":[]}`
	chatContent = `{"id":"c1","object":"chat.completion.chunk","created":1,"model":"gpt","choices":[{"index":0,"delta":{"content":"Hello."},"finish_reason":null}]}`
	chatStops   = `{"id":"c1","object":"chat.completion.chunk","created":1,"model":"gpt","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`
	chatUsage   = `{"id":"c1","object":"chat.completion.chunk","created":1,"model":"gpt","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`
	chatDone    = `[DONE]`
	// chatBreaks is an error in the place of an event.
	chatBreaks = `{"error":{"message":"The server had an error while processing your request","type":"server_error","code":"server_error"}}`
)

// good returns a good answer in the format, which has used 10 tokens of input and 5
// of output.
func good(t testing.TB, f dialect.Format) answer {
	t.Helper()
	switch {
	case f.API == dialect.APIChat && f.Stream:
		return events(chatOpens, chatContent, chatStops, chatUsage, chatDone)
	case f.API == dialect.APIChat:
		return answer{body: `{"id":"c1","object":"chat.completion","created":1,"model":"gpt","choices":[{"index":0,"message":{"role":"assistant","content":"Hello."},"finish_reason":"stop"}],` +
			`"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`}
	case (f.API == dialect.APIMessages || f.API == dialect.APIInvoke) && !f.Stream:
		return answer{body: `{"id":"m1","type":"message","role":"assistant","model":"claude","content":[{"type":"text","text":"Hello."}],"stop_reason":"end_turn","stop_sequence":null,` +
			`"usage":{"input_tokens":10,"output_tokens":5}}`}
	default:
		t.Fatalf("the test gives no answer in the format %+v", f)
		return answer{}
	}
}

// next takes the next answer of the candidate from the script.
func (n *node) next(t testing.TB, c *modelcall.Candidate, f dialect.Format) answer {
	t.Helper()
	var w answer
	if left := n.answers[c.Name]; len(left) > 0 {
		w = left[0]
		if len(left) > 1 {
			n.answers[c.Name] = left[1:]
		}
	}
	if w.lost == nil && w.status == 0 && w.body == "" {
		g := good(t, f)
		w.body, w.header = g.body, g.header
	}
	return w
}

// The requests of most tests: one to the façade for the AIModel chat, whole and
// streamed.
const (
	chat       = `{"model":"chat","messages":[{"role":"user","content":"hello"}]}`
	chatStream = `{"model":"chat","stream":true,"messages":[{"role":"user","content":"hello"}]}`
)

// outcome is what became of a request, and the Report of its call.
type outcome struct {
	call  *modelcall.Call
	calls *modelcall.Calls
	// client says what the client got: the name of the candidate whose answer it
	// is, the status and the code of an error, or gone for one that has left.
	client string
	// body is the answer.
	body string
	// back is how long the client is told to stay away, "" where nobody knows, and
	// weighed are the candidates without an attempt whose dialect decides that.
	back    string
	weighed []string
	// told is what the Report heard.
	told []string

	// kept are the answers that are refusals for a content policy.
	kept map[*modelcall.Attempt]string
}

// Skipped implements modelcall.Report.
func (o *outcome) Skipped(call *modelcall.Call, c *modelcall.Candidate, err error) {
	if call != o.call {
		o.told = append(o.told, "skipped by another call")
	}
	o.told = append(o.told, fmt.Sprintf("skipped %s: %v", c.Name, err))
}

// Unfit implements modelcall.Report.
func (o *outcome) Unfit(call *modelcall.Call, c *modelcall.Candidate, err error) {
	if call != o.call {
		o.told = append(o.told, "passed over by another call")
	}
	o.told = append(o.told, fmt.Sprintf("unfit %s: %v", c.Name, err))
}

// Failed implements modelcall.Report.
func (o *outcome) Failed(a *modelcall.Attempt) {
	o.told = append(o.told, fmt.Sprintf("failed %d at %s: %s", a.Number, a.Candidate.Name, a.Failure.Class))
}

// Fallback implements modelcall.Report.
func (o *outcome) Fallback(from, to *modelcall.Attempt) {
	o.told = append(o.told, fmt.Sprintf("fallback from %s to %s: %s", from.Candidate.Name, to.Candidate.Name, from.Failure.Class))
}

// asked returns the names of the candidates in the order of the attempts.
func (o *outcome) asked() string {
	names := make([]string, 0, len(o.call.Attempts()))
	for _, a := range o.call.Attempts() {
		names = append(names, a.Candidate.Name)
	}
	return strings.Join(names, " ")
}

// check compares the candidates that were asked and what the client got.
func (o *outcome) check(t testing.TB, asked, client string) {
	t.Helper()
	if got := o.asked(); got != asked || o.client != client {
		t.Errorf("asked %q, and the client got %q; want %q and %q", got, o.client, asked, client)
	}
}

// exhausted ends a request that got no answer.
func (o *outcome) exhausted(t testing.TB) *outcome {
	t.Helper()
	if a := o.call.PolicyRefusal(); a != nil && a.Stop == dialect.StopPolicy {
		o.client, o.body = a.Candidate.Name+" refuses", o.kept[a]
		return o
	}
	err := o.call.Exhausted()
	r, ok := o.call.Refuse(err)
	if !ok {
		t.Fatalf("no answer for %v", err)
	}
	o.client = fmt.Sprintf("%d %s", r.Status, r.Code)
	return o
}

// ask sends a request whose body is body to the façade.
func (n *node) ask(t testing.TB, body string) *outcome {
	t.Helper()
	return n.send(t, modelcalltest.Request{Body: body}, nil)
}

// send sends a request for the AIModel and returns what became of it. with changes
// what a condition reads, and may be nil.
func (n *node) send(t testing.TB, r modelcalltest.Request, with func(*expr.Vars)) *outcome {
	t.Helper()
	r.Models, r.Options.Budgeted = []*modelcall.Model{n.model}, n.budgeted
	x := modelcalltest.New(t, r)
	x.Vars().Region = n.region
	if with != nil {
		with(x.Vars())
	}
	return n.forward(t, x)
}

// forward is the loop of modelcall.Routing.
func (n *node) forward(t testing.TB, x *modelcalltest.Exchange) *outcome {
	t.Helper()
	call := x.Call
	out := &outcome{call: call, calls: x.Calls, kept: map[*modelcall.Attempt]string{}}
	request, err := call.Request(t.Context(), x)
	if err != nil {
		t.Fatalf("the request: %v", err)
	}
	var output *int64
	if c, ok := call.Output(); ok {
		output = &c
	}
	routing := n.router.Route(modelcall.Query{
		Call: call, Vars: x.Vars(), Report: out,
		Open: func(c *modelcall.Candidate) bool { return n.open[c.Name] },
	})
	write := func(c *modelcall.Candidate) (*dialect.Call, error) {
		return request.Decoded.Call(x.Hdr, dialect.Attempt{Provider: c.Provider.Spec, Model: c.Model, OutputCap: output})
	}
	exhausted := func() *outcome {
		d, known := routing.Cooldown(func(c *modelcall.Candidate) bool {
			out.weighed = append(out.weighed, c.Name)
			_, err := write(c)
			return err == nil
		})
		if known {
			out.back = d.String()
		}
		return out.exhausted(t)
	}
	for c := routing.Next(); c != nil; c = routing.Next() {
		sent, err := write(c)
		switch {
		case call.Unfit(c, err):
			continue
		case err != nil:
			t.Fatalf("the request to %s: %v", c.Name, err)
		}
		for tries := 0; ; tries++ {
			a := call.Begin(c, n.clk.Now())
			if n.attempt(t, routing, sent.Format, a, out) {
				return out
			}
			verdict := routing.Failed(a)
			if verdict == modelcall.Fail {
				return exhausted()
			}
			if verdict != modelcall.Retry || !call.Another() || tries == n.retries {
				break
			}
		}
	}
	return exhausted()
}

// attempt makes the attempt a, and reports whether that ends the request: the client
// has an answer, or has left. a has a Failure otherwise.
func (n *node) attempt(t testing.TB, routing modelcall.Routing, format dialect.Format, a *modelcall.Attempt, out *outcome) bool {
	t.Helper()
	w := n.next(t, a.Candidate, format)
	n.clk.Advance(w.after)
	if w.meanwhile != nil {
		w.meanwhile()
	}
	end := func(e modelcall.End) { a.End(n.clk.Now(), e) }
	switch {
	case w.leaves:
		out.client = "gone"
		end(modelcall.End{Settlement: usage.SettlementDisconnect})
		return true
	case w.lost != nil && w.lost.Class == dialect.FailurePreContent:
		end(modelcall.End{Settlement: usage.SettlementAbandoned, Failure: w.lost})
		return false
	case w.lost != nil:
		end(modelcall.End{Settlement: usage.SettlementFailed, Failure: w.lost})
		return false
	case w.status != 0:
		a.Status = w.status
		f := format.Classify(w.status, w.header, []byte(w.body))
		end(modelcall.End{Settlement: usage.SettlementFailed, Failure: modelcall.FailureOf(f, n.clk.Now())})
		return false
	}
	a.Status = http.StatusOK

	framing := format.Framing(w.header.Get("Content-Type"))
	reader := dialect.NewReader(format, framing, dialect.AnswerOptions{})
	commit := func() {
		if out.client == "" {
			routing.Served(a)
			out.client, out.body = a.Candidate.Name, w.body
		}
	}
	var failure *modelcall.Failure
	for i, frame := range frames(t, framing, w.body) {
		if i > 0 {
			n.clk.Advance(w.pace)
		}
		e, err := reader.Read(frame)
		if err != nil {
			t.Fatalf("read the answer of %s: %v", a.Candidate.Name, err)
		}
		if a.FirstContent.IsZero() && (e.Commits || framing == dialect.FramingNone && reader.HasContent) {
			a.FirstContent = n.clk.Now()
			switch {
			case out.client != "":
				routing.Began(a)
			case !n.buffered:
				commit()
			}
		}
		if w.early {
			commit()
		}
		if e.Failure != nil {
			failure = modelcall.FailureOf(e.Failure, n.clk.Now())
		}
	}
	if (w.cut || w.stalls) && failure == nil {
		failure = &modelcall.Failure{Class: dialect.FailurePreContent, TimedOut: w.stalls}
	}
	used, reported := reader.Usage()
	e := modelcall.End{Settlement: usage.SettlementReported, Usage: used, Stop: reader.Stop, Reason: reader.Reason}
	switch {
	case failure != nil && out.client != "":
		// The response is committed, so it ends with RZ-AI-009.
		e.Settlement = usage.SettlementInterrupted
		out.client += " RZ-AI-009"
	case failure != nil:
		e.Settlement, e.Failure = usage.SettlementAbandoned, failure
	case reported != dialect.UsageFinal:
		e.Settlement = usage.SettlementNoneReported
	}
	if reader.Refused() {
		e.Failure = &modelcall.Failure{Class: dialect.FailureContentPolicy, Status: a.Status, Code: reader.Reason}
		out.kept[a] = w.body
	}
	if e.Failure == nil {
		commit()
	}
	end(e)
	return e.Failure == nil
}

// frames splits an answer.
func frames(t testing.TB, framing dialect.Framing, body string) [][]byte {
	t.Helper()
	if framing == dialect.FramingNone {
		return [][]byte{[]byte(body)}
	}
	var out [][]byte
	framer := dialect.NewFramer(framing, 1<<20)
	for frame, err := range framer.Feed([]byte(body)) {
		if err != nil {
			t.Fatalf("split the answer: %v", err)
		}
		out = append(out, bytes.Clone(frame))
	}
	rest, err := framer.Close()
	if err != nil {
		t.Fatalf("split the answer: %v", err)
	}
	if len(rest) > 0 {
		out = append(out, rest)
	}
	return out
}
