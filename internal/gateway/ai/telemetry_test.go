// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package ai

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall/modelcalltest"
	"github.com/ravindu-rev/ruralz/internal/ai/price"
	"github.com/ravindu-rev/ruralz/internal/ai/usage"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/filtertest"
	"github.com/ravindu-rev/ruralz/internal/gateway/ai/credential"
	"github.com/ravindu-rev/ruralz/internal/gateway/handler/handlertest"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/telemetry/genai"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockai"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// measure has the Node of g tell of the calls to m.
func (g *rig) measure(m *modelcall.Model) {
	if g.metrics[m] != nil {
		return
	}
	h := handlertest.NewAIModel()
	g.metrics[m] = h
	g.env.Telemetry[m] = &Telemetry{
		Spans:   genai.NewModel(m.Spec, func(name string) *v1alpha1.AIProviderSpec { return g.providers[name].Spec }, g.node.M.AICaptures),
		Metrics: h.M,
	}
}

// tally is what the metrics of a candidate say of its attempts.
type tally struct {
	tokens    [emit.NumAITokenTypes]int64
	cost      string
	missing   [emit.NumAIUsageMissingReasons]int64
	unpriced  int64
	settled   int64
	failed    [emit.NumAIAttemptErrorClasses]int64
	abandoned int64
	durations []uint64
}

// tallied reads h.
func tallied(h *handlertest.AICallHandles) tally {
	sum := price.Cost{}
	for _, m := range h.Cost {
		sum = sum.Add(m.Value())
	}
	t := tally{
		cost: sum.String(), unpriced: h.Unpriced.Value(), settled: h.Settled.Value(),
		abandoned: h.Abandoned.Value(), durations: h.Duration.Values(),
	}
	for i := range t.tokens {
		t.tokens[i] = h.Tokens[i].Value()
	}
	for i := range t.failed {
		t.failed[i] = h.Failed[i].Value()
	}
	for i := range t.missing {
		t.missing[i] = h.UsageMissing[i].Value()
	}
	slices.Sort(t.durations)
	return t
}

// reasons are the settlements that ruralz_ai_usage_missing_total counts, by its reason.
var reasons = [emit.NumAIUsageMissingReasons]usage.Settlement{
	usage.SettlementDisconnect, usage.SettlementInterrupted, usage.SettlementNoneReported, usage.SettlementAbandoned, usage.SettlementOversized,
}

// counted checks what every test leaves: each attempt is settled, whatever has ended it,
// and the metrics of its candidate have counted it once, as its usage record has it
// (docs/architecture/10-observability.md "AI metrics").
func (g *rig) counted() {
	g.t.Helper()
	want, costs := map[*handlertest.AICallHandles]*tally{}, map[*handlertest.AICallHandles]price.Cost{}
	for _, h := range g.metrics {
		for _, c := range h.Candidates {
			want[c] = &tally{}
		}
	}
	for _, calls := range g.calls {
		for _, call := range calls.All() {
			for _, a := range call.Attempts() {
				h := g.metrics[call.Model()].Candidates[a.Candidate.Index]
				t, u := want[h], a.Usage
				for i, n := range [emit.NumAITokenTypes]int64{u.Input, u.CacheRead, u.CacheWrite + u.ExtendedCacheWrite, u.Output, u.Reasoning} {
					t.tokens[i] += n
				}
				t.durations = append(t.durations, uint64(a.Ended.Sub(a.Started))) //nolint:gosec // G115: no attempt ends before it starts.
				costs[h] = costs[h].Add(a.Cost)
				if a.Currency == "" && a.Settlement.Outcome() != ai.OutcomeUnserved {
					t.unpriced++
				}
				switch i := slices.Index(reasons[:], a.Settlement); {
				case i >= 0:
					t.missing[i]++
				case a.Settlement == usage.SettlementReported:
					t.settled++
				case a.Settlement == usage.SettlementFailed:
					class := emit.AIErrorConnect
					if a.Failure != nil {
						class = slices.Index(catalog.AIAttemptErrorClasses(), a.Failure.Class.String())
					}
					t.failed[class]++
				default:
					g.t.Errorf("the attempt %d at %s ends with the settlement %q", a.Number, a.Candidate.Name, a.Settlement)
				}
				if a.Settlement == usage.SettlementAbandoned {
					t.abandoned++
				}
			}
		}
	}
	for h, t := range want {
		t.cost = costs[h].String()
		slices.Sort(t.durations)
		if got := tallied(h); !reflect.DeepEqual(got, *t) {
			g.t.Errorf("the metrics of a candidate count\n%+v\nand its attempts are\n%+v", got, *t)
		}
	}
}

// failures returns the attempts at the candidate number i of m that the metrics count as
// failed, as "<error class> <count>".
func (g *rig) failures(m *modelcall.Model, i int) (out []string) {
	for class, name := range catalog.AIAttemptErrorClasses() {
		if n := g.metrics[m].Candidates[i].Failed[class].Value(); n != 0 {
			out = append(out, fmt.Sprintf("%s %d", name, n))
		}
	}
	return out
}

// incomplete returns how many model calls count as ones whose span lacks text, by the
// reason, and "" for none.
func (g *rig) incomplete() string {
	out := ""
	for i, reason := range catalog.AICaptureLossReasons() {
		if n := g.node.Captures[i].Value(); n != 0 {
			out += fmt.Sprintf("%s %d;", reason, n)
		}
	}
	return out
}

// told is what a request leaves behind for those who read its trace.
type told struct {
	calls *modelcall.Calls
	// path is that of the request, and got what its caller has got.
	path, got string
	// endpoint is where the answer is from, "" where nobody has given one, and generated
	// says that the Node or a Policy has answered in the place of it.
	endpoint  string
	generated bool
}

