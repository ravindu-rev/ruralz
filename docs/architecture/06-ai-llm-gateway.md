# AI/LLM Gateway

## Summary

This document designs differentiator (2), the AI/LLM gateway inside Ruralz Gateway: `AIProvider` and `AIModel`, an OpenAI-compatible façade beside native passthrough ([ADR-0014](../adr/0014-ai-api-surface.md)), model routing with Provider Fallback, token accounting, Token Budgets, cost attribution, Prompt Cache and Semantic Cache, guardrail hooks, the MCP and A2A stance, `gen_ai` telemetry and data residency routing. Provider-reported usage is authoritative, tokenizer counts are estimates only, and native passthrough edits bytes in place. AI traffic is Planned (M3).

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
| Façade (Chat Completions, embeddings, models) and native passthrough, streaming | `ai.surface` | Planned (M3) |
| Façade Responses API; native Bedrock InvokeModel | `ai.surface` | Planned (M4) |
| Model routing and Provider Fallback | `strategy`, `candidates` | Planned (M3) |
| Token accounting, Token Budgets, Rate Limits and Quotas | `tokenEstimate`, `ruralz ai calibrate`, `ai.token-budget`, `ratelimit`, `quota` | Planned (M3) |
| Cost tracking and attribution | `pricing`, `ruralz ai cost` | Planned (M3) |
| Prompt Cache passthrough and Semantic Cache | `cache.prompt`, `ai.semantic-cache` | Planned (M3) |
| Guardrail hooks | `ai.guardrail` with pattern, deny-list and provider moderation detectors; `plugin` Policies | Planned (M3) |
| Guardrail detectors that call other services | Remote calls from a Plugin | Not planned: waits for OQ-wasm-plugin-system-5 option (b) |
| MCP gateway and MCP Server | Routes, Policies; `ai.mcp` | Planned (M3) |
| A2A-aware gateway | Routes, Policies | Planned (M5) |
| `gen_ai` telemetry, AI metrics, data residency routing | OpenTelemetry ([ADR-0018](../adr/0018-telemetry-opentelemetry-prometheus-exporter.md)); `region`, `allowedRegions`, candidate `when` | Planned (M3) |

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

The decoder runs before `onRoute` picks an entry of `upstreams`, so an `ai` Upstream is the only entry of that list, else RZ-CFG-005; candidates and weights belong to the `AIModel`. A `composition` step that calls an `ai` Upstream decodes the body it sends, when it runs, and buffers its response, so several completions can merge into one response. Such a Route runs no `ai.*` Policy, since each reads the one decoded request of its Route (OQ-feature-catalog-7).

