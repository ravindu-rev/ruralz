// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"bytes"
	"math"
	"net/http"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect/eventstream"
	"github.com/ravindu-rev/ruralz/internal/problem"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Problem returns the body with which the Node itself answers a request for the
// endpoint that it refuses or cannot serve, and the header fields that the API
// has beside it, if any. Its Content-Type is problem.ContentType. field is the
// Refusal.Field of a refused request, and "" for anything else.
//
// The body is the problem document p, and in front of its members stand those
// in which the API itself puts an error, for the SDK of a provider reads no
// others (docs/architecture/06-ai-llm-gateway.md "Error answers"): error for
// OpenAI, Anthropic, Google and Ollama, message for AWS, and either for Mistral.
// They say the title, the detail and the code of p in one sentence.
//
// Reader.Problem and Translator.Problem say the same in a stream.
func (e Endpoint) Problem(p problem.Problem, field string) (extra http.Header, body []byte) {
	if e.API.aws() {
		extra = http.Header{"X-Amzn-Errortype": {awsError(p.Status)}}
	}
	return extra, e.problem(p, field, nil)
}

// Sent tells r that the client has got e, or what a Policy has made of it: the
// frame of Problem follows it then, and stands for the one behind it.
func (r *Reader) Sent(e *Event) { r.sent = e.sequence }

// Problem returns the frame with which the Node ends the stream that r reads,
// behind the events that Sent was told of, and nil where the API has no way to
// say it any more: in an answer that is one JSON document and behind the end of a
// JSON array. The client then sees the answer cut off.
//
// The frame says what Endpoint.Problem says, in an event of the name error, a
// line, an exception or one more element of the array. The SDKs of Google read
// an error in the data of an event that has no name, and make nothing of an
// event with one, so that of the Gemini API has none
// (https://github.com/googleapis/js-genai/blob/main/src/_api_client.ts,
// https://github.com/googleapis/python-genai/blob/main/google/genai/_api_client.py).
func (r *Reader) Problem(p problem.Problem) []byte {
	e := Endpoint{Dialect: r.format.Dialect, API: r.format.API}
	switch r.framing {
	case FramingSSE:
		name, next := "event: "+errorEvent+"\n", (*int64)(nil)
		switch e.API {
		case APIGemini:
			name = ""
		case APIResponses:
			n := r.sent
			if n < math.MaxInt64 {
				n++
			}
			next = &n
		default:
		}
		return joined(r.lacks, name, "data: ", e.problem(p, "", next), "\n\n")
	case FramingLines:
		return joined(r.lacks, "", "", e.problem(p, "", nil), "\n")
	case FramingArray:
		if r.closed {
			return nil
		}
		return joined("", ",", "", e.problem(p, "", nil), "]")
	case FramingEvents:
		m := eventstream.Message{Payload: e.problem(p, "", nil)}
		for _, h := range [][2]string{
			{eventstream.HeaderExceptionType, e.API.streamException(p.Status)},
			{eventstream.HeaderContentType, "application/json"},
			{eventstream.HeaderMessageType, "exception"},
		} {
			m.HeaderBlock, _ = eventstream.AppendHeader(m.HeaderBlock, h[0], h[1])
		}
		frame, _ := eventstream.Append(nil, m)
		return frame
	default:
		return nil
	}
}

// Sent is Reader.Sent for the client of the façade.
func (t *Translator) Sent(e *Event) { t.sends().Sent(e) }

// Problem is Reader.Problem for the client of the façade.
func (t *Translator) Problem(p problem.Problem) []byte { return t.sends().Problem(p) }

// sends returns the Reader of the stream that the client gets.
func (t *Translator) sends() *Reader {
	if t.passes() && !t.whole() {
		return t.in
	}
	return t.out
}

// joined returns the frame around doc.
func joined(lacks, name, field string, doc []byte, end string) []byte {
	out := make([]byte, 0, len(lacks)+len(name)+len(field)+len(doc)+len(end))
	out = append(append(append(out, lacks...), name...), field...)
	return append(append(out, doc...), end...)
}

// lacks returns the line ends that the frame of a stream has come without. Only
// the last one can: every other is a frame because it has them.
func lacks(framing Framing, frame []byte) string {
	const twice = "\n\n"
	switch framing {
	case FramingSSE:
		ends := 0
		for ends < len(twice) {
			rest := bytes.TrimSuffix(bytes.TrimSuffix(frame, []byte("\n")), []byte("\r"))
			if len(rest) == len(frame) {
				break
			}
			frame = rest
			ends++
		}
		return twice[ends:]
	case FramingLines:
		if len(bytes.TrimSpace(frame)) > 0 && frame[len(frame)-1] != '\n' {
			return "\n"
		}
		return ""
	default:
		return ""
	}
}