// told checks the text that each request leaves on the spans in its span server, whose
// AIModel has captureContent: that of its call, on one span alone, and nowhere else. It
// is that of the attempt whose answer the caller has got, or else of the last one. It has
// a prompt and, to the letter, what the caller has got of the answer, which these tests
// can tell of the APIs of OpenAI (docs/architecture/10-observability.md "Content capture").
func (g *rig) told(server emit.Span, s told) {
	g.t.Helper()
	var attempts []*handlertest.Span
	for _, span := range g.spans.Spans("upstream") {
		if span.Under != server {
			continue
		}
		if span.Attr(catalog.AttrAICandidate) != "" {
			attempts = append(attempts, span)
		} else if system, input, output, _ := span.Texts(); system+input+output != "" {
			g.t.Errorf("a span whose candidate nobody has asked has a text")
		}
	}
	call := s.calls.All()[0]
	if len(attempts) != len(call.Attempts()) {
		g.t.Errorf("%d spans tell of a candidate, want one for each of the %d attempts", len(attempts), len(call.Attempts()))
	}
	var shown []int
	for i, span := range attempts {
		if _, input, _, _ := span.Texts(); input != "" {
			shown = append(shown, i)
		}
	}
	if len(attempts) == 0 || g.textless || !*call.Model().Spec.CaptureContent || !slices.Contains([]string{catalog.GenAIOperationChat, catalog.GenAIOperationGenerateContent}, attempts[0].Attr(catalog.AttrGenAIOperation)) {
		if len(shown) != 0 {
			g.t.Errorf("the attempts %v have a text that nobody wants", shown)
		}
		return
	}
	want := len(attempts) - 1
	for i, span := range attempts {
		if s.endpoint == span.Upstream.Endpoint && !s.generated {
			want = i
		}
	}
	if len(shown) == 0 && len(s.got) > 1<<20 && len(data(s.got)) == 0 {
		// There is no room for a document of this size, which is read as a whole.
		return
	}
	if len(shown) != 1 || shown[0] != want && !s.generated {
		g.t.Errorf("the text is on the spans %v of %d attempts, want it on %d alone", shown, len(attempts), want)
		return
	}
	if s.path != "" && s.path != "/v1/chat/completions" && s.path != "/v1/responses" {
		return
	}
	_, _, output, _ := attempts[shown[0]].Texts()
	text := chatText(g.t, s.got)
	if s.generated {
		text = ""
	}
	if got := outputText(g.t, output); got != text && (len(text) < 16<<10 || got == "" || !strings.HasPrefix(text, got)) {
		g.t.Errorf("the span has the answer %.300q, want what the client has got: %.300q", got, text)
	}
}

// chatText returns what the model says in got, which is as much of a completion, of a
// response or of the stream of either as a client has got.
func chatText(t *testing.T, got string) string {
	t.Helper()
	documents := data(got)
	if len(documents) == 0 {
		documents = []string{got}
	}
	text := ""
	for _, d := range documents {
		type message struct{ Content, Refusal string }
		var v struct {
			Choices []struct{ Message, Delta message }
			// The events of a stream of Responses say in the end once more what the
			// deltas have said.
			Type   string
			Delta  json.RawMessage
			Output []struct {
				Content []struct{ Text, Refusal string }
			}
		}
		// A client makes nothing of a part of a document.
		if json.Unmarshal([]byte(d), &v) != nil {
			continue
		}
		for _, c := range v.Choices {
			text += c.Message.Content + c.Message.Refusal + c.Delta.Content + c.Delta.Refusal
		}
		for _, item := range v.Output {
			for _, part := range item.Content {
				text += part.Text + part.Refusal
			}
		}
		if v.Type == "response.output_text.delta" || v.Type == "response.refusal.delta" {
			var delta string
			if err := json.Unmarshal(v.Delta, &delta); err != nil {
				t.Errorf("%v in %s", err, d)
			}
			text += delta
		}
	}
	return text
}

// outputText returns the text in messages, a gen_ai.output.messages.
func outputText(t *testing.T, messages string) string {
	t.Helper()
	if messages == "" {
		return ""
	}
	var all []struct {
		Parts []struct {
			Type    string
			Content json.RawMessage
		}
	}
	if err := json.Unmarshal([]byte(messages), &all); err != nil {
		t.Errorf("%v in the answer of a span: %s", err, messages)
	}
	text := ""
	for _, m := range all {
		for _, p := range m.Parts {
			var s string
			if p.Type == "text" && json.Unmarshal(p.Content, &s) == nil {
				text += s
			}
		}
	}
	return text
}

// texts returns the texts of the spans of the attempts, in the order in which they
// began, as "<system> | <prompt> | <answer>" and "" for a span without any.
func (g *rig) texts() []string {
	g.t.Helper()
	var out []string
	for _, s := range g.spans.Spans("upstream") {
		system, input, output, awaits := s.Texts()
		if awaits {
			g.t.Errorf("the span of the attempt %d waits for its text", s.Upstream.Attempt)
		}
		text := ""
		if system+input+output != "" {
			text = system + " | " + input + " | " + output
		}
		out = append(out, text)
	}
	return out
}

