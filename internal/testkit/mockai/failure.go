// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package mockai

import (
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Failure is a class of error with which a provider answers a call, by a
// status before it answers or by an event within its stream. The mock sends
// each in the form its dialect documents, and refuses to script one that
// the dialect documents no form for.
type Failure string

// The failures. The comment of each names what the classes of
// docs/architecture/06-ai-llm-gateway.md "Provider Fallback" tell apart.
const (
	// RateLimited is a limit on the rate of requests or tokens: a 429, whose
	// Retry-After and reset fields a test adds through Answer.Header.
	RateLimited Failure = "rate limited"
	// SpendCapped is an account that reached its spend cap. Anthropic sends it
	// as a 429 too, never with a retry-after.
	SpendCapped Failure = "spend capped"
	// Overloaded is a service or a model without capacity.
	Overloaded Failure = "overloaded"
	// Broken is an error of the service itself.
	Broken Failure = "broken"
	// ModelFailed is an error of the model behind a service that works, such
	// as the modelStreamErrorException of bedrock.
	ModelFailed Failure = "model failed"
	// TimedOut is a call that took the provider too long.
	TimedOut Failure = "timed out"
	// Unauthenticated is a credential the provider does not know, Forbidden
	// one that may not make the call.
	Unauthenticated Failure = "unauthenticated"
	Forbidden       Failure = "forbidden"
	// UnknownModel is a model the account does not have, UnknownEndpoint a
	// path the provider does not serve, such as that of a wrong baseUrl.
	UnknownModel    Failure = "unknown model"
	UnknownEndpoint Failure = "unknown endpoint"
	// ContextExceeded is an input longer than the model's context window.
	ContextExceeded Failure = "context exceeded"
	// Invalid is a request the provider does not understand.
	Invalid Failure = "invalid"
	// TooLarge is a request body over the provider's limit.
	TooLarge Failure = "too large"
	// PolicyRefused is a prompt that the provider refuses for its content
	// policy with an error status, which openai alone documents. The others
	// refuse within an answer: see StopRefused and StopBlocked.
	PolicyRefused Failure = "policy refused"
)

// form is how a dialect reports a Failure.
type form struct {
	failure Failure
	status  int
	// kind is the type of the error as the dialect names it, code the narrower
	// name beside it; "" for a dialect without one.
	kind, code string
	message    string
}

// name is what Answer.Code selects f by.
func (f form) name() string {
	if f.code != "" {
		return f.code
	}
	return f.kind
}

// forms returns the errors of the dialect d, the default of a class first
// among the forms of that class.
func forms(d v1alpha1.AIDialect) []form {
	switch d {
	case v1alpha1.AIDialectOpenAI:
		// https://developers.openai.com/api/docs/guides/error-codes and
		// https://developers.openai.com/api/docs/guides/rate-limits; a body
		// is https://github.com/openai/openai-python/blob/main/src/openai/types/shared/error_object.py
		return []form{
			{RateLimited, http.StatusTooManyRequests, "rate_limit_error", "rate_limit_exceeded", "Rate limit reached for requests"},
			{RateLimited, http.StatusTooManyRequests, "rate_limit_error", "slow_down", "Your request rate increased too quickly."},
			{SpendCapped, http.StatusTooManyRequests, "insufficient_quota", "organization_spend_limit_exceeded", "Organization spend limit reached"},
			{SpendCapped, http.StatusTooManyRequests, "insufficient_quota", "project_spend_limit_exceeded", "Project spend limit reached"},
			{SpendCapped, http.StatusTooManyRequests, "insufficient_quota", "credit_balance_exhausted", "Credit balance exhausted"},
			{Overloaded, http.StatusServiceUnavailable, "service_unavailable_error", "server_is_overloaded", "The model is temporarily overloaded."},
			{Broken, http.StatusInternalServerError, "server_error", "server_error", "The server had an error while processing your request"},
			{Unauthenticated, http.StatusUnauthorized, "invalid_request_error", "invalid_api_key", "Incorrect API key provided."},
			{Forbidden, http.StatusForbidden, "request_forbidden", "unsupported_country_region_territory", "Country, region, or territory not supported"},
			{UnknownModel, http.StatusNotFound, "invalid_request_error", "model_not_found", "The model does not exist or you do not have access to it."},
			{UnknownEndpoint, http.StatusNotFound, "invalid_request_error", "", "Invalid URL"},
			{ContextExceeded, http.StatusBadRequest, "invalid_request_error", "context_length_exceeded", "Your input exceeds the context window of this model."},
			{Invalid, http.StatusBadRequest, "invalid_request_error", "", "The request is invalid."},
			{Invalid, http.StatusBadRequest, "invalid_request_error", "previous_response_not_found", "Previous response not found."},
			{TooLarge, http.StatusRequestEntityTooLarge, "invalid_request_error", "", "The request body is too large."},
			{PolicyRefused, http.StatusBadRequest, "invalid_request_error", "invalid_prompt", "Invalid prompt: your prompt was flagged as potentially violating our usage policy."},
			{PolicyRefused, http.StatusForbidden, "invalid_request_error", "misalignment_policy_violation", "The request was stopped by a safety check."},
		}
	case v1alpha1.AIDialectAnthropic:
		// https://platform.claude.com/docs/en/api/errors and, for the spend
		// cap, https://platform.claude.com/docs/en/api/rate-limits
		return []form{
			{RateLimited, http.StatusTooManyRequests, "rate_limit_error", "", "This request would exceed your organization's rate limit."},
			{SpendCapped, http.StatusTooManyRequests, "rate_limit_error", "enforced_spend_limit_reached", "You have reached your API usage limits."},
			{SpendCapped, http.StatusPaymentRequired, "billing_error", "", "There is an issue with your billing or payment information."},
			{Overloaded, statusOverloaded, "overloaded_error", "", "Overloaded"},
			{Broken, http.StatusInternalServerError, "api_error", "", "Internal server error"},
			{TimedOut, http.StatusGatewayTimeout, "timeout_error", "", "The request timed out while processing."},
			{Unauthenticated, http.StatusUnauthorized, "authentication_error", "", "invalid x-api-key"},
			{Forbidden, http.StatusForbidden, "permission_error", "", "Your API key does not have permission to use the specified resource."},
			{UnknownModel, http.StatusNotFound, "not_found_error", "", "model: claude-unknown"},
			{UnknownEndpoint, http.StatusNotFound, "not_found_error", "", "Not found"},
			{ContextExceeded, http.StatusBadRequest, "invalid_request_error", "", "prompt is too long"},
			{Invalid, http.StatusBadRequest, "invalid_request_error", "", "The request is invalid."},
			{TooLarge, http.StatusRequestEntityTooLarge, "request_too_large", "", "Request exceeds the maximum allowed number of bytes."},
		}
	case v1alpha1.AIDialectGemini:
		// The google.rpc.Status of https://google.aip.dev/193 in the JSON form
		// of https://cloud.google.com/apis/design/errors
		return []form{
			{RateLimited, http.StatusTooManyRequests, "RESOURCE_EXHAUSTED", "", "Resource has been exhausted (e.g. check quota)."},
			{Overloaded, http.StatusServiceUnavailable, "UNAVAILABLE", "", "The model is overloaded. Please try again later."},
			{Broken, http.StatusInternalServerError, "INTERNAL", "", "An internal error has occurred."},
			{TimedOut, http.StatusGatewayTimeout, "DEADLINE_EXCEEDED", "", "The request did not finish within the deadline."},
			{Unauthenticated, http.StatusUnauthorized, "UNAUTHENTICATED", "", "Request had invalid authentication credentials."},
			{Forbidden, http.StatusForbidden, "PERMISSION_DENIED", "", "Your API key lacks permission for this resource."},
			{UnknownModel, http.StatusNotFound, "NOT_FOUND", "", "The specified model was not found."},
			{UnknownEndpoint, http.StatusNotFound, "NOT_FOUND", "", "The requested URL was not found on this server."},
			{ContextExceeded, http.StatusBadRequest, "INVALID_ARGUMENT", "", "The input token count exceeds the maximum number of tokens allowed."},
			{Invalid, http.StatusBadRequest, "INVALID_ARGUMENT", "", "Request contains an invalid argument."},
		}
	case v1alpha1.AIDialectBedrock:
		// https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_ConverseStream.html,
		// https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_InvokeModel.html
		// and https://docs.aws.amazon.com/bedrock/latest/APIReference/CommonErrors.html
		return []form{
			{RateLimited, http.StatusTooManyRequests, "ThrottlingException", "", "Too many requests, please wait before trying again."},
			{Overloaded, http.StatusServiceUnavailable, "ServiceUnavailableException", "", "The service isn't currently available."},
			{Overloaded, http.StatusTooManyRequests, "ModelNotReadyException", "", "The model specified in the request is not ready to serve inference requests."},
			{Broken, http.StatusInternalServerError, "InternalServerException", "", "An internal server error occurred."},
			{ModelFailed, http.StatusFailedDependency, "ModelErrorException", "", "The request failed due to an error while processing the model."},
			{TimedOut, http.StatusRequestTimeout, "ModelTimeoutException", "", "The request took too long to process."},
			{Unauthenticated, http.StatusForbidden, "UnrecognizedClientException", "", "The security token included in the request is invalid."},
			{Unauthenticated, http.StatusForbidden, "ExpiredTokenException", "", "The security token included in the request is expired."},
			{Forbidden, http.StatusForbidden, "AccessDeniedException", "", "The request is denied because you do not have sufficient permissions to perform the requested action."},
			{UnknownModel, http.StatusNotFound, "ResourceNotFoundException", "", "The specified resource ARN was not found."},
			{UnknownEndpoint, http.StatusNotFound, "UnknownOperationException", "", "The action or operation requested is not valid."},
			{ContextExceeded, http.StatusBadRequest, "ValidationException", "", "Input is too long for requested model."},
			{Invalid, http.StatusBadRequest, "ValidationException", "", "The input fails to satisfy the constraints specified by the service."},
		}
	case v1alpha1.AIDialectMistral:
		// https://docs.mistral.ai/resources/error-glossary
		return []form{
			{RateLimited, http.StatusTooManyRequests, "rate_limited", "1300", "Rate limit exceeded"},
			{SpendCapped, http.StatusPaymentRequired, "billing_customer_monthly_spending_limit_reached", "2300", "Customer monthly spending limit reached. Increase your limit to restore access."},
			{SpendCapped, http.StatusPaymentRequired, "billing_wallet_depleted", "2308", "Out of credits. Top up your balance to restore access."},
			{Overloaded, http.StatusTooManyRequests, "backend_out_of_capacity", "3505", "Not enough capacity available for this request, please retry later."},
			{Broken, http.StatusInternalServerError, "internal_server_error", "1000", "Service unavailable."},
			{Broken, http.StatusServiceUnavailable, "unreachable_backend", "1100", "Internal server error"},
			{Unauthenticated, http.StatusUnauthorized, "", "", "Invalid API Key"},
			{Forbidden, http.StatusForbidden, "billing_organization_inactive", "2305", "Organization is inactive."},
			{UnknownModel, http.StatusBadRequest, "invalid_model", "1500", "Invalid model."},
			{UnknownEndpoint, http.StatusNotFound, "", "", "Not Found"},
			{ContextExceeded, http.StatusBadRequest, "invalid_request_prompt_too_long", "3059", "Prompt exceeds the maximum context length"},
			{Invalid, http.StatusUnprocessableEntity, "value_error", "", "Extra inputs are not permitted"},
			{Invalid, http.StatusBadRequest, "invalid_request_invalid_args", "3051", "Invalid arguments"},
		}
	case v1alpha1.AIDialectOllama:
		// https://docs.ollama.com/api/errors, and for a text to embed with truncate:
		// false https://github.com/ollama/ollama/blob/main/server/routes.go
		return []form{
			{RateLimited, http.StatusTooManyRequests, "", "", "too many requests"},
			{SpendCapped, http.StatusPaymentRequired, "", "", "required usage credits are depleted"},
			{Overloaded, http.StatusServiceUnavailable, "", "", "server busy, please try again. maximum pending requests exceeded"},
			{Broken, http.StatusInternalServerError, "", "", "the model failed to generate a response"},
			{ModelFailed, http.StatusBadGateway, "", "", "the model cannot be reached"},
			{Unauthenticated, http.StatusUnauthorized, "", "", "unauthorized"},
			{Forbidden, http.StatusForbidden, "", "", "insufficient permissions"},
			{UnknownModel, http.StatusNotFound, "", "", "model not found"},
			{UnknownEndpoint, http.StatusNotFound, "", "", "404 page not found"},
			{ContextExceeded, http.StatusBadRequest, "", "", "the input length exceeds the context length"},
			{Invalid, http.StatusBadRequest, "", "", "invalid request"},
			{TooLarge, http.StatusRequestEntityTooLarge, "", "", "request body too large"},
		}
	default:
		return nil
	}
}

// statusOverloaded is the status of Anthropic's overloaded_error, which HTTP
// does not register.
const statusOverloaded = 529

// formOf returns the form in which the dialect d reports f: the first of its
// class, or the one that code names.
func formOf(d v1alpha1.AIDialect, f Failure, code string) (form, error) {
	var of []form
	for _, x := range forms(d) {
		if x.failure == f {
			of = append(of, x)
		}
	}
	if len(of) == 0 {
		return form{}, fmt.Errorf("%s documents no error for the failure %q", d, f)
	}
	if code == "" {
		return of[0], nil
	}
	if i := slices.IndexFunc(of, func(x form) bool { return x.name() == code }); i >= 0 {
		return of[i], nil
	}
	return form{}, fmt.Errorf("%s documents no code %q for the failure %q", d, code, f)
}

// errorBody returns the body of the answer f to q, and the header fields the
// dialect sends beside it. id names the request.
func (f form) errorBody(d v1alpha1.AIDialect, q *request, id string) (object, http.Header) {
	h := http.Header{}
	switch d {
	case v1alpha1.AIDialectAnthropic:
		h.Set("Request-Id", id)
		return object{{"type", "error"}, {"error", f.anthropic()}, {"request_id", id}}, h
	case v1alpha1.AIDialectGemini:
		return f.google(), h
	case v1alpha1.AIDialectBedrock:
		h.Set("X-Amzn-Requestid", id)
		h.Set("X-Amzn-Errortype", f.kind)
		return object{{"message", f.message}}, h
	case v1alpha1.AIDialectMistral:
		return f.mistral(), h
	case v1alpha1.AIDialectOllama:
		if q == nil || q.wire != wireChat {
			return object{{"error", f.message}}, h
		}
		return f.openAI(d), h
	default:
		h.Set("X-Request-Id", id)
		return f.openAI(d), h
	}
}

// openAI is the error object of openai and of the /v1/ surface of ollama,
// which gives its errors the types of
// https://github.com/ollama/ollama/blob/main/openai/openai.go
func (f form) openAI(d v1alpha1.AIDialect) object {
	kind := f.kind
	if d == v1alpha1.AIDialectOllama {
		switch f.status {
		case http.StatusBadRequest:
			kind = "invalid_request_error"
		case http.StatusNotFound:
			kind = "not_found_error"
		default:
			kind = "api_error"
		}
	}
	return object{{"error", object{
		{"message", f.message}, {"type", kind}, {"param", nil}, {"code", orNull(f.code != "", f.code)},
	}}}
}

// anthropic is the error member of an Anthropic error.
func (f form) anthropic() object {
	return object{
		{"type", f.kind},
		{"message", f.message},
		{"details", where(f.code != "", object{{"error_code", f.code}})},
	}
}

// google is the error of a Google API.
func (f form) google() object {
	return object{{"error", object{{"code", f.status}, {"message", f.message}, {"status", f.kind}}}}
}

// mistral is the error of mistral, which answers a missing key, a path and a
// field it does not know with bodies of their own.
func (f form) mistral() object {
	switch f.status {
	case http.StatusUnauthorized, http.StatusNotFound:
		return object{{"detail", f.message}}
	case http.StatusUnprocessableEntity:
		return object{{"detail", []object{{{"type", f.kind}, {"loc", []string{"body"}}, {"msg", f.message}}}}}
	default:
		return object{
			{"object", "error"},
			{"message", f.message},
			{"type", f.kind},
			{"param", nil},
			{"code", f.code},
			{"raw_status_code", f.status},
		}
	}
}

// exception is the name under which the event stream of w, an API of bedrock, reports
// f, and whether its operation declares one
// (https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_ConverseStreamOutput.html,
// https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_ResponseStream.html).
func (f form) exception(w wire) (string, bool) {
	if f.failure == ModelFailed {
		return "modelStreamErrorException", true
	}
	name := strings.ToLower(f.kind[:1]) + f.kind[1:]
	switch f.kind {
	case "ThrottlingException", "ServiceUnavailableException", "InternalServerException", "ValidationException":
		return name, true
	case "ModelTimeoutException":
		return name, w == wireInvoke
	default:
		return "", false
	}
}
