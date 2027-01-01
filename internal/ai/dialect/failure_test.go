// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"bytes"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect/eventstream"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestClassify sorts the errors that the providers document into the rows
// of the fallback trigger matrix.
func TestClassify(t *testing.T) {
	const (
		openai    = v1alpha1.AIDialectOpenAI
		anthropic = v1alpha1.AIDialectAnthropic
		gemini    = v1alpha1.AIDialectGemini
		bedrock   = v1alpha1.AIDialectBedrock
		mistral   = v1alpha1.AIDialectMistral
		ollama    = v1alpha1.AIDialectOllama
	)
	for _, c := range []struct {
		name    string
		dialect v1alpha1.AIDialect
		status  int
		header  string
		body    string
		class   FailureClass
		code    string
	}{
		// https://developers.openai.com/api/docs/guides/error-codes
		{"openai rate limit", openai, 429, "", `{"error":{"message":"Rate limit reached for gpt-6 in organization org-1 on tokens per min (TPM)","type":"tokens","param":null,"code":"rate_limit_exceeded"}}`, FailureRateLimit, "rate_limit_exceeded"},
		{"openai slow down", openai, 429, "", `{"error":{"message":"Slow down","type":"rate_limit_error","param":null,"code":"slow_down"}}`, FailureRateLimit, "rate_limit_error"},
		{"openai quota", openai, 429, "", `{"error":{"message":"You exceeded your current quota, please check your plan and billing details.","type":"insufficient_quota","param":null,"code":"insufficient_quota"}}`, FailureSpendCap, "insufficient_quota"},
		{"openai credit", openai, 429, "", `{"error":{"message":"Out of credit","type":"insufficient_quota","param":null,"code":"credit_balance_exhausted"}}`, FailureSpendCap, "insufficient_quota"},
		{"openai spend limit", openai, 429, "", `{"error":{"message":"x","type":"rate_limit_error","param":null,"code":"project_spend_limit_exceeded"}}`, FailureSpendCap, "project_spend_limit_exceeded"},
		{"openai key", openai, 401, "", `{"error":{"message":"Incorrect API key provided","type":"invalid_request_error","param":null,"code":"invalid_api_key"}}`, FailureCredential, "invalid_api_key"},
		{"openai country", openai, 403, "", `{"error":{"message":"Country, region, or territory not supported","type":"request_forbidden","param":null,"code":"unsupported_country_region_territory"}}`, FailureCredential, "request_forbidden"},
		{"openai policy", openai, 403, "", `{"error":{"message":"x","type":"invalid_request_error","param":null,"code":"misalignment_policy_violation"}}`, FailureContentPolicy, "misalignment_policy_violation"},
		{"openai named policy", openai, 400, "", `{"error":{"message":"x","type":"invalid_request_error","param":null,"code":"bio_policy"}}`, FailureContentPolicy, "bio_policy"},
		{"openai filter", openai, 400, "", `{"error":{"message":"x","type":null,"param":"prompt","code":"content_filter","status":400,"innererror":{"code":"ResponsibleAIPolicyViolation"}}}`, FailureContentPolicy, "content_filter"},
		{"openai prompt blocked", openai, 400, "", `{"error":{"message":"Invalid prompt: your prompt was flagged as potentially violating our usage policy.","type":"invalid_request_error","param":null,"code":"invalid_prompt"}}`, FailureContentPolicy, "invalid_prompt"},
		{"openai prompt invalid", openai, 400, "", `{"error":{"message":"Invalid prompt: a tool result has no call.","type":"invalid_request_error","param":null,"code":"invalid_prompt"}}`, FailureInvalid, "invalid_request_error"},
		{"openai context", openai, 400, "", `{"error":{"message":"This model's maximum context length is 128000 tokens.","type":"invalid_request_error","param":"messages","code":"context_length_exceeded"}}`, FailureContextWindow, "context_length_exceeded"},
		{"openai context in words", openai, 400, "", `{"error":{"message":"This model's maximum context length is 4096 tokens. However, you requested 5000 tokens.","type":"BadRequestError","param":null,"code":400}}`, FailureContextWindow, "BadRequestError"},
		{"openai parameter", openai, 400, "", `{"error":{"message":"Unsupported parameter: 'max_tokens' is not supported with this model.","type":"invalid_request_error","param":"max_tokens","code":"unsupported_parameter"}}`, FailureInvalid, "invalid_request_error"},
		{"openai model", openai, 404, "", `{"error":{"message":"The model does not exist","type":"invalid_request_error","param":null,"code":"model_not_found"}}`, FailureUnknownModel, "model_not_found"},
		{"openai model of another project", openai, 403, "", `{"error":{"message":"Project proj_1 does not have access to model gpt-0","type":"invalid_request_error","param":null,"code":"model_not_found"}}`, FailureUnknownModel, "model_not_found"},
		{"openai deployment", openai, 404, "", `{"error":{"code":"DeploymentNotFound","message":"The API deployment for this resource does not exist."}}`, FailureUnknownModel, "DeploymentNotFound"},
		{"openai path", openai, 404, "", `{"error":{"message":"Invalid URL (POST /v1/chat/completion)","type":"invalid_request_error","param":null,"code":null}}`, FailureInvalid, "invalid_request_error"},
		{"openai stored response", openai, 404, "", `{"error":{"message":"Previous response with id 'resp_1' not found.","type":"invalid_request_error","param":"previous_response_id","code":"previous_response_not_found"}}`, FailureInvalid, "invalid_request_error"},
		{"openai server", openai, 500, "", `{"error":{"message":"The server had an error while processing your request.","type":"server_error","param":null,"code":null}}`, FailureServer, "server_error"},
		{"openai overload", openai, 503, "", `{"error":{"message":"x","type":"service_unavailable_error","param":null,"code":"server_is_overloaded"}}`, FailureServer, "service_unavailable_error"},

		// https://platform.claude.com/docs/en/api/errors
		{"anthropic invalid", anthropic, 400, "", `{"type":"error","error":{"type":"invalid_request_error","message":"max_tokens: Field required"},"request_id":"req_1"}`, FailureInvalid, "invalid_request_error"},
		{"anthropic own limit", anthropic, 400, "", `{"type":"error","error":{"type":"invalid_request_error","message":"You have reached your specified API usage limits. You will regain access on 2027-01-01 at 00:00 UTC."}}`, FailureSpendCap, "invalid_request_error"},
		{"anthropic workspace limit", anthropic, 400, "", `{"type":"error","error":{"type":"invalid_request_error","message":"You have reached your specified workspace API usage limits."}}`, FailureSpendCap, "invalid_request_error"},
		{"anthropic context", anthropic, 400, "", `{"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long: 215000 tokens > 200000 maximum"}}`, FailureContextWindow, "invalid_request_error"},
		{"anthropic key", anthropic, 401, "", `{"type":"error","error":{"type":"authentication_error","message":"invalid x-api-key"}}`, FailureCredential, "authentication_error"},
		{"anthropic billing", anthropic, 402, "", `{"type":"error","error":{"type":"billing_error","message":"x"}}`, FailureSpendCap, "billing_error"},
		{"anthropic permission", anthropic, 403, "", `{"type":"error","error":{"type":"permission_error","message":"x"}}`, FailureCredential, "permission_error"},
		{"anthropic model", anthropic, 404, "", `{"type":"error","error":{"type":"not_found_error","message":"model: claude-0"}}`, FailureUnknownModel, "not_found_error"},
		{"anthropic path", anthropic, 404, "", `{"type":"error","error":{"type":"not_found_error","message":"Not found"}}`, FailureInvalid, "not_found_error"},
		{"anthropic size", anthropic, 413, "", `{"type":"error","error":{"type":"request_too_large","message":"Request exceeds the maximum size"}}`, FailureContextWindow, "request_too_large"},
		{"anthropic rate limit", anthropic, 429, "", `{"type":"error","error":{"type":"rate_limit_error","message":"This request would exceed your rate limit"}}`, FailureRateLimit, "rate_limit_error"},
		{"anthropic spend cap", anthropic, 429, "", `{"type":"error","error":{"type":"rate_limit_error","message":"You have reached your API usage limits: ...","details":{"error_code":"enforced_spend_limit_reached"}},"request_id":"req_2"}`, FailureSpendCap, "enforced_spend_limit_reached"},
		{"anthropic server", anthropic, 500, "", `{"type":"error","error":{"type":"api_error","message":"Internal server error"}}`, FailureServer, "api_error"},
		{"anthropic overload", anthropic, 529, "", `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`, FailureServer, "overloaded_error"},

		// https://aistudio.google.com/docs/api-errors
		{"gemini invalid", gemini, 400, "", `{"error":{"code":400,"message":"Please ensure that your function call turn comes immediately after a user turn.","status":"INVALID_ARGUMENT"}}`, FailureInvalid, "INVALID_ARGUMENT"},
		{"gemini context", gemini, 400, "", `{"error":{"code":400,"message":"The input token count (1200000) exceeds the maximum number of tokens allowed (1048576).","status":"INVALID_ARGUMENT"}}`, FailureContextWindow, "INVALID_ARGUMENT"},
		{"gemini key", gemini, 400, "", `{"error":{"code":400,"message":"API key not valid. Please pass a valid API key.","status":"INVALID_ARGUMENT","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"API_KEY_INVALID","domain":"googleapis.com"}]}}`, FailureCredential, "API_KEY_INVALID"},
		{"gemini region", gemini, 400, "", `{"error":{"code":400,"message":"User location is not supported for the API use.","status":"FAILED_PRECONDITION"}}`, FailureCredential, "FAILED_PRECONDITION"},
		{"gemini permission", gemini, 403, "", `{"error":{"code":403,"message":"x","status":"PERMISSION_DENIED"}}`, FailureCredential, "PERMISSION_DENIED"},
		{"gemini model", gemini, 404, "", `{"error":{"code":404,"message":"models/x is not found","status":"NOT_FOUND"}}`, FailureUnknownModel, "NOT_FOUND"},
		{"gemini file", gemini, 404, "", `{"error":{"code":404,"message":"The requested file was not found.","status":"NOT_FOUND"}}`, FailureInvalid, "NOT_FOUND"},
		{"gemini quota", gemini, 429, "", `{"error":{"code":429,"message":"You exceeded your current quota","status":"RESOURCE_EXHAUSTED"}}`, FailureRateLimit, "RESOURCE_EXHAUSTED"},
		{"gemini streamed error", gemini, 429, "", `[{"error":{"code":429,"message":"x","status":"RESOURCE_EXHAUSTED"}}]`, FailureRateLimit, "RESOURCE_EXHAUSTED"},
		{"gemini cancelled", gemini, 499, "", `{"error":{"code":499,"message":"The operation was cancelled.","status":"CANCELLED"}}`, FailureServer, "CANCELLED"}, //nolint:misspell // Google's spelling.
		{"gemini server", gemini, 500, "", `{"error":{"code":500,"message":"An internal error has occurred.","status":"INTERNAL"}}`, FailureServer, "INTERNAL"},
		{"gemini overload", gemini, 503, "", `{"error":{"code":503,"message":"The model is overloaded.","status":"UNAVAILABLE"}}`, FailureServer, "UNAVAILABLE"},
		{"gemini deadline", gemini, 504, "", `{"error":{"code":504,"message":"x","status":"DEADLINE_EXCEEDED"}}`, FailureServer, "DEADLINE_EXCEEDED"},

		// https://docs.aws.amazon.com/bedrock/latest/userguide/troubleshooting-api-error-codes.html
		{"bedrock throttling", bedrock, 429, "ThrottlingException:http://internal.amazon.com/coral/com.amazon.bedrock/", `{"message":"Too many requests, please wait before trying again."}`, FailureRateLimit, "ThrottlingException"},
		{"bedrock access", bedrock, 403, "AccessDeniedException", `{"message":"You don't have access to the model with the specified model ID."}`, FailureCredential, "AccessDeniedException"},
		{"bedrock token", bedrock, 403, "", `{"__type":"com.amazon.coral.service#ExpiredTokenException","message":"The security token included in the request is expired"}`, FailureCredential, "ExpiredTokenException"},
		{"bedrock model", bedrock, 404, "ResourceNotFoundException", `{"message":"The specified resource ARN was not found."}`, FailureUnknownModel, "ResourceNotFoundException"},
		{"bedrock model name", bedrock, 400, "ValidationException", `{"message":"The provided model identifier is invalid."}`, FailureUnknownModel, "ValidationException"},
		{"bedrock invalid", bedrock, 400, "ValidationException", `{"message":"The text field in the ContentBlock object at messages.0.content.0 is blank."}`, FailureInvalid, "ValidationException"},
		{"bedrock path", bedrock, 404, "UnknownOperationException", `{"message":"The action or operation requested is not valid."}`, FailureInvalid, "UnknownOperationException"},
		{"bedrock context", bedrock, 400, "ValidationException", `{"message":"Input is too long for requested model."}`, FailureContextWindow, "ValidationException"},
		{"bedrock quota", bedrock, 400, "ServiceQuotaExceededException", `{"message":"x"}`, FailureRateLimit, "ServiceQuotaExceededException"},
		{"bedrock timeout", bedrock, 408, "ModelTimeoutException", `{"message":"x"}`, FailureServer, "ModelTimeoutException"},
		{"bedrock model error", bedrock, 424, "ModelErrorException", `{"message":"x"}`, FailureServer, "ModelErrorException"},
		{"bedrock not ready", bedrock, 429, "ModelNotReadyException", `{"message":"x"}`, FailureRateLimit, "ModelNotReadyException"},
		{"bedrock server", bedrock, 500, "InternalServerException", `{"message":"x"}`, FailureServer, "InternalServerException"},

		// https://docs.mistral.ai/resources/error-glossary
		{"mistral rate limit", mistral, 429, "", `{"object":"error","message":"Rate limit exceeded","type":"rate_limited","param":null,"code":"1300","raw_status_code":429}`, FailureRateLimit, "rate_limited"},
		{"mistral credit", mistral, 402, "", `{"object":"error","message":"Out of credits. Top up your balance to restore access.","type":"billing_wallet_depleted","param":null,"code":"2308","raw_status_code":402}`, FailureSpendCap, "billing_wallet_depleted"},
		{"mistral billing hold", mistral, 403, "", `{"object":"error","message":"Billing spend check denied.","type":"billing_spend_check_denied","param":null,"code":"2307","raw_status_code":403}`, FailureSpendCap, "billing_spend_check_denied"},
		{"mistral context", mistral, 400, "", `{"object":"error","message":"Prompt contains 40000 tokens, too large for model with 32768 maximum context length","type":"invalid_request_prompt_too_long","param":null,"code":"3059"}`, FailureContextWindow, "invalid_request_prompt_too_long"},
		{"mistral model", mistral, 400, "", `{"object":"error","message":"Invalid model: mistral-0","type":"invalid_model","param":null,"code":"1500","raw_status_code":400}`, FailureUnknownModel, "invalid_model"},
		{"mistral path", mistral, 404, "", `{"detail":"Not Found"}`, FailureInvalid, ""},
		{"mistral key", mistral, 401, "", `{"detail":"Invalid API Key"}`, FailureCredential, ""},
		{"mistral field", mistral, 422, "", `{"object":"error","message":{"detail":[{"type":"extra_forbidden","loc":["body","store"],"msg":"Extra inputs are not permitted","input":true}]},"type":"invalid_request_error","param":null,"code":null}`, FailureInvalid, "extra_forbidden"},
		{"mistral backend", mistral, 503, "", `{"object":"error","message":"Internal server error","type":"unreachable_backend","param":null,"code":"1100"}`, FailureServer, "unreachable_backend"},

		// https://docs.ollama.com/api/errors
		{"ollama model", ollama, 404, "", `{"error":"model 'm' not found"}`, FailureUnknownModel, ""},
		{"ollama path", ollama, 404, "", `404 page not found`, FailureInvalid, ""},
		{"ollama context", ollama, 400, "", `{"error":"the input length exceeds the context length"}`, FailureContextWindow, ""},
		{"ollama busy", ollama, 503, "", `{"error":"server busy, please try again.  maximum pending requests exceeded"}`, FailureServer, ""},
		{"ollama server", ollama, 500, "", `{"error":"model runner has unexpectedly stopped"}`, FailureServer, ""},
		// https://github.com/ollama/ollama/blob/main/openai/openai.go
		{"ollama as openai, model", ollama, 404, "", `{"error":{"message":"model 'm' not found","type":"not_found_error","param":null,"code":null}}`, FailureUnknownModel, "not_found_error"},
		{"ollama as openai, invalid", ollama, 400, "", `{"error":{"message":"invalid temperature","type":"invalid_request_error","param":null,"code":null}}`, FailureInvalid, "invalid_request_error"},
		{"ollama as openai, key", ollama, 401, "", `{"error":{"message":"unauthorized","type":"api_error","param":null,"code":null}}`, FailureCredential, "api_error"},
		{"ollama as openai, credits", ollama, 402, "", `{"error":{"message":"required usage credits are depleted","type":"api_error","param":null,"code":null}}`, FailureSpendCap, "api_error"},
		{"ollama as openai, permission", ollama, 403, "", `{"error":{"message":"insufficient permissions","type":"api_error","param":null,"code":null}}`, FailureCredential, "api_error"},
		{"ollama as openai, size", ollama, 413, "", `{"error":{"message":"request body too large","type":"api_error","param":null,"code":null}}`, FailureContextWindow, "api_error"},
		{"ollama as openai, rate limit", ollama, 429, "", `{"error":{"message":"too many requests","type":"api_error","param":null,"code":null}}`, FailureRateLimit, "api_error"},
		{"ollama as openai, server", ollama, 500, "", `{"error":{"message":"model runner has unexpectedly stopped","type":"api_error","param":null,"code":null}}`, FailureServer, "api_error"},
		{"ollama as openai, busy", ollama, 503, "", `{"error":{"message":"server busy, please try again.  maximum pending requests exceeded","type":"api_error","param":null,"code":null}}`, FailureServer, "api_error"},

		// Bodies that say nothing leave it to the status.
		{"no body", openai, 429, "", ``, FailureRateLimit, ""},
		{"a page", anthropic, 502, "", `<html><body>Bad Gateway</body></html>`, FailureServer, ""},
		{"cut off", anthropic, 529, "", `{"type":"error","error":{"type":"overlo`, FailureServer, ""},
		{"payment", openai, 402, "", `{"error":{"message":"x"}}`, FailureSpendCap, ""},
		{"timeout", openai, 408, "", ``, FailureServer, ""},
		{"too large", openai, 413, "", ``, FailureContextWindow, ""},
		{"a teapot", openai, 418, "", `{}`, FailureInvalid, ""},
		{"nothing there", openai, 404, "", ``, FailureInvalid, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			header := http.Header{}
			if c.header != "" {
				header.Set("x-amzn-ErrorType", c.header)
			}
			got := Format{Dialect: c.dialect}.Classify(c.status, header, []byte(c.body))
			if got.Class != c.class || got.Code != c.code || got.Status != c.status {
				t.Errorf("Classify(%d, %s) = %s %q of status %d, want %s %q", c.status, c.body, got.Class, got.Code, got.Status, c.class, c.code)
			}
		})
	}
}