// TestSpansOfAttempts: the span of an attempt says of whom it asks what, by the names of
// the Bundle and in the words of the gen_ai conventions, and in the end what the usage
// record of the attempt has and how the answer stopped. It leaves out what nobody knows,
// and one whose request never went out says nothing of a call
// (docs/architecture/10-observability.md "`gen_ai` attributes and stability").
func TestSpansOfAttempts(t *testing.T) {
	const openai, anthropic, gemini = v1alpha1.AIDialectOpenAI, v1alpha1.AIDialectAnthropic, v1alpha1.AIDialectGemini
	const bedrock = v1alpha1.AIDialectBedrock
	// asks are the attributes of an attempt at the candidate name, and more those that
	// only some have.
	asks := func(name, provider, operation string, more ...string) map[string]string {
		out := map[string]string{
			catalog.AttrAICandidate: name, catalog.AttrAIProvider: name,
			catalog.AttrGenAIRequestModel: name + "-model", catalog.AttrGenAIProvider: provider, catalog.AttrGenAIOperation: operation,
		}
		for i := 0; i+1 < len(more); i += 2 {
			out[more[i]] = more[i+1]
		}
		return out
	}
	const (
		streamed, finish = catalog.AttrGenAIRequestStream, catalog.AttrGenAIFinishReasons
		input, output    = catalog.AttrGenAIUsageInput, catalog.AttrGenAIUsageOutput
		model            = catalog.AttrGenAIRequestModel
	)
	broken := mockai.Answer{Text: []string{"one ", "two"}, Fault: &mockai.Fault{At: mockai.AfterPiece(1), Kind: mockai.Cut}}
	stream := request{body: chat(`"stream":true`)}
	for _, tt := range []struct {
		name string
		// native is the dialect of the surface, "" for the façade.
		native       v1alpha1.AIDialect
		acme, second v1alpha1.AIDialect
		// answers are those of acme, and retryOn is that of the Upstream.
		answers []mockai.Answer
		retryOn string
		change  func(*rig, *Route)
		q       request
		want    []map[string]string
	}{
		{name: "a document", acme: openai, want: []map[string]string{asks("acme", "openai", "chat", finish, "[stop]", input, "2", output, "4")}},
		{name: "a translated stream", acme: anthropic, q: stream, want: []map[string]string{
			asks("acme", "anthropic", "chat", streamed, "true", finish, "[stop]", input, "2", output, "4"),
		}},
		{name: "Responses", acme: openai, q: respond(""), want: []map[string]string{asks("acme", "openai", "chat", finish, "[stop]", input, "2", output, "4")}},
		{
			name: "a translated stream of Responses that reached its cap", acme: anthropic, q: respond(`"stream":true`),
			answers: []mockai.Answer{{Text: []string{hello}, Stop: mockai.StopLength, Usage: &ai.Usage{Input: 7, CacheRead: 3, Output: 30}}},
			want:    []map[string]string{asks("acme", "anthropic", "chat", streamed, "true", finish, "[length]", input, "10", output, "30", catalog.AttrGenAIUsageCacheRead, "3")},
		},
		{
			name: "the native API of another operation", native: gemini, acme: gemini,
			q:    request{path: "/v1beta/models/chat:generateContent", body: `{"contents":[{"parts":[{"text":"Say hello."}]}]}`},
			want: []map[string]string{asks("acme", "gcp.gen_ai", "generate_content", finish, "[stop]", input, "2", output, "4")},
		},
		{
			name: "a stream of InvokeModel", native: bedrock, acme: bedrock, q: invocation(true).q,
			want: []map[string]string{asks("acme", "aws.bedrock", "chat", model, "anthropic.claude-acme", streamed, "true", finish, "[stop]", input, "2", output, "4")},
		},
		{
			name: "an answer of InvokeModel that a guardrail has ended", native: bedrock, acme: bedrock, q: invocation(false).q,
			answers: []mockai.Answer{{Text: []string{hello}, Stop: mockai.StopGuardrail, Usage: &ai.Usage{Input: 7, Output: 30}}},
			want:    []map[string]string{asks("acme", "aws.bedrock", "chat", model, "anthropic.claude-acme", finish, "[content_filter]", input, "7", output, "30")},
		},
		{
			name: "InvokeModel and a first candidate that is no Claude model", native: bedrock, acme: bedrock, second: bedrock, q: invocation(false).q,
			change: func(_ *rig, r *Route) { r.up.Models[0].Candidates[0].Model = "amazon.nova-pro-v1:0" },
			want:   []map[string]string{{}, asks("second", "aws.bedrock", "chat", model, "anthropic.claude-second", finish, "[stop]", input, "2", output, "4")},
		},
		{
			name: "every count", acme: anthropic,
			answers: []mockai.Answer{{Text: []string{hello}, Usage: &ai.Usage{Input: 70, CacheRead: 10, CacheWrite: 20, ExtendedCacheWrite: 5, Output: 30}}},
			want: []map[string]string{asks("acme", "anthropic", "chat", finish, "[stop]", input, "105", output, "30",
				catalog.AttrGenAIUsageCacheRead, "10", catalog.AttrGenAIUsageCacheWrite, "25")},
		},
		{
			name: "reasoning", acme: openai, answers: []mockai.Answer{{Text: []string{hello}, Usage: &ai.Usage{Input: 7, Output: 30, Reasoning: 12}}},
			want: []map[string]string{asks("acme", "openai", "chat", finish, "[stop]", input, "7", output, "30", catalog.AttrGenAIUsageReasoning, "12")},
		},
		{
			name: "an answer that reached its cap", acme: openai, answers: []mockai.Answer{{Text: []string{hello}, Stop: mockai.StopLength, Usage: &ai.Usage{Input: 7, Output: 30}}},
			want: []map[string]string{asks("acme", "openai", "chat", finish, "[length]", input, "7", output, "30")},
		},
		{
			name: "a stream without usage", acme: openai, q: stream, answers: []mockai.Answer{{Text: []string{hello}, UsageAt: mockai.UsageNever}},
			want: []map[string]string{asks("acme", "openai", "chat", streamed, "true", finish, "[stop]")},
		},
		{
			name: "another try and a fallback", acme: anthropic, second: openai, answers: []mockai.Answer{{Failure: mockai.Overloaded}, {Failure: mockai.Overloaded}}, retryOn: anyFailure,
			want: []map[string]string{
				asks("acme", "anthropic", "chat"), asks("acme", "anthropic", "chat"),
				asks("second", "openai", "chat", finish, "[stop]", input, "2", output, "4"),
			},
		},
		{
			name: "a stream that breaks off", acme: openai, q: stream, answers: []mockai.Answer{broken},
			want: []map[string]string{asks("acme", "openai", "chat", streamed, "true", finish, "[error]")},
		},
		{
			name: "a stream that breaks off behind some usage", acme: anthropic, q: stream, answers: []mockai.Answer{{
				Text: broken.Text, Usage: &ai.Usage{Input: 7, CacheRead: 3, Output: 30}, Fault: broken.Fault,
			}},
			want: []map[string]string{asks("acme", "anthropic", "chat", streamed, "true", finish, "[error]", input, "10", output, "1", catalog.AttrGenAIUsageCacheRead, "3")},
		},
		{
			name: "a document that nobody can read", acme: openai, second: openai, answers: []mockai.Answer{raw("no JSON", "Content-Type", "application/json")},
			want: []map[string]string{
				asks("acme", "openai", "chat", finish, "[error]"), asks("second", "openai", "chat", finish, "[stop]", input, "2", output, "4"),
			},
		},
		{
			name: "a provider that nobody can reach", acme: openai, change: func(g *rig, _ *Route) { _ = g.mocks["acme"].Close() },
			want: []map[string]string{asks("acme", "openai", "chat"), asks("acme", "openai", "chat")},
		},
		{
			name: "no credential for the provider", acme: openai, second: openai,
			change: func(_ *rig, r *Route) {
				r.up.Targets[r.up.Models[0].Candidates[0]].Credential = failing{credential.ErrOrigin}
			},
			want: []map[string]string{asks("acme", "openai", "chat"), asks("second", "openai", "chat", finish, "[stop]", input, "2", output, "4")},
		},
		{
			name: "a request that the first cannot express", acme: anthropic, second: v1alpha1.AIDialectMistral, q: request{body: chat(`"seed":7`)},
			want: []map[string]string{{}, asks("second", "mistral", "chat", finish, "[stop]", input, "2", output, "4")},
		},
		{
			name: "the answer of a Policy of the Upstream", acme: openai,
			q:    request{body: chat(""), hooks: &hooks{request: func(*filter.Leg) *filter.Response { return refusing() }}},
			want: []map[string]string{{}},
		},
		{
			name: "embeddings", acme: openai, q: request{path: "/v1/embeddings", body: `{"model":"chat","input":["one two","three"]}`},
			want: []map[string]string{asks("acme", "openai", "embeddings", input, "3")},
		},
		{
			name: "the list of models", native: openai, acme: openai, q: request{method: http.MethodGet, path: "/v1/models"},
			want: []map[string]string{{catalog.AttrAICandidate: "acme", catalog.AttrAIProvider: "acme"}},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := newRig(t)
			names := []string{"acme"}
			g.provider("acme", tt.acme)
			if tt.second != "" {
				g.provider("second", tt.second)
				names = append(names, "second")
			}
			g.enqueue("acme", tt.answers...)
			r := g.route(setup{native: tt.native, retryOn: tt.retryOn, models: []*modelcall.Model{g.model("chat", capped(), names...)}})
			if tt.change != nil {
				tt.change(g, r)
			}
			if tt.q.body == "" && tt.q.method == "" {
				tt.q.body = chat("")
			}
			g.send(r, tt.q)
			var got []map[string]string
			for _, s := range g.spans.Spans("upstream") {
				got = append(got, s.Attributes())
			}
			if !slices.EqualFunc(got, tt.want, maps.Equal) {
				t.Errorf("the spans have\n%v, want\n%v", got, tt.want)
			}
		})
	}
}

