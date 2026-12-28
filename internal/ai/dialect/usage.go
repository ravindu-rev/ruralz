// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// UsageState says how much of the usage of an attempt its provider has
// reported (docs/architecture/06-ai-llm-gateway.md "Settlement").
type UsageState uint8

// The states.
const (
	// UsageNone is that of an answer without any count.
	UsageNone UsageState = iota
	// UsagePartial is that of an answer that has counts and may bring
	// others: an attempt that ends in it lost its final usage.
	UsagePartial
	// UsageFinal is that of an answer whose counts are the final ones.
	UsageFinal
)

// String returns the state in a word.
func (s UsageState) String() string {
	switch s {
	case UsagePartial:
		return "partial"
	case UsageFinal:
		return "final"
	default:
		return "none"
	}
}

// count is one of the numbers a provider reports.
type count uint8

const (
	// countInput is the input as the API counts it: with or without the
	// tokens read from the Prompt Cache and written to it.
	countInput count = iota
	countCached
	countWritten
	// countWrittenShort and countWrittenLong split countWritten by the two
	// lifetimes of the Prompt Cache.
	countWrittenShort
	countWrittenLong
	// countToolInput is input Gemini counts apart: what its own tools gave
	// the model.
	countToolInput
	countOutput
	// countReasoning is a part of countOutput, but for Gemini, which counts
	// it apart.
	countReasoning
	countSearches
	countFetches

	counts
)

// report holds the latest value of every count of one answer. Which event
// brought a value does not matter
// (docs/architecture/06-ai-llm-gateway.md "Streaming final-usage chunk").
type report struct {
	value [counts]int64
	known [counts]bool
}

// set keeps v as the latest value of c, within 0 and the largest count that
// ai.Usage holds.
func (r *report) set(c count, v int64) {
	r.value[c], r.known[c] = min(max(v, 0), jsonval.MaxSafeInteger), true
}

// read keeps the integer at p, if there is one.
func (r *report) read(x *jsonval.Index, c count, p jsonval.Pos) {
	if v, ok := x.Int(p); ok {
		r.set(c, v)
	}
}

// any reports whether the answer has any count.
func (r *report) any() bool { return r.known != [counts]bool{} }

// add adds up one count over several reports.
func (r *report) add(v report) {
	for c := range counts {
		if v.known[c] {
			r.set(c, r.value[c]+v.value[c])
		}
	}
}

// writes splits the tokens written to the Prompt Cache by lifetime. Where
// the split is missing, or is older than the total, the rest counts at the
// longer lifetime if long says that the request asks for no other.
func (r *report) writes(long bool) (short, extended int64) {
	total := r.value[countWritten]
	if !r.known[countWritten] {
		return r.value[countWrittenShort], r.value[countWrittenLong]
	}
	extended = min(r.value[countWrittenLong], total)
	short = min(r.value[countWrittenShort], total-extended)
	rest := total - short - extended
	if long || extended > 0 && short == 0 {
		return short, extended + rest
	}
	return short + rest, extended
}

// usage returns the counts of an answer of API a in the terms of ai.Usage.
func (r *report) usage(a API, long bool) ai.Usage {
	u := ai.Usage{
		Input: r.value[countInput], CacheRead: r.value[countCached],
		Output:      r.value[countOutput],
		WebSearches: r.value[countSearches], WebFetches: r.value[countFetches],
	}
	u.CacheWrite, u.ExtendedCacheWrite = r.writes(long)
	if a != APIMessages && a != APIConverse {
		// The others count what the Prompt Cache read and wrote as input too.
		u.Input = max(u.Input-u.CacheRead-u.CacheWrite-u.ExtendedCacheWrite, 0)
	}
	u.Input = min(u.Input+r.value[countToolInput], jsonval.MaxSafeInteger)
	if a == APIGemini {
		u.Output = min(u.Output+r.value[countReasoning], jsonval.MaxSafeInteger)
	}
	u.Reasoning = min(r.value[countReasoning], u.Output)
	return u
}

// chatUsage reads the usage of Chat Completions at p. Cached tokens and
// tokens written to the cache are both part of prompt_tokens
// (https://developers.openai.com/api/docs/guides/prompt-caching).
func (r *report) chatUsage(x *jsonval.Index, p jsonval.Pos) {
	r.read(x, countInput, x.Get(p, "prompt_tokens"))
	r.read(x, countOutput, x.Get(p, "completion_tokens"))
	details := x.Get(p, "prompt_tokens_details")
	r.read(x, countCached, x.Get(details, "cached_tokens"))
	r.read(x, countWritten, x.Get(details, "cache_write_tokens"))
	r.read(x, countReasoning, x.Get(p, "completion_tokens_details", "reasoning_tokens"))
}

