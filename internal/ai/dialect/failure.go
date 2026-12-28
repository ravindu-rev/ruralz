// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"bytes"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// FailureClass is a row of the fallback trigger matrix in
// docs/architecture/06-ai-llm-gateway.md "Provider Fallback".
type FailureClass uint8

// The classes.
const (
	// FailureInvalid is a request that the provider refuses for what it is.
	// No other candidate gets it.
	FailureInvalid FailureClass = iota + 1
	// FailureConnect is a connection that failed before any header field
	// came back. Nothing in this package reports it.
	FailureConnect
	// FailureRateLimit is a limit on requests or tokens in a time.
	FailureRateLimit
	// FailureSpendCap is an account out of credit or at a limit on spend.
	FailureSpendCap
	// FailureServer is an error on the side of the provider.
	FailureServer
	// FailurePreContent is an error that a stream reports, or a timeout,
	// before any content.
	FailurePreContent
	// FailureCredential is a credential the provider does not take, or an
	// account that may not use the model.
	FailureCredential
	// FailureContextWindow is an input too long for the model.
	FailureContextWindow
	// FailureContentPolicy is a refusal for the content policy of the
	// provider.
	FailureContentPolicy
	// FailureUnknownModel is a model that the provider does not have, or not
	// for the account: the fault of the candidate, not of the request.
	FailureUnknownModel
)

// String returns the class as the error_class label of
// ruralz_ai_fallbacks_total names it
// (docs/architecture/10-observability.md "AI metrics"), and invalid for the
// one class that never falls back.
func (c FailureClass) String() string {
	switch c {
	case FailureInvalid:
		return "invalid"
	case FailureConnect:
		return "connect"
	case FailureRateLimit:
		return "rate_limit"
	case FailureSpendCap:
		return "spend_cap"
	case FailureServer:
		return "server_error"
	case FailurePreContent:
		return "pre_content"
	case FailureCredential:
		return "credential"
	case FailureContextWindow:
		return "context_window"
	case FailureContentPolicy:
		return "content_policy"
	case FailureUnknownModel:
		return "unknown_model"
	default:
		return "unknown"
	}
}

// Label returns the index of the class among the error_class values of
// ruralz_ai_fallbacks_total, which emit.AIModelMetrics.Fallback counts it by,
// and -1 for FailureInvalid, after which no Provider Fallback comes.
func (c FailureClass) Label() int {
	if c < FailureConnect || c > FailureUnknownModel {
		return -1
	}
	return int(c - FailureConnect)
}

// Failure is an error of a provider: an answer with an error status, or an
// event of a stream that reports one.
type Failure struct {
	Class FailureClass
	// Status is the HTTP status of the answer, or the one that an event
	// states, and 0 where there is none.
	Status int
	// Code is the provider's own word for the error, such as
	// context_length_exceeded, and "" where it gave none that is a plain
	// word. The sentence beside it may quote the request, so it is left out
	// for good.
	Code string

	// The provider asks to be left alone for delay, or until a time.
	stated bool
	delay  time.Duration
	until  time.Time
}

// maxCooldown bounds what a provider can ask for: a spend cap may last for
// the rest of a month, and nothing lasts longer than a year.
const maxCooldown = 366 * 24 * time.Hour

// Cooldown returns how long from now on the provider asks to be left alone,
// and false where it does not say.
func (f *Failure) Cooldown(now time.Time) (time.Duration, bool) {
	wait := f.delay
	if !f.until.IsZero() {
		wait = f.until.Sub(now)
	}
	return min(max(wait, 0), maxCooldown), f.stated
}

// Classify reads the error that an answer with an error status holds. body
// may be cut off or empty: what cannot be read is left to the status. It takes
// at most 1 MiB beside the body, and a body that needs more cannot be read.
func (f Format) Classify(status int, header http.Header, body []byte) *Failure {
	w := readErrorBody(body)
	// Bedrock names the exception in a header field of its own, with a URL
	// behind it.
	if name := header.Get("X-Amzn-Errortype"); name != "" {
		w.word([]byte(name))
	}
	class, code := w.class(f.Dialect, status)
	if class == 0 {
		class = statusClass(status)
	}
	out := &Failure{Class: class, Status: status, Code: code}
	out.wait(header, w)
	return out
}

// streamFailure returns the failure that an event of a stream with the
// words w reports. An error on the side of the provider is
// FailurePreContent there: the attempt has cost input already, so the same
// candidate is not tried again.
func (f Format) streamFailure(w *errorWords) *Failure {
	class, code := w.class(f.Dialect, w.status)
	if class == 0 && (w.status >= 400 && w.status < 500 && statusClass(w.status) == FailureInvalid || w.any(invalidWords)) {
		class = FailureInvalid
	}
	if class == 0 || class == FailureServer {
		class = FailurePreContent
	}
	out := &Failure{Class: class, Status: w.status, Code: code}
	out.wait(nil, w)
	return out
}