// TestTimesOfAttempts: an attempt takes from when its request was sent until its answer
// was there or it ended otherwise. Of a stream the time to its first content event counts
// too, and that from each event with content to the next one, as the provider sends them:
// once for each, however many events the client gets for it, and however long the Node
// holds them. A sampled request leaves its trace with each
// (docs/architecture/10-observability.md "AI metrics").
func TestTimesOfAttempts(t *testing.T) {
	const (
		anthropic, gemini = v1alpha1.AIDialectAnthropic, v1alpha1.AIDialectGemini
		start             = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"m\",\"content\":[],\"usage\":{\"input_tokens\":2,\"output_tokens\":1}}}\n\n"
		block             = "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n"
		ping              = "event: ping\ndata: {\"type\":\"ping\"}\n\n"
		delta             = "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"one \"}}\n\n"
		end               = "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\nevent: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":3}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
		overloaded        = "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"Overloaded\"}}\n\n"
		parts             = "data: {\"candidates\":[{\"index\":0,\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"one \"},{\"functionCall\":{\"name\":\"f\",\"args\":{}}},{\"text\":\"two\"}]}}]}\n\n"
		stop              = "data: {\"candidates\":[{\"index\":0,\"content\":{\"role\":\"model\",\"parts\":[]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":2,\"candidatesTokenCount\":3,\"totalTokenCount\":5}}\n\n"
		document          = `{"id":"m1","type":"message","role":"assistant","model":"m","content":[{"type":"text","text":"one"}],"stop_reason":"end_turn","usage":{"input_tokens":2,"output_tokens":3}}`
	)
	// times are what the metrics of a candidate have, in seconds.
	type times struct{ duration, first, chunks []uint64 }
	seconds := func(h *handlertest.Histogram) (out []uint64) {
		for _, n := range h.Values() {
			out = append(out, n/uint64(time.Second))
		}
		return out
	}
	stream := []string{start, ping, delta, delta, ping, delta, end}
	for _, tt := range []struct {
		name    string
		options Options
		hooks   *hooks
		stream  bool
		// acme and second are the pieces in which the answers of the two come, each a
		// second after the one before.
		dialect      v1alpha1.AIDialect
		acme, second []string
		want         [2]times
	}{
		{name: "a stream", stream: true, dialect: anthropic, acme: stream, want: [2]times{{[]uint64{7}, []uint64{3}, []uint64{1, 2}}}},
		{name: "a stream that the Node holds", options: Options{HoldStreams: true}, stream: true, dialect: anthropic, acme: stream, want: [2]times{{[]uint64{7}, []uint64{3}, []uint64{1, 2}}}},
		{name: "a stream whose events a Policy of the Upstream reads", hooks: &hooks{chunk: func(filter.Chunk) {}}, stream: true, dialect: anthropic, acme: stream, want: [2]times{{[]uint64{7}, []uint64{3}, []uint64{1, 2}}}},
		{name: "several texts in one event", stream: true, dialect: gemini, acme: []string{parts, parts, stop}, want: [2]times{{[]uint64{3}, []uint64{1}, []uint64{1}}}},
		{name: "a document", dialect: anthropic, acme: []string{document[:40], document[40:]}, want: [2]times{{duration: []uint64{2}}}},
		{
			name: "a stream that fails before any content, and the next one", stream: true, dialect: anthropic,
			acme: []string{start, ping, overloaded}, second: []string{start, delta, end},
			want: [2]times{{duration: []uint64{3}}, {[]uint64{3}, []uint64{2}, nil}},
		},
		{
			name: "a stream that breaks off", stream: true, dialect: anthropic, acme: []string{start, delta, delta},
			want: [2]times{{[]uint64{3}, []uint64{2}, []uint64{1}}},
		},
	} {
		for _, sampled := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, sampled %v", tt.name, sampled), func(t *testing.T) {
				g := newRig(t)
				g.provider("acme", tt.dialect)
				g.provider("second", tt.dialect)
				m := g.model("chat", capped(), "acme", "second")
				r := g.route(setup{options: tt.options, models: []*modelcall.Model{m}, spec: noRetry()})
				for i, pieces := range [][]string{tt.acme, tt.second} {
					to := r.up.Targets[m.Candidates[i]]
					to.Runtime = tapped{to.Runtime, func(resp *http.Response) {
						_ = resp.Body.Close()
						resp.Body, resp.ContentLength = &late{g.clk, slices.Clone(pieces)}, -1
					}, func() {}}
				}
				q := request{body: chat(fmt.Sprintf(`"stream":%v`, tt.stream)), hooks: tt.hooks, timeout: time.Hour}
				trace := &emit.Decision{TraceID: [16]byte{1, 2}, ServerSpanID: [8]byte{3, 4}, Sampled: sampled}
				q.trace = trace
				if s := g.send(r, q); s.status() != http.StatusOK {
					t.Fatalf("answered %d %s: %s", s.status(), s.code(), s.got.String())
				}
				for i, want := range tt.want {
					h := g.metrics[m].Candidates[i]
					if got := (times{seconds(h.Duration), seconds(h.FirstToken), seconds(h.PerOutputChunk)}); !reflect.DeepEqual(got, want) {
						t.Errorf("the candidate %d takes %+v seconds, want %+v", i+1, got, want)
					}
					for name, h := range map[string]*handlertest.Histogram{"duration": h.Duration, "time to the first token": h.FirstToken, "time per chunk": h.PerOutputChunk} {
						exemplars, values := h.Exemplars(), h.Values()
						if !sampled {
							values = nil
						}
						if len(exemplars) != len(values) {
							t.Errorf("the candidate %d has %d exemplars for %d values of its %s", i+1, len(exemplars), len(values), name)
						}
						for _, e := range exemplars {
							if e.TraceID != trace.TraceID || e.SpanID != trace.ServerSpanID || e.Time.Before(epoch().Add(time.Second)) || e.Time.After(g.clk.Now()) {
								t.Errorf("the candidate %d has the exemplar %+v for its %s, want the server span of the request and when it was measured", i+1, e, name)
							}
						}
					}
				}
			})
		}
	}
}

