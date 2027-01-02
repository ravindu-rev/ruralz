// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package genai

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/ai/usage"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/telemetry/tracing"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// candidateOf returns the one candidate of an AIModel that calls p.
func candidateOf(p *v1alpha1.AIProviderSpec) *Candidate {
	m := &v1alpha1.AIModelSpec{Candidates: []v1alpha1.AIModelCandidate{{Name: "primary", Provider: "account", Model: "vendor-model-1"}}}
	return NewModel(m, func(string) *v1alpha1.AIProviderSpec { return p }, losses{}).Candidate(0)
}

// TestNamesOfThePinnedConventions holds every name of the gen_ai conventions
// that the Node writes to the files of the one commit that the design pins.
func TestNamesOfThePinnedConventions(t *testing.T) {
	if source := string(conventions(t, "SOURCE")); !strings.Contains(source, "\ncommit: "+catalog.GenAICommit+"\n") {
		t.Errorf("GenAICommit is %s, and the vendored files are those of another commit:\n%s", catalog.GenAICommit, source)
	}
	known := attributes(t)

	// Every attribute there is, set as the request path sets it.
	s := newSpan()
	f := dialect.Format{Dialect: v1alpha1.AIDialectOpenAI, API: dialect.APIChat, Operation: dialect.OpGenerate, Stream: true}
	c := candidateOf(&v1alpha1.AIProviderSpec{Dialect: v1alpha1.AIDialectOpenAI})
	c.Start(s, f)
	c.End(s, f, &usage.Attempt{
		Settlement: usage.SettlementReported,
		Usage:      ai.Usage{Input: 1, CacheRead: 1, CacheWrite: 1, ExtendedCacheWrite: 1, Output: 2, Reasoning: 1},
	}, &dialect.Outcome{Stop: dialect.StopEnd})
	want := []string{
		catalog.AttrGenAIOperation, catalog.AttrGenAIProvider, catalog.AttrGenAIRequestModel, catalog.AttrGenAIRequestStream,
		catalog.AttrGenAIFinishReasons, catalog.AttrGenAIUsageInput, catalog.AttrGenAIUsageOutput,
		catalog.AttrGenAIUsageCacheRead, catalog.AttrGenAIUsageCacheWrite, catalog.AttrGenAIUsageReasoning,
	}
	var got []string
	for key, v := range s.attrs {
		if strings.HasPrefix(key, "ruralz.ai.") {
			continue
		}
		got = append(got, key)
		var typ string
		switch v.(type) {
		case string:
			typ = "string"
		case int64:
			typ = "int"
		case bool:
			typ = "boolean"
		case []string:
			typ = "string[]"
		}
		if a, ok := known[key]; !ok || a.typ != typ && (a.typ != "enum" || typ != "string") {
			t.Errorf("%s is set to a %T, and the conventions have %+v of that name", key, v, a)
		}
	}
	slices.Sort(want)
	if slices.Sort(got); !slices.Equal(got, want) {
		t.Errorf("a call sets %q, want %q", got, want)
	}
	for _, key := range []string{catalog.AttrGenAISystemInstructions, catalog.AttrGenAIInputMessages, catalog.AttrGenAIOutputMessages} {
		if known[key].typ != "any" {
			t.Errorf("%s is a %+v in the conventions, want one of any type", key, known[key])
		}
	}

	var schema struct {
		Defs map[string]struct {
			Enum       []string
			Properties struct {
				Type struct{ Const string }
			}
		} `json:"$defs"`
	}
	if err := json.Unmarshal(conventions(t, "gen-ai-output-messages.json"), &schema); err != nil {
		t.Fatalf("gen-ai-output-messages.json: %v", err)
	}
	var parts []string
	for _, d := range schema.Defs {
		parts = append(parts, d.Properties.Type.Const)
	}
	for _, c := range []struct {
		what          string
		ours, defined []string
	}{
		{"operation names", []string{
			catalog.GenAIOperationChat, catalog.GenAIOperationGenerateContent, catalog.GenAIOperationEmbeddings,
		}, known[catalog.AttrGenAIOperation].values},
		{"provider names", []string{
			catalog.GenAIProviderOpenAI, catalog.GenAIProviderAnthropic, catalog.GenAIProviderGemini, catalog.GenAIProviderVertexAI,
			catalog.GenAIProviderGoogle, catalog.GenAIProviderBedrock, catalog.GenAIProviderMistral, catalog.GenAIProviderOllama,
		}, known[catalog.AttrGenAIProvider].values},
		{"finish reasons", []string{
			catalog.GenAIFinishStop, catalog.GenAIFinishLength, catalog.GenAIFinishToolCall, catalog.GenAIFinishContentFilter,
			catalog.GenAIFinishError,
		}, schema.Defs["FinishReason"].Enum},
		{"part types", []string{
			catalog.GenAIPartText, catalog.GenAIPartReasoning, catalog.GenAIPartToolCall, catalog.GenAIPartToolResponse,
			catalog.GenAIPartServerToolCall, catalog.GenAIPartServerToolResponse, catalog.GenAIPartBlob,
		}, parts},
	} {
		for _, v := range c.ours {
			if !slices.Contains(c.defined, v) {
				t.Errorf("%s: %q is none of the conventions, %q", c.what, v, c.defined)
			}
		}
	}
}

