---
id: ADR-0014
title: "AI API surface: OpenAI-compatible facade plus native passthrough, provider usage authoritative"
status: accepted
---

# ADR-0014: AI API surface: OpenAI-compatible facade plus native passthrough, provider usage authoritative

## Context and problem statement

Differentiator (2), the AI/LLM gateway, runs inside Ruralz Gateway: an `Upstream` with `protocol: ai` lists client-nameable `AIModel` resources in `ai.models` and picks the client surface with `ai.surface` (`openai` or `native`); each `AIModel` maps to `AIProvider` candidates of `dialect` `openai`, `anthropic`, `gemini`, `bedrock`, `mistral` or `ollama` ([Configuration model](../architecture/02-configuration-model.md#upstream)). AI traffic is Planned (M3: AI gateway).

Two questions need one answer: which wire format clients speak, and which token count is authoritative for Token Budgets, cost and exports. A proxy that rebuilds requests from typed schemas can drop Prompt Cache markers such as Anthropic `cache_control` that its types omit, and no local tokenizer matches every provider: `tiktoken-go/tokenizer` embeds OpenAI encodings only ([source](https://pkg.go.dev/github.com/tiktoken-go/tokenizer)), and Anthropic publishes no tokenizer ([source](https://platform.claude.com/docs/en/build-with-claude/token-counting)).

## Decision drivers

- **P8, AI traffic is API traffic**: the same Routes, Policies, Consumers and State Store govern AI calls ([Principles](../vision/01-vision-and-positioning.md#principles)).
- **Prompt Cache fidelity**: unless `cache.prompt.mode: disabled`, native requests keep every cache marker in 100% of conformance cases (target; SM-11).
- **Budget safety**: reservation, streaming guard and settlement follow [pack 8.9](../_meta/foundation-pack.md#89-token-budgets-adr-0014); overshoot is at most the sum of concurrent input-estimate errors plus (attempts - 1) x R per concurrent request, plus hidden reasoning above C on `gemini`, plus what a charged Semantic Cache hit costs above R (hypothesis; SM-10), as [Settlement](../architecture/06-ai-llm-gateway.md#settlement) states.
- **P3, no control-plane or peer dependency on the request path**: one blocking State Store call per Policy before commit, none in `onChunk`; any other remote call is declared on its Policy.
- **Client portability**: SDKs written for OpenAI Chat Completions reach every dialect.
- **P1 and P2, everything is free and the gateway stands alone**: prices ship in `AIProvider.spec.pricing`; no Revington service or entitlement supplies prices or counts.
- **Bounded work**: gateway-added time to first token of 1 ms or less at p99 for bodies up to 16 KiB, excluding State Store, embedding, provider and estimator time (target).

## Considered options

1. **OpenAI-compatible façade plus native passthrough, provider usage authoritative**: both surfaces, chosen per Upstream by `ai.surface`, with billing from the usage each provider returns.
2. **OpenAI-compatible façade only**: one translated surface, the OpenAI Chat Completions format, for every dialect.
3. **Native passthrough only**: vendor APIs forwarded unchanged, with no translation layer.
4. **Gateway tokenizer counts as the billing source**: Token Budgets and cost read local counts; Anthropic offers only a count endpoint ([source](https://platform.claude.com/docs/en/build-with-claude/token-counting)).
5. **Post-response charging without reservation**: admission checks usage already charged, then charges provider-returned usage after the response, so a request's cost is reflected only from the next request on.

## Decision outcome

Chosen option: "OpenAI-compatible façade plus native passthrough, provider usage authoritative", because only it keeps Prompt Cache markers intact for native clients while giving OpenAI-SDK clients one surface across dialects, and only provider usage matches what providers bill. This matches the foundation pack section 7 AI surface row: tokenizer counts serve only pre-admission estimates and the streaming guard; Token Budgets reserve and settle per section 8.9. The [AI/LLM gateway](../architecture/06-ai-llm-gateway.md#unified-api) owns the mechanism:

| Concern | Rule | Planned |
|---|---|---|
| Surface decoder | At the start of `onRequestBody`, before any `onRequestBody` Policy, after the `onRequestHeaders` Policies: strict JSON (invalid UTF-8 or repeated members are `RZ-AI-002`), `model` resolved in `ai.models` (`RZ-AI-001`), the Node's Region checked against `allowedRegions` (`RZ-AI-015`), C computed, E only when a reader needs it. It runs before `onRoute` picks an entry of `upstreams`, so an `ai` Upstream is the only entry of that list (RZ-CFG-005); a `composition` step decodes the body it sends, and its response is buffered, never streamed ([Several models in one Route](../architecture/06-ai-llm-gateway.md#several-models-in-one-route)) | Planned (M3: AI gateway) |
| `surface: openai` | Chat Completions, streamed or not, embeddings and the model list, translated to each candidate's dialect and back to OpenAI chunks ending `data: [DONE]`; an inexpressible feature is `RZ-AI-002`; Responses API Planned (M4) | Planned (M3: AI gateway) |
| `surface: native` | Only the operations in [Native APIs, caps and events](../architecture/06-ai-llm-gateway.md#native-apis-caps-and-events), including Anthropic Messages, Gemini and Bedrock Converse; bytes edited in place, never re-serialized from a typed schema; all candidates share one dialect (RZ-CFG-055); Bedrock InvokeModel Planned (M4) | Planned (M3: AI gateway) |
| Native request edits | Only: rewrite `model` or the model path segment; write C into the cap field and remove the others; set `stream_options.include_usage` on streamed Chat Completions of `openai`; keep only allowlisted headers and query parameters before credentials attach, beta headers with the values of `allowedBetas`; redact in place for `ai.guardrail`; remove cache markers under `cache.prompt.mode: disabled`; on Routes with an auth-class Policy, write `prompt_cache_key` and check, remove and add the tags of stored IDs ([Shared provider accounts](../architecture/06-ai-llm-gateway.md#shared-provider-accounts)) | Planned (M3: AI gateway) |
| Usage | Provider-reported usage, read per attempt keeping each field's latest value, since Anthropic `message_delta.usage` is cumulative ([source](https://platform.claude.com/docs/en/build-with-claude/streaming)), is authoritative for settlement, cost and every export | Planned (M3: AI gateway) |
| Tokenizer | `tiktoken-go/tokenizer` computes E (the `o200k_base` count times the candidates' largest `tokenEstimate` ratio, which `ruralz ai calibrate` measures) and the `onChunk` guard count; never billed; no count call on the request path | Planned (M3: AI gateway) |
| Token Budget | C is the smaller of the client cap and `limits.maxOutputTokens`; R = E + C, or its cost at the dearest candidate's prices for a budget in currency, reserved in one atomic State Store call only if the budget covers all of R (`RZ-AI-006`), for a Consumer quota or for any key with `config.limits`; the guard ends the stream once the count passes C by more than 10% (target) (`RZ-AI-008`); `onLog` charges usage, or its cost, summed over attempts, R or the larger partial usage for an attempt that reached the provider and lost its final usage (degraded-state metric), and nothing for an error status or a request without an attempt, and releases the rest; budgeted Routes allow `limits.maxAttempts` attempts, default 2 (target), then fail with `RZ-AI-005` | Planned (M3: AI gateway) |
| Credentials | `AIProvider` `credentials`: `apiKey` through `secretRef`, `sigv4` for `bedrock`, or `oauth2` for every other dialect, attached at the transport after the last `onUpstreamRequest` Filter; no Policy on an `ai` Upstream sets a credential (RZ-CFG-057) | Planned (M3: AI gateway) |

*Figure 1: one request through the chosen surface and accounting; dashed edges are asynchronous.*

```mermaid
flowchart LR
    cl["Client SDK"]
    dec["Surface decoder: strict JSON, AIModel, Region, E and C"]
    tok["tiktoken-go/tokenizer: estimates only"]
    tb["ai.token-budget: reserve R = E + C"]
    ss["State Store"]
    fa["surface openai: translate per dialect"]
    na["surface native: in-place byte edits"]
    prov["AIProvider"]
    ux["Usage extractor per attempt"]
    sg["onChunk streaming guard: local count, ends past C plus its tolerance"]
    st["onLog settlement: provider usage, else R or the larger partial usage"]
    cl --> dec --> tb --> fa --> prov
    tb --> na --> prov
    dec --> tok
    tb -->|"one atomic call"| ss
    prov --> ux --> sg --> cl
    ux --> st
    st -.->|"charge and release"| ss
```

### Consequences

- Good, because native passthrough cannot drop a field it never parses into a type, so cache markers and new provider fields survive.
- Good, because OpenAI-SDK clients fall back across dialects on the façade without code changes.
- Good, because budgets and cost use billed fields; cost records carry the Revision digest and `pricing.version`, so re-pricing needs no Revington service (P1, P2).
- Good, because the local guard keeps State Store calls out of `onChunk` (pack 8.7).
- Bad, because two surfaces double the fixtures: every native API needs cap, commit-event and usage cases, and the façade drops cache markers for `openai`, `mistral`, `gemini` and `ollama`, counted by `ruralz_ai_cache_markers_dropped_total` (name owned by [Observability](../architecture/10-observability.md)).
- Bad, because Provider Fallback behind `surface: native` stays within one dialect.
- Bad, because non-OpenAI estimates are corrected guesses: Claude Opus 4.7 and later produce about 30% more tokens for the same text ([source](https://platform.claude.com/docs/en/build-with-claude/token-counting)), so E and the guard drift until an operator calibrates `tokenEstimate`, and an overestimate beyond the guard's tolerance can end streams with `RZ-AI-008` below the provider cap.
- Bad, because OpenAI omits the usage chunk on interrupted streams ([source](https://github.com/openai/openai-python/blob/main/src/openai/types/chat/chat_completion_stream_options_param.py)), and such streams are charged R, or their partial usage when that is larger.
- Bad, because non-streamed façade responses are buffered, and one beyond `maxResponseBodyBytes` fails with 502 `RZ-AI-013`.
- Bad, because hidden reasoning is never streamed, so only the provider's cap bounds it.

### Confirmation

- **Protocol conformance suite**, Planned (M3: AI gateway): AI dialect fixtures verify Prompt Cache marker preservation in 100% of cases (target; SM-11) and show that C, `include_usage` and only allowlisted headers reach the provider ([Conformance suites](../engineering/03-testing-and-quality-strategy.md#conformance-suites)).
- **Token Budget property test**, Planned (M3: AI gateway): reservation, per-attempt settlement and the overshoot bound hold, on SM-10's scenario among others ([Required properties](../engineering/03-testing-and-quality-strategy.md#required-properties)).
- **AI provider mock cases**, Planned (M3: AI gateway): when a stream from the [AI provider mock](../engineering/03-testing-and-quality-strategy.md#ai-provider-mock) ends before its usage chunk, settlement MUST charge R, or the partial usage when that is larger, and emit the degraded-state metric.
- **Fuzzing**, Planned (M3: AI gateway): per-dialect stream parsers extract the fixture's final usage or report it missing ([Fuzzing](../engineering/03-testing-and-quality-strategy.md#fuzzing)).
- **Validation**: `ruralz bundle validate` rejects a Token-Budgeted `AIModel` without `limits.maxOutputTokens` (RZ-CFG-034, stage K, [Error codes](../architecture/02-configuration-model.md#error-codes)), before the AI gateway ships, so Bundles written for M3 validate the same way in every release; the configuration conformance suite holds its negative fixture.
- **Amendment trigger**: a pull request that bills, budgets or exports token counts from anything but provider usage, or re-serializes a native body, MUST amend this ADR.

## Pros and cons of the options

### OpenAI-compatible façade plus native passthrough, provider usage authoritative

- Good, because each client picks portability or fidelity per Route.
- Bad, because the gateway maintains a translator and an in-place editor per dialect.

### OpenAI-compatible façade only

- Good, because one decoder and one fixture set cover every client.
- Bad, because rebuilding from typed parameters drops `cache_control` markers the types omit, and translation loses provider features such as Bedrock `guardrailConfig` ([source](https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_ConverseStream.html)).

### Native passthrough only

- Good, because every provider feature and marker passes unchanged.
- Bad, because clients must speak each vendor's API, so Provider Fallback across dialects is impossible.

### Gateway tokenizer counts as the billing source

- Good, because counts exist even when a stream loses its usage chunk.
- Bad, because local counts disagree with invoices: the tokenizer has only OpenAI encodings ([source](https://pkg.go.dev/github.com/tiktoken-go/tokenizer)), and Ollama calls its own Anthropic-API counts "approximations" ([source](https://docs.ollama.com/api/anthropic-compatibility)).

### Post-response charging without reservation

- Good, because it needs no estimate at admission.
- Bad, because every concurrent stream admitted before settlement can overshoot the budget by its full output, which the reservation of R bounds per attempt.

## More information

- Owning document: [AI/LLM gateway](../architecture/06-ai-llm-gateway.md); tokenizer: [Tech stack and libraries](../engineering/01-tech-stack-and-libraries.md#library-catalog).
- Related decisions: [ADR-0008](0008-rate-limiting-local-bucket-and-gcra.md) (request-rate limits in `onRequestHeaders`), [ADR-0018](0018-telemetry-opentelemetry-prometheus-exporter.md) (`gen_ai` telemetry) and [ADR-0019](0019-expressions-authorization-comprehension-stop.md) (candidate `when` expressions).
- `ai.token-budget` defaults to `failureMode: closed` (pack section 10).