// TestClassifyLeavesOutText: the sentence of an error may quote the request,
// so nothing of it gets into the Failure, and no word that is a sentence.
func TestClassifyLeavesOutText(t *testing.T) {
	for _, body := range []string{
		`{"error":{"message":"secret words","type":"secret words in the type","code":"secret words in the code"}}`,
		`{"error":{"message":"secret words","code":"` + strings.Repeat("secret", 20) + `"}}`,
		`{"error":"secret words"}`,
	} {
		got := Format{Dialect: v1alpha1.AIDialectOpenAI}.Classify(400, nil, []byte(body))
		if got.Code != "" {
			t.Errorf("Classify(%s) has the code %q", body, got.Code)
		}
	}
}

// TestCooldown: how long a provider asks to be left alone, from the header
// and the body it documents for it.
func TestCooldown(t *testing.T) {
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	const none = time.Duration(-1)
	for _, c := range []struct {
		name    string
		dialect v1alpha1.AIDialect
		status  int
		header  map[string]string
		body    string
		want    time.Duration
	}{
		{"nothing", v1alpha1.AIDialectOpenAI, 429, nil, `{}`, none},
		{"seconds", v1alpha1.AIDialectOpenAI, 429, map[string]string{"retry-after": "20"}, `{}`, 20 * time.Second},
		{"a fraction", v1alpha1.AIDialectOpenAI, 429, map[string]string{"retry-after": " 1.5 "}, `{}`, 1500 * time.Millisecond},
		{"at once", v1alpha1.AIDialectOpenAI, 429, map[string]string{"retry-after": "0"}, `{}`, 0},
		{"a date", v1alpha1.AIDialectOpenAI, 503, map[string]string{"retry-after": "Sat, 26 Dec 2026 12:01:30 GMT"}, `{}`, 90 * time.Second},
		{"a date gone by", v1alpha1.AIDialectOpenAI, 503, map[string]string{"retry-after": "Sat, 26 Dec 2026 11:00:00 GMT"}, `{}`, 0},
		{"milliseconds first", v1alpha1.AIDialectOpenAI, 429, map[string]string{"retry-after": "20", "retry-after-ms": "250"}, `{}`, 250 * time.Millisecond},
		{"no number", v1alpha1.AIDialectOpenAI, 429, map[string]string{"retry-after": "soon", "retry-after-ms": "NaN"}, `{}`, none},
		{"below zero", v1alpha1.AIDialectOpenAI, 429, map[string]string{"retry-after": "-5"}, `{}`, none},
		{"past any bound", v1alpha1.AIDialectOpenAI, 429, map[string]string{"retry-after": "1e30"}, `{}`, maxCooldown},
		{"milliseconds past any bound", v1alpha1.AIDialectOpenAI, 429, map[string]string{"retry-after-ms": "Inf"}, `{}`, maxCooldown},
		{"openai resets are no advice", v1alpha1.AIDialectOpenAI, 429, map[string]string{"x-ratelimit-reset-requests": "1s", "x-ratelimit-remaining-requests": "0"}, `{}`, none},
		{
			"anthropic resets", v1alpha1.AIDialectAnthropic, 429, map[string]string{ //nolint:gosec // G101: header fields, not a credential
				"anthropic-ratelimit-requests-remaining": "5", "anthropic-ratelimit-requests-reset": "2026-12-26T18:00:00Z",
				"anthropic-ratelimit-input-tokens-remaining": "0", "anthropic-ratelimit-input-tokens-reset": "2026-12-26T12:00:40Z",
				"anthropic-ratelimit-output-tokens-remaining": "0", "anthropic-ratelimit-output-tokens-reset": "2026-12-26T12:00:10Z",
			}, `{"type":"error","error":{"type":"rate_limit_error","message":"x"}}`, 40 * time.Second,
		},
		{
			"anthropic resets of a spend cap", v1alpha1.AIDialectAnthropic, 429, map[string]string{
				"anthropic-ratelimit-requests-remaining": "0", "anthropic-ratelimit-requests-reset": "2026-12-26T12:00:10Z",
			}, `{"type":"error","error":{"type":"rate_limit_error","message":"x","details":{"error_code":"enforced_spend_limit_reached"}}}`, none,
		},
		{
			"gemini retry info", v1alpha1.AIDialectGemini, 429, nil,
			`{"error":{"code":429,"message":"x","status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"34.074824224s"}]}}`,
			34074824224 * time.Nanosecond,
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			header := http.Header{}
			for name, value := range c.header {
				header.Set(name, value)
			}
			got, stated := Format{Dialect: c.dialect}.Classify(c.status, header, []byte(c.body)).Cooldown(now)
			if want := max(c.want, 0); got != want || stated != (c.want != none) {
				t.Errorf("Cooldown = %v, %v, want %v, %v", got, stated, want, c.want != none)
			}
		})
	}
}