// TestCountedBeforeTheLogPolicies: whatever ends a request, its attempts are counted by
// the time that the onLog Policies run, which charge what they have used.
func TestCountedBeforeTheLogPolicies(t *testing.T) {
	long := mockai.Answer{Text: words(2 << 10)}
	for _, tt := range []struct {
		name string
		acme mockai.Answer
		// headers is what a Policy does with the head of an answer.
		headers func(*filter.Leg) (bool, *filter.Response)
		// do is what the client does with the answer, nil when it reads that.
		do   func(*session)
		want string
	}{
		{name: "an answer", acme: long, want: "acme reported"},
		{name: "an answer that the client does not read", acme: long, do: (*session).close, want: "acme interrupted"},
		{name: "a client that leaves", acme: long, do: func(s *session) { s.leave(); s.close() }, want: "acme disconnect"},
		{name: "no answer", acme: mockai.Answer{Failure: mockai.Overloaded}, want: "acme failed"},
		{
			name: "a Policy answers", acme: long, headers: func(*filter.Leg) (bool, *filter.Response) { return false, refusing() },
			want: "acme interrupted",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := newRig(t)
			g.provider("acme", v1alpha1.AIDialectOpenAI)
			g.enqueue("acme", tt.acme)
			h := &hooks{headers: tt.headers, log: g.counted}
			r := g.route(setup{models: []*modelcall.Model{g.model("chat", v1alpha1.AIModelSpec{}, "acme")}, spec: noRetry()})
			s := g.open(r, request{body: chat(`"stream":true`), hooks: h})
			if tt.do != nil {
				tt.do(s)
			} else {
				s.rest()
			}
			if !slices.Equal(s.attempts(), []string{tt.want}) || h.ended != 1 {
				t.Errorf("the attempts are %v in a leg that has ended %d times, want %s", s.attempts(), h.ended, tt.want)
			}
		})
	}
}

