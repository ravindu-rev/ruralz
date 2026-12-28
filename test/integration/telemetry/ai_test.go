// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration && linux

package telemetry

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/testkit/binaries"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockai"
	"github.com/ravindu-rev/ruralz/internal/testkit/otlpsink"
	"github.com/ravindu-rev/ruralz/internal/testkit/promtext"
	"github.com/ravindu-rev/ruralz/internal/testkit/topology"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// aiMetrics begins the name of every metric of the AI gateway.
const aiMetrics = "ruralz_ai_"

// tryTimeout is the perTryTimeout of the ai Upstreams, on the Node clock.
const tryTimeout = 10 * time.Second

// aiNode is a Node that serves AI Routes and exports to sink, over an account of each
// dialect at the AI provider mock.
type aiNode struct {
	t        *testing.T
	top      *topology.Topology
	sink     *otlpsink.Sink
	accounts map[v1alpha1.AIDialect]*mockai.Server
	secrets  map[string][]byte
	node     *topology.Node
	client   *http.Client
	// asked counts the requests, by which their traces are numbered.
	asked int
}

// newAINode returns the surroundings of a Node, which start starts.
func newAINode(t *testing.T) *aiNode {
	t.Helper()
	requireClock(t)
	bins.NeedServed(t, milestone.Item{Milestone: 3, Track: milestone.AI})
	n := &aiNode{t: t, top: newTopology(t, topology.Config{}), accounts: map[v1alpha1.AIDialect]*mockai.Server{}, secrets: map[string][]byte{}}
	sink, err := n.top.StartOTLPSink(otlpsink.Config{})
	if err != nil {
		t.Fatal(err)
	}
	trusted, err := n.top.ServerTLS()
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []v1alpha1.AIDialect{v1alpha1.AIDialectOpenAI, v1alpha1.AIDialectAnthropic} {
		key := n.top.Canary()
		mock, err := mockai.Start(t.Context(), mockai.Config{Dialect: d, TLS: trusted, Credentials: mockai.Credentials{APIKey: key}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = mock.Close() })
		n.accounts[d], n.secrets["file:"+accountKey(d)] = mock, []byte(key)
	}
	n.sink, n.client = sink, n.top.HTTPClient()
	return n
}

// accountKey is where the Bundle has the API key of the account of dialect d.
func accountKey(d v1alpha1.AIDialect) string { return "/etc/ruralz/ai/" + string(d) + ".key" }

// start starts the Node on docs, with env in its environment.
func (n *aiNode) start(env []string, docs ...string) {
	n.t.Helper()
	n.node = startNode(n.t, n.top, topology.NodeOptions{
		Bundle: []byte(gatewayDoc(otlpBlock(n.sink.URL())) + strings.Join(docs, "")), Secrets: n.secrets, Env: env,
	})
}

// resourceDoc is the document of a resource, whose spec is a flow mapping.
func resourceDoc(kind, name, spec string) string {
	return "---\napiVersion: ruralz/v1alpha1\nkind: " + kind + "\nmetadata:\n  name: " + name + "\nspec: " + spec + "\n"
}

// provider is the AIProvider name at the account of dialect d, with the prices of models.
func (n *aiNode) provider(name string, d v1alpha1.AIDialect, models ...string) string {
	spec := fmt.Sprintf("{dialect: %s, baseUrl: %q, credentials: {apiKey: {secretRef: {provider: file, name: %s}}}", d, n.accounts[d].URL(), accountKey(d))
	if len(models) > 0 {
		rows := make([]string, len(models))
		for i, m := range models {
			rows[i] = pricesOf(m).row(m)
		}
		spec += fmt.Sprintf(", pricing: {currency: USD, version: %q, models: [%s]}", pricingVersion, strings.Join(rows, ", "))
	}
	return resourceDoc("AIProvider", name, spec+"}")
}

// aiModelDoc is the AIModel name, with the further fields more. A candidate is given as
// its AIProvider and model with a slash between them, and has the name of the model.
func aiModelDoc(name, more string, candidates ...string) string {
	rows := make([]string, len(candidates))
	for i, c := range candidates {
		provider, model, _ := strings.Cut(c, "/")
		rows[i] = fmt.Sprintf("{name: %s, provider: %s, model: %[1]s}", model, provider)
	}
	return resourceDoc("AIModel", name, "{strategy: fallback, "+more+"limits: {maxOutputTokens: 4096}, candidates: ["+strings.Join(rows, ", ")+"]}")
}

// aiUpstreamDoc is the ai Upstream name, which asks each candidate of model once.
func aiUpstreamDoc(name string, surface v1alpha1.AISurface, models ...string) string {
	return resourceDoc("Upstream", name, fmt.Sprintf("{protocol: ai, ai: {surface: %s, models: [%s]}, retries: {attempts: 0, perTryTimeout: %s}}", surface, named(models), tryTimeout))
}

// aiRouteDoc is the Route name to the Upstream up, for the requests whose header field
// X-Route has its name.
func aiRouteDoc(name, up string, policies ...string) string {
	return resourceDoc("Route", name, fmt.Sprintf("{match: {path: {prefix: /v1/}, headers: [{name: x-route, exact: %s}]}, upstreams: [{name: %s}], policies: [%s]}", name, up, named(policies)))
}

// named are the entries of a list of references to names.
func named(names []string) string {
	rows := make([]string, len(names))
	for i, name := range names {
		rows[i] = "{name: " + name + "}"
	}
	return strings.Join(rows, ", ")
}