// TestMCPNamesOfThePinnedConventions holds the names on the span of an ai.mcp
// Policy to the conventions for MCP at the same commit. The Node adds one method
// to theirs, server/discover, which only MCP 2026-07-28 has.
func TestMCPNamesOfThePinnedConventions(t *testing.T) {
	known, onSpan := attributes(t), strings.Fields(string(conventions(t, "mcp-spans.txt")))
	for _, key := range []string{
		catalog.AttrMCPMethod, catalog.AttrMCPVersion, catalog.AttrMCPTool, catalog.AttrMCPStatus, catalog.AttrErrorType,
		catalog.AttrGenAIOperation,
	} {
		if !slices.Contains(onSpan, key) {
			t.Errorf("%s is no attribute of a span of MCP, which has %q", key, onSpan)
		}
	}
	if a := known[catalog.AttrGenAIOperation]; !slices.Contains(a.values, catalog.GenAIOperationExecuteTool) {
		t.Errorf("%q is no operation of the conventions, which have %q", catalog.GenAIOperationExecuteTool, a.values)
	}
	got, want := catalog.MCPMethods(), append([]string{"server/discover"}, known[catalog.AttrMCPMethod].values...)
	slices.Sort(got)
	if slices.Sort(want); !slices.Equal(got, want) {
		t.Errorf("methods of MCP on a span\n%q\nwant those of the conventions and server/discover\n%q", got, want)
	}
}

// TestStart checks what the span of an attempt says of the call before its
// answer: the operation, whose API it is and the model the provider knows,
// beside the names of the Bundle.
func TestStart(t *testing.T) {
	const (
		generate = dialect.OpGenerate
		embed    = dialect.OpEmbed
	)
	for _, c := range []struct {
		name                string
		f                   dialect.Format
		operation, provider string
	}{
		{"Chat Completions", dialect.Format{Dialect: v1alpha1.AIDialectOpenAI, API: dialect.APIChat, Operation: generate}, "chat", "openai"},
		{"Responses", dialect.Format{Dialect: v1alpha1.AIDialectOpenAI, API: dialect.APIResponses, Operation: generate}, "chat", "openai"},
		{"Anthropic Messages", dialect.Format{Dialect: v1alpha1.AIDialectAnthropic, API: dialect.APIMessages, Operation: generate}, "chat", "anthropic"},
		{"Gemini", dialect.Format{Dialect: v1alpha1.AIDialectGemini, API: dialect.APIGemini, Operation: generate}, "generate_content", "gcp.gemini"},
		{"Bedrock Converse", dialect.Format{Dialect: v1alpha1.AIDialectBedrock, API: dialect.APIConverse, Operation: generate}, "chat", "aws.bedrock"},
		{"Bedrock InvokeModel", dialect.Format{Dialect: v1alpha1.AIDialectBedrock, API: dialect.APIInvoke, Operation: generate}, "chat", "aws.bedrock"},
		{"Mistral", dialect.Format{Dialect: v1alpha1.AIDialectMistral, API: dialect.APIChat, Operation: generate}, "chat", "mistral"},
		{"Ollama", dialect.Format{Dialect: v1alpha1.AIDialectOllama, API: dialect.APIOllama, Operation: generate}, "chat", "ollama"},
		{"embeddings", dialect.Format{Dialect: v1alpha1.AIDialectOpenAI, API: dialect.APIChat, Operation: embed}, "embeddings", "openai"},
		{"Gemini embeddings", dialect.Format{Dialect: v1alpha1.AIDialectGemini, API: dialect.APIGemini, Operation: embed}, "embeddings", "gcp.gemini"},
		{"stream", dialect.Format{Dialect: v1alpha1.AIDialectAnthropic, API: dialect.APIMessages, Operation: generate, Stream: true}, "chat", "anthropic"},
		{"list of models", dialect.Format{Dialect: v1alpha1.AIDialectOpenAI, API: dialect.APIChat, Operation: dialect.OpModels}, "", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			want := map[string]any{"ruralz.ai.candidate": "primary", "ruralz.ai.provider": "account"}
			if c.operation != "" {
				want["gen_ai.operation.name"] = c.operation
				want["gen_ai.provider.name"] = c.provider
				want["gen_ai.request.model"] = "vendor-model-1"
			}
			if c.f.Stream {
				want["gen_ai.request.stream"] = true
			}
			s := newSpan()
			candidateOf(&v1alpha1.AIProviderSpec{Dialect: c.f.Dialect}).Start(s, c.f)
			if !maps.Equal(s.attrs, want) {
				t.Errorf("attributes %v, want %v", s.attrs, want)
			}
		})
	}
}