// TestCostByTier: the cost of a request counts by the Tier of its Consumer, and by no
// Tier where it has none (docs/architecture/10-observability.md "AI metrics").
func TestCostByTier(t *testing.T) {
	for _, api := range facades() {
		for _, d := range dialects()[:2] {
			for _, stream := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s, %s, streamed %v", api.name, d, stream), func(t *testing.T) {
					g := newRig(t)
					g.provider("acme", d, func(s *v1alpha1.AIProviderSpec) {
						s.Pricing = modelcalltest.Priced(s.Dialect, "acme-model", "USD", "3", "15").Pricing
					})
					m := g.model("chat", limits(v1alpha1.AIModelLimits{MaxOutputTokens: ptr(int64(1000))}), "acme")
					r := g.route(setup{models: []*modelcall.Model{m}})
					for _, who := range []*filter.Identity{nil, {Principal: "jwt:someone"}, {Consumer: &expr.Consumer{Name: "acme", Tier: "gold", TierIndex: 2}}} {
						g.enqueue("acme", mockai.Answer{Text: []string{hello}, Usage: &ai.Usage{Input: 1000, Output: 100}})
						q := api.ask(stream, "")
						q.forward = func(x *filtertest.Exchange) { x.Ident = who }
						g.send(r, q)
					}
					h := g.metrics[m].Candidates[0]
					for tier, want := range []string{"0.009", "0", "0.0045", "0"} {
						if got := h.Cost[tier].Value().String(); got != want {
							t.Errorf("the Tier %d costs %s, want %s", tier, got, want)
						}
					}
				})
			}
		}
	}
}

// TestEstimateErrors: where something on the Route asks for an estimate of the input, an
// attempt whose provider has reported its final usage says how much of its input tokens,
// those of the Prompt Cache included, that was, and no other one does
// (docs/architecture/10-observability.md "AI metrics").
func TestEstimateErrors(t *testing.T) {
	reported := mockai.Answer{Text: []string{hello}, Usage: &ai.Usage{Input: 10, CacheRead: 30, Output: 3}}
	for _, tt := range []struct {
		name      string
		estimated bool
		acme      mockai.Answer
		// want says which of the two candidates says so.
		want [2]bool
	}{
		{"an answer", true, reported, [2]bool{true, false}},
		{"a fallback", true, mockai.Answer{Failure: mockai.Overloaded}, [2]bool{false, true}},
		{"an answer without usage", true, mockai.Answer{Text: []string{hello}, UsageAt: mockai.UsageNever}, [2]bool{}},
		{"nobody asks for an estimate", false, reported, [2]bool{}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := newRig(t)
			g.provider("acme", v1alpha1.AIDialectOpenAI)
			g.provider("second", v1alpha1.AIDialectOpenAI)
			g.enqueue("acme", tt.acme)
			g.enqueue("second", reported)
			m := g.model("chat", capped(), "acme", "second")
			s := g.send(g.route(setup{options: Options{Estimated: tt.estimated}, models: []*modelcall.Model{m}, spec: noRetry()}), request{body: chat("")})
			tokens, estimated := s.calls.One().Input()
			if estimated != tt.estimated || estimated != (tokens > 0) {
				t.Fatalf("the input has %d tokens, estimated: %v", tokens, estimated)
			}
			for i, want := range tt.want {
				var ratios []uint64
				if want {
					// In millionths, rounded up.
					ratios = []uint64{(uint64(tokens)*1_000_000 + 39) / 40} //nolint:gosec // G115: not negative
				}
				if got := g.metrics[m].Candidates[i].EstimateError.Values(); !slices.Equal(got, ratios) {
					t.Errorf("the candidate %d says that the estimate was %v millionths, want %v", i+1, got, ratios)
				}
			}
		})
	}
}

// TestDroppedMarkers: each attempt counts the Prompt Cache markers that its provider has
// no place for, but not those that cache.prompt.mode: disabled takes out
// (docs/architecture/06-ai-llm-gateway.md "Prompt Cache").
func TestDroppedMarkers(t *testing.T) {
	const marker = `"cache_control":{"type":"ephemeral"}`
	marked := map[string]string{
		"/v1/chat/completions": `{"model":"chat",` + marker + `,"messages":[{"role":"user","content":[{"type":"text","text":"Say hello.",` + marker + `}]}]}`,
		"/v1/responses":        `{"model":"chat",` + marker + `,"input":[{"role":"user","content":[{"type":"input_text","text":"Say hello.",` + marker + `}]}]}`,
	}
	for name, tt := range map[string]struct {
		mode v1alpha1.PromptCacheMode
		want [2]int64
	}{
		"passed on": {v1alpha1.PromptCacheModePassthrough, [2]int64{2, 0}},
		"disabled":  {v1alpha1.PromptCacheModeDisabled, [2]int64{0, 0}},
	} {
		for path, body := range marked {
			t.Run(name+" "+path, func(t *testing.T) {
				g := newRig(t)
				g.provider("acme", v1alpha1.AIDialectOpenAI)
				g.provider("second", v1alpha1.AIDialectAnthropic)
				g.enqueue("acme", mockai.Answer{Failure: mockai.Overloaded})
				spec := capped()
				spec.Cache = &v1alpha1.AIModelCache{Prompt: &v1alpha1.PromptCache{Mode: &tt.mode}}
				m := g.model("chat", spec, "acme", "second")
				s := g.send(g.route(setup{models: []*modelcall.Model{m}, spec: noRetry()}), request{path: path, body: body})
				if got := s.attempts(); !slices.Equal(got, []string{"acme failed", "second reported"}) {
					t.Fatalf("answered %d %s after %v", s.status(), s.code(), got)
				}
				for i, want := range tt.want {
					if got := g.metrics[m].Candidates[i].MarkersDropped.Value(); got != want {
						t.Errorf("the candidate %d has lost %d markers, want %d", i+1, got, want)
					}
				}
				for name, want := range map[string]int{"acme": 0, "second": map[v1alpha1.PromptCacheMode]int{v1alpha1.PromptCacheModePassthrough: 2}[tt.mode]} {
					if got := strings.Count(string(g.call(name, 0).Body), marker); got != want {
						t.Errorf("the provider %s reads %d markers, want %d", name, got, want)
					}
				}
			})
		}
	}
}