// The two APIs that clients speak.
const (
	completions = "/v1/chat/completions"
	messages    = "/v1/messages"
)

// asking is the body of a request for model, of either API, whose client says prompt. more
// are further members.
func asking(model, prompt, more string) string {
	return fmt.Sprintf(`{"model":%q,"max_tokens":64,"messages":[{"role":"user","content":%q}]%s}`, model, prompt, more)
}

// streamed is the member that asks for a stream, in either API.
const streamed = `,"stream":true`

// reply is what a client got.
type reply struct {
	// trace is the ID of the trace of its request.
	trace  string
	status int
	body   string
}

// begin returns the ID of the trace of the next request.
func (n *aiNode) begin() string {
	n.asked++
	return fmt.Sprintf("%032x", n.asked)
}

// send asks path of the Route route in trace, which is one of begin, and reads the answer
// to its end.
func (n *aiNode) send(ctx context.Context, trace, route, path, body string) (reply, error) {
	r := reply{trace: trace}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.node.URL("web")+path, strings.NewReader(body))
	if err != nil {
		return r, err
	}
	for name, v := range map[string]string{
		"Content-Type": "application/json", "Anthropic-Version": "2023-06-01", "X-Route": route, "Traceparent": "00-" + trace + "-00f067aa0ba902b7-01",
	} {
		req.Header.Set(name, v)
	}
	resp, err := n.client.Do(req)
	if err != nil {
		return r, err
	}
	defer func() { _ = resp.Body.Close() }()
	got, err := io.ReadAll(resp.Body)
	r.status, r.body = resp.StatusCode, string(got)
	return r, err
}

// ask is send for a request that has to get status.
func (n *aiNode) ask(status int, route, path, body string) reply {
	n.t.Helper()
	r, err := n.send(n.t.Context(), n.begin(), route, path, body)
	if err != nil || r.status != status {
		n.t.Fatalf("POST %s of the Route %s = %d %s (%v), want %d", path, route, r.status, r.body, err, status)
	}
	return r
}

// answer has the account of dialect d answer its next completions with answers.
func (n *aiNode) answer(d v1alpha1.AIDialect, answers ...mockai.Answer) {
	n.t.Helper()
	if err := n.accounts[d].Enqueue(mockai.Generate, answers...); err != nil {
		n.t.Fatal(err)
	}
}

// says returns the text of the answer in r, a document or the events of a stream.
func (r reply) says() string {
	type message struct{ Content string }
	type block struct{ Text string }
	text := ""
	read := func(document string) {
		var c struct {
			Choices []struct{ Message, Delta message }
			Content []block
			Delta   block
		}
		if json.Unmarshal([]byte(document), &c) != nil {
			return
		}
		for _, choice := range c.Choices {
			text += choice.Message.Content + choice.Delta.Content
		}
		for _, b := range append(c.Content, c.Delta) {
			text += b.Text
		}
	}
	read(r.body)
	for line := range strings.Lines(r.body) {
		if data, ok := strings.CutPrefix(line, "data: "); ok {
			read(data)
		}
	}
	return text
}

// pricingVersion is that of the pricing of every AIProvider.
const pricingVersion = "2026-12"

// prices are what a model costs, in millionths of a dollar for a million tokens: what one
// token costs in units of 10^-12 dollars.
type prices struct{ input, cacheRead, cacheWrite, extendedCacheWrite, output int64 }

// pricesOf returns the prices of model.
func pricesOf(model string) prices {
	return map[string]prices{
		"large": {input: 2_500_000, cacheRead: 250_000, output: 10_000_000},
		"big":   {input: 15_000_000, cacheRead: 1_500_000, cacheWrite: 18_750_000, extendedCacheWrite: 30_000_000, output: 75_000_000},
		"small": {input: 800_000, cacheRead: 85_000, cacheWrite: 1_000_000, extendedCacheWrite: 1_600_000, output: 4_000_001},
	}[model]
}

// row is p as the pricing of an AIProvider lists model.
func (p prices) row(model string) string {
	row := "{model: " + model
	for _, m := range []struct {
		name  string
		price int64
	}{
		{"input", p.input},
		{"cachedInput", p.cacheRead},
		{"cacheWriteInput", p.cacheWrite},
		{"extendedCacheWriteInput", p.extendedCacheWrite},
		{"output", p.output},
	} {
		if m.price > 0 {
			row += fmt.Sprintf(", %sPerMillionTokens: %q", m.name, fmt.Sprintf("%d.%06d", m.price/1_000_000, m.price%1_000_000))
		}
	}
	return row + "}"
}

// attempt is what the provider of one attempt at a candidate reported.
type attempt struct {
	provider, model string
	// failed is an attempt that got an error status, which used nothing.
	failed bool
	used   ai.Usage
}

// cost is what a costs, in units of 10^-12 dollars.
func (a attempt) cost() int64 {
	p := pricesOf(a.model)
	return a.used.Input*p.input + a.used.CacheRead*p.cacheRead + a.used.CacheWrite*p.cacheWrite +
		a.used.ExtendedCacheWrite*p.extendedCacheWrite + a.used.Output*p.output
}

// dollars returns an amount in units of 10^-12 dollars as exact decimal text.
func dollars(units int64) string {
	const one = 1_000_000_000_000
	return strings.TrimSuffix(strings.TrimRight(fmt.Sprintf("%d.%012d", units/one, units%one), "0"), ".")
}