// statusClass returns the class of an error that nothing but its status
// tells apart.
func statusClass(status int) FailureClass {
	switch {
	case status == http.StatusUnauthorized, status == http.StatusForbidden:
		return FailureCredential
	case status == http.StatusPaymentRequired:
		return FailureSpendCap
	case status == http.StatusTooManyRequests:
		return FailureRateLimit
	case status == http.StatusRequestEntityTooLarge:
		return FailureContextWindow
	case status == http.StatusRequestTimeout, status == statusClientClosed:
		// The provider gave up on the request, or lost it on the way.
		return FailureServer
	case status >= 400 && status < 500:
		return FailureInvalid
	default:
		return FailureServer
	}
}

// statusClientClosed is what Google and Ollama answer when a request was
// canceled underway. The Node reads no answer to one it canceled itself.
const statusClientClosed = 499

// The words with which providers name an error, by class. A list holds
// types, codes, statuses and names of exceptions side by side, since no
// provider uses the word of another for something else
// (https://developers.openai.com/api/docs/guides/error-codes,
// https://platform.claude.com/docs/en/api/errors,
// https://aistudio.google.com/docs/api-errors,
// https://docs.aws.amazon.com/bedrock/latest/userguide/troubleshooting-api-error-codes.html,
// https://docs.aws.amazon.com/bedrock/latest/APIReference/CommonErrors.html,
// https://docs.mistral.ai/resources/error-glossary).
//
// One word is in no list, since the status beside it says more: api_error is an
// error of its own to Anthropic, which has a status for that alone, and to Ollama
// any error but a bad request and a model that is not there, such as a rate limit
// (https://github.com/ollama/ollama/blob/main/openai/openai.go).
const (
	policyWords = "content_filter content_filtered ResponsibleAIPolicyViolation"
	spendWords  = "insufficient_quota credit_balance_exhausted organization_spend_limit_exceeded " +
		"project_spend_limit_exceeded api_key_spend_limit_exceeded organization_usage_limit_exceeded " +
		"enforced_spend_limit_reached contract_spend_limit_reached linked_organization_spend_limit_reached " +
		"billing_error"
	contextWords = "context_length_exceeded invalid_request_prompt_too_long request_too_large"
	// AWS names a model that its Region does not have, or that has reached the
	// end of its life, as any other resource, and Azure a deployment of one.
	modelWords      = "model_not_found invalid_model ResourceNotFoundException DeploymentNotFound"
	credentialWords = "authentication_error permission_error invalid_api_key API_KEY_INVALID " +
		"UNAUTHENTICATED PERMISSION_DENIED FAILED_PRECONDITION " +
		"AccessDeniedException ExpiredToken ExpiredTokenException IncompleteSignature " +
		"InvalidClientTokenId InvalidSignatureException MissingAuthenticationToken NotAuthorized " +
		"OptInRequired UnrecognizedClientException"
	rateWords = "rate_limit_error rate_limit_exceeded rate_limited slow_down backend_out_of_capacity " +
		"RESOURCE_EXHAUSTED Throttling ThrottlingException throttlingException " +
		"ServiceQuotaExceededException ModelNotReadyException"
	serverWords = "server_error timeout_error overloaded_error service_unavailable_error " +
		"server_is_overloaded internal_server_error unreachable_backend vector_store_timeout " +
		"INTERNAL UNAVAILABLE DEADLINE_EXCEEDED UNKNOWN ABORTED CANCELLED " + //nolint:misspell // the word of the APIs of Google.
		"InternalFailure InternalServerException internalServerException ModelErrorException " +
		"ModelTimeoutException modelStreamErrorException ServiceUnavailable " +
		"ServiceUnavailableException serviceUnavailableException"
	invalidWords = "invalid_request_error invalid_prompt invalid_image INVALID_ARGUMENT NOT_FOUND " +
		"not_found_error ValidationException validationException"
	// missingWords stand for a 404, whatever it is that is not there.
	missingWords = "not_found_error NOT_FOUND"
)

