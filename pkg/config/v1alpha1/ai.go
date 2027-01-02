// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

// AIDialect is the wire dialect of an LLM provider.
type AIDialect string

// AI dialects.
const (
	// AIDialectOpenAI is the OpenAI API.
	AIDialectOpenAI AIDialect = "openai"
	// AIDialectAnthropic is the Anthropic API.
	AIDialectAnthropic AIDialect = "anthropic"
	// AIDialectGemini is the Gemini API.
	AIDialectGemini AIDialect = "gemini"
	// AIDialectBedrock is Amazon Bedrock.
	AIDialectBedrock AIDialect = "bedrock"
	// AIDialectMistral is the Mistral API.
	AIDialectMistral AIDialect = "mistral"
	// AIDialectOllama is Ollama; baseUrl is required and credentials are optional.
	AIDialectOllama AIDialect = "ollama"
)

// AIProviderSpec is the spec of an AIProvider.
// +ruralz:requiredIf=baseUrl,dialect=ollama
// +ruralz:requiredIf=credentials,dialect=openai
// +ruralz:requiredIf=credentials,dialect=anthropic
// +ruralz:requiredIf=credentials,dialect=gemini
// +ruralz:requiredIf=credentials,dialect=bedrock
// +ruralz:requiredIf=credentials,dialect=mistral
type AIProviderSpec struct {
	// Dialect is the provider's wire dialect.
	// +ruralz:required
	Dialect AIDialect `json:"dialect"`
	// BaseURL overrides the dialect's default base URL; required for ollama. It is where credentials.apiKey is sent; it MUST be an https URL without user information, query and fragment (RZ-CFG-058).
	// +ruralz:impact=ai,security
	BaseURL string `json:"baseUrl,omitempty"`
	// Credentials authenticate to the provider; required except for ollama.
	// +ruralz:impact=ai,security
	Credentials *AICredentials `json:"credentials,omitempty"`
	// Region is where the provider processes data, which data residency routing compares with AIModel allowedRegions.
	Region string `json:"region,omitempty"`
	// AllowedBetas are the beta values a client may send behind ai.surface native, in the header anthropic-beta or OpenAI-Beta or in the anthropic_beta of a Converse or InvokeModel body; the Node removes any other. Dialects anthropic, openai and bedrock only.
	// +ruralz:list=set
	// +ruralz:impact=ai,security
	// +ruralz:since=2
	AllowedBetas []string `json:"allowedBetas,omitempty"`
	// TokenEstimate scales the Node's local token estimates to the provider's tokenizer; it never changes a charge.
	// +ruralz:impact=ai
	// +ruralz:since=2
	TokenEstimate *TokenEstimate `json:"tokenEstimate,omitempty"`
	// Pricing converts provider-reported usage to currency for cost attribution.
	Pricing *Pricing `json:"pricing,omitempty"`
}

// AICredentials authenticate to an LLM provider by exactly one of an API
// key, AWS Signature Version 4 and OAuth2.
// +ruralz:exactlyOneOf=apiKey,sigv4,oauth2
type AICredentials struct {
	// APIKey is the provider API key.
	// +ruralz:secret
	// +ruralz:impact=security
	APIKey *SecretValue `json:"apiKey,omitempty"`
	// SigV4 signs each attempt, its body included, with AWS Signature Version 4 for the service bedrock; dialect bedrock only.
	// +ruralz:impact=security
	// +ruralz:since=2
	SigV4 *AISigV4 `json:"sigv4,omitempty"`
	// OAuth2 sends an access token as Authorization: Bearer, obtained under the config fields and rules of auth.upstream-oauth2; every dialect but bedrock.
	// +ruralz:impact=security
	// +ruralz:since=2
	OAuth2 *AuthUpstreamOAuth2Config `json:"oauth2,omitempty"`
}