// TestProviderName checks whose API gen_ai.provider.name says that a provider
// answers with: that of the dialect at any host, and for Google that of the
// product behind the host.
func TestProviderName(t *testing.T) {
	for _, c := range []struct {
		name    string
		dialect v1alpha1.AIDialect
		baseURL string
		want    string
	}{
		{"openai", v1alpha1.AIDialectOpenAI, "", "openai"},
		{"another server that speaks openai", v1alpha1.AIDialectOpenAI, "https://models.example.com/openai", "openai"},
		{"anthropic", v1alpha1.AIDialectAnthropic, "", "anthropic"},
		{"bedrock", v1alpha1.AIDialectBedrock, "", "aws.bedrock"},
		{"mistral", v1alpha1.AIDialectMistral, "", "mistral"},
		{"ollama", v1alpha1.AIDialectOllama, "http://10.0.0.5:11434", "ollama"},
		{"gemini by default", v1alpha1.AIDialectGemini, "", "gcp.gemini"},
		{"gemini by its host", v1alpha1.AIDialectGemini, "https://GenerativeLanguage.googleapis.com", "gcp.gemini"},
		{"vertex", v1alpha1.AIDialectGemini, "https://aiplatform.googleapis.com/v1/projects/p/locations/global/publishers/google", "gcp.vertex_ai"},
		{"vertex in a location", v1alpha1.AIDialectGemini, "https://europe-west4-aiplatform.googleapis.com/v1/projects/p", "gcp.vertex_ai"},
		{"vertex at a regional endpoint", v1alpha1.AIDialectGemini, "https://aiplatform.eu.rep.googleapis.com", "gcp.vertex_ai"},
		{"another host in front of google", v1alpha1.AIDialectGemini, "https://gemini.example.com", "gcp.gen_ai"},
		{"a host that ends in one of google", v1alpha1.AIDialectGemini, "https://aiplatform.googleapis.com.example.com", "gcp.gen_ai"},
		{"another service of google", v1alpha1.AIDialectGemini, "https://storage.googleapis.com", "gcp.gen_ai"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := providerName(&v1alpha1.AIProviderSpec{Dialect: c.dialect, BaseURL: c.baseURL}); got != c.want {
				t.Errorf("providerName(%s at %q) = %q, want %q", c.dialect, c.baseURL, got, c.want)
			}
		})
	}
}