// class returns the class that the words and the sentence of an error stand
// for, with the word that says so, and 0 where only its status can tell. A
// word for one certain cause comes before one for many: Anthropic reports a
// spend cap as a rate_limit_error with a code beside it. Without a cause it
// returns the first word there is.
func (w *errorWords) class(d v1alpha1.AIDialect, status int) (FailureClass, string) {
	find := func(match func(string) bool) (string, bool) {
		for _, word := range w.words {
			if match(word) {
				return word, true
			}
		}
		return "", false
	}
	in := func(names string) func(string) bool {
		return func(word string) bool { return has(names, word) }
	}
	first := ""
	if len(w.words) > 0 {
		first = w.words[0]
	}
	if word, ok := find(func(word string) bool {
		// OpenAI names each policy it blocks for, as in bio_policy or
		// misalignment_policy_violation, and adds others.
		return has(policyWords, word) || strings.HasSuffix(word, "_policy") || strings.HasSuffix(word, "_policy_violation")
	}); ok {
		return FailureContentPolicy, word
	}
	if word, ok := find(in("invalid_prompt")); ok && w.contains("policy") {
		// This code of Responses means a policy block or an input error, and
		// the sentence says which.
		return FailureContentPolicy, word
	}
	if word, ok := find(func(word string) bool {
		return has(spendWords, word) || d == v1alpha1.AIDialectMistral && strings.HasPrefix(word, "billing_")
	}); ok {
		return FailureSpendCap, word
	}
	if w.starts(spendSentences) {
		return FailureSpendCap, first
	}
	if word, ok := find(in(contextWords)); ok {
		return FailureContextWindow, word
	}
	if w.contains(contextSentences) {
		return FailureContextWindow, first
	}
	if status == http.StatusPaymentRequired {
		return FailureSpendCap, first
	}
	if word, ok := find(in(modelWords)); ok {
		return FailureUnknownModel, word
	}
	if w.contains(modelSentences) || (status == http.StatusNotFound || w.any(missingWords)) && w.contains("model") {
		return FailureUnknownModel, first
	}
	for _, c := range []struct {
		class FailureClass
		names string
	}{{FailureCredential, credentialWords}, {FailureRateLimit, rateWords}, {FailureServer, serverWords}} {
		if word, ok := find(in(c.names)); ok {
			return c.class, word
		}
	}
	return 0, first
}

// Sentences with which an error says what its words do not, in lower case
// and separated by line feeds.
const (
	// A limit on spend that the customer of Anthropic has set is an
	// invalid_request_error
	// (https://platform.claude.com/docs/en/api/rate-limits#setting-your-own-spend-limit).
	spendSentences = "you have reached your specified api usage limits\n" +
		"you have reached your specified workspace api usage limits"
	// An input over the context window is one more invalid request to
	// Anthropic, Google, Bedrock and Ollama.
	contextSentences = "prompt is too long\n" +
		"input is too long\n" +
		"context is too long\n" +
		"exceed context limit\n" +
		"exceeds the context length\n" +
		"maximum context length\n" +
		"input token limit\n" +
		"maximum number of tokens allowed"
	// Bedrock calls a model that it does not know an invalid request.
	modelSentences = "model identifier is invalid"
)

// errorWords is what the body of an error says.
type errorWords struct {
	// words are its types, codes, statuses and reasons, in their order.
	words []string
	// message are its sentences in lower case, separated by line feeds.
	message []byte
	status  int
	// retry is what google.rpc.RetryInfo asks for.
	retry    time.Duration
	hasRetry bool
}

// starts reports whether the message starts with one of the sentences.
func (w *errorWords) starts(sentences string) bool {
	for s := range strings.SplitSeq(sentences, "\n") {
		if bytes.HasPrefix(w.message, []byte(s)) {
			return true
		}
	}
	return false
}

// contains reports whether the message contains one of them.
func (w *errorWords) contains(sentences string) bool {
	for s := range strings.SplitSeq(sentences, "\n") {
		if bytes.Contains(w.message, []byte(s)) {
			return true
		}
	}
	return false
}

// any reports whether one of the words is in names.
func (w *errorWords) any(names string) bool {
	for _, word := range w.words {
		if has(names, word) {
			return true
		}
	}
	return false
}

// word adds a word. AWS writes the name of an exception with a namespace
// before it, com.amazon.coral.service#ThrottlingException, or a URL behind
// it. Words that every error has say nothing.
func (w *errorWords) word(s []byte) {
	if i := bytes.LastIndexByte(s, '#'); i >= 0 {
		s = s[i+1:]
	}
	s, _, _ = bytes.Cut(s, []byte(":"))
	if len(s) > 0 && len(s) <= 64 && len(w.words) < errorNames && plainWord(s) && !has("error failed response.failed", s) {
		w.words = append(w.words, string(s))
	}
}

// Bounds of what is read of an error: how deep its objects nest, how many
// entries of a list and how many words count, how much of a sentence, and how
// much memory the index of the body of one may take. None has a body that comes
// near that.
const (
	errorDepth   = 4
	errorEntries = 16
	errorNames   = 32
	errorText    = 1 << 10
	errorCost    = 1 << 20
)