// TestStreamFailure sorts errors that arrive in a stream. One on the side of
// the provider is no reason to try the same candidate again, since the
// attempt has cost input.
func TestStreamFailure(t *testing.T) {
	const (
		sse    = FramingSSE
		lines  = FramingLines
		events = FramingEvents
	)
	for _, c := range []struct {
		name    string
		dialect v1alpha1.AIDialect
		api     API
		framing Framing
		frame   string
		class   FailureClass
		status  int
		code    string
	}{
		{"anthropic overload", v1alpha1.AIDialectAnthropic, APIMessages, sse, "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"Overloaded\"}}\n\n", FailurePreContent, 0, "overloaded_error"},
		{"anthropic rate limit", v1alpha1.AIDialectAnthropic, APIMessages, sse, "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"rate_limit_error\",\"message\":\"x\"}}\n\n", FailureRateLimit, 0, "rate_limit_error"},
		{"anthropic model", v1alpha1.AIDialectAnthropic, APIMessages, sse, "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"not_found_error\",\"message\":\"model: claude-0\"}}\n\n", FailureUnknownModel, 0, "not_found_error"},
		{"anthropic invalid", v1alpha1.AIDialectAnthropic, APIMessages, sse, "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"invalid_request_error\",\"message\":\"x\"}}\n\n", FailureInvalid, 0, "invalid_request_error"},
		{"anthropic of another shape", v1alpha1.AIDialectAnthropic, APIMessages, sse, "event: error\ndata: {\"message\":\"gone\"}\n\n", FailurePreContent, 0, ""},
		{"openai", v1alpha1.AIDialectOpenAI, APIChat, sse, "data: {\"error\":{\"message\":\"x\",\"type\":\"server_error\",\"param\":null,\"code\":null}}\n\n", FailurePreContent, 0, "server_error"},
		{"openai with a status", v1alpha1.AIDialectOpenAI, APIChat, sse, "data: {\"error\":{\"message\":\"x\",\"type\":\"BadRequestError\",\"param\":null,\"code\":400}}\n\n", FailureInvalid, 400, "BadRequestError"},
		{"openai model", v1alpha1.AIDialectOpenAI, APIChat, sse, "data: {\"error\":{\"message\":\"x\",\"type\":\"invalid_request_error\",\"code\":\"model_not_found\"}}\n\n", FailureUnknownModel, 0, "model_not_found"},
		{"openai named event", v1alpha1.AIDialectOpenAI, APIChat, sse, "event: error\ndata: {\"code\":\"rate_limit_exceeded\",\"message\":\"x\"}\n\n", FailureRateLimit, 0, "rate_limit_exceeded"},
		{"openai filter", v1alpha1.AIDialectOpenAI, APIChat, sse, "data: {\"error\":{\"message\":\"x\",\"code\":\"content_filter\"}}\n\n", FailureContentPolicy, 0, "content_filter"},
		{"openai responses", v1alpha1.AIDialectOpenAI, APIResponses, sse, "event: error\ndata: {\"type\":\"error\",\"code\":null,\"message\":\"x\",\"param\":null,\"sequence_number\":3}\n\n", FailurePreContent, 0, ""},
		{"openai responses context", v1alpha1.AIDialectOpenAI, APIResponses, sse, "data: {\"type\":\"response.failed\",\"response\":{\"status\":\"failed\",\"error\":{\"code\":\"context_length_exceeded\",\"message\":\"x\"}}}\n\n", FailureContextWindow, 0, "context_length_exceeded"},
		{"gemini", v1alpha1.AIDialectGemini, APIGemini, sse, "data: {\"error\":{\"code\":503,\"message\":\"x\",\"status\":\"UNAVAILABLE\"}}\n\n", FailurePreContent, 503, "UNAVAILABLE"},
		{"ollama", v1alpha1.AIDialectOllama, APIOllama, lines, "{\"error\":\"model runner has unexpectedly stopped\"}\n", FailurePreContent, 0, ""},
		{"bedrock throttling", v1alpha1.AIDialectBedrock, APIConverse, events, `exception throttlingException {"message":"x"}`, FailureRateLimit, 0, "throttlingException"},
		{"bedrock model", v1alpha1.AIDialectBedrock, APIConverse, events, `exception modelStreamErrorException {"message":"x","originalStatusCode":500,"originalMessage":"y"}`, FailurePreContent, 500, "modelStreamErrorException"},
		{"bedrock validation", v1alpha1.AIDialectBedrock, APIConverse, events, `exception validationException {"message":"x"}`, FailureInvalid, 0, "validationException"},
		{"bedrock context", v1alpha1.AIDialectBedrock, APIConverse, events, `exception validationException {"message":"Input is too long for requested model."}`, FailureContextWindow, 0, "validationException"},
		{"bedrock server", v1alpha1.AIDialectBedrock, APIConverse, events, `exception internalServerException {"message":"x"}`, FailurePreContent, 0, "internalServerException"},
		{"bedrock unavailable", v1alpha1.AIDialectBedrock, APIConverse, events, `exception serviceUnavailableException {"message":"x"}`, FailurePreContent, 0, "serviceUnavailableException"},
		{"bedrock new exception", v1alpha1.AIDialectBedrock, APIConverse, events, `exception lampException {"message":"x"}`, FailurePreContent, 0, "lampException"},
		{"bedrock error without a payload", v1alpha1.AIDialectBedrock, APIConverse, events, `error InternalFailure x`, FailurePreContent, 0, "InternalFailure"},
		// https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_ResponseStream.html
		{"invoke throttling", v1alpha1.AIDialectBedrock, APIInvoke, events, `exception throttlingException {"message":"x"}`, FailureRateLimit, 0, "throttlingException"},
		{"invoke model", v1alpha1.AIDialectBedrock, APIInvoke, events, `exception modelStreamErrorException {"message":"x","originalStatusCode":500,"originalMessage":"y"}`, FailurePreContent, 500, "modelStreamErrorException"},
		{"invoke timeout", v1alpha1.AIDialectBedrock, APIInvoke, events, `exception modelTimeoutException {"message":"x"}`, FailurePreContent, 0, "modelTimeoutException"},
		{"invoke validation", v1alpha1.AIDialectBedrock, APIInvoke, events, `exception validationException {"message":"x"}`, FailureInvalid, 0, "validationException"},
		{"invoke context", v1alpha1.AIDialectBedrock, APIInvoke, events, `exception validationException {"message":"Input is too long for requested model."}`, FailureContextWindow, 0, "validationException"},
		{"invoke server", v1alpha1.AIDialectBedrock, APIInvoke, events, `exception internalServerException {"message":"x"}`, FailurePreContent, 0, "internalServerException"},
		{"invoke unavailable", v1alpha1.AIDialectBedrock, APIInvoke, events, `exception serviceUnavailableException {"message":"x"}`, FailurePreContent, 0, "serviceUnavailableException"},
		{"invoke error without a payload", v1alpha1.AIDialectBedrock, APIInvoke, events, `error InternalFailure x`, FailurePreContent, 0, "InternalFailure"},
		// The model behind it has the errors of Anthropic, in a chunk.
		{"invoke overload in a chunk", v1alpha1.AIDialectBedrock, APIInvoke, events, `chunk abc {"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`, FailurePreContent, 0, "overloaded_error"},
		{"invoke rate limit in a chunk", v1alpha1.AIDialectBedrock, APIInvoke, events, `chunk - {"type":"error","error":{"type":"rate_limit_error","message":"x"}}`, FailureRateLimit, 0, "rate_limit_error"},
		{"invoke context in a chunk", v1alpha1.AIDialectBedrock, APIInvoke, events, `chunk - {"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long: 215000 tokens > 200000 maximum"}}`, FailureContextWindow, 0, "invalid_request_error"},
	} {
		t.Run(c.name, func(t *testing.T) {
			frame := []byte(c.frame)
			if c.framing == FramingEvents {
				frame = encodeEvents(t, frame)
			}
			r := NewReader(Format{Dialect: c.dialect, API: c.api, Operation: OpGenerate, Stream: true}, c.framing, AnswerOptions{})
			e, err := r.Read(frame)
			if err != nil {
				t.Fatal(err)
			}
			if e.Failure == nil {
				t.Fatalf("%s reports no failure", c.frame)
			}
			if f := e.Failure; f.Class != c.class || f.Status != c.status || f.Code != c.code {
				t.Errorf("%s is %s %q of status %d, want %s %q of %d", c.frame, f.Class, f.Code, f.Status, c.class, c.code, c.status)
			}
			if r.Stop != StopError || !r.Ended || e.Commits || r.HasContent {
				t.Errorf("after an error the answer is %+v, and commits %v", r.Outcome, e.Commits)
			}
		})
	}
}