// TestEndUsage checks the token counts on the span of an attempt.
func TestEndUsage(t *testing.T) {
	generate := dialect.Format{Dialect: v1alpha1.AIDialectAnthropic, API: dialect.APIMessages, Operation: dialect.OpGenerate}
	embed := dialect.Format{Dialect: v1alpha1.AIDialectOpenAI, API: dialect.APIChat, Operation: dialect.OpEmbed}
	models := dialect.Format{Dialect: v1alpha1.AIDialectOpenAI, API: dialect.APIChat, Operation: dialect.OpModels}
	for _, c := range []struct {
		name string
		f    dialect.Format
		a    usage.Attempt
		want map[string]any
	}{
		{"every count, cached input among the input", generate, usage.Attempt{
			Settlement: usage.SettlementReported,
			Usage:      ai.Usage{Input: 100, CacheRead: 40, CacheWrite: 5, ExtendedCacheWrite: 7, Output: 30, Reasoning: 12, WebSearches: 2},
		}, map[string]any{
			"gen_ai.usage.input_tokens": int64(152), "gen_ai.usage.output_tokens": int64(30),
			"gen_ai.usage.cache_read.input_tokens": int64(40), "gen_ai.usage.cache_write.input_tokens": int64(12),
			"gen_ai.usage.reasoning.output_tokens": int64(12),
		}},
		{"a final zero", generate, usage.Attempt{
			Settlement: usage.SettlementReported, Usage: ai.Usage{Input: 9},
		}, map[string]any{"gen_ai.usage.input_tokens": int64(9), "gen_ai.usage.output_tokens": int64(0)}},
		{"what an answer that broke off had reported", generate, usage.Attempt{
			Settlement: usage.SettlementInterrupted, Usage: ai.Usage{Input: 9, CacheRead: 1},
		}, map[string]any{"gen_ai.usage.input_tokens": int64(10), "gen_ai.usage.cache_read.input_tokens": int64(1)}},
		{"an answer without usage", generate, usage.Attempt{Settlement: usage.SettlementNoneReported}, map[string]any{}},
		{"an attempt that failed", generate, usage.Attempt{Settlement: usage.SettlementFailed}, map[string]any{}},
		{"embeddings, which have no output", embed, usage.Attempt{
			Settlement: usage.SettlementReported, Usage: ai.Usage{Input: 8},
		}, map[string]any{"gen_ai.usage.input_tokens": int64(8)}},
		{"the list of models", models, usage.Attempt{Settlement: usage.SettlementReported}, map[string]any{}},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newSpan()
			(&Candidate{}).End(s, c.f, &c.a, nil)
			if !maps.Equal(s.attrs, c.want) {
				t.Errorf("attributes %v, want %v", s.attrs, c.want)
			}
		})
	}
}

// TestEndFinishReason checks gen_ai.response.finish_reasons for every reason a
// dialect tells apart: the word of the conventions, the provider's own where
// they have none, and "error" where a reason is missing.
func TestEndFinishReason(t *testing.T) {
	generate := dialect.Format{Dialect: v1alpha1.AIDialectAnthropic, API: dialect.APIMessages, Operation: dialect.OpGenerate}
	for _, c := range []struct {
		name string
		o    *dialect.Outcome
		want string
	}{
		{"end", &dialect.Outcome{Stop: dialect.StopEnd, Reason: "end_turn"}, "stop"},
		{"stop sequence", &dialect.Outcome{Stop: dialect.StopSequence, Reason: "stop_sequence"}, "stop"},
		{"length", &dialect.Outcome{Stop: dialect.StopLength, Reason: "max_tokens"}, "length"},
		{"tool", &dialect.Outcome{Stop: dialect.StopTool, Reason: "tool_use"}, "tool_call"},
		{"content policy", &dialect.Outcome{Stop: dialect.StopPolicy, Reason: "refusal"}, "content_filter"},
		{"guardrail of the request", &dialect.Outcome{Stop: dialect.StopGuardrail, Reason: "guardrail_intervened"}, "content_filter"},
		{"guardrail of the request in InvokeModel", &dialect.Outcome{Stop: dialect.StopGuardrail, Reason: "INTERVENED"}, "content_filter"},
		{"pause", &dialect.Outcome{Stop: dialect.StopPause, Reason: "pause_turn"}, "pause_turn"},
		{"pause without a word", &dialect.Outcome{Stop: dialect.StopPause}, "interrupted"},
		{"another reason", &dialect.Outcome{Stop: dialect.StopOther, Reason: "RECITATION"}, "RECITATION"},
		{"another reason without a word", &dialect.Outcome{Stop: dialect.StopOther}, "other"},
		{"error", &dialect.Outcome{Stop: dialect.StopError, Reason: "failed"}, "error"},
		{"an answer that broke off", &dialect.Outcome{HasContent: true}, "error"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newSpan()
			(&Candidate{}).End(s, generate, &usage.Attempt{Settlement: usage.SettlementNoneReported}, c.o)
			if want := map[string]any{"gen_ai.response.finish_reasons": []string{c.want}}; !reflect.DeepEqual(s.attrs, want) {
				t.Errorf("attributes %v, want %v", s.attrs, want)
			}
		})
	}

	for _, c := range []struct {
		name string
		f    dialect.Format
		o    *dialect.Outcome
	}{
		{"no answer at all", generate, nil},
		{"embeddings, which no model stops", dialect.Format{Dialect: v1alpha1.AIDialectOpenAI, API: dialect.APIChat, Operation: dialect.OpEmbed}, &dialect.Outcome{}},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newSpan()
			(&Candidate{}).End(s, c.f, &usage.Attempt{Settlement: usage.SettlementNoneReported}, c.o)
			if len(s.attrs) != 0 {
				t.Errorf("attributes %v, want none", s.attrs)
			}
		})
	}
}

