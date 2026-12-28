// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package catalog

// GenAICommit is the commit of the OpenTelemetry semantic conventions for
// generative AI, github.com/open-telemetry/semantic-conventions-genai, whose
// names and message schemas the spans of the AI gateway follow. The
// conventions still change from release to release, so every name of theirs
// that a span carries stands in this file, beside the one commit it is taken
// from (docs/architecture/10-observability.md "gen_ai attributes and
// stability"). The tests of internal/telemetry/genai hold the names to the
// files of that commit, which scripts/update-test-suites.sh keeps in their
// testdata.
const GenAICommit = "d0e74ba6c48bcc4ded473b1828a8212f06b23753"

// Span attribute keys of the gen_ai conventions at GenAICommit.
const (
	AttrGenAIOperation     = "gen_ai.operation.name"
	AttrGenAIProvider      = "gen_ai.provider.name"
	AttrGenAIRequestModel  = "gen_ai.request.model"
	AttrGenAIRequestStream = "gen_ai.request.stream"
	AttrGenAIFinishReasons = "gen_ai.response.finish_reasons"

	AttrGenAIUsageInput      = "gen_ai.usage.input_tokens"
	AttrGenAIUsageOutput     = "gen_ai.usage.output_tokens"
	AttrGenAIUsageCacheRead  = "gen_ai.usage.cache_read.input_tokens"
	AttrGenAIUsageCacheWrite = "gen_ai.usage.cache_write.input_tokens"
	AttrGenAIUsageReasoning  = "gen_ai.usage.reasoning.output_tokens"

	// The attributes of captured content.
	AttrGenAISystemInstructions = "gen_ai.system_instructions"
	AttrGenAIInputMessages      = "gen_ai.input.messages"
	AttrGenAIOutputMessages     = "gen_ai.output.messages"
)

// Span attribute keys of the AI gateway that the conventions have no name
// for: the candidate of an attempt and its AIProvider, by their names in the
// Bundle, and on the server span the candidates that were tried.
const (
	AttrAICandidate  = "ruralz.ai.candidate"
	AttrAIProvider   = "ruralz.ai.provider"
	AttrAICandidates = "ruralz.ai.candidates"
)

// Values of gen_ai.operation.name.
const (
	GenAIOperationChat            = "chat"
	GenAIOperationGenerateContent = "generate_content"
	GenAIOperationEmbeddings      = "embeddings"
)

// Values of gen_ai.provider.name, which says whose API answers and so which
// words a finish reason or an error may have.
const (
	GenAIProviderOpenAI    = "openai"
	GenAIProviderAnthropic = "anthropic"
	GenAIProviderGemini    = "gcp.gemini"
	GenAIProviderVertexAI  = "gcp.vertex_ai"
	GenAIProviderGoogle    = "gcp.gen_ai"
	GenAIProviderBedrock   = "aws.bedrock"
	GenAIProviderMistral   = "mistral"
	GenAIProviderOllama    = "ollama"
)

// Values of gen_ai.response.finish_reasons that the Node puts in place of a
// provider's own word.
const (
	GenAIFinishStop          = "stop"
	GenAIFinishLength        = "length"
	GenAIFinishToolCall      = "tool_call"
	GenAIFinishContentFilter = "content_filter"
	GenAIFinishError         = "error"
	GenAIFinishInterrupted   = "interrupted"
)

// Types of the parts of a message in the schemas of the captured content.
const (
	GenAIPartText               = "text"
	GenAIPartReasoning          = "reasoning"
	GenAIPartToolCall           = "tool_call"
	GenAIPartToolResponse       = "tool_call_response"
	GenAIPartServerToolCall     = "server_tool_call"
	GenAIPartServerToolResponse = "server_tool_call_response"
	GenAIPartBlob               = "blob"
)
