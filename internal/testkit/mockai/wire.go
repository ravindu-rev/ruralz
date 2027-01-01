// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package mockai

import (
	"fmt"
	"slices"

	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// wire is the API whose form a call has.
type wire int

const (
	// The zero wire is a call of no endpoint the dialect has.
	_ wire = iota
	// wireChat is Chat Completions of openai and mistral, the /v1/ surface of
	// ollama and what goes with it: embeddings, moderations, the model list.
	wireChat
	// wireResponses is Responses of openai, and the count endpoint of the same
	// shape that mistral has too.
	wireResponses
	// wireMessages is the Messages API of anthropic.
	wireMessages
	// wireGemini is the API of gemini.
	wireGemini
	// wireConverse is Converse of bedrock, and wireInvoke InvokeModel for a Claude
	// model.
	wireConverse
	wireInvoke
	// wireOllama is the /api/ surface of ollama.
	wireOllama
)

// String names w as docs/architecture/06-ai-llm-gateway.md "Native APIs,
// caps and events" does.
func (w wire) String() string {
	switch w {
	case wireChat:
		return "Chat Completions"
	case wireResponses:
		return "Responses"
	case wireMessages:
		return "Anthropic Messages"
	case wireGemini:
		return "Gemini"
	case wireConverse:
		return "Bedrock Converse"
	case wireInvoke:
		return "Bedrock InvokeModel"
	case wireOllama:
		return "Ollama"
	default:
		return "no API"
	}
}

// inPath reports whether the path of a call of w that generates names its model and says
// whether it asks for a stream.
func (w wire) inPath() bool { return w == wireGemini || w == wireConverse || w == wireInvoke }

// generating returns the APIs in which the dialect d generates.
func generating(d v1alpha1.AIDialect) []wire {
	switch d {
	case v1alpha1.AIDialectOpenAI:
		return []wire{wireChat, wireResponses}
	case v1alpha1.AIDialectAnthropic:
		return []wire{wireMessages}
	case v1alpha1.AIDialectGemini:
		return []wire{wireGemini}
	case v1alpha1.AIDialectBedrock:
		return []wire{wireConverse, wireInvoke}
	case v1alpha1.AIDialectMistral:
		return []wire{wireChat}
	case v1alpha1.AIDialectOllama:
		return []wire{wireOllama, wireChat}
	default:
		return nil
	}
}

// ability says what an API documents a form for.
type ability struct {
	// stops are the names of the reasons to stop, tools the one of an answer
	// that ends with tool calls.
	stops map[Stop]string
	tools string
	// The members of an Answer that not every API has a place for.
	thinking, container, refusal, audio, toolUsePrompt, preamble, join bool
	// The counts of a Usage that not every API reports.
	cacheRead, cacheWrite, reasoning, searches, fetches bool
	// usageAt are the places of the usage beside UsageLast.
	usageAt []UsageAt
}

// abilities returns what the API w of the dialect d documents. A stream may
// document less than a whole answer.
func abilities(d v1alpha1.AIDialect, w wire, stream bool) ability {
	switch w {
	case wireResponses:
		// https://github.com/openai/openai-python/blob/main/src/openai/types/responses/response.py
		return ability{
			stops:    map[Stop]string{StopEnd: "completed", StopLength: "max_output_tokens", StopRefused: "content_filter", StopFailed: "server_error"},
			tools:    "completed",
			thinking: true, container: true, refusal: true,
			cacheRead: true, cacheWrite: true, reasoning: true, searches: true,
			usageAt: []UsageAt{UsageNever},
		}
	case wireMessages:
		// https://github.com/anthropics/anthropic-sdk-python/blob/main/src/anthropic/types/stop_reason.py
		return ability{
			stops: map[Stop]string{
				StopEnd: "end_turn", StopLength: "max_tokens", StopRefused: "refusal",
				StopContext: "model_context_window_exceeded",
			},
			tools:    "tool_use",
			thinking: true, container: true, preamble: true,
			cacheRead: true, cacheWrite: true, reasoning: true, searches: true, fetches: true,
			usageAt: []UsageAt{UsageEvery},
		}
	case wireGemini:
		// https://ai.google.dev/api/generate-content#FinishReason
		return ability{
			stops:    map[Stop]string{StopEnd: "STOP", StopLength: "MAX_TOKENS", StopRefused: "SAFETY", StopBlocked: "PROHIBITED_CONTENT"},
			tools:    "STOP",
			thinking: true, toolUsePrompt: true, preamble: true, join: true,
			cacheRead: true, reasoning: true,
			usageAt: []UsageAt{UsageEvery, UsageNever},
		}
	case wireConverse:
		// https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_MessageStopEvent.html
		return ability{
			stops: map[Stop]string{
				StopEnd: "end_turn", StopLength: "max_tokens", StopRefused: "content_filtered",
				StopGuardrail: "guardrail_intervened", StopContext: "model_context_window_exceeded",
			},
			tools:     "tool_use",
			thinking:  true,
			cacheRead: true, cacheWrite: true,
			usageAt: []UsageAt{UsageNever},
		}
	case wireInvoke:
		// https://docs.aws.amazon.com/bedrock/latest/userguide/model-parameters-anthropic-claude-messages-request-response.html:
		// a message of anthropic, without its server tools. The model does not know of
		// a guardrail, whose action stands beside the message.
		return ability{
			stops: map[Stop]string{
				StopEnd: "end_turn", StopLength: "max_tokens", StopRefused: "refusal",
				StopGuardrail: "end_turn", StopContext: "model_context_window_exceeded",
			},
			tools:    "tool_use",
			thinking: true, preamble: true,
			cacheRead: true, cacheWrite: true, reasoning: true,
			usageAt: []UsageAt{UsageEvery, UsageNever},
		}
	case wireOllama:
		// https://docs.ollama.com/api/chat
		return ability{
			stops:    map[Stop]string{StopEnd: "stop", StopLength: "length"},
			tools:    "stop",
			thinking: true, join: true,
			cacheRead: true,
			usageAt:   []UsageAt{UsageNever},
		}
	case wireChat:
	default:
		return ability{}
	}
	switch d {
	case v1alpha1.AIDialectMistral:
		// https://docs.mistral.ai/openapi.yaml: model_length is no
		// finish_reason of a stream.
		a := ability{
			stops:    map[Stop]string{StopEnd: "stop", StopLength: "length", StopContext: "model_length", StopFailed: "error"},
			tools:    "tool_calls",
			thinking: true, join: true,
			cacheRead: true,
			usageAt:   []UsageAt{UsageAfter, UsageNever},
		}
		if stream {
			delete(a.stops, StopContext)
		}
		return a
	case v1alpha1.AIDialectOllama:
		// https://docs.ollama.com/api/openai-compatibility
		return ability{
			stops:    map[Stop]string{StopEnd: "stop", StopLength: "length"},
			tools:    "tool_calls",
			thinking: true, join: true,
			cacheRead: true,
			usageAt:   []UsageAt{UsageNever},
		}
	default:
		// https://github.com/openai/openai-python/blob/main/src/openai/types/chat/chat_completion.py
		return ability{
			stops:   map[Stop]string{StopEnd: "stop", StopLength: "length", StopRefused: "content_filter"},
			tools:   "tool_calls",
			refusal: true, audio: true, join: true,
			cacheRead: true, cacheWrite: true, reasoning: true,
			usageAt: []UsageAt{UsageNever},
		}
	}
}

// check refuses what the API cannot express of a.
func (b *ability) check(a *Answer) error {
	u := a.usage(0, 0)
	for _, m := range []struct {
		name     string
		set, has bool
	}{
		{"Thinking", len(a.Thinking) > 0, b.thinking},
		{"Container", a.Container, b.container},
		{"Refusal", len(a.Refusal) > 0, b.refusal},
		{"Audio", len(a.Audio) > 0, b.audio},
		{"ToolUsePrompt", a.ToolUsePrompt != 0, b.toolUsePrompt},
		{"Preamble", a.Preamble != 0, b.preamble},
		{"Join", a.Join, b.join},
		{"Usage.CacheRead", u.CacheRead != 0, b.cacheRead},
		{"Usage.CacheWrite", u.CacheWrite != 0 || u.ExtendedCacheWrite != 0, b.cacheWrite},
		{"Usage.Reasoning", u.Reasoning != 0, b.reasoning},
		{"Usage.WebSearches", u.WebSearches != 0, b.searches},
		{"Usage.WebFetches", u.WebFetches != 0, b.fetches},
		{fmt.Sprintf("UsageAt %q", a.UsageAt), a.UsageAt != UsageLast, slices.Contains(b.usageAt, a.UsageAt)},
	} {
		if m.set && !m.has {
			return fmt.Errorf("the API has no %s", m.name)
		}
	}
	if _, ok := b.stops[a.Stop]; !ok {
		return fmt.Errorf("the API has no reason to stop for %q", a.Stop)
	}
	return nil
}

// reason returns the name under which the API says why a ends.
func (b *ability) reason(a *Answer) string {
	switch {
	case a.Reason != "":
		return a.Reason
	case a.Stop == StopEnd && len(a.ToolCalls) > 0:
		return b.tools
	default:
		return b.stops[a.Stop]
	}
}