// AISigV4 is the AWS credential source that signs the attempts of a bedrock
// AIProvider, or the sign-in of a Node to Amazon MSK. Each source takes only
// its own fields and has the ones it
// requires, as config.credentials of auth.upstream-sigv4 does; any other
// combination is RZ-CFG-005.
// +ruralz:requiredIf=accessKeyId,source=static
// +ruralz:requiredIf=secretAccessKey,source=static
// +ruralz:requiredIf=roleArn,source=web-identity
type AISigV4 struct {
	// Region is the AWS Region the Node signs for.
	// +ruralz:required
	// +ruralz:since=2
	Region string `json:"region"`
	// Source is the source of the credentials the Node signs with: static keys, web-identity at AWS STS or the instance's credentials from IMDSv2, which works only where RURALZ_FETCH_ALLOW holds its link-local address.
	// +ruralz:required
	// +ruralz:impact=security
	// +ruralz:since=2
	Source SigV4Credentials `json:"source"`
	// RoleARN is the role web-identity assumes at AWS STS; with web-identity only, and required there.
	// +ruralz:minLength=1
	// +ruralz:impact=security
	// +ruralz:since=2
	RoleARN string `json:"roleArn,omitempty"`
	// WebIdentityTokenFile is the projected token web-identity reads before each exchange; absent, the EKS path /var/run/secrets/eks.amazonaws.com/serviceaccount/token. With web-identity only.
	// +ruralz:minLength=1
	// +ruralz:since=2
	WebIdentityTokenFile string `json:"webIdentityTokenFile,omitempty"`
	// AccessKeyID is the access key ID of static keys; with static only, and required there.
	// +ruralz:minLength=1
	// +ruralz:since=2
	AccessKeyID string `json:"accessKeyId,omitempty"`
	// SecretAccessKey is the secret access key of static keys, which never leaves the Node; with static only, and required there.
	// +ruralz:secret
	// +ruralz:impact=security
	// +ruralz:since=2
	SecretAccessKey *SecretValue `json:"secretAccessKey,omitempty"`
	// SessionToken is the session token of temporary static keys, sent only to the provider; optional, with static only.
	// +ruralz:secret
	// +ruralz:impact=security
	// +ruralz:since=2
	SessionToken *SecretValue `json:"sessionToken,omitempty"`
}

// TokenEstimate scales the Node's local token estimates to a provider's
// tokenizer.
type TokenEstimate struct {
	// Ratio multiplies every local estimate for the provider; a decimal string above zero.
	// +ruralz:default="1.0"
	// +ruralz:since=2
	Ratio *Decimal `json:"ratio,omitempty"`
	// Models are the ratios of single models, each of which wins over ratio.
	// +ruralz:list=map,key=model
	// +ruralz:since=2
	Models []ModelTokenEstimate `json:"models,omitempty"`
}

// ModelTokenEstimate is the token estimate ratio of one provider model.
type ModelTokenEstimate struct {
	// Model is the provider model identifier.
	// +ruralz:required
	// +ruralz:minLength=1
	// +ruralz:maxLength=256
	// +ruralz:since=2
	Model string `json:"model"`
	// Ratio multiplies the local estimate for the model; a decimal string above zero.
	// +ruralz:required
	// +ruralz:since=2
	Ratio Decimal `json:"ratio"`
}

// Pricing is a provider's price table.
type Pricing struct {
	// Currency is an ISO 4217 code.
	// +ruralz:required
	// +ruralz:pattern=^[A-Z]{3}$
	Currency string `json:"currency"`
	// Version names the price table.
	// +ruralz:required
	// +ruralz:minLength=1
	// +ruralz:maxLength=128
	Version string `json:"version"`
	// Models are per-model prices.
	// +ruralz:list=map,key=model
	Models []ModelPrice `json:"models,omitempty"`
	// ServerTools are the prices of the tools the provider runs itself.
	// +ruralz:list=map,key=tool
	// +ruralz:since=2
	ServerTools []ServerToolPrice `json:"serverTools,omitempty"`
}

// ModelPrice is the price of one provider model, per million tokens.
type ModelPrice struct {
	// Model is the provider model identifier.
	// +ruralz:required
	// +ruralz:minLength=1
	// +ruralz:maxLength=256
	Model string `json:"model"`
	// InputPerMillionTokens is the input token price.
	// +ruralz:required
	InputPerMillionTokens Decimal `json:"inputPerMillionTokens"`
	// OutputPerMillionTokens is the output token price, "0" for a model without output, such as one for embeddings.
	// +ruralz:required
	OutputPerMillionTokens Decimal `json:"outputPerMillionTokens"`
	// CachedInputPerMillionTokens is the cached input token price.
	CachedInputPerMillionTokens *Decimal `json:"cachedInputPerMillionTokens,omitempty"`
	// CacheWriteInputPerMillionTokens is the price of input tokens written to the Prompt Cache at the provider's default lifetime.
	// +ruralz:since=2
	CacheWriteInputPerMillionTokens *Decimal `json:"cacheWriteInputPerMillionTokens,omitempty"`
	// ExtendedCacheWriteInputPerMillionTokens is the price of input tokens written to the Prompt Cache at the provider's longer lifetime.
	// +ruralz:since=2
	ExtendedCacheWriteInputPerMillionTokens *Decimal `json:"extendedCacheWriteInputPerMillionTokens,omitempty"`
	// LongPrompt holds the prices of a whole attempt once its input passes aboveTokens.
	// +ruralz:since=2
	LongPrompt *LongPromptPrice `json:"longPrompt,omitempty"`
}