// responsesUsage reads the usage of the Responses API at p
// (https://github.com/openai/openai-python/blob/main/src/openai/types/responses/response_usage.py).
func (r *report) responsesUsage(x *jsonval.Index, p jsonval.Pos) {
	r.read(x, countInput, x.Get(p, "input_tokens"))
	r.read(x, countOutput, x.Get(p, "output_tokens"))
	details := x.Get(p, "input_tokens_details")
	r.read(x, countCached, x.Get(details, "cached_tokens"))
	r.read(x, countWritten, x.Get(details, "cache_write_tokens"))
	split := x.Get(details, "cache_write_tokens_details")
	r.read(x, countWrittenShort, x.Get(split, "ttl_30m_tokens"))
	r.read(x, countWrittenLong, x.Get(split, "ttl_12h_tokens"))
	r.read(x, countReasoning, x.Get(p, "output_tokens_details", "reasoning_tokens"))
}

// responsesTools reads the tool_usage of a Responses answer at p, which
// counts the searches that are billed
// (https://github.com/openai/openai-python/blob/main/src/openai/types/responses/response.py).
func (r *report) responsesTools(x *jsonval.Index, p jsonval.Pos) {
	r.read(x, countSearches, x.Get(p, "web_search", "num_requests"))
}

// messagesUsage reads the usage of Anthropic Messages at p. Its
// input_tokens are those after the last cache breakpoint only
// (https://platform.claude.com/docs/en/build-with-claude/prompt-caching).
// Where iterations lists the calls behind one answer, as it does for a
// compaction or a fallback on the side of the provider, the counts beside
// it leave some of them out, and the sum is what the answer cost.
func (r *report) messagesUsage(x *jsonval.Index, p jsonval.Pos) {
	r.messagesCounts(x, p)
	tools := x.Get(p, "server_tool_use")
	r.read(x, countSearches, x.Get(tools, "web_search_requests"))
	r.read(x, countFetches, x.Get(tools, "web_fetch_requests"))
	var sum report
	for _, e := range x.Elements(x.Get(p, "iterations")) {
		var one report
		one.messagesCounts(x, e)
		sum.add(one)
	}
	for c, known := range sum.known {
		if known {
			r.set(count(c), sum.value[c])
		}
	}
}

func (r *report) messagesCounts(x *jsonval.Index, p jsonval.Pos) {
	r.read(x, countInput, x.Get(p, "input_tokens"))
	r.read(x, countCached, x.Get(p, "cache_read_input_tokens"))
	r.read(x, countWritten, x.Get(p, "cache_creation_input_tokens"))
	split := x.Get(p, "cache_creation")
	r.read(x, countWrittenShort, x.Get(split, "ephemeral_5m_input_tokens"))
	r.read(x, countWrittenLong, x.Get(split, "ephemeral_1h_input_tokens"))
	r.read(x, countOutput, x.Get(p, "output_tokens"))
	r.read(x, countReasoning, x.Get(p, "output_tokens_details", "thinking_tokens"))
}

// geminiUsage reads usageMetadata at p. Its prompt includes the cached
// tokens; the input of tools and the thoughts are counted apart
// (https://ai.google.dev/api/generate-content#UsageMetadata).
func (r *report) geminiUsage(x *jsonval.Index, p jsonval.Pos) {
	r.read(x, countInput, x.Get(p, "promptTokenCount"))
	r.read(x, countCached, x.Get(p, "cachedContentTokenCount"))
	r.read(x, countToolInput, x.Get(p, "toolUsePromptTokenCount"))
	r.read(x, countOutput, x.Get(p, "candidatesTokenCount"))
	r.read(x, countReasoning, x.Get(p, "thoughtsTokenCount"))
}

// converseUsage reads the usage of Bedrock Converse at p. Its inputTokens
// leave out what the cache read and wrote
// (https://docs.aws.amazon.com/bedrock/latest/userguide/prompt-caching.html).
func (r *report) converseUsage(x *jsonval.Index, p jsonval.Pos) {
	r.read(x, countInput, x.Get(p, "inputTokens"))
	r.read(x, countOutput, x.Get(p, "outputTokens"))
	r.read(x, countCached, x.Get(p, "cacheReadInputTokens"))
	r.read(x, countWritten, x.Get(p, "cacheWriteInputTokens"))
	details := x.Get(p, "cacheDetails")
	if x.Len(details) == 0 {
		return
	}
	var short, long report
	short.set(countWritten, 0)
	long.set(countWritten, 0)
	for _, e := range x.Elements(details) {
		var one report
		one.read(x, countWritten, x.Get(e, "inputTokens"))
		if x.Is(x.Get(e, "ttl"), "1h") {
			long.add(one)
		} else {
			short.add(one)
		}
	}
	r.set(countWrittenShort, short.value[countWritten])
	r.set(countWrittenLong, long.value[countWritten])
}

// ollamaUsage reads the counts in the last object of an Ollama answer. The
// cached tokens are part of the prompt's
// (https://github.com/ollama/ollama/blob/main/api/types.go).
func (r *report) ollamaUsage(x *jsonval.Index, p jsonval.Pos) {
	r.read(x, countInput, x.Get(p, "prompt_eval_count"))
	r.read(x, countCached, x.Get(p, "prompt_eval_cached_count"))
	r.read(x, countOutput, x.Get(p, "eval_count"))
}
