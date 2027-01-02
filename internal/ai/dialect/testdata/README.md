# Fixtures of the AI dialects

Every fixture is written by hand from the documentation of its provider. None is a recording of a real account, and every name, ID and signature in them is made up.

## requests

`<name>.json` holds every field and every part that the provider documents for one operation, with unusual spacing, escapes and an order of its own. A field that the Node refuses whatever its value is there as `null`. The tests write these beside it with `go test ./internal/ai/dialect -update`:

| File | Content |
|---|---|
| `<name>.decoded.txt` | What the decoder takes from the request |
| `<name>.classes.txt` | Where a text lands in every field, documented or not (`docs/architecture/06-ai-llm-gateway.md` "Uninspected input") |
| `<name>.edited.json` | The request after every edit of `docs/architecture/06-ai-llm-gateway.md` "Native passthrough" at once |
| `<name>.redacted.json` | The request after a guardrail redacted some words |

| Fixtures | Source |
|---|---|
| `openai-chat`, `openai-embeddings`, `openai-responses`, `facade-*` | <https://github.com/openai/openai-python/tree/main/src/openai/types>, <https://developers.openai.com/api/docs/guides/prompt-caching> |
| `anthropic-messages` | <https://github.com/anthropics/anthropic-sdk-python/tree/main/src/anthropic/types>, <https://platform.claude.com/docs/en/api/messages/create> |
| `gemini-generate`, `gemini-embed` | <https://github.com/googleapis/googleapis/tree/master/google/ai/generativelanguage/v1beta>, <https://ai.google.dev/api/generate-content>, <https://ai.google.dev/api/embeddings>, <https://docs.cloud.google.com/vertex-ai/generative-ai/docs/reference/rest/v1/Content>, <https://docs.cloud.google.com/gemini-enterprise-agent-platform/reference/rest/Shared.Types/GeminiExample>, <https://github.com/googleapis/python-genai/blob/main/google/genai/types.py> |
| `bedrock-converse` | <https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_Converse.html> |
| `bedrock-invoke` | <https://docs.aws.amazon.com/bedrock/latest/userguide/model-parameters-anthropic-claude-messages-request-response.html>, <https://docs.aws.amazon.com/bedrock/latest/userguide/guardrails-tagging.html>, <https://platform.claude.com/docs/en/build-with-claude/claude-on-amazon-bedrock-legacy> |
| `mistral-chat`, `mistral-embeddings` | <https://docs.mistral.ai/openapi.yaml> |
| `ollama-chat`, `ollama-embed` | <https://docs.ollama.com/api/chat>, <https://docs.ollama.com/api/embed>, <https://github.com/ollama/ollama/blob/main/api/types.go> |

## answers

`<name>.<ext>` is one answer of a provider as the bytes that arrive, and its extension says how it splits into frames:

| Extension | Form |
|---|---|
| `.json` | One JSON document |
| `.sse` | Server-sent events |
| `.ndjson` | One JSON document per line, as Ollama streams |
| `.array` | One JSON array, as Gemini streams without `alt=sse` |
| `.events` | An AWS event stream as lines of text, which the tests turn into messages with their checksums: `event <event type> <payload>`, `exception <exception type> <payload>` or `error <error code> <error message>`. A chunk of InvokeModel is `chunk <padding> <event>` with the event that is in it, and has `-` where it has no padding |

| File | Content |
|---|---|
| `<name>.<ext>.out.txt` | What a `Reader` says of each frame: whether it commits, what it adds, its stored IDs, and at the end how the answer ended and what it used |
| `<name>.redacted.<ext>` | The answer after a guardrail redacted some words |

| Fixtures | Source |
|---|---|
| `openai-chat*` | <https://github.com/openai/openai-python/tree/main/src/openai/types/chat>, <https://developers.openai.com/api/docs/guides/prompt-caching> |
| `openai-responses*` | <https://github.com/openai/openai-python/tree/main/src/openai/types/responses>, <https://developers.openai.com/api/docs/guides/tools-web-search> |
| `openai-embeddings` | <https://github.com/openai/openai-python/blob/main/src/openai/types/create_embedding_response.py> |
| `anthropic-messages*` | <https://github.com/anthropics/anthropic-sdk-python/tree/main/src/anthropic/types>, <https://platform.claude.com/docs/en/build-with-claude/streaming>, <https://platform.claude.com/docs/en/build-with-claude/handling-stop-reasons>, <https://platform.claude.com/docs/en/api/errors> |
| `gemini-*` | <https://github.com/googleapis/googleapis/tree/master/google/ai/generativelanguage/v1beta>, <https://ai.google.dev/api/generate-content>, <https://ai.google.dev/api/embeddings>, <https://aistudio.google.com/docs/api-errors>, <https://docs.cloud.google.com/vertex-ai/generative-ai/docs/multimodal/function-calling> |
| `bedrock-converse*` | <https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_Converse.html>, <https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_ConverseStream.html>, <https://docs.aws.amazon.com/bedrock/latest/userguide/guardrails-use-converse-api.html> |
| `bedrock-invoke*` | <https://docs.aws.amazon.com/bedrock/latest/userguide/model-parameters-anthropic-claude-messages-request-response.html>, <https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_ResponseStream.html>, <https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_PayloadPart.html>, <https://docs.aws.amazon.com/bedrock/latest/userguide/guardrails-test.html>, <https://github.com/anthropics/anthropic-sdk-python/tree/main/src/anthropic/_cloud_clients/bedrock>, <https://platform.claude.com/docs/en/build-with-claude/streaming> |
| `mistral-*` | <https://docs.mistral.ai/openapi.yaml> |
| `ollama-chat*`, `ollama-embed` | <https://docs.ollama.com/api/chat>, <https://docs.ollama.com/api/embed>, <https://github.com/ollama/ollama/blob/main/api/types.go> |
| `ollama-facade-chat*` | <https://docs.ollama.com/api/openai-compatibility>, <https://github.com/ollama/ollama/blob/main/openai/openai.go> |