// LongPromptPrice is what an attempt whose input is longer than aboveTokens
// costs, per million tokens, in place of the model's other prices.
type LongPromptPrice struct {
	// AboveTokens is the input length past which these prices apply.
	// +ruralz:required
	// +ruralz:minimum=1
	// +ruralz:since=2
	AboveTokens int64 `json:"aboveTokens"`
	// InputPerMillionTokens is the input token price.
	// +ruralz:required
	// +ruralz:since=2
	InputPerMillionTokens Decimal `json:"inputPerMillionTokens"`
	// OutputPerMillionTokens is the output token price.
	// +ruralz:required
	// +ruralz:since=2
	OutputPerMillionTokens Decimal `json:"outputPerMillionTokens"`
	// CachedInputPerMillionTokens is the cached input token price.
	// +ruralz:since=2
	CachedInputPerMillionTokens *Decimal `json:"cachedInputPerMillionTokens,omitempty"`
	// CacheWriteInputPerMillionTokens is the price of input tokens written to the Prompt Cache at the provider's default lifetime.
	// +ruralz:since=2
	CacheWriteInputPerMillionTokens *Decimal `json:"cacheWriteInputPerMillionTokens,omitempty"`
	// ExtendedCacheWriteInputPerMillionTokens is the price of input tokens written to the Prompt Cache at the provider's longer lifetime.
	// +ruralz:since=2
	ExtendedCacheWriteInputPerMillionTokens *Decimal `json:"extendedCacheWriteInputPerMillionTokens,omitempty"`
}

// AIServerTool is a tool an LLM provider runs itself and reports the calls
// of in its usage.
type AIServerTool string

// Server tools.
const (
	// AIServerToolWebSearch is web search, which the dialects openai and anthropic report.
	AIServerToolWebSearch AIServerTool = "web_search"
	// AIServerToolWebFetch is web fetch, which the dialect anthropic reports.
	AIServerToolWebFetch AIServerTool = "web_fetch"
)

// ServerToolPrice is the price of the calls of one server tool. A tool
// whose calls the dialect's usage never reports is RZ-CFG-005.
type ServerToolPrice struct {
	// Tool is web_search or web_fetch.
	// +ruralz:required
	// +ruralz:since=2
	Tool AIServerTool `json:"tool"`
	// PerThousandCalls is the price of a thousand calls.
	// +ruralz:required
	// +ruralz:since=2
	PerThousandCalls Decimal `json:"perThousandCalls"`
}

// AIModelStrategy selects among AIModel candidates.
type AIModelStrategy string

// AIModel strategies.
const (
	// AIModelStrategyWeighted splits by candidate weight.
	AIModelStrategyWeighted AIModelStrategy = "weighted"
	// AIModelStrategyLatency prefers the fastest candidate.
	AIModelStrategyLatency AIModelStrategy = "latency"
	// AIModelStrategyCost prefers the cheapest candidate.
	AIModelStrategyCost AIModelStrategy = "cost"
	// AIModelStrategyFallback follows list order (Provider Fallback).
	AIModelStrategyFallback AIModelStrategy = "fallback"
)