// TestTextOfACall: with captureContent the prompt and what the client has got of the
// answer, both in the API that the client speaks, are on the span of the attempt that has
// answered or, where none has, of the last one. A Policy of the Upstream that words the
// request or the answer anew has its words there
// (docs/architecture/10-observability.md "Content capture").
func TestTextOfACall(t *testing.T) {
	const openai, anthropic = v1alpha1.AIDialectOpenAI, v1alpha1.AIDialectAnthropic
	texts := func(prompt, answer string) string {
		out := fmt.Sprintf(` | [{"role":"user","parts":[{"type":"text","content":%q}]}] | `, prompt)
		if answer != "" {
			out += fmt.Sprintf(`[{"role":"assistant","parts":[{"type":"text","content":%q}]}]`, answer)
		}
		return out
	}
	words := func(what string) *hooks {
		n := 0
		return &hooks{request: func(leg *filter.Leg) *filter.Response {
			n++
			swap(leg.Request, strings.Replace(chat(""), "Say hello.", fmt.Sprintf("%s %d", what, n), 1))
			return nil
		}}
	}
	overloaded := mockai.Answer{Failure: mockai.Overloaded}
	for _, tt := range []struct {
		name         string
		acme, second v1alpha1.AIDialect
		answers      []mockai.Answer
		// other are the answers of second.
		other []mockai.Answer
		q     request
		want  []string
	}{
		{name: "an answer", acme: anthropic, want: []string{texts("Say hello.", hello)}},
		{name: "a stream", acme: anthropic, q: request{body: chat(`"stream":true`)}, want: []string{texts("Say hello.", hello)}},
		{name: "Responses", acme: anthropic, q: respond(""), want: []string{texts("Say hello.", hello)}},
		{name: "a stream of Responses", acme: anthropic, q: respond(`"stream":true`), want: []string{texts("Say hello.", hello)}},
		{name: "a fallback of Responses", acme: anthropic, second: openai, answers: []mockai.Answer{overloaded}, q: respond(`"stream":true`), want: []string{"", texts("Say hello.", hello)}},
		{
			name: "Responses whose provider refuses", acme: openai, q: respond(`"stream":true`), answers: []mockai.Answer{{Refusal: []string{"I will", " not."}}},
			want: []string{texts("Say hello.", "I will not.")},
		},
		{name: "a refusal of the model", acme: openai, answers: []mockai.Answer{{Refusal: []string{"I will not."}}}, want: []string{texts("Say hello.", "I will not.")}},
		{name: "a fallback", acme: anthropic, second: openai, answers: []mockai.Answer{overloaded}, want: []string{"", texts("Say hello.", hello)}},
		{
			name: "no answer", acme: anthropic, second: openai, answers: []mockai.Answer{overloaded}, other: []mockai.Answer{overloaded},
			want: []string{"", texts("Say hello.", "")},
		},
		{
			name: "a refusal of the provider and nobody else who answers", acme: openai, second: anthropic, answers: []mockai.Answer{declined()}, other: []mockai.Answer{overloaded},
			want: []string{texts("Say hello.", ""), ""},
		},
		{
			name: "a refusal of the provider and an answer", acme: openai, second: anthropic, answers: []mockai.Answer{declined()},
			want: []string{"", texts("Say hello.", hello)},
		},
		{
			name: "a request that a Policy words for each attempt", acme: openai, second: openai, answers: []mockai.Answer{overloaded}, q: request{body: chat(""), hooks: words("Attempt")},
			want: []string{"", texts("Attempt 2", hello)},
		},
		{
			name: "an answer that a Policy words", acme: anthropic, q: request{body: chat(""), hooks: &hooks{body: func(leg *filter.Leg) *filter.Response {
				rewrite(t, leg.Response, func(b []byte) []byte { return bytes.ReplaceAll(b, []byte(hello), []byte("Goodbye")) })
				return nil
			}}},
			want: []string{texts("Say hello.", "Goodbye")},
		},
		{
			name: "a Policy that answers in the place of the model", acme: anthropic,
			q:    request{body: chat(""), hooks: &hooks{body: func(*filter.Leg) *filter.Response { return refusing() }}},
			want: []string{texts("Say hello.", "")},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := newRig(t)
			names := []string{"acme"}
			g.provider("acme", tt.acme)
			if tt.second != "" {
				g.provider("second", tt.second)
				g.enqueue("second", tt.other...)
				names = append(names, "second")
			}
			g.enqueue("acme", tt.answers...)
			if tt.q.body == "" {
				tt.q.body = chat("")
			}
			spec := capped()
			spec.ContentPolicyFallback = ptr(true)
			g.send(g.route(setup{models: []*modelcall.Model{g.model("chat", spec, names...)}, spec: noRetry()}), tt.q)
			if got := g.texts(); !slices.Equal(got, tt.want) {
				t.Errorf("the spans have\n%q, want\n%q", got, tt.want)
			}
		})
	}
}

// TestTextOfAStep: the span of a step has the whole answer that the composition gets, as
// the Policies of the Upstream have left it, whatever the composition reads of that
// (docs/architecture/10-observability.md "Content capture").
func TestTextOfAStep(t *testing.T) {
	for _, tt := range []struct {
		name string
		read func(io.Reader) ([]byte, error)
	}{
		{"all of it", io.ReadAll},
		{"a part of it", func(r io.Reader) ([]byte, error) {
			b := make([]byte, 40)
			_, err := io.ReadFull(r, b)
			return b, err
		}},
		{"nothing of it", func(io.Reader) ([]byte, error) { return nil, nil }},
	} {
		for i, worded := range []bool{false, true, false, true} {
			api := facades()[i/2]
			t.Run(fmt.Sprintf("%s, %s, worded by a Policy %v", tt.name, api.name, worded), func(t *testing.T) {
				g := newRig(t)
				g.provider("acme", v1alpha1.AIDialectAnthropic)
				q, want := api.ask(false, ""), hello
				if q.read = tt.read; worded {
					want = "Goodbye"
					q.hooks = &hooks{body: func(leg *filter.Leg) *filter.Response {
						rewrite(t, leg.Response, func(b []byte) []byte { return bytes.ReplaceAll(b, []byte(hello), []byte(want)) })
						return nil
					}}
				}
				s, _ := g.step(g.route(setup{models: []*modelcall.Model{g.model("chat", capped(), "acme")}, spec: noRetry()}), 1<<20, q)
				if s.status != http.StatusOK {
					t.Fatalf("answered %d %s (%v)", s.status, s.problem, s.err)
				}
				_, input, output, awaits := g.spans.Spans("upstream")[0].Texts()
				if got, asked := outputText(t, output), outputText(t, input); got != want || asked != "Say hello." || awaits {
					t.Errorf("the span has the prompt %q and the answer %q, want %q; it waits: %v", input, output, want, awaits)
				}
			})
		}
	}
}