// recorded returns the usage records of a call of the AIModel model that made attempts, in
// the form that flat gives them.
func recorded(model string, attempts []attempt) string {
	list := make([]any, len(attempts))
	for i, a := range attempts {
		m := map[string]any{
			"candidate": a.model, "provider": a.provider, "model": a.model, "settlement": "reported",
			"currency": "USD", "pricing_version": pricingVersion, "cost": dollars(a.cost()),
		}
		if a.failed {
			m["settlement"] = "failed"
		}
		for name, count := range map[string]int64{
			"input": a.used.Input, "cache_read": a.used.CacheRead, "cache_write": a.used.CacheWrite,
			"extended_cache_write": a.used.ExtendedCacheWrite, "output": a.used.Output, "reasoning": a.used.Reasoning,
		} {
			if count > 0 {
				m[name] = count
			}
		}
		list[i] = m
	}
	return flat([]any{map[string]any{"aimodel": model, "attempts": list}})
}

// flat renders a JSON value as otlpsink.ValueString does the same one of OTLP, whose maps
// the Node writes in the order of their names.
func flat(v any) string {
	switch v := v.(type) {
	case []any:
		parts := make([]string, len(v))
		for i, e := range v {
			parts[i] = flat(e)
		}
		return "[" + strings.Join(parts, ",") + "]"
	case map[string]any:
		var parts []string
		for _, name := range slices.Sorted(maps.Keys(v)) {
			parts = append(parts, name+"="+flat(v[name]))
		}
		return "{" + strings.Join(parts, ",") + "}"
	default:
		return fmt.Sprint(v)
	}
}

// logged waits for the access record of trace on standard output and returns its usage
// records, in the form that flat gives them.
func (n *aiNode) logged(trace string) string {
	n.t.Helper()
	ctx, cancel := context.WithTimeout(n.t.Context(), eventuallyTimeout)
	defer cancel()
	line, err := n.node.Process().WaitOutput(ctx, regexp.MustCompile(`"msg":"access","trace_id":"`+trace+`".*\n`))
	if err != nil {
		n.t.Fatalf("no access record of the trace %s: %v", trace, err)
	}
	var record struct{ AI any }
	d := json.NewDecoder(strings.NewReader("{" + line[0]))
	d.UseNumber()
	if err := d.Decode(&record); err != nil {
		n.t.Fatalf("the access record %q: %v", line[0], err)
	}
	return flat(record.AI)
}

// spans waits until the collector has the server span of trace and its want attempts, which
// it returns by their candidates.
func (n *aiNode) spans(trace string, want int) (server otlpsink.Span, attempts map[string]otlpsink.Span) {
	n.t.Helper()
	eventually(n.t, "the spans of the trace "+trace, func() bool {
		attempts = map[string]otlpsink.Span{}
		found := 0
		for _, s := range n.sink.Trace(trace) {
			switch {
			case strings.HasPrefix(s.Name(), "POST "):
				server, found = s, found+1
			case strings.HasPrefix(s.Name(), "ruralz.upstream."):
				attempts[s.AttrString("ruralz.ai.candidate")], found = s, found+1
			}
		}
		return found == want+1
	})
	return server, attempts
}

// counted are the attributes that say what an attempt used.
func counted(s otlpsink.Span) map[string]string {
	out := map[string]string{}
	for _, a := range s.Proto.GetAttributes() {
		if name, ok := strings.CutPrefix(a.GetKey(), "gen_ai.usage."); ok {
			out[name] = otlpsink.ValueString(a.GetValue())
		}
	}
	return out
}

// usageAttributes are those that counted returns for an attempt that used u.
func usageAttributes(u ai.Usage) map[string]string {
	out := map[string]string{}
	for name, count := range map[string]int64{
		"input_tokens": u.Input + u.CacheRead + u.CacheWrite + u.ExtendedCacheWrite, "output_tokens": u.Output,
		"cache_read.input_tokens": u.CacheRead, "cache_write.input_tokens": u.CacheWrite + u.ExtendedCacheWrite,
		"reasoning.output_tokens": u.Reasoning,
	} {
		if count > 0 {
			out[name] = strconv.FormatInt(count, 10)
		}
	}
	return out
}

// tally are the series of the AI gateway that are not at 0, by name and labels. A histogram
// is in it with how often it has recorded, under its name with _count behind it.
type tally map[string]float64

// add adds v to the series name with the labels of the pairs. An empty label is none.
func (m tally) add(name string, v float64, pairs ...string) {
	labels := promtext.L(pairs...)
	maps.DeleteFunc(labels, func(_, value string) bool { return value == "" })
	if v != 0 {
		m[name+labels.String()] += v
	}
}

// pairsOf returns labels as pairs.
func pairsOf(labels promtext.Labels) []string {
	var pairs []string
	for name, value := range labels {
		pairs = append(pairs, name, value)
	}
	return pairs
}

// scraped returns the tally of the exposition set.
func scraped(set promtext.Set) tally {
	out := tally{}
	for name, f := range set.Families {
		if !strings.HasPrefix(name, aiMetrics) {
			continue
		}
		for _, s := range f.Samples {
			if f.Type != promtext.TypeHistogram || strings.HasSuffix(s.Name, "_count") {
				out.add(s.Name, s.Value, pairsOf(s.Labels)...)
			}
		}
	}
	return out
}

