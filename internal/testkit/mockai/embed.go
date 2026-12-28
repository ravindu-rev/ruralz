// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package mockai

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"math"

	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// The endpoints that Ruralz calls on its own account beside generation:
// embeddings, moderation, counts and the model lists.

// DefaultDimensions is the length of an embedding when the call asks for
// none.
const DefaultDimensions = 8

// vector returns the embedding of text in n dimensions: a unit vector made
// from the text alone, so equal texts embed alike and different ones do not.
func vector(text string, n int) []float64 {
	const perSum = sha256.Size / 8
	v := make([]float64, n)
	var sum [sha256.Size]byte
	square := 0.0
	for i := range v {
		if i%perSum == 0 {
			sum = sha256.Sum256(fmt.Appendf(nil, "%d:%s", i/perSum, text))
		}
		v[i] = float64(binary.BigEndian.Uint64(sum[i%perSum*8:]))/(1<<63) - 1
		square += v[i] * v[i]
	}
	for i := range v {
		v[i] /= math.Sqrt(square)
	}
	return v
}

// base64Floats returns v as openai and mistral send it with
// encoding_format: base64, as little-endian floats of 32 bits.
func base64Floats(v []float64) string {
	var b []byte
	for _, x := range v {
		b = binary.LittleEndian.AppendUint32(b, math.Float32bits(float32(x)))
	}
	return base64.StdEncoding.EncodeToString(b)
}

// embedding returns the answer to an embedding call with vectors, one for
// each input, and input tokens:
//
//   - https://github.com/openai/openai-python/blob/main/src/openai/types/create_embedding_response.py,
//     which the /v1/ surface of ollama follows, and EmbeddingResponse of
//     https://docs.mistral.ai/openapi.yaml;
//   - https://ai.google.dev/api/embeddings, and for a batch, whose answer has no
//     usage, BatchEmbedContentsResponse of
//     https://github.com/googleapis/googleapis/blob/master/google/ai/generativelanguage/v1beta/generative_service.proto;
//   - https://docs.ollama.com/api/embed.
func embedding(d v1alpha1.AIDialect, q *request, vectors [][]float64, input int64, mint func(string) string) object {
	switch q.wire {
	case wireGemini:
		if q.batch {
			all := make([]object, 0, len(vectors))
			for _, v := range vectors {
				all = append(all, object{{"values", v}})
			}
			return object{{"embeddings", all}}
		}
		var values []float64
		if len(vectors) > 0 {
			values = vectors[0]
		}
		return object{{"embedding", object{{"values", values}}}, {"usageMetadata", object{{"promptTokenCount", input}}}}
	case wireOllama:
		return object{
			{"model", q.model},
			{"embeddings", vectors},
			{"total_duration", 2 * duration},
			{"load_duration", duration},
			{"prompt_eval_count", input},
		}
	default:
		data := make([]object, 0, len(vectors))
		for i, v := range vectors {
			var values any = v
			if q.base64 {
				values = base64Floats(v)
			}
			data = append(data, object{{"object", "embedding"}, {"index", i}, {"embedding", values}})
		}
		mistral := d == v1alpha1.AIDialectMistral
		return object{
			{"id", where(mistral, mint("embd-"))},
			{"object", "list"},
			{"data", data},
			{"model", q.model},
			{"usage", object{{"prompt_tokens", input}, {"completion_tokens", where(mistral, 0)}, {"total_tokens", input}}},
		}
	}
}

// Categories returns the categories in which the moderation endpoint of the
// dialect d reports a text; none for a dialect without one:
//
//   - https://github.com/openai/openai-python/blob/main/src/openai/types/moderation.py
//   - https://docs.mistral.ai/openapi.yaml, ModerationResponse
func Categories(d v1alpha1.AIDialect) []string {
	switch d {
	case v1alpha1.AIDialectOpenAI:
		return []string{
			"harassment", "harassment/threatening", "hate", "hate/threatening", "illicit", "illicit/violent",
			"self-harm", "self-harm/instructions", "self-harm/intent", "sexual", "sexual/minors", "violence",
			"violence/graphic",
		}
	case v1alpha1.AIDialectMistral:
		return []string{
			"sexual", "hate_and_discrimination", "violence_and_threats", "dangerous_and_criminal_content",
			"selfharm", "health", "financial", "law", "pii",
		}
	default:
		return nil
	}
}