// TestTextOfNativeAPIs: the text of a call is read in the API of its surface, streamed
// and not, however that frames it.
func TestTextOfNativeAPIs(t *testing.T) {
	for _, o := range operations() {
		t.Run(o.name, func(t *testing.T) {
			g := newRig(t)
			if s := g.send(g.native(o, Options{}), o.q); s.status() != http.StatusOK || s.code() != "" {
				t.Fatalf("answered %d %s: %s", s.status(), s.code(), s.got.String())
			}
			_, input, output, _ := g.spans.Spans("upstream")[0].Texts()
			if got, asked := outputText(t, output), outputText(t, input); got != hello || asked != "Say hello." {
				t.Errorf("the span has the prompt %q and the answer %q", input, output)
			}
		})
	}
}

// TestNoRoomForTheText: an answer whose text the budget has no room for goes to the client
// all the same, and the span has no text, not even that of the prompt, which counts
// (docs/architecture/10-observability.md "Content capture").
func TestNoRoomForTheText(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("streamed %v", stream), func(t *testing.T) {
			g := newRig(t)
			g.limit(192 << 10)
			g.provider("acme", v1alpha1.AIDialectAnthropic)
			g.textless = true
			s := g.send(g.route(setup{models: []*modelcall.Model{g.model("chat", capped(), "acme")}}), request{body: chat(fmt.Sprintf(`"stream":%v`, stream))})
			if got := chatText(t, s.got.String()); s.status() != http.StatusOK || s.code() != "" || got != hello {
				t.Errorf("answered %d %s with %q, want the answer", s.status(), s.code(), got)
			}
			if got := g.incomplete(); got != "buffer_budget 1;" {
				t.Errorf("the calls whose span lacks text are %q", got)
			}
		})
	}
}

// TestIncompleteText: a model call whose span lacks text counts once and at its end,
// however many attempts it takes, for a text over the limit of an attribute or for a
// budget that had no room. Each attempt asks for that memory anew
// (docs/architecture/10-observability.md "Content capture").
func TestIncompleteText(t *testing.T) {
	const (
		openai = v1alpha1.AIDialectOpenAI
		// share is what captured text may take of the budget of a rig.
		share = 4 << 20
	)
	long := strings.Repeat("All of it. ", 4<<10)
	overloaded := mockai.Answer{Failure: mockai.Overloaded}
	for _, tt := range []struct {
		name string
		// prompt is "Say hello." unless it says otherwise.
		prompt string
		stream bool
		// answers are those of the first candidate and other those of the second one.
		answers, other []mockai.Answer
		// full are the attempts at whose begin the budget has no more room.
		full []int
		want string
	}{
		{name: "texts that fit"},
		{name: "a long prompt", prompt: long, want: "size_limit 1;"},
		{name: "a long answer", answers: []mockai.Answer{{Text: []string{long}}}, want: "size_limit 1;"},
		{name: "a long stream", stream: true, answers: []mockai.Answer{{Text: []string{long[:len(long)/2], long[len(long)/2:]}}}, want: "size_limit 1;"},
		{name: "a long prompt and a long answer", prompt: long, answers: []mockai.Answer{{Text: []string{long}}}, want: "size_limit 1;"},
		{name: "a long prompt and a fallback", prompt: long, answers: []mockai.Answer{overloaded}, want: "size_limit 1;"},
		{name: "a long prompt and no answer", prompt: long, answers: []mockai.Answer{overloaded}, other: []mockai.Answer{overloaded}, want: "size_limit 1;"},
		{name: "a long prompt and a refusal that nobody makes good", prompt: long, answers: []mockai.Answer{declined()}, other: []mockai.Answer{overloaded}, want: "size_limit 1;"},
		{name: "no room for either attempt", answers: []mockai.Answer{overloaded}, full: []int{1, 2}, want: "buffer_budget 1;"},
		{name: "no room for the first attempt", answers: []mockai.Answer{overloaded}, full: []int{1}},
		{name: "no room for the answer to the second attempt", answers: []mockai.Answer{overloaded}, full: []int{2}, want: "buffer_budget 1;"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := newRig(t)
			g.provider("acme", openai)
			g.provider("second", openai)
			g.enqueue("acme", tt.answers...)
			g.enqueue("second", tt.other...)
			taken := int64(0)
			take := func(full bool) {
				g.budget.ReleaseCapture(taken, 0)
				taken = 0
				// The attempt before may hold a part of the share.
				for n := int64(share); full && n > 0; n /= 2 {
					if g.budget.ReserveCapture(n, 0) == nil {
						taken += n
					}
				}
			}
			q := request{body: chat(fmt.Sprintf(`"stream":%v`, tt.stream)), hooks: &hooks{request: func(leg *filter.Leg) *filter.Response {
				take(slices.Contains(tt.full, leg.Attempt))
				return nil
			}}}
			if tt.prompt != "" {
				q.body = strings.Replace(q.body, "Say hello.", tt.prompt, 1)
			}
			spec := v1alpha1.AIModelSpec{ContentPolicyFallback: ptr(true)}
			g.textless = tt.want == "buffer_budget 1;"
			s := g.send(g.route(setup{models: []*modelcall.Model{g.model("chat", spec, "acme", "second")}, spec: noRetry()}), q)
			take(false)
			if got := g.incomplete(); got != tt.want {
				t.Errorf("answered %d, and the calls whose span lacks text are %q, want %q", s.status(), got, tt.want)
			}
		})
	}
}