// awsMessage returns an AWS message with the payload and the string headers
// given, each a name and a value.
func awsMessage(tb testing.TB, payload string, headers ...string) string {
	tb.Helper()
	var block []byte
	for header := range slices.Chunk(headers, 2) {
		var err error
		if block, err = eventstream.AppendHeader(block, header[0], header[1]); err != nil {
			tb.Fatal(err)
		}
	}
	frame, err := eventstream.Append(nil, eventstream.Message{HeaderBlock: block, Payload: []byte(payload)})
	if err != nil {
		tb.Fatal(err)
	}
	return string(frame)
}

// TestFailureTexts: the sentence of an error can quote the prompt or the
// answer, so a detector gets it like any other text, wherever a provider puts
// it, and the client gets the frame with what a redaction made of it.
func TestFailureTexts(t *testing.T) {
	const (
		openai    = v1alpha1.AIDialectOpenAI
		anthropic = v1alpha1.AIDialectAnthropic
		gemini    = v1alpha1.AIDialectGemini
		bedrock   = v1alpha1.AIDialectBedrock
		ollama    = v1alpha1.AIDialectOllama
	)
	const (
		typ      = eventstream.HeaderMessageType
		name     = eventstream.HeaderExceptionType
		code     = eventstream.HeaderErrorCode
		sentence = eventstream.HeaderErrorMessage
	)
	embed := func(d v1alpha1.AIDialect, a API) Format { return Format{Dialect: d, API: a, Operation: OpEmbed} }
	for _, c := range []struct {
		name    string
		format  Format
		framing Framing
		frame   string
		code    string
		want    string
	}{
		{
			"an exception", streamOf(bedrock, APIConverse), FramingEvents,
			awsMessage(t, `{"message":"tell AMBER","originalMessage":"AMBER\u000alamp","originalStatusCode":500}`, typ, "exception", name, "modelStreamErrorException"),
			"modelStreamErrorException",
			awsMessage(t, `{"message":"tell #","originalMessage":"#\u000alamp","originalStatusCode":500}`, typ, "exception", name, "modelStreamErrorException"),
		},
		{
			"an exception with a field of tomorrow", streamOf(bedrock, APIConverse), FramingEvents,
			awsMessage(t, `{"Message":"x","trace":{"input":["AMBER"]}}`, typ, "exception", name, "validationException"),
			"validationException",
			awsMessage(t, `{"Message":"x","trace":{"input":["#"]}}`, typ, "exception", name, "validationException"),
		},
		{
			"an exception that is no JSON", streamOf(bedrock, APIConverse), FramingEvents,
			awsMessage(t, "tell \"AMBER\"\n", typ, "exception", name, "validationException"),
			"validationException",
			awsMessage(t, "tell \"#\"\n", typ, "exception", name, "validationException"),
		},
		{
			"an exception of InvokeModel", streamOf(bedrock, APIInvoke), FramingEvents,
			awsMessage(t, `{"message":"tell AMBER","originalMessage":"AMBER\u000alamp","originalStatusCode":424}`, typ, "exception", name, "modelStreamErrorException"),
			"modelStreamErrorException",
			awsMessage(t, `{"message":"tell #","originalMessage":"#\u000alamp","originalStatusCode":424}`, typ, "exception", name, "modelStreamErrorException"),
		},
		{
			"an error in a chunk", streamOf(bedrock, APIInvoke), FramingEvents,
			awsMessage(t, string(chunkPayload("ab", []byte(`{"type":"error","error":{"type":"api_error","message":"tell AMBER"}}`))), typ, "event", eventstream.HeaderEventType, chunkEvent),
			"api_error",
			awsMessage(t, string(chunkPayload("ab", []byte(`{"type":"error","error":{"type":"api_error","message":"tell #"}}`))), typ, "event", eventstream.HeaderEventType, chunkEvent),
		},
		{
			"a sentence in a header", streamOf(bedrock, APIConverse), FramingEvents,
			awsMessage(t, "", typ, "error", code, "InternalError", sentence, `tell "AMBER" now`),
			"InternalError",
			awsMessage(t, "", typ, "error", code, "InternalError", sentence, `tell "#" now`),
		},
		{
			"a sentence in a header before others", streamOf(bedrock, APIConverse), FramingEvents,
			awsMessage(t, "", sentence, "AMBER", typ, "error", code, "InternalError"),
			"InternalError",
			awsMessage(t, "", sentence, "#", typ, "error", code, "InternalError"),
		},
		{
			"a sentence beside a payload", streamOf(bedrock, APIConverse), FramingEvents,
			awsMessage(t, `{ "message": "AMBER too" }`, typ, "error", code, "InternalError", sentence, "tell AMBER"),
			"InternalError",
			awsMessage(t, `{ "message": "# too" }`, typ, "error", code, "InternalError", sentence, "tell #"),
		},
		{
			"a sentence beside text", streamOf(bedrock, APIConverse), FramingEvents,
			awsMessage(t, "AMBER too", typ, "error", code, "InternalError", sentence, "tell AMBER"),
			"InternalError",
			awsMessage(t, "# too", typ, "error", code, "InternalError", sentence, "tell #"),
		},
		{
			"an event with text", streamOf(anthropic, APIMessages), FramingSSE,
			"event: error\ndata: tell AMBER now\n\n", "",
			"event: error\ndata: tell # now\n\n",
		},
		{
			"an event with text on several lines", streamOf(openai, APIChat), FramingSSE,
			"event: error\r\ndata: tell\r\nid: 7\r\ndata:AMBER now\r\n\r\n", "",
			"event: error\r\ndata: tell\r\nid: 7\r\ndata:# now\r\n\r\n",
		},
		{
			"an event with an array", streamOf(openai, APIResponses), FramingSSE,
			"event: error\ndata: [\"tell AMBER\", {\"code\":\"server_error\"}]\n\n", "server_error",
			"event: error\ndata: [\"tell #\", {\"code\":\"server_error\"}]\n\n",
		},
		{
			"an event of Messages", streamOf(anthropic, APIMessages), FramingSSE,
			"event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"api_error\",\"message\":\"tell AMBER\"}}\n\n", "api_error",
			"event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"api_error\",\"message\":\"tell #\"}}\n\n",
		},
		{
			"an event of Responses", streamOf(openai, APIResponses), FramingSSE,
			"data: {\"type\":\"error\",\"code\":\"server_error\",\"message\":\"tell AMBER\",\"param\":\"AMBER\"}\n\n", "server_error",
			"data: {\"type\":\"error\",\"code\":\"server_error\",\"message\":\"tell #\",\"param\":\"#\"}\n\n",
		},
		{
			"a Response that failed", streamOf(openai, APIResponses), FramingSSE,
			`data: {"type":"response.failed","response":{"status":"failed","error":{"code":"server_error","message":"tell AMBER"}}}` + "\n\n", "server_error",
			`data: {"type":"response.failed","response":{"status":"failed","error":{"code":"server_error","message":"tell #"}}}` + "\n\n",
		},
		{
			"a chunk of Chat", streamOf(openai, APIChat), FramingSSE,
			`data: {"error":{"message":"tell AMBER","type":"server_error","param":null,"code":null}}` + "\n\n", "server_error",
			`data: {"error":{"message":"tell #","type":"server_error","param":null,"code":null}}` + "\n\n",
		},
		{
			"an element of Gemini",
			Format{Dialect: gemini, API: APIGemini, Operation: OpGenerate, Stream: true, Array: true},
			FramingArray,
			`,{"error":{"code":500,"message":"tell AMBER","status":"INTERNAL","details":[{"reason":"X","metadata":{"text":"AMBER lamp"}}]}}`, "INTERNAL",
			`,{"error":{"code":500,"message":"tell #","status":"INTERNAL","details":[{"reason":"X","metadata":{"text":"# lamp"}}]}}`,
		},
		{
			"a line of Ollama", streamOf(ollama, APIOllama), FramingLines,
			`{"error":"tell AMBER"}` + "\n", "",
			`{"error":"tell #"}` + "\n",
		},
		{
			"embeddings of openai", embed(openai, APIChat), FramingNone,
			`{"error":{"message":"tell AMBER","type":"server_error"}}`, "server_error",
			`{"error":{"message":"tell #","type":"server_error"}}`,
		},
		{
			"embeddings of gemini", embed(gemini, APIGemini), FramingNone,
			`{"error":{"code":500,"message":"tell AMBER","status":"INTERNAL"}}`, "INTERNAL",
			`{"error":{"code":500,"message":"tell #","status":"INTERNAL"}}`,
		},
		{
			"embeddings of ollama", embed(ollama, APIOllama), FramingNone,
			`{"error":"tell AMBER"}`, "",
			`{"error":"tell #"}`,
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := NewReader(c.format, c.framing, AnswerOptions{})
			e, err := r.Read([]byte(c.frame))
			if err != nil {
				t.Fatal(err)
			}
			if e.Failure == nil || e.Failure.Code != c.code || !r.Ended || r.Stop != StopError {
				t.Fatalf("the failure is %+v, the answer %+v, want the code %q", e.Failure, r.Outcome, c.code)
			}
			for _, p := range e.Parts {
				if p.Kind != KindOther || p.Type == "" || p.Message != -1 || p.Role != RoleNone {
					t.Errorf("a text of an error is %+v", p)
				}
			}
			if out, err := e.Bytes(); err != nil || &out[0] != &e.framed.frame[0] || string(out) != c.frame {
				t.Errorf("an error that nothing changes is %q, %v", out, err)
			}
			out, err := e.Redact(find(&e.Content, "AMBER", "#"), 0)
			if err != nil || string(out) != c.want {
				t.Fatalf("the client gets %q, %v, want %q", out, err, c.want)
			}
			// The client reads the same error.
			again, err := NewReader(c.format, c.framing, AnswerOptions{}).Read(out)
			if err != nil || again.Failure == nil || again.Failure.Code != c.code || again.Failure.Class != e.Failure.Class {
				t.Errorf("%q reads as %+v, %v, want %+v", out, again, err, e.Failure)
			}
		})
	}
}