// readErrorBody reads the body of an error, whatever shape its provider
// gives it: {"error": {...}} of OpenAI, Anthropic and Google, the same in an
// array where Google streams, {"error": "..."} of Ollama, {"message": ...}
// of AWS and Mistral and {"detail": ...} of Mistral.
func readErrorBody(body []byte) *errorWords {
	w := new(errorWords)
	var x jsonval.Index
	if _, err := openText(&x, body, &budget{max: errorCost}); err == nil {
		w.read(&x, 0, 0)
	}
	return w
}

// read reads the error at p.
func (w *errorWords) read(x *jsonval.Index, p jsonval.Pos, depth int) {
	if depth > errorDepth {
		return
	}
	switch x.Kind(p) {
	case jsonval.KindString:
		w.sentence(x, p)
	case jsonval.KindArrayStart:
		for i, e := range x.Elements(p) {
			if i == errorEntries {
				return
			}
			w.read(x, e, depth+1)
		}
	case jsonval.KindObjectStart:
		for k, v := range x.Members(p) {
			w.member(x, k, v, depth)
		}
	default:
	}
}

// member reads the member of an error object that has the name k and the value
// v.
func (w *errorWords) member(x *jsonval.Index, k, v jsonval.Pos, depth int) {
	var buf [maxWord]byte
	switch string(wordAt(x, k, &buf)) {
	case "type", "__type", "reason", "error_code", "code", "status", "raw_status_code", "originalStatusCode":
		if n, ok := x.Int(v); ok {
			if n >= 400 && n < 600 && w.status == 0 {
				w.status = int(n)
			}
			return
		}
		if x.Kind(v) == jsonval.KindString {
			var buf [errorText]byte
			w.word(headOf(x, v, &buf))
		}
	case "message", "Message", "msg", "originalMessage":
		w.read(x, v, depth+1)
	case "error", "details", "detail", "response":
		w.read(x, v, depth+1)
	case "retryDelay":
		// The JSON form of a protobuf Duration: 34.074824224s.
		if d, err := time.ParseDuration(string(wordAt(x, v, &buf))); err == nil && d >= 0 {
			w.retry, w.hasRetry = d, true
		}
	default:
	}
}

// sentence keeps the start of the string at p, unless those before it have
// filled the message.
func (w *errorWords) sentence(x *jsonval.Index, p jsonval.Pos) {
	if len(w.message) >= errorText {
		return
	}
	var buf [errorText]byte
	text := bytes.TrimSpace(headOf(x, p, &buf))
	switch {
	case len(text) == 0:
		return
	case w.message == nil:
		w.message = make([]byte, 0, 2*errorText)
	default:
		w.message = append(w.message, '\n')
	}
	lower(text)
	w.message = append(w.message, text...)
}

// headOf returns the start of what the string at p reads as, in buf.
func headOf(x *jsonval.Index, p jsonval.Pos, buf *[errorText]byte) []byte {
	raw := x.Raw(p)
	raw = raw[1 : len(raw)-1]
	return jsonval.AppendUnescaped(buf[:0], raw[:cutRaw(raw, min(len(raw), len(buf)))])
}

// wait finds out how long the provider asks to be left alone. OpenAI says so
// in retry-after-ms or retry-after, whose value is a number of seconds or a
// date, the others in retry-after. Where Anthropic leaves it out, the limits
// that have nothing remaining say when they are back in full
// (https://platform.claude.com/docs/en/api/rate-limits#response-headers).
// The x-ratelimit-reset-* fields of OpenAI are no such advice
// (https://developers.openai.com/api/docs/guides/rate-limits).
func (f *Failure) wait(header http.Header, w *errorWords) {
	if d, ok := delay(header.Get("Retry-After-Ms"), time.Millisecond); ok {
		f.delay, f.stated = d, true
		return
	}
	after := strings.TrimSpace(header.Get("Retry-After"))
	if d, ok := delay(after, time.Second); ok {
		f.delay, f.stated = d, true
		return
	}
	if at, err := http.ParseTime(after); err == nil {
		f.until, f.stated = at, true
		return
	}
	if f.Class == FailureRateLimit {
		for _, limit := range []string{"Requests", "Tokens", "Input-Tokens", "Output-Tokens"} {
			name := "Anthropic-Ratelimit-" + limit
			at, err := time.Parse(time.RFC3339, header.Get(name+"-Reset"))
			if err == nil && header.Get(name+"-Remaining") == "0" && at.After(f.until) {
				f.until, f.stated = at, true
			}
		}
	}
	if !f.stated && w.hasRetry {
		f.delay, f.stated = w.retry, true
	}
}

// delay reads a number of units, which may have a fraction.
func delay(s string, unit time.Duration) (time.Duration, bool) {
	v, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil || math.IsNaN(v) || v < 0 {
		return 0, false
	}
	return time.Duration(min(v*float64(unit), float64(maxCooldown))), true
}