// problem returns the problem document p with the members of the API in front.
// sequence is the number of an event of a stream of Responses.
func (e Endpoint) problem(p problem.Problem, field string, sequence *int64) []byte {
	said := p.Title
	if p.Detail != "" {
		said += ": " + p.Detail
	}
	said += " (" + p.Code + ")"
	w := &writer{}
	w.held = w.names[:0]
	// What the caller has written is no reason to say nothing, so a byte that is
	// no UTF-8 is replaced, as the problem document has it.
	text := func(name, s string) { w.field(name).text(func() { w.lossy([]byte(s)) }) }
	param := func() {
		if field == "" {
			w.field("param").null()
			return
		}
		text("param", field)
	}
	w.object(func() {
		switch e.API {
		case APIMessages:
			w.field("type").string("error")
			w.field("error").object(func() {
				w.field("type").string(anthropicError(p.Status))
				text("message", said)
				w.field("details").object(func() { text("error_code", p.Code) })
			})
			text("request_id", p.RequestID)
		case APIGemini:
			w.field("error").object(func() {
				w.field("code").int(int64(p.Status))
				text("message", said)
				w.field("status").string(googleError(p.Status))
			})
		case APIConverse, APIInvoke:
			text("message", said)
		case APIOllama:
			text("error", said)
		default:
			// Chat Completions and Responses, and an API that is not known.
			mistral := e.Dialect == v1alpha1.AIDialectMistral
			typ := openAIError(p.Status)
			if mistral {
				typ = mistralError(p.Status)
			}
			w.field("error").object(func() {
				text("message", said)
				w.field("type").string(typ)
				param()
				text("code", p.Code)
			})
			switch {
			case mistral:
				w.field("object").string("error")
				text("message", said)
				w.field("type").string(typ)
				param()
				w.field("raw_status_code").int(int64(p.Status))
			case sequence != nil:
				w.field("type").string("error")
				w.field("sequence_number").int(*sequence)
				text("message", said)
				param()
			}
		}
		// Its code is the one that Mistral and an event of Responses have there
		// too.
		doc := problem.Append(nil, p)
		w.next()
		put(w, doc[1:len(doc)-1])
	})
	return w.buf
}

// openAIError returns the type of an error with this status as OpenAI names it
// (https://developers.openai.com/api/docs/guides/error-codes).
func openAIError(status int) string {
	switch {
	case status == http.StatusTooManyRequests:
		return "rate_limit_error"
	case status == http.StatusServiceUnavailable:
		return "service_unavailable_error"
	case status >= http.StatusInternalServerError:
		return "server_error"
	default:
		return "invalid_request_error"
	}
}

// mistralError returns it as Mistral does
// (https://docs.mistral.ai/resources/error-glossary).
func mistralError(status int) string {
	switch {
	case status == http.StatusTooManyRequests:
		return "rate_limited"
	case status >= http.StatusInternalServerError:
		return "internal_server_error"
	default:
		return "invalid_request_error"
	}
}

// anthropicError returns it as Anthropic does
// (https://platform.claude.com/docs/en/api/errors).
func anthropicError(status int) string {
	switch status {
	case http.StatusUnauthorized:
		return "authentication_error"
	case http.StatusPaymentRequired:
		return "billing_error"
	case http.StatusForbidden:
		return "permission_error"
	case http.StatusNotFound:
		return "not_found_error"
	case http.StatusConflict:
		return "conflict_error"
	case http.StatusRequestEntityTooLarge:
		return "request_too_large"
	case http.StatusTooManyRequests:
		return "rate_limit_error"
	case http.StatusServiceUnavailable:
		return "overloaded_error"
	case http.StatusGatewayTimeout:
		return "timeout_error"
	default:
		if status >= http.StatusInternalServerError {
			return "api_error"
		}
		return "invalid_request_error"
	}
}

// googleError returns the google.rpc.Code of an error with this status
// (https://aistudio.google.com/docs/api-errors).
func googleError(status int) string {
	switch status {
	case http.StatusUnauthorized:
		return "UNAUTHENTICATED"
	case http.StatusForbidden:
		return "PERMISSION_DENIED"
	case http.StatusNotFound:
		return "NOT_FOUND"
	case http.StatusConflict:
		return "ABORTED"
	case http.StatusPaymentRequired, http.StatusTooManyRequests:
		return "RESOURCE_EXHAUSTED"
	case http.StatusBadGateway, http.StatusServiceUnavailable:
		return "UNAVAILABLE"
	case http.StatusGatewayTimeout:
		return "DEADLINE_EXCEEDED"
	default:
		if status >= http.StatusInternalServerError {
			return "INTERNAL"
		}
		return "INVALID_ARGUMENT"
	}
}

// awsError returns the exception of Bedrock for an error with this status, which
// Converse and InvokeModel share
// (https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_Converse.html#API_runtime_Converse_Errors,
// https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_InvokeModel.html#API_runtime_InvokeModel_Errors).
func awsError(status int) string {
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden:
		return "AccessDeniedException"
	case http.StatusNotFound:
		return "ResourceNotFoundException"
	case http.StatusRequestTimeout, http.StatusGatewayTimeout:
		return "ModelTimeoutException"
	case http.StatusTooManyRequests:
		return "ThrottlingException"
	case http.StatusBadGateway:
		return "ModelErrorException"
	case http.StatusServiceUnavailable:
		return "ServiceUnavailableException"
	default:
		if status >= http.StatusInternalServerError {
			return "InternalServerException"
		}
		return "ValidationException"
	}
}

// streamException returns the one that a stream of the API may have. That of
// ConverseStream has none for a model that took too long
// (https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_ConverseStreamOutput.html,
// https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_ResponseStream.html).
func (a API) streamException(status int) string {
	switch {
	case a == APIInvoke && (status == http.StatusRequestTimeout || status == http.StatusGatewayTimeout):
		return "modelTimeoutException"
	case status == http.StatusTooManyRequests:
		return "throttlingException"
	case status == http.StatusBadGateway, status == http.StatusGatewayTimeout:
		return "modelStreamErrorException"
	case status == http.StatusServiceUnavailable:
		return "serviceUnavailableException"
	case status >= http.StatusInternalServerError:
		return "internalServerException"
	default:
		return "validationException"
	}
}
