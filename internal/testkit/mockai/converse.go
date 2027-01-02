// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package mockai

import (
	"maps"
	"slices"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/ai"
)

// Converse of bedrock: the events of
// https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_ConverseStreamOutput.html
// and the answer of
// https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_Converse.html

// latencyMs is the latency every answer reports: no clock is read.
const latencyMs = 42

// converseUsage is a usage in the members of TokenUsage, whose inputTokens
// are those the Prompt Cache neither gave nor took
// (https://docs.aws.amazon.com/bedrock/latest/userguide/prompt-caching.html).
// cacheDetails lists the longer lifetime first
// (https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_CacheDetail.html).
func converseUsage(u ai.Usage) object {
	details := []object{}
	if u.ExtendedCacheWrite > 0 {
		details = append(details, object{{"ttl", "1h"}, {"inputTokens", u.ExtendedCacheWrite}})
	}
	if u.CacheWrite > 0 {
		details = append(details, object{{"ttl", "5m"}, {"inputTokens", u.CacheWrite}})
	}
	return object{
		{"inputTokens", u.Input},
		{"outputTokens", u.Output},
		{"totalTokens", u.Tokens()},
		{"cacheReadInputTokens", u.CacheRead},
		{"cacheWriteInputTokens", u.CacheWrite + u.ExtendedCacheWrite},
		{"cacheDetails", details},
	}
}

// readGuardrail reads the guardrail that the body of a call names, whose members take the
// values of
// https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_GuardrailConfiguration.html
// and, in a stream, of
// https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_GuardrailStreamConfiguration.html
func (q *request) readGuardrail(doc map[string]any) *refusal {
	config, ok := doc["guardrailConfig"].(map[string]any)
	if !ok && doc["guardrailConfig"] != nil {
		return refuse(Invalid, "guardrailConfig: an object is required")
	}
	identifier, version := guardrailNames()
	takes := map[string]func(string) bool{
		"guardrailIdentifier": identifier, "guardrailVersion": version, "trace": oneOf("enabled", "disabled", "enabled_full"),
	}
	if q.stream {
		takes["streamProcessingMode"] = oneOf("sync", "async")
	}
	said := map[string]string{}
	for _, name := range slices.Sorted(maps.Keys(takes)) {
		if config[name] == nil {
			continue
		}
		v, ok := config[name].(string)
		if !ok || !takes[name](v) {
			return refuse(Invalid, "guardrailConfig.%s: the member does not take %v", name, config[name])
		}
		said[name] = v
	}
	return q.guard(said["guardrailIdentifier"], said["guardrailVersion"], strings.HasPrefix(said["trace"], "enabled"))
}

// converseTrace is the trace of the guardrail that the call names, for one that asks for it
// (https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_GuardrailTraceAssessment.html).
// It repeats what the model wrote.
func (e *encoder) converseTrace() member {
	return member{"trace", where(e.q.traced, object{{"guardrail", object{
		{"modelOutput", []string{strings.Join(e.a.Text, "")}},
		{"inputAssessment", object{{e.q.guardrail, assessment()}}},
		{"outputAssessments", object{{e.q.guardrail, []object{assessment()}}}},
	}}})}
}

// converseStream encodes an AWS event stream.
func (e *encoder) converseStream() {
	frame := func(kind string, o object) []byte { return eventOf(kind, e.json(o)) }
	e.opening(frame("messageStart", object{{"role", "assistant"}}))
	for i, b := range e.blocks() {
		index := member{"contentBlockIndex", i}
		change := func(d object) []byte { return frame("contentBlockDelta", object{index, {"delta", d}}) }
		switch b.kind {
		case "thinking":
			for _, t := range e.a.Thinking {
				e.piece(change(object{{"reasoningContent", object{{"text", t}}}}))
			}
			e.content(change(object{{"reasoningContent", object{{"signature", e.signature()}}}}))
		case "tool_use":
			// Only a tool use announces its block.
			e.opening(frame("contentBlockStart", object{index, {"start", object{
				{"toolUse", object{{"toolUseId", e.mint("tooluse_")}, {"name", b.call.Name}}},
			}}}))
			for _, a := range b.call.Arguments {
				e.piece(change(object{{"toolUse", object{{"input", a}}}}))
			}
		default:
			for _, t := range e.a.Text {
				e.piece(change(object{{"text", t}}))
			}
		}
		e.opening(frame("contentBlockStop", object{index}))
	}
	e.ending(frame("messageStop", object{{"stopReason", e.can.reason(e.a)}}), false)
	if e.reported() {
		e.ending(frame("metadata", object{
			{"usage", converseUsage(e.use)}, {"metrics", object{{"latencyMs", latencyMs}}}, e.converseTrace(),
		}), true)
	}
}

// converseDocument encodes an answer that is no stream.
func (e *encoder) converseDocument() object {
	content := []object{}
	for _, b := range e.blocks() {
		switch b.kind {
		case "thinking":
			content = append(content, object{{"reasoningContent", object{{"reasoningText", object{
				{"text", strings.Join(e.a.Thinking, "")}, {"signature", e.signature()},
			}}}}})
		case "tool_use":
			input, err := arguments(b.call.Arguments)
			if err != nil {
				e.fail(err)
			}
			content = append(content, object{{"toolUse", object{
				{"toolUseId", e.mint("tooluse_")}, {"name", b.call.Name}, {"input", input},
			}}})
		default:
			content = append(content, object{{"text", strings.Join(e.a.Text, "")}})
		}
	}
	return object{
		{"output", object{{"message", object{{"role", "assistant"}, {"content", content}}}}},
		{"stopReason", e.can.reason(e.a)},
		{"usage", where(e.reported(), converseUsage(e.use))},
		{"metrics", object{{"latencyMs", latencyMs}}},
		e.converseTrace(),
	}
}