// AIModelSpec is the spec of an AIModel.
type AIModelSpec struct {
	// Strategy selects among candidates.
	// +ruralz:required
	Strategy AIModelStrategy `json:"strategy"`
	// Candidates are provider models in fallback order.
	// +ruralz:required
	// +ruralz:minItems=1
	// +ruralz:list=orderedMap,key=name
	// +ruralz:impact=ai
	Candidates []AIModelCandidate `json:"candidates"`
	// ContentPolicyFallback tries the next candidate when a provider refuses a request on content policy.
	// +ruralz:default=false
	// +ruralz:impact=ai
	// +ruralz:since=2
	ContentPolicyFallback *bool `json:"contentPolicyFallback,omitempty"`
	// CaptureContent records prompts and completions on spans, as ai.guardrail Policies left them.
	// +ruralz:default=false
	// +ruralz:impact=ai,security
	// +ruralz:since=2
	CaptureContent *bool `json:"captureContent,omitempty"`
	// Limits cap tokens and provider attempts per request.
	Limits *AIModelLimits `json:"limits,omitempty"`
	// AllowedRegions are the Regions that may process the model's data, each 1 to 63 characters from [a-z0-9-]: the region of every candidate, embedding and moderation provider (RZ-CFG-059), and the Node's RURALZ_REGION (RZ-AI-015); without it no Region is checked.
	// +ruralz:list=set
	// +ruralz:impact=ai,security
	// +ruralz:since=2
	AllowedRegions []RegionName `json:"allowedRegions,omitempty"`
	// Cache configures the Prompt Cache and Semantic Cache parameters.
	Cache *AIModelCache `json:"cache,omitempty"`
}

// RegionName is the name an operator gives a Region, compared byte for byte.
// +ruralz:pattern=^[a-z0-9-]+$
// +ruralz:minLength=1
// +ruralz:maxLength=63
type RegionName string

// AIModelCandidate is one provider model.
type AIModelCandidate struct {
	// Name identifies the candidate.
	// +ruralz:required
	// +ruralz:minLength=1
	// +ruralz:maxLength=63
	Name string `json:"name"`
	// Provider is the metadata.name of an AIProvider.
	// +ruralz:required
	// +ruralz:ref=AIProvider
	Provider string `json:"provider"`
	// Model is the provider's model identifier.
	// +ruralz:required
	// +ruralz:minLength=1
	// +ruralz:maxLength=256
	Model string `json:"model"`
	// Weight is the candidate's share of the first picks, for the weighted strategy
	// only; a candidate without it counts as 1.
	// +ruralz:minimum=0
	Weight *int32 `json:"weight,omitempty"`
	// When skips the candidate when false.
	// +ruralz:cel=request,source,route,consumer,auth,now,ai,region:bool
	When string `json:"when,omitempty"`
}

// AIModelLimits cap tokens and provider attempts per request.
type AIModelLimits struct {
	// MaxInputTokens caps estimated input tokens (RZ-AI-003).
	// +ruralz:minimum=1
	MaxInputTokens *int64 `json:"maxInputTokens,omitempty"`
	// MaxOutputTokens caps output tokens and lowers a client's larger cap; required when a Route with ai.token-budget reaches this model, and when an Upstream with ai.surface openai offers it with a candidate of dialect anthropic (RZ-CFG-034).
	// +ruralz:minimum=1
	MaxOutputTokens *int64 `json:"maxOutputTokens,omitempty"`
	// MaxAttempts caps the provider attempts of a request over all candidates; without it a Route with an ai.token-budget Policy allows 2, and any other what retries and the candidates give.
	// +ruralz:minimum=1
	// +ruralz:since=2
	MaxAttempts *int32 `json:"maxAttempts,omitempty"`
}

// PromptCacheMode is how provider Prompt Cache markers are handled.
type PromptCacheMode string

// Prompt Cache modes.
const (
	// PromptCacheModePassthrough keeps Prompt Cache markers.
	PromptCacheModePassthrough PromptCacheMode = "passthrough"
	// PromptCacheModeDisabled removes Prompt Cache markers.
	PromptCacheModeDisabled PromptCacheMode = "disabled"
)

// AIModelCache configures caching for an AIModel.
type AIModelCache struct {
	// Prompt configures the provider-side Prompt Cache.
	Prompt *PromptCache `json:"prompt,omitempty"`
	// Semantic holds Semantic Cache parameters; a Route enables it with an ai.semantic-cache Policy.
	Semantic *SemanticCache `json:"semantic,omitempty"`
}

// PromptCache configures the provider-side Prompt Cache.
type PromptCache struct {
	// Mode is passthrough or disabled.
	// +ruralz:default=passthrough
	Mode *PromptCacheMode `json:"mode,omitempty"`
}

// SemanticCache holds Semantic Cache parameters.
type SemanticCache struct {
	// SimilarityThreshold is the minimum similarity, 0 to 1, for a hit.
	// +ruralz:required
	// +ruralz:minimum=0
	// +ruralz:maximum=1
	SimilarityThreshold float64 `json:"similarityThreshold"`
	// TTL is how long an entry lives; above 0.
	// +ruralz:required
	TTL Duration `json:"ttl"`
}