// TestFailureLines: a redaction that takes the line break between two data
// lines of an error, or brings one of its own, leaves an event with the same
// lines.
func TestFailureLines(t *testing.T) {
	const (
		frame = "event: error\ndata: tell\ndata: AMBER\ndata: lamp\n\n"
		// A line without a value needs no colon.
		bare = "event: error\ndata\ndata:AMBER\ndata\n\n"
	)
	for _, c := range []struct {
		frame, match, with string
		want               string
	}{
		{frame, "tell\nAMBER", "#", "event: error\ndata: # lamp\ndata: \ndata: \n\n"},
		{frame, "AMBER", "a\nb", "event: error\ndata: tell a b lamp\ndata: \ndata: \n\n"},
		{frame, "AMBER", "a\rb", "event: error\ndata: tell\ndata: a b\ndata: lamp\n\n"},
		{bare, "\nAMBER\n", "#", "event: error\ndata: #\ndata:\ndata\n\n"},
		{bare, "AMBER", " #", "event: error\ndata\ndata:  #\ndata\n\n"},
	} {
		e, err := NewReader(streamOf(v1alpha1.AIDialectOpenAI, APIChat), FramingSSE, AnswerOptions{}).Read([]byte(c.frame))
		if err != nil {
			t.Fatal(err)
		}
		if out, err := e.Redact(find(&e.Content, c.match, c.with), 0); err != nil || string(out) != c.want {
			t.Errorf("%q for %q: %q, %v, want %q", c.with, c.match, out, err, c.want)
		}
	}
}