// pushed returns the tally of the newest export of every metric to sink.
func pushed(sink *otlpsink.Sink) tally {
	out := tally{}
	for _, name := range sink.MetricNames() {
		m, _ := sink.LastMetric(name)
		if !strings.HasPrefix(name, aiMetrics) {
			continue
		}
		for _, p := range m.Proto.GetSum().GetDataPoints() {
			var pairs []string
			for _, a := range p.GetAttributes() {
				pairs = append(pairs, a.GetKey(), otlpsink.ValueString(a.GetValue()))
			}
			out.add(name, p.GetAsDouble()+float64(p.GetAsInt()), pairs...)
		}
		for _, p := range m.Proto.GetHistogram().GetDataPoints() {
			var pairs []string
			for _, a := range p.GetAttributes() {
				pairs = append(pairs, a.GetKey(), otlpsink.ValueString(a.GetValue()))
			}
			out.add(name+"_count", float64(p.GetCount()), pairs...)
		}
	}
	return out
}

// check compares m, which source says, with want.
func (m tally) check(t *testing.T, source string, want tally) {
	t.Helper()
	for _, series := range slices.Sorted(maps.Keys(want)) {
		if m[series] != want[series] {
			t.Errorf("%s has %s at %v, want %v", source, series, m[series], want[series])
		}
	}
	for _, series := range slices.Sorted(maps.Keys(m)) {
		if _, ok := want[series]; !ok {
			t.Errorf("%s has %s at %v, which nothing has moved", source, series, m[series])
		}
	}
}

// costRow is a row that ruralz ai cost prints with --output json.
type costRow struct {
	Route, Currency, Cost         string
	Approximate                   bool
	Requests, UsageMissing        int64
	InputTokens                   int64
	CacheReadInputTokens          int64
	CacheWriteInputTokens         int64
	ExtendedCacheWriteInputTokens int64
	OutputTokens                  int64
	ReasoningTokens               int64
	WebSearches, WebFetches       int64
}

// add adds a request to r whose answer has used u.
func (r *costRow) add(u ai.Usage) {
	r.Requests++
	r.InputTokens += u.Input
	r.CacheReadInputTokens += u.CacheRead
	r.CacheWriteInputTokens += u.CacheWrite
	r.ExtendedCacheWriteInputTokens += u.ExtendedCacheWrite
	r.OutputTokens += u.Output
	r.ReasoningTokens += u.Reasoning
}

// costs runs ruralz ai cost over the log at path with flags and returns what it prints.
func (n *aiNode) costs(path string, flags ...string) string {
	n.t.Helper()
	res, err := n.top.Ruralz(n.t.Context(), topology.Command{Args: slices.Concat([]string{"ai", "cost"}, flags, []string{path})})
	if err != nil || res.Code != 0 {
		n.t.Fatalf("%v (%v), want exit 0", res, err)
	}
	return res.Stdout
}