// TestEndWithoutSpan checks that nothing is made for a request that is not
// sampled.
func TestEndWithoutSpan(t *testing.T) {
	s := &fakeSpan{attrs: map[string]any{}}
	f := dialect.Format{Dialect: v1alpha1.AIDialectOpenAI, API: dialect.APIChat, Operation: dialect.OpGenerate}
	(&Candidate{}).End(s, f, &usage.Attempt{Settlement: usage.SettlementReported, Usage: ai.Usage{Input: 1}}, &dialect.Outcome{Stop: dialect.StopEnd})
	if len(s.attrs) != 0 {
		t.Errorf("attributes %v, want none", s.attrs)
	}
}

// TestRequest checks what the server span says of the model calls of its
// request.
func TestRequest(t *testing.T) {
	tried := func(names ...string) []usage.Attempt {
		var out []usage.Attempt
		for _, n := range names {
			out = append(out, usage.Attempt{Candidate: n})
		}
		return out
	}
	for _, c := range []struct {
		name  string
		calls []usage.Record
		want  map[string]any
	}{
		{"no model call", nil, map[string]any{}},
		{"one candidate", []usage.Record{{AIModel: "support-chat", Attempts: tried("primary")}}, map[string]any{
			"gen_ai.request.model": "support-chat", "ruralz.ai.candidates": []string{"support-chat/primary"},
		}},
		{
			"a fallback after a retry",
			[]usage.Record{{AIModel: "support-chat", Attempts: tried("primary", "primary", "backup")}},
			map[string]any{
				"gen_ai.request.model": "support-chat", "ruralz.ai.candidates": []string{"support-chat/primary", "support-chat/backup"},
			},
		},
		{"an answer from the Semantic Cache", []usage.Record{{AIModel: "support-chat", Cache: usage.CacheHit}}, map[string]any{
			"gen_ai.request.model": "support-chat",
		}},
		{"calls of Policies beside it", []usage.Record{
			{Attempts: tried("")}, {AIModel: "support-chat", Attempts: tried("primary")}, {Attempts: tried("")},
		}, map[string]any{
			"gen_ai.request.model": "support-chat", "ruralz.ai.candidates": []string{"support-chat/primary"},
		}},
		{"calls of Policies alone", []usage.Record{{Attempts: tried("")}}, map[string]any{}},
		{"two steps with one virtual model", []usage.Record{
			{Step: "a", AIModel: "support-chat", Attempts: tried("primary")},
			{Step: "b", AIModel: "support-chat", Attempts: tried("primary")},
		}, map[string]any{
			"gen_ai.request.model": "support-chat", "ruralz.ai.candidates": []string{"support-chat/primary", "support-chat/primary"},
		}},
		{"two steps with two virtual models", []usage.Record{
			{Step: "a", AIModel: "support-chat", Attempts: tried("primary")},
			{Step: "b", AIModel: "summary", Attempts: tried("primary", "backup")},
		}, map[string]any{
			"ruralz.ai.candidates": []string{"support-chat/primary", "summary/primary", "summary/backup"},
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newSpan()
			Request(s, c.calls)
			if !reflect.DeepEqual(s.attrs, c.want) {
				t.Errorf("attributes %v, want %v", s.attrs, c.want)
			}
		})
	}
}