// TestFailureThatDoesNotFit: a sentence that no header has room for after its
// redaction goes to nobody.
func TestFailureThatDoesNotFit(t *testing.T) {
	frame := awsMessage(t, "", eventstream.HeaderMessageType, "error", eventstream.HeaderErrorCode, "InternalError", eventstream.HeaderErrorMessage, strings.Repeat("a", 1<<15))
	e, err := NewReader(streamOf(v1alpha1.AIDialectBedrock, APIConverse), FramingEvents, AnswerOptions{}).Read([]byte(frame))
	if err != nil {
		t.Fatal(err)
	}
	if out, err := e.Redact(find(&e.Content, "a", "bbb"), 0); err == nil || out != nil {
		t.Errorf("got %d bytes, %v, want an error", len(out), err)
	}
	if out, err := e.Bytes(); err != nil || !bytes.Equal(out, []byte(frame)) {
		t.Errorf("the frame has changed: %v", err)
	}
}

// TestFailureClassNames: the classes have the values of the error_class
// label of ruralz_ai_failed_attempts_total.
func TestFailureClassNames(t *testing.T) {
	want := "invalid_request connect rate_limit spend_cap server_error pre_content credential context_window content_policy unknown_model unknown"
	var got []string
	for c := FailureInvalid; c <= FailureUnknownModel+1; c++ {
		got = append(got, c.String())
	}
	if strings.Join(got, " ") != want {
		t.Errorf("the classes are %q, want %q", got, want)
	}
}