// TestAIUsage: what the providers of an OpenAI-compatible and of a native Route report, for
// documents and streams, with and without a Provider Fallback, is to the token what the
// access log, the spans, /metrics and the OTLP export of a Node say, and costs what its
// prices make of it, exactly in the usage records and as the nearest float64 in the
// metrics. ruralz ai cost adds the same access log up to the same sums
// (docs/architecture/10-observability.md "AI observability").
func TestAIUsage(t *testing.T) {
	const acme, claude, chat, talk, facade, native = "acme", "claude", "chat", "talk", "facade", "native"
	n := newAINode(t)
	n.start(nil,
		n.provider(acme, v1alpha1.AIDialectOpenAI, "large"), n.provider(claude, v1alpha1.AIDialectAnthropic, "big", "small"),
		aiModelDoc(chat, "", "acme/large", "claude/small"), aiModelDoc(talk, "", "claude/big", "claude/small"),
		aiUpstreamDoc(facade, v1alpha1.AISurfaceOpenAI, chat), aiUpstreamDoc(native, v1alpha1.AISurfaceNative, talk),
		aiRouteDoc(facade, facade), aiRouteDoc(native, native),
	)
	// Two pieces of text are two content events of a stream, behind the first event of
	// Chat Completions, which has the role alone.
	text := []string{"Hello", " there."}
	want := tally{}
	rows := map[string]*costRow{facade: {Route: facade, Currency: "USD"}, native: {Route: native, Currency: "USD"}}
	// What the series of ruralz_ai_cost_total and the Routes have cost, in units of 10^-12
	// dollars.
	costOf, spent := map[string]int64{}, map[string]int64{}
	type asked struct {
		reply
		name, route, model string
		attempts           []attempt
	}
	var all []asked
	for _, tt := range []struct {
		name           string
		native, stream bool
		// failure is that of the first candidate, "" for one that answers.
		failure mockai.Failure
		used    ai.Usage
	}{
		{"a document", false, false, "", ai.Usage{Input: 1187, CacheRead: 2048, Output: 331, Reasoning: 128}},
		{"a stream", false, true, "", ai.Usage{Input: 9, Output: 17}},
		{"a document behind a fallback", false, false, mockai.Broken, ai.Usage{Input: 23, CacheRead: 4096, CacheWrite: 511, ExtendedCacheWrite: 1023, Output: 87}},
		{"a stream behind a fallback", false, true, mockai.Overloaded, ai.Usage{Input: 1, CacheRead: 99_999, Output: 3}},
		{"a native document", true, false, "", ai.Usage{Input: 3, CacheWrite: 2051, ExtendedCacheWrite: 4099, Output: 997}},
		{"a native stream", true, true, "", ai.Usage{Input: 71, CacheRead: 12_289, CacheWrite: 7, Output: 409}},
		{"a native document behind a fallback", true, false, mockai.Overloaded, ai.Usage{Input: 5, Output: 1}},
		{"a native stream behind a fallback", true, true, mockai.Broken, ai.Usage{Input: 1, CacheRead: 1, CacheWrite: 1, ExtendedCacheWrite: 1, Output: 1}},
	} {
		r := asked{name: tt.name, route: facade, model: chat, attempts: []attempt{{provider: acme, model: "large"}, {provider: claude, model: "small"}}}
		path, dialect, more := completions, v1alpha1.AIDialectOpenAI, ""
		if tt.native {
			r.route, r.model, r.attempts[0] = native, talk, attempt{provider: claude, model: "big"}
			path, dialect = messages, v1alpha1.AIDialectAnthropic
		}
		if tt.stream {
			more = streamed
		}
		answer := mockai.Answer{Text: text, Usage: &tt.used}
		if tt.failure == "" {
			r.attempts = r.attempts[:1]
			n.answer(dialect, answer)
		} else {
			r.attempts[0].failed = true
			n.answer(dialect, mockai.Answer{Failure: tt.failure})
			n.answer(v1alpha1.AIDialectAnthropic, answer)
		}
		last := &r.attempts[len(r.attempts)-1]
		last.used = tt.used
		r.reply = n.ask(http.StatusOK, r.route, path, asking(r.model, "Say hello.", more))
		if got := r.says(); got != strings.Join(text, "") {
			t.Errorf("%s: the client has got %q", tt.name, got)
		}
		all = append(all, r)

		for _, a := range r.attempts {
			want.add("ruralz_ai_request_duration_seconds_count", 1, "aimodel", r.model, "provider", a.provider, "model", a.model)
			if a.failed {
				want.add("ruralz_ai_failed_attempts_total", 1, "provider", a.provider, "model", a.model)
				want.add("ruralz_ai_fallbacks_total", 1, "aimodel", r.model, "from", a.provider, "to", last.provider, "error_class", "server_error")
				continue
			}
			want.add("ruralz_ai_settlements_total", 1, "provider", a.provider, "model", a.model)
			for kind, count := range map[string]int64{
				"input": a.used.Input, "cache_read": a.used.CacheRead, "cache_write": a.used.CacheWrite + a.used.ExtendedCacheWrite,
				"output": a.used.Output, "reasoning": a.used.Reasoning,
			} {
				want.add("ruralz_ai_tokens_total", float64(count), "route", r.route, "aimodel", r.model, "provider", a.provider, "model", a.model, "type", kind)
			}
			costOf["ruralz_ai_cost_total"+promtext.L("route", r.route, "aimodel", r.model, "provider", a.provider, "model", a.model, "currency", "USD").String()] += a.cost()
			spent[r.route] += a.cost()
			if tt.stream {
				gaps := len(text) - 1
				if a.provider == acme {
					gaps++
				}
				want.add("ruralz_ai_time_to_first_token_seconds_count", 1, "aimodel", r.model, "provider", a.provider, "model", a.model)
				want.add("ruralz_ai_time_per_output_chunk_seconds_count", float64(gaps), "aimodel", r.model, "provider", a.provider, "model", a.model)
			}
		}
		rows[r.route].add(tt.used)
		rows[r.route].Cost = dollars(spent[r.route])
	}
	for series, units := range costOf {
		nearest, err := strconv.ParseFloat(dollars(units), 64)
		if err != nil {
			t.Fatal(err)
		}
		want[series] = nearest
	}

	scraped(scrape(t, n.top, n.node)).check(t, "/metrics", want)
	pushMetrics(t, n.top, n.sink)
	pushed(n.sink).check(t, "the OTLP export", want)

	exported := func() map[string]string {
		out := map[string]string{}
		for _, l := range n.sink.FindLogs(func(l otlpsink.LogRecord) bool { return l.EventName() == "ruralz.access" }) {
			out[l.AttrString("trace_id")] = l.AttrString("ai")
		}
		return out
	}
	eventually(t, "the access records at the collector", func() bool { return len(exported()) == len(all) })
	for _, r := range all {
		record := recorded(r.model, r.attempts)
		if got := n.logged(r.trace); got != record {
			t.Errorf("%s: the access log has the usage records\n  %s\nwant\n  %s", r.name, got, record)
		}
		if got := exported()[r.trace]; got != record {
			t.Errorf("%s: the exported access record has the usage records\n  %s\nwant\n  %s", r.name, got, record)
		}
		server, attempts := n.spans(r.trace, len(r.attempts))
		if got := server.AttrString("gen_ai.request.model"); got != r.model {
			t.Errorf("%s: the server span names the model %q, want %q", r.name, got, r.model)
		}
		var tried []string
		for _, a := range r.attempts {
			tried = append(tried, r.model+"/"+a.model)
			s, ok := attempts[a.model]
			if !ok || s.ParentSpanID() != server.SpanID() || s.AttrString("ruralz.ai.provider") != a.provider || s.AttrString("gen_ai.request.model") != a.model {
				t.Errorf("%s: the attempt at %s/%s has the span %v in %s, want one in the server span %s", r.name, a.provider, a.model, s.Proto, s.ParentSpanID(), server.SpanID())
			}
			if got, want := counted(s), usageAttributes(a.used); !maps.Equal(got, want) {
				t.Errorf("%s: the span of the attempt at %s/%s counts %v, want %v", r.name, a.provider, a.model, got, want)
			}
		}
		if got, want := server.AttrString("ruralz.ai.candidates"), "["+strings.Join(tried, ",")+"]"; got != want {
			t.Errorf("%s: the server span has tried %s, want %s", r.name, got, want)
		}
	}

	stdout, _ := n.node.Process().Output()
	path, err := n.top.File("access.log", stdout)
	if err != nil {
		t.Fatal(err)
	}
	var printed []costRow
	d := json.NewDecoder(strings.NewReader(n.costs(path, "--group-by", "route", "--output", "json")))
	d.DisallowUnknownFields()
	if err := d.Decode(&printed); err != nil {
		t.Fatal(err)
	}
	if want := []costRow{*rows[facade], *rows[native]}; !slices.Equal(printed, want) {
		t.Errorf("ruralz ai cost adds the access log up to\n  %+v\nwant\n  %+v", printed, want)
	}
	if got, total := n.costs(path), dollars(spent[facade]+spent[native]); !slices.Contains(strings.Fields(got), total) {
		t.Errorf("ruralz ai cost prints\n%s\nwant a cost of %s", got, total)
	}
}