// TestFallbackIsSpansSideBySide drives a request whose first candidate fails
// through the Tracer of a Node, and reads the trace that a collector gets: one
// span for each candidate below the server span, and on that the chain.
func TestFallbackIsSpansSideBySide(t *testing.T) {
	accounts := map[string]*v1alpha1.AIProviderSpec{
		"anthropic-prod": {Dialect: v1alpha1.AIDialectAnthropic},
		"openai-prod":    {Dialect: v1alpha1.AIDialectOpenAI},
	}
	model := NewModel(&v1alpha1.AIModelSpec{Candidates: []v1alpha1.AIModelCandidate{
		{Name: "primary", Provider: "anthropic-prod", Model: "vendor-large"},
		{Name: "backup", Provider: "openai-prod", Model: "vendor-small"},
	}}, func(name string) *v1alpha1.AIProviderSpec { return accounts[name] }, losses{})

	tr, err := tracing.New(tracing.Options{})
	if err != nil {
		t.Fatalf("tracing.New: %v", err)
	}
	mem := tracetest.NewInMemoryExporter()
	tr.SetExporter(mem)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = tr.Shutdown(ctx)
	})
	var d emit.Decision
	tr.Decide(nil, 1, &d)
	ctx, server := tr.StartServer(t.Context(), &d, http.MethodPost, emit.ServerAttrs{Path: "/v1/chat/completions"})

	attempts := []usage.Attempt{
		{Candidate: "primary", Settlement: usage.SettlementFailed},
		{Candidate: "backup", Settlement: usage.SettlementReported, Usage: ai.Usage{Input: 12, Output: 3}},
	}
	formats := []dialect.Format{
		{Dialect: v1alpha1.AIDialectAnthropic, API: dialect.APIMessages, Operation: dialect.OpGenerate, Stream: true},
		{Dialect: v1alpha1.AIDialectOpenAI, API: dialect.APIChat, Operation: dialect.OpGenerate, Stream: true},
	}
	for i, status := range []int{http.StatusServiceUnavailable, http.StatusOK} {
		var o *dialect.Outcome
		if status == http.StatusOK {
			o = &dialect.Outcome{HasContent: true, Ended: true, Stop: dialect.StopEnd}
		}
		_, s := tr.StartUpstream(ctx, catalog.UpstreamSpanName("models"), emit.UpstreamAttrs{Attempt: i + 1, Endpoint: "192.0.2.1:443"})
		model.Candidate(i).Start(s, formats[i])
		model.Candidate(i).End(s, formats[i], &attempts[i], o)
		s.End(status, "", "")
	}
	Request(server, []usage.Record{{AIModel: "support-chat", Attempts: attempts}})
	server.End(http.StatusOK, "", "")
	flush, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := tr.ForceFlush(flush); err != nil {
		t.Fatalf("ForceFlush: %v", err)
	}

	type exported struct {
		name   string
		parent [8]byte
		status codes.Code
		attrs  map[string]any
	}
	var got []exported
	for _, s := range mem.GetSpans() {
		e := exported{name: s.Name, parent: s.Parent.SpanID(), status: s.Status.Code, attrs: map[string]any{}}
		for _, kv := range s.Attributes {
			if k := string(kv.Key); strings.HasPrefix(k, "gen_ai.") || strings.HasPrefix(k, "ruralz.ai.") || k == catalog.AttrAttempt {
				e.attrs[k] = kv.Value.AsInterface()
			}
		}
		got = append(got, e)
	}
	want := []exported{
		{"ruralz.upstream.models", server.SpanID(), codes.Error, map[string]any{
			"ruralz.upstream.attempt": int64(1), "ruralz.ai.candidate": "primary", "ruralz.ai.provider": "anthropic-prod",
			"gen_ai.operation.name": "chat", "gen_ai.provider.name": "anthropic", "gen_ai.request.model": "vendor-large",
			"gen_ai.request.stream": true,
		}},
		{"ruralz.upstream.models", server.SpanID(), codes.Unset, map[string]any{
			"ruralz.upstream.attempt": int64(2), "ruralz.ai.candidate": "backup", "ruralz.ai.provider": "openai-prod",
			"gen_ai.operation.name": "chat", "gen_ai.provider.name": "openai", "gen_ai.request.model": "vendor-small",
			"gen_ai.request.stream": true, "gen_ai.response.finish_reasons": []string{"stop"},
			"gen_ai.usage.input_tokens": int64(12), "gen_ai.usage.output_tokens": int64(3),
		}},
		{"POST", [8]byte{}, codes.Unset, map[string]any{
			"gen_ai.request.model": "support-chat", "ruralz.ai.candidates": []string{"support-chat/primary", "support-chat/backup"},
		}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("trace:\n got %+v\nwant %+v", got, want)
	}
}