**Strict JSON.** Every `request.body` decode that CEL, a Policy or the decoder reads MUST reject invalid UTF-8, nesting past 64 levels and repeated member names at any depth, compared byte for byte after unescaping, never case-insensitively, so no reader sees a different `model`, cap, `stream` or MCP `method`. In the decoder and in `ai.mcp`, a member equal to a recognized field (`model`, a cap field, `stream`, `stream_options`, `n`, `candidateCount`; `method`, `params`, `name`) under Unicode case folding but not exactly is `RZ-AI-002`, with fixtures per native API. The Gemini API is defined in protobuf ([source](https://github.com/googleapis/googleapis/tree/master/google/ai/generativelanguage/v1beta)), whose JSON parsers accept a field under its camelCase and its snake_case name ([source](https://protobuf.dev/programming-guides/json/)): behind `gemini` the Node reads and edits the two names as one field, and a body that sends both is `RZ-AI-002`. Outside `ai` Upstreams, a JSON body that a CEL field reads and that is not strict gets 400 `RZ-RT-028` before any Policy reads it ([Transform Policies](03-data-plane.md#transform-policies)).

### OpenAI-compatible façade

With `surface: openai`, the Node accepts Chat Completions, streamed or not, embeddings and the model list. It decodes the body into one internal form, encodes it for the candidate's dialect, and translates the response back into OpenAI chunks ending with `data: [DONE]`; a feature the dialect cannot express, such as Bedrock `guardrailConfig`, is `RZ-AI-002`. A non-streamed response is a gate within `maxResponseBodyBytes`, reserved from `maxBufferedBytes` ([Body buffering and limits](02-configuration-model.md#body-buffering-and-limits)); a larger one gets 502 `RZ-AI-013`.

### Native passthrough

With `surface: native`, the client speaks the provider's own API, limited to the operations and query parameters in [Native APIs, caps and events](#native-apis-caps-and-events); others are `RZ-AI-002` before any credential is attached. The Node edits bytes in place and MUST NOT re-serialize the body from a typed schema. The only edits:

| Edit | When | Reason |
|---|---|---|
| Replace `model` or the model path segment | Always | Virtual to provider model |
| Write C into the cap field; remove other cap fields | Always | Token Budget bound (pack 8.9) |
| Set `stream_options.include_usage` | Streamed Chat Completions | Authoritative usage |
| Keep only `content-type`, `accept`, `anthropic-version` and the query parameters the API's row allows | Always, before credentials | No client credential, scope or field mask reaches a provider (opt-ins: OQ-ai-llm-gateway-14) |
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

An `AIProvider` is one provider account (`dialect`, `baseUrl`, `credentials`, `region`, `tokenEstimate`, `pricing`). An `AIModel` maps a virtual model to ordered `candidates` (`provider`, `model`, `weight`, `when`) under a `strategy`, with `limits`, `allowedRegions` and `cache` ([AIModel](02-configuration-model.md#aimodel)). Both kinds and `ruralz ai models` are Planned (M3). Wire facts per dialect:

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

1. Evaluate each candidate's `when` (CEL over base variables and `ai`; [ADR-0019](../adr/0019-expressions-authorization-comprehension-stop.md)); a runtime error skips it.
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
| Provider credential failure | 401 or 403 | No | Yes, alerting with `RZ-AUTH` | If exhausted |
| Context window exceeded | Input too long | No | Yes | If exhausted |
| Invalid request | Other 4xx | No | No | Yes, `RZ-AI-011` |
| Content-policy refusal | Safety block | No | No (OQ-ai-llm-gateway-14) | Yes, `RZ-AI-012` |
| Local decision | `RZ-AI-001`, `RZ-AI-003`, `RZ-AI-006`, `RZ-AI-010`, `RZ-AI-015` | No | No | Yes, no provider call |
| Failure after commit | Reset, stream error, timeout | No | No | Stream ends, `RZ-AI-009` |

Cooldowns honor `retry-after` and reset headers; they and breakers stay Node-local (P3, P4), so in a brownout each Node pays about one failed attempt per cooldown (hypothesis).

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
3. C is the client's cap field, else `limits.maxOutputTokens` (larger values: OQ-ai-llm-gateway-1); R = E + C.

`tiktoken-go/tokenizer` embeds OpenAI encodings only ([source](https://pkg.go.dev/github.com/tiktoken-go/tokenizer)); Anthropic publishes no tokenizer ([source](https://platform.claude.com/docs/en/build-with-claude/token-counting)). So the text part of E is the `o200k_base` count times the largest `tokenEstimate` ratio among the `AIModel`'s candidates. A provider's `models[]` entry wins over its `ratio`, and a ratio nobody set is 1.0. No count endpoint runs on the request path. The estimator:

- counts incrementally and stops with `RZ-AI-003` once E exceeds `limits.maxInputTokens`;
- counts as bytes divided by 3 (hypothesis) any pre-tokenized piece over 1 KiB (target) and, after a 256 KiB prefix (target) or a spent per-request CPU budget (target), the rest of the body;
- adds 1,500 tokens (hypothesis) for each inline media part;
- sets E to `limits.maxInputTokens` when a part is by reference ([Uninspected input](#uninspected-input) lists them), since the Node cannot see its size; on a Route with `ai.token-budget`, a model that leaves that limit unset refuses such a request with `RZ-AI-002`.

**Calibration.** `ruralz ai calibrate`, Planned (M3), measures the ratios off the request path. For each candidate model it divides the count the provider's own endpoint gives for sample text by the `o200k_base` count, and prints the `tokenEstimate` to author. Until a Bundle carries measured ratios, budgets over other dialects than `openai` can overshoot: Claude Opus 4.7 and later produce about 30% more tokens for the same text ([source](https://platform.claude.com/docs/en/build-with-claude/token-counting)).

| `dialect` | Count endpoint | Source |
|---|---|---|
| `openai` | `POST /v1/responses/input_tokens` | ([source](https://github.com/openai/openai-python/blob/main/src/openai/types/responses/input_token_count_params.py)) |
| `anthropic` | `POST /v1/messages/count_tokens` | ([source](https://platform.claude.com/docs/en/build-with-claude/token-counting)) |
| `gemini` | `models/{model}:countTokens` | ([source](https://github.com/googleapis/googleapis/blob/master/google/ai/generativelanguage/v1beta/generative_service.proto)) |
| `bedrock` | `POST /model/{modelId}/count-tokens` | ([source](https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_CountTokens.html)) |
| `mistral` | `POST /v1/responses/input_tokens` | ([source](https://docs.mistral.ai/openapi.yaml)) |
| `ollama` | None documented: the input usage of a completion capped at one output token | ([source](https://docs.ollama.com/api/chat)) |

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

`onLog` settles asynchronously, with one cost record per attempt (pack 8.9). A request is charged the sum over its attempts, and the rest of R is released:

| Outcome | Examples | Charge | Signal |
|---|---|---|---|
| Final usage reported | Any attempt | That usage | `ruralz_ai_settlements_total` |
| Attempt reached the provider and ended without its final usage | `perTryTimeout`, reset, stream error, interruption, client disconnect before or after commit, `RZ-AI-013` | R, or the partial usage read when that is larger | `ruralz_ai_usage_missing_total` by reason; `ruralz_ai_abandoned_attempts_total` when Provider Fallback cancelled it |
| Attempt answered with an error status, or never sent | 4xx or 5xx; connect or TLS failure | Nothing | `ruralz_ai_failed_attempts_total` |
| No attempt after the reservation | Guardrail block, `RZ-AI-004`, Semantic Cache hit | Nothing; a hit under `chargeHits: true` costs the stored completion's usage ([Semantic Cache](#semantic-cache)) | None |

**Overshoot bound.** Under `failureMode: closed`, provider spend overshoots a budget by at most the sum of input-estimate errors across concurrent requests (hypothesis; SM-10 in [Success metrics](../vision/01-vision-and-positioning.md#success-metrics)), plus (attempts - 1) x R per concurrent request ([Model routing](#model-routing); hypothesis), plus hidden reasoning above C on `gemini`. Google documents that a cap counts thinking tokens only for its Interactions API ([source](https://ai.google.dev/gemini-api/docs/thinking)), while `ollama` counts every generated token against `num_predict` ([source](https://github.com/ollama/ollama)). Under `open`, a State Store outage admits unmetered. A dropped settlement (pack 8.7) leaves R charged.

## Token-aware rate limits and budgets

### Token Budget

A Token Budget is an `ai.token-budget` Policy: Filter class admission, Phases `onRequestBody`, `onChunk` and `onLog`, Gateway or Route scope, default `failureMode: closed`. At Gateway scope it joins only the Routes with an `ai` Upstream (pack 8.12). `config.consumerQuota` names a Consumer quota with `unit: tokens`; a reachable `AIModel` without `limits.maxOutputTokens` is RZ-CFG-034.

- **Admission:** one Lua script, using server `TIME`, reserves R only if the window's remaining budget covers it; otherwise 429 `RZ-AI-006` with `retry-after` at the window end.
- **Keys:** the hash tag is `{<SHA-256 of consumer.name>}`, as for `quota` in [Traffic management and resilience](09-traffic-management-and-resilience.md), so a Route's budgets reserve in one script, all or nothing (pack 8.7); settlement adjusts the reserving window, possibly past its limit.
- **Missing quota:** a null Consumer or one without the quota gets 403 `RZ-AI-007`, a decision, never `RZ-STS`.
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

Tier-specific budgets use exclusive `when` expressions on `consumer.tier`. Per-model sub-caps need `ai` in `Policy.spec.when` (OQ-ai-llm-gateway-8); shared or currency budgets are OQ-ai-llm-gateway-7.

## Cost tracking and attribution

Every attempt with provider usage and a matching `pricing.models` entry gets a cost in the `AIProvider`'s `pricing.currency` (ISO 4217):

```text
cost = ( inputTokens           x inputPerMillionTokens
       + cacheReadInputTokens  x cachedInputPerMillionTokens
       + cacheWriteInputTokens x inputPerMillionTokens
       + outputTokens          x outputPerMillionTokens ) / 1,000,000
```

- `inputTokens` counts uncached input, including Gemini `toolUsePromptTokenCount`; cached tokens reported as a subset of prompt tokens are subtracted (fixtures).
- `outputTokens` includes separately reported reasoning, such as Gemini `thoughtsTokenCount`.
- Without `cachedInputPerMillionTokens`, cache reads use the input rate. Cache writes use the input rate until a write price exists (OQ-ai-llm-gateway-6), so records from providers billing writes above input, such as Anthropic ([source](https://platform.claude.com/docs/en/build-with-claude/prompt-caching)) and OpenAI GPT-5.6 and later ([source](https://developers.openai.com/api/docs/guides/prompt-caching)), carry an `approximate` flag.
- Prices are decimal strings in fixed-point arithmetic, never floats; currencies are never converted.

**Versioning.** `pricing.version` is required with `pricing`; a price change is a new Revision whose `ruralz bundle diff` carries impact `ai`. Cost records carry the Revision digest, `AIProvider`, `pricing.version`, currency and provider model, so re-pricing is offline. No Revington service supplies prices.

**Attribution.** Usage records carry Consumer, Tier, Route, `AIModel`, provider, provider model, Revision and currency; metrics omit Consumer. `ruralz ai cost`, Planned (M3), aggregates usage records (OQ-ai-llm-gateway-13). Embedding and moderation calls are usage records of their own `AIProvider`, priced like any other and never charged to a Token Budget. Unpriced requests still record usage and increment `ruralz_ai_unpriced_requests_total`.

## Prompt caching and semantic caching

### Prompt Cache

The Prompt Cache is provider-side, set by `AIModel.spec.cache.prompt.mode` (`passthrough` or `disabled`).

**Guarantee.** Unless `cache.prompt.mode: disabled` is set, native passthrough MUST deliver every Anthropic `cache_control` block, including a top-level automatic one, unchanged in position, `type` and `ttl`, and likewise Bedrock `cachePoint`, `prompt_cache_key` and Gemini `cachedContent` references. Rebuilding bodies from typed schemas can drop such markers, so passthrough forwards them byte for byte. Conformance tests verify it in 100% of cases (target; SM-11).

**Façade.** The façade accepts `cache_control` on content parts and the request, as an extension:

| Target dialect | Façade behavior |
|---|---|
| `anthropic` | Forwarded as `cache_control` on the mapped block |
| `bedrock` (Claude models) | Converted to `cachePoint` |
| `openai`, `mistral` | Dropped, since caching is automatic; a client `prompt_cache_key` is forwarded (isolation: OQ-ai-llm-gateway-19) |
| `gemini` | Dropped; implicit caching applies |
| `ollama` | Dropped; no prompt cache |

Dropped markers increment `ruralz_ai_cache_markers_dropped_total`; `disabled` cannot switch off implicit provider caching.

### Semantic Cache

A Route caches only with an `ai.semantic-cache` Policy (Filter class cache, Route scope, default `failureMode: open`), using the selected `AIModel`'s `cache.semantic`. Requests with tool results or prompts over the embedding limit bypass it, and so do those with media, parts by reference or server tools ([Uninspected input](#uninspected-input)), which the embedding does not see.

1. **Embed** the prompt as `config.embedding` declares: an `AIProvider`, a `model`, its `dimensions` and a `timeout`, default 2 s (target). The Node asks the provider for vectors of `dimensions` values and builds the index with that length, so another length is a failed call. It is a declared remote call (pack 8.7), and under `closed` a failure is `RZ-AI-014`. A provider whose dialect has no embedding operation in [Native APIs, caps and events](#native-apis-caps-and-events), `anthropic` or `bedrock`, is RZ-CFG-005.
2. **Look up** with one threaded command, never a script: `VSIM` with `COUNT 1`, `WITHATTRIBS`, a bounded `EF` and a timestamp `FILTER` on Redis Vector Sets ([source](https://redis.io/docs/latest/commands/vsim/)), or a nearest-neighbor `FT.SEARCH` returning the completion field on valkey-search ([source](https://github.com/valkey-io/valkey-search)). A per-Node cap on concurrent embedding calls and lookups bypasses the cache when reached.
3. **Hit:** at or above `similarityThreshold`, the Filter replays the completion, as SSE if requested; output guardrails check it whole in `onResponse` before commit. A hit is free, so a Token Budget releases all of R; `config.chargeHits: true` charges the stored completion's usage instead, for operators who resell it.
4. **Miss:** the tee copies what the client receives and stores it through the bounded queue, skipping errors, truncated streams and blocks.

**Partitions.** On a Route with an auth-class Policy, every partition includes the principal, as [Security and identity](08-security-and-identity.md) requires against T10 and T13: `consumer.name`, else `auth.method` with `iss` and `sub` or the certificate subject; `config.key` only adds dimensions. Sharing across principals needs the opt-out field of OQ-security-and-identity-25; without an auth-class Policy nothing is cached. Partitions also split by Route, surface, `AIModel`, the embedding provider, model and `dimensions`, and a digest of tools, response format, guardrail Policies, sampling parameters and C; values off a fixed grid (target) bypass the cache.

**Deployment.** Entries live on the Gateway's `stateStore.cache` deployment when it is set, else on the main State Store, through dedicated connections either way. The deployment runs `noeviction`, since evicting one of a partition's keys would falsify its caps. Once full it refuses writes, so one deployment MUST NOT hold both a Semantic Cache and the keys of an `ai.token-budget`, which would fail every reservation: a Cell that uses both sets `stateStore.cache` ([Distributed caches](11-scalability-and-distributed-state.md#distributed-caches)).

**Storage.** A principal's keys share one hash tag, so one store script adds the entry and enforces caps of 10,000 entries per partition (target) and of entries and bytes per principal (OQ-ai-llm-gateway-22). The timestamp, usage and completion, at most 32 KiB (target), sit in Vector Set attributes or a valkey-search hash with a native TTL; a sorted set orders entries for trimming. Each store refreshes `PEXPIRE` to `cache.semantic.ttl` on the partition's keys, so idle partitions vanish within one TTL, and trims at most 64 entries (target). Lookups SHOULD take 5 ms or less at p99 (target).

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
| `denyList` | Any of its phrases, compared after Unicode case folding | Every Phase below |
| `moderation` | Text the `POST /v1/moderations` endpoint of an `openai` or `mistral` `AIProvider` reports: `flagged` from `openai` ([source](https://github.com/openai/openai-python/blob/main/src/openai/types/moderation.py)), any category that is true from `mistral` ([source](https://docs.mistral.ai/openapi.yaml)) | Requests and whole completions, never a chunk |

A `moderation` detector makes one call per Phase with all the inline text parts, within its `timeout`, default 2 s (target). It is a declared remote call (pack 8.7) that sends the text to that provider, so none runs unless configured. Its result names no position, so `action: redact` beside it is RZ-CFG-005.

| Phase | Input seen | Actions |
|---|---|---|
| `onRequestBody` | Inline text parts, including tool results | Block (400, `RZ-AI-010`), redact in place before routing and caching, flag |
| `onChunk` | Each output chunk with a bounded sliding window | End the stream (`RZ-AI-010` error event), redact a held-back chunk, flag |
| `onResponse` | Whole completion: non-streamed, replayed or held by `streaming: buffer` | Replace with an error before commit, redact, flag |
| `onLog` (Plugins only) | Usage, decisions, sizes | Audit only |

**Streamed output.** Under `streaming: incremental` the detectors see partial text in `onChunk`, so a late violation truncates a stream, and no `moderation` detector reads it. Under `buffer` the Node holds a streamed completion to its last event, within `maxResponseBodyBytes` (`RZ-AI-013` beyond), and every detector checks it whole in `onResponse` before anything is committed. Provider Fallback therefore applies until that last event. `perTryTimeout` still ends at the first content event, and the Route `timeout` bounds the rest.

A block is a decision (`RZ-AI-010`), never `RZ-STS`. A Plugin trap or limit applies `failureMode` with an `RZ-PLG` code, a CEL error or a failed moderation call with `RZ-AI-014`: under `closed`, 503 in `onRequestBody`, 502 in `onResponse` and a stream end in `onChunk` (pack 8.10). Provider-side guardrails such as Bedrock `guardrailConfig` pass through natively; Ruralz hosts no classifier and never executes a model's tool calls.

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
| MCP gateway | Streamable HTTP and SSE servers behind Routes and `http` Upstreams; auth Policies; `authz.cel` allow lists; for servers that keep sessions, affinity through `ring-hash` on `consumer.name` ([Sessions and affinity](#mcp-server)) | Planned (M3) |
| MCP Server: tools generated from existing Routes | An `ai.mcp` Policy on its own Route ([MCP Server](#mcp-server)) | Planned (M3) |
| stdio MCP servers | A network gateway does not spawn local processes | Not planned |
| A2A traffic as plain HTTP and SSE | Ordinary Routes | Planned (M3) |
| A2A-aware gateway | Agent cards, per-skill authorization, usage attribution | Planned (M5) |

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

Unknown methods, batches, `GET` streams, `DELETE` and client responses are denied, so resources, prompts, subscriptions, sampling and elicitation need rules. [Strict JSON](#surface-decoder) refuses a repeated `params.name` with 400 `RZ-RT-028` before the rule runs, and the two member lists refuse a `Name` beside `name`, which a server that ignores case would read, so CEL and the server see the same tool. The rule reads the body, never the `Mcp-Method` and `Mcp-Name` headers that MCP 2026-07-28 adds ([source](https://modelcontextprotocol.io/specification/2026-07-28/basic/transports/streamable-http)): a server of an earlier version compares neither with the body. A2A-aware features wait for M5 because the wire format still moves, with agents speaking A2A 0.3 or 1.0.

### MCP Server

An `ai.mcp` Policy, Planned (M3), turns one Route into an MCP Server whose tools are existing Routes. It points each tool at a Route rather than at a separately declared schema and workflow, so every call runs that Route's Policies.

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
| `tools[].method` | string | HTTP method, one the target Route's `match.methods` allows; default: its only entry |
| `tools[].description` | string, required | Description the model reads |
| `tools[].inputSchema` | JSON Schema (draft 2020-12) object | Inline schema whose root is `type: object` |
| `tools[].inputSchemaFrom` | `openapi` | The operation schema `ruralz bundle export openapi` emits for that Route and method: one required property per template capture, beside the properties of the body schema of an attached `validation.json-schema` Policy, materialized into the canonical form at render so the Revision digest covers it |
| `tools[].outputSchema` | JSON Schema object | Optional, its root `type: object`; listed in `tools/list`. A 2xx body is then also returned as `structuredContent` and MUST conform |

Each tool has exactly one of `inputSchema` and `inputSchemaFrom` (RZ-CFG-005). A target Route qualifies only when a request can match it on headers alone: its `listeners` include every listener of the MCP Route, `match.hosts` has an entry without `*.`, `match.path` is `exact` or `template`, and it sets no `headers`, `when`, `grpc`, `graphql` or `topic`. It uses `http` Upstreams or `composition` and carries no `ai.mcp` Policy, so dispatch never nests. Any other target is RZ-CFG-060.

These are RZ-CFG-005 as well: a body schema that `inputSchemaFrom` cannot merge, because its root is no `type: object` schema or it has a property named like a capture; and an `x-mcp-header` annotation that breaks the rules of MCP ([source](https://modelcontextprotocol.io/specification/2026-07-28/basic/transports/streamable-http)), since clients drop such a tool.

**Protocol versions.** `ai.mcp` serves MCP 2026-07-28, which has neither a handshake nor sessions ([source](https://modelcontextprotocol.io/specification/2026-07-28/changelog)), and clients of 2025-11-25 and 2025-06-18, which start with `initialize`. It answers `initialize` with the requested version when that is one of those two, else with 2025-11-25. It does not serve 2025-03-26, which needs JSON-RPC batches ([source](https://modelcontextprotocol.io/specification/2025-06-18/changelog)). It never issues an `Mcp-Session-Id`, and ignores one it receives, as it does `Last-Event-ID`.

**Checks.** They run in this order, on a body read with [strict JSON](#surface-decoder):

| Refused | Answer |
|---|---|
| `GET`, `DELETE` and any method other than `POST`: there is no server stream and no session to end | 405 |
| An `Origin` outside `allowOrigins` | 403 |
| Malformed JSON; a batch, a client response or any other body that is no single request or notification | 400, with JSON-RPC error -32700 for malformed JSON, else -32600 |
| No `MCP-Protocol-Version` header, except on `initialize` | 400, -32020 |
| A version that is not served | 400, -32022 with `data.supported` and `data.requested` |
| On 2026-07-28, a header that is missing or differs from the body: `MCP-Protocol-Version`, `Mcp-Method`, `Mcp-Name` on `tools/call`, and the `Mcp-Param-*` headers of the tool's `x-mcp-header` annotations, compared after decoding `=?base64?...?=` | 400, -32020 |
| On 2026-07-28, a `_meta` without `io.modelcontextprotocol/protocolVersion` or `io.modelcontextprotocol/clientCapabilities` ([source](https://modelcontextprotocol.io/specification/2026-07-28/basic)) | 400, -32602 |

**Messages.** Every accepted `POST` gets one JSON body with status 200, never an SSE stream, unless this table says otherwise:

| Message | Answer |
|---|---|
| `server/discover` (2026-07-28) | `supportedVersions`, `capabilities.tools` and `instructions` ([source](https://modelcontextprotocol.io/specification/2026-07-28/server/discover)) |
| `initialize` (2025 versions) | The version, `capabilities.tools.listChanged: false`, `serverInfo` and `instructions` |
| `ping` (2025 versions) | Empty result |
| `tools/list` | Every tool of the active Revision's compiled table in one page, without `nextCursor`: `name`, `description`, the input schema and any `outputSchema` |
| `tools/call` | Dispatch, below |
| Notifications | 202 with no body |
| Any other method | JSON-RPC error -32601, with 404 on 2026-07-28 |

`serverInfo` is `serverName` with the Revision's `rev-<12 hex>` as version. On 2026-07-28 every result carries `resultType: "complete"` and `serverInfo` in its `_meta`; `server/discover` and `tools/list` also carry the cache hints `ttlMs`, 60,000 (target), and `cacheScope: "private"` ([source](https://modelcontextprotocol.io/specification/2026-07-28/server/utilities/caching)). Every refusal of `ai.mcp` is `RZ-AI-002`: in `error.data.code` of a JSON-RPC error, and as a problem document for 403 and 405.

**Dispatch.** An unknown tool is JSON-RPC error -32602. Arguments that fail the tool's schema give a result with `isError: true`, which lets the model correct them ([source](https://modelcontextprotocol.io/specification/2026-07-28/server/tools)). Otherwise `ai.mcp` builds an internal request: the tool's method, the first `match.hosts` entry without `*.` as host, and the Route's path with template captures filled from same-named arguments, percent-encoded. For `GET`, `HEAD` and `DELETE` the remaining arguments become query parameters in OpenAPI's default `form` style, an array as one parameter per element ([source](https://spec.openapis.org/oas/v3.1.1.html#style-values)); a nested object has no such form and gives `isError`. For any other method they become a JSON body.

The internal request copies only `Authorization`, the target Route's `auth.api-key` `header`, `traceparent`, the client address and the connection's verified client certificate. The target Route's auth Policies thus authenticate the same caller, and a tool never grants what that Route would refuse them. It crosses no listener or network, takes an in-flight unit of its own, and ends at the earlier of both Routes' `timeout` ([Upstream layer](03-data-plane.md#upstream-layer)).

The Router matches the internal request on headers like any request, so its Route is fixed before `onRequestHeaders` (pack section 4) and the MCP Route never re-routes. A request that would match another Route than the tool's is not run, and the call gives `isError`. The target Route's whole Filter Chain runs: Gateway and Route Policies (auth, authz, Rate Limits, Quotas), Upstream Policies and its own access-log record and child span. A `ratelimit` on both Routes counts one call twice, by design.

The target's response is a gate within `maxResponseBodyBytes`. A 2xx response becomes a result whose `content` is one text part holding the body, plus `structuredContent` when the tool has an `outputSchema`. Any other status, including the target Route's 401, 403 or 429 and its `RZ-*` code, becomes a result with `isError: true` carrying status and body, so the model sees the refusal. A body that is too large, is not UTF-8 or does not conform to the `outputSchema` is `isError` with 502. A client disconnect cancels the internal request.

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

**Sessions and affinity.** The MCP Server is stateless, so any Node answers any message and no affinity applies. During a Rollout, consecutive messages may reach Nodes on different Revisions, so `tools/list` may come from either, and a `tools/call` naming a tool the serving Revision lacks gets -32602. Behind the MCP gateway, sessions belong to the proxied server, and only servers of versions before 2026-07-28 have them. For those, `ring-hash` on `consumer.name` keeps a Consumer's sessions on one Endpoint while Endpoints are stable. A session moved by an Endpoint change gets that server's 404, on which the MCP client starts a new session, so no State Store session map is needed.

## AI observability

Telemetry is OpenTelemetry-first ([ADR-0018](../adr/0018-telemetry-opentelemetry-prometheus-exporter.md)); each attempt is a `ruralz.upstream.<name>` span with `gen_ai.provider.name` and `gen_ai.usage.*` attributes ([source](https://github.com/open-telemetry/semantic-conventions-genai/blob/main/docs/gen-ai/gen-ai-spans.md)); the server span carries the virtual model and fallback chain; content attributes such as `gen_ai.input.messages` are off by default. They have no tagged release ([source](https://github.com/open-telemetry/semantic-conventions-genai)), so each release pins a commit (OQ-ai-llm-gateway-11) and `ruralz_ai_*` metrics are the stable contract.

[Observability](10-observability.md#ai-metrics) owns AI metric names, types, labels and label values; model labels are `aimodel`, `provider` and `model`.

The access log adds Consumer, candidate chain, per-attempt usage and cost, and cache and guardrail results, never prompt or completion text.

### RZ-AI error codes

| Code | Meaning | Status or signal |
|---|---|---|
| RZ-AI-001 | `model` is not an `AIModel` in the Upstream's `ai.models` | 404 |
| RZ-AI-002 | Invalid, ambiguous or untranslatable body; disallowed operation, parameter, field, part or server tool; a message or header `ai.mcp` refuses | 400; for `ai.mcp`, the status [MCP Server](#mcp-server) gives the refusal |
| RZ-AI-003 | Estimated input exceeds `limits.maxInputTokens` | 400 |
| RZ-AI-004 | No eligible candidate before any attempt | 503 |
| RZ-AI-005 | Provider Fallback exhausted, or `limits.maxAttempts` reached | 503 when every failure was a rate limit, else 502 |
| RZ-AI-006 | Token Budget cannot cover the reservation | 429 with `retry-after` |
| RZ-AI-007 | Consumer missing or lacks the named token quota | 403 |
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

Provider credentials exist only under `AIProvider` `credentials`: an `apiKey` given as a `secretRef`, or, for `bedrock`, `sigv4`. They never appear in a Revision, `/config/dump` or a log, and rotate without a Rollout. The Node attaches them at the transport after the last `onUpstreamRequest` Filter, so no Filter, Plugin, CEL expression, `/tap`, log or span sees them. A Policy on an `ai` Upstream that reads or sets a credential header (`authorization`, `x-api-key`, `x-goog-api-key`, `x-amz-*`), or any `auth.upstream-*` Policy there, is RZ-CFG-057.

**Bedrock.** A Bedrock API key is a bearer token governed by `bedrock:CallWithBearerToken` ([source](https://docs.aws.amazon.com/bedrock/latest/userguide/api-keys.html)). `credentials.sigv4` instead signs each attempt, its body included, with AWS Signature Version 4 for the service `bedrock`, through the signer and the transport-time hook of `auth.upstream-sigv4` ([Upstream authentication](08-security-and-identity.md#upstream-authentication)). Credentials the Node cannot obtain are a provider credential failure, so the next candidate is tried. The field sits on the provider rather than on the Upstream, so one `AIModel` can fall back between AWS Regions and accounts. OAuth2 credentials, such as the access tokens Vertex AI accepts, are OQ-ai-llm-gateway-21.

Per [Trust boundaries](01-system-overview.md#trust-boundaries), on TB-3 every `AIProvider` `baseUrl`, `ollama` included, MUST use TLS, and one that is not `https` is RZ-CFG-058. Semantic Cache entries may hold personal data, so TB-4 needs TLS and authentication on whichever connection holds them. TB-12 carries no prompt content, and `ruralz dev tap` SHOULD show AI bodies only as sizes and token counts.

**Shared provider accounts.** Consumers behind one `AIProvider` share its prompt cache and resources, so cached-token counts, time to first token and `cachedContents` IDs can leak across them (T13). Until OQ-ai-llm-gateway-19 closes, isolated tenants use separate accounts, and per-call server tools are `RZ-AI-002` on budgeted Routes.

### Data residency routing

`AIProvider.spec.region` records where a provider processes data, and `AIModel.spec.allowedRegions` lists the Regions that may process a model's data. Two checks use the list:

| Checked against `allowedRegions` | When | Outcome |
|---|---|---|
| The `region` of every candidate, and of every embedding and moderation provider a Route's Policies call for the model | Validation | A provider without a `region`, or with one outside the list, is RZ-CFG-059 |
| The Node's own Region, its `RURALZ_REGION` | At runtime, in the surface decoder, before anything is reserved, cached or forwarded | A Node with no Region, or one outside the list, answers 403 `RZ-AI-015` |

Names are the operator's own and are compared byte for byte, so a model served by Nodes in `eu-central-1` through a provider marked `eu` lists both. Without `allowedRegions` neither check runs.

**Candidate terms.** Candidate `when` expressions over Consumer tags route by residency inside one model; Provider Fallback never reaches a candidate whose `when` is false, so the request fails with `RZ-AI-004`, or `RZ-AI-005` after a failed attempt, rather than leave its Region, and a null-Consumer guard fails anonymous requests closed. As [Security and identity](08-security-and-identity.md#compliance) requires (T21), residency terms MUST read only Consumer tags, Tier and `route`, never `request`, `auth.claims` or `ai`, which may only narrow them with `&&`; `ruralz bundle audit` reports violations. Such a model has candidates in several Regions, so `allowedRegions` cannot tell its classes apart, and only the audit covers it. Strict residency therefore uses one model per class, each with its own `allowedRegions`, as `support-chat-eu` below does.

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
| OQ-ai-llm-gateway-1 | How is a client cap above `limits.maxOutputTokens` handled? | (a) Clamp C (proposed); (b) reject with 400; (c) accept, as pack 8.9 reads literally | ai-llm-gateway | No |
| OQ-ai-llm-gateway-6 | Should `pricing` gain cache-write and server-tool prices, and `cache.prompt.mode` default to `passthrough`? | (a) Both (proposed); (b) default only; (c) neither | configuration-model | No |
| OQ-ai-llm-gateway-7 | How are shared or currency budgets expressed? | (a) CEL `key` and limit on `ai.token-budget`; (b) quota `unit: currency`; (c) both | ai-llm-gateway | No |
| OQ-ai-llm-gateway-8 | Should CEL gain `ai` in `Policy.spec.when` and `region` in candidate `when`? | (a) Both; (b) `ai` only; (c) neither, use separate Routes | configuration-model | No |
| OQ-ai-llm-gateway-11 | Which `semantic-conventions-genai` commit does each release pin, and may content be captured? | (a) Pin, never capture; (b) pin, opt-in field; (c) `ruralz_ai_*` only | observability | No |
| OQ-ai-llm-gateway-13 | What data source does `ruralz ai cost` read? | (a) Access-log usage records; (b) metrics; (c) Ruralz Control aggregation | cli-and-api-surface | No |
| OQ-ai-llm-gateway-14 | Should content-policy fallback, client provider keys, or organization, project and beta headers be opt-ins? | (a) None (current); (b) fallback and beta headers; (c) all | security-and-identity | No |
| OQ-ai-llm-gateway-19 | How are provider caches, resources and per-call server tools isolated per Consumer on a shared account? | (a) Separate accounts, server tools rejected on budgeted Routes (current); (b) a Consumer-derived `prompt_cache_key`, foreign resource IDs rejected; (c) cached-token counts hidden | security-and-identity | No |
| OQ-ai-llm-gateway-21 | Should `AIProvider` take OAuth2 credentials, such as the Google Cloud access tokens Vertex AI accepts ([source](https://docs.cloud.google.com/gemini/platform/machine-learning/authentication))? | (a) `credentials.oauth2` with the fields of `auth.upstream-oauth2` (proposed); (b) (a) plus Google workload identity; (c) neither, API keys only | security-and-identity | No |
| OQ-ai-llm-gateway-22 | What caps bound one principal's Semantic Cache entries, whose keys share one State Store shard? | (a) 20,000 entries and 128 MiB (target), fixed (proposed); (b) fields on `cache.semantic`; (c) the partition cap only | ai-llm-gateway | No |
