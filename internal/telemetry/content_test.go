// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package telemetry

import (
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	commonpb "go.opentelemetry.io/proto/otlp/common/v1"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/ai/usage"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/telemetry/genai"
	"github.com/ravindu-rev/ruralz/internal/testkit/canary"
	"github.com/ravindu-rev/ruralz/internal/testkit/otlpsink"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// captureBudget is a genai.Budget with room for everything.
type captureBudget struct{ held, calls atomic.Int64 }

func (b *captureBudget) ReserveCapture(n int64, _ emit.Stripe) error {
	b.calls.Add(1)
	b.held.Add(n)
	return nil
}

func (b *captureBudget) ReleaseCapture(n int64, _ emit.Stripe) { b.held.Add(-n) }

// The words of a model call that only the span of its attempt may hold, and what
// no signal may: the name of the credential, and the path of the provider's URL,
// where some providers have an account's name.
const (
	systemWord = "canary-system-4f1d"
	promptWord = "canary-prompt-7c2e"
	answerWord = "canary-answer-91ab"
	keyWord    = "canary-key-55d0"
	account    = "canary-account-0e8c"
)

// chatCall is a streamed chat of the AIModel support-chat, recorded at the places
// that package genai names: its first candidate fails for its credential, and the
// second one answers. It returns the ID of the span of the attempt that answered.
func chatCall(t *testing.T, r *Runtime, b genai.Budget, ratio float64) [8]byte {
	t.Helper()
	plan, err := r.Meter().Admit(fixedShape())
	if err != nil {
		t.Fatal(err)
	}
	r.Meter().Bind(plan)
	yes := true
	model := genai.NewModel(&v1alpha1.AIModelSpec{
		CaptureContent: &yes,
		Candidates: []v1alpha1.AIModelCandidate{
			{Name: "primary", Provider: "openai-prod", Model: "gpt-4.1-mini"},
			{Name: "backup", Provider: "openai-backup", Model: "gpt-4.1"},
		},
	}, func(string) *v1alpha1.AIProviderSpec {
		return &v1alpha1.AIProviderSpec{
			Dialect: v1alpha1.AIDialectOpenAI, BaseURL: "https://llm.example.com/" + account + "/v1",
			Credentials: &v1alpha1.AICredentials{APIKey: &v1alpha1.SecretValue{SecretRef: v1alpha1.SecretRef{Provider: "env", Name: keyWord}}},
		}
	}, r.Meter().Node().AICaptures)
	req, err := dialect.Decode(v1alpha1.AIDialectOpenAI, dialect.Input{Method: http.MethodPost, Path: "/v1/chat/completions", Body: []byte(
		`{"model":"support-chat","stream":true,"messages":[{"role":"system","content":"` + systemWord + `"},` +
			`{"role":"user","content":[{"type":"text","text":"` + promptWord + `"},{"type":"file","file":{"file_id":"file-` + account + `"}}]}]}`)}, dialect.Options{})
	if err != nil {
		t.Fatal(err)
	}

	tr := r.Tracer()
	var d emit.Decision
	tr.Decide(nil, ratio, &d)
	ctx, server := tr.StartServer(t.Context(), &d, http.MethodPost, emit.ServerAttrs{Listener: "http", Scheme: "http", Host: "ai.example.com", Path: "/v1/chat/completions"})
	calls := []usage.Record{{AIModel: "support-chat", Attempts: []usage.Attempt{
		{Candidate: "primary", Provider: "openai-prod", Model: "gpt-4.1-mini", Settlement: usage.SettlementFailed},
		{Candidate: "backup", Provider: "openai-backup", Model: "gpt-4.1", Settlement: usage.SettlementReported, Usage: ai.Usage{Input: 12, Output: 5}},
	}}}
	handles := plan.AIModel("users", "support-chat")

	_, failed := tr.StartUpstream(ctx, catalog.UpstreamSpanName("support-chat"), emit.UpstreamAttrs{Attempt: 1})
	rec := model.Record(failed, b, 0, req)
	defer rec.Drop()
	model.Candidate(0).Start(failed, req.Format())
	model.Candidate(0).End(failed, req.Format(), &calls[0].Attempts[0], nil)
	failed.End(http.StatusUnauthorized, "RZ-AI-004", "")
	handles.Fallback(0, 0, 1, emit.AIErrorCredential)

	_, answers := tr.StartUpstream(ctx, catalog.UpstreamSpanName("support-chat"), emit.UpstreamAttrs{Attempt: 2})
	rec.Follow(answers)
	model.Candidate(1).Start(answers, req.Format())
	for _, word := range []string{answerWord, " is", " it"} {
		rec.Sent(dialect.FramingSSE, []byte(`data: {"choices":[{"index":0,"delta":{"content":"`+word+`"}}]}`+"\n\n"), false)
	}
	model.Candidate(1).End(answers, req.Format(), &calls[0].Attempts[1], &dialect.Outcome{})
	answers.End(http.StatusOK, "", "")
	rec.Attach()

	genai.Request(server, calls)
	server.End(http.StatusOK, "", "")
	for i := range calls[0].Attempts {
		handles.Candidates[i].Settle(0, 0, &calls[0].Attempts[i])
	}
	r.Logger("ai").Warn("a provider refused its credential", "aimodel", "support-chat", "candidate", "primary")
	access := r.AccessLog().Acquire()
	access.Start, access.Method, access.Path, access.Status, access.Route = r.clk.Now(), http.MethodPost, "/v1/chat/completions", http.StatusOK, "users"
	access.TraceID, access.Sampled, access.AI = d.TraceID, d.Sampled, calls
	r.AccessLog().Submit(access)
	return answers.SpanID()
}

// decoded returns an attribute value as encoding/json decodes the JSON of it.
func decoded(t *testing.T, v *commonpb.AnyValue) any {
	t.Helper()
	switch x := v.GetValue().(type) {
	case *commonpb.AnyValue_StringValue:
		return x.StringValue
	case *commonpb.AnyValue_ArrayValue:
		out := []any{}
		for _, e := range x.ArrayValue.GetValues() {
			out = append(out, decoded(t, e))
		}
		return out
	case *commonpb.AnyValue_KvlistValue:
		out := map[string]any{}
		for _, kv := range x.KvlistValue.GetValues() {
			out[kv.GetKey()] = decoded(t, kv.GetValue())
		}
		return out
	default:
		t.Fatalf("a %T in a message", x)
		return nil
	}
}

// logged checks standard output: the process log and the access log say of the
// call what they say of every one, and no word of its text.
func logged(t *testing.T, out *syncBuffer) {
	t.Helper()
	var process, access bool
	for _, line := range out.lines(t) {
		process = process || line["aimodel"] == "support-chat"
		access = access || line["ai"] != nil
	}
	if !process || !access {
		t.Errorf("standard output has the process log %v and the access log %v, want both", process, access)
	}
	out.mu.Lock()
	defer out.mu.Unlock()
	noWords(t, "standard output", out.b.Bytes())
}

// noWords fails for each word of a model call that text has.
func noWords(t *testing.T, where string, text []byte) {
	t.Helper()
	for _, word := range []string{systemWord, promptWord, answerWord, keyWord, account} {
		for _, f := range (canary.Canary{Name: word, Value: word}).Scan(where, text) {
			t.Error(f)
		}
	}
}

// TestContentExport: the text of a model call reaches the collector on the span
// of the attempt that answered, in the structure of the gen_ai conventions, and
// is given back then. Nothing else that the Node writes about the request has a
// word of it: no other span or attribute, no metric, neither log, on OTLP, on
// standard output and in /metrics.
func TestContentExport(t *testing.T) {
	sink := startSink(t, otlpsink.Config{})
	r, out := newRuntime(t, nil)
	applyEndpoint(t, r, cleartext(sink), nil)
	var b captureBudget
	id := chatCall(t, r, &b, 1)
	if b.held.Load() == 0 {
		t.Error("nothing is reserved for a text that waits for its export")
	}
	ctx := waitCtx(t)
	if err := r.Tracer().ForceFlush(ctx); err != nil {
		t.Fatal(err)
	}
	if n := b.held.Load(); n != 0 {
		t.Errorf("%d bytes are reserved after the export", n)
	}
	flushLogs(t, r)
	if err := r.pipe.lp.ForceFlush(ctx); err != nil {
		t.Fatal(err)
	}
	if err := r.pipe.push.pushNow(ctx); err != nil {
		t.Fatal(err)
	}

	content := map[string]string{
		catalog.AttrGenAIInputMessages: `[{"role":"system","parts":[{"type":"text","content":"` + systemWord + `"}]},` +
			`{"role":"user","parts":[{"type":"text","content":"` + promptWord + `"},{"type":"openai.file"}]}]`,
		catalog.AttrGenAIOutputMessages: `[{"role":"assistant","parts":[{"type":"text","content":"` + answerWord + ` is it"}]}]`,
	}
	spans := sink.Spans()
	if len(spans) != 3 {
		t.Fatalf("%d spans arrived, want 3", len(spans))
	}
	found := 0
	for _, s := range spans {
		var rest strings.Builder
		rest.WriteString(s.Name())
		for _, a := range s.Proto.GetAttributes() {
			want, ok := content[a.GetKey()]
			if !ok || [8]byte(s.Proto.GetSpanId()) != id {
				rest.WriteString("\n" + a.GetKey() + "=" + otlpsink.ValueString(a.GetValue()))
				continue
			}
			found++
			var v any
			if err := json.Unmarshal([]byte(want), &v); err != nil {
				t.Fatal(err)
			}
			if got := decoded(t, a.GetValue()); !reflect.DeepEqual(got, v) {
				t.Errorf("%s = %v, want %v", a.GetKey(), got, v)
			}
		}
		noWords(t, "a span", []byte(rest.String()))
	}
	if found != len(content) {
		t.Errorf("the span of the answer has %d texts, want %d", found, len(content))
	}

	signals := map[otlpsink.Signal]int{}
	for _, req := range sink.Requests() {
		if req.Traces == nil {
			signals[req.Signal]++
			noWords(t, req.Signal.String(), req.Raw)
		}
	}
	if len(signals) != 2 {
		t.Errorf("exports by signal: %v, want logs and metrics", signals)
	}
	logged(t, out)
	metrics, _ := scrapeText(t, r, "")
	noWords(t, "/metrics", []byte(metrics))
	if !strings.Contains(metrics, catalog.AITokensTotal+`{`) {
		t.Error("/metrics says nothing of the call")
	}
}

// TestContentNotRecorded: where no span takes the text to a collector, nobody
// reads it and nothing is reserved for it.
func TestContentNotRecorded(t *testing.T) {
	sink := startSink(t, otlpsink.Config{})
	for _, c := range []struct {
		name  string
		ratio float64
		tel   *v1alpha1.Telemetry
	}{
		{"a request that is not sampled", 0, cleartext(sink)},
		{"a Node without a collector", 1, &v1alpha1.Telemetry{}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, out := newRuntime(t, nil)
			applyEndpoint(t, r, c.tel, nil)
			var b captureBudget
			chatCall(t, r, &b, c.ratio)
			if n := b.calls.Load(); n != 0 {
				t.Errorf("%d reservations", n)
			}
			flushLogs(t, r)
			logged(t, out)
		})
	}
}