// spokenIn returns the texts of the attribute key of s, messages of the gen_ai conventions.
func spokenIn(t *testing.T, s otlpsink.Span, key string) string {
	t.Helper()
	v, ok := s.Attr(key)
	if !ok {
		return ""
	}
	text := ""
	for _, message := range v.GetArrayValue().GetValues() {
		parts, _ := otlpsink.Attr(message.GetKvlistValue().GetValues(), "parts")
		for _, part := range parts.GetArrayValue().GetValues() {
			content, _ := otlpsink.Attr(part.GetKvlistValue().GetValues(), "content")
			text += otlpsink.ValueString(content)
		}
	}
	return text
}

// TestAICapturedText: with captureContent the spans that reach the collector have the
// prompt as the guardrail left it and what the client got, for documents and streams of
// both surfaces, and no other signal has a word of it, at the debug level either. The
// secrets that the guardrail redacts are canaries, which the harness looks for in
// everything that has left the Node. The text gives its memory back once it is exported,
// and holds it for as long as the collector does not answer
// (docs/architecture/10-observability.md "Content capture").
func TestAICapturedText(t *testing.T) {
	n := newAINode(t)
	n.start([]string{"RURALZ_LOG_LEVEL=debug"},
		n.provider("acme", v1alpha1.AIDialectOpenAI), n.provider("claude", v1alpha1.AIDialectAnthropic),
		aiModelDoc("chat", "captureContent: true, ", "acme/large"), aiModelDoc("talk", "captureContent: true, ", "claude/big"), aiModelDoc("quiet", "", "acme/large"),
		resourceDoc("Policy", "guard", `{type: ai.guardrail, config: {action: redact, detectors: [{name: keys, pattern: "rzcanary-[0-9a-f]{32}"}]}}`),
		aiUpstreamDoc("facade", v1alpha1.AISurfaceOpenAI, "chat", "quiet"), aiUpstreamDoc("native", v1alpha1.AISurfaceNative, "talk"),
		aiRouteDoc("facade", "facade", "guard"), aiRouteDoc("native", "native", "guard"),
	)
	asks := func(route, path, model, place, more string) reply {
		t.Helper()
		key := n.top.Canary()
		answer := mockai.Answer{Text: []string{"She is from " + place + ", " + key[:12], key[12:30], key[30:] + " is not."}}
		dialect := v1alpha1.AIDialectOpenAI
		if route == "native" {
			dialect = v1alpha1.AIDialectAnthropic
		}
		n.answer(dialect, answer)
		return n.ask(http.StatusOK, route, path, asking(model, "Is "+n.top.Canary()+" from "+place+"?", more))
	}
	const asked, said = "Is █ from Zanzibar?", "She is from Zanzibar, █ is not."
	var replies []reply
	for _, more := range []string{"", streamed} {
		replies = append(replies, asks("facade", completions, "chat", "Zanzibar", more), asks("native", messages, "talk", "Zanzibar", more))
	}
	quiet := asks("facade", completions, "quiet", "Madagascar", "")
	// The spans and the logs of the last second are exported now, and the metrics.
	pushMetrics(t, n.top, n.sink)
	for _, r := range replies {
		if got := r.says(); got != said {
			t.Errorf("the client has got %q, want %q", got, said)
		}
		_, attempts := n.spans(r.trace, 1)
		for candidate, s := range attempts {
			if in, out := spokenIn(t, s, "gen_ai.input.messages"), spokenIn(t, s, "gen_ai.output.messages"); in != asked || out != said {
				t.Errorf("the span of the attempt at %s has the prompt %q and the answer %q, want %q and %q", candidate, in, out, asked, said)
			}
		}
	}
	if _, attempts := n.spans(quiet.trace, 1); spokenIn(t, attempts["large"], "gen_ai.input.messages")+spokenIn(t, attempts["large"], "gen_ai.output.messages") != "" {
		t.Errorf("a model without captureContent has its text on the span %v", attempts["large"].Proto)
	}

	exposition, err := n.node.AdminAs(t.Context(), "/metrics", topology.Metrics)
	if err != nil {
		t.Fatal(err)
	}
	stdout, stderr := n.node.Process().Output()
	told := map[string][]byte{"standard output": stdout, "standard error": stderr, "/metrics": exposition.Body}
	for _, r := range n.sink.Requests() {
		if r.Signal != otlpsink.Traces {
			told["an export of "+r.Signal.String()] = append(told["an export of "+r.Signal.String()], r.Raw...)
		} else if bytes.Contains(r.Raw, []byte("Madagascar")) {
			t.Error("a span has the text of a model without captureContent")
		}
	}
	for source, b := range told {
		for _, text := range []string{"Zanzibar", "Madagascar"} {
			if bytes.Contains(b, []byte(text)) {
				t.Errorf("%s has the text %q of a prompt", source, text)
			}
		}
	}
	if !bytes.Contains(stdout, []byte(`"msg":"guardrail decided"`)) {
		t.Error("the log is not at the debug level")
	}

	held := func() float64 { return value(t, scrape(t, n.top, n.node), catalog.NodeBufferedBytes) }
	eventually(t, "the memory of the exported text to be given back", func() bool { return held() == 0 })
	if err := n.sink.SetMode(otlpsink.Stall{}); err != nil {
		t.Fatal(err)
	}
	late := asks("native", messages, "talk", "Zanzibar", streamed)
	if got := held(); got == 0 {
		t.Error("text that the collector has not taken holds no memory")
	}
	if err := n.sink.SetMode(otlpsink.Accept{}); err != nil {
		t.Fatal(err)
	}
	n.spans(late.trace, 1)
	eventually(t, "the memory of the late text to be given back", func() bool { return held() == 0 })
}

