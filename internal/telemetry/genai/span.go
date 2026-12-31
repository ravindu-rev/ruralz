// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package genai

import (
	"log/slog"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/ai/provider"
	"github.com/ravindu-rev/ruralz/internal/ai/usage"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Model is what spans say of an AIModel. The compile of a snapshot makes one
// for each AIModel; it is read-only and safe for concurrent use.
type Model struct {
	candidates []Candidate
	// capture is captureContent: the span of an attempt holds the text of the
	// prompt and of the answer.
	capture bool
	losses  losses
}

// losses count the model calls whose span lacks text that it should show, by the
// emit.AICapture* reason. A nil handle counts nothing.
type losses [emit.NumAICaptureLossReasons]emit.Counter

// NewModel returns what spans say of the AIModel m. account returns the
// AIProvider of a name, which a valid Bundle has for every candidate, and
// incomplete is emit.NodeMetrics.AICaptures.
func NewModel(m *v1alpha1.AIModelSpec, account func(name string) *v1alpha1.AIProviderSpec, incomplete [emit.NumAICaptureLossReasons]emit.Counter) *Model {
	out := &Model{candidates: make([]Candidate, len(m.Candidates)), capture: m.CaptureContent != nil && *m.CaptureContent, losses: incomplete}
	for i, c := range m.Candidates {
		out.candidates[i] = Candidate{
			name: c.Name, account: c.Provider, model: c.Model, provider: providerName(account(c.Provider)),
		}
	}
	return out
}

// Candidate returns the candidate at the position i of the AIModel.
func (m *Model) Candidate(i int) *Candidate { return &m.candidates[i] }

// Candidate is what the span of an attempt says of the candidate it calls.
type Candidate struct {
	// name is that of the candidate, account the metadata.name of its
	// AIProvider, and model the provider's own name of the model.
	name, account, model string
	// provider is the gen_ai.provider.name of the account.
	provider string
}

// Start sets on s, the span of an attempt, what the attempt asks for and of
// whom. f is the Format of its dialect.Call. A request for the list of models
// calls none, and the conventions know no operation of that kind, so its span
// has the names of the Bundle alone.
func (c *Candidate) Start(s emit.Span, f dialect.Format) {
	s.SetAttr(catalog.AttrAICandidate, slog.StringValue(c.name))
	s.SetAttr(catalog.AttrAIProvider, slog.StringValue(c.account))
	if f.Operation == dialect.OpModels {
		return
	}
	s.SetAttr(catalog.AttrGenAIOperation, slog.StringValue(operationName(f)))
	s.SetAttr(catalog.AttrGenAIProvider, slog.StringValue(c.provider))
	s.SetAttr(catalog.AttrGenAIRequestModel, slog.StringValue(c.model))
	if f.Stream {
		s.SetAttr(catalog.AttrGenAIRequestStream, slog.BoolValue(true))
	}
}

// End sets on s, before its own End, what came of the attempt: the tokens of
// its usage record a, and why the answer stopped by o, what the provider said
// of it. o is nil for an attempt that got no answer, because the provider was
// not reached or gave an error status.
//
// A count that the provider did not report is left out, and so is one of the
// Prompt Cache or of reasoning that is zero: zero input or output tokens
// appear only where the provider reported its final usage.
func (c *Candidate) End(s emit.Span, f dialect.Format, a *usage.Attempt, o *dialect.Outcome) {
	if s.SpanID() == ([8]byte{}) || f.Operation == dialect.OpModels {
		// A request that is not sampled has no span to set anything on, and
		// one for the list of models used nothing.
		return
	}
	final := a.Settlement == usage.SettlementReported
	embeds := f.Operation == dialect.OpEmbed
	count := func(key string, n int64, zero bool) {
		if n > 0 || zero {
			s.SetAttr(key, slog.Int64Value(n))
		}
	}
	count(catalog.AttrGenAIUsageInput, a.Usage.AllInput(), final)
	count(catalog.AttrGenAIUsageOutput, a.Usage.Output, final && !embeds)
	count(catalog.AttrGenAIUsageCacheRead, a.Usage.CacheRead, false)
	count(catalog.AttrGenAIUsageCacheWrite, a.Usage.CacheWrite+a.Usage.ExtendedCacheWrite, false)
	count(catalog.AttrGenAIUsageReasoning, a.Usage.Reasoning, false)
	if o != nil && !embeds {
		s.SetAttr(catalog.AttrGenAIFinishReasons, slog.AnyValue([]string{finishReason(o)}))
	}
}

// Request sets on s, the server span of a sampled request, the virtual model
// the request called and the candidates it tried, from the usage records of
// its model calls. A composition can call several virtual models, and then
// only the candidates name them. The calls that a Policy made of its own, for
// a cache embedding or a moderation, are no answer to the request and are left
// out.
func Request(s emit.Span, calls []usage.Record) {
	var (
		model   string
		several bool
		tried   []string
	)
	for i := range calls {
		r := &calls[i]
		if r.AIModel == "" {
			continue
		}
		several = several || model != "" && model != r.AIModel
		model = r.AIModel
		last := ""
		for j := range r.Attempts {
			// Another try at the same candidate is no step of the fallback.
			if name := r.Attempts[j].Candidate; name != last {
				tried, last = append(tried, r.AIModel+"/"+name), name
			}
		}
	}
	if model != "" && !several {
		s.SetAttr(catalog.AttrGenAIRequestModel, slog.StringValue(model))
	}
	if len(tried) > 0 {
		s.SetAttr(catalog.AttrAICandidates, slog.AnyValue(tried))
	}
}

// operationName returns the gen_ai.operation.name of a call: Gemini names its
// own operation there, and every other API that generates text is a chat.
func operationName(f dialect.Format) string {
	switch {
	case f.Operation == dialect.OpEmbed:
		return catalog.GenAIOperationEmbeddings
	case f.API == dialect.APIGemini:
		return catalog.GenAIOperationGenerateContent
	default:
		return catalog.GenAIOperationChat
	}
}

// providerName returns the gen_ai.provider.name of an AIProvider: the one of
// its dialect, since the attribute says whose words the telemetry of a call
// speaks, whoever runs the servers behind baseUrl. Google's products share a
// dialect and are told apart by the host.
func providerName(p *v1alpha1.AIProviderSpec) string {
	if p.Dialect == v1alpha1.AIDialectGemini {
		if u, err := provider.ParseBaseURL(provider.BaseURL(p)); err == nil {
			return googleProvider(u.Hostname())
		}
	}
	return dialectName(p.Dialect)
}

// dialectName returns the gen_ai.provider.name that a dialect stands for,
// whoever serves it.
func dialectName(d v1alpha1.AIDialect) string {
	switch d {
	case v1alpha1.AIDialectOpenAI:
		return catalog.GenAIProviderOpenAI
	case v1alpha1.AIDialectAnthropic:
		return catalog.GenAIProviderAnthropic
	case v1alpha1.AIDialectGemini:
		return catalog.GenAIProviderGoogle
	case v1alpha1.AIDialectBedrock:
		return catalog.GenAIProviderBedrock
	case v1alpha1.AIDialectMistral:
		return catalog.GenAIProviderMistral
	case v1alpha1.AIDialectOllama:
		return catalog.GenAIProviderOllama
	default:
		return string(d)
	}
}

// googleProvider tells the two products of Google that serve the Gemini API
// apart by the service that a host of theirs starts with. Vertex AI has a host
// for each location too, such as europe-west4-aiplatform.googleapis.com.
func googleProvider(host string) string {
	const vertexAI = "aiplatform"
	service, ok := strings.CutSuffix(strings.ToLower(host), ".googleapis.com")
	service, _, _ = strings.Cut(service, ".")
	switch {
	case ok && service == "generativelanguage":
		return catalog.GenAIProviderGemini
	case ok && (service == vertexAI || strings.HasSuffix(service, "-"+vertexAI)):
		return catalog.GenAIProviderVertexAI
	default:
		return catalog.GenAIProviderGoogle
	}
}

// finishReason returns the reason of gen_ai.response.finish_reasons for an
// answer: the word of the conventions where they have one, "error" for an
// answer that broke off, and otherwise the provider's own.
func finishReason(o *dialect.Outcome) string {
	switch o.Stop {
	case dialect.StopEnd, dialect.StopSequence:
		return catalog.GenAIFinishStop
	case dialect.StopLength:
		return catalog.GenAIFinishLength
	case dialect.StopTool:
		return catalog.GenAIFinishToolCall
	case dialect.StopPolicy, dialect.StopGuardrail:
		return catalog.GenAIFinishContentFilter
	case dialect.StopPause:
		if o.Reason != "" {
			return o.Reason
		}
		return catalog.GenAIFinishInterrupted
	case dialect.StopOther:
		if o.Reason != "" {
			return o.Reason
		}
		return dialect.StopOther.String()
	case dialect.StopNone, dialect.StopError:
		return catalog.GenAIFinishError
	default:
		return catalog.GenAIFinishError
	}
}
