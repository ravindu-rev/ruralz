# AI/LLM Gateway

## Summary

This document designs differentiator (2), the AI/LLM gateway inside Ruralz Gateway: `AIProvider` and `AIModel`, an OpenAI-compatible façade beside native passthrough ([ADR-0014](../adr/0014-ai-api-surface.md)), model routing with Provider Fallback, token accounting, Token Budgets in tokens or currency, cost attribution, Prompt Cache and Semantic Cache, guardrail hooks, the MCP and A2A stance, `gen_ai` telemetry and data residency routing. Provider-reported usage is authoritative, tokenizer counts are estimates only, and native passthrough edits bytes in place. AI traffic is Planned (M3: AI gateway).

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
| Façade (Chat Completions, embeddings, models) and native passthrough, streaming | `ai.surface` | Planned (M3: AI gateway) |
| Façade Responses API; native Bedrock InvokeModel | `ai.surface` | Planned (M4) |
| Several models in one response | `composition` steps that call `ai` Upstreams ([Several models in one Route](#several-models-in-one-route)) | Planned (M3: AI gateway) |
| Model routing and Provider Fallback | `strategy`, `candidates` | Planned (M3: AI gateway) |
| Token accounting; Token Budgets in tokens or currency, per Consumer or shared; Rate Limits and Quotas | `tokenEstimate`, `ruralz ai calibrate`, `ai.token-budget`, `ratelimit`, `quota` | Planned (M3: AI gateway) |
| Cost tracking and attribution | `pricing`, `ruralz ai cost` | Planned (M3: AI gateway) |
| Prompt Cache passthrough and Semantic Cache | `cache.prompt`, `ai.semantic-cache` | Planned (M3: AI gateway) |
| Guardrail hooks | `ai.guardrail` with pattern, deny-list and provider moderation detectors; `plugin` Policies | Planned (M3: AI gateway) |
| Guardrail detectors that call other services | Remote calls from a Plugin | Not planned: waits for OQ-wasm-plugin-system-5 option (b) |
| MCP gateway and MCP Server | Routes, Policies; `ai.mcp` | Planned (M3: AI gateway) |
| A2A-aware gateway | Routes, Policies | Planned (M5) |
| `gen_ai` telemetry, AI metrics, opt-in content capture | OpenTelemetry ([ADR-0018](../adr/0018-telemetry-opentelemetry-prometheus-exporter.md)); `captureContent` | Planned (M3: AI gateway) |
| Data residency routing; callers kept apart on a shared provider account | `region`, `allowedRegions`, candidate `when`; a `prompt_cache_key` per caller and tagged stored IDs ([Shared provider accounts](#shared-provider-accounts)) | Planned (M3: AI gateway) |

## Unified API

An AI Route is a `Route` whose Upstream has `protocol: ai`: `ai.models` lists the `AIModel` resources clients may name in `model` (or the Bedrock or Gemini path segment), and `ai.surface` selects one of two surfaces ([ADR-0014](../adr/0014-ai-api-surface.md)). AI Routes buffer the request body within `maxRequestBodyBytes` ([Body buffering and limits](02-configuration-model.md#body-buffering-and-limits)), so every attempt stays replayable until commit.

```yaml
apiVersion: ruralz/v1alpha1
kind: Upstream
metadata:
  name: llm
spec:
  protocol: ai
  ai:
    surface: openai                   # OpenAI-compatible façade
    models: [{name: support-chat}]
---
apiVersion: ruralz/v1alpha1
kind: Upstream
metadata:
  name: claude-native
spec:
  protocol: ai
  ai:
    surface: native                   # provider wire format, edited in place
    models: [{name: claude-direct}]   # an AIModel whose candidates all use dialect anthropic
---
apiVersion: ruralz/v1alpha1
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

**Strict JSON.** Every `request.body` decode that CEL, a Policy or the decoder reads MUST reject invalid UTF-8, nesting past 64 levels and repeated member names at any depth, compared byte for byte after unescaping, never case-insensitively, so no reader sees a different `model`, cap, `stream` or MCP `method`. In the decoder and in `ai.mcp`, a member equal to a recognized field under Unicode case folding but not exactly is `RZ-AI-002`, with fixtures per native API. The decoder recognizes `model`, a cap field, `stream`, `stream_options`, `n` and `candidateCount`; `ai.mcp` recognizes `jsonrpc`, `id`, `method`, `params`, `result` and `error`, and in `params` `name`, `arguments`, `cursor`, `protocolVersion` and `_meta`. The Gemini API is defined in protobuf ([source](https://github.com/googleapis/googleapis/tree/master/google/ai/generativelanguage/v1beta)), whose JSON parsers accept a field under its camelCase and its snake_case name ([source](https://protobuf.dev/programming-guides/json/)): behind `gemini` the Node reads and edits the two names as one field, and a body that sends both is `RZ-AI-002`. Outside `ai` Upstreams, a JSON body that a CEL field or a Policy reads and that is not strict gets 400 `RZ-RT-028` before any Policy reads it ([Transform Policies](03-data-plane.md#transform-policies)).

### Several models in one Route

The steps of a `composition` ([Composition engine](03-data-plane.md#composition-engine)) may call `ai` Upstreams, so one request can ask several models and get their answers merged into one response. When such a step runs, the surface decoder reads the body the step sends, after the Upstream-scoped `transform.request` Policies that give each step its own `model`. From there the step routes, falls back and records its usage as a request of its own does.

The Node buffers the step's response within its `maxBodyBytes` and never streams it. A step whose request asks for a stream fails with 400 `RZ-AI-002`: `stream: true` in the body, Gemini `:streamGenerateContent`, Bedrock `/converse-stream`, or an Ollama body without `stream: false`.

**Policies.** Of the `ai.*` types only `ai.token-budget` works on such a Route, and only in `mode: aggregate`; any other in its effective chain is RZ-CFG-005, since it reads the one decoded request of its Route. A Gateway-scoped `ai.guardrail` is no exception: the Route has to name it in `excludePolicies`, so nobody takes the merged answers for checked ones, and one with `overridable: false` keeps such Routes out of the Bundle. Validation-class `plugin` Policies run as on any Route, on the client's body and on the merged response.

**One reservation.** At the start of `onRequestBody` an `ai.token-budget` reserves once for the whole Route: for each `ai` step, E at the highest `tokenEstimate` ratio, plus the largest `limits.maxOutputTokens`, of the models its Upstream lists, and for a budget in currency at the prices of their dearest candidate. No step has its request yet, so E counts every string of the client's body, except that an inline media part counts as [the estimator](#authoritative-usage-and-estimates) counts it. Each step caps its output at its own share, and text that a transform adds to its prompt is part of the estimate error. On a Route with this reservation, a step whose request holds a part by reference is refused with `RZ-AI-002`, since nothing reserved bounds its size.

`onLog` settles once, on the usage of every step's attempts, and a step that sent nothing is charged nothing. In the modes `sequential` and `conditional` a `when` decides, after earlier answers, which steps run, so no one reservation fits them, and a Token Budget there is RZ-CFG-005.

### OpenAI-compatible façade

With `surface: openai`, the Node accepts Chat Completions, streamed or not, embeddings and the model list. It decodes the body into one internal form, encodes it for the candidate's dialect, and translates the response back into OpenAI chunks ending with `data: [DONE]`; a feature the dialect cannot express, such as Bedrock `guardrailConfig`, is `RZ-AI-002`. A non-streamed response is a gate within `maxResponseBodyBytes`, reserved from `maxBufferedBytes` ([Body buffering and limits](02-configuration-model.md#body-buffering-and-limits)); a larger one gets 502 `RZ-AI-013`.

### Native passthrough

With `surface: native`, the client speaks the provider's own API, limited to the operations and query parameters in [Native APIs, caps and events](#native-apis-caps-and-events); others are `RZ-AI-002` before any credential is attached. The Node edits bytes in place and MUST NOT re-serialize the body from a typed schema. The only edits:

| Edit | When | Reason |
|---|---|---|
| Replace `model` or the model path segment | Always | Virtual to provider model |
| Write C into the cap field; remove other cap fields | Always | Token Budget bound (pack 8.9) |
| Set `stream_options.include_usage` | Streamed Chat Completions | Authoritative usage |
| Keep only `content-type`, `accept`, `anthropic-version`, the values of `anthropic-beta` or `OpenAI-Beta` that the provider's `allowedBetas` lists, and the query parameters the API's row allows | Always, before credentials | No client credential, organization or project header, scope or field mask reaches a provider, and no beta the operator has not allowed |
| Write `prompt_cache_key`; tag stored IDs in responses, check and remove the tags in requests | A Route with an auth-class Policy | Callers kept apart on one account ([Shared provider accounts](#shared-provider-accounts)) |
| Replace matched strings in place | `ai.guardrail` redaction | No rebuilding |
| Remove explicit cache markers | `cache.prompt.mode: disabled` | Prompt Cache off |

Everything else, including unknown fields, key order and cache markers, passes unchanged; fixtures prove redaction keeps marker positions and `access_token`, `fields` and `key` never reach a provider. All candidates of an `AIModel` behind a native Upstream MUST share one dialect; validation refuses mixed ones with RZ-CFG-055.

### Streaming

The façade streams SSE; native passthrough keeps each provider's framing (SSE, AWS event stream, NDJSON), one `onChunk` call per event, message or line, each at most `limits.maxChunkBytes` ([Streaming](03-data-plane.md#streaming)).

For `ai` Upstreams, headers commit at the first content event (per API, below), never at `message_start`, `ping` or a usage-only chunk. Earlier events are held, reserved from `maxBufferedBytes`, and beyond 64 KiB (target) the attempt commits early; fallback on them belongs to `onUpstreamResponseHeaders`, and `onResponse` runs at commit. `perTryTimeout` bounds the wait, during which the client receives nothing (OQ-data-plane-10).

Gateway-added time to first token for bodies up to 16 KiB, excluding State Store, embedding, provider and estimator time: 1 ms or less at p99 (target); parsing, translation and estimation add per-KiB costs (hypothesis).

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

An `AIProvider` is one provider account (`dialect`, `baseUrl`, `credentials`, `allowedBetas`, `region`, `tokenEstimate`, `pricing`). An `AIModel` maps a virtual model to ordered `candidates` (`provider`, `model`, `weight`, `when`) under a `strategy`, with `limits`, `allowedRegions`, `contentPolicyFallback`, `captureContent` and `cache` ([AIModel](02-configuration-model.md#aimodel)). Both kinds and `ruralz ai models` are Planned (M3: AI gateway). Wire facts per dialect:

| `dialect` | Streaming | Usage fields | Prompt-cache support | Façade translation | Source |
|---|---|---|---|---|---|
| `openai` | SSE `data:` chunks ending `data: [DONE]`; typed events for Responses | Chat: final chunk with `choices: []`, only with `include_usage`; Responses: `response.usage` | Automatic; `prompt_cache_key`; `input_tokens_details.cached_tokens` | Model rewrite; C and `include_usage` written | ([source](https://github.com/openai/openai-python/blob/main/src/openai/types/chat/chat_completion_stream_options_param.py)) ([source](https://developers.openai.com/api/docs/guides/prompt-caching)) |
| `anthropic` | SSE `message_start`, `content_block_*`, `message_delta`, `message_stop`, `ping`, `error` | Input and cache fields in `message_start.message.usage`; cumulative `message_delta.usage` | Explicit `cache_control` (at most 4 breakpoints) or top-level automatic; TTL `5m` or `1h` | System messages to `system`, C to `max_tokens`, `cache_control` kept | ([source](https://platform.claude.com/docs/en/build-with-claude/streaming)) ([source](https://platform.claude.com/docs/en/build-with-claude/prompt-caching)) |
| `gemini` | SSE with `alt=sse` | `usageMetadata`: `promptTokenCount`, `candidatesTokenCount`, `cachedContentTokenCount`, `thoughtsTokenCount`, `toolUsePromptTokenCount` | Implicit (default from 2.5) plus explicit `cachedContents` | Native `generateContent` | ([source](https://ai.google.dev/api/generate-content)) ([source](https://ai.google.dev/gemini-api/docs/caching)) |
| `bedrock` | AWS event stream: `messageStart`, `contentBlockDelta`, `messageStop`, `metadata` | `metadata`: `inputTokens` (uncached only), `outputTokens`, `cacheReadInputTokens`, `cacheWriteInputTokens` | Converse `cachePoint`; InvokeModel `cache_control` for Claude; at most 4 | Converse; `cache_control` becomes `cachePoint` | ([source](https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_ConverseStream.html)) ([source](https://docs.aws.amazon.com/bedrock/latest/userguide/prompt-caching.html)) |
| `mistral` | SSE ending `data: [DONE]` | `usage` in the final message, cached tokens in `prompt_tokens_details.cached_tokens` | `prompt_cache_key`; cached tokens billed at 10% | Model rewrite; OpenAI-shaped | ([source](https://docs.mistral.ai/api/)) ([source](https://docs.mistral.ai/openapi.yaml)) |
| `ollama` | NDJSON; `stream` defaults to true | Final `done: true` object: `prompt_eval_count`, `eval_count` | None: `cache_control` unavailable on `/v1/messages` | Its `/v1/` surface with `include_usage` ([source](https://docs.ollama.com/api/openai-compatibility)) | ([source](https://docs.ollama.com/api/chat)) ([source](https://docs.ollama.com/api/anthropic-compatibility)) |

### Native APIs, caps and events

Each row allows the listed operations and query parameters, with fixtures for cap, commit event and usage source. A choice count above 1 (`n`, `candidateCount`) is `RZ-AI-002` on every Route.

| API | Operations forwarded | C written to | First content event | Usage source |
|---|---|---|---|---|
| Chat Completions (`openai`, `mistral`) | `POST /v1/chat/completions`, `/v1/embeddings`; `GET /v1/models` | `max_completion_tokens` (`openai`) or `max_tokens` (`mistral`), the other removed | First chunk with a `choices` delta | Final chunk |
| Responses (`openai`) | `POST /v1/responses` | `max_output_tokens` | First `response.*.delta` event | `response.usage` in `response.completed` ([source](https://github.com/openai/openai-python/blob/main/src/openai/types/responses/response_completed_event.py)) |
| Anthropic Messages | `POST /v1/messages`; `GET /v1/models` | `max_tokens`, which also bounds thinking | First `content_block_delta`: text, tool input or thinking | `message_start` plus the last `message_delta.usage` |
| Gemini | `models/{model}:generateContent`, `:streamGenerateContent`, `:embedContent`; `GET models`; query `alt` only | `generationConfig.maxOutputTokens` | First chunk with `candidates[].content.parts` | Last `usageMetadata` |
| Bedrock Converse | `POST /model/{modelId}/converse`, `/converse-stream` | `inferenceConfig.maxTokens` | First `contentBlockDelta` | `metadata` event |
| Bedrock InvokeModel, Planned (M4) | `POST /model/{modelId}/invoke`, `/invoke-with-response-stream`; Claude-family bodies only | As Anthropic Messages | As Anthropic Messages | As Anthropic Messages |
| Ollama | `POST /api/chat`, `/api/embed`; `GET /api/tags` | `options.num_predict` | First object with `message` content | Final `done: true` object |

## Model routing

Model routing runs in `onRoute`. Body-dependent criteria choose only among the `AIModel`'s candidates, never another Route (pack section 4):

1. Evaluate each candidate's `when` (CEL over base variables, `ai` and `region`, the Node's own Region; [ADR-0019](../adr/0019-expressions-authorization-comprehension-stop.md)); a runtime error skips it. With `region`, Nodes in several Regions share one `AIModel` and each calls the provider Region nearest to it.
2. Order eligible candidates by `strategy`, skipping open breakers and cooling candidates, and attempt the first.

| `strategy` | Order of attempts | Signal |
|---|---|---|
| `fallback` | List order | None |
| `weighted` | First pick random by `weight`, then list order | `weight` |
| `latency` | Ascending time to first token | Node-local decaying average; 5% of first picks explore (hypothesis) |
| `cost` | Ascending estimated cost of E input plus C output tokens | `pricing`, unpriced last; priced candidates in two currencies are RZ-CFG-056 |

`retries` and `circuitBreaker` apply per candidate, so a request makes at most (`retries.attempts` + 1) x candidates attempts. `limits.maxAttempts` caps the attempts of one request over all candidates; where an `AIModel` leaves it unset, a Route with `ai.token-budget` allows 2 (target), since every attempt that loses its usage costs R ([Settlement](#settlement)). A request that reaches the cap without an answer fails with `RZ-AI-005`.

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
| Provider credential failure | 401 or 403; a credential the Node cannot obtain (`RZ-AUTH-020`) | No | Yes, alerting with `RZ-AUTH` | If exhausted |
| Context window exceeded | Input too long | No | Yes | If exhausted |
| Invalid request | Other 4xx | No | No | Yes, `RZ-AI-011` |
| Content-policy refusal | Safety block before any content (below) | No | Only with `contentPolicyFallback: true` | Yes; an error as `RZ-AI-012` |
| Local decision | `RZ-AI-001`, `RZ-AI-003`, `RZ-AI-006`, `RZ-AI-010`, `RZ-AI-015` | No | No | Yes, no provider call |
| Failure after commit | Reset, stream error, timeout | No | No | Stream ends, `RZ-AI-009` |

Cooldowns honor `retry-after` and reset headers; they and breakers stay Node-local (P3, P4), so in a brownout each Node pays about one failed attempt per cooldown (hypothesis).

**Content-policy refusals.** A refusal is an error status that the provider puts down to its content policy, or an answer that ends for that reason without any content, such as Anthropic `stop_reason: refusal` ([source](https://platform.claude.com/docs/en/test-and-evaluate/strengthen-guardrails/handle-streaming-refusals)), Gemini `promptFeedback.blockReason` ([source](https://github.com/googleapis/googleapis/blob/master/google/ai/generativelanguage/v1beta/generative_service.proto)) or Bedrock `stopReason: content_filtered` ([source](https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_Converse.html)). The client gets it at once: an error status as 400 `RZ-AI-012`, an answer as the provider gave it. With `contentPolicyFallback: true` the Node tries the next candidate first, and answers that way only when none is left.

The field is opt-in per `AIModel`, since the next provider may answer what the first one refused. It never bypasses a guardrail: a block by `ai.guardrail` or by a guardrail the request itself configures, Bedrock `stopReason: guardrail_intervened`, is no refusal of this kind. A refused attempt that reports usage is charged like any other.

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
    E -- "yes" --> F["Translate to the candidate dialect and write C"]
    F --> G["Attempt on the AIProvider"]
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

A client cap above `limits.maxOutputTokens` is lowered, never refused, and the client sees the provider's ordinary length stop. An Anthropic request with a fixed thinking budget that is not below the lowered C is refused by the provider ([source](https://platform.claude.com/docs/en/build-with-claude/extended-thinking)) with `RZ-AI-011`.

`tiktoken-go/tokenizer` embeds OpenAI encodings only ([source](https://pkg.go.dev/github.com/tiktoken-go/tokenizer)); Anthropic publishes no tokenizer ([source](https://platform.claude.com/docs/en/build-with-claude/token-counting)). So the text part of E is the `o200k_base` count times the largest `tokenEstimate` ratio among the `AIModel`'s candidates, rounded up. A provider's `models[]` entry wins over its `ratio`, and a ratio nobody set is 1.0. No count endpoint runs on the request path. The estimator reads the text of every part, JSON escapes decoded, and:

- counts incrementally and stops with `RZ-AI-003` once E exceeds `limits.maxInputTokens`;
- counts as bytes divided by 3 (hypothesis), under the same ratio, any pre-tokenized piece over 1 KiB (target) and, once 256 KiB of the request's text (target) or 10 ms of encoding (target) are spent, the rest of that text;
- adds 1,500 tokens (hypothesis) for each inline media part, which no ratio scales;
- sets E to `limits.maxInputTokens` when a part is by reference ([Uninspected input](#uninspected-input) lists them), since the Node cannot see its size; a model that leaves that limit unset refuses such a request with `RZ-AI-002` on a Route with `ai.token-budget`, and on any other its parts by reference count nothing.

**Calibration.** `ruralz ai calibrate`, Planned (M3: AI gateway), measures the ratios off the request path. For each candidate model it divides the count the provider's own endpoint gives for sample text, sent as one user message, by the `o200k_base` count, and prints the `tokenEstimate` to author, each ratio rounded up to two decimals ([AI verbs in detail](../reference/01-cli-and-api-surface.md#ai-verbs-in-detail)). Prose, code and other languages give different ratios, so `--prompts FILE` measures on the operator's own text instead of the sample the CLI carries; the CLI then sends that text to every provider it measures. Until a Bundle carries measured ratios, budgets over other dialects than `openai` can overshoot: Claude Opus 4.7 and later produce about 30% more tokens for the same text ([source](https://platform.claude.com/docs/en/build-with-claude/token-counting)).

| `dialect` | Count endpoint | Count | Source |
|---|---|---|---|
| `openai` | `POST /v1/responses/input_tokens` | `input_tokens` | ([source](https://github.com/openai/openai-python/blob/main/src/openai/types/responses/input_token_count_params.py)) |
| `anthropic` | `POST /v1/messages/count_tokens` | `input_tokens` | ([source](https://platform.claude.com/docs/en/build-with-claude/token-counting)) |
| `gemini` | `POST /v1beta/models/{model}:countTokens` | `totalTokens` | ([source](https://github.com/googleapis/googleapis/blob/master/google/ai/generativelanguage/v1beta/generative_service.proto)) |
| `bedrock` | `POST /model/{model}/count-tokens` | `inputTokens` | ([source](https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_CountTokens.html)) |
| `mistral` | `POST /v1/responses/input_tokens` | `input_tokens` | ([source](https://docs.mistral.ai/openapi.yaml)) |
| `ollama` | None documented: the input usage of a completion by `POST /api/chat`, capped at one output token, with `truncate: false`, so that a text longer than the model's context fails instead of being cut | `prompt_eval_count` | ([source](https://docs.ollama.com/api/chat)) ([source](https://github.com/ollama/ollama/blob/main/api/types.go)) |

The endpoint's path follows the path of `baseUrl`, whose query stays. Where the path of a `gemini` `baseUrl` holds a version of the API, as on Vertex AI, the endpoint's starts with `/models`. Some Claude models, such as those that Amazon Bedrock serves only by cross-Region inference, have no count endpoint at `bedrock-runtime`; an `AIProvider` with `dialect: anthropic`, the `baseUrl` `https://bedrock-mantle.<region>.api.aws/anthropic` and an Amazon Bedrock API key measures them ([source](https://docs.aws.amazon.com/bedrock/latest/userguide/count-tokens.html)).

### Streaming guard

The guard counts output in `onChunk` with the attempted candidate's `tokenEstimate` ratio, keeping a running count and a bounded tail for BPE boundaries. It ends the stream with `RZ-AI-008` once the count passes C by more than 10% (target), a tolerance for tokenizer drift (pack 8.9). Hidden reasoning is never streamed, so only the provider's cap bounds it.

### Streaming final-usage chunk

The extractor reads usage per attempt, in `onChunk` or `onUpstreamResponseBody` (scanning native bodies without buffering), with no State Store call. It keeps each field's latest value, since `anthropic` `message_delta.usage` is cumulative, so which event carries the usage does not matter. For `openai` Chat Completions the Node sets `include_usage` and hides the final chunk unless requested; "If the stream is interrupted, you may not receive the final usage chunk" ([source](https://github.com/openai/openai-python/blob/main/src/openai/types/chat/chat_completion_stream_options_param.py)). A client disconnect cancels the upstream request at once, since the provider keeps billing output.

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
| Attempt answered with an error status, or never sent | 4xx or 5xx; connect or TLS failure | Nothing | `ruralz_ai_failed_attempts_total` |
| No attempt after the reservation | Guardrail block, `RZ-AI-004`, Semantic Cache hit | Nothing; a hit under `chargeHits: true` costs the stored completion's usage or cost ([Semantic Cache](#semantic-cache)) | None |

**Overshoot bound.** Under `failureMode: closed`, a budget is overshot by at most what the requests under way at its last admission are charged above their R: the sum of their input-estimate errors (hypothesis; SM-10 in [Success metrics](../vision/01-vision-and-positioning.md#success-metrics)), plus (attempts - 1) x R per request ([Model routing](#model-routing); hypothesis), plus hidden reasoning above C on `gemini`. Provider spend can exceed the charges by the same amounts for each request whose usage or settlement was lost, since that one is charged R. Google documents that a cap counts thinking tokens only for its Interactions API ([source](https://ai.google.dev/gemini-api/docs/thinking)), while `ollama` counts every generated token against `num_predict` ([source](https://github.com/ollama/ollama)). Under `open`, a State Store outage admits unmetered. A dropped settlement (pack 8.7) leaves R charged.

## Token-aware rate limits and budgets

### Token Budget

A Token Budget is an `ai.token-budget` Policy: Filter class admission, Phases `onRequestBody`, `onChunk` and `onLog`, Gateway or Route scope, default `failureMode: closed`. At Gateway scope it joins only the Routes with an `ai` Upstream (pack 8.12). `config.consumerQuota` names a Consumer quota with `unit: tokens` or `currency`, or `config.limits` sets limits of the Policy's own ([Shared and currency budgets](#shared-and-currency-budgets)); a reachable `AIModel` without `limits.maxOutputTokens` is RZ-CFG-034.

- **Admission:** one Lua script, using server `TIME`, reserves R only if the window's remaining budget covers it; otherwise 429 `RZ-AI-006` with `retry-after` at the end of the window that denied, the one that closes last where several of the Policy's did.
- **Keys:** a Consumer quota's hash tag is `{<SHA-256 of consumer.name>}`, as for `quota` in [Traffic management and resilience](09-traffic-management-and-resilience.md), so a Route's Consumer budgets reserve in one script, all or nothing (pack 8.7); settlement adjusts the reserving window, possibly past its limit.
- **Missing quota:** a null Consumer, or one without a quota of that name in tokens or currency, gets 403 `RZ-AI-007`, a decision, never `RZ-STS`.
- **Failures:** `closed` rejects a State Store failure with 503 `RZ-STS` and a CEL error with `RZ-AI-014`; `open` admits unmetered.

### Token-aware rate limits

A Consumer quota with `window: 1m` expresses tokens per minute, so per-minute and per-day limits are two Token Budgets in one script. Request floods stop earlier at `ratelimit` in `onRequestHeaders`: a local token bucket plus GCRA in the State Store, failing open by default ([ADR-0008](../adr/0008-rate-limiting-local-bucket-and-gcra.md)).

```yaml
apiVersion: ruralz/v1alpha1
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
apiVersion: ruralz/v1alpha1
kind: Policy
metadata: {name: token-budget-minute}
spec:
  type: ai.token-budget
  failureMode: closed
  stateStoreTimeout: 30ms
  when: 'consumer != null && "minute-tokens" in consumer.quotas'
  config: {consumerQuota: minute-tokens}
---
apiVersion: ruralz/v1alpha1
kind: Policy
metadata: {name: token-budget-daily}
spec:
  type: ai.token-budget
  failureMode: closed
  stateStoreTimeout: 30ms
  config: {consumerQuota: daily-tokens}
---
apiVersion: ruralz/v1alpha1
kind: Policy
metadata: {name: ratelimit-ai}
spec:
  type: ratelimit
  config:
    key: 'consumer == null ? source.ip : consumer.name'
    limits: [{requests: 20, window: 1s}]
---
apiVersion: ruralz/v1alpha1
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
apiVersion: ruralz/v1alpha1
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

**Currency.** A budget in currency, an `amount` here or a Consumer quota with `unit: currency`, is charged the cost of its request's attempts ([Cost tracking and attribution](#cost-tracking-and-attribution)), counted in millionths of the currency unit and rounded up. Its R is that of the dearest reachable candidate: E at the highest of the candidate's input and cache-write prices, plus C at its output price, all from `longPrompt` once E raised by 10% (target) passes `aboveTokens`. An R of 0, as at prices of 0, is always covered, even by a budget already overshot. An attempt that lost its usage is charged R, or the cost of its partial usage when that is larger. Server tools stay refused on budgeted Routes, since no reservation bounds how often a provider calls them.

**Prices.** No currency is converted, so every candidate that a Route can reach needs a price in the budget's currency; one without is RZ-CFG-056. A candidate has a price when the `pricing.models[]` entry of its model sets both the input and the output price, since an estimate and a reservation multiply both. A budget by `consumerQuota` needs it for the currency of each Consumer's quota of that name. An `AIProvider` prices in one currency, so an operator who budgets several providers in USD writes all their prices in USD.

**Counters.** A counter of `limits` is `rz:tb:<policy>:<unit>:<window>:<window start>:{<SHA-256 of the key value>}`, its `<unit>` being `tokens` or the currency code and its `<window>` `month` for a calendar month; it holds at most 2^53 - 1 and, like a Quota counter, expires a window after its own closes. Budgets whose counters share a hash tag reserve in one script, all or nothing. Others reserve one round trip after another, in chain order, and stop at the first that denies, after which `onLog` releases what the earlier ones reserved (pack 8.7). A `key` that cannot be evaluated is a CEL error, so `failureMode` applies.

**Reservations.** With R, the script writes a record of the reservation, `rz:tr:<reservation ID>:{<hash tag of its counters>}`, holding each counter's amount and window under an ID of 128 random bits that the Node draws. The settlement moves those counters from R to the charge, in the windows that reserved, and deletes the record, so a settlement that arrives twice, or for a reservation never made, changes nothing. When `stateStoreTimeout` ends before the reply, the Node cannot tell whether the script ran and queues a release, which gives R back if it did. R stays charged when that release overtakes its script, and when a settlement comes after the record expired: after 24 h (target), or with the last of its counters if that is sooner.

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
| `bedrock` | 5 minutes; 1 hour | `cacheDetails[]`, each with `ttl` and `inputTokens` | ([source](https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_CacheDetail.html)) |
| `gemini`, `mistral`, `ollama` | None reported | None | None |

**Versioning.** `pricing.version` is required with `pricing`; a price change is a new Revision whose `ruralz bundle diff` carries impact `ai`. A usage record carries the `AIProvider`, `pricing.version`, currency, provider model and tokens of each attempt, and the access log record around it the Revision, so re-pricing is offline. No Revington service supplies prices.

**Attribution.** Usage records carry `AIModel`, provider, provider model and currency, and the access log record that holds them Consumer, Tier, Route and Revision ([Usage in the access log](10-observability.md#usage-in-the-access-log)); metrics omit Consumer. `ruralz ai cost`, Planned (M3: AI gateway), adds up the usage records in JSON access logs or in an OpenTelemetry log export, and a Node logs every request with AI usage, whatever `accessLog.when` selects ([Access logs](10-observability.md#access-logs)). Embedding and moderation calls are usage records of their own `AIProvider`, priced like any other and never charged to a Token Budget. Unpriced requests still record usage and increment `ruralz_ai_unpriced_requests_total`.

## Prompt caching and semantic caching

### Prompt Cache

The Prompt Cache is provider-side, set by `AIModel.spec.cache.prompt.mode` (`passthrough`, the default, or `disabled`).

**Guarantee.** Unless `cache.prompt.mode: disabled` is set, native passthrough MUST deliver every Anthropic `cache_control` block, including a top-level automatic one, unchanged in position, `type` and `ttl`, and likewise every Bedrock `cachePoint`. Rebuilding bodies from typed schemas can drop such markers, so passthrough forwards them byte for byte. Conformance tests verify it in 100% of cases (target; SM-11). A client's `prompt_cache_key` and a Gemini `cachedContent` reference name state of the whole account, so they pass unchanged only on a Route without an auth-class Policy ([Shared provider accounts](#shared-provider-accounts)).

**Façade.** The façade accepts `cache_control` on content parts and the request, as an extension:

| Target dialect | Façade behavior |
|---|---|
| `anthropic` | Forwarded as `cache_control` on the mapped block |
| `bedrock` (Claude models) | Converted to `cachePoint` |
| `openai`, `mistral` | Dropped, since caching is automatic; `prompt_cache_key` follows [Shared provider accounts](#shared-provider-accounts) |
| `gemini` | Dropped; implicit caching applies |
| `ollama` | Dropped; no prompt cache |

Dropped markers increment `ruralz_ai_cache_markers_dropped_total`; `disabled` cannot switch off implicit provider caching.

### Semantic Cache

A Route caches only with an `ai.semantic-cache` Policy (Filter class cache, Route scope, default `failureMode: open`), using the selected `AIModel`'s `cache.semantic`. Requests with tool results or prompts over the embedding limit bypass it, and so do those with media, parts by reference or server tools ([Uninspected input](#uninspected-input)), which the embedding does not see.

1. **Embed** the prompt as `config.embedding` declares: an `AIProvider`, a `model`, its `dimensions` and a `timeout`, default 2 s (target). The Node asks the provider for vectors of `dimensions` values and builds the index with that length, so another length is a failed call. It is a declared remote call (pack 8.7), and under `closed` a failure is `RZ-AI-014`. A provider whose dialect has no embedding operation in [Native APIs, caps and events](#native-apis-caps-and-events), `anthropic` or `bedrock`, is RZ-CFG-005.
2. **Look up** with one threaded command, never a script: `VSIM` with `COUNT 1`, `WITHATTRIBS`, a bounded `EF` and a timestamp `FILTER` on Redis Vector Sets ([source](https://redis.io/docs/latest/commands/vsim/)), or a nearest-neighbor `FT.SEARCH` returning the completion field on valkey-search ([source](https://github.com/valkey-io/valkey-search)). A per-Node cap on concurrent embedding calls and lookups bypasses the cache when reached.
3. **Hit:** at or above `similarityThreshold`, the Filter replays the completion, as SSE if requested; output guardrails check it whole in `onResponse` before commit. A hit is free, so a Token Budget releases all of R; `config.chargeHits: true` charges the stored completion's usage instead, or its cost where the budget is in currency, for operators who resell it. An entry without a cost in that currency, as after a change of `pricing.currency`, is then a miss.
4. **Miss:** the tee copies what the client receives and stores it through the bounded queue, skipping errors, truncated streams and blocks.

**Partitions.** On a Route with an auth-class Policy, every partition includes the principal, as [Security and identity](08-security-and-identity.md) requires against T10 and T13: `consumer.name`, else `auth.method` with `iss` and `sub` or the certificate subject; `config.key` only adds dimensions. Sharing across principals needs the opt-out field of OQ-security-and-identity-25; without an auth-class Policy nothing is cached. Partitions also split by Route, surface, `AIModel`, the embedding provider, model and `dimensions`, and a digest of tools, response format, guardrail Policies, sampling parameters and C; values off a fixed grid (target) bypass the cache.

**Deployment.** Entries live on the Gateway's `stateStore.cache` deployment when it is set, else on the main State Store, through dedicated connections either way. The deployment runs `noeviction`, since evicting one of a partition's keys would falsify its caps. Once full it refuses writes, so one deployment MUST NOT hold both a Semantic Cache and the keys of an `ai.token-budget`, which would fail every reservation: a Cell that uses both sets `stateStore.cache` ([Distributed caches](11-scalability-and-distributed-state.md#distributed-caches)).

**Storage.** A principal's keys share one hash tag, so one store script adds the entry and enforces three fixed caps: 10,000 entries per partition (target), and 20,000 entries and 128 MiB per principal (target). The timestamp, usage, cost and completion, at most 32 KiB (target), sit in Vector Set attributes or a valkey-search hash with a native TTL; a sorted set orders entries for trimming. Each store refreshes `PEXPIRE` to `cache.semantic.ttl` on the partition's keys, so idle partitions vanish within one TTL, and trims at most 64 entries (target). Lookups SHOULD take 5 ms or less at p99 (target).

**Bounds.** Stores are skipped and counted for a larger completion, at a cap, and under the memory and store-rate rules 2 and 3 of the [Response Cache](09-traffic-management-and-resilience.md#response-caching), which the Semantic Cache follows on either deployment. No store therefore runs above 70% of `maxmemory` (target), and skips for that reason raise an alert. Memory stays within store rate times TTL times entry size (hypothesis).

On valkey-search, each Node issues `FT.CREATE` per `AIModel`, embedding model and dimension at Revision activation; until then, and without vector search (Dragonfly), the Policy acts as a State Store failure. It needs Redis 8.4.6 or newer ([source](https://redis.io/docs/latest/operate/oss_and_stack/stack-with-enterprise/release-notes/redisce/redisos-8.4-release-notes/)), or valkey-search 1.2 on Valkey 9.0.1 or newer ([source](https://github.com/valkey-io/valkey-search/releases)).

## Guardrail hooks

The built-in `ai.guardrail` type (Filter class validation, Gateway or Route scope, default `failureMode: closed`) runs the detectors of its `config` and applies one `action` to what they find. At Gateway scope it joins only the Routes with an `ai` Upstream (pack 8.12). Validation-class `plugin` Policies run detectors under Plugin ABI v1 ([ADR-0005](../adr/0005-plugin-abi-v1.md)), which has no outbound calls ([WASM plugin system](05-wasm-plugin-system.md)), so detectors that call other services wait for OQ-wasm-plugin-system-5 option (b).

```yaml
apiVersion: ruralz/v1alpha1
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

| Phase | Input seen | Actions |
|---|---|---|
| `onRequestBody` | Inline text parts, including tool results | Block (400, `RZ-AI-010`), redact in place before routing and caching, flag |
| `onChunk` | Each run of output text as it arrives, its end held back in a window of up to 4 KiB (target) | End the stream (`RZ-AI-010` error event), redact, flag |
| `onResponse` | Whole completion: non-streamed, replayed or held by `streaming: buffer` | Replace with an error before commit, redact, flag |
| `onLog` (Plugins only) | Usage, decisions, sizes | Audit only |

**Streamed output.** Under `streaming: incremental` the `pattern` and `denyList` detectors read the text in `onChunk` while it arrives ([Pattern and deny-list detectors](#pattern-and-deny-list-detectors)), so a late violation truncates a stream, and no `moderation` detector reads it. Under `buffer` the Node holds a streamed completion to its last event, within `maxResponseBodyBytes` (`RZ-AI-013` beyond), and every detector checks it whole in `onResponse` before anything is committed. Provider Fallback therefore applies until that last event. `perTryTimeout` still ends at the first content event, and the Route `timeout` bounds the rest.

A block is a decision (`RZ-AI-010`), never `RZ-STS`. A Plugin trap or limit applies `failureMode` with an `RZ-PLG` code, a CEL error or a failed moderation call with `RZ-AI-014`: under `closed`, 503 in `onRequestBody`, 502 in `onResponse` and a stream end in `onChunk` (pack 8.10). Provider-side guardrails such as Bedrock `guardrailConfig` pass through natively; Ruralz hosts no classifier and never executes a model's tool calls.

### Pattern and deny-list detectors

These two run in the Node, over one text at a time: a part of a request, or a run of output, which is one choice, one content block or the arguments of one tool call. No match goes from one text into the next.

| Rule | `pattern` | `denyList` |
|---|---|---|
| What it finds | What RE2 matches one after the other: the leftmost match, of those that start there the one the expression prefers, then the next from its end on | Every place where the text holds one of its phrases, whatever is around it, so `art` is in `party`; a list of whole words is a `pattern` with `\b` |
| Case | As written; under `(?i)`, simple case folding | Always simple case folding |
| Edges | `^` and `$` are those of the text, or under `(?m)` of a line; `\b`, `\w` and `\d` know ASCII characters alone | None |
| Finds nothing | An empty match | An empty phrase is RZ-CFG-005 |

**Case folding.** Simple case folding takes one character for one: every case of a letter, and the letters Unicode folds beside them, are the same, as are k and the Kelvin sign (U+212A), s and ſ, σ and ς, ß and ẞ. Full case folding would also compare one character with several, and does not apply: ß is not ss, the ligature ﬁ is not fi, and İ is not i with a dot above; İ and ı fold together with nothing. Characters that only look alike or mean the same stay apart: the composed and the decomposed form of an accent, a word with a zero-width character in it and without, and letters of two scripts. An operator who needs such a form lists it. An invalid byte reads as U+FFFD.

**Redaction.** Under `redact` every match of every detector goes, and one `█` (U+2588) takes the place of all those that overlap or touch. The marker needs no escape in JSON, and says neither what was there nor how long it was. A match of nothing but markers is no finding, whichever detector and action it is, so a conversation that sends redacted text back is not found again for its markers.

**What is reported.** Under `block` and `flag` a request or a whole answer is read until every detector has found something or it ends, so each one that did is named, and under `block` a stream names those that did by the time it ends. Of a finding, only the detector's name and the place in the text leave the detectors: no error, log line or metric holds the text that was found or a phrase.

**In a stream.** Where the provider cuts its text into events never changes what is found or redacted, for every match within the window. `redact` and `block` hold back only the end of a run that may still become part of a match, so ordinary text goes on with its event:

| `action` | While a run arrives | Once a match is certain |
|---|---|---|
| `redact` | Holds back what may still become part of a match | The marker goes on, and the rest of the match does not |
| `block` | The same, so that no text of a match has gone on when the stream ends | The stream ends; what is held never goes on |
| `flag` | Holds nothing | The detector is named |

What is held is at most as long as the longest match any of the detectors can have, and at most 4 KiB (target); the end of the run releases it. A phrase always fits. Of a longer match, the text that the window has no room for has gone on when the match becomes certain; then `block` still ends the stream, `flag` still names the detector, and `redact` takes the part that is still held. An expression that any text may start, such as `.*secret`, holds back every line up to the whole window. `streaming: buffer` has no window.

**Limits.** RZ-CFG-005 refuses a Policy beyond any of these, which keep its compiled detectors within 32 MiB (target):

| Limit | Value |
|---|---|
| Detectors | 1,000 (target) |
| A `pattern` | 1 KiB (target) |
| The patterns together | 32,768 RE2 instructions (target): about one per character, class or operator, with every repetition written out, so `{0,500}` counts what it repeats 500 times, and one more per eight ranges of a class, so `\pL` counts as about 85 |
| A phrase | 1 KiB (target) |
| The phrases together | 1 MiB (target) |

The work grows in proportion to the text, whatever an expression repeats and nests: for each character, at worst one step per instruction, and one pass for all phrases together. One core reads 1 MiB of prose in about 2 ms with one detector, 15 ms with ten and 40 ms with a hundred (target); an expression that any text may start adds about 3 ms by itself (target). A search looks at the request's context every few milliseconds of work at the latest (target), so it ends with its request.

### Uninspected input

Built-in detectors inspect only inline text. Three classes of input escape them: inline media, parts by reference (file IDs, URLs, stored conversations), and server tools, which the provider runs and which fetch content of their own. A Route whose `ai.guardrail` has `action: block` or `redact` refuses them with `RZ-AI-002` unless `config.allow` lists their class (`inline-media`, `by-reference`, `server-tools`); under `flag` they are only recorded. The Node recognizes function tools and inline parts by their shape and treats anything else as uninspected, so a shape a provider adds later is refused until it is allowed:

| API | Function tool | Inline text | Inline media | By reference | Source |
|---|---|---|---|---|---|
| Chat Completions | `tools[]` of `type: function` or `custom`, `functions[]` | String `content`, `text` and `refusal` parts, tool messages, tool call arguments | `image_url` with a `data:` URL, `input_audio`, `file` with `file_data` | Any other `image_url`, `file` with `file_id`, assistant `audio.id` | ([source](https://github.com/openai/openai-python/blob/main/src/openai/types/chat/chat_completion_content_part_param.py)) |
| Responses | `type: function` or `custom` | `instructions`, string `input` and `content`, `input_text`, `output_text`, `refusal`, function and custom tool call inputs and outputs | `input_image` with a `data:` URL, `input_file` with `file_data` | `file_id`, `file_url`, any other `image_url`, `previous_response_id`, `conversation`, `prompt`, `item_reference`, `reasoning` items | ([source](https://github.com/openai/openai-python/blob/main/src/openai/types/responses/response_input_item_param.py)) |
| Anthropic Messages | No `type`, or `type: custom` | `system`, `text`, `thinking`, `tool_use` input, `tool_result` text, `search_result`, `document` with a `text` or `content` source | `image` or `document` with a `base64` source | A `url` or `file` source, `container`, `container_upload`, `redacted_thinking` | ([source](https://github.com/anthropics/anthropic-sdk-python/blob/main/src/anthropic/types/content_block_param.py)) |
| Gemini | `functionDeclarations` | `systemInstruction`, `text`, `functionCall` arguments, `functionResponse.response` | `inlineData` | `fileData`, `cachedContent` | ([source](https://github.com/googleapis/googleapis/blob/master/google/ai/generativelanguage/v1beta/content.proto)) |
| Bedrock Converse | `toolSpec` | `system` text, `text`, `reasoningContent` text, `citationsContent` text, `toolUse` input, `toolResult` text and JSON, `searchResult`, `guardContent` text, `document` with a `text` or `content` source | `image`, `document`, `audio` or `video` with a `bytes` source | An `s3Location` source | ([source](https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_ContentBlock.html)) |
| Ollama | `tools[]` with `function` | `content`, `thinking`, tool call arguments | `images[]` | None | ([source](https://github.com/ollama/ollama/blob/main/api/types.go)) |
| Mistral | `type: function` | String `content`, `text`, `thinking`, tool messages, tool call arguments | `image_url` or `document_url` with a `data:` URL, `input_audio` that is no URL | Any other `image_url` or `document_url`, `file`, `reference`, `resource`, `resource_link` | ([source](https://docs.mistral.ai/openapi.yaml)) |

Any other tool entry is a server tool, such as Chat Completions `web_search_options` or Bedrock `systemTool` ([source](https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_Tool.html)); any other part, item or stored-state field is by reference. Cache markers (`cache_control`, `cachePoint`) and a signature beside inspected text (Anthropic `signature`, Gemini `thoughtSignature`) hold no input and are neither. Injection through an allowed class, or through content a provider fetches, remains a residual T20 risk.

## MCP and A2A stance

MCP and A2A are agent traffic over HTTP (JSON-RPC, SSE), so P7 and P8 apply: Routes, Policies, Consumers and the State Store.

| Capability | Ruralz plan | Milestone |
|---|---|---|
| MCP gateway | Streamable HTTP and SSE servers behind Routes and `http` Upstreams; auth Policies; `authz.cel` allow lists; for servers that keep sessions, affinity through `ring-hash` on `consumer.name` ([Sessions and affinity](#mcp-server)) | Planned (M3: AI gateway) |
| MCP Server: tools generated from existing Routes | An `ai.mcp` Policy on its own Route ([MCP Server](#mcp-server)) | Planned (M3: AI gateway) |
| stdio MCP servers | A network gateway does not spawn local processes | Not planned |
| A2A traffic as plain HTTP and SSE | Ordinary Routes | Planned (M3: AI gateway) |
| A2A-aware gateway | Agent cards, per-skill authorization, usage attribution | Planned (M5) |

`examples/mcp-gateway-bundle/policies/mcp-tool-allowlist.yaml`, the tools that a Consumer may call:

```yaml
apiVersion: ruralz/v1alpha1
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

An `ai.mcp` Policy, Planned (M3: AI gateway), turns one Route into an MCP Server whose tools are existing Routes. It points each tool at a Route rather than at a separately declared schema and workflow, so every call runs that Route's Policies.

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
| `tools[].inputSchema` | JSON Schema (draft 2020-12) object | Inline schema whose root is `type: object` |
| `tools[].inputSchemaFrom` | `openapi` | Takes the input schema from the operation that `ruralz bundle export openapi` describes for that Route and method: one required property of type string per template capture, beside the properties of the body schema of an attached `validation.json-schema` Policy. The canonical form holds that schema in the place of this field, so the Revision digest covers it |
| `tools[].outputSchema` | JSON Schema object | Optional, its root `type: object`; listed in `tools/list`. A 2xx body is then also returned as `structuredContent` and MUST conform |

Each tool has exactly one of `inputSchema` and `inputSchemaFrom` (RZ-CFG-005). A target Route qualifies only when a request can match it on headers alone: its `listeners` include every listener of the MCP Route, `match.hosts` has an entry without `*.`, `match.path` is `exact` or `template`, and it sets no `headers`, `when`, `grpc`, `graphql` or `topic`. The first such entry of `match.hosts`, in the byte order of a `set`, is the host of every call, so each of those listeners that sets `hostnames` admits it. The Route uses `http` Upstreams or `composition` and carries no `ai.mcp` Policy, so dispatch never nests. Any other target is RZ-CFG-060.

**Input schema of the Route.** `inputSchemaFrom` adds the captures to the body schema: as properties, first in `required` in path order, and counted by the root's `minProperties` and `maxProperties`. Every other keyword stays, so a call's arguments conform exactly when the body they leave does. A body schema that cannot give this is RZ-CFG-005 at the field, and the tool needs an `inputSchema` of its own:

- its root is no `type: object` schema;
- it has a property named like a capture;
- another keyword would judge a capture as a member of the body: `const`, `enum` or `propertyNames`, a `required` or a dependency that names it, a `patternProperties` name that matches it, or, in a schema that `$ref`, `allOf` and their like apply to the same object, `additionalProperties`, `unevaluatedProperties` or a count;
- a value inside the object refers to the root, and would need the captures too.

A few bytes of a tool may stand for a large schema, so these schemas count toward the size limit of the canonical form before one is built: the tool that passes it is RZ-CFG-001. In an input schema of either kind, an `x-mcp-header` annotation that breaks the rules of MCP ([source](https://modelcontextprotocol.io/specification/2026-07-28/basic/transports/streamable-http)) is RZ-CFG-005 as well, since clients drop such a tool.

**Protocol versions.** `ai.mcp` serves MCP 2026-07-28, which has neither a handshake nor sessions ([source](https://modelcontextprotocol.io/specification/2026-07-28/changelog)), and clients of 2025-11-25 and 2025-06-18, which start with `initialize`. It answers `initialize` with the requested version when that is one of those two, else with 2025-11-25. It does not serve 2025-03-26, which needs JSON-RPC batches ([source](https://modelcontextprotocol.io/specification/2025-06-18/changelog)). It never issues an `Mcp-Session-Id`, and ignores one it receives, as it does `Last-Event-ID`.

**Checks.** They run in this order, on a body read with [strict JSON](#surface-decoder):

| Refused | Answer |
|---|---|
| `GET`, `DELETE` and any method other than `POST`: there is no server stream and no session to end | 405 with `Allow: POST` |
| An `Origin` outside `allowOrigins`, on any line of the header, `null` included, compared byte for byte | 403 |
| Malformed JSON; a `Content-Type` that is not JSON; a batch, a client response or any other body that is no single request or notification | 400, with JSON-RPC error -32700 for malformed JSON, else -32600 |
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
| `tools/list` | Every tool of the active Revision's compiled table in one page, without `nextCursor`: `name`, `description`, the input schema and any `outputSchema`. A `cursor`, which the server never gave, is -32602 |
| `tools/call` | Dispatch, below |
| Notifications | 202 with no body. None has an effect. A client cancels a call by closing its request, also on the 2025 versions: an answer without a stream cannot be fetched later, and the `id` in `notifications/cancelled` may be that of another client's call too |
| Any other method, and one of the other versions | JSON-RPC error -32601, with 404 on 2026-07-28 |

`serverInfo` is `serverName` with the Revision's `rev-<12 hex>` as version. On 2026-07-28 every result carries `resultType: "complete"` and `serverInfo` in its `_meta`; `server/discover` and `tools/list` also carry the cache hints `ttlMs`, 60,000 (target), and `cacheScope: "private"` ([source](https://modelcontextprotocol.io/specification/2026-07-28/server/utilities/caching)). Every answer with a body carries `Cache-Control: no-store`. Every refusal of `ai.mcp` is `RZ-AI-002`: in `error.data.code` of a JSON-RPC error, one with status 200 included, and as a problem document for 403 and 405. Except for `data.requested`, no error of the server repeats text of the request, which a model might read as an instruction.

**Dispatch.** An unknown tool, a `name` that is no string and `arguments` that are no object are JSON-RPC error -32602. Arguments that fail the tool's schema give a result with `isError: true` that names the keyword, which lets the model correct them ([source](https://modelcontextprotocol.io/specification/2026-07-28/server/tools)). Otherwise `ai.mcp` builds an internal request: the tool's method, the first `match.hosts` entry without `*.` as host, and the Route's path with template captures filled from same-named arguments, percent-encoded. For `GET`, `HEAD` and `DELETE` the remaining arguments become query parameters in OpenAPI's default `form` style, an array as one parameter per element ([source](https://spec.openapis.org/oas/v3.1.1.html#style-values)); a nested object has no such form and gives `isError`. For any other method they become a JSON body.

Arguments are all that a client chooses of that request, and each stays in its place:

- A capture takes a string, a number or a boolean as one segment, a `/` in it included. An empty value, a dot segment, a backslash and a control character are no segment and give `isError`.
- Query parameters are sorted by name, their names and values percent-encoded; `null` is left out. The body holds the text of the client's own arguments, without the captures.
- An argument that the schema does not list travels like any other, unless `additionalProperties` refuses it.
- A path and query that pass `limits.maxRequestHeaderBytes` give the Node's 431 `RZ-RT-002` as `isError`.

The internal request copies only `Authorization`, the target Route's `auth.api-key` `header`, `traceparent`, the client address and the connection's verified client certificate. The target Route's auth Policies thus authenticate the same caller, and a tool never grants what that Route would refuse them. It crosses no listener or network, takes an in-flight unit of its own, and ends at the earlier of both Routes' `timeout` ([Upstream layer](03-data-plane.md#upstream-layer)).

The two copied credentials are for the target Route's own Filter Chain, so that its auth and authz Policies judge the caller by them, and never for an Upstream: MCP forbids a server to pass the token it received from its client through to an upstream API ([source](https://modelcontextprotocol.io/specification/2026-07-28/basic/authorization/security-considerations)), where it would stand for more than its audience allows ([source](https://modelcontextprotocol.io/docs/2026-07-28/tutorials/security/security_best_practices)). The Node takes both fields, as the client sent them, out of every leg of the internal request, each retry, composition step and mirror included, before a Policy of the Upstream runs.

That holds whatever the target Route's Policies are: for `auth.jwt`, which forwards the token of a client's own request, for a Route without an auth Policy and for one whose auth Policy its `when` skipped. What a Policy of the target Route writes itself (`headers`, `transform.request`) is no credential of the caller and goes out, under the name `Authorization` too, as does what an `auth.upstream-*` Policy writes. An Upstream that has to know the caller therefore gets them from a Policy, such as `headers` with a claim of `auth`, as the operator decides ([example](#mcp-and-a2a-example-bundles)). The two credentials reach no log, span, `/tap` event or error, and the [Response Cache](09-traffic-management-and-resilience.md#response-caching) keys a request by digests alone.

The Router matches the internal request on headers like any request, so its Route is fixed before `onRequestHeaders` (pack section 4) and the MCP Route never re-routes. A request that would match another Route than the tool's is not run, and the call gives `isError`. The target Route's whole Filter Chain runs: Gateway and Route Policies (auth, authz, Rate Limits, Quotas), Upstream Policies and its own access-log record and child span. A `ratelimit` on both Routes counts one call twice, by design.

The target's response is a gate within `maxResponseBodyBytes`. A 2xx response becomes a result whose `content` is one text part holding the body, plus `structuredContent` when the tool has an `outputSchema`. Any other status, including the target Route's 401, 403 or 429 and its `RZ-*` code, becomes a result with `isError: true` whose text is the status line, an empty line and the body, so the model sees the refusal. A response that cannot be a result is `isError` with 502 and a problem document in the place of the body: `RZ-UP-010` for one that is too large, `RZ-AI-002` for one that has a content coding, is not UTF-8 or does not conform to the `outputSchema`. A client disconnect cancels the internal request.

Everything a call holds is reserved from the buffer budget: the arguments and the response, both decoded forms, and the answer. When the budget is spent, the MCP request ends with 503 `RZ-RT-004`; an internal request that ends without a response for another reason ends it with 503 `RZ-AI-014`.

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
apiVersion: ruralz/v1alpha1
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
apiVersion: ruralz/v1alpha1
kind: Consumer
metadata:
  name: support-agent
spec:
  credentials:
    apiKeys:
      - name: primary                   # SHA-256 of the issued key; the key itself is never stored
        hash: "sha256:60f58c931dc4812777dc8c65272e136023183e3bb4debdeb1accb9537c774a5d"
---
apiVersion: ruralz/v1alpha1
kind: Policy
metadata: {name: agent-key}
spec:
  type: auth.api-key
  config: {header: x-api-key}           # the Node takes the key out, so no server sees it
```

`examples/mcp-gateway-bundle/servers/orders.yaml`:

```yaml
# A server that keeps no sessions: any Endpoint answers any message.
apiVersion: ruralz/v1alpha1
kind: Upstream
metadata:
  name: orders-mcp
spec:
  protocol: http
  endpoints:
    - address: "orders-mcp.shop.svc:8080"
---
apiVersion: ruralz/v1alpha1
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
apiVersion: ruralz/v1alpha1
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
apiVersion: ruralz/v1alpha1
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
apiVersion: ruralz/v1alpha1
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
apiVersion: ruralz/v1alpha1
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
apiVersion: ruralz/v1alpha1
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
apiVersion: ruralz/v1alpha1
kind: Policy
metadata: {name: caller-token}
spec:
  type: auth.jwt
  config:
    issuers:
      - issuer: https://auth.shop.example
        jwksUrl: https://auth.shop.example/.well-known/jwks.json
        audiences: ["https://api.shop.example/mcp"]
```

`examples/mcp-server-bundle/orders.yaml`:

```yaml
apiVersion: ruralz/v1alpha1
kind: Upstream
metadata:
  name: orders
spec:
  protocol: http
  endpoints:
    - address: "orders.shop.svc:8080"
---
apiVersion: ruralz/v1alpha1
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
apiVersion: ruralz/v1alpha1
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
apiVersion: ruralz/v1alpha1
kind: Policy
metadata: {name: caller-name}
spec:
  type: headers
  config:
    request:                            # the orders service knows the caller by this; the token of a tool call stays on the Node
      set: [{name: x-caller, valueExpression: auth.claims.sub}]
---
apiVersion: ruralz/v1alpha1
kind: Policy
metadata: {name: orders-read}
spec:
  type: authz.cel
  config:
    rule: 'auth.claims.scope.split(" ").exists(s, s == "orders:read")'
---
apiVersion: ruralz/v1alpha1
kind: Policy
metadata: {name: orders-write}
spec:
  type: authz.cel
  config:
    rule: 'auth.claims.scope.split(" ").exists(s, s == "orders:write")'
---
apiVersion: ruralz/v1alpha1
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
apiVersion: ruralz/v1alpha1
kind: Route
metadata:
  name: shop-mcp
spec:
  match:
    hosts: ["api.shop.example"]
    path: {exact: /mcp}
  policies:
    - name: sign-in
    - name: shop-tools                  # answers every request, so the Route has no upstreams
---
apiVersion: ruralz/v1alpha1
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

An MCP client without a token has to find out where to get one ([source](https://modelcontextprotocol.io/specification/2026-07-28/basic/authorization/authorization-server-discovery)): from the `resource_metadata` of the 401, which names a document that lists the authorization servers, or from the well-known address of that document. An ordinary Route serves the document, without the token Policy, and a `headers` Policy adds the parameter to the Node's challenge:

`examples/mcp-server-bundle/sign-in.yaml`:

```yaml
# How a client without a token finds the server that issues one: the 401 names a
# document (RFC 9728), which any web server can hold.
apiVersion: ruralz/v1alpha1
kind: Policy
metadata: {name: sign-in}
spec:
  type: headers
  when: response.status == 401
  config:
    response:                           # the scopes are those of all tools, as the 403 of a tool is a result
      set:
        - name: www-authenticate
          valueExpression: >-
            response.headers["www-authenticate"]
            + ', resource_metadata="https://api.shop.example/.well-known/oauth-protected-resource/mcp"'
            + ', scope="orders:read orders:write"'
---
apiVersion: ruralz/v1alpha1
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
apiVersion: ruralz/v1alpha1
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
apiVersion: ruralz/v1alpha1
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
apiVersion: ruralz/v1alpha1
kind: Upstream
metadata:
  name: returns-agent
spec:
  protocol: http
  endpoints:
    - address: "returns-agent.shop.svc:8080"
---
# The card says where the agent is and how to authenticate, so anybody may read it.
apiVersion: ruralz/v1alpha1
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
apiVersion: ruralz/v1alpha1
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
apiVersion: ruralz/v1alpha1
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
apiVersion: ruralz/v1alpha1
kind: Policy
metadata: {name: agent-scope}
spec:
  type: authz.cel
  config:
    rule: 'auth.claims.scope.split(" ").exists(s, s == "returns:write")'
---
apiVersion: ruralz/v1alpha1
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

Telemetry is OpenTelemetry-first ([ADR-0018](../adr/0018-telemetry-opentelemetry-prometheus-exporter.md)); each attempt is a `ruralz.upstream.<name>` span with `gen_ai.provider.name` and `gen_ai.usage.*` attributes ([source](https://github.com/open-telemetry/semantic-conventions-genai/blob/v0.1.0/docs/gen-ai/client-inference.md)); the server span carries the virtual model and fallback chain. The `gen_ai` conventions still change from release to release ([source](https://github.com/open-telemetry/semantic-conventions-genai/releases/tag/v0.1.0)), so each release of Ruralz pins one commit of them, and the `ruralz_ai_*` metrics are the stable contract.

Prompts and completions are recorded only for an `AIModel` with `captureContent: true`, on the attempt's span, as the guardrails left them ([Content capture](10-observability.md#content-capture)).

[Observability](10-observability.md#ai-metrics) owns AI metric names, types, labels and label values; model labels are `aimodel`, `provider` and `model`.

The access log adds Consumer, candidate chain, per-attempt usage and cost, and cache and guardrail results ([Usage in the access log](10-observability.md#usage-in-the-access-log)), never prompt or completion text, whatever `captureContent` says.

### RZ-AI error codes

| Code | Meaning | Status or signal |
|---|---|---|
| RZ-AI-001 | `model` is not an `AIModel` in the Upstream's `ai.models` | 404 |
| RZ-AI-002 | Invalid, ambiguous or untranslatable body; disallowed operation, parameter, field, part, stored ID or server tool; a message or header `ai.mcp` refuses | 400; for `ai.mcp`, the status [MCP Server](#mcp-server) gives the refusal |
| RZ-AI-003 | Estimated input exceeds `limits.maxInputTokens` | 400 |
| RZ-AI-004 | No eligible candidate before any attempt | 503 |
| RZ-AI-005 | Provider Fallback exhausted, or `limits.maxAttempts` reached | 503 when every failure was a rate limit, else 502 |
| RZ-AI-006 | Token Budget cannot cover the reservation | 429 with `retry-after` |
| RZ-AI-007 | Consumer missing or lacks the named quota in tokens or currency | 403 |
| RZ-AI-008 | Streaming guard: the local output count passed C by more than its tolerance | Error event, stream ends |
| RZ-AI-009 | Provider failure after commit | Error event, stream ends |
| RZ-AI-010 | Guardrail block | 400 before commit; error event after |
| RZ-AI-011 | Provider rejected the request as invalid | 400 |
| RZ-AI-012 | Provider content-policy refusal | 400 |
| RZ-AI-013 | A provider response the Node holds whole exceeds `maxResponseBodyBytes` | 502 |
| RZ-AI-014 | An AI Policy could not decide (CEL error, failed declared remote call) under `failureMode: closed` | 503 before commit; 502 in `onResponse`; error event in `onChunk` |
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

A credential that the Node cannot obtain, under `oauth2` as under `sigv4`, and a key that is empty or holds anything but visible ASCII fail the attempt with `RZ-AUTH-020`, which names no secret. That is a provider credential failure, so the next candidate is tried ([Provider Fallback](#provider-fallback)).

**Bedrock.** A Bedrock API key is a bearer token governed by `bedrock:CallWithBearerToken` ([source](https://docs.aws.amazon.com/bedrock/latest/userguide/api-keys.html)). `credentials.sigv4` instead signs each attempt, its body included, with AWS Signature Version 4 for the service `bedrock`, through the signer and the transport-time hook of `auth.upstream-sigv4` ([Upstream authentication](08-security-and-identity.md#upstream-authentication)). The field sits on the provider rather than on the Upstream, so one `AIModel` can fall back between AWS Regions and accounts.

**OAuth2.** `credentials.oauth2` obtains an access token as `auth.upstream-oauth2` does, with its grant types, token lifetimes and fetch limits, and sends it as a bearer token to the `baseUrl` origin only. It serves the providers that take no lasting key: with `grantType: metadata-server` or `token-exchange`, a Node calls Vertex AI ([source](https://docs.cloud.google.com/gemini/platform/machine-learning/authentication)) without holding a stored key at all.

Per [Trust boundaries](01-system-overview.md#trust-boundaries), on TB-3 every `AIProvider` `baseUrl`, `ollama` included, MUST use TLS, and one that is not `https` is RZ-CFG-058. Semantic Cache entries may hold personal data, so TB-4 needs TLS and authentication on whichever connection holds them. TB-12 carries prompt content only for an `AIModel` with `captureContent`, and `ruralz dev tap` SHOULD show AI bodies only as sizes and token counts.

### Shared provider accounts

Consumers behind one `AIProvider` share its account, so one caller could reach what another left there: cached prompts, visible in cached-token counts and in the time to first token, and stored responses, files and containers, named by their IDs (T13). On a Route with an auth-class Policy the Node therefore keeps callers apart by principal, defined as for the caches ([Consumers and tiers](08-security-and-identity.md#consumers-and-tiers)).

**Prompt cache.** The Node writes `prompt_cache_key` into every `openai` and `mistral` request: 43 characters, the base64url SHA-256 of the principal and of the client's own key, if it sent one. From GPT-5.6 on, OpenAI keeps separate cache accounting per key, against one caller probing for another's prompts ([source](https://developers.openai.com/api/docs/guides/prompt-caching)); the price is that Consumers no longer share cached prompts. The Node writes the key under `cache.prompt.mode: disabled` too, which cannot switch off implicit caching. The other dialects have no such field.

**Stored IDs the Node returned.** The Node appends a tag to each ID of stored state in a response: `~` and 22 characters, the first 16 bytes, in base64url, of an HMAC-SHA-256 over the principal, the `AIProvider` and the ID. The HMAC uses the key of `RURALZ_STATE_STORE_MAC_KEY_FILE` ([Secrets](08-security-and-identity.md#secrets) rule 9) under a label of its own. A request that names such an ID has to carry the tag. The Node computes it for each provider among the model's candidates, compares in constant time, removes it, and tries only candidates of the provider that matches, since only its account holds the state. An ID without a tag, one tagged for another caller, and IDs of two providers in one request get 400 `RZ-AI-002`, and nothing is sent.

**Stored IDs it never returned**, such as those of uploaded files, say nothing about who may use them, so a request that names one is refused with the same code (OQ-ai-llm-gateway-23):

| API | IDs the Node tags | Request fields that take a tagged ID | Request fields refused |
|---|---|---|---|
| Responses | The response `id`; each output item's `id`, also as the `item_id` of its events; `container_id` | `previous_response_id`, `prompt_cache_options.comparison_response_id`, `item_reference`, an input item's `id`, `container_id`, a code interpreter `container` given as an ID | `conversation`, a stored `prompt`, `file_id`, `file_ids`, `vector_store_ids`, `tunnel_id` |
| Chat Completions | `audio.id` of the assistant message | `messages[].audio.id` | `file_id` |
| Anthropic Messages | `container.id` | `container` as an ID, or its `id` | A `file` source, `container_upload`, a skill of `type: custom` |
| Gemini | None | None | `cachedContent`, a `fileData` URI of the Files API |
| Bedrock Converse | None | None | An `s3Location` source |
| Mistral | None | None | A `file` part |

URLs that a provider fetches from the open web, encrypted reasoning items and `redacted_thinking` name no stored state and pass. Without the MAC key the Node cannot tag: IDs in responses pass as they are, and a request that names stored state is refused. Every Node that may serve one caller needs the same key, and a new key refuses the IDs tagged under the old one. A request without a principal gets a random `prompt_cache_key`, and stored state is refused for it as well. On a Route without an auth-class Policy nothing tells callers apart, so keys and IDs pass both ways.

What stays shared is a residual T13 risk: the caches of dialects without `prompt_cache_key` and of older OpenAI models, for which the key only guides routing, account-wide rate limits, and a field that names stored state and that a provider adds after the release was built. Tenants that need full isolation use an account each. Per-call server tools are `RZ-AI-002` on budgeted Routes.

### Data residency routing

`AIProvider.spec.region` records where a provider processes data, and `AIModel.spec.allowedRegions` lists the Regions that may process a model's data. Two checks use the list:

| Checked against `allowedRegions` | When | Outcome |
|---|---|---|
| The `region` of every candidate, and of every embedding and moderation provider a Route's Policies call for the model | Validation | A provider without a `region`, or with one outside the list, is RZ-CFG-059 |
| The Node's own Region, its `RURALZ_REGION` | At runtime, in the surface decoder, before anything is reserved, cached or forwarded | A Node with no Region, or one outside the list, answers 403 `RZ-AI-015` |

Names are the operator's own and are compared byte for byte, so a model served by Nodes in `eu-central-1` through a provider marked `eu` lists both. Without `allowedRegions` neither check runs, while an empty list allows no Region at all.

**Candidate terms.** Candidate `when` expressions over Consumer tags route by residency inside one model; Provider Fallback never reaches a candidate whose `when` is false, so the request fails with `RZ-AI-004`, or `RZ-AI-005` after a failed attempt, rather than leave its Region, and a null-Consumer guard fails anonymous requests closed. As [Security and identity](08-security-and-identity.md#compliance) requires (T21), residency terms MUST read only Consumer tags, Tier and `route`, never `request`, `auth.claims`, `ai` or `region`, which may only narrow them with `&&`, since a client controls the first three and picks the Node it reaches; `ruralz bundle audit` reports violations. Such a model has candidates in several Regions, so `allowedRegions` cannot tell its classes apart, and only the audit covers it. Strict residency therefore uses one model per class, each with its own `allowedRegions`, as `support-chat-eu` below does.

```yaml
apiVersion: ruralz/v1alpha1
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
apiVersion: ruralz/v1alpha1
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
apiVersion: ruralz/v1alpha1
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

`allowedRegions` covers the providers a request reaches and the Node that serves it. Access logs, telemetry and the State Store follow the serving Node's Region, to which operators steer clients (pack 8.13); a Node outside the list logs only its refusal, without prompt text. Against T21, a Route whose candidates split on residency MUST NOT attach `ai.semantic-cache` unless every `AIModel` it serves sets `allowedRegions`: then embedding, lookup and store all stay in listed Regions. `ruralz bundle audit` reports any other; `support-chat` attaches none.

## Open questions

| ID | Question | Options | Owner | Blocking? |
|---|---|---|---|---|
| OQ-ai-llm-gateway-23 | How does an operator let the Consumers of an authenticated Route share stored provider resources that the Node never returned, such as uploaded files? | (a) They are refused (current); (b) a set of shared IDs on `AIProvider` (proposed); (c) only on a Route without an auth-class Policy | security-and-identity | No |