// TestAIQueries: one Node whose requests end in every way that the dashboards and the
// alerts of the AI gateway look at. Every metric of the AI gateway has moved, from a series
// that existed before, and every query of the shipped dashboards and alerts returns a
// number, not only parses (docs/architecture/10-observability.md "Grafana dashboard pack"
// and "Alert rules"). Those of the Semantic Cache are left out: it needs a State Store
// with vector search, and this suite has none.
func TestAIQueries(t *testing.T) {
	const semanticCache = "ruralz_ai_semantic_cache_"
	n := newAINode(t)
	n.start(nil,
		n.provider("acme", v1alpha1.AIDialectOpenAI, "large"), n.provider("claude", v1alpha1.AIDialectAnthropic, "small"), n.provider("side", v1alpha1.AIDialectOpenAI),
		aiModelDoc("chat", "", "acme/large", "claude/small"), aiUpstreamDoc("facade", v1alpha1.AISurfaceOpenAI, "chat"),
		resourceDoc("Policy", "budget", "{type: ai.token-budget, config: {limits: [{tokens: 1000000, window: 1h}]}}"),
		resourceDoc("Policy", "tight", "{type: ai.token-budget, config: {limits: [{tokens: 10, window: 1h}]}}"),
		resourceDoc("Policy", "keys", `{type: ai.guardrail, config: {action: redact, detectors: [{name: keys, pattern: "sk-live-[0-9]{4}"}]}}`),
		resourceDoc("Policy", "moderated", "{type: ai.guardrail, config: {detectors: [{name: omni, moderation: {provider: side, model: omni}}]}}"),
		aiRouteDoc("facade", "facade", "budget", "keys"), aiRouteDoc("tight", "facade", "tight"), aiRouteDoc("moderated", "facade", "moderated"),
	)
	before := scrape(t, n.top, n.node)

	const openai = v1alpha1.AIDialectOpenAI
	hello := asking("chat", "Say hello.", "")
	ask := func(route, body string, answers ...mockai.Answer) {
		t.Helper()
		n.answer(openai, answers...)
		n.ask(http.StatusOK, route, completions, body)
	}
	ask("facade", asking("chat", "Is sk-live-4242 a key?", ""), mockai.Answer{Text: []string{"It was."}, Usage: &ai.Usage{Input: 40, CacheRead: 1024, Output: 12, Reasoning: 4}})
	ask("facade", asking("chat", "Say hello.", streamed), mockai.Answer{Text: []string{"Hello", " there."}})
	ask("facade", hello, mockai.Answer{Failure: mockai.Broken})
	ask("facade", hello, mockai.Answer{Failure: mockai.Unauthenticated})
	ask("facade", `{"model":"chat","messages":[{"role":"user","content":[{"type":"text","text":"Say hello.","cache_control":{"type":"ephemeral"}}]}]}`)
	for range 3 {
		ask("facade", hello, mockai.Answer{UsageAt: mockai.UsageNever})
	}
	ask("moderated", hello)
	n.ask(http.StatusTooManyRequests, "tight", completions, hello)
	gate := mockai.NewGate()
	n.answer(openai, mockai.Answer{Holds: []mockai.Hold{{At: mockai.BeforeHeaders(), Gate: gate}}})
	late := make(chan reply, 1)
	go func(trace string) {
		r, err := n.send(t.Context(), trace, "facade", completions, hello)
		if err != nil {
			r.body += err.Error()
		}
		late <- r
	}(n.begin())
	if err := gate.Wait(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	if err := n.top.Advance(t.Context(), tryTimeout); err != nil {
		t.Fatal(err)
	}
	if r := <-late; r.status != http.StatusOK {
		t.Fatalf("a request whose first candidate is late gets %d %s", r.status, r.body)
	}
	gate.Open()
	after := scrape(t, n.top, n.node)

	type input struct {
		Series string `json:"series"`
		Values string `json:"values"`
	}
	var inputs []input
	for _, f := range catalog.Families() {
		if !strings.HasPrefix(f.Name, aiMetrics) || strings.HasPrefix(f.Name, semanticCache) {
			continue
		}
		moved := false
		for _, s := range after.Families[f.Name].Samples {
			was, err := before.Value(s.Name, s.Labels)
			if err != nil {
				t.Errorf("%s%s did not exist before the first request, which Prometheus then never sees move", s.Name, s.Labels)
			}
			moved = moved || s.Value > was
			labels := maps.Clone(s.Labels)
			labels["instance"], labels["job"] = n.node.Name(), "ruralz"
			first, then := strconv.FormatFloat(was, 'g', -1, 64), strconv.FormatFloat(s.Value, 'g', -1, 64)
			// Two scrapes before the requests, and four after them.
			inputs = append(inputs, input{s.Name + labels.String(), strings.Join([]string{first, first, then, then, then, then}, " ")})
		}
		if !moved {
			t.Errorf("%s has not moved, so its queries prove nothing", f.Name)
		}
	}

	t.Run("promtool", func(t *testing.T) {
		promtool, err := exec.LookPath("promtool")
		if err != nil {
			t.Skip("promtool is not installed (make tools installs the pinned release into bin/)")
		}
		root, err := binaries.RepoRoot(".")
		if err != nil {
			t.Fatal(err)
		}
		deploy := filepath.Join(root, "deploy", "grafana")
		rules := filepath.Join(deploy, "rules", "ruralz.rules.yaml")
		type sample struct {
			Labels string  `json:"labels"`
			Value  float64 `json:"value"`
		}
		type expression struct {
			Expr string   `json:"expr"`
			At   string   `json:"eval_time"`
			Want []sample `json:"exp_samples"`
		}
		var queries []expression
		// A query has data where it returns a sample that equals itself, which NaN does not.
		data := func(expr string) {
			queries = append(queries, expression{expr, "5m", []sample{{"{}", 1}}})
		}
		for _, expr := range dashboardQueries(t, filepath.Join(deploy, "dashboards")) {
			if strings.Contains(expr, aiMetrics) && !strings.Contains(expr, semanticCache) {
				data(fmt.Sprintf("count((%s) == (%[1]s)) > bool 0", expr))
			}
		}
		if len(queries) == 0 {
			t.Fatal("no dashboard has a query of the AI gateway")
		}
		alerts := []string{
			`alertname="RuralzAIProviderCredential"`,
			`alertname="RuralzErrorBudgetBurnPage",slo="SLO-AI-1"`,
			`alertname="RuralzErrorBudgetBurnTicket",slo="SLO-AI-1"`,
		}
		for _, alert := range alerts {
			data(fmt.Sprintf(`count(ALERTS{alertstate="firing",%s}) > bool 0`, alert))
		}
		text, err := os.ReadFile(rules) //nolint:gosec // G304: a file of the repository under test.
		if err != nil {
			t.Fatal(err)
		}
		watched := 0
		for line := range strings.Lines(string(text)) {
			if strings.Contains(line, "expr:") && strings.Contains(line, aiMetrics) && !strings.Contains(line, semanticCache) {
				watched++
			}
		}
		if watched != len(alerts) {
			t.Errorf("%s has %d alerts on the metrics of the AI gateway, of which this test fires %d", rules, watched, len(alerts))
		}

		file, err := json.Marshal(map[string]any{
			"rule_files": []string{rules}, "evaluation_interval": "1m",
			"tests": []any{map[string]any{"interval": "1m", "input_series": inputs, "promql_expr_test": queries}},
		})
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(t.TempDir(), "queries.test.yaml")
		if err := os.WriteFile(path, file, 0o600); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.CommandContext(t.Context(), promtool, "test", "rules", path).CombinedOutput(); err != nil { //nolint:gosec // G204: promtool from PATH with a file of this test.
			t.Errorf("queries without data: %v\n%s", err, out)
		}
	})
}

// dashboardQueries returns the expressions of the panels of every dashboard in dir, with
// every variable at All and the interval of rates at 5 minutes.
func dashboardQueries(t *testing.T, dir string) []string {
	t.Helper()
	type panel struct {
		Panels  []json.RawMessage
		Targets []struct{ Expr string }
	}
	files, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no dashboard in %s (%v)", dir, err)
	}
	var out []string
	for _, name := range files {
		text, err := os.ReadFile(name) //nolint:gosec // G304: a file of the repository under test.
		if err != nil {
			t.Fatal(err)
		}
		var d struct {
			panel
			Templating struct {
				List []struct{ Name, AllValue string }
			}
		}
		if err := json.Unmarshal(text, &d); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		values := []string{"$__rate_interval", "5m"}
		for _, v := range d.Templating.List {
			values = append(values, "$"+v.Name, v.AllValue)
		}
		variables := strings.NewReplacer(values...)
		for left := d.Panels; len(left) > 0; left = left[1:] {
			var p panel
			if err := json.Unmarshal(left[0], &p); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			left = append(left, p.Panels...)
			for _, target := range p.Targets {
				out = append(out, variables.Replace(target.Expr))
			}
		}
	}
	return out
}