## assembled and replayed

What the Semantic Cache keeps of an answer and gives for it. The tests write both with `go test ./internal/ai/dialect -update` from the generated answers of `answers`:

| File | Content |
|---|---|
| `assembled/<name>.<ext>.txt` | The one document that an `Assembly` makes of the answer, or why it makes none |
| `replayed/<name>.<ext>.txt` | The stream that `Format.Replay` makes of that document, or why it has none; an AWS event stream is written as lines of text, as above. An answer that makes no document has no such file |

## facade

What `Request.Call` and the `Translator` make of the requests and the answers of the façade in each dialect. The tests write all but the requests `<name>.json` with `go test ./internal/ai/dialect -update`:

| File | Content |
|---|---|
| `matrix.txt`, `responses.txt` | One request of Chat Completions, or of Responses, for each field, each kind of content and each value that the dialects treat apart. The plain request stands first, for the others only what they add to it or take from it, and a refusal with its field where the dialect has no way to say it. `responses.txt` also has what the answer repeats of each request |
| `stored.txt` | Input that a provider has stored or would have to fetch, in every spelling of its URL, with its class of uninspected input and what each dialect gets of it |
| `embeddings.txt` | Requests for embeddings, as path and body |
| `<name>.calls.txt` | The whole call of every dialect for the request `<name>.json`: method, path, header fields and body |
| `answers/<name>.<ext>.txt` | What the client gets for the answer `answers/<name>.<ext>`: for each frame the events, whether they commit and what the model wrote, and at the end how the answer ended and what it used. A document is translated as one and as a stream |
| `responses/<name>.<ext>.txt` | The same for a client of Responses that asks for the reasoning of the model |

| Dialect | Source |
|---|---|
| `openai` | <https://github.com/openai/openai-python/tree/main/src/openai/types/chat>, <https://github.com/openai/openai-python/tree/main/src/openai/types/responses>, <https://developers.openai.com/api/docs/guides/reasoning>, <https://github.com/openai/openai-python/blob/main/src/openai/types/embedding_create_params.py> |
| `anthropic` | <https://platform.claude.com/docs/en/api/messages/create>, <https://platform.claude.com/docs/en/api/openai-sdk>, <https://platform.claude.com/docs/en/build-with-claude/handling-stop-reasons>, <https://platform.claude.com/docs/en/build-with-claude/thinking/reference/configuration>, <https://platform.claude.com/docs/en/build-with-claude/thinking/reference/blocks>, <https://platform.claude.com/docs/en/build-with-claude/preserved-thinking/prefix-checks> |
| `gemini` | <https://ai.google.dev/api/generate-content>, <https://ai.google.dev/api/embeddings>, <https://aistudio.google.com/docs/openai>, <https://aistudio.google.com/docs/function-calling>, <https://aistudio.google.com/docs/thinking>, <https://aistudio.google.com/docs/thought-signatures>, <https://aistudio.google.com/docs/file-input-methods> |
| `bedrock` | <https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_Converse.html>, <https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_ConverseStreamOutput.html>, <https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_DocumentBlock.html>, <https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_ToolResultContentBlock.html>, <https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_ReasoningTextBlock.html>, <https://docs.aws.amazon.com/bedrock/latest/userguide/claude-messages-extended-thinking.html>, <https://docs.aws.amazon.com/bedrock/latest/userguide/prompt-caching.html> |
| `mistral` | <https://docs.mistral.ai/openapi.yaml>, <https://github.com/mistralai/mistral-common/blob/main/src/mistral_common/protocol/instruct/validator.py> |
| `ollama` | <https://docs.ollama.com/api/openai-compatibility>, <https://github.com/ollama/ollama/blob/main/openai/openai.go> |