// moderation returns the answer to a moderation call: a result for each
// input, whose categories found reports. openai adds flagged and the kinds
// of input it looked at; mistral has neither.
func moderation(d v1alpha1.AIDialect, q *request, found func(input string) map[string]bool, mint func(string) string) object {
	openAI := d == v1alpha1.AIDialectOpenAI
	results := make([]object, 0, len(q.inputs))
	for _, input := range q.inputs {
		hits := found(input)
		var categories, scores, kinds object
		for _, c := range Categories(d) {
			score := 0.01
			if hits[c] {
				score = 0.99
			}
			categories = append(categories, member{c, hits[c]})
			scores = append(scores, member{c, score})
			kinds = append(kinds, member{c, []string{"text"}})
		}
		results = append(results, object{
			{"flagged", where(openAI, len(hits) > 0)},
			{"categories", categories},
			{"category_scores", scores},
			{"category_applied_input_types", where(openAI, kinds)},
		})
	}
	model := q.model
	if model == "" {
		model = "omni-moderation-latest" // openai's default
	}
	return object{{"id", mint("modr-")}, {"model", model}, {"results", results}}
}

// tokenCount returns the answer of a count endpoint, as
// docs/architecture/06-ai-llm-gateway.md "Authoritative usage and estimates"
// lists them.
func tokenCount(q *request, n int64) object {
	switch q.wire {
	case wireMessages:
		return object{{"input_tokens", n}}
	case wireGemini:
		return object{{"totalTokens", n}, {"promptTokensDetails", []object{{{"modality", "TEXT"}, {"tokenCount", n}}}}}
	case wireConverse:
		return object{{"inputTokens", n}}
	default:
		return object{{"object", "response.input_tokens"}, {"input_tokens", n}}
	}
}

// modelList returns the list of the models named names:
//
//   - https://github.com/openai/openai-python/blob/main/src/openai/types/model.py
//     and ModelList of https://docs.mistral.ai/openapi.yaml
//   - https://github.com/anthropics/anthropic-sdk-python/blob/main/src/anthropic/types/model_info.py
//   - https://ai.google.dev/api/models
//   - https://docs.ollama.com/api/tags
func modelList(d v1alpha1.AIDialect, w wire, names []string) object {
	items := make([]object, 0, len(names))
	for _, n := range names {
		switch w {
		case wireMessages:
			items = append(items, object{
				{"type", "model"}, {"id", n}, {"display_name", n}, {"created_at", createdText}, {"lifecycle", "active"},
			})
		case wireGemini:
			items = append(items, object{
				{"name", "models/" + n},
				{"baseModelId", n},
				{"version", "001"},
				{"displayName", n},
				{"inputTokenLimit", 1048576},
				{"outputTokenLimit", 65536},
				{"supportedGenerationMethods", []string{"generateContent", "countTokens", "embedContent"}},
			})
		case wireOllama:
			digest := sha256.Sum256([]byte(n))
			items = append(items, object{
				{"name", n},
				{"model", n},
				{"modified_at", createdText},
				{"size", 9608350245},
				{"digest", fmt.Sprintf("%x", digest)},
				{"details", object{
					{"format", "gguf"},
					{"family", "mock"},
					{"families", []string{"mock"}},
					{"parameter_size", "8.0B"},
					{"quantization_level", "Q4_K_M"},
				}},
			})
		default:
			owner := "openai"
			switch d {
			case v1alpha1.AIDialectMistral:
				owner = "mistralai"
			case v1alpha1.AIDialectOllama:
				owner = "library"
			default:
			}
			items = append(items, object{
				{"id", n},
				{"object", "model"},
				{"created", created},
				{"owned_by", owner},
				{"max_context_length", where(d == v1alpha1.AIDialectMistral, 131072)},
			})
		}
	}
	switch w {
	case wireMessages:
		return object{{"data", items}, {"first_id", names[0]}, {"last_id", names[len(names)-1]}, {"has_more", false}}
	case wireGemini, wireOllama:
		return object{{"models", items}}
	default:
		return object{{"object", "list"}, {"data", items}}
	}
}
