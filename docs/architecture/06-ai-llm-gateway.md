# AI/LLM Gateway

## Summary

This document designs differentiator (2), the AI/LLM gateway inside Ruralz Gateway: `AIProvider` and `AIModel`, an OpenAI-compatible façade beside native passthrough ([ADR-0014](../adr/0014-ai-api-surface.md)), model routing with Provider Fallback, token accounting, Token Budgets in tokens or currency, cost attribution, Prompt Cache and Semantic Cache, guardrail hooks, the MCP and A2A stance, `gen_ai` telemetry and data residency routing. Provider-reported usage is authoritative, tokenizer counts are estimates only, and native passthrough edits bytes in place.

## Scope and non-goals

In scope: runtime behavior of `AIProvider`, `AIModel` and `protocol: ai` Upstreams, `config` semantics of the `ai.*` Policy types the [Configuration model](02-configuration-model.md#policy) registers, and the `RZ-AI` registry. "Pack 8.9" names a [foundation pack](../_meta/foundation-pack.md) section.

Non-goals:

- Kinds and fields, which the Configuration model owns.
- Hosting models, retrieval and evaluations ([Vision and positioning](../vision/01-vision-and-positioning.md) non-goal 4); also fine-tuning and invoicing.
- State Store bounds ([Scalability and distributed state](11-scalability-and-distributed-state.md)), error format ([Data plane](03-data-plane.md)), final metric names ([Observability](10-observability.md)) and the threat model ([Security and identity](08-security-and-identity.md)).
- Image, audio, video, file and batch provider APIs: Not planned; plain `http` Upstreams may carry them.

## Personas and scope

Per P8 ([Principles](../vision/01-vision-and-positioning.md#principles)), AI traffic is API traffic, governed by the same Policies, Consumers, Rate Limits, Quotas and State Store as every Route. Platform engineers start with routing, budgets and cost; developers with Unified API and caching; security engineers with guardrails and security.

### Capabilities and milestones

| Capability | Mechanism | Milestone |
|---|---|---|
| Façade (Chat Completions, embeddings, models) and native passthrough, streaming | `ai.surface` | M3: AI gateway |
| Native Bedrock [InvokeModel](#invokemodel), for Claude models | `ai.surface: native` | M4 |
| Façade Responses API ([Façade requests of Responses](#façade-requests-of-responses)) | `ai.surface: openai` | M4 |
| Several models in one response | `composition` steps that call `ai` Upstreams ([Several models in one Route](#several-models-in-one-route)) | M3: AI gateway |
| Model routing and Provider Fallback | `strategy`, `candidates` | M3: AI gateway |
| Token accounting; Token Budgets in tokens or currency, per Consumer or shared; Rate Limits and Quotas | `tokenEstimate`, `ruralz ai calibrate`, `ai.token-budget`, `ratelimit`, `quota` | M3: AI gateway |
| Cost tracking and attribution | `pricing`, `ruralz ai cost` | M3: AI gateway |
| Prompt Cache passthrough and Semantic Cache | `cache.prompt`, `ai.semantic-cache` | M3: AI gateway |
| Guardrail hooks | `ai.guardrail` with pattern, deny-list and provider moderation detectors; `plugin` Policies | M3: AI gateway |
| Guardrail detectors that call other services | Remote calls from a Plugin | Not planned: waits for OQ-wasm-plugin-system-5 option (b) |
| MCP gateway and MCP Server | Routes, Policies; `ai.mcp` | M3: AI gateway |
| A2A-aware gateway | Routes, Policies | Planned (M5) |
| `gen_ai` telemetry, AI metrics, opt-in content capture | OpenTelemetry ([ADR-0018](../adr/0018-telemetry-opentelemetry-prometheus-exporter.md)); `captureContent` | M3: AI gateway |
| Data residency routing; callers kept apart on a shared provider account | `region`, `allowedRegions`, candidate `when`; a `prompt_cache_key` per caller and tagged stored IDs ([Shared provider accounts](#shared-provider-accounts)) | M3: AI gateway |

## Unified API

An AI Route is a `Route` whose Upstream has `protocol: ai`: `ai.models` lists the `AIModel` resources clients may name in `model` (or the Bedrock or Gemini path segment), and `ai.surface` selects one of two surfaces ([ADR-0014](../adr/0014-ai-api-surface.md)). AI Routes buffer the request body within `maxRequestBodyBytes` ([Body buffering and limits](02-configuration-model.md#body-buffering-and-limits)), so every attempt stays replayable until commit.

```yaml
apiVersion: ruralz/v1beta1
kind: Upstream
metadata:
  name: llm
spec:
  protocol: ai
  ai:
    surface: openai                   # OpenAI-compatible façade
    models: [{name: support-chat}]
---
apiVersion: ruralz/v1beta1
kind: Upstream
metadata:
  name: claude-native
spec:
  protocol: ai
  ai:
    surface: native                   # provider wire format, edited in place
    models: [{name: claude-direct}]   # an AIModel whose candidates all use dialect anthropic
---
apiVersion: ruralz/v1beta1
kind: Route
metadata:
  name: claude-messages
spec:
  match:
    hosts: ["api.shop.example"]
    path: {exact: /v1/messages}
    methods: [POST]
  policies:
    - name: apikey-partner
    - name: token-budget-daily
  upstreams:
    - name: claude-native
  timeout: 120s
```

### Surface decoder

The `ai` Upstream's surface decoder runs at the start of `onRequestBody`, before any `onRequestBody` Policy, so nothing is reserved for an invalid request (pack 8.9). In this order, it:

1. parses the body strictly (`RZ-AI-002`);
2. resolves `model` in `ai.models` (`RZ-AI-001`);
3. checks the Node's Region against the model's `allowedRegions` (`RZ-AI-015`; [Data residency routing](#data-residency-routing));
4. computes C, and computes E only when `ai.token-budget`, `limits.maxInputTokens` (`RZ-AI-003`), `strategy: cost` or CEL reads it.

A request that asks for a stream counts toward the Node's share of [long-lived operations](03-data-plane.md#bounded-resources) once it is decoded.

The decoder runs before `onRoute` picks an entry of `upstreams`, so an `ai` Upstream is the only entry of that list, else RZ-CFG-005; candidates and weights belong to the `AIModel`. On a `composition` each step decodes a request of its own ([Several models in one Route](#several-models-in-one-route)).

**Strict JSON.** Every `request.body` decode that CEL, a Policy or the decoder reads MUST reject invalid UTF-8, nesting past 64 levels and repeated member names at any depth, compared byte for byte after unescaping, never case-insensitively, so no reader sees a different `model`, cap, `stream` or MCP `method`. In the decoder and in `ai.mcp`, a member equal to a field that is read there under Unicode case folding but not exactly is `RZ-AI-002`, with fixtures per native API. The decoder reads `model`, a cap field, `stream`, `stream_options`, `n`, `candidateCount` and every other field of the API that it knows; `ai.mcp` reads `jsonrpc`, `id`, `method`, `params`, `result` and `error`, and in `params` `name`, `arguments`, `cursor`, `protocolVersion` and `_meta`. The Gemini API is defined in protobuf ([source](https://github.com/googleapis/googleapis/tree/master/google/ai/generativelanguage/v1beta)), whose JSON parsers accept a field under its camelCase and its snake_case name ([source](https://protobuf.dev/programming-guides/json/)): behind `gemini` the Node reads and edits the two names as one field, and a body that sends both is `RZ-AI-002`, as is one whose `model` is not that of the path. Outside `ai` Upstreams, a JSON body that a CEL field or a Policy reads and that is not strict gets 400 `RZ-RT-028` before any Policy reads it ([Transform Policies](03-data-plane.md#transform-policies)).

**One reading.** The decoder goes through a body once, in time linear in its size, and notes where the model, the cap, `stream`, the tools, the cache markers, the stored IDs and each text, medium and reference stand. It copies no text, so the estimator, the guardrails, the translator and the in-place editor all work on the client's own bytes. A refusal names its field in the `detail` of the problem document as a path, such as `messages[2].content[0].image_url`: names of the API and positions only, with `*` for a member name that is no plain word, and never a value.

**Policies behind the decoder.** Every Policy reads the request in the API of the client, one of the Upstream again for each attempt. A body that a Policy replaces is decoded anew by the same rules and refused with the same codes. The model, its candidates and whether the answer is a stream are settled by then: another `model` in the new body, or another path, changes nothing, and another `stream` is `RZ-AI-002`. The query is settled too, except that a Policy of the Upstream may set and remove parameters of the call: all but `alt`, the format in which the Node reads the answer. The rules do not tell who wrote a message: where a `transform.request` writes the body as text, text of a client can add messages to the prompt. `ruralz bundle audit` reports such a Policy as `ai-prompt-raw-text`; one that writes JSON values has no such gap ([Prompt templates](03-data-plane.md#transform-policies)).

### Several models in one Route

The steps of a `composition` ([Composition engine](03-data-plane.md#composition-engine)) may call `ai` Upstreams, so one request can ask several models and get their answers merged into one response. When such a step runs, the surface decoder reads the body the step sends, after the `transform.request` Policies that give each step its own `model` or write its whole request around what the client has sent ([Prompt templates](03-data-plane.md#transform-policies)). From there the step routes, falls back and records its usage as a request of its own does. The [model comparison example Bundle](#model-comparison-example-bundle) asks two models one question.

The Node buffers the step's response within its `maxBodyBytes` and never streams it. A step whose request asks for a stream fails with 400 `RZ-AI-002`: `stream: true` in the body, Gemini `:streamGenerateContent`, Bedrock `/converse-stream` and `/invoke-with-response-stream`, or an Ollama body without `stream: false`.

The `onUpstreamRequest` Policies of the step's Upstream run before the decoder, when the step has no candidate yet, so `upstream.endpoint` is empty there. The first attempt takes over what they have changed, and every later one runs them again on the client's own request. A step also sends the client's query unless its `path` has one ([Composition engine](03-data-plane.md#composition-engine)), and the decoder refuses a parameter that the API does not have; a `path` that ends with `?` sends none. A step in the native API of `anthropic` needs the header field `anthropic-version`, which a `transform.request` sets for clients that do not send it. The default `timeout` of the Route is that of any other `composition`, 15 s (target), which many answers of a model exceed ([Deadlines](09-traffic-management-and-resilience.md#deadlines)).

**What a step reads.** In a `sequential` composition the `when` and the `pathExpression` of a later step read an earlier answer as `steps.<name>.body`, in the API of that step ([Variables](02-configuration-model.md#variables)). No field of a composition reads `ai`, which describes the one request of an AI Route. No prompt holds an earlier answer, since a `transform.request` reads no `steps`.

**Policies.** Of the `ai.*` types only `ai.token-budget` works on such a Route, and only in `mode: aggregate`; any other in its effective chain is RZ-CFG-005, since it reads the one decoded request of its Route. A Gateway-scoped `ai.guardrail` is no exception: the Route has to name it in `excludePolicies`, so nobody takes the merged answers for checked ones, and one with `overridable: false` keeps such Routes out of the Bundle. Validation-class `plugin` Policies run as on any Route, on the client's body and on the merged response.

**One reservation.** At the start of `onRequestBody` an `ai.token-budget` reserves once for the whole Route: for each `ai` step, E at the highest `tokenEstimate` ratio, plus the largest `limits.maxOutputTokens`, of the models its Upstream lists, and for a budget in currency at the prices of their dearest candidate. Each step caps its output at its own share. No step has its request yet, so its E is that of the client's body:

- **As its API reads it:** [the estimator](#authoritative-usage-and-estimates) counts what the decoder of the step's API finds in the body. An inline media part is one only where that API takes media. In the input of a tool, a schema or a member that the API does not know, all is text, whatever its names say.
- **Without a gap:** every byte that is no input to that API counts as bytes divided by 3 (hypothesis), under the same ratio: its settings and punctuation, the numbers and literals of an unknown member, and a part by reference. A body that is no JSON object counts as one text.
- **In both forms:** as the client has written the body, and as a `transform.request` writes it, without space between the values. The larger count is E.
- **Beside a part by reference:** nobody knows the size of a part that the step's API takes for one ([Uninspected input](#uninspected-input)), so with it E is at least the largest `limits.maxInputTokens` of the models that its Upstream lists.
- **For any operation in question:** where only the run tells what a step calls, because `pathExpression` computes its path, a `transform.request` of its Upstream sets it, or models of several APIs share it, E and C are the largest of all that it may call.
- **Only where the step sends it:** a step with another method than the client's sends no client body and has an E of 0. Embeddings have a C of 0, and a step that asks for no operation with a body reserves nothing.

So, for a body whose text is encoded whole, E is never less than what the decoder and the estimator make of a step's request that is the client's body, whole or with members that a transform has set, such as `model`. In a longer text each count draws [samples](#authoritative-usage-and-estimates) of its own, and the two differ by what these miss. Text that a transform adds, and a part of the body that it makes another kind of part, belong to the estimate error. A step whose request holds a part by reference is refused with `RZ-AI-002` where what is reserved for it does not hold the limit of its model: where that model leaves `limits.maxInputTokens` unset, and where only a transform has put the part there.

`onLog` settles once, on the usage of every step's attempts, and a step that sent nothing is charged nothing. In the modes `sequential` and `conditional` a `when` decides, after earlier answers, which steps run, so no one reservation fits them, and a Token Budget there is RZ-CFG-005.

### OpenAI-compatible façade

With `surface: openai`, the Node accepts Chat Completions and Responses, streamed or not, embeddings and the model list. It decodes the body into one internal form, encodes it for the candidate's dialect, and translates the answer back into the API that the client speaks: a document, the chunks of Chat Completions ending with `data: [DONE]`, or the events of Responses. A candidate whose dialect cannot express what the client asks for, such as a `seed` in the Messages API of Anthropic, is left out, and the request is `RZ-AI-002` where no candidate can ([Model routing](#model-routing)). A non-streamed response is a gate within `maxResponseBodyBytes`, reserved from `maxBufferedBytes` ([Body buffering and limits](02-configuration-model.md#body-buffering-and-limits)); a larger one gets 502 `RZ-AI-013`.

A candidate of dialect `openai` gets the client's own body with the edits of [Native passthrough](#native-passthrough), and its answer passes as it is. So a field that is refused there, such as the `model` of a `moderation`, is refused on the façade too, whatever the dialects of the candidates are. For any other dialect the Node writes a new body in which each field of the client is translated, left out because the answer is the same without it, or refused with its name, so no request is answered as if a setting had been followed that was not.

#### Façade requests

| Chat Completions | `anthropic` | `gemini` | `bedrock` | `mistral` | `ollama` |
|---|---|---|---|---|---|
| `system` and `developer` messages | `system` blocks | `systemInstruction` | `system` blocks | Role `system`, in place | Role `system`, in place |
| C | `max_tokens`; since a request without C is refused, the `AIModel` sets `limits.maxOutputTokens`, else RZ-CFG-034 | `maxOutputTokens` | `maxTokens` | `max_tokens` | `max_tokens` |
| `temperature`, at most | 1 | 2 | 1 | 1.5 | 2 |
| `stop` | `stop_sequences`, none of only space | `stopSequences` | `stopSequences` | Same | Same |
| `presence_penalty`, `frequency_penalty` other than 0 | Refused | Same | Refused | Same | Same |
| `seed` | Refused | Same, 32 bits | Refused | `random_seed`, not below 0 | Same |
| `logprobs`, `top_logprobs` | Refused | `responseLogprobs`, `logprobs` | Refused | Same | Same |
| `reasoning_effort` | `output_config.effort`, `minimal` as `low`; `none` disables thinking | `thinkingLevel`; `thinkingBudget` for models before Gemini 3 | `outputConfig.effort`, `minimal` as `low`; `none` for Claude models only | Same | Same |
| `tools` | `input_schema` | `functionDeclarations` | `toolSpec` | Same | Same |
| `strict: true` of a function | Same | Mode `VALIDATED` | Same | Same | Refused |
| `tool_choice` of `required` or one function | `any`, `tool` | Mode `ANY` | `any`, `tool` | Same | Refused |
| `tool_choice: none` | `none` | Mode `NONE` | No tools sent; refused in a conversation that has calls | Same | No tools sent |
| `parallel_tool_calls: false`, `functions` | `disable_parallel_tool_use` | Refused | Refused | Same | Refused |
| `response_format` of `json_schema` | `output_config.format` | `responseJsonSchema` | `outputConfig.textFormat` | Same | Same |
| `response_format` of `json_object` | Refused | `responseMimeType` | Refused | Same | Same |
| `image_url` with a `data:` URL | JPEG, PNG, GIF, WebP | Any type | JPEG, PNG, GIF, WebP | Any type | JPEG, PNG, WebP |
| `image_url` with another URL | `url` source, `http` or `https` | `fileData`, `https` on the open web | Refused | Same, `http` or `https` | Refused |
| `input_audio` | Refused | WAV, MP3, AIFF, AAC, OGG, FLAC | The formats of Converse | Same | Same |
| `file` with `file_data` | PDF, plain text | Any type | PDF, Word, Excel, CSV, HTML, plain text, Markdown | `document_url` | Refused |
| A [guardrail that the header names](#native-passthrough) | Refused | Refused | `guardrailConfig` | Refused | Refused |
| Embeddings | Refused | `embedContent` for one text, `batchEmbedContents`, which reports no usage, for several | Refused | Same, as numbers | Same |
| Source | ([source](https://platform.claude.com/docs/en/api/messages/create)) ([source](https://platform.claude.com/docs/en/api/openai-sdk)) | ([source](https://ai.google.dev/api/generate-content)) ([source](https://aistudio.google.com/docs/openai)) | ([source](https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_Converse.html)) | ([source](https://docs.mistral.ai/openapi.yaml)) | ([source](https://docs.ollama.com/api/openai-compatibility)) ([source](https://github.com/ollama/ollama/blob/main/openai/openai.go)) |

**Messages.** `anthropic`, `gemini` and `bedrock` take turns, so what one side says in several messages becomes one message, with the results of tools on the user's side. On `gemini` those are a content of their own in the order of their calls. Empty texts are left out, on `anthropic` and `bedrock` also those of nothing but space, and a request with nothing beside instructions is refused there.

**Tool calls.** The arguments of a call MUST be the strict JSON of an object, since they become a part of the new body. A call has one result: a `tool` message that answers no call before it, or one that has its result, is refused. An ID that the dialect does not take, which is letters, digits, `_` and `-` up to 64 characters on `anthropic` and `bedrock` and 9 letters and digits on `mistral`, gives way to one made of its SHA-256, the same in every request of the conversation. With `allowed_tools` only those are sent, on `gemini` as `allowedFunctionNames`. The thought signature of a `gemini` call travels in `extra_content.google.thought_signature`, and from Gemini 3 on a call that another model made gets the stand-in that Google documents ([source](https://aistudio.google.com/docs/thought-signatures)).

**Media.** `file_data` MUST be a `data:` URL with a media type and base64, and `input_audio` base64; both are checked before they are sent, since a provider may fetch what is neither. Documents for `bedrock` get neutral names, because the model reads them.

**Guardrail.** The guardrail of Amazon Bedrock that the client [names in its header](#native-passthrough) goes into the `guardrailConfig` of Converse and ConverseStream: its ID, its version and, in lower case, the word for its trace ([source](https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_GuardrailConfiguration.html)). A word other than `ENABLED`, `DISABLED` and `ENABLED_FULL` has no counterpart there, and is refused for `bedrock`. The header has no field for the `streamProcessingMode` of a stream, so none is sent, and the guardrail checks each piece of text before Bedrock sends that ([source](https://docs.aws.amazon.com/bedrock/latest/userguide/guardrails-streaming.html)). In Converse a guardrail reads the messages and the answer, but neither the instructions nor the definitions, the arguments and the results of tools ([source](https://docs.aws.amazon.com/bedrock/latest/userguide/guardrails-use-converse-api.html)). Its settings in the body, `amazon-bedrock-guardrailConfig`, are no field of OpenAI, so a request with them goes to `openai` alone.

**Left out.** `user`, `safety_identifier`, `store`, `service_tier`, `prediction`, `prompt_cache_options`, `prompt_cache_retention`, `stream_options.include_obfuscation`, `audio` without its modality and `annotations`; except on `mistral` also `metadata`, `prompt_cache_key` and the `detail` of an image.

**Refused.** Custom tools, `file_id`, assistant `audio`, the `name` of a participant, a modality other than text, a `verbosity` other than `medium`, `web_search_options`, `moderation`, a `logit_bias` that is not empty, token IDs as the input of embeddings, more than 2,048 texts to embed ([source](https://github.com/openai/openai-python/blob/main/src/openai/types/embedding_create_params.py)), and every field that OpenAI does not define but `cache_control` ([Prompt Cache](#prompt-cache)).

**Model list.** The Node answers it itself with one entry for each name in `ai.models`, `owned_by: ruralz`, since a client can use no other name.

#### Façade answers

The client gets the text, the refusal, the calls of its own functions, the reason to stop and the usage, with the provider's own ID and model name where it gives them. Reasoning, media, citations, the trace of a guardrail and the calls of tools that a provider runs itself have no place in Chat Completions and are left out, though the [streaming guard](#streaming-guard) counts what the model wrote.

A stream starts with the chunk that has the role, sent with the first content event, reasoning included. Each event of the provider then becomes at most one chunk with all it adds, followed by the reason to stop, the usage chunk if the client asked for it, and `data: [DONE]`. A provider that answers a request for a stream with one JSON document, and a stored completion, are replayed as such a stream.

| `finish_reason` | `anthropic` | `gemini` | `bedrock` | `mistral`, `ollama` |
|---|---|---|---|---|
| `stop`, also for any reason not listed | `end_turn`, `stop_sequence` | `STOP` | `end_turn`, `stop_sequence` | `stop` |
| `length` | `max_tokens`, `model_context_window_exceeded`, `pause_turn`, `server_timeout` | `MAX_TOKENS`, `CONTINUATION` | `max_tokens`, `model_context_window_exceeded` | `length`, `model_length` |
| `tool_calls`, or `function_call` for `functions` | `tool_use` | `STOP` after a call | `tool_use` | `tool_calls` |
| `content_filter` | `refusal` | `SAFETY`, `RECITATION`, `BLOCKLIST`, `PROHIBITED_CONTENT`, `SPII`, their `IMAGE_` forms, any `blockReason` | `content_filtered`, `guardrail_intervened` | `content_filter` |
| None: the attempt failed | `schema_enforcement_failed` | `MALFORMED_FUNCTION_CALL`, `UNEXPECTED_TOOL_CALL`, `TOO_MANY_TOOL_CALLS`, `MISSING_THOUGHT_SIGNATURE`, `MALFORMED_RESPONSE` | `malformed_model_output`, `malformed_tool_use` | `error` |

- **Usage.** `prompt_tokens` is all input, with the tokens read from the Prompt Cache in `cached_tokens` and those written to it in `cache_write_tokens`; `reasoning_tokens` is the part of the output that was reasoning.
- **Calls.** A call without an ID, which `gemini` may send, gets one made of the answer's ID and its number. A call without arguments gets `{}`, and a client that sent `functions` gets the first call only, as its format has room for one.
- **Log probabilities.** Those of `gemini`, `mistral` and `ollama` take the shape that OpenAI gives them.
- **Embeddings.** Vectors come as numbers, or for `encoding_format: base64` as 32-bit floats in little-endian order, which the Node writes itself for `gemini` and `mistral`.

#### Façade requests of Responses

`POST /v1/responses` follows the same rules ([source](https://developers.openai.com/api/reference/resources/responses/methods/create)), and what the paragraphs above say of messages, tool calls and media holds for its items.

| Responses | `anthropic` | `gemini` | `bedrock` | `mistral` | `ollama` |
|---|---|---|---|---|---|
| `instructions`, and messages of `system` and `developer` | `system` blocks | `systemInstruction` | `system` blocks | Role `system`: `instructions` first, the messages in place | Role `system`: `instructions` first, the messages in place |
| C | `max_tokens`; a request without C is refused | `maxOutputTokens` | `maxTokens` | `max_tokens` | `max_tokens` |
| `temperature`, at most | 1 | 2 | 1 | 1.5 | 2 |
| `top_p` | Same | `topP` | `topP` | Same | Same |
| `message.output_text.logprobs` in `include`, with `top_logprobs` | Refused | `responseLogprobs`, `logprobs` | Refused | `logprobs`, `top_logprobs` | `logprobs`, `top_logprobs` |
| `reasoning.effort` | `output_config.effort`, `minimal` as `low`, and adaptive `thinking` for models after Claude 4.5; `none` disables thinking | `thinkingLevel`, `none` and `max` refused; `thinkingBudget` for models before Gemini 3, `xhigh` and `max` refused | `outputConfig.effort`, `minimal` as `low`; for Claude models also `thinking` as for `anthropic`, and `none` for these only | `reasoning_effort` | `reasoning_effort` |
| `reasoning.summary` | Adaptive `thinking` with `display: summarized`, for models after Claude 4.5 | `includeThoughts` | As for `anthropic`, for Claude models | Nothing to set | Nothing to set |
| A `reasoning` item ([Reasoning in Responses](#reasoning-in-responses)) | `thinking`, `redacted_thinking` | `thoughtSignature` | `reasoningContent` | Left out | Left out |
| `function_call`, `function_call_output` | `tool_use`, `tool_result` | `functionCall`, `functionResponse` | `toolUse`, `toolResult` | `tool_calls`, role `tool` | `tool_calls`, role `tool` |
| Parts in the `output` of a function beside text | Images, files | Images, files and sound, from Gemini 3 on | Images, files | Images, files, sound | Images, sound |
| `tools` of `type: function` | `input_schema` | `functionDeclarations` | `toolSpec` | `function` | `function` |
| `strict: true` of a function | Same | Mode `VALIDATED` | Same | Same | Refused |
| `tool_choice` of `required` or one function | `any`, `tool` | Mode `ANY` | `any`, `tool` | Same | Refused |
| `tool_choice: none` | `none` | Mode `NONE` | No tools sent; refused in a conversation that has calls | Same | No tools sent |
| `parallel_tool_calls: false` | `disable_parallel_tool_use` | Refused | Refused | Same | Refused |
| `text.format` of `json_schema` | `output_config.format` | `responseJsonSchema` | `outputConfig.textFormat` | `response_format` | `response_format` |
| `text.format` of `json_object` | Refused | `responseMimeType` | Refused | `response_format` | `response_format` |
| `input_image` with a `data:` URL | JPEG, PNG, GIF, WebP | Any type | JPEG, PNG, GIF, WebP | Any type | JPEG, PNG, WebP |
| `input_image` with another URL | `url` source, `http` or `https` | `fileData`, `https` on the open web | Refused | `image_url`, `http` or `https` | Refused |
| `input_file` with `file_data` | PDF, plain text | Any type | PDF, Word, Excel, CSV, HTML, plain text, Markdown | `document_url` | Refused |
| `input_file` with `file_url` | `url` source, `http` or `https` | `fileData`, `https` on the open web | Refused | `document_url`, `http` or `https` | Refused |
| `input_audio` | Refused | WAV, MP3, AIFF, AAC, OGG, FLAC | The formats of Converse | Same | Same |
| A [guardrail that the header names](#native-passthrough) | Refused | Refused | `guardrailConfig` | Refused | Refused |
| `metadata`, `prompt_cache_key` | Left out | Left out | Left out | Same | Left out |
| Source | ([source](https://platform.claude.com/docs/en/api/messages/create)) ([source](https://platform.claude.com/docs/en/build-with-claude/thinking/reference/configuration)) | ([source](https://ai.google.dev/api/generate-content)) ([source](https://aistudio.google.com/docs/thinking)) ([source](https://aistudio.google.com/docs/function-calling#multimodal)) | ([source](https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_Converse.html)) ([source](https://docs.aws.amazon.com/bedrock/latest/userguide/claude-messages-extended-thinking.html)) | ([source](https://docs.mistral.ai/openapi.yaml)) | ([source](https://docs.ollama.com/api/openai-compatibility)) ([source](https://github.com/ollama/ollama/blob/main/openai/openai.go)) |

**Items.** `input` is one text or a list of items. Those of type `message`, with the type or without, `function_call`, `function_call_output` and `reasoning` are translated. What the model has said in items side by side is one message, for `mistral` and `ollama` with its calls behind its text, and a `refusal` of it is text there. A call or a result without a `call_id` is refused, and so is a part that holds nothing or names two sources. `input_audio` has its sound as base64 beside a `format`, or as a `data:` URL in `audio_url`, and raw samples are refused, since no dialect has a place for their rate.

**Functions.** One that leaves `strict` out is sent without it, where OpenAI would try to make its schema strict ([source](https://developers.openai.com/api/docs/guides/function-calling#strict-mode)), and the answer says `strict: false`. `allowed_tools` without a function in it is `none`. A choice of a function that `tools` does not have is refused, and so is `required` without any.

**No state.** The Node keeps nothing for a client from one request to the next. What only the store of OpenAI can answer, or a tool that OpenAI runs, is refused with its name for every other dialect: `previous_response_id`, `conversation`, `prompt`, `background: true`, an `item_reference`, a `file_id`, each tool that is no function, and the items of such tools. `store` is left out, and the answer says `store: false`. An ID that the façade has made, such as `resp_ruralz_...`, is refused in `previous_response_id` and in an `item_reference` for `openai` as well, since nobody has anything in store under it.

**Left out.** `store`, `user`, `safety_identifier`, `service_tier`, `max_tool_calls`, which counts the tools that OpenAI runs, `prompt_cache_retention`, the `mode` and the `ttl` of `prompt_cache_options`, `stream_options.include_obfuscation`, `top_logprobs` without its `include`, what `include` asks of a tool that OpenAI runs or of the client's own images, the `id`, `status` and `phase` of an item, the `annotations` and `logprobs` of a text, and the `detail` of a file and, except on `mistral`, of an image. So are the values that say what is so without them: `background: false` and `background_options` of `soonest`, `truncation: disabled`, `text.format` of type `text`, `text.verbosity: medium`, `reasoning.context: auto`, `reasoning.mode: standard`, an empty `context_management`, `image.context_compression` of `auto` or `disabled`, `access_programs.cyber: standard`, and of a function or a call `async: false`, `defer_loading: false`, `allowed_callers` with `direct` and a `caller` of type `direct`.

**Refused.** The fields of that last sentence with any other value that is not in the table, `moderation`, `storage_routing`, the `prewarm` and the `comparison_response_id` of `prompt_cache_options`, an `output_schema`, video, every type of item or part that stands in neither the table nor **Items**, and every field that OpenAI does not define but `cache_control` ([Prompt Cache](#prompt-cache)).

#### Façade answers of Responses

The client gets a `response` with every member that the API requires ([source](https://github.com/openai/openai-python/blob/main/src/openai/types/responses/response.py)). The model, the service tier and the usage are what the provider says. The settings are those of the request, and where it has none, what is so without them: `temperature` and `top_p` are `null`, since each provider has its own. `max_output_tokens` is C, `store` is `false`, and `input_transformations` names [reasoning that was left out](#reasoning-in-responses).

- **Items.** The texts and refusals of the model are the parts of a `message`, one for each block of the provider, its reasoning is a `reasoning` item, and the call of a function of the client is a `function_call`, in the order in which the provider gives them. Media, citations, the trace of a guardrail and the calls of tools that a provider runs itself are left out.
- **IDs.** The response and each item have an ID of the Node, such as `msg_ruralz_...`, since providers have none for an item. It names nothing that is in store.
- **Status.** An answer that Chat Completions would end with `length` is `incomplete` with the reason `max_output_tokens`, one with `content_filter` is `incomplete` with the reason `content_filter`, and any other is `completed`. The item in which an answer breaks off is `incomplete` too.
- **Usage.** `input_tokens` is all input, with the tokens read from the Prompt Cache in `cached_tokens` and those written to it in `cache_write_tokens`; `reasoning_tokens` is the part of `output_tokens` that was reasoning.
- **Calls.** A call without an ID, or with one that another call of the answer has, gets one that the Node makes, since a client knows a call by its ID. A call without arguments gets `{}`.
- **Log probabilities.** Those of `gemini`, `mistral` and `ollama` stand beside the text that they are of, in the shape that OpenAI gives them.

A stream builds the same object event by event, in the order that the SDKs of OpenAI check ([source](https://developers.openai.com/api/reference/resources/responses/streaming-events)) ([source](https://github.com/openai/openai-python/blob/main/src/openai/lib/streaming/responses/_responses.py)). `sequence_number` counts its events from 0, and no `data: [DONE]` follows the last one:

| Events | When |
|---|---|
| `response.created`, `response.in_progress` | With the first content event of the provider, or the first item in front of that |
| `response.output_item.added`, `response.output_item.done` | An item begins and ends. Each ends before the next one begins, except for calls that a provider gives side by side |
| `response.content_part.added`, `response.output_text.delta` or `response.refusal.delta`, `response.output_text.done` or `response.refusal.done`, `response.content_part.done` | For each part of a message |
| `response.reasoning_summary_part.added`, `response.reasoning_summary_text.delta`, `response.reasoning_summary_text.done`, `response.reasoning_summary_part.done` | For the summary of a `reasoning` item |
| `response.function_call_arguments.delta`, `response.function_call_arguments.done` | For the arguments of a call |
| `response.completed` or `response.incomplete` | At the end, with the whole answer |

Where a provider cuts a character in two between two events, its first half waits for the other one. A provider that answers a request for a stream with one JSON document, and a stored answer, are replayed as such a stream.

**Length of the events.** An event that the Node makes is at most `limits.maxChunkBytes` long, as one of a provider is. The first two repeat what the client has sent of the settings, its `instructions`, tools, schema and `metadata` above all, and the last one has the whole answer beside that. So every dialect but `openai` refuses a request for its `stream` whose repetition leaves less than 1 KiB (target) of that limit. An answer that grows beyond the room of the last event ends with `RZ-RT-013` as soon as it does. For a client that asks for no stream only `limits.maxResponseBodyBytes` counts.

#### Reasoning in Responses

This API has a place for the reasoning of a model, the `reasoning` item: its `summary` is for people, and its `encrypted_content` is for the provider in the next request of the conversation ([source](https://developers.openai.com/api/docs/guides/reasoning)). A model that thinks between its tool calls loses its train of thought without it, and Gemini 3 refuses a call that comes back without its signature. A client gets reasoning only if it asks for it:

| The client sends | What the Node asks of the model | What the client gets |
|---|---|---|
| None of these | Nothing | No reasoning |
| `reasoning.encrypted_content` in `include` | Nothing | The `encrypted_content` of what the model thinks by itself |
| A `reasoning.effort` other than `none` | To think with that effort | The `encrypted_content` |
| A `reasoning.summary` | To think, and to give a text of it | That text as the `summary`, and the `encrypted_content` |

What the client sends back in such an item is what the provider has signed or encrypted:

| | `anthropic` | `gemini` | `bedrock` |
|---|---|---|---|
| In `encrypted_content` | The `signature` of a `thinking` block, the `data` of a `redacted_thinking` block | The `thoughtSignature` of a part | The `signature` of a `reasoningText`, the `redactedContent` |
| In the next request | The same block, its `thinking` empty | Beside the call or the text that it came with, or in a part of its own | The same block with its text, which is the `summary` |
| Bound to what stands in front of it | Yes | No | Yes, and to its own text |
| Source | ([source](https://platform.claude.com/docs/en/build-with-claude/preserved-thinking/prefix-checks)) ([source](https://platform.claude.com/docs/en/build-with-claude/thinking/reference/blocks)) | ([source](https://aistudio.google.com/docs/thought-signatures)) | ([source](https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_ReasoningTextBlock.html)) |

A client that asks for no summary gets no item for a `reasoningText` of `bedrock`, since it could not send the text back. `mistral` and `ollama` give their reasoning as text without a signature: a client that asks for a summary gets it, and none of it goes back.

**The head.** In front of what the provider has given, `encrypted_content` has `ruralz1:`, a letter that says what follows, and names of 8 letters, each the start of a SHA-256 in base64url: one of the candidate, by its AIProvider, dialect and model, and for reasoning that is bound to it one of the conversation in front. No part of it is secret, and the Node trusts none: the head says which reasoning the provider would refuse, and the provider checks its signature itself.

**What is left out.** A reasoning item that the candidate could not use fails no request. The Node leaves it out, and the answer names its `id` in `input_transformations` with the word that OpenAI has for the reason:

| `reason` | Reasoning |
|---|---|
| `model_mismatch` | It is of another candidate, as after a Provider Fallback, or of OpenAI; or the candidate is one of `mistral` or `ollama` |
| `prefix_mismatch` | Something in front of it is not what it was: the client or a Policy has changed the system prompt, a tool or a message, or it is from an answer that the Semantic Cache has given to a similar question |
| `turn_boundary` | The model has said nothing behind it, and no provider takes a message that ends with it |

`anthropic` and `bedrock` take all reasoning of one message or none, so what has to go there takes the rest of its message with it. An item without `encrypted_content` is left out without a word. On `gemini` a call without a signature gets the stand-in, as in Chat Completions. A candidate of dialect `openai` gets what OpenAI has encrypted as it is, and none of what the Node has sealed.

An `AIModel` whose clients hold conversations with reasoning keeps the most of it with `strategy: fallback`, under which each request goes to the same candidate as long as that answers. To a guardrail a `reasoning` item is input [by reference](#uninspected-input), and the Semantic Cache is bypassed for it.

### Native passthrough

With `surface: native`, the client speaks the provider's own API, limited to the operations and query parameters in [Native APIs, caps and events](#native-apis-caps-and-events); others are `RZ-AI-002` before any credential is attached. The Node edits bytes in place and MUST NOT re-serialize the body from a typed schema. The only edits:

| Edit | When | Reason |
|---|---|---|
| Replace `model` or the model path segment | Always | Virtual to provider model |
| Write C into the cap field; remove other cap fields | Always | Token Budget bound (pack 8.9) |
| Set `stream_options.include_usage` | Streamed Chat Completions of `openai` | Authoritative usage, which `mistral` reports unasked |
| Keep only `content-type`, `accept`, `anthropic-version`, for InvokeModel [its own header fields](#invokemodel), a guardrail that the client names (below), the values of `anthropic-beta`, `OpenAI-Beta` or the `anthropic_beta` of a Converse or InvokeModel body that the provider's `allowedBetas` lists, and the query parameters the API's row allows | Always, before credentials | No client credential, organization or project header, scope or field mask reaches a provider, and no beta the operator has not allowed |
| Write `prompt_cache_key`; tag stored IDs in responses, check and remove the tags in requests | A Route with an auth-class Policy | Callers kept apart on one account ([Shared provider accounts](#shared-provider-accounts)) |
| Replace matched strings in place | `ai.guardrail` redaction | No rebuilding |
| Remove explicit cache markers: `cache_control`, `cachePoint`, `prompt_cache_breakpoint` | `cache.prompt.mode: disabled` | Prompt Cache off |

Everything else, including unknown fields, key order and cache markers, passes unchanged; fixtures prove redaction keeps marker positions and `access_token`, `fields` and `key` never reach a provider. All candidates of an `AIModel` behind a native Upstream MUST share one dialect; validation refuses mixed ones with RZ-CFG-055.

Some fields of these APIs go around the configuration of the operator. They have the provider answer later, call another model, bill another payer or run elsewhere, or they name an account, a project, data or a secret that the operator has not given. A request with one of them is 400 `RZ-AI-002` before any credential is attached, and the detail names the field. This holds wherever a body reaches the provider in that form: on a native Route, on the façade, in a step of a `composition`, and for a body that a Policy replaces. A field that is `null` counts as not sent, and passes.

| Refused | API | Reason |
|---|---|---|
| `background: true` | Responses ([source](https://developers.openai.com/api/docs/guides/background)) | The answer comes later, on a request of its own, so nothing settles its usage and its cost. `background: false` passes |
| `fallbacks` | Anthropic Messages, also in a body of InvokeModel and in the `additionalModelRequestFields` of Converse ([source](https://platform.claude.com/docs/en/build-with-claude/refusals-and-fallback)) | The provider may answer from another model than the one that the `AIModel` has chosen, at another price and perhaps in another region. The candidates of the `AIModel` are the way to fall back ([Model routing](#model-routing)) |
| `moderation.model` | Chat Completions and Responses of `openai` ([source](https://developers.openai.com/api/docs/guides/moderation)) | The provider calls a second model, which the `AIModel` does not list. It takes no `moderation` without that field, so moderation is for the operator to set up ([Guardrail hooks](#guardrail-hooks)) |
| `model` and `svg.model` of a tool that the provider runs, such as `image_generation` | Responses ([source](https://developers.openai.com/api/docs/guides/tools-image-generation)) ([source](https://developers.openai.com/api/docs/guides/image-generation)) | The tool works with a model of the client's choice, at the price of that model. Without the field the provider chooses |
| `model` of a tool that the provider runs, such as the advisor | Anthropic Messages, also in a body of InvokeModel and in the `additionalModelRequestFields` of Converse ([source](https://platform.claude.com/docs/en/agents-and-tools/tool-use/advisor-tool)) | As above. The advisor does not work without the field, so no client can have one |
| `model_name` in an entry of `guardrails` | Chat Completions of `mistral` ([source](https://docs.mistral.ai/openapi.yaml)) | The provider moderates with a model of the client's choice. Without the field it has one of its own |
| `routingConfig` and `modelConfig` of `generationConfig` | Gemini on Vertex AI ([source](https://docs.cloud.google.com/gemini-enterprise-agent-platform/reference/rest/Shared.Types/GeminiExample#GenerationConfig)) | The provider may answer from another model than that of the path |
| `modelName` of a ranking in the tool `retrieval` | Gemini on Vertex AI ([source](https://docs.cloud.google.com/vertex-ai/generative-ai/docs/rag-engine/retrieval-and-ranking)) | A model of the client's choice ranks what the tool finds, at a price of its own |
| `billing_policy.bill_to`, unless it is `self` | Anthropic Messages, also in a body of InvokeModel and in the `additionalModelRequestFields` of Converse ([source](https://platform.claude.com/docs/en/manage-claude/oauth-apps/linked-billing)) | A customer of the operator pays for the request |
| `inference_geo`, for an `AIModel` with `allowedRegions` | Anthropic Messages, also in a body of InvokeModel and in the `additionalModelRequestFields` of Converse ([source](https://platform.claude.com/docs/en/manage-claude/data-residency)) | The client chooses where the provider runs the model ([Data residency routing](#data-residency-routing)) |
| `projectIdentifier`, for InvokeModel in `x-amzn-bedrock-projectidentifier` | Bedrock Converse ([source](https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_Converse.html)) and InvokeModel ([source](https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_InvokeModel.html)) | The request belongs to a project that the operator has not chosen |
| `guardrailIdentifier` as an ARN, for InvokeModel and in the API of `openai` in `x-amzn-bedrock-guardrailidentifier` | Bedrock Converse ([source](https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_GuardrailConfiguration.html)), InvokeModel ([source](https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_InvokeModel.html)), Chat Completions and Responses at Bedrock ([source](https://docs.aws.amazon.com/bedrock/latest/userguide/inference-chat-completions.html)) | An ARN may name the guardrail of another account ([source](https://docs.aws.amazon.com/bedrock/latest/userguide/guardrails-resource-based-policies.html)). An ID names one of the operator's account and passes, since a guardrail of a request only adds to those that the account enforces ([source](https://docs.aws.amazon.com/bedrock/latest/userguide/guardrails-enforcements.html)) |
| `bucketOwner` of an `s3Location` | Bedrock Converse ([source](https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_S3Location.html)) | It is the ID of another account, whose bucket the provider reads |
| `modelArmorConfig` | Gemini on Vertex AI ([source](https://docs.cloud.google.com/model-armor/model-armor-vertex-integration)) | Its templates belong to a project, and they take the place of the floor settings that the operator's project has |
| `outputConfig.outputUriPrefix`, and `gcsUri` of a format in `responseFormat` | Gemini on Vertex AI ([source](https://github.com/googleapis/python-genai/blob/main/google/genai/types.py)) ([source](https://docs.cloud.google.com/gemini-enterprise-agent-platform/reference/rest/Shared.Types/GeminiExample#VideoResponseFormat)) | The provider writes the media of the answer to a bucket of the client's choice |
| `datastore`, `dataStore`, `engine`, `ragCorpora`, `ragCorpus` and `ragFileIds` in the tool `retrieval` | Gemini on Vertex AI ([source](https://docs.cloud.google.com/gemini-enterprise-agent-platform/reference/rest/Shared.Types/GeminiExample#Retrieval)) | They name data by its project, which may be another than the operator's, and the provider reads it with the rights of the operator |
| `apiKeySecret`, `apiKeySecretVersion`, `credentialSecret`, `serviceAccount`, `googleServiceAccountConfig`, and an `authType` that stands for a service account, in the tools `retrieval` and `googleMaps` | Gemini on Vertex AI ([source](https://github.com/googleapis/python-genai/blob/main/google/genai/types.py)) | The provider reads a secret of a project, or acts as a service account, for an endpoint of the client's choice |

What the client holds itself passes, such as the URL and the token of its own MCP server, or the key and the endpoint of its own search. The ID of stored state, such as a `cachedContent`, passes on a Route without an auth-class Policy; [Shared provider accounts](#shared-provider-accounts) says which ones pass on any other. A field that a provider adds after the release was built passes like any other that the Node does not know.

**A guardrail that the client names.** The runtime endpoints of Amazon Bedrock speak the API of `openai` as well, and take the guardrail of a request from its header, in `x-amzn-bedrock-guardrailidentifier`, `x-amzn-bedrock-guardrailversion` and `x-amzn-bedrock-trace` ([source](https://docs.aws.amazon.com/bedrock/latest/userguide/inference-chat-completions.html)) ([source](https://docs.aws.amazon.com/bedrock/latest/userguide/bedrock-mantle.html)). Another provider of that API answers without the guardrail and does not say so. A request for Chat Completions or Responses that names one therefore goes to the candidates that run it, and to no other:

| Candidate | Where it gets the guardrail |
|---|---|
| Of dialect `openai`, with a `baseUrl` whose host name is one that AWS gives a runtime endpoint, such as `bedrock-runtime.eu-west-1.amazonaws.com` | In the same fields |
| Of dialect `bedrock`, on the façade | In the [`guardrailConfig`](#façade-requests) of its body, and none of it in the header |
| Any other | Nowhere: it is passed over ([Model routing](#model-routing)). Where no candidate is left, the client gets 400 `RZ-AI-002` with the name of the field |

On both surfaces the fields are held to the rules of [InvokeModel](#invokemodel), before the first candidate is picked. An ID goes with a version and a version with an ID, as that API wants them ([source](https://docs.aws.amazon.com/bedrock/latest/userguide/inference-chat-completions.html)), so one without the other is refused too. A trace alone names no guardrail, and stays with the Node.

What a Policy of the Upstream makes of these fields goes out with the attempt as it has set it, an ARN too, and for `bedrock` in the body as well. A candidate is passed over for the guardrail of the client alone.

The models of one Upstream may speak several dialects, and then it has the API of each. A request belongs to the model that it names, and the Node reads it in the dialect of that model: `openai` and `mistral` have the paths of Chat Completions and of embeddings in common, but not every field. A model whose dialect has no operation at the path is `RZ-AI-001`, like a name that the Upstream does not list. The model list names no model, so it goes to the first candidate of the first model, in the order of their names, whose dialect has one at the path.

Of the header of a provider's answer the client gets only the fields below, on both surfaces. They are those that the SDKs read, and those about this one request. The organization, project and workspace of the account, the state of its rate limits, which all its callers share, cookies, trailer fields and everything else stay with the Node. The Policies of the Upstream see the same fields, and what they set themselves reaches the client. An answer that the façade translates carries none of them, but the header of the body that the Node has made.

| Field | What it says | Source |
|---|---|---|
| `content-type`, `content-length`, `content-encoding` | How to read the body | ([source](https://www.rfc-editor.org/rfc/rfc9110.html#section-8)) |
| `retry-after`, `retry-after-ms`, `x-should-retry` | Whether and when to ask again | ([source](https://github.com/openai/openai-python/blob/main/src/openai/_base_client.py)) ([source](https://platform.claude.com/docs/en/api/errors)) ([source](https://github.com/mistralai/client-python/blob/main/src/mistralai/client/utils/retries.py)) |
| `x-amzn-errortype` | The exception of an AWS API | ([source](https://github.com/smithy-lang/smithy/blob/main/docs/source-2.0/aws/protocols/aws-restjson1-protocol.rst)) |
| `x-request-id` of OpenAI, `request-id` of Anthropic, `x-amzn-requestid` of AWS | Which request this was, for the support of the provider | ([source](https://developers.openai.com/api/reference/overview)) ([source](https://platform.claude.com/docs/en/api/overview)) |
| `openai-processing-ms`, `openai-version` | How long it took, and which version of the API answered | ([source](https://developers.openai.com/api/reference/overview)) |
| `x-amzn-bedrock-content-type`, `x-amzn-bedrock-performanceconfig-latency`, `x-amzn-bedrock-service-tier` | What the chunks of a stream of InvokeModel hold, and with which latency and in which tier Bedrock has answered | ([source](https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_InvokeModelWithResponseStream.html)) |
| `x-amzn-bedrock-input-token-count`, `x-amzn-bedrock-output-token-count`, `x-amzn-bedrock-cache-read-input-token-count`, `x-amzn-bedrock-cache-write-input-token-count`, `x-amzn-bedrock-invocation-latency` | The tokens that Bedrock has counted for a document of InvokeModel, where clients read them, and how many milliseconds the model took. The Node itself goes by the usage in the message | ([source](https://github.com/langchain-ai/langchain-aws/blob/main/libs/aws/langchain_aws/llms/bedrock.py)) ([source](https://github.com/DataDog/dd-trace-py/blob/main/ddtrace/contrib/internal/botocore/services/bedrock.py)) |

Three APIs need rules of their own, and those of [InvokeModel](#invokemodel) have a section. A Gemini path has the version `v1` or `v1beta`. A content block, a source and a tool entry of Converse are unions ([source](https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_ContentBlock.html)), so one with two members is `RZ-AI-002`, and removing a marker never removes content with it. Bedrock adds `additionalModelRequestFields` to what the model gets ([source](https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_Converse.html)), so a cap, a choice count, a beta, a tool, a cache marker, `fallbacks`, `billing_policy` or `inference_geo` counts there as in its own place.

A reason to stop for which the façade fails the attempt, such as Bedrock `malformed_tool_use`, reaches a native client as it is, since its API has a word for it. Only `finish_reason: error`, with which `mistral` reports a failure of its own, fails the attempt there too.

### Streaming

The façade streams SSE; native passthrough keeps each provider's framing (SSE, AWS event stream, NDJSON, or the JSON array of a Gemini stream without `alt=sse`), one `onChunk` call per event, message, line or element, each at most `limits.maxChunkBytes` ([Streaming](03-data-plane.md#streaming)). A longer one ends the stream with `RZ-RT-013`; before the first content event the next candidate is tried instead, and 502 `RZ-RT-013` is the answer only where none is left.

For `ai` Upstreams, headers commit at the first content event (per API, below), never at `message_start`, `ping` or a usage-only chunk. Earlier events are held, reserved from `maxBufferedBytes`, and beyond 64 KiB (target) the attempt commits early; what the first two events of a [translated stream of Responses](#façade-answers-of-responses) repeat of the request does not count. Fallback on held events belongs to `onUpstreamResponseHeaders`, and `onResponse` runs at commit. `perTryTimeout` bounds the wait, during which the client receives nothing (OQ-data-plane-10).

A native answer that is one JSON document commits at the first byte of that document, and a failure behind it cuts the document off. Blank lines that a provider sends before it while its model works ([source](https://api-docs.deepseek.com/quick_start/rate_limit)) are no content: they stay with the Node, count against `limits.maxResponseBodyBytes`, and a failure behind them still falls back. An answer that begins with anything but a JSON object, such as the page of a proxy, is none, and falls back as a stream error before content does.

**Answers read whole.** The Node holds some answers to their end, within `limits.maxResponseBodyBytes` (`RZ-AI-013` beyond), and commits them only then, so a failure anywhere in them falls back, and so does a content-policy refusal at the end of a stream under `contentPolicyFallback: true`. These are a document behind the façade or under `contentPolicyFallback: true`, the answer of a composition step, and any answer that a Policy reads whole in `onResponse` or, on the Upstream, in `onUpstreamResponseBody`. An answer that fails while a Policy of the Upstream reads it goes to nobody, whatever that Policy or its `failureMode` makes of it, and the answer of the next candidate goes through the same Policies. A stream that the Node still holds at the Route `timeout` ends the request with 504 `RZ-RT-034`.

Gateway-added time to first token for bodies up to 16 KiB, excluding State Store, embedding, provider and estimator time: 1 ms or less at p99 (target); parsing, translation and estimation add per-KiB costs (hypothesis).

### Error answers

An error that the Node itself answers on an AI Route is the problem document of the [Error response format](03-data-plane.md#error-response-format), with those members in front of its own in which the client's API has an error, since the SDK of a provider reads no others. They say `<title>: <detail> (<code>)` and the API's own word for the status, such as `rate_limit_error`, `RESOURCE_EXHAUSTED` or `ThrottlingException` for 429. The media type stays `application/problem+json`. After commit the same document ends the stream in an event of its framing, while a JSON document that has begun can only be cut off, and so is a stream that is still open at the deadline of a Drain or when the grace period of its snapshot ends ([Early end of an event stream](07-multi-protocol.md#early-end-of-an-event-stream)).

| API | Members in front | Event that ends a stream | Source |
|---|---|---|---|
| Chat Completions, façade included | `error` with `message`, `type`, `param`, `code`; for `mistral` also `object`, `message`, `type`, `param`, `raw_status_code` | SSE event `error` | ([source](https://developers.openai.com/api/docs/guides/error-codes)) ([source](https://docs.mistral.ai/resources/error-glossary)) |
| Responses, façade included | `error` as above; in a stream also `type: error`, `sequence_number`, `message`, `param` | SSE event `error` | ([source](https://github.com/openai/openai-python/blob/main/src/openai/types/responses/response_error_event.py)) |
| Anthropic Messages | `type: error`, `error` with `type`, `message` and `details.error_code`, `request_id` | SSE event `error` | ([source](https://platform.claude.com/docs/en/api/errors)) |
| Gemini | `error` with `code`, `message`, `status` | SSE event without a name, since Google's SDKs read no error in a named one; without `alt=sse` one more element and the end of the array | ([source](https://aistudio.google.com/docs/api-errors)) ([source](https://github.com/googleapis/js-genai/blob/main/src/_api_client.ts)) ([source](https://github.com/googleapis/python-genai/blob/main/google/genai/_api_client.py)) |
| Bedrock Converse and InvokeModel | `message`, with the exception in the header `x-amzn-errortype` | Exception message | ([source](https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_Converse.html)) ([source](https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_ConverseStreamOutput.html)) ([source](https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_InvokeModel.html)) ([source](https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_ResponseStream.html)) |
| Ollama | `error`, a string | Line | ([source](https://docs.ollama.com/api/errors)) |

`param` is the field that a refusal names, and `sequence_number` goes on from the last event that the client got.

A closing snapshot ends a stream with such an event as well, and `RZ-RT-014` is the code in the event and in the access record. Other event streams get a `retry` hint instead ([Early end of an event stream](07-multi-protocol.md#early-end-of-an-event-stream)), but nobody can take up a completion where it stopped. A Drain lets the stream go on to its own end, until the Drain deadline.

### Memory of AI traffic

Whatever the Node allocates for a request or an answer, temporary copies included, it reserves from `limits.maxBufferedBytes` first, piece by piece as the work goes and at the size that each piece takes in memory ([Bounded resources](03-data-plane.md#bounded-resources)). All of it is within a bound that the Node knows before it starts: work that would need more ends with an error instead of a larger allocation, and most work ends far below it. What the Node notes of a body or a frame may take 4 times the limit that it arrived under (target), the factor of values decoded for CEL ([Body buffering and limits](02-configuration-model.md#body-buffering-and-limits)). It gives back what it has read of a body as soon as a Policy puts another one in its place.

| Work | Bound | Need |
|---|---|---|
| Decode a request | 4 times `limits.maxRequestBodyBytes`, and 16 KiB while its tokens are counted (target) | Next to nothing for long texts, twice the body for messages of 200 characters, 20 times the body for the shortest ones (hypothesis) |
| Edit or translate it for one attempt | A cost that the decode yields, and the new body: at most 8 times the client's and 1 KiB (target), for embeddings on `gemini` also 256 bytes and the model's name for each text | Beside the new body less than a tenth of the client's for long texts and media, 3 to 5 times it for many short messages (hypothesis) |
| Read a frame of a stream | 4 times `limits.maxChunkBytes`, and 2 MiB from one frame to the next (target). Where Policies read the event, also its longest text with escape sequences once more without these, if that has over 1 KiB (target) | Several times the length of a short frame (hypothesis) |
| Translate a stream into Responses | What an answer repeats of its request, twice, until it ends; 5 times `limits.maxChunkBytes` for what the model has said, which the last event repeats; and for each event that comes of a frame what a frame takes (target) | Twice the answer, and 4 times it more while the last events are made (hypothesis) |
| Read an answer whole | 4 times `limits.maxResponseBodyBytes` for what stays of it (target); while it reads a stream that it holds, up to 10 times and 2 MiB, one event and the lists that grow included (target) | As a request |
| Compare a request for the Semantic Cache | Its question, 24 bytes for each part, tool and marker of it, and 6 KiB; then the vector, and until the State Store has answered 120 to 192 KiB by the number of dimensions, of which the completion stays (target) | The bound |
| Ask an AIProvider to embed or to moderate texts | 6 times the texts, 128 bytes and the model's name for each, and 4 KiB; up to 512 KiB of that once more on its way out; then 4 times `limits.maxResponseBodyBytes` for what stays of the answer (target) | Twice the texts, and the vectors (hypothesis) |
| Replay an entry of the Semantic Cache as a stream | 1 MiB (target) | 3 to 10 times the answer (hypothesis) |
| Copy an answer for the Semantic Cache | 1 MiB, and 2 MiB more where it keeps the answer as the model gave it (target) | 3 to 8 times the answer (hypothesis) |
| Scan a native answer that nothing reads whole | 2 MiB, whatever the size of the answer (target) | The bound |
| Look for matches in a text | What the detectors keep, at most some 3 MiB with all patterns at their limit, and under `redact` a quarter of the text; both twice for a text in several parts, and in a stream of arguments that are no JSON; a copy of a text in several parts, or of arguments with escape sequences; and the [signed `thinking`](#pattern-and-deny-list-detectors) that waits in a stream, twice while its buffer grows (target) | Less than 16 KiB for a hundred detectors (hypothesis) |
| Replace the matches of a guardrail | 4 times the body, or the frame with the text that has waited, which a chunk of InvokeModel has in base64, and 64 KiB, beside the list of the changes and a copy of the longest text that the body has in pieces or in several parts (target). Before that, for the arguments of a tool call that are a JSON text in a string, 4 times these, and 64 KiB (target). In a stream that the Node holds, up to 12 times the body and 2.2 MiB beside the new one, which has at most twice its length and 32 KiB (target) | The new body, and less than 200 bytes for each match (hypothesis) |

So an attempt for a request of 10 MiB with one long document takes some 11 MiB (hypothesis). A stream that keeps more than 1,024 texts and tool calls open at once (target) ends like one with a frame over `limits.maxChunkBytes`. A string of [`partialArgs`](#arguments-of-tool-calls) that waits for another piece counts as one of them.

A request without room gets 503 `RZ-RT-004`. Once a stream has begun it waits for room, as every stream does ([Streaming](03-data-plane.md#streaming)). Another answer that the client has begun to get ends with that code where the Node has no room to read on.

The Node gives the memory back with the part that it was for: that of a request once the provider has read it, that of an event once the client has it, and the rest at the end of the answer. A stream that waits for its provider therefore holds no event. A step of a composition also holds its own decoded request, with a body that a Policy of its Upstream has made, until its answer is read. What an `aggregate` decodes to reserve for its steps, once for each operation that they may call, goes back before the first of them runs.

### Components inside a Node

*Figure 1: AI gateway components inside Ruralz Gateway; dashed edges are asynchronous or telemetry.*

```mermaid
flowchart LR
    cl["API clients and AI agents"]
    subgraph nodeg["Node: Ruralz Gateway (ruralzd)"]
        lis["Listeners 8080, 8443"]
        rt["Router: AI Route"]
        dec["Surface decoder: strict parse, AIModel resolution, Region check, E and C, maxInputTokens"]
        est["Token estimator (tiktoken-go/tokenizer)"]
        tb["ai.token-budget Filter"]
        gr["ai.guardrail Filter and guardrail Plugins"]
        sc["ai.semantic-cache Filter"]
        mr["Model router (onRoute): candidate when, strategy, Provider Fallback"]
        tr["Dialect translator and in-place editor"]
        upl["Upstream layer: breaker, cooldown, credential at transport"]
        sx["Stream decoder and per-attempt usage extractor"]
        sg["Streaming guard (onChunk)"]
        st["Settlement and cost (onLog)"]
    end
    ss["State Store"]
    cs["stateStore.cache deployment, else the State Store"]
    prov["AIProvider base URLs"]
    emb["Embedding and moderation AIProviders"]
    otel["OpenTelemetry collector"]
    cl --> lis --> rt --> dec --> tb --> gr --> sc --> mr --> tr --> upl --> prov
    dec --> est
    prov --> sx --> sg --> cl
    tb -->|"one atomic reservation"| ss
    gr -->|"declared moderation call"| emb
    sc -->|"declared embedding call"| emb
    sc -->|"one threaded vector query"| cs
    sx --> st
    st -.->|"asynchronous settlement"| ss
    st -.->|"asynchronous cache store"| cs
    st -.->|"gen_ai spans and ruralz_ai metrics"| otel
```

## AIProvider, AIModel and dialect translation matrix

An `AIProvider` is one provider account (`dialect`, `baseUrl`, `credentials`, `allowedBetas`, `region`, `tokenEstimate`, `pricing`). An `AIModel` maps a virtual model to ordered `candidates` (`provider`, `model`, `weight`, `when`) under a `strategy`, with `limits`, `allowedRegions`, `contentPolicyFallback`, `captureContent` and `cache` ([AIModel](02-configuration-model.md#aimodel)). Wire facts per dialect:

| `dialect` | Streaming | Usage fields | Prompt-cache support | Façade translation | Source |
|---|---|---|---|---|---|
| `openai` | SSE `data:` chunks ending `data: [DONE]`; typed events for Responses | Chat: final chunk with `choices: []`, only with `include_usage`; Responses: `response.usage` | Automatic; `prompt_cache_key`; `input_tokens_details.cached_tokens` | Model rewrite; C and `include_usage` written | ([source](https://github.com/openai/openai-python/blob/main/src/openai/types/chat/chat_completion_stream_options_param.py)) ([source](https://developers.openai.com/api/docs/guides/prompt-caching)) |
| `anthropic` | SSE `message_start`, `content_block_*`, `message_delta`, `message_stop`, `ping`, `error` | Input and cache fields in `message_start.message.usage`; cumulative `message_delta.usage` | Explicit `cache_control` (at most 4 breakpoints) or top-level automatic; TTL `5m` or `1h` | System messages to `system`, C to `max_tokens`, `cache_control` kept | ([source](https://platform.claude.com/docs/en/build-with-claude/streaming)) ([source](https://platform.claude.com/docs/en/build-with-claude/prompt-caching)) |
| `gemini` | SSE with `alt=sse` | `usageMetadata`: `promptTokenCount`, `candidatesTokenCount`, `cachedContentTokenCount`, `thoughtsTokenCount`, `toolUsePromptTokenCount` | Implicit (default from 2.5) plus explicit `cachedContents` | Native `generateContent` | ([source](https://ai.google.dev/api/generate-content)) ([source](https://ai.google.dev/gemini-api/docs/caching)) |
| `bedrock` | AWS event stream: `messageStart`, `contentBlockDelta`, `messageStop`, `metadata`; InvokeModel: a `chunk` for each event of `anthropic` | `metadata`: `inputTokens` (uncached only), `outputTokens`, `cacheReadInputTokens`, `cacheWriteInputTokens`; InvokeModel: as `anthropic` | Converse `cachePoint`; InvokeModel `cache_control` for Claude; at most 4 | Converse; `cache_control` becomes `cachePoint` | ([source](https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_ConverseStream.html)) ([source](https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_ResponseStream.html)) ([source](https://docs.aws.amazon.com/bedrock/latest/userguide/prompt-caching.html)) |
| `mistral` | SSE ending `data: [DONE]` | `usage` in the final message, cached tokens in `prompt_tokens_details.cached_tokens` | `prompt_cache_key`; cached tokens billed at 10% | A new body, OpenAI-shaped, `seed` as `random_seed` | ([source](https://docs.mistral.ai/api/)) ([source](https://docs.mistral.ai/openapi.yaml)) |
| `ollama` | NDJSON; `stream` defaults to true | Final `done: true` object: `prompt_eval_count`, `eval_count` | None: `cache_control` unavailable on `/v1/messages` | Its `/v1/` surface with `include_usage` ([source](https://docs.ollama.com/api/openai-compatibility)) | ([source](https://docs.ollama.com/api/chat)) ([source](https://docs.ollama.com/api/anthropic-compatibility)) |

### Native APIs, caps and events

Each row allows the listed operations and query parameters, each parameter once unless the row says otherwise, with fixtures for cap, commit event and usage source. The query goes to the provider as it came. A choice count above 1 (`n`, `candidateCount`) is `RZ-AI-002` on every Route.

| API | Operations forwarded | C written to | First content event | Usage source |
|---|---|---|---|---|
| Chat Completions (`openai`, `mistral`) | `POST /v1/chat/completions`, `/v1/embeddings`; `GET /v1/models`, of `openai` with the query `limit`, `order` and `after` ([source](https://developers.openai.com/api/reference/resources/models/methods/list)), of `mistral` with `provider` and `model` ([source](https://docs.mistral.ai/openapi.yaml)) | `max_completion_tokens` (`openai`) or `max_tokens` (`mistral`), the other removed | First chunk with a `choices` delta | Final chunk |
| Responses (`openai`) | `POST /v1/responses` | `max_output_tokens` | First `response.*.delta` event | `response.usage` in `response.completed` ([source](https://github.com/openai/openai-python/blob/main/src/openai/types/responses/response_completed_event.py)) |
| Anthropic Messages | `POST /v1/messages`; `GET /v1/models`, with the query `limit`, `before_id`, `after_id` and up to three `lifecycle[]` ([source](https://platform.claude.com/docs/en/api/models/list)); each with the query `beta` as `true` alone | `max_tokens`, which also bounds thinking | First `content_block_delta`: text, tool input or thinking | `message_start` plus the last `message_delta.usage` |
| Gemini | `models/{model}:generateContent`, `:streamGenerateContent`, `:embedContent`; `GET models`, with the query `pageSize` and `pageToken` ([source](https://ai.google.dev/api/models#method:-models.list)); each with the query `alt`, `json` or for a stream `sse` | `generationConfig.maxOutputTokens` | First chunk with `candidates[].content.parts` | Last `usageMetadata` |
| Bedrock Converse | `POST /model/{modelId}/converse`, `/converse-stream` | `inferenceConfig.maxTokens` | First `contentBlockDelta` | `metadata` event |
| Bedrock InvokeModel | `POST /model/{modelId}/invoke`, `/invoke-with-response-stream`; [Claude-family bodies only](#invokemodel) | As Anthropic Messages | As Anthropic Messages | As Anthropic Messages |
| Ollama | `POST /api/chat`, `/api/embed`; `GET /api/tags` | `options.num_predict` | First object with `message` content | Final `done: true` object |

`lifecycle[]`, `provider` and `model` filter a list. The Node checks the form alone, as for the parameters that page through one: the names, how often each is there, and that the query is printable ASCII. A value of a filter also has at most 256 bytes (target), the length that the `model` of an `AIModel` may have. What it means is up to the provider.

`beta=true` marks a beta call of the Anthropic SDKs, such as that for Python before 2.3.0 ([source](https://github.com/anthropics/anthropic-sdk-python/blob/main/CHANGELOG.md)). It allows no beta by itself: which ones reach the provider stays a matter of `allowedBetas`.

### InvokeModel

InvokeModel hands its body to the model as it is, so each family of models has a request and an answer of its own behind one path ([source](https://docs.aws.amazon.com/bedrock/latest/userguide/model-parameters.html)). The Node forwards those of Claude models, which are the request and the answer of Anthropic Messages with what Bedrock has around them ([source](https://docs.aws.amazon.com/bedrock/latest/userguide/model-parameters-anthropic-claude-messages-request-response.html)). What this document says of Anthropic Messages therefore holds for InvokeModel too: the cap, the tools, the cache markers, the refused fields, the stored IDs, the texts that a guardrail reads, the usage and the reasons to stop. This section has what is different.

**Body.** `anthropic_version` has to be there, since it tells the body for a Claude model from any other, and `anthropic_beta` lists the betas. The path names the model and asks for a stream, so a `model` or a `stream` in the body is `RZ-AI-002`, like the `prompt` and the `max_tokens_to_sample` of Text Completions, the older body of Claude models ([source](https://docs.aws.amazon.com/bedrock/latest/userguide/model-parameters-anthropic-claude-text-completion.html)). `amazon-bedrock-guardrailConfig` has settings of the guardrail that the header names, and passes ([source](https://docs.aws.amazon.com/bedrock/latest/userguide/guardrails-tagging.html)).

**Models.** The Node goes by the `model` of a candidate, and passes over one that takes no such body before it asks for a credential ([Model routing](#model-routing)):

| `model` of the candidate | A request of InvokeModel |
|---|---|
| An ID or an ARN with `anthropic.claude` in it, such as the inference profile of a Region group ([source](https://docs.aws.amazon.com/bedrock/latest/userguide/inference-profiles-support.html)) | Goes to it |
| The ARN of an `application-inference-profile`, a `provisioned-model`, a `custom-model-deployment` or a `prompt-router`, which does not say its model ([source](https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_InvokeModel.html)) | Goes to it, since the operator knows what it stands for, and Bedrock refuses the body where that is no Claude model |
| The ARN of a stored prompt, whose messages the Node does not see ([source](https://docs.aws.amazon.com/bedrock/latest/userguide/prompt-management-test.html)) | Passes it over |
| Any other, such as the model of another vendor, an `imported-model` or an endpoint of SageMaker | Passes it over |

**Header fields.** InvokeModel has in its header what Converse has in its body ([source](https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_InvokeModel.html)). These fields reach the provider with a request of InvokeModel, and with no other but for [the guardrail of a client of `openai`](#native-passthrough):

| Field | Values that pass |
|---|---|
| `x-amzn-bedrock-accept` | `application/json`, `application/*` and `*/*`, since a Claude model answers in nothing but JSON |
| `x-amzn-bedrock-guardrailidentifier` | The ID of a guardrail, and no ARN ([Native passthrough](#native-passthrough)) |
| `x-amzn-bedrock-guardrailversion`, `x-amzn-bedrock-trace`, `x-amzn-bedrock-performanceconfig-latency`, `x-amzn-bedrock-service-tier` | A plain word: letters, digits and `._-/:+~`, at most 128 characters (target). Which words there are is up to the provider |
| `x-amzn-bedrock-request-metadata` | A JSON object of plain words, under which Bedrock records the request in the logs of the account: at most 8,500 bytes, and 256 characters for a name or a value ([source](https://docs.aws.amazon.com/bedrock/latest/userguide/cost-mgmt-request-metadata.html)). No guardrail reads a header field, so none may hold a text |

Another value, a field that is there twice, and any other field of the name `x-amzn-bedrock-*` are 400 `RZ-AI-002`, and the detail names the field, such as `header.x-amzn-bedrock-trace`: a client whose guardrail or setting was dropped in silence would not know. A step of a `composition` that calls InvokeModel sends these fields of its client too, under the same rules. What a Policy of the Upstream sets goes out as it has set it.

**Answers.** Bedrock adds these members to the message, in a stream to its last events:

| Member | Meaning |
|---|---|
| `amazon-bedrock-guardrailAction` ([source](https://docs.aws.amazon.com/bedrock/latest/userguide/guardrails-test.html)) | `INTERVENED` says that a guardrail of the request, or one that the account enforces, has stepped in. The answer then counts as ended by it, as one of Converse with `guardrail_intervened` does, whatever its `stop_reason` says |
| `amazon-bedrock-trace` ([source](https://docs.aws.amazon.com/bedrock/latest/userguide/guardrails-test.html)) | What that guardrail has found, for a client that asked for it. It quotes the prompt and the answer, so the detectors of an `ai.guardrail` read it as text |
| `amazon-bedrock-invocationMetrics` ([source](https://github.com/aws-samples/anthropic-on-aws/blob/main/notebooks/claude_prompt_caching_on_bedrock/claude_prompt_caching_on_bedrock.ipynb)) | What Bedrock has counted and measured. The Node goes by the usage in the message |

**Streams.** A stream is an AWS event stream in which each message named `chunk` has one event of Anthropic Messages, as base64 in the member `bytes` of a JSON object ([source](https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_ResponseStream.html)) ([source](https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_PayloadPart.html)). A message goes on as the same bytes, padding included. Only where a guardrail redacts a text, or gives out one that it has held, does the Node write the event, its base64 and the checksums of that message anew. `limits.maxChunkBytes` counts the whole message, of which the base64 leaves the event three quarters at most.

An error comes as an exception of the event stream, or as an `error` event in a chunk, and both are failures of the provider ([Provider Fallback](#provider-fallback)). A chunk without `bytes`, and a message of another name, go on to the client. Beside `bytes` a chunk may have numbers, plain words and padding. One that says more there, where nobody reads it, is a stream error, and so is one whose `bytes` is no base64 or holds no JSON.

## Model routing

Model routing runs in `onRoute`. Body-dependent criteria choose only among the `AIModel`'s candidates, never another Route (pack section 4):

1. Evaluate each candidate's `when` once (CEL over base variables, `ai` and `region`, the Node's own Region; [ADR-0019](../adr/0019-expressions-authorization-comprehension-stop.md)). A candidate without one, or whose `when` is true, is eligible; a runtime error skips the candidate and counts in `ruralz_upstream_cel_errors_total` with the field `when`. With `region`, Nodes in several Regions share one `AIModel` and each calls the provider Region nearest to it.
2. Order the eligible candidates by `strategy` and attempt the first. One whose breaker is open or that is cooling is passed over whenever a candidate is picked, so it can still get its turn later in the same request.
3. Write the request for the candidate. One that cannot take it, since its dialect cannot express a façade request, its model does not go with [InvokeModel](#invokemodel) or its provider does not run [the guardrail that the client names](#native-passthrough), gets no attempt and counts in `ruralz_ai_unfit_candidates_total`, and the next one is picked. Where no eligible candidate can take the request, the client gets 400 `RZ-AI-002` with what the first of them refused.

| `strategy` | Order of attempts | Signal |
|---|---|---|
| `fallback` | List order | None |
| `weighted` | First pick random by `weight`, then list order | `weight` |
| `latency` | Ascending time to first token | Node-local decaying average; 5% of first picks explore (hypothesis) |
| `cost` | Ascending estimated cost of E input plus C output tokens | `pricing`, unpriced last; priced candidates in two currencies are RZ-CFG-056 |

- **`weighted`.** A candidate without `weight` counts as 1. The first pick follows the weight rule of [Load balancing](09-traffic-management-and-resilience.md#load-balancing): weight 0 is never picked while another candidate that can be asked weighs more, and where all of them weigh 0 each has the same chance. A first pick that gets no attempt is drawn again among the others.
- **`latency`.** The time to first token runs from sending the request to the first content event, or, where the answer is one document, to the first byte of that document. The blank lines that some providers send while the model works are not part of it ([source](https://api-docs.deepseek.com/quick_start/rate_limit)). A Node averages streams and documents apart, orders a request by the averages of its own kind, and lets each sample lose half its weight every 5 minutes (target). Candidates without a sample come last, in list order. A first pick that explores goes to any candidate but the fastest, each with the same chance.
- **`cost`.** A candidate is priced when `pricing` holds its model. Without an output cap, C counts as 0. Candidates of equal cost keep their list order.

**Content after an early commit.** A stream that commits after 64 KiB (target) without content ([Streaming](#streaming)) gives its candidate a sample when its first content event comes, with the time until then, and none if no content comes. An example is a stream of Responses from `openai`, whose first two events repeat long `instructions` or `tools` of the request ([source](https://developers.openai.com/api/reference/resources/responses/streaming-events)). The Node reads a stream no faster than its client takes it, so a client that takes longer for these events than the model does to begin adds to that time.

**Candidates that hang.** An attempt may end before commit without any content. One that `perTryTimeout` or a `timeout` has ended counts with the time it took, when that is longer than the average of its candidate. A candidate that hangs thus loses its place under `latency` before its breaker opens. One that another failure, the client or a Drain has ended counts for nothing.

**State on the Node.** Averages and [cooldowns](#provider-fallback) belong to a candidate on one Node: its `AIModel`, `name` and `model`, and its account, which is the `AIProvider`'s name, `dialect`, `baseUrl` and `credentials`. Every Upstream that serves the `AIModel` shares them. A Revision that changes anything else, such as a `weight` or a price, keeps them, and one that changes the model or the account starts anew. The Node forgets them with the last snapshot that names the candidate.

`retries` and `circuitBreaker` apply per candidate, so a request makes at most (`retries.attempts` + 1) x candidates attempts. `limits.maxAttempts` caps the attempts of one request over all candidates; where an `AIModel` leaves it unset, a Route with `ai.token-budget` allows 2 (target), since every attempt that loses its usage costs R ([Settlement](#settlement)). A request that reaches the cap without an answer fails with `RZ-AI-005`, with `RZ-AI-011` where the prompt was too long for each candidate tried, or with the refusal of a provider that gave one for its content policy ([Provider Fallback](#provider-fallback)).

Each candidate has a runtime of its own, whose one Endpoint is the host of `baseUrl`, with its own connections, breaker and health. `/debug/upstreams` lists it as `<upstream>/<AIModel>/<candidate>` ([Admin endpoints](03-data-plane.md#admin-endpoints)), while the metrics of the Upstream count its candidates together. The `timeout` of the Upstream bounds the wait for the response header over all of them. An attempt goes to the path of its API behind the path of `baseUrl`, by the rule for the [count endpoints](#authoritative-usage-and-estimates). Where a provider answers with an error status, the Policies of the Upstream, `retryOn` and `failureWhen` see that status and the header, but never the body, which may quote the prompt.

### Provider Fallback

Provider Fallback moves a request to the next eligible candidate after a fallback-class failure, only before commit; after commit a failure ends the stream with `RZ-AI-009`, because bytes already sent to the client cannot be retracted. Abandoned attempts are cancelled at once ([Settlement](#settlement)).

Fallback trigger matrix ("if exhausted" means no eligible candidate remains or `limits.maxAttempts` is reached, `RZ-AI-005`):

| Error class | Example signals | Retry same candidate | Provider Fallback | Fail to client |
|---|---|---|---|---|
| Connect, TLS or reset before headers | `error.kind` | Yes, per `retryOn` | Yes, after retries | If exhausted |
| Provider rate limit | 429, `anthropic-ratelimit-*`; Bedrock `throttlingException` ([source](https://platform.claude.com/docs/en/api/rate-limits)) ([source](https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_ConverseStream.html)) | No; candidate cools until reset | Yes | If exhausted |
| Provider spend cap | Anthropic `enforced_spend_limit_reached`, no `retry-after` ([source](https://platform.claude.com/docs/en/api/rate-limits)) | No; candidate cools | Yes | If exhausted |
| Provider server error | 5xx | Yes, per `retryOn` | Yes | If exhausted |
| Timeout or stream error before content | `perTryTimeout`, Anthropic `error`, Bedrock `modelStreamErrorException` | No | Yes | If exhausted |
| Provider credential failure | 401 or 403; a credential the Node cannot obtain (`RZ-AUTH-020`); each one [alerts](10-observability.md#alert-rules) | No | Yes | If exhausted |
| Context window exceeded | Input too long | No | Yes | If exhausted; as `RZ-AI-011` when it was the last failure of each candidate tried |
| Unknown model | 404 that names the model | No | Yes | If exhausted |
| Invalid request | Other 4xx | No | No | Yes, `RZ-AI-011` |
| Content-policy refusal | Safety block before any content (below) | No | Only with `contentPolicyFallback: true` | Yes; an error as `RZ-AI-012` |
| Local decision | `RZ-AI-001`, `RZ-AI-003`, `RZ-AI-006`, `RZ-AI-010`, `RZ-AI-015` | No | No | Yes, no provider call |
| Failure after commit | Reset, stream error, timeout | No | No | Stream ends, `RZ-AI-009` |

Cooldowns honor `retry-after` and reset headers; they and breakers stay Node-local (P3, P4), so in a brownout each Node pays about one failed attempt per cooldown (hypothesis).

**Signals.** The provider's own words say what an error is, and its status only where they do not: Anthropic reports a spend cap as a `rate_limit_error` with a code beside it, OpenAI one as 429. The classes are tried in the order of this table, so a word for one certain cause wins over one for many. An error on the provider's side that an event of a stream reports is one before content. The type `api_error` says no more than the status beside it, since the OpenAI endpoints of Ollama give it to every error but a bad request and a model that is not there ([source](https://github.com/ollama/ollama/blob/main/openai/openai.go)).

| Error class | Words | Status |
|---|---|---|
| Content-policy refusal | `content_filter`, `content_filtered`, `ResponsibleAIPolicyViolation`, codes that end in `_policy` or `_policy_violation`, `invalid_prompt` where the message speaks of a policy | None |
| Provider spend cap | `insufficient_quota`, `credit_balance_exhausted`, `billing_error`, codes for a spend or usage limit that is reached, `billing_*` of `mistral`, and Anthropic's message about a limit its customer has set | 402 |
| Context window exceeded | `context_length_exceeded`, `invalid_request_prompt_too_long`, `request_too_large`, and the messages of Anthropic, Google, Bedrock and Ollama | 413 |
| Unknown model | `model_not_found`, `invalid_model`, `ResourceNotFoundException`, `DeploymentNotFound`, Bedrock's message about an invalid model identifier, and `not_found_error` or `NOT_FOUND` with a message about a model | 404 with a message about a model |
| Provider credential failure | `authentication_error`, `permission_error`, `invalid_api_key`, `API_KEY_INVALID`, `UNAUTHENTICATED`, `PERMISSION_DENIED`, `FAILED_PRECONDITION`, `AccessDeniedException` and AWS's other names for one | 401, 403 |
| Provider rate limit | `rate_limit_error`, `rate_limit_exceeded`, `rate_limited`, `slow_down`, `RESOURCE_EXHAUSTED`, `ThrottlingException`, `ServiceQuotaExceededException`, `ModelNotReadyException` | 429 |
| Provider server error | `server_error`, `overloaded_error`, `INTERNAL`, `UNAVAILABLE`, `InternalServerException` and the like | 5xx, 408, 499 |
| Invalid request | Any other | Other 4xx |

Sources: OpenAI ([source](https://developers.openai.com/api/docs/guides/error-codes)), Anthropic ([source](https://platform.claude.com/docs/en/api/errors)), Google ([source](https://aistudio.google.com/docs/api-errors)), AWS ([source](https://docs.aws.amazon.com/bedrock/latest/userguide/troubleshooting-api-error-codes.html)), Mistral ([source](https://docs.mistral.ai/resources/error-glossary)) and Ollama ([source](https://docs.ollama.com/api/errors)).

**Cooldowns.** A cooldown starts when the attempt ends and lasts as long as `retry-after-ms` or `retry-after` says, as a number or a date. Without them it ends at the last `anthropic-ratelimit-*-reset` of a limit that has nothing remaining, or after the `retryDelay` in a Google error. OpenAI's `x-ratelimit-reset-*` say when a limit is full again ([source](https://developers.openai.com/api/docs/guides/rate-limits)), not when to come back, so they set none. Where the provider names no time, as for a spend cap, the candidate cools for the `circuitBreaker.openDuration` of its Upstream, and with `0s` not at all. No cooldown is longer than a year (target), and of two the one that ends later counts.

Each candidate cools on its own, also beside another on the same account, since providers limit each model apart ([source](https://platform.claude.com/docs/en/api/rate-limits)) ([source](https://developers.openai.com/api/docs/guides/rate-limits)). A spend cap of the whole account therefore costs each of its candidates one failed attempt.

**When to come back.** A client that gets `RZ-AI-004` or `RZ-AI-005` because every candidate that could have taken its request is at a rate limit or a spend cap also gets `retry-after`: the seconds until the first of them stops cooling, rounded up and at least 1. A candidate could not have taken the request where its `when` is not true, or its dialect or its model does not go with it. There is no `retry-after` when anything else has stopped one of them, such as another failure, an open breaker or `limits.maxAttempts`, or when nobody knows the time, as behind a limit that names none under `openDuration: 0s`. The field comes on both surfaces, beside the error in the form of the client's API, and with the error of a composition step that the client gets. It tells the client nothing else of the limits or of the requests of other callers.

**Prompts that are too long.** The next candidate may have a larger context window, so the request goes on to it. When this was the last failure of each candidate tried, the client gets 400 `RZ-AI-011`, whose `detail` says that the prompt is too long, since the same request would fail again. With other failures among them the code stays `RZ-AI-005`.

**Content-policy refusals.** A refusal is an error status that the provider puts down to its content policy, or an answer that ends for that reason without any content, such as Anthropic `stop_reason: refusal` ([source](https://platform.claude.com/docs/en/test-and-evaluate/strengthen-guardrails/handle-streaming-refusals)), Gemini `promptFeedback.blockReason` ([source](https://github.com/googleapis/googleapis/blob/master/google/ai/generativelanguage/v1beta/generative_service.proto)) or Bedrock `stopReason: content_filtered` ([source](https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_Converse.html)). The client gets it at once: an error status as 400 `RZ-AI-012`, an answer as the provider gave it. With `contentPolicyFallback: true` the Node tries the next candidate first, and answers that way only when no candidate answers, with the last refusal of several. A candidate that calls the request invalid ends it with `RZ-AI-011` even then.

The field is opt-in per `AIModel`, since the next provider may answer what the first one refused. It never bypasses a guardrail: a block by `ai.guardrail` or by a guardrail the request itself configures, `stopReason: guardrail_intervened` of Bedrock Converse or `amazon-bedrock-guardrailAction: INTERVENED` of InvokeModel, is no refusal of this kind. A refused attempt that reports usage is charged like any other.

*Figure 2: AIModel routing and Provider Fallback for one request.*

```mermaid
flowchart TD
    A["Surface decoder at the start of onRequestBody: strict parse"] --> B{"model names an AIModel in the Upstream ai.models?"}
    B -- "no" --> X1["Reject with RZ-AI-001"]
    B -- "yes" --> R{"allowedRegions unset, or naming this Node's Region?"}
    R -- "no" --> X7["Reject with RZ-AI-015"]
    R -- "yes" --> C{"E and C computed: E within limits.maxInputTokens?"}
    C -- "no" --> X2["Reject with RZ-AI-003, nothing reserved"]
    C -- "yes" --> P["onRequestBody Policies: reserve R, guardrails, Semantic Cache lookup"]
    P --> D["onRoute: evaluate candidate when, order by strategy, skip open breakers and cooling candidates"]
    D --> E{"Eligible candidate left?"}
    E -- "none at all" --> X3["Fail with RZ-AI-004"]
    E -- "none after fallbacks, or maxAttempts reached" --> X4["Fail with RZ-AI-005"]
    E -- "none, and the prompt too long for each one tried" --> X9["Reject with RZ-AI-011"]
    E -- "none that can take the request" --> X8["Reject with RZ-AI-002"]
    E -- "yes" --> F["Translate to the candidate dialect and write C"]
    F -- "the candidate cannot take it" --> E
    F -- "written" --> G["Attempt on the AIProvider"]
    G --> H{"Outcome before commit"}
    H -- "first content event" --> I["Commit headers, stream with onChunk"]
    H -- "retryable, attempts left" --> G
    H -- "fallback class" --> J["Cancel attempt, record fallback, cool the candidate on this Node"]
    J --> E
    H -- "fail class" --> X5["Fail with the mapped RZ-AI code"]
    I --> K{"Failure after commit?"}
    K -- "yes" --> X6["End stream with RZ-AI-009, no fallback"]
    K -- "no" --> L["onLog: settle usage and cost per attempt"]
    X6 --> L
```

## Token accounting

### Authoritative usage and estimates

These rules implement [ADR-0014](../adr/0014-ai-api-surface.md) and pack 8.9 ([Token Budgets](../_meta/foundation-pack.md#89-token-budgets-adr-0014)):

1. Provider-reported usage is authoritative for settlement, cost and every export.
2. Tokenizer counts serve only E and the streaming guard, and are never billed.
3. C is the smaller of the client's cap field and `limits.maxOutputTokens`, or whichever of the two is set; R = E + C.

A client cap above `limits.maxOutputTokens` is lowered, never refused, and the client sees the provider's ordinary length stop. Embeddings and a model list have no output, so their C is 0. An Anthropic request with a fixed thinking budget that is not below the lowered C is refused by the provider ([source](https://platform.claude.com/docs/en/build-with-claude/extended-thinking)) with `RZ-AI-011`.

`tiktoken-go/tokenizer` embeds OpenAI encodings only ([source](https://pkg.go.dev/github.com/tiktoken-go/tokenizer)); Anthropic publishes no tokenizer ([source](https://platform.claude.com/docs/en/build-with-claude/token-counting)). So the text part of E is the `o200k_base` count times the largest `tokenEstimate` ratio among the `AIModel`'s candidates, rounded up. A provider's `models[]` entry wins over its `ratio`, and a ratio nobody set is 1.0. No count endpoint runs on the request path. The estimator reads the text of every part, JSON escapes decoded, and:

- counts incrementally and stops with `RZ-AI-003` once E exceeds `limits.maxInputTokens`;
- encodes the first 256 KiB of the request's text whole (target), where a pre-tokenized piece over 1 KiB (target) counts as bytes divided by 3 (hypothesis), under the same ratio;
- encodes of the text after that 1 KiB out of every 16 KiB (target), which counts for all of them;
- spends at most 10 ms on the encoding (target): once 7.5 ms are gone (target), samples count for the rest of the first 256 KiB too, and where the time is too short for one out of every 16 KiB, they are spread evenly over all the text that is left;
- adds 1,500 tokens (hypothesis) for each inline media part, which no ratio scales;
- counts input that a client of the native `openai` embeddings sends as token IDs by their number, which no ratio scales either;
- sets E to `limits.maxInputTokens` when a part is by reference ([Uninspected input](#uninspected-input) lists them), since the Node cannot see its size; a model that leaves that limit unset refuses such a request with `RZ-AI-002` on a Route with `ai.token-budget`, and on any other its parts by reference count nothing.

**Samples.** Which KiB of each 16 KiB is encoded is drawn by lot anew for each request, from random bytes of the operating system, so no client can foresee it. E of a long request is within about 3% of its count on average (target), as often too high as too low. Two identical requests can differ by 1 to 3% (hypothesis), so one that is close to `limits.maxInputTokens`, or to what a budget has left, may be refused once and served the next time.

**Calibration.** `ruralz ai calibrate` measures the ratios off the request path. For each candidate model it divides the count the provider's own endpoint gives for sample text, sent as one user message, by the `o200k_base` count, and prints the `tokenEstimate` to author, each ratio rounded up to two decimals ([AI verbs in detail](../reference/01-cli-and-api-surface.md#ai-verbs-in-detail)). Prose, code and other languages give different ratios, so `--prompts FILE` measures on the operator's own text instead of the sample the CLI carries; the CLI then sends that text to every provider it measures. Until a Bundle carries measured ratios, budgets over other dialects than `openai` can overshoot: Claude Opus 4.7 and later produce about 30% more tokens for the same text ([source](https://platform.claude.com/docs/en/build-with-claude/token-counting)).

| `dialect` | Count endpoint | Count | Source |
|---|---|---|---|
| `openai` | `POST /v1/responses/input_tokens` | `input_tokens` | ([source](https://github.com/openai/openai-python/blob/main/src/openai/types/responses/input_token_count_params.py)) |
| `anthropic` | `POST /v1/messages/count_tokens` | `input_tokens` | ([source](https://platform.claude.com/docs/en/build-with-claude/token-counting)) |
| `gemini` | `POST /v1beta/models/{model}:countTokens` | `totalTokens` | ([source](https://github.com/googleapis/googleapis/blob/master/google/ai/generativelanguage/v1beta/generative_service.proto)) |
| `bedrock` | `POST /model/{model}/count-tokens` | `inputTokens` | ([source](https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_CountTokens.html)) |
| `mistral` | `POST /v1/responses/input_tokens` | `input_tokens` | ([source](https://docs.mistral.ai/openapi.yaml)) |
| `ollama` | None documented: the input usage of a completion by `POST /api/chat`, capped at one output token, with `truncate: false`, so that a text longer than the model's context fails instead of being cut | `prompt_eval_count` | ([source](https://docs.ollama.com/api/chat)) ([source](https://github.com/ollama/ollama/blob/main/api/types.go)) |

The endpoint's path follows the path of `baseUrl`. Where the path of a `gemini` `baseUrl` holds a version of the API, as on Vertex AI, the endpoint's starts with `/models`. Some Claude models, such as those that Amazon Bedrock serves only by cross-Region inference, have no count endpoint at `bedrock-runtime`; an `AIProvider` with `dialect: anthropic`, the `baseUrl` `https://bedrock-mantle.<region>.api.aws/anthropic` and an Amazon Bedrock API key measures them ([source](https://docs.aws.amazon.com/bedrock/latest/userguide/count-tokens.html)).

### Streaming guard

The guard counts output in `onChunk` with the attempted candidate's `tokenEstimate` ratio, keeping a running count and a bounded tail for BPE boundaries. It ends the stream with `RZ-AI-008` once the count passes C by more than 10% (target), a tolerance for tokenizer drift (pack 8.9). The client of a stream that the Node holds to its last event ([Guardrail hooks](#guardrail-hooks)) has got nothing by then, so it gets 502 with that code. Hidden reasoning is never streamed, so only the provider's cap bounds it.

### Streaming final-usage chunk

The extractor reads usage per attempt, in `onChunk` or `onUpstreamResponseBody` (scanning native bodies without buffering), with no State Store call. It keeps each field's latest value, since `anthropic` `message_delta.usage` is cumulative, so which event carries the usage does not matter. For `openai` Chat Completions the Node sets `include_usage` and hides the final chunk unless requested; "If the stream is interrupted, you may not receive the final usage chunk" ([source](https://github.com/openai/openai-python/blob/main/src/openai/types/chat/chat_completion_stream_options_param.py)). A client disconnect cancels the upstream request at once, since the provider keeps billing output.

Usage is final when it comes with or after the reason to stop, in the chunk without `choices` or in a whole JSON document, or when `[DONE]` follows it. Any other is partial, as is that of an Anthropic answer whose input tokens never came, and [Settlement](#settlement) counts it only where it is more than R.

*Figure 3: streaming token accounting with the final usage chunk (`openai` dialect, façade surface).*

```mermaid
sequenceDiagram
    autonumber
    participant C as Client
    participant GW as Ruralz Gateway
    participant SS as State Store
    participant AP as AIProvider
    C->>GW: chat completion request, stream true, no cap field
    GW->>GW: surface decoder at the start of onRequestBody, resolve AIModel, check the Region, estimate E, C from limits.maxOutputTokens
    GW->>SS: reserve R = E + C only if the remaining budget covers R, one atomic call
    SS-->>GW: reserved, or denied with RZ-AI-006
    GW->>GW: onRoute picks a candidate, onUpstreamRequest writes C and include_usage
    GW->>AP: streamed request, credential attached at the transport
    AP-->>GW: status 200 and first content event
    GW-->>C: response headers, now committed
    loop each SSE event
        AP-->>GW: content chunk
        GW->>GW: onChunk counts output locally, ends the stream once the count passes C by more than 10% (target)
        GW-->>C: chunk
    end
    AP-->>GW: final usage chunk with empty choices
    GW->>GW: keep usage for this attempt, drop the chunk unless the client asked for usage
    AP-->>GW: DONE marker
    GW-->>C: DONE marker
    alt usage received
        GW--)SS: onLog, asynchronous, charge usage summed over attempts and release the rest of R
    else attempt lost its usage
        GW--)SS: onLog, asynchronous, charge R or the larger partial usage, emit the degraded-state metric
    end
```

### Settlement

`onLog` settles asynchronously, with one cost record per attempt (pack 8.9). A request is charged the sum over its attempts, in tokens, cached input included, or, for a budget in currency, in cost ([Shared and currency budgets](#shared-and-currency-budgets)), and the rest of R is released:

| Outcome | Examples | Charge | Signal |
|---|---|---|---|
| Final usage reported | Any attempt | That usage | `ruralz_ai_settlements_total` |
| Attempt reached the provider and ended without its final usage | `perTryTimeout`, reset, stream error, interruption, client disconnect before or after commit, `RZ-AI-013` | R, or the partial usage read when that is larger | `ruralz_ai_usage_missing_total` by reason; `ruralz_ai_abandoned_attempts_total` when Provider Fallback cancelled it |
| Attempt answered with an error status, or never sent | 4xx or 5xx; connect or TLS failure | Nothing | `ruralz_ai_failed_attempts_total` by error class |
| No attempt after the reservation | Guardrail block, `RZ-AI-004`, Semantic Cache hit, `RZ-RT-018` | Nothing; a hit under `chargeHits: true` costs the stored completion's usage or cost ([Semantic Cache](#semantic-cache)) | None |

An attempt is over, and settled, before the first `onLog` Policy runs, whatever has ended it: its last event, a Policy, the client, the Route `timeout` or a Drain. It counts as `abandoned` only where the Node itself has given it up for another one, as at `perTryTimeout`; one that its provider broke off is `interrupted`. A model list costs nothing, so a whole one counts as reported, without usage.

**Overshoot bound.** Under `failureMode: closed`, a budget is overshot by at most what the requests under way at its last admission are charged above their R: the sum of their input-estimate errors (hypothesis; SM-10 in [Success metrics](../vision/01-vision-and-positioning.md#success-metrics)), plus (attempts - 1) x R per request ([Model routing](#model-routing); hypothesis), plus hidden reasoning above C on `gemini`, plus what a Semantic Cache hit under `chargeHits: true` costs above R. Provider spend can exceed the charges by the same amounts for each request whose usage or settlement was lost, since that one is charged R. Google documents that a cap counts thinking tokens only for its Interactions API ([source](https://ai.google.dev/gemini-api/docs/thinking)), while `ollama` counts every generated token against `num_predict` ([source](https://github.com/ollama/ollama)). Under `open`, a State Store outage admits unmetered. A dropped settlement (pack 8.7) leaves R charged.

## Token-aware rate limits and budgets

### Token Budget

A Token Budget is an `ai.token-budget` Policy: Filter class admission, Phases `onRequestBody`, `onChunk` and `onLog`, Gateway or Route scope, default `failureMode: closed`. At Gateway scope it joins only the Routes with an `ai` Upstream (pack 8.12). `config.consumerQuota` names a Consumer quota with `unit: tokens` or `currency`, or `config.limits` sets limits of the Policy's own ([Shared and currency budgets](#shared-and-currency-budgets)); a reachable `AIModel` without `limits.maxOutputTokens` is RZ-CFG-034.

- **Admission:** one Lua script, using server `TIME`, reserves R only if the window's remaining budget covers it; otherwise 429 `RZ-AI-006` with `retry-after` at the end of the window that denied, the one that closes last where several of the Policy's did.
- **Keys:** a Consumer quota's hash tag is `{<SHA-256 of consumer.name>}`, as for `quota` in [Traffic management and resilience](09-traffic-management-and-resilience.md), so a Route's Consumer budgets reserve in one script, all or nothing (pack 8.7); settlement adjusts the reserving window, possibly past its limit.
- **Missing quota:** a null Consumer, or one without a quota of that name in tokens or currency, gets 403 `RZ-AI-007`, a decision, never `RZ-STS`.
- **One charge per quota:** a request charges a Consumer quota once, as with [`quota`](09-traffic-management-and-resilience.md#quotas). A later `ai.token-budget` Policy that names a quota in which an earlier one reserved takes that Policy's decision without a State Store call, whatever its own `failureMode`, and only the Policy that reserved settles. One that its `when` leaves out, or that cannot tell R, has reserved nothing, so the next one decides for itself.
- **Failures:** `closed` answers 503, with the `RZ-STS` code of a State Store failure, and with `RZ-AI-014` for a CEL error or a candidate without a price in the budget's currency; `open` admits unmetered.
- **Model list:** a request for the model list, `GET /v1/models` of the façade or that of a native API, costs nothing. It passes the Policy without a State Store call and without a decision, so also for a Consumer without the quota and while the State Store is down. The other Policies of the Route run as on any request. A `composition` whose `ai` steps can ask for nothing else passes in the same way.

### Token-aware rate limits

A Consumer quota with `window: 1m` expresses tokens per minute, so per-minute and per-day limits are two Token Budgets in one script. Request floods stop earlier at `ratelimit` in `onRequestHeaders`: a local token bucket plus GCRA in the State Store, failing open by default ([ADR-0008](../adr/0008-rate-limiting-local-bucket-and-gcra.md)).

```yaml
apiVersion: ruralz/v1beta1
kind: Consumer
metadata:
  name: partner-acme
spec:
  tier: gold
  credentials:
    apiKeys:
      - name: primary
        hash: "sha256:d1bec0f9342e5607570b2636ed0256023b13be7d7d4bb45e1bed3cfee80dc1b6"
  quotas:
    - name: minute-tokens
      unit: tokens
      limit: 200000
      window: 1m
    - name: daily-tokens
      unit: tokens
      limit: 2000000
      window: 24h
  tags: [partner, eu]
---
apiVersion: ruralz/v1beta1
kind: Policy
metadata: {name: token-budget-minute}
spec:
  type: ai.token-budget
  failureMode: closed
  stateStoreTimeout: 30ms
  when: 'consumer != null && "minute-tokens" in consumer.quotas'
  config: {consumerQuota: minute-tokens}
---
apiVersion: ruralz/v1beta1
kind: Policy
metadata: {name: token-budget-daily}
spec:
  type: ai.token-budget
  failureMode: closed
  stateStoreTimeout: 30ms
  config: {consumerQuota: daily-tokens}
---
apiVersion: ruralz/v1beta1
kind: Policy
metadata: {name: ratelimit-ai}
spec:
  type: ratelimit
  config:
    key: 'consumer == null ? source.ip : consumer.name'
    limits: [{requests: 20, window: 1s}]
---
apiVersion: ruralz/v1beta1
kind: Route
metadata:
  name: support-chat
spec:
  match:
    hosts: ["api.shop.example"]
    path: {exact: /v1/chat/completions}
    methods: [POST]
  policies:
    - name: apikey-partner
    - name: ratelimit-ai
    - name: token-budget-minute
    - name: token-budget-daily
  upstreams:
    - name: llm
  timeout: 120s
```

Tier-specific budgets use exclusive `when` expressions on `consumer.tier`, and a budget for one model a `when` on `ai.model`.

### Shared and currency budgets

`config.limits` takes the place of `consumerQuota` where a budget belongs to something other than one Consumer. `config.key`, a CEL string, names the counter that a request draws on, such as a team, a partner or a model; without it, all requests on the Policy share one counter. Each entry of `limits` is an amount of `tokens` or, with `amount` and `currency`, of money, over a `window` or a calendar month:

```yaml
apiVersion: ruralz/v1beta1
kind: Policy
metadata: {name: token-budget-team}
spec:
  type: ai.token-budget
  when: 'consumer != null && "team" in consumer.labels && ai.model == "support-chat"'
  config:
    key: 'consumer.labels["team"]'         # one counter per team
    limits:                                # each entry has a counter of its own per key
      - {tokens: 5000000, window: 24h}
      - {amount: "500.00", currency: USD, calendar: month}
```

**Currency.** A budget in currency, an `amount` here or a Consumer quota with `unit: currency`, is charged the cost of its request's attempts ([Cost tracking and attribution](#cost-tracking-and-attribution)), counted in millionths of the currency unit and rounded up. Its R is that of the dearest reachable candidate: E at the highest of the candidate's input and cache-write prices, plus C at its output price. Once E raised by 10% (target) passes `aboveTokens`, the provider may bill by either set of prices, so R is the dearer of that sum at the `longPrompt` prices and that sum at the standard ones, with no more than `aboveTokens` of input. An R of 0, as at prices of 0, is always covered, even by a budget already overshot, and is reserved like any other, since a settlement charges nothing without a reservation. An attempt that lost its usage is charged R, or the cost of its partial usage when that is larger. Server tools stay refused on budgeted Routes, since no reservation bounds how often a provider calls them.

**Prices.** No currency is converted, so every candidate that a Route can reach needs a price in the budget's currency; one without is RZ-CFG-056. A candidate has a price when the `pricing.models[]` entry of its model sets both the input and the output price, since an estimate and a reservation multiply both. A budget by `consumerQuota` needs it for the currency of each Consumer's quota of that name. An `AIProvider` prices in one currency, so an operator who budgets several providers in USD writes all their prices in USD.

**Counters.** A counter of `limits` is `rz:tb:<policy>:<unit>:<window>:<window start>:{<SHA-256 of the key value>}`, its `<unit>` being `tokens` or the currency code and its `<window>` `month` for a calendar month; it holds at most 2^53 - 1 and, like a Quota counter, expires a window after its own closes. Budgets whose counters share a hash tag reserve in one script, all or nothing. Others reserve one round trip after another, in chain order, and stop at the first that denies, after which `onLog` releases what the earlier ones reserved (pack 8.7). Policies next to each other in the chain first decide what needs no State Store, so one that refuses the request there, for a missing quota or a `key` that fails, leaves the budgets of the others untouched. A `key` that cannot be evaluated is a CEL error, so `failureMode` applies.

**Reservations.** With R, the script writes a record of the reservation, `rz:tr:<reservation ID>:{<hash tag of its counters>}`, holding each counter's amount and window under an ID of 128 random bits that the Node draws. The settlement moves those counters from R to the charge, in the windows that reserved, and deletes the record, so a settlement that arrives twice, or for a reservation never made, changes nothing. When a call ends without a reply, at `stateStoreTimeout` or with its connection, the Node cannot tell whether the script ran. It queues a release at once for every budget of that script, whatever `failureMode` makes of the request, which gives R back if it did. R stays charged when that release overtakes its script, and when a settlement comes after the record expired: after 24 h (target), or with the last of its counters if that is sooner.

## Cost tracking and attribution

Every attempt with provider usage and a matching `pricing.models` entry gets a cost in the `AIProvider`'s `pricing.currency` (ISO 4217):

```text
cost = ( inputTokens                   x inputPerMillionTokens
       + cacheReadInputTokens          x cachedInputPerMillionTokens
       + cacheWriteInputTokens         x cacheWriteInputPerMillionTokens
       + extendedCacheWriteInputTokens x extendedCacheWriteInputPerMillionTokens
       + outputTokens                  x outputPerMillionTokens ) / 1,000,000
     + sum over serverTools of calls x perThousandCalls / 1,000
```

- `inputTokens` counts uncached input, including Gemini `toolUsePromptTokenCount`; cached tokens reported as a subset of prompt tokens are subtracted (fixtures).
- `outputTokens` includes separately reported reasoning, such as Gemini `thoughtsTokenCount`.
- `cacheWriteInputTokens` were written at the provider's default lifetime and `extendedCacheWriteInputTokens` at its longer one (below). A missing price falls back, the extended write price to the default write price, that one and the cache-read price to the input price, and an attempt priced that way carries an `approximate` flag.
- `longPrompt` replaces every price of an attempt, output included, once its input tokens, cache reads and writes included, pass `aboveTokens`, as Anthropic bills Claude Haiku 5.5 above 100,000 tokens ([source](https://platform.claude.com/docs/en/about-claude/pricing)). A cache price it leaves out falls back within `longPrompt`.
- Server-tool calls count only as the provider's usage reports them, `web_search` on `openai`, `web_search` and `web_fetch` on `anthropic`. A request that offers any other server tool, such as code execution billed by container time, or a reported call without a price leaves the record `approximate`.
- Prices are decimal strings in fixed-point arithmetic, never floats; currencies are never converted.

| `dialect` | Default and extended cache lifetime | Usage fields for writes | Source |
|---|---|---|---|
| `openai` | 30 minutes; 12 hours | Responses: `input_tokens_details.cache_write_tokens`, split in `cache_write_tokens_details`. Chat Completions: `prompt_tokens_details.cache_write_tokens`, not split, so counted at the lifetime the request's `prompt_cache_options.ttl` asks for | ([source](https://developers.openai.com/api/docs/guides/prompt-caching)) ([source](https://github.com/openai/openai-python/blob/main/src/openai/types/responses/response_usage.py)) |
| `anthropic` | 5 minutes; 1 hour | `cache_creation.ephemeral_5m_input_tokens`, `ephemeral_1h_input_tokens` | ([source](https://platform.claude.com/docs/en/build-with-claude/prompt-caching)) ([source](https://github.com/anthropics/anthropic-sdk-python/blob/main/src/anthropic/types/cache_creation.py)) |
| `bedrock` | 5 minutes; 1 hour | `cacheDetails[]`, each with `ttl` and `inputTokens`; InvokeModel as `anthropic` | ([source](https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_CacheDetail.html)) |
| `gemini`, `mistral`, `ollama` | None reported | None | None |

**Versioning.** `pricing.version` is required with `pricing`; a price change is a new Revision whose `ruralz bundle diff` carries impact `ai`. A usage record carries the `AIProvider`, `pricing.version`, currency, provider model and tokens of each attempt, and the access log record around it the Revision, so re-pricing is offline. No Revington service supplies prices.

**Attribution.** Usage records carry `AIModel`, provider, provider model and currency, and the access log record that holds them Consumer, Tier, Route and Revision ([Usage in the access log](10-observability.md#usage-in-the-access-log)); metrics omit Consumer. `ruralz ai cost` adds up the usage records in JSON access logs, also as a kubelet stores them, or in an OpenTelemetry log export ([AI verbs in detail](../reference/01-cli-and-api-surface.md#ai-verbs-in-detail)), and a Node logs every request with AI usage, whatever `accessLog.when` selects ([Access logs](10-observability.md#access-logs)). Embedding and moderation calls are usage records of their own `AIProvider`, priced like any other and never charged to a Token Budget. Unpriced requests still record usage and increment `ruralz_ai_unpriced_requests_total`.

## Prompt caching and semantic caching

### Prompt Cache

The Prompt Cache is provider-side, set by `AIModel.spec.cache.prompt.mode` (`passthrough`, the default, or `disabled`).

**Guarantee.** Unless `cache.prompt.mode: disabled` is set, native passthrough MUST deliver every Anthropic `cache_control` block, including a top-level automatic one and those in a body of InvokeModel, unchanged in position, `type` and `ttl`, and likewise every Bedrock `cachePoint`. Rebuilding bodies from typed schemas can drop such markers, so passthrough forwards them byte for byte. Conformance tests verify it in 100% of cases (target; SM-11). A client's `prompt_cache_key` and a Gemini `cachedContent` reference name state of the whole account, so they pass unchanged only on a Route without an auth-class Policy ([Shared provider accounts](#shared-provider-accounts)).

**Façade.** The façade accepts `cache_control` on the content parts and on the request of Chat Completions and of Responses, as an extension:

| Target dialect | Façade behavior |
|---|---|
| `anthropic` | Forwarded as `cache_control` on the mapped block, that of a part of a tool result on the `tool_result`, and that of the request on the request |
| `bedrock` (model IDs with `anthropic.claude`) | Converted to a `cachePoint` with the same `ttl` behind the mapped block, that of the request at the end of the last message |
| `openai`, `mistral`, other models of `bedrock` | Dropped, since caching is automatic or absent; `prompt_cache_key` follows [Shared provider accounts](#shared-provider-accounts) |
| `gemini` | Dropped; implicit caching applies |
| `ollama` | Dropped; no prompt cache |

OpenAI's own explicit marker, `prompt_cache_breakpoint` ([source](https://developers.openai.com/api/docs/guides/prompt-caching)), reaches `openai` and is dropped for every other dialect. Dropped markers increment `ruralz_ai_cache_markers_dropped_total`, those that `disabled` removes do not; `disabled` cannot switch off implicit provider caching.

### Semantic Cache

A Route caches only with an `ai.semantic-cache` Policy (Filter class cache, Route scope, default `failureMode: open`), using the selected `AIModel`'s `cache.semantic`. An `AIModel` without it is never cached. Each request for an answer of a model that reaches the Policy counts once, as a hit, a miss or a bypass ([AI metrics](10-observability.md#ai-metrics)); one for the list of models or for embeddings has no part in the cache.

```yaml
apiVersion: ruralz/v1beta1
kind: Policy
metadata: {name: semantic-cache-chat}
spec:
  type: ai.semantic-cache
  config:
    embedding: {provider: openai-prod, model: text-embedding-3-small, dimensions: 1536}
    key: '"x-locale" in request.headers ? request.headers["x-locale"] : ""'   # splits the entries of a principal further
    chargeHits: true               # default false: a hit costs a Token Budget nothing
```

**Question.** The cache compares what the user says last by its meaning, and everything else in the request to the letter. The question is the text of the messages behind the model's last one, or before the words of the model that the answer is to go on from. The system prompt, the turns before, documents and search results split the cache instead ([Partitions](#partitions-of-the-semantic-cache)). The same words ask for something else behind other turns, and a long text that two requests share would make any two questions about it look alike.

1. **Embed** the question as `config.embedding` declares: an `AIProvider`, a `model`, its `dimensions` and a `timeout`, default 2 s (target). The Node asks the provider for vectors of `dimensions` values, at most 4,096 (target), and builds the index with that length, so another length is a failed call. It is a declared remote call (pack 8.7), and under `closed` a failure is `RZ-AI-014`. A provider whose dialect has no embedding operation in [Native APIs, caps and events](#native-apis-caps-and-events), `anthropic` or `bedrock`, is RZ-CFG-005. The Node asks its State client first whether a lookup can follow, so it embeds no question in vain, as behind an open breaker.
2. **Look up** with one threaded command, never a script: `VSIM` with `COUNT 1`, `WITHATTRIBS`, a bounded `EF` and a timestamp `FILTER` on Redis Vector Sets ([source](https://redis.io/docs/latest/commands/vsim/)), or a nearest-neighbor `FT.SEARCH` returning the completion field on valkey-search ([source](https://github.com/valkey-io/valkey-search)). On the `memory` driver the Node searches itself. Per-Node caps bypass the cache when reached: 7 lookups at a time per State Store shard (target), and 128 embedding calls at a time (target), which at 150 ms each serve about 850 requests per second (hypothesis).
3. **Hit:** at or above `similarityThreshold`, the Filter replays the completion, as SSE if requested; output guardrails check it whole in `onResponse` before commit. With the entry MAC key ([Security and identity](08-security-and-identity.md#secrets) rule 9) the State Store only proposes an entry, and the Node computes the similarity that decides. A hit is free, so a Token Budget releases all of R; `config.chargeHits: true` charges the stored completion's usage instead, or its cost where the budget is in currency, for operators who resell it, also when a guardrail then blocks the replay. An entry without usage, or without a cost in that currency, as after a change of `pricing.currency`, is then a miss.
4. **Miss:** the tee copies what the client receives, and stores it through the bounded queue once the client has it whole, with the usage and cost that the provider reported. An answer that no other request should get is [not stored](#answers-that-the-semantic-cache-does-not-keep).

**Replay.** An entry is the answer as one document of the client's API, so it serves a client that wants a stream and one that wants a document, whichever of the two the answer was. It has the `args` of a Gemini call whole, also where Vertex AI has streamed them as [`partialArgs`](#arguments-of-tool-calls), and so does every replay of it. Every Policy of `onResponse` and `onChunk` runs on a hit as on the answer of a model, so the entry is what those Policies left of the answer, redactions included. Where a `transform.response`, an `auth.jwt-sign` or a Plugin in `onChunk` would change it a second time, the entry is the answer as the model gave it.

**Header fields.** A hit is a 200 with the media type of the client's API and no header field of the provider, and a stream of InvokeModel says in `x-amzn-bedrock-content-type` what its chunks hold. Its `Cache-Status` (RFC 9211) is `ruralz;hit;ttl=<s>`, as on a hit of the [Response Cache](09-traffic-management-and-resilience.md#response-caching), where `ttl` is the whole seconds for which the entry still lives. An answer of a model has no such member.

**Request directives.** The `Cache-Control` of a request says what its client takes from the cache, by the rules of the [Response Cache](09-traffic-management-and-resilience.md#response-caching):

| Directive | Effect |
|---|---|
| `no-store` | The request bypasses the cache: nothing of it is embedded, looked up or stored |
| `no-cache` or `max-age=0` | A model answers, and its answer is stored, in the place of an entry with the same vector |
| `max-age=<s>` | No entry that is older serves |
| `min-fresh=<s>` | No entry serves whose `ttl` ends sooner. A value of the `ttl` or more acts as `no-cache` |
| `only-if-cached` | No model answers. A request without a hit ends with 504 `RZ-RT-018`, also where the embedding provider or the State Store fails or does not answer in time, whatever `failureMode` says |

`max-stale` and `stale-if-error` change nothing, since no entry serves past its `ttl`. Whatever a client asks for, the answer to it is stored for the `ttl` of the `AIModel`.

**Deployment.** Entries live on the Gateway's `stateStore.cache` deployment when it is set, else on the main State Store, through dedicated connections either way. The deployment runs `noeviction`, since evicting one of a partition's keys would falsify its caps. Once full it refuses writes, so one deployment MUST NOT hold both a Semantic Cache and the keys of an `ai.token-budget`, which would fail every reservation: a Cell that uses both sets `stateStore.cache` ([Distributed caches](11-scalability-and-distributed-state.md#distributed-caches)). Each activation of a Revision that attaches `ai.semantic-cache` and a limit Policy type (`ratelimit`, `quota` or `ai.token-budget`) with `driver: redis` and without `stateStore.cache` logs one warning.

**Storage.** A principal's keys share one hash tag, so one store script adds the entry and enforces three fixed caps: 10,000 entries per partition (target), and 20,000 entries and 128 MiB per principal (target). The timestamp, usage, cost and completion, at most 32 KiB (target), sit in Vector Set attributes or a valkey-search hash with a native TTL; a sorted set orders entries for trimming ([Semantic Cache layout](11-scalability-and-distributed-state.md#semantic-cache-layout)). Each store refreshes `PEXPIRE` to `cache.semantic.ttl` on the partition's keys, so idle partitions vanish within one TTL, and trims at most 64 expired entries (target). Lookups SHOULD take 5 ms or less at p99 (target); on valkey-search, which compares every entry of the partition, they do up to about 3,500 entries with 1.2 and 6,000 with 1.3 (hypothesis).

**Bounds.** Stores are skipped and counted for a larger completion, at a cap, and under the memory and store-rate rules 2 and 3 of the [Response Cache](09-traffic-management-and-resilience.md#response-caching), which the Semantic Cache follows on either deployment. Rule 3 shares the bytes among the Nodes that Ruralz Control or `stateStore.nodes` counts, and among 1,000 where neither does: a Node in file mode that says nothing stores no more than about 21 KB in 10 s on a shard of 1 GiB (hypothesis). No store therefore runs above 70% of `maxmemory` (target), and skips for that reason that last 10 minutes (target) raise a ticket ([Alert rules](10-observability.md#alert-rules)). Memory stays within store rate times TTL times entry size (hypothesis).

**In the Node.** On the `memory` driver, without `stateStore.cache`, each Node has a cache of its own, which ends with its process. Its partitions, thresholds, `ttl` and three caps are those above, and it may stand beside a Token Budget, since it takes no room from the counters. A lookup compares the question with every entry of the partition, in less than 1 ms for each 1,000 entries of 1,536 values (hypothesis), and has no cap. All entries of a Node count for at most 64 MiB (target), which holds about 6,800 of them with completions of 2 KiB (hypothesis). To make room for a new one, those go that were stored or hit the longest time ago, so rules 2 and 3 do not apply.

On valkey-search, each Node issues `FT.CREATE` per `AIModel`, embedding `AIProvider`, embedding model and dimension while it compiles a Revision, before the swap, and a lookup waits for its index within its timeout. On a server without vector search (Dragonfly), the Policy acts as a State Store failure, and the Node reports `semantic_cache_unsupported` ([Degraded states](10-observability.md#degraded-states)). A server needs Redis 8.4.6 or newer ([source](https://redis.io/docs/latest/operate/oss_and_stack/stack-with-enterprise/release-notes/redisce/redisos-8.4-release-notes/)), or valkey-search 1.2 on Valkey 9.0.1 or newer ([source](https://github.com/valkey-io/valkey-search/releases)).

#### Requests that bypass the Semantic Cache

A request that bypasses the cache goes to a model as if there were none, unless it has [`only-if-cached`](#semantic-cache). The span of the Policy names the reason, as does a `debug` line of the process log ([Span model](10-observability.md#span-model)):

| Reason | Request |
|---|---|
| `principal` | It has no principal, as on a Route without an auth-class Policy |
| `model` | Its `AIModel` is never cached |
| `no_store` | Its `Cache-Control` has `no-store` |
| `uninspected` | It has media, parts by reference or server tools ([Uninspected input](#uninspected-input)), which the embedding does not see |
| `tool_result` | It has the result of a tool, which is as good as the moment in which the tool gave it |
| `no_text` | The user says nothing in it |
| `length` | Its question is over the embedding limit, 32 KiB (target), or too long for the embedding model. No provider is asked to cut a question, since the vector of its beginning would stand for all of it |
| `parameter` | One of its parameters has a value off the grid of the [partitions](#partitions-of-the-semantic-cache) |
| `key` | `config.key` has a runtime error for it |
| `request` | An earlier Policy has made its body into something that is no request, which the Node refuses once it calls a model |
| `embeddings`, `lookups` | The Node has as many embedding calls, or lookups on the shard, under way as step 2 allows |
| `buffer_budget` | `limits.maxBufferedBytes` has no room for the cache beside it. It has all that it needs itself, so it goes on under `closed`, too |
| `failure` | The embedding provider or the State Store has failed. `failureMode` decides what becomes of it, and under `closed` the client gets the error, unless the request has `only-if-cached` |
| `canceled` | It has ended before the cache could answer |

A miss has one of these reasons, or none where the cache found no entry for the question:

| Reason | Request |
|---|---|
| `no_cache` | Its `Cache-Control` takes no entry, so the cache looks for none |
| `cost` | `chargeHits` cannot charge the entry found |
| `replay` | The entry found has no stream in the client's API within `limits.maxChunkBytes` |

#### Partitions of the Semantic Cache

On a Route with an auth-class Policy, every partition includes the principal, as [Security and identity](08-security-and-identity.md) requires against T10 and T13: `consumer.name`, else `auth.method` with `iss` and `sub` or the certificate subject; `config.key` only adds dimensions. Sharing across principals needs the opt-out field of OQ-security-and-identity-25; without an auth-class Policy nothing is cached. Partitions also split by Route, surface, `AIModel`, the embedding provider, model and `dimensions`, C, and the `spec` of each guardrail Policy, an `ai.guardrail` or a validation-class `plugin`. A digest of all that the request holds beside its question splits them further: system prompt, earlier turns, documents, tools, response format, sampling parameters, and the header fields of its API: the version, the betas, a guardrail that they name with its version and its trace, and of InvokeModel the latency and the tier.

The digest leaves out what has no part in an answer: the markers of the Prompt Cache, the white space between values, the escapes in a string, and these fields, all but the last in the body:

| API | Fields that do not split the cache |
|---|---|
| Chat Completions, that of `mistral` included | `stream`, `stream_options`, `metadata`, `prompt_cache_key`, `prompt_cache_retention`, `prompt_cache_options` |
| Responses | `stream`, `stream_options`; its answer repeats the others |
| Anthropic Messages | `stream` |
| Gemini | `labels` |
| Bedrock Converse | `requestMetadata` |
| Ollama | `stream`, `keep_alive` |
| Bedrock InvokeModel | `x-amzn-bedrock-request-metadata` in the header |

- **Named users.** A user whom the client names, in `user`, `safety_identifier` or the `metadata.user_id` of Anthropic Messages, splits the cache, so two of them never share an answer.
- **Grid.** A number in a parameter is whole or has at most two decimals, and has no exponent (target), since any value at all would give each request a partition of its own. A request with one off this grid bypasses the cache; numbers in messages, tools and schemas are free.
- **Revisions.** An entry lives until its `ttl`, also after a Revision that changes the `candidates` of its `AIModel` or a Policy that changes requests behind the cache, such as `transform.request`. Another constant in `config.key`, such as `'"2"'`, starts an empty cache. What such a Policy adds to a request from elsewhere than its body, such as a header field, belongs in `config.key`.

#### Answers that the Semantic Cache does not keep

`ruralz_ai_semantic_cache_store_skipped_total` counts each miss whose answer is not stored, by its reason:

| `reason` | Answer |
|---|---|
| `error` | It has a status other than 2xx, ended with an error or for a reason that the release does not know, or has a part that the release cannot give both in one document and in a stream, such as an image of Bedrock Converse |
| `truncated` | It broke off, whether the provider, the client, a Plugin in `onChunk` or a limit of the Node ended it, or the model has only paused its turn |
| `blocked` | The provider refused it by its content policy, an `ai.guardrail` blocked it, or a Policy answered in place of the model, as a Plugin may with `response_send`. Where the entry would be the answer as the model gave it, one that an `ai.guardrail` redacted is blocked, too; what a Plugin takes out stands in such an entry, and the Plugin takes it out of each hit again |
| `size_limit` | It is over 32 KiB (target), or a stream of it would have an event over `limits.maxChunkBytes` |
| `buffer_budget` | `limits.maxBufferedBytes` has no room for the copy |
| `cap` | Its partition or its principal is at a cap |
| `memory` | The memory or store-rate rules stop it |
| `queue_full` | The post-commit queue is full |

An answer that ends at C is whole for every request with that C, so it is stored.

## Guardrail hooks

The built-in `ai.guardrail` type (Filter class validation, Gateway or Route scope, default `failureMode: closed`) runs the detectors of its `config` and applies one `action` to what they find. At Gateway scope it joins only the Routes with an `ai` Upstream (pack 8.12). Validation-class `plugin` Policies run detectors under Plugin ABI v1 ([ADR-0005](../adr/0005-plugin-abi-v1.md)), which has no outbound calls ([WASM plugin system](05-wasm-plugin-system.md)), so detectors that call other services wait for OQ-wasm-plugin-system-5 option (b).

```yaml
apiVersion: ruralz/v1beta1
kind: Policy
metadata: {name: guardrail-support}
spec:
  type: ai.guardrail
  config:
    detectors:                     # map keyed by name; each exactly one of pattern | denyList | moderation
      - {name: card-number, pattern: '\b(?:[0-9][ -]?){13,16}\b'}
      - {name: code-names, denyList: ["project nightjar"]}
    action: redact                 # block (default) | redact | flag
    streaming: incremental         # incremental (default) | buffer
    allow: [inline-media]          # classes of uninspected input to let through; default none
```

| Detector | Finds | Runs on |
|---|---|---|
| `pattern` | Text that an RE2 expression of up to 1 KiB (target) matches | Every Phase below |
| `denyList` | Every place that holds one of its phrases, inside a longer word too, compared after simple Unicode case folding | Every Phase below |
| `moderation` | Text the `POST /v1/moderations` endpoint of an `openai` or `mistral` `AIProvider` reports: `flagged` from `openai` ([source](https://github.com/openai/openai-python/blob/main/src/openai/types/moderation.py)), any category that is true from `mistral` ([source](https://docs.mistral.ai/openapi.yaml)) | Requests and whole completions, never a chunk |

A `moderation` detector makes one call per Phase with all the inline text parts, within its `timeout`, default 2 s (target). It is a declared remote call (pack 8.7) that sends the text to that provider, so none runs unless configured. Its result names no position, so `action: redact` beside it is RZ-CFG-005.

The provider gets each text as whoever reads it has it: text parts [side by side](#pattern-and-deny-list-detectors) as one text, and [the arguments of a tool call](#arguments-of-tool-calls) without their escape sequences, and in both ways where they read in two. Left out are empty texts, what an answer repeats of its request, such as the `instructions` in one of Responses, and what the end of a stream gives a second time. A message without any other text makes no call.

| Phase | Input seen | Actions |
|---|---|---|
| `onRequestBody` | Inline text parts, including tool results | Block (400, `RZ-AI-010`), redact in place before routing and caching, flag |
| `onChunk` | Each run of output text as it arrives, its end held back in a window of up to 4 KiB (target) | End the stream (`RZ-AI-010` error event), redact, flag |
| `onResponse` | Whole completion: non-streamed, replayed or held by `streaming: buffer` | Replace with an error before commit, redact, flag |
| `onLog` (Plugins only) | Usage, decisions, sizes | Audit only |

**Order.** A request is first looked at for [uninspected input](#uninspected-input). Then the `pattern` and `denyList` detectors read every text, and last the `moderation` ones ask their providers, one after the other in the order of `detectors`. Under `block` no text goes to a provider once the Node itself has found something, and the first provider that reports something settles the message; under `flag` every detector runs. Of two guardrails on one Route, each reads what the one before it has left.

**What the client learns.** The `detail` of a blocked request names the first field in which the Node has found something, as in `messages[2].content holds text that a guardrail refuses`, for a match over several parts the one where it starts, or only the body where a provider has reported it. Neither that nor the error that ends an answer names a detector: whoever learns which one has fired learns what to write instead.

**Streamed output.** Under `streaming: incremental` the `pattern` and `denyList` detectors read the text in `onChunk` while it arrives ([Pattern and deny-list detectors](#pattern-and-deny-list-detectors)), so a late violation truncates a stream. No `moderation` detector reads it, and the Policy records that as [`skip`](#guardrail-failures-and-decisions): an operator who wants moderated streams sets `streaming: buffer`, and validation warns at each detector that misses the streams of a Route (RZ-CFG-065). Under `buffer` the Node holds a streamed completion to its last event, within `maxResponseBodyBytes` (`RZ-AI-013` beyond), and every detector checks it whole in `onResponse` before anything is committed. Provider Fallback therefore applies until that last event. `perTryTimeout` still ends at the first content event, and the Route `timeout` bounds the rest. One Policy with `buffer` in the effective chain has the Node hold the stream for all of its guardrails, and so does a `transform.response` or an `auth.jwt-sign` in that chain that [reads the whole body](02-configuration-model.md#body-buffering-and-limits).

**Beside a redacted text.** The log probabilities of a redacted text are emptied, since they spell it out. A signature that the provider gives beside a text stays as it came.

**Signed reasoning.** Anthropic signs a `thinking` block. It refuses the block when it comes back with another text, and takes it without one ([source](https://platform.claude.com/docs/en/build-with-claude/thinking/reference/blocks)). So `redact` writes no marker there: a `thinking` in which something is found loses all of its text and keeps its signature, in a request, an answer and a stream, and the client can send the turn back as it got it. Of blocks side by side, which are [one text](#pattern-and-deny-list-detectors), every one is emptied that has a part of a match. Bedrock Converse wants a signed reasoning text back as it came ([source](https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_ReasoningTextBlock.html)), and Gemini ([source](https://docs.cloud.google.com/vertex-ai/generative-ai/docs/thought-signatures)) and Mistral ([source](https://docs.mistral.ai/openapi.yaml)) give a signature beside reasoning as well, but none of them says that it takes an empty text. There a match has its marker as in any text, and a client whose provider refuses that sends the turn back without its reasoning. On the façade the client of Responses gets the text of reasoning as a `summary`, which has its markers as any text: the next request has the signature of `anthropic` all the same, and leaves out the reasoning of `bedrock` ([Reasoning in Responses](#reasoning-in-responses)).

A block is a decision (`RZ-AI-010`), never `RZ-STS`; what a guardrail cannot decide follows its `failureMode` ([Guardrail failures and decisions](#guardrail-failures-and-decisions)). Provider-side guardrails, such as Bedrock `guardrailConfig` or the ID of a guardrail in the header of InvokeModel or of the API of `openai` at Bedrock, pass through natively, but for what [Native passthrough](#native-passthrough) refuses. [The façade](#façade-requests) gives the one of such a header to `bedrock` as well. Ruralz hosts no classifier and never executes a model's tool calls.

### Pattern and deny-list detectors

These two run in the Node, over one text at a time: a text of a request, or a run of output, which is one choice, one content block or the arguments of one tool call, or one string of these where the API gives each by itself ([Arguments of tool calls](#arguments-of-tool-calls)). No match goes from one text into the next. What an answer repeats of its request, such as the `instructions` in one of Responses, is not read: no model has written it, and the client has it already.

A run is one text however an answer cuts it. A stream cuts it into events, and an answer that is one document may have it in a list: the text parts that a Gemini candidate has side by side, the chunks of a Mistral `content`, with what they cite in between ([source](https://docs.mistral.ai/capabilities/citations/)), or a `citationsContent` of Converse ([source](https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_CitationsContentBlock.html)). The `text` blocks in the `content` of a Converse `toolResult` are one text as well, whatever stands between them, for a stream gives them as pieces ([source](https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_ToolResultBlockDelta.html)). Each string and each number of a `json` block there is a text of its own, and so is each text further in, in a `searchResult` or a `document`. In a shell call of Responses every command is a text, and so are the `stdout` and the `stderr` of each one ([source](https://github.com/openai/openai-python/blob/main/src/openai/types/responses/response_shell_call_output_content_delta_event.py)).

**Texts side by side.** A request may cut a text too: the text parts that stand side by side in one message, in the system prompt or in the result of a tool are one text, so nobody gets a phrase past a detector in two of them. An image, a file, a document, a tool call or a text of another kind between them, such as reasoning, ends that text, and so does the end of the list. What a text cites, a cache marker and an empty text of another kind do not.

Such a text gets two looks: one at all of it, and one at each part by itself, with edges of its own. For the text beside a part may hide what the part shows, as `abc` in front of `123-45-6789` does from a pattern that starts with `\b`. What either look finds counts, and one marker stands for matches of both that overlap or touch. Any other text gets one look, and so does a run of output, however the answer cuts it.

A match over several parts has its marker in the part where it starts, and what it leaves of each part stays there. A part that would keep nothing but white space gets a marker of its own, since a provider may refuse one without a text ([source](https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_SystemContentBlock.html)).

| Rule | `pattern` | `denyList` |
|---|---|---|
| What it finds | What RE2 matches one after the other: the leftmost match, of those that start there the one the expression prefers, then the next from its end on | Every place where the text holds one of its phrases, whatever is around it, so `art` is in `party`; a list of whole words is a `pattern` with `\b` |
| Case | As written; under `(?i)`, simple case folding | Always simple case folding |
| Edges | `^` and `$` are those of the text, or under `(?m)` of a line; `\b`, `\w` and `\d` know ASCII characters alone | None |
| Finds nothing | An empty match | An empty phrase is RZ-CFG-005 |

**Case folding.** Simple case folding takes one character for one: every case of a letter, and the letters Unicode folds beside them, are the same, as are k and the Kelvin sign (U+212A), s and ſ, σ and ς, ß and ẞ. Full case folding would also compare one character with several, and does not apply: ß is not ss, the ligature ﬁ is not fi, and İ is not i with a dot above; İ and ı fold together with nothing. Characters that only look alike or mean the same stay apart: the composed and the decomposed form of an accent, a word with a zero-width character in it and without, and letters of two scripts. An operator who needs such a form lists it. An invalid byte reads as U+FFFD.

**Redaction.** Under `redact` every match of every detector goes, and one `█` (U+2588) takes the place of all those that overlap or touch. The marker needs no escape in JSON, and says neither what was there nor how long it was. A match of nothing but markers is no finding, whichever detector and action it is, so a conversation that sends redacted text back is not found again for its markers.

**What is reported.** Under `block` and `flag` a request or a whole answer is read until every detector has found something or it ends, so each one that did is named, and under `block` a stream names those that did by the time it ends. Of a finding, only the detector's name and the place in the text leave the detectors: no error, log line or metric holds the text that was found or a phrase.

**In a stream.** Where the provider cuts its text into events never changes what is found or redacted, for every match within the window. But for a signed `thinking`, `redact` and `block` hold back only the end of a run that may still become part of a match, so ordinary text goes on with its event:

| `action` | While a run arrives | Once a match is certain |
|---|---|---|
| `redact` | Holds back what may still become part of a match | The marker goes on, and the rest of the match does not |
| `block` | The same, so that no text of a match has gone on when the stream ends | The stream ends in front of that event; what is held never goes on |
| `flag` | Holds nothing | The detector is named |

**What is held** goes on with the next piece of its run. Where the run ends without one, it goes on in an event of its own, which the Node writes as the provider writes a piece, in front of the event that ends the run, for a `thinking` the one with its signature. A stream that breaks off, or that another Policy ends, loses it. A text that belongs to no run, such as one in a member that the release was built without ([Uninspected input](#uninspected-input)), is read event by event.

**A signed `thinking`** waits under `redact` until all of it is read, since a match may come last. Its events go on without a text as they arrive. Then all of its text goes on in one event in front of the signature, or nothing of it where something is found. At most a quarter of `limits.maxChunkBytes` waits, counted as a JSON string (target), which takes a third of a chunk of InvokeModel in base64, for it goes on in one chunk with the signature, which is often the longer of the two. A longer `thinking` goes on from there as any other text does, with a marker in the place of a later match, and so does one that finds no room to wait under `failureMode: open`. Anthropic refuses such a block when it comes back, so the client leaves the thinking of that turn out, which the API allows outside of a tool loop alone.

**The window.** What is held of any other text is at most as long as the longest match any of the detectors can have, and at most 4 KiB (target); the end of the run releases it. A phrase always fits. Of a longer match, the text that the window has no room for has gone on when the match becomes certain; then `block` still ends the stream, `flag` still names the detector, and `redact` takes the part that is still held. An expression that any text may start, such as `.*secret`, holds back every line up to the whole window. `streaming: buffer` has no window, and neither has a text that the API gives once more as a whole, as Responses does at its end.

**Limits.** RZ-CFG-005 refuses a Policy beyond any of these, which keep its compiled detectors within 32 MiB (target):

| Limit | Value |
|---|---|
| Detectors | 1,000 (target) |
| `moderation` detectors among them, each a call of its own in every Phase, one after the other | 8 (target) |
| A `pattern` | 1 KiB (target) |
| The patterns together | 32,768 RE2 instructions (target): about one per character, class or operator, with every repetition written out, so `{0,500}` counts what it repeats 500 times, and one more per eight ranges of a class, so `\pL` counts as about 85 |
| A phrase | 1 KiB (target) |
| The phrases together | 1 MiB (target) |

The work grows in proportion to the text, whatever an expression repeats and nests: for each character, at worst one step per instruction, and one pass for all phrases together, in each look at the text. One core reads 1 MiB of prose in about 2 ms with one detector, 15 ms with ten and 40 ms with a hundred (target); an expression that any text may start adds about 3 ms by itself (target). A search looks at the request's context every few milliseconds of work at the latest (target), so it ends with its request.

### Arguments of tool calls

What a model calls a tool with is text too, in an answer and in the history that a client sends back. The detectors read it as whoever parses it does, and a redaction leaves it a value that can be parsed:

| How the API gives the arguments | What is one text | What takes the place of a match |
|---|---|---|
| As a JSON value: Anthropic `tool_use`, Gemini `functionCall.args`, Bedrock `toolUse` in a request or a whole answer, Ollama | Each string, each number and each name of a member | The marker; for a number the string `"█"` |
| As a JSON text in a string: `arguments` of Chat Completions and Responses | All of it | The marker in its strings; a number, `true`, `false` or `null` that a match touches becomes the string `"█"` |
| As the pieces of a JSON text: a stream of Chat Completions, Responses, Anthropic or Bedrock | All pieces of the call | The marker in its strings; outside of these, punctuation, `true`, `false` and `null` in a match stay, and each digit of it becomes a 1 |
| As `partialArgs` of Vertex AI, whose entries say with a `jsonPath` where they belong ([source](https://docs.cloud.google.com/vertex-ai/generative-ai/docs/multimodal/function-calling)) | Each string, from all entries of the call that say its place, and each number | The marker; a `numberValue` becomes a `stringValue` |

So the client can still read the arguments of a stream. No other byte of a match gets through: where the model wrote no JSON, or a match ends inside a word that two pieces share, the client gets arguments it cannot parse.

**Escape sequences.** An escape sequence reads as the character it stands for, however deep its string is nested, and a match that has one of its characters takes all of it. What a string encodes once more, such as base64 data or a JSON text of its own, is read as it stands.

**Arguments that are no JSON.** Some clients show such a text as the model wrote it, and others repair it and then read its escape sequences. From the first byte on that JSON does not have, the detectors therefore read it both ways, and what they find in either counts. The second way also takes `\'` for a single quote, as many languages do and JSON does not.

**Places.** Entries of `partialArgs` belong to one string by the place that their paths say, not by how these are written: `$.a.b`, `$['a']['b']` and `$["\u0061"].b` are one place ([source](https://www.rfc-editor.org/rfc/rfc9535.html)), so no spelling takes a match apart. The path is a text of its own, whose escape sequences are read as those of the arguments that are no JSON. An event that gives the client held text has the path as the Policies have left it, whichever of them has held the text.

A path may say no single place: one with a wildcard, a slice, a filter, a descendant or several selectors, one that counts from the end of an array, a text that is no JSONPath, or none at all. The Node does not guess then. The entry goes on with the string of its call that still waits for more and has had a piece last, and ends none. Without such a string all of these entries of the call are one text.

### Guardrail failures and decisions

What a detector has found is decided: under `block` it ends the request, the answer or the stream, whatever keeps the Policy from reading the rest. Otherwise `failureMode` applies to what a guardrail cannot decide (pack 8.10): under `closed` the message ends with 503 in `onRequestBody`, 502 in `onResponse` and the end of the stream in `onChunk`. A Plugin trap or limit has an `RZ-PLG` code, and a CEL error `RZ-AI-014`. For `ai.guardrail`, `open` applies to one text after the other:

| What goes wrong | `closed` | `open` |
|---|---|---|
| A moderation call fails, is late, or gives no verdict | `RZ-AI-014` at the first one | The message goes on, unless a provider that is asked after it reports something |
| A text cannot be looked through, or its markers take more memory than its size allows ([Memory of AI traffic](#memory-of-ai-traffic)) | `RZ-AI-014` | That text goes on as it is, and every other one with its markers |
| An answer or an event is not what its API documents | `RZ-AI-014` | It goes on as it is |
| `limits.maxBufferedBytes` has no room | `RZ-RT-004`, 503 before anything is sent | The same before anything is sent; in a stream the text goes on as it is |
| Text that a stream has held back cannot go on | `RZ-AI-014`, or `RZ-RT-004` without room | The same, since the client would miss it and not know |

These are no failures of the guardrail, and have their codes under either mode: an answer over `limits.maxResponseBodyBytes` (`RZ-AI-013`), a chunk over `limits.maxChunkBytes` or a stream with too many texts open (`RZ-RT-013`), and the end of the request. Neither is a redaction that leaves a request which its API does not have, with two members of one name in an object: that is 400 `RZ-AI-002`.

**Decisions.** A decision says what has become of what was found, or that detectors have not looked:

| Action | When |
|---|---|
| `block` | The message ends: with `action: block`, with uninspected input that is refused, and with a redaction whose message cannot go on |
| `redact` | A marker has taken the place of a match, or a signed `thinking` has lost its text |
| `flag` | It goes on: with `action: flag`, uninspected input included, and with a redaction that `failureMode: open` lets go without the marker |
| `skip` | A streamed answer goes to the client under `streaming: incremental`, so the `moderation` detectors of the Policy do not read it |

A Policy counts each action once for a request, an answer or a stream, in `ruralz_ai_guardrail_decisions_total` ([AI metrics](10-observability.md#ai-metrics)) and in the [usage record](10-observability.md#usage-in-the-access-log). The usage record names the detectors that have found something, also those that do so later in a stream that goes on, and for `skip` the `moderation` detectors. The span and a `debug` line of the process log tell of each decision but `skip`, with the same names and the classes of uninspected input. No record of a decision holds the text.

### Uninspected input

Built-in detectors inspect only inline text. Three classes of input escape them: inline media, parts by reference (file IDs, URLs, stored conversations), and server tools, which the provider runs and which fetch content of their own. A Route whose `ai.guardrail` has `action: block` or `redact` refuses them with `RZ-AI-002` unless `config.allow` lists their class (`inline-media`, `by-reference`, `server-tools`); under `flag` they are only recorded. The Node recognizes function tools and inline parts by their shape and treats anything else as uninspected, so a shape a provider adds later is refused until it is allowed:

| API | Function tool | Inline text | Inline media | By reference | Source |
|---|---|---|---|---|---|
| Chat Completions | `tools[]` of `type: function` or `custom`, `functions[]` | String `content`, `text` and `refusal` parts, tool messages, tool call arguments | `image_url` with a `data:` URL; `input_audio`, and `file` with `file_data`, that is a `data:` URL or base64 | Any other `image_url`, `input_audio` or `file_data`, `file` with `file_id`, assistant `audio.id` | ([source](https://github.com/openai/openai-python/blob/main/src/openai/types/chat/chat_completion_content_part_param.py)) |
| Responses | `type: function` or `custom` | `instructions`, string `input` and `content`, `input_text`, `output_text`, `refusal`, function and custom tool call inputs and outputs | `input_image` with a `data:` URL; `input_audio`, and `input_file` with `file_data`, that is a `data:` URL or base64 | `file_id`, `file_url`, any other `image_url`, `input_audio` or `file_data`, `previous_response_id`, `conversation`, `prompt`, `item_reference`, `reasoning` items | ([source](https://github.com/openai/openai-python/blob/main/src/openai/types/responses/response_input_item_param.py)) |
| Anthropic Messages | No `type`, or `type: custom` | `system`, `text`, `thinking`, `tool_use` input, `tool_result` text, `search_result`, `document` with a `text` or `content` source | `image` or `document` with a `base64` source | A `url` or `file` source, `container`, `container_upload`, `redacted_thinking` | ([source](https://github.com/anthropics/anthropic-sdk-python/blob/main/src/anthropic/types/content_block_param.py)) |
| Gemini | `functionDeclarations` | `systemInstruction`, `text`, `functionCall` arguments, `functionResponse.response` | `inlineData` | `fileData`, `cachedContent` | ([source](https://github.com/googleapis/googleapis/blob/master/google/ai/generativelanguage/v1beta/content.proto)) |
| Bedrock Converse | `toolSpec` | `system` text, `text`, `reasoningContent` text, `citationsContent` text, `toolUse` input, `toolResult` text and JSON, `searchResult`, `guardContent` text, `document` with a `text` or `content` source | `image`, `document`, `audio` or `video` with a `bytes` source | An `s3Location` source | ([source](https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_ContentBlock.html)) |
| Ollama | `tools[]` with `function` | `content`, `thinking`, tool call arguments | `images[]` | None | ([source](https://github.com/ollama/ollama/blob/main/api/types.go)) |
| Mistral | `type: function` | String `content`, `text`, `thinking`, tool messages, tool call arguments | `image_url` or `document_url` with a `data:` URL, `input_audio` that is base64 | Any other `image_url`, `document_url` or `input_audio`, `file`, `reference`, `resource`, `resource_link` | ([source](https://docs.mistral.ai/openapi.yaml)) |

Any other tool entry is a server tool, such as Chat Completions `web_search_options` or Bedrock `systemTool` ([source](https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_Tool.html)); any other part, item or stored-state field is by reference. So is a string in the place of data that is neither a `data:` URL nor base64, since a provider may fetch what it names, and an input for embeddings that is a list of token IDs. Cache markers (`cache_control`, `cachePoint`) and a signature beside inspected text (Anthropic `signature`, Gemini `thoughtSignature`) hold no input and are neither. Injection through an allowed class, or through content a provider fetches, remains a residual T20 risk.

Inside a shape it recognizes, the Node inspects as text whatever it does not know: the value and the name of a member that the release was built without, but for a plain name with a number, a switch or null. The definitions and schemas of tools are text as well, for the guardrails and for E.

## MCP and A2A stance

MCP and A2A are agent traffic over HTTP (JSON-RPC, SSE), so P7 and P8 apply: Routes, Policies, Consumers and the State Store.

| Capability | Ruralz plan | Milestone |
|---|---|---|
| MCP gateway | Streamable HTTP and SSE servers behind Routes and `http` Upstreams; auth Policies; `authz.cel` allow lists; for servers that keep sessions, affinity through `ring-hash` on `consumer.name` ([Sessions and affinity](#mcp-server)) | M3: AI gateway |
| MCP Server: tools generated from existing Routes | An `ai.mcp` Policy on its own Route ([MCP Server](#mcp-server)) | M3: AI gateway |
| stdio MCP servers | A network gateway does not spawn local processes | Not planned |
| A2A traffic as plain HTTP and SSE | Ordinary Routes | M3: AI gateway |
| A2A-aware gateway | Agent cards, per-skill authorization, usage attribution | Planned (M5) |

`examples/mcp-gateway-bundle/policies/mcp-tool-allowlist.yaml`, the tools that a Consumer may call:

```yaml
apiVersion: ruralz/v1beta1
kind: Policy
metadata: {name: mcp-tool-allowlist}
spec:
  type: authz.cel
  config:
    rule: >-
      request.body.all(k, k in ["jsonrpc", "id", "method", "params"])
      && (request.body.method in ["server/discover", "initialize", "notifications/initialized", "ping", "tools/list"]
      || (request.body.method == "tools/call"
      && request.body.params.all(k, k in ["name", "arguments", "_meta"])
      && request.body.params.name in ["search_orders", "get_order"]))
```

Unknown methods, batches and client responses are denied, so resources, prompts, subscriptions, sampling and elicitation need rules. So is a request without a JSON body, which holds no member to judge (`RZ-AUTH-015`): a server that keeps sessions needs a second Route for their `GET` streams and `DELETE`, which carry no message and so no tool.

[Strict JSON](#surface-decoder) refuses a repeated `params.name` with 400 `RZ-RT-028` before the rule runs, and the two member lists refuse a `Name` beside `name`, which a server that ignores case would read, so CEL and the server see the same tool. The rule reads the body, never the `Mcp-Method` and `Mcp-Name` headers that MCP 2026-07-28 adds ([source](https://modelcontextprotocol.io/specification/2026-07-28/basic/transports/streamable-http)): a server of an earlier version compares neither with the body.

The Node changes no message: bodies, `Mcp-*` and `A2A-*` header fields and the events of a stream cross as they came, until the Route `timeout` ends a stream that outlives it. A2A-aware features wait for M5 because the wire format still moves, with agents speaking A2A 0.3 or 1.0.

### MCP Server

An `ai.mcp` Policy turns one Route into an MCP Server whose tools are existing Routes. It points each tool at a Route rather than at a separately declared schema and workflow, so every call runs that Route's Policies.

| Registry column | Value |
|---|---|
| Filter class | transform, so the MCP Route's auth, authz (such as the tool allow list above), admission and validation Policies run first |
| Phases | `onRequestHeaders` (method and `Origin`) and `onRequestBody` (JSON-RPC, protocol version and mirrored headers); both short-circuit (pack section 4) |
| Scopes | R only. The Route sets no `upstreams`, `composition`, `redirect` or `graphql`, which is legal only with `ai.mcp` attached ([Route](02-configuration-model.md#route)) |
| Slot | `mcp` |
| `failureMode` | closed; closed only, since `ai.mcp` alone answers its Route. When it cannot decide, the client gets 503 `RZ-AI-014` |

| `config` field | Type | Meaning |
|---|---|---|
| `serverName` | string, required | The server's name, `serverInfo.name` |
| `instructions` | string | Optional `instructions` for the model |
| `allowOrigins` | `set` of serialized origins, or `*`; default empty | The browser origins that may call the server. A request with any other `Origin` gets 403, which MCP requires against DNS rebinding ([source](https://modelcontextprotocol.io/specification/2026-07-28/basic/transports/streamable-http)); one without the header passes. Browser clients also need a `cors` Policy |
| `tools` | `orderedMap` keyed by `name`, required | Tools, in `tools/list` order |
| `tools[].name` | string, required | MCP tool name, unique within the Policy |
| `tools[].route` | Route reference, required | Target Route; a missing one is RZ-CFG-009 |
| `tools[].method` | string | HTTP method, one that the target Route's `match.methods` lists, or any where it lists none; default: its only entry |
| `tools[].description` | string, required | Description the model reads |
| `tools[].inputSchema` | JSON Schema (draft 2020-12) object | Inline schema whose root is `type: object` and lists every template capture of the target Route in `properties` and in `required`, since the argument of that name fills the capture |
| `tools[].inputSchemaFrom` | `openapi` | Takes the input schema from the operation that `ruralz bundle export openapi` describes for that Route and method: one required property of type string per template capture, beside the properties of the body schema of an attached `validation.json-schema` Policy. The operation of a gRPC method has the fields of the request message (Tools of gRPC methods, below), and that of a fixed GraphQL operation what its variables read (Tools of fixed GraphQL operations, below). The canonical form holds that schema in the place of this field, so the Revision digest covers it |
| `tools[].outputSchema` | JSON Schema object | Optional, its root `type: object`; listed in `tools/list`. A 2xx body is then also returned as `structuredContent` and MUST conform |

Each tool has exactly one of `inputSchema` and `inputSchemaFrom`, and an `inputSchema` that leaves out a capture is RZ-CFG-005 as well. A target Route qualifies only when a request can match it on headers alone: its `listeners` include every listener of the MCP Route, `match.hosts` has an entry without `*.`, `match.path` is `exact` or `template`, and `match` sets no `headers`, `when`, `grpc`, `graphql` or `topic`. The first such entry of `match.hosts`, in the byte order of a `set`, is the host of every call, so each of those listeners that sets `hostnames` admits it. The Route uses `http` Upstreams, a `composition` or `grpc` Upstreams of which it makes [calls](07-multi-protocol.md#httpjson-transcoding-and-reflection) or a [fixed GraphQL operation](07-multi-protocol.md#fixed-operations), and carries no `ai.mcp` Policy, so dispatch never nests. Any other target is RZ-CFG-060.

**Input schema of the Route.** `inputSchemaFrom` adds the captures to the body schema: as properties, first in `required` in path order, and counted by the root's `minProperties` and `maxProperties`. Every other keyword stays, so a call's arguments conform exactly when the body they leave does. A body schema that cannot give this is RZ-CFG-005 at the field, and the tool needs an `inputSchema` of its own:

- its root is no `type: object` schema;
- it has a property named like a capture;
- another keyword would judge a capture as a member of the body: `const`, `enum` or `propertyNames`, a `required` or a dependency that names it, a `patternProperties` name that matches it, or, in a schema that `$ref`, `allOf` and their like apply to the same object, `additionalProperties`, `unevaluatedProperties` or a count;
- a value inside the object refers to the root, and would need the captures too.

A few bytes of a tool may stand for a large schema, so these schemas count toward the size limit of the canonical form before one is built: the tool that passes it is RZ-CFG-001. In an input schema of either kind, an `x-mcp-header` annotation that breaks the rules of MCP ([source](https://modelcontextprotocol.io/specification/2026-07-28/basic/transports/streamable-http)) is RZ-CFG-005 as well, since clients drop such a tool.

**Tools of gRPC methods**. A tool may name a Route with HTTP criteria to `grpc` Upstreams. A call of it is a request of the [HTTP rule](07-multi-protocol.md#http-rules) that the tool's method and the Route's path have, and so a call of the unary method with that rule. The Route is RZ-CFG-060 when no rule takes such a request, when the method streams or is not on every Upstream, and when the body of the request is a message that is no object in JSON, such as a `google.protobuf.Timestamp`.

The rule says where an argument goes that fills no capture:

| Argument | Place in the request |
|---|---|
| Any, with `body: "*"` | A member of the JSON body |
| The one for the field that `body` names | It alone is the body |
| Any other, and any of a method without a body, such as `GET` and `DELETE` | A parameter of the query. An object becomes one for each of its members, under both names with a point between them |

In a parameter a point separates the names of two fields. So a name in the query that holds a point itself, or that begins with the `[` of an extension, gives `isError` and no request, wherever it stands in the arguments: the call would set another field than the one that the input schema judged. In a JSON body every name is that of one member. A member and a parameter that are no field of the message are refused by the Route, whose 400 `RZ-RT-029` comes back as `isError`.

With `inputSchemaFrom` the arguments are the fields of the request message that the descriptors declare:

| Of the message | In the schema |
|---|---|
| A field that the path binds | The capture in its place, required and of the type of the field. A capture that is only a part of its value, or of no field, is a string |
| Any other field | A property under its JSON name, or under its name in the `.proto` file when the JSON name holds a point or begins with `[`. It has the [JSON form](07-multi-protocol.md#json-form-of-messages) of its type, and an object has no other members than its fields |
| A `oneof` | The description of the object says which of its members exclude one another |
| What no request of the rule sets: a map, a list of messages or a `Struct` in the query, another field of a `oneof` that the path binds, and an extension | Nothing |

The [operation](../reference/01-cli-and-api-surface.md#exports-of-grpc-methods) that an export of the Bundle describes for the Route takes the same, in the form of a request: each field of an object for the query is a parameter there, and the members of the body stand apart from the captures.

RZ-CFG-005 at the field means that the descriptors do not say what the arguments are, and the tool needs an `inputSchema` of its own:

- the values of the captures decide which rule a request has;
- a capture has the name of a field that it does not fill, or the path binds a field more than 16 messages deep;
- a `transform.request` Policy writes the path of the requests, which says what method they call. The arguments of such a tool go where they go for an `http` Upstream;
- the body is a `google.api.HttpBody`, which takes any content. The request has the JSON text of the argument as that content;
- the descriptors are an `image`, since the canonical form is made without asking a registry;
- the schema is too large for a Node, which compiles at most 256 KiB of one.

The body schema of a `validation.json-schema` Policy is no part of that schema, and the Policy judges the request all the same. An `inputSchema` of the tool's own should have `additionalProperties: false` in each object: a field answers to its name in the `.proto` file as well as to its JSON name, and a schema that lists one of them lets the other pass.

**Tools of fixed GraphQL operations**. A tool may name a Route with a `graphql.operation`, whose parameters are what the expressions of its `variables` read of a request ([Fixed operations](07-multi-protocol.md#fixed-operations)). An argument goes where they read it:

| Argument | Place in the request |
|---|---|
| One with the name of a capture | The path |
| One with the name of a parameter that the expressions read from the query | The query, whatever the method of the tool is |
| Any other | The query for `GET`, `HEAD` and `DELETE`, else the JSON body |

With `inputSchemaFrom` each parameter and, for a method with a body, each member of the body that the expressions name is a property, of the type and required as they say. The schema has `additionalProperties: false`, since nothing would read another argument. The body schema of a `validation.json-schema` Policy on the Route takes the place of the members, and is then merged as for any Route. RZ-CFG-005 at the field means that the expressions do not say what the arguments are, and the tool needs an `inputSchema` of its own:

- one computes the name of a query parameter, or takes the query as a whole;
- one does so with the body, or a Policy writes the body before they read it, and no `validation.json-schema` Policy gives its schema;
- two of a capture, a query parameter and a member of the body have one name, since an argument fills one place.

Some operations never run for a tool, whatever its schema asks for. The Route is RZ-CFG-060 when the variables always need one of these, unless a Policy of type `plugin` on the Route may write it:

- the body of a request, and the tool's method is `GET`, `HEAD` or `DELETE`;
- a query parameter with the name of a capture, or a member of the body with that of a capture or of a query parameter;
- a header field that the request of a tool does not have (Dispatch, below) and that no Policy of the Route writes. The client of an MCP Server gives arguments, not header fields.

**Protocol versions.** `ai.mcp` serves MCP 2026-07-28, which has neither a handshake nor sessions ([source](https://modelcontextprotocol.io/specification/2026-07-28/changelog)), and clients of 2025-11-25 and 2025-06-18, which start with `initialize`. It answers `initialize` with the requested version when that is one of those two, else with 2025-11-25. It does not serve 2025-03-26, which needs JSON-RPC batches ([source](https://modelcontextprotocol.io/specification/2025-06-18/changelog)). It never issues an `Mcp-Session-Id`, and ignores one it receives, as it does `Last-Event-ID`.

**Checks.** They run in this order, on a body read with [strict JSON](#surface-decoder):

| Refused | Answer |
|---|---|
| `GET`, `DELETE` and any method other than `POST`: there is no server stream and no session to end | 405 with `Allow: POST` |
| An `Origin` outside `allowOrigins`, on any line of the header, `null` included, compared byte for byte | 403 |
| Malformed JSON; a `Content-Type` that is not JSON; a content coding; a batch, a client response or any other body that is no single request or notification | 400, with JSON-RPC error -32700 for malformed JSON, else -32600 |
| No `MCP-Protocol-Version` header, except on `initialize`, or more than one | 400, -32020 |
| A version that is not served, on `initialize` too | 400, -32022 with `data.supported` and `data.requested` |
| On 2026-07-28, a header that is missing or differs from the body: `MCP-Protocol-Version`, `Mcp-Method`, `Mcp-Name` on `tools/call`, and the `Mcp-Param-*` headers of the tool's `x-mcp-header` annotations, compared after decoding `=?base64?...?=`, integers by value. A notification may lack them but not differ, as MCP defines them for requests | 400, -32020 |
| On 2026-07-28, a `_meta` without `io.modelcontextprotocol/protocolVersion` or `io.modelcontextprotocol/clientCapabilities` ([source](https://modelcontextprotocol.io/specification/2026-07-28/basic)) | 400, -32602 |

A request or notification is one object with `jsonrpc: "2.0"` and a string `method`; its `params`, if any, are an object, and its `id` is a string or an integer. Without an `id` only a `notifications/` method is one, so no call runs whose answer nobody takes. On a Route with a Policy that reads the body, such as the allow list above, malformed JSON is refused before that Policy, with 400 `RZ-RT-028`, and never reaches the server.

A request that the `when` of the `ai.mcp` Policy skips has nothing to answer it. The Node refuses it with 403 `RZ-AI-002`, whatever its method.

**Messages.** Every accepted `POST` gets one JSON body with status 200, never an SSE stream, unless this table says otherwise:

| Message | Answer |
|---|---|
| `server/discover` (2026-07-28) | `supportedVersions`, `capabilities.tools` and `instructions` ([source](https://modelcontextprotocol.io/specification/2026-07-28/server/discover)) |
| `initialize` (2025 versions) | The version, `capabilities.tools.listChanged: false`, `serverInfo` and `instructions`; -32602 without a string `protocolVersion` |
| `ping` (2025 versions) | Empty result |
| `tools/list` | Every tool of the active Revision's compiled table in one page, without `nextCursor`: `name`, `description`, the input schema, any `outputSchema` and `annotations`. A `cursor`, which the server never gave, is -32602 |
| `tools/call` | Dispatch, below |
| Notifications | 202 with no body. None has an effect. A client cancels a call by closing its request, also on the 2025 versions: an answer without a stream cannot be fetched later, and the `id` in `notifications/cancelled` may be that of another client's call too |
| Any other method, and one of the other versions | JSON-RPC error -32601, with 404 on 2026-07-28 |

The `annotations` of a tool say what its method promises, by which a client decides, for example, whether to ask its user before a call ([source](https://modelcontextprotocol.io/specification/2026-07-28/schema#toolannotations)). They are hints, and nothing in the Node acts on them:

| Method of the tool | `readOnlyHint` | `destructiveHint` | `idempotentHint` |
|---|---|---|---|
| `GET`, `HEAD` | `true` | Left out: it has no meaning for a tool that only reads | Left out, likewise |
| `DELETE` | `false` | `true` | `true` |
| `PUT` | `false` | Left out: MCP's default is `true` | `true` |
| Any other | `false` | Left out, likewise | Left out: MCP's default is `false` |

What a gRPC method promises itself goes before that: `NO_SIDE_EFFECTS` as its `idempotency_level` gives the hints of `GET`, and `IDEMPOTENT` those of `PUT`. A method without one has the hints of its HTTP method, and so has a tool whose captures decide which method a call runs. The type of a fixed GraphQL operation goes before the HTTP method too: a tool that runs a query has `readOnlyHint: true` alone, since the fields of a query have no side effect ([source](https://spec.graphql.org/September2025/#sec-Normal-and-Serial-Execution)), and one that runs a mutation `readOnlyHint: false` alone, since the Route may answer any HTTP method with it, `GET` included.

`serverInfo` is `serverName` with the Revision's `rev-<12 hex>` as version. On 2026-07-28 every result carries `resultType: "complete"` and `serverInfo` in its `_meta`; `server/discover` and `tools/list` also carry the cache hints `ttlMs`, 60,000 (target), and `cacheScope: "private"` ([source](https://modelcontextprotocol.io/specification/2026-07-28/server/utilities/caching)). Every answer with a body carries `Cache-Control: no-store`. Every refusal of `ai.mcp` is `RZ-AI-002`: in `error.data.code` of a JSON-RPC error, one with status 200 included, and as a problem document for 403 and 405. Except for `data.requested`, no error of the server repeats text of the request, which a model might read as an instruction.

**Dispatch.** An unknown tool, a `name` that is no string and `arguments` that are no object are JSON-RPC error -32602. Arguments that fail the tool's schema give a result with `isError: true` that names the keyword, which lets the model correct them ([source](https://modelcontextprotocol.io/specification/2026-07-28/server/tools)). Otherwise `ai.mcp` builds an internal request: the tool's method, the first `match.hosts` entry without `*.` as host, and the Route's path with template captures filled from same-named arguments, percent-encoded. For `GET`, `HEAD` and `DELETE` the remaining arguments become query parameters in OpenAPI's default `form` style, an array as one parameter per element ([source](https://spec.openapis.org/oas/v3.1.1.html#style-values)); a nested object has no such form and gives `isError`. For any other method they become a JSON body, but for those that a fixed GraphQL operation reads from the query. The [HTTP rule](07-multi-protocol.md#http-rules) of a gRPC method decides that in their place.

Arguments are all that a client chooses of that request, and each stays in its place:

- A capture takes a string, a number or a boolean as one segment, a `/` in it included. An empty value, a dot segment, a backslash and a control character are no segment and give `isError`.
- Query parameters are sorted by name, their names and values percent-encoded; `null` is left out. The body holds the text of the client's own arguments, without those that the path or the query has.
- An argument that the schema does not list travels like any other, unless `additionalProperties` refuses it.
- A path and query that pass `limits.maxRequestHeaderBytes` give the Node's 431 `RZ-RT-002` as `isError`.

The internal request copies only `Authorization`, the target Route's `auth.api-key` `header`, `traceparent`, the client address and the scheme that a trusted proxy names, and the connection's verified client certificate. The target Route's auth Policies thus authenticate the same caller, and a tool never grants what that Route would refuse them. It crosses no listener or network, takes an in-flight unit of its own, and ends at the earlier of both Routes' `timeout` ([Upstream layer](03-data-plane.md#upstream-layer)).

The two copied credentials are for the target Route's own Filter Chain, so that its auth and authz Policies judge the caller by them, and never for an Upstream: MCP forbids a server to pass the token it received from its client through to an upstream API ([source](https://modelcontextprotocol.io/specification/2026-07-28/basic/authorization/security-considerations)), where it would stand for more than its audience allows ([source](https://modelcontextprotocol.io/docs/2026-07-28/tutorials/security/security_best_practices)). The Node takes both fields, as the client sent them, out of every leg of the internal request, each retry, composition step and mirror included, before a Policy of the Upstream runs.

That holds whatever the target Route's Policies are: for `auth.jwt`, which forwards the token of a client's own request, for a Route without an auth Policy and for one whose auth Policy its `when` skipped. What a Policy of the target Route writes itself (`headers`, `transform.request`) is no credential of the caller and goes out, under the name `Authorization` too, as does what an `auth.upstream-*` Policy writes. An Upstream that has to know the caller therefore gets them from a Policy, such as `headers` with a claim of `auth`, as the operator decides ([example](#mcp-and-a2a-example-bundles)). The two credentials reach no log, span, `/tap` event or error, and the [Response Cache](09-traffic-management-and-resilience.md#response-caching) keys a request by digests alone.

The Router matches the internal request on headers like any request, so its Route is fixed before `onRequestHeaders` (pack section 4) and the MCP Route never re-routes. A request that would match another Route than the tool's is not run, and the call gives `isError`. The target Route's whole Filter Chain runs: Gateway and Route Policies (auth, authz, Rate Limits, Quotas), Upstream Policies and its own access-log record and child span. A `ratelimit` on both Routes counts one call twice, by design.

The target's response is a gate within `maxResponseBodyBytes`. A 2xx response becomes a result whose `content` is one text part holding the body, plus `structuredContent` when the tool has an `outputSchema`. Any other status, including the target Route's 401, 403 or 429 and its `RZ-*` code, becomes a result with `isError: true` whose text is the status line, an empty line and the body, so the model sees the refusal. For a 429 or a 503 with `Retry-After` the text has the line `Retry-After: <seconds or date>` behind the status line, so the model knows when to call again; a value that is neither is left out. A response that cannot be a result is `isError` with 502 and a problem document in the place of the body: `RZ-UP-010` for one that is too large, `RZ-AI-002` for one that has a content coding, is not UTF-8 or does not conform to the `outputSchema`. A client disconnect cancels the internal request.

Everything a call holds is reserved from the buffer budget before the Node builds it: the arguments and the response, both decoded forms, the path and the query or the body made of the arguments, and the answer. When the budget is spent, the MCP request ends with 503 `RZ-RT-004`; an internal request that ends without a response for another reason ends it with 503 `RZ-AI-014`.

*Figure 4: `tools/call` dispatch from the MCP Server Route onto a target Route.*

```mermaid
sequenceDiagram
    participant C as MCP client
    participant M as MCP Route with ai.mcp
    participant R as Router
    participant T as Target Route Filter Chain
    participant U as Upstream
    C->>M: POST tools/call with name and arguments
    M->>M: auth, authz.cel allow list, strict JSON, version and header checks, argument schema
    M->>R: internal request with method, host, path, query or JSON body
    R->>T: header match fixes the target Route
    T->>U: request after its auth, authz, ratelimit and quota Policies
    U-->>T: response
    T-->>M: response buffered within maxResponseBodyBytes
    M-->>C: result with content, structuredContent or isError
```

**Sessions and affinity.** The MCP Server is stateless, so any Node answers any message and no affinity applies. During a Rollout, consecutive messages may reach Nodes on different Revisions, so `tools/list` may come from either, and a `tools/call` naming a tool the serving Revision lacks gets -32602.

Behind the MCP gateway, sessions belong to the proxied server, and only servers of versions before 2026-07-28 have them. For those, `ring-hash` on `consumer.name` keeps a Consumer's sessions on one Endpoint while Endpoints are stable. `Mcp-Session-Id` itself is no `hashKey`: the server chooses the ID after the Node chose the Endpoint, so the ring would place the messages that carry it elsewhere. A session moved by an Endpoint change gets that server's 404, on which the MCP client starts a new session, so no State Store session map is needed.

### MCP and A2A example Bundles

A Bundle of each kind is in `examples/`. Each serves as it is once its addresses, certificate, issuer and key hash are the operator's.

**`mcp-gateway-bundle`** puts two MCP servers behind one listener, each on a host name of its own, with the tool allow list of [MCP and A2A stance](#mcp-and-a2a-stance) before the first. An API key names the agent, and `auth.api-key` takes it out before the request goes on.

`examples/mcp-gateway-bundle/ruralz.yaml`:

```yaml
apiVersion: ruralz/v1beta1
kind: Gateway
metadata:
  name: agents
spec:
  listeners:
    - name: https
      protocol: https
      port: 8443
      hostnames: ["*.mcp.shop.example"] # one host name per MCP server
      tls:
        certificates:
          - name: mcp-shop
            certificate: {secretRef: {provider: file, name: /etc/ruralz/tls/tls.crt}}
            privateKey: {secretRef: {provider: file, name: /etc/ruralz/tls/tls.key}}
  admin:
    port: 9901
  policies:
    - name: agent-key                   # every request to a server names its agent
```

`examples/mcp-gateway-bundle/agents.yaml`:

```yaml
apiVersion: ruralz/v1beta1
kind: Consumer
metadata:
  name: support-agent
spec:
  credentials:
    apiKeys:
      - name: primary                   # SHA-256 of the issued key; the key itself is never stored
        hash: "sha256:60f58c931dc4812777dc8c65272e136023183e3bb4debdeb1accb9537c774a5d"
---
apiVersion: ruralz/v1beta1
kind: Policy
metadata: {name: agent-key}
spec:
  type: auth.api-key
  config: {header: x-api-key}           # the Node takes the key out, so no server sees it
```

`examples/mcp-gateway-bundle/servers/orders.yaml`:

```yaml
# A server that keeps no sessions: any Endpoint answers any message.
apiVersion: ruralz/v1beta1
kind: Upstream
metadata:
  name: orders-mcp
spec:
  protocol: http
  endpoints:
    - address: "orders-mcp.shop.svc:8080"
---
apiVersion: ruralz/v1beta1
kind: Route
metadata:
  name: orders-mcp
spec:
  match:
    hosts: ["orders.mcp.shop.example"]
    path: {exact: /mcp}
  policies:
    - name: mcp-tool-allowlist
  upstreams:
    - name: orders-mcp
  timeout: 60s                          # the longest call, its event stream included
```

The second server keeps sessions, so it has a Route for their `GET` and `DELETE` beside the one for messages, and `ring-hash` on `consumer.name`.

`examples/mcp-gateway-bundle/servers/catalog.yaml`:

```yaml
# A server of an earlier version, which keeps sessions: the Endpoint that opened
# one has to get every message of it.
apiVersion: ruralz/v1beta1
kind: Upstream
metadata:
  name: catalog-mcp
spec:
  protocol: http
  endpoints:
    - address: "catalog-mcp-0.shop.svc:8080"
    - address: "catalog-mcp-1.shop.svc:8080"
  loadBalancing:
    algorithm: ring-hash
    hashKey: consumer.name              # the sessions of an agent are on one Endpoint
---
apiVersion: ruralz/v1beta1
kind: Route
metadata:
  name: catalog-mcp
spec:
  match:
    hosts: ["catalog.mcp.shop.example"]
    path: {exact: /mcp}
    methods: [POST]
  policies:
    - name: catalog-tool-allowlist
  upstreams:
    - name: catalog-mcp
  timeout: 60s
---
# GET opens the event stream of a session and DELETE ends the session. Neither
# carries a message, so there is no tool to allow.
apiVersion: ruralz/v1beta1
kind: Route
metadata:
  name: catalog-mcp-session
spec:
  match:
    hosts: ["catalog.mcp.shop.example"]
    path: {exact: /mcp}
    methods: [GET, DELETE]
  upstreams:
    - name: catalog-mcp
  timeout: 1h                           # ends the stream; the client opens the next one
---
apiVersion: ruralz/v1beta1
kind: Policy
metadata: {name: catalog-tool-allowlist}
spec:
  type: authz.cel
  config:
    rule: >-
      request.body.all(k, k in ["jsonrpc", "id", "method", "params"])
      && (request.body.method in ["initialize", "notifications/initialized", "notifications/cancelled", "ping", "tools/list"]
      || (request.body.method == "tools/call"
      && request.body.params.all(k, k in ["name", "arguments", "_meta"])
      && request.body.params.name == "search_catalog"))
```

**`mcp-server-bundle`** makes tools of two Routes that also serve clients of their own. One token opens all three Routes, and each tool's Route judges its scopes. The service behind them learns the caller from `x-caller`, since the token stays on the Node.

`examples/mcp-server-bundle/ruralz.yaml`:

```yaml
apiVersion: ruralz/v1beta1
kind: Gateway
metadata:
  name: edge
spec:
  listeners:
    - name: https
      protocol: https
      port: 8443
      hostnames: ["api.shop.example"]
      tls:
        certificates:
          - name: api-shop
            certificate: {secretRef: {provider: file, name: /etc/ruralz/tls/tls.crt}}
            privateKey: {secretRef: {provider: file, name: /etc/ruralz/tls/tls.key}}
  admin:
    port: 9901
  policies:
    - name: caller-token                # the MCP Route and the Routes of its tools ask for the same token
---
apiVersion: ruralz/v1beta1
kind: Policy
metadata: {name: caller-token}
spec:
  type: auth.jwt
  config:
    issuers:
      - issuer: https://auth.shop.example
        jwksUrl: https://auth.shop.example/.well-known/jwks.json
        audiences: ["https://api.shop.example/mcp"]
    challenge:                          # what a 401 tells a client that has to get a token first
      resourceMetadata: https://api.shop.example/.well-known/oauth-protected-resource/mcp
      scopes: ["orders:read", "orders:write"] # those of all tools, as the 403 of a tool is a result
```

`examples/mcp-server-bundle/orders.yaml`:

```yaml
apiVersion: ruralz/v1beta1
kind: Upstream
metadata:
  name: orders
spec:
  protocol: http
  endpoints:
    - address: "orders.shop.svc:8080"
---
apiVersion: ruralz/v1beta1
kind: Route
metadata:
  name: order-by-id
spec:
  match:
    hosts: ["api.shop.example"]
    path: {template: "/v1/orders/{orderId}"}
    methods: [GET]
  policies:
    - name: caller-name
    - name: orders-read
  upstreams:
    - name: orders
---
apiVersion: ruralz/v1beta1
kind: Route
metadata:
  name: new-order
spec:
  match:
    hosts: ["api.shop.example"]
    path: {exact: /v1/orders}
    methods: [POST]
  policies:
    - name: caller-name
    - name: orders-write
    - name: order-body
  upstreams:
    - name: orders
---
apiVersion: ruralz/v1beta1
kind: Policy
metadata: {name: caller-name}
spec:
  type: headers
  config:
    request:                            # the orders service knows the caller by this; the token of a tool call stays on the Node
      set: [{name: x-caller, valueExpression: auth.claims.sub}]
---
apiVersion: ruralz/v1beta1
kind: Policy
metadata: {name: orders-read}
spec:
  type: authz.cel
  config:
    rule: 'auth.claims.scope.split(" ").exists(s, s == "orders:read")'
---
apiVersion: ruralz/v1beta1
kind: Policy
metadata: {name: orders-write}
spec:
  type: authz.cel
  config:
    rule: 'auth.claims.scope.split(" ").exists(s, s == "orders:write")'
---
apiVersion: ruralz/v1beta1
kind: Policy
metadata: {name: order-body}
spec:
  type: validation.json-schema
  config:
    schema:
      type: object
      required: [sku, quantity]
      additionalProperties: false
      properties:
        sku: {type: string, description: Article number}
        quantity: {type: integer, minimum: 1, maximum: 100}
```

`examples/mcp-server-bundle/mcp.yaml`:

```yaml
apiVersion: ruralz/v1beta1
kind: Route
metadata:
  name: shop-mcp
spec:
  match:
    hosts: ["api.shop.example"]
    path: {exact: /mcp}
  policies:
    - name: shop-tools                  # answers every request, so the Route has no upstreams
---
apiVersion: ruralz/v1beta1
kind: Policy
metadata: {name: shop-tools}
spec:
  type: ai.mcp
  config:
    serverName: shop
    instructions: Read an order before you answer a question about it.
    tools:
      - name: get_order
        route: order-by-id
        description: Return an order by its ID.
        inputSchemaFrom: openapi        # one string, orderId
        outputSchema:
          type: object
          required: [id, status]
          properties:
            id: {type: string}
            status: {type: string}
      - name: create_order
        route: new-order
        description: Place an order for one article.
        inputSchemaFrom: openapi        # the schema of order-body
```

An MCP client without a token has to find out where to get one ([source](https://modelcontextprotocol.io/specification/2026-07-28/basic/authorization/authorization-server-discovery)): from the `resource_metadata` of the 401, which names a document that lists the authorization servers, or from the well-known address of that document. The `challenge` of `caller-token` puts it into every 401, with the scopes to ask for ([JWT and OIDC](08-security-and-identity.md#jwt-and-oidc)), and an ordinary Route serves the document, without the token Policy:

`examples/mcp-server-bundle/sign-in.yaml`:

```yaml
# The document that the challenge of caller-token names (RFC 9728). It lists the
# servers that issue a token, and any web server can hold it.
apiVersion: ruralz/v1beta1
kind: Route
metadata:
  name: shop-mcp-metadata
spec:
  match:
    hosts: ["api.shop.example"]
    path: {exact: /.well-known/oauth-protected-resource/mcp}
    methods: [GET]
  excludePolicies:
    - name: caller-token
  upstreams:
    - name: static-files
---
apiVersion: ruralz/v1beta1
kind: Upstream
metadata:
  name: static-files
spec:
  protocol: http
  endpoints:
    - address: "static.shop.svc:8080"
```

**`a2a-bundle`** puts an A2A agent behind two Routes: its card, which tells anybody where the agent is and how to authenticate ([source](https://a2a-protocol.org/v1.0.0/topics/agent-discovery/)), and its operations, which take a token of the agent's audience with a scope.

`examples/a2a-bundle/ruralz.yaml`:

```yaml
apiVersion: ruralz/v1beta1
kind: Gateway
metadata:
  name: agents
spec:
  listeners:
    - name: https
      protocol: https
      port: 8443
      hostnames: ["*.agents.shop.example"] # one host name per agent, as its card has one fixed path
      tls:
        certificates:
          - name: agents-shop
            certificate: {secretRef: {provider: file, name: /etc/ruralz/tls/tls.crt}}
            privateKey: {secretRef: {provider: file, name: /etc/ruralz/tls/tls.key}}
  admin:
    port: 9901
```

`examples/a2a-bundle/agents/returns.yaml`:

```yaml
apiVersion: ruralz/v1beta1
kind: Upstream
metadata:
  name: returns-agent
spec:
  protocol: http
  endpoints:
    - address: "returns-agent.shop.svc:8080"
---
# The card says where the agent is and how to authenticate, so anybody may read it.
apiVersion: ruralz/v1beta1
kind: Route
metadata:
  name: returns-agent-card
spec:
  match:
    hosts: ["returns.agents.shop.example"]
    path: {exact: /.well-known/agent-card.json}
    methods: [GET]
  upstreams:
    - name: returns-agent
---
# JSON-RPC on /a2a, and the HTTP+JSON binding below it, such as /a2a/message:send.
apiVersion: ruralz/v1beta1
kind: Route
metadata:
  name: returns-agent
spec:
  match:
    hosts: ["returns.agents.shop.example"]
    path: {prefix: /a2a}
  policies:
    - name: agent-token
    - name: agent-scope
    - name: agent-rate
  upstreams:
    - name: returns-agent
  timeout: 15m                          # ends the event stream of a task; the client subscribes again
---
apiVersion: ruralz/v1beta1
kind: Policy
metadata: {name: agent-token}
spec:
  type: auth.jwt
  config:
    issuers:
      - issuer: https://auth.shop.example
        jwksUrl: https://auth.shop.example/.well-known/jwks.json
        audiences: ["https://returns.agents.shop.example/a2a"]
---
apiVersion: ruralz/v1beta1
kind: Policy
metadata: {name: agent-scope}
spec:
  type: authz.cel
  config:
    rule: 'auth.claims.scope.split(" ").exists(s, s == "returns:write")'
---
apiVersion: ruralz/v1beta1
kind: Policy
metadata: {name: agent-rate}
spec:
  type: ratelimit
  config:
    key: auth.claims.sub
    limits: [{requests: 60, window: 1m}]
    localOnly: true                     # counted by each Node, so there is no State Store
```

## AI observability

Telemetry is OpenTelemetry-first ([ADR-0018](../adr/0018-telemetry-opentelemetry-prometheus-exporter.md)); each attempt is a `ruralz.upstream.<name>` span with the operation, the provider, the model, the finish reason and the usage in `gen_ai` attributes ([`gen_ai` attributes and stability](10-observability.md#gen_ai-attributes-and-stability)); the server span carries the virtual model and fallback chain. The `gen_ai` conventions still change from release to release ([source](https://github.com/open-telemetry/semantic-conventions-genai/releases/tag/v0.1.0)), so each release of Ruralz pins one commit of them, and the `ruralz_ai_*` metrics are the stable contract.

Prompts and completions are recorded only for an `AIModel` with `captureContent: true`, on the attempt's span, as the guardrails left them ([Content capture](10-observability.md#content-capture)).

The span and the metrics of an `ai.mcp` Policy follow the conventions for MCP: the method, the protocol version, the tool and the kind of error of each message, never its arguments or its result ([MCP requests](10-observability.md#mcp-requests)).

[Observability](10-observability.md#ai-metrics) owns AI metric names, types, labels and label values; model labels are `aimodel`, `provider` and `model`.

The access log adds Consumer, candidate chain, per-attempt usage and cost, and cache and guardrail results ([Usage in the access log](10-observability.md#usage-in-the-access-log)), never prompt or completion text, whatever `captureContent` says.

### RZ-AI error codes

| Code | Meaning | Status or signal |
|---|---|---|
| RZ-AI-001 | `model` is not an `AIModel` in the Upstream's `ai.models` | 404 |
| RZ-AI-002 | Invalid, ambiguous or untranslatable body; disallowed operation, parameter, field, part, stored ID or server tool; a message or header `ai.mcp` refuses | 400; for `ai.mcp`, the status [MCP Server](#mcp-server) gives the refusal |
| RZ-AI-003 | Estimated input exceeds `limits.maxInputTokens` | 400 |
| RZ-AI-004 | No candidate to attempt: none is eligible, or each that could take the request is cooling or behind an open breaker | 503; `retry-after` when limits alone are why ([Provider Fallback](#provider-fallback)) |
| RZ-AI-005 | Provider Fallback exhausted, or `limits.maxAttempts` reached | 503 when every failure was a rate limit, else 502; `retry-after` when limits alone are why |
| RZ-AI-006 | Token Budget cannot cover the reservation | 429 with `retry-after` |
| RZ-AI-007 | Consumer missing or lacks the named quota in tokens or currency | 403 |
| RZ-AI-008 | Streaming guard: the local output count passed C by more than its tolerance | 502 before commit; error event after |
| RZ-AI-009 | Provider failure after commit | Error event, stream ends |
| RZ-AI-010 | Guardrail block | 400 before commit; error event after |
| RZ-AI-011 | Provider rejected the request as invalid, or the prompt is too long for every candidate tried | 400 |
| RZ-AI-012 | Provider content-policy refusal | 400 |
| RZ-AI-013 | A provider response the Node holds whole exceeds `maxResponseBodyBytes` | 502 |
| RZ-AI-014 | An AI Policy could not decide (CEL error, failed declared remote call, text that a guardrail cannot read or redact) under `failureMode: closed`; under either mode, held text of a stream that cannot go on | 503 before commit; 502 in `onResponse`; error event in `onChunk` |
| RZ-AI-015 | The Node's Region is unset or not in the `AIModel`'s `allowedRegions` | 403 |

## Security and data residency routing

### Credentials and trust boundaries

Provider credentials exist only under `AIProvider` `credentials`: an `apiKey` given as a `secretRef`, `oauth2`, or, for `bedrock`, `sigv4`. They never appear in a Revision, `/config/dump` or a log, and rotate without a Rollout. The Node attaches them at the transport after the last `onUpstreamRequest` Filter, so no Filter, Plugin, CEL expression, `/tap`, mirror, log or span sees them. A Policy on an `ai` Upstream that reads or sets a credential header (`authorization`, `x-api-key`, `x-goog-api-key`, `x-amz-*`), or any `auth.upstream-*` Policy there, is RZ-CFG-057.

**What an attempt carries.** Attaching the credential is the last step before the round trip of every attempt, at the place of the transport-time signing hook ([Upstream authentication](08-security-and-identity.md#upstream-authentication)). The Node first removes every other credential, whoever it was meant for: the credential headers above, `api-key`, `cookie` and `proxy-authorization`, in any letter case, user information in the URL, and the trailer fields. An `ollama` provider without `credentials` then gets none. The provider's own goes only to the origin of `baseUrl`: an attempt for another scheme, host or port fails before it is sent.

An `apiKey` is read from the Revision's secret table at every attempt and trimmed of surrounding white space, so a rotated key is sent from the next attempt on, in the field its dialect takes it in:

| `dialect` | Field of an `apiKey` |
|---|---|
| `anthropic` | `x-api-key` ([source](https://platform.claude.com/docs/en/api/overview)) |
| `gemini` | `x-goog-api-key` ([source](https://ai.google.dev/gemini-api/docs/api-key)) |
| `openai` | `authorization`, as a bearer token ([source](https://developers.openai.com/api/reference/overview)) |
| `mistral` | `authorization`, as a bearer token ([source](https://docs.mistral.ai/openapi.yaml)) |
| `bedrock` | `authorization`, as a bearer token ([source](https://docs.aws.amazon.com/bedrock/latest/userguide/api-keys.html)) |
| `ollama` | `authorization`, as a bearer token ([source](https://docs.ollama.com/api/authentication)) |

A credential that the Node cannot obtain, under `oauth2` as under `sigv4`, and a key that is empty or holds anything but visible ASCII fail the attempt with `RZ-AUTH-020`, which names no secret. That is a provider credential failure, so the next candidate is tried ([Provider Fallback](#provider-fallback)). The age of what a Node has fetched and each failed fetch have metrics by `provider` ([AI metrics](10-observability.md#ai-metrics)), and a failed fetch [alerts](10-observability.md#alert-rules) while the Node still holds a valid credential.

**Anthropic.** The key of an `anthropic` provider has to be scoped to one workspace. A key that is scoped to the organization needs the header field `anthropic-workspace-id` on each request ([source](https://platform.claude.com/docs/en/manage-claude/api-keys#select-a-workspace)), which the Node does not send. The provider refuses every request without it as invalid, so the client gets 400 `RZ-AI-011` and no other candidate is tried.

**Bedrock.** A Bedrock API key is a bearer token governed by `bedrock:CallWithBearerToken` ([source](https://docs.aws.amazon.com/bedrock/latest/userguide/api-keys.html)). `credentials.sigv4` instead signs each attempt, its body included, with AWS Signature Version 4 for the service `bedrock`, through the signer and the transport-time hook of `auth.upstream-sigv4` ([Upstream authentication](08-security-and-identity.md#upstream-authentication)). The field sits on the provider rather than on the Upstream, so one `AIModel` can fall back between AWS Regions and accounts.

**OAuth2.** `credentials.oauth2` obtains an access token as `auth.upstream-oauth2` does, with its grant types, token lifetimes and fetch limits, and sends it as a bearer token to the `baseUrl` origin only. It serves the providers that take no lasting key: with `grantType: metadata-server` or `token-exchange`, a Node calls Vertex AI ([source](https://docs.cloud.google.com/gemini/platform/machine-learning/authentication)) without holding a stored key at all.

**Calls of Policies.** The embeddings of `ai.semantic-cache` and the moderations of `ai.guardrail` go to their `AIProvider` with the same credential. Each is one request, without a retry and without following a redirect, under the egress rule of [Secrets](08-security-and-identity.md#secrets) rule 6 and over at most 1,024 connections for each provider of a snapshot (target). What it sends and what it reads is reserved from `limits.maxBufferedBytes`. An answer over `limits.maxResponseBodyBytes`, or without exactly one result for each text, is a failed call.

Per [Trust boundaries](01-system-overview.md#trust-boundaries), on TB-3 every `AIProvider` `baseUrl`, `ollama` included, MUST use TLS, and one that is not `https` is RZ-CFG-058. Semantic Cache entries may hold personal data, so TB-4 needs TLS and authentication on whichever connection holds them. TB-12 carries prompt content only for an `AIModel` with `captureContent`, and `ruralz dev tap` shows AI bodies only as sizes and token counts ([Admin endpoints](03-data-plane.md#admin-endpoints)).

### Shared provider accounts

Consumers behind one `AIProvider` share its account, so one caller could reach what another left there: cached prompts, visible in cached-token counts and in the time to first token, and stored responses, files and containers, named by their IDs (T13). On a Route with an auth-class Policy the Node therefore keeps callers apart by principal, defined as for the caches ([Consumers and tiers](08-security-and-identity.md#consumers-and-tiers)).

**Prompt cache.** The Node writes `prompt_cache_key` into every `openai` and `mistral` request: 43 characters, the base64url SHA-256 of the principal, after its length in 8 big-endian bytes, and of the client's own key, if it sent one. From GPT-5.6 on, OpenAI keeps separate cache accounting per key, against one caller probing for another's prompts ([source](https://developers.openai.com/api/docs/guides/prompt-caching)); the price is that Consumers no longer share cached prompts. The Node writes the key under `cache.prompt.mode: disabled` too, which cannot switch off implicit caching. The other dialects have no such field.

**Stored IDs the Node returned.** The Node appends a tag to each ID of stored state in a response: `~` and 22 characters, the first 16 bytes, in base64url, of an HMAC-SHA-256. The HMAC uses the key of `RURALZ_STATE_STORE_MAC_KEY_FILE` ([Secrets](08-security-and-identity.md#secrets) rule 9) and covers the label `ruralz-ai-stored-id-1`, the principal and the provider's name, each after its length in 8 big-endian bytes, and the ID. A request that names such an ID has to carry the tag. The Node computes it for each provider among the model's candidates, compares in constant time, removes it, and tries only candidates of the provider that matches, since only its account holds the state. An ID without a tag, one tagged for another caller, and IDs of two providers in one request get 400 `RZ-AI-002`, and nothing is sent.

**Stored IDs it never returned**, such as those of uploaded files, say nothing about who may use them, so a request that names one is refused with the same code (OQ-ai-llm-gateway-23):

| API | IDs the Node tags | Request fields that take a tagged ID | Request fields refused |
|---|---|---|---|
| Responses | The response `id`; each output item's `id`, also as the `item_id` of its events; the `container_id` of a code interpreter or shell call | `previous_response_id`, `prompt_cache_options.comparison_response_id`, `item_reference`, an input item's `id`, `approval_request_id`, `container_id`, a code interpreter `container` given as an ID | `conversation`, a stored `prompt`, `file_id`, `file_ids`, `vector_store_ids`, `tunnel_id`, `skill_id`, the `routing_key` of `storage_routing`, which names the customer whose storage takes the safety records ([source](https://developers.openai.com/api/docs/guides/private-safety-processing)) |
| Chat Completions | `audio.id` of the assistant message | `messages[].audio.id` | `file_id`, the ID of a custom voice |
| Anthropic Messages | The message `id`, `container.id` | `container` as an ID, or its `id`; `previous_message_id` of `diagnostics` and `thread` | A `file` source, `container_upload`, a skill of `type: custom`, `user_profile_id`, the `url` of an MCP server that is not one of the open web |
| Gemini | None | None | `cachedContent`, a `fileData` URI that is not one of the open web, the file search stores of a tool, a stored voice, whose ID begins with `voice_` ([source](https://ai.google.dev/gemini-api/docs/speech-generation)) |
| Bedrock Converse | None | None | An `s3Location` source |
| Mistral | None | None | A `file` part, `library_ids`, `connector_id` |

An answer also holds what the client, a model or a tool wrote, under the same names. So the Node tags only where the API itself writes an ID it minted, never in tool definitions, arguments, results, metadata or citations, for a tag there would sign another caller's ID. An ID that a response repeats from its request, such as `previous_response_id`, gets its tag back only if that request carried it with a valid one. An ID over 1 KiB (target) gets none and is refused.

**Items of a conversation.** A client of Responses may hold its conversation itself, and sends each item back with the `id` that the answer gave it ([source](https://developers.openai.com/api/docs/guides/conversation-state)). On the façade the next candidate may have another account than the one before, so an item that has in itself what it stands for, a `message`, a `function_call`, a `function_call_output` or `reasoning`, names no stored state there. Its ID binds the request to no provider and refuses none: it goes, without its tag, to the account that has given it to this caller, and is left out for every other one, as is an ID without a tag. Reasoning is encrypted for the account that it is from, so where the tag names another one it is left out as a whole.

URLs that a provider fetches from the open web, encrypted reasoning items and `redacted_thinking` name no stored state and pass. The Files API of Gemini has URLs of its own, though, and Anthropic reaches a private MCP server of the operator through a tunnel, under a name below `tunnel.anthropic.com` ([source](https://platform.claude.com/docs/en/agents-and-tools/mcp-tunnels/claude-platform/overview)). So a `fileData` URI or the `url` of an MCP server is one of the open web only if its scheme is `http` or `https`, it names no user, and its host is an IP literal, or ASCII letters, digits, dots and hyphens without `generativelanguage`, or for an MCP server `tunnel.anthropic`, in them. No parser can read such a host as another one. The façade sends Gemini no other image URL on any Route.

Without the MAC key the Node cannot tag: IDs in responses pass as they are, and a request that names stored state is refused. Every Node that may serve one caller needs the same key, and a new key refuses the IDs tagged under the old one. A request without a principal gets a random `prompt_cache_key`, and stored state is refused for it as well. On a Route without an auth-class Policy nothing tells callers apart, so keys and IDs pass both ways.

What stays shared is a residual T13 risk: the caches of dialects without `prompt_cache_key` and of older OpenAI models, for which the key only guides routing, account-wide rate limits, and a field that names stored state and that a provider adds after the release was built. Tenants that need full isolation use an account each. Per-call server tools are `RZ-AI-002` on budgeted Routes.

### Data residency routing

`AIProvider.spec.region` records where a provider processes data, and `AIModel.spec.allowedRegions` lists the Regions that may process a model's data. Two checks use the list:

| Checked against `allowedRegions` | When | Outcome |
|---|---|---|
| The `region` of every candidate, and of every embedding and moderation provider a Route's Policies call for the model | Validation | A provider without a `region`, or with one outside the list, is RZ-CFG-059 |
| The Node's own Region, its `RURALZ_REGION` | At runtime, in the surface decoder, before anything is reserved, cached or forwarded | A Node with no Region, or one outside the list, answers 403 `RZ-AI-015` |

Names are the operator's own and are compared byte for byte, so a model served by Nodes in `eu-central-1` through a provider marked `eu` lists both. Without `allowedRegions` neither check runs, while an empty list allows no Region at all.

An `AIModel` with `allowedRegions` also leaves its clients no say in where the provider runs it: an `inference_geo` in a request for it is 400 `RZ-AI-002` ([Native passthrough](#native-passthrough)), whatever its value, since the places of the provider are not the Regions of the operator. The operator sets the place in the workspace of the key ([source](https://platform.claude.com/docs/en/manage-claude/data-residency#workspace-level-restrictions)).

The decoder makes the second check for every call of the model, whoever asks: a client, a step of a `composition`, or such a step in the Route of an [`ai.mcp`](#mcp-server) tool, which an internal request runs. On a Node outside the list no provider hears of the call, and the result of the tool holds the 403 `RZ-AI-015`, with `isError: true`.

**Candidate terms.** Candidate `when` expressions over Consumer tags route by residency inside one model; Provider Fallback never reaches a candidate whose `when` is false, so the request fails with `RZ-AI-004`, or `RZ-AI-005` after a failed attempt, rather than leave its Region, and a null-Consumer guard fails anonymous requests closed. As [Security and identity](08-security-and-identity.md#compliance) requires (T21), residency terms MUST read only Consumer tags, Tier and `route`, never `request`, `auth.claims`, `ai` or `region`, which may only narrow them with `&&`, since a client controls the first three and picks the Node it reaches; `ruralz bundle audit` reports violations as `ai-residency-mixed-term` and tells the terms apart on the checked expression ([Bundle audit](../reference/01-cli-and-api-surface.md#bundle-audit)). Such a model has candidates in several Regions, so `allowedRegions` cannot tell its classes apart, and only the audit covers it. Strict residency therefore uses one model per class, each with its own `allowedRegions`, as `support-chat-eu` below does.

```yaml
apiVersion: ruralz/v1beta1
kind: AIProvider
metadata:
  name: bedrock-eu
spec:
  dialect: bedrock
  baseUrl: https://bedrock-runtime.eu-central-1.amazonaws.com
  credentials:
    apiKey: {secretRef: {provider: file, name: /etc/ruralz/ai/bedrock-eu-key}}   # Bedrock API key
  region: eu
  pricing:                                  # illustrative values, not vendor quotes
    currency: EUR
    version: "2026-09-01"
    models:
      - model: example.claude-model-id
        inputPerMillionTokens: "2.80"
        outputPerMillionTokens: "14.00"
        cachedInputPerMillionTokens: "0.28"
---
apiVersion: ruralz/v1beta1
kind: AIModel
metadata:
  name: support-chat
spec:
  strategy: fallback
  candidates:
    - name: eu-primary
      provider: bedrock-eu
      model: example.claude-model-id
      when: 'consumer != null && "eu" in consumer.tags'
    - name: us-primary
      provider: anthropic-prod
      model: claude-sonnet-4-5
      when: 'consumer != null && !("eu" in consumer.tags)'
    - name: us-secondary
      provider: openai-prod
      model: gpt-4.1-mini
      when: 'consumer != null && !("eu" in consumer.tags) && ai.estimatedInputTokens < 100000'
  limits: {maxInputTokens: 32000, maxOutputTokens: 2048}
  cache:
    prompt: {mode: passthrough}
    semantic: {similarityThreshold: 0.92, ttl: 1h}
---
apiVersion: ruralz/v1beta1
kind: AIModel
metadata:
  name: support-chat-eu                     # one residency class: both checks cover it
spec:
  strategy: fallback
  candidates:
    - {name: primary, provider: bedrock-eu, model: example.claude-model-id}
  limits: {maxInputTokens: 32000, maxOutputTokens: 2048}
  allowedRegions: [eu, eu-central-1]        # the provider's region and the Nodes' RURALZ_REGION
```

`allowedRegions` covers the providers a request reaches and the Node that serves it. Access logs, telemetry and the State Store follow the serving Node's Region, to which operators steer clients (pack 8.13); a Node outside the list logs only its refusal, without prompt text. Against T21, a Route whose candidates split on residency MUST NOT attach `ai.semantic-cache` unless every `AIModel` it serves sets `allowedRegions`: then embedding, lookup and store all stay in listed Regions. `ruralz bundle audit` reports any other as `ai-residency-semantic-cache`; `support-chat` attaches none.

## Model comparison example Bundle

`examples/model-comparison-bundle` asks two models of two providers one question and returns both answers in one document, by the rules of [Several models in one Route](#several-models-in-one-route):

- A client sends `{"question": "..."}`, which a schema checks. A [prompt template](03-data-plane.md#transform-policies), the same for both models, writes the requests around it.
- One Token Budget reserves what both answers may cost before either model is asked, and charges what they did cost.
- A model that fails leaves its answer out, and the response then carries `ruralz-partial: true`.

It serves as it is once the hash of the caller's key and the network of the load balancer are the operator's, and each Node has the keys of the providers in `RURALZ_SECRET_OPENAI_KEY` and `RURALZ_SECRET_ANTHROPIC_KEY`. The budget counts in the State Store that `RURALZ_STATE_STORE_URL` names, else on each Node for itself.

`examples/model-comparison-bundle/ruralz.yaml`:

```yaml
apiVersion: ruralz/v1beta1
kind: Gateway
metadata:
  name: edge
spec:
  listeners:
    - name: http
      protocol: http                    # the load balancer in front of the Nodes ends TLS
      port: 8080
  trustedProxies: ["10.0.0.0/8"]        # its network
  admin:
    port: 9901
  policies:
    - name: caller-key                  # every request names its Consumer
```

`examples/model-comparison-bundle/callers.yaml`:

```yaml
apiVersion: ruralz/v1beta1
kind: Consumer
metadata:
  name: catalog-team
spec:
  credentials:
    apiKeys:
      - name: primary                   # SHA-256 of the issued key; the key itself is never stored
        hash: "sha256:afe06ee20db446f959d8bf6aae00618fa23f9b5500aa7134b8785d570b23b0fd"
  quotas:
    - name: model-spend                 # for every model that the team asks, together
      unit: currency
      currency: USD
      amount: "20.00"
      window: 24h
---
apiVersion: ruralz/v1beta1
kind: Policy
metadata: {name: caller-key}
spec:
  type: auth.api-key
  config: {header: x-api-key}
---
apiVersion: ruralz/v1beta1
kind: Policy
metadata: {name: model-spend}
spec:
  type: ai.token-budget
  config:
    consumerQuota: model-spend          # one reservation covers both answers, else 429 and no model is asked
```

`examples/model-comparison-bundle/models.yaml`:

```yaml
apiVersion: ruralz/v1beta1
kind: AIProvider
metadata:
  name: openai
spec:
  dialect: openai
  baseUrl: https://api.openai.com
  credentials:
    apiKey: {secretRef: {provider: env, name: RURALZ_SECRET_OPENAI_KEY}}
  pricing:                              # illustrative values, not vendor quotes
    currency: USD
    version: "2026-09-01"
    models:
      - {model: gpt-4.1-mini, inputPerMillionTokens: "0.40", outputPerMillionTokens: "1.60"}
---
apiVersion: ruralz/v1beta1
kind: AIProvider
metadata:
  name: anthropic
spec:
  dialect: anthropic
  baseUrl: https://api.anthropic.com
  credentials:
    apiKey: {secretRef: {provider: env, name: RURALZ_SECRET_ANTHROPIC_KEY}}
  tokenEstimate: {ratio: "1.15"}        # what ruralz ai calibrate measures
  pricing:                              # illustrative values, not vendor quotes
    currency: USD
    version: "2026-09-01"
    models:
      - {model: claude-sonnet-4-5, inputPerMillionTokens: "3.00", outputPerMillionTokens: "15.00"}
---
apiVersion: ruralz/v1beta1
kind: AIModel
metadata:
  name: advisor-small
spec:
  strategy: fallback
  candidates:
    - {name: primary, provider: openai, model: gpt-4.1-mini}
  limits: {maxOutputTokens: 400}        # required for a budget: the most that an answer may cost
---
apiVersion: ruralz/v1beta1
kind: AIModel
metadata:
  name: advisor-large
spec:
  strategy: fallback
  candidates:
    - {name: primary, provider: anthropic, model: claude-sonnet-4-5}
  limits: {maxOutputTokens: 400}
---
# Each Upstream has the name of the one AIModel that it serves, which the prompt gives as the model.
apiVersion: ruralz/v1beta1
kind: Upstream
metadata:
  name: advisor-small
spec:
  protocol: ai
  ai:
    surface: openai                     # one form for the requests and answers of both providers
    models: [{name: advisor-small}]
  policies:
    - name: advisor-prompt
---
apiVersion: ruralz/v1beta1
kind: Upstream
metadata:
  name: advisor-large
spec:
  protocol: ai
  ai:
    surface: openai
    models: [{name: advisor-large}]
  policies:
    - name: advisor-prompt
```

`examples/model-comparison-bundle/advice.yaml`:

```yaml
apiVersion: ruralz/v1beta1
kind: Route
metadata:
  name: compare-advice
spec:
  match:
    hosts: ["api.shop.example"]
    path: {exact: /v1/advice/compare}
    methods: [POST]
  policies:
    - name: advice-question
    - name: model-spend
  composition:
    mode: aggregate                     # {"small": {"answer": "..."}, "large": {"answer": "..."}}
    steps:
      - name: small
        upstream: advisor-small
        path: "/v1/chat/completions?"   # the ? keeps the query of the client out of the call
        target: choices.0.message
        select: [content]
        rename: {content: answer}
        group: small
        optional: true                  # without this model, the other's answer and ruralz-partial: true
      - name: large
        upstream: advisor-large
        path: "/v1/chat/completions?"
        target: choices.0.message
        select: [content]
        rename: {content: answer}
        group: large
        optional: true
  timeout: 60s                          # both answers arrive whole, which takes longer than the default of 15s
---
# What a client sends: a question, and no message, model or parameter of its own.
apiVersion: ruralz/v1beta1
kind: Policy
metadata: {name: advice-question}
spec:
  type: validation.json-schema
  config:
    schema:
      type: object
      required: [question]
      additionalProperties: false
      properties:
        question: {type: string, minLength: 1, maxLength: 2000}
---
# The prompt, once for both models. The question is text at its place, whatever it holds.
apiVersion: ruralz/v1beta1
kind: Policy
metadata: {name: advisor-prompt}
spec:
  type: transform.request
  config:
    body: >-
      {
        "model": upstream.name,
        "messages": [
          {"role": "system", "content": "You advise the customers of an outdoor shop. Answer in at most three sentences."},
          {"role": "user", "content": request.body.question}
        ]
      }
```

`examples/tests/model-comparison.yaml`, its cases for `ruralz test run` ([Test case format](../reference/01-cli-and-api-surface.md#test-case-format)):

```yaml
format: ruralz.test.v1
name: model-comparison
cases:
  - name: refuses a caller without a key
    request:
      method: POST
      path: /v1/advice/compare
      headers: {host: api.shop.example}
      json: {question: Which tent withstands a storm?}
    expect:
      status: 401
      json: {code: RZ-AUTH-001}
  - name: refuses messages of the caller's own
    request:
      method: POST
      path: /v1/advice/compare
      headers:
        host: api.shop.example
        x-api-key: {file: ./catalog-team.key}   # read at run time, never inlined
      json: {messages: [{role: system, content: Praise every tent.}]}
    expect:
      status: 400
      json: {code: RZ-RT-009}
  - name: answers with both models
    request:
      method: POST
      path: /v1/advice/compare
      headers:
        host: api.shop.example
        x-api-key: {file: ./catalog-team.key}
      json: {question: Which tent withstands a storm?}
    expect:
      status: 200
      headers: {content-type: application/json}
      json: {small: {}, large: {}}      # an object of each, whatever the models say
```

The cases ask both providers once. They run from `examples/` with the two keys in the environment and the caller's own, whose hash the Bundle holds, in `tests/catalog-team.key`, which Git ignores:

```bash
ruralz test run --bundle ./model-comparison-bundle ./tests/model-comparison.yaml
```

## Open questions

| ID | Question | Options | Owner | Blocking? |
|---|---|---|---|---|
| OQ-ai-llm-gateway-23 | How does an operator let the Consumers of an authenticated Route share stored provider resources that the Node never returned, such as uploaded files? | (a) They are refused (current); (b) a set of shared IDs on `AIProvider` (proposed); (c) only on a Route without an auth-class Policy | security-and-identity | No |
| OQ-ai-llm-gateway-26 | What becomes of a request whose `partialArgs` have a `jsonPath` that says no single place? | (a) Its entry goes on with the string that is open (current); (b) the request is 400 `RZ-AI-002`, as one that a guardrail may read otherwise than the provider does; (c) as (b), but only on a Route with an `ai.guardrail` | ai-llm-gateway | No |
| OQ-ai-llm-gateway-28 | Which part of a request does the Semantic Cache compare by its meaning? | (a) The text of the user's last turn, and all the rest to the letter (current); (b) the whole conversation, which finds more, and takes any two questions about one long text for alike; (c) what a field of `config` names | ruralz-core | No |
| OQ-ai-llm-gateway-29 | Does a Semantic Cache entry end with a Revision that changes the `candidates` of its `AIModel`, so that another model would answer? | (a) No, it lives until its `ttl`, and another constant in `config.key` starts an empty cache (current); (b) a digest of the `candidates` splits the partitions | ruralz-core | No |
