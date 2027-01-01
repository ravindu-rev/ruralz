// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package mockai

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// response is an answer ready to send: what happens before the headers, the
// headers, and what happens after them.
type response struct {
	status        int
	header        http.Header
	before, after []step
}

// respond turns the answer a to the call q into the response to send, or
// says why the API of q cannot express a.
func (s *Server) respond(q *request, a *Answer, mint, store func(prefix string) string) (*response, error) {
	d := s.cfg.Dialect
	if f := a.Fault; f != nil && f.Kind == Report && !q.stream {
		// Without a stream the error is the answer.
		failing := *a
		failing.Fault, failing.Failure, failing.Code = nil, f.Failure, f.Code
		if f.Failure == "" {
			failing.Failure = reported(d)
		}
		a = &failing
	}
	if a.Failure != "" {
		f, err := formOf(d, a.Failure, a.Code)
		if err != nil {
			return nil, err
		}
		return s.errorResponse(q, f, a, mint)
	}
	r := &response{status: http.StatusOK, header: http.Header{"Content-Type": {contentType(q)}}}
	r.header = merge(r.header, requestID(d, mint))
	if q.wire == wireInvoke {
		r.header = merge(r.header, q.served)
		if q.stream {
			r.header.Set(fieldContent, "application/json")
		}
	}
	var events []event
	var report []byte
	halved := false
	switch {
	case a.Raw != nil:
		if events = a.Raw.writes(); a.Raw.Status != 0 {
			r.status = a.Raw.Status
		}
	case q.op == Generate:
		e, err := newEncoder(d, q, a, s.count(q.prompt), mint, store)
		if err != nil {
			return nil, err
		}
		e.sign = s.sign
		if events, err = e.encode(); err != nil {
			return nil, err
		}
		if a.Fault != nil && a.Fault.Kind == Report {
			if report, err = e.report(a.Fault); err != nil {
				return nil, err
			}
		}
		halved = !q.stream
		if q.wire == wireInvoke && !q.stream {
			r.header = merge(r.header, e.counted())
		}
	case q.batch && a.Usage != nil:
		return nil, errors.New("batchEmbedContents of gemini: the API has no Usage")
	default:
		doc, err := marshal(s.auxiliary(q, a, mint))
		if err != nil {
			return nil, err
		}
		events, halved = halves(doc), true
	}
	return r.finish(events, a, report, halved)
}

// finish plans r, whose body is events.
func (r *response) finish(events []event, a *Answer, report []byte, halved bool) (*response, error) {
	var err error
	if r.before, r.after, err = plan(events, a, report, halved); err != nil {
		return nil, err
	}
	if halved && (a.Fault == nil || a.Fault.Kind != Quit) {
		n := 0
		for _, e := range events {
			n += len(e.data)
		}
		r.header.Set("Content-Length", strconv.Itoa(n))
	}
	r.header = merge(r.header, a.Header)
	return r, nil
}

// errorResponse answers q with the error f in the way a says: its header,
// holds and fault.
func (s *Server) errorResponse(q *request, f form, a *Answer, mint func(string) string) (*response, error) {
	doc, header := f.errorBody(s.cfg.Dialect, q, mint("req_"))
	body, err := marshal(doc)
	if err != nil {
		return nil, err
	}
	header.Set("Content-Type", "application/json")
	r := &response{status: f.status, header: header}
	return r.finish(halves(body), a, nil, true)
}

// refused answers q, which may be nil, with why the mock refuses it.
func (s *Server) refused(q *request, why *refusal, mint func(string) string) (*response, error) {
	f, err := formOf(s.cfg.Dialect, why.failure, why.code)
	if err != nil {
		if f, err = formOf(s.cfg.Dialect, Invalid, ""); err != nil {
			return nil, err
		}
	}
	f.message = why.problem
	return s.errorResponse(q, f, &Answer{}, mint)
}

// auxiliary returns the document that answers a call which does not
// generate.
func (s *Server) auxiliary(q *request, a *Answer, mint func(string) string) object {
	d := s.cfg.Dialect
	switch q.op {
	case Embed:
		vectors := make([][]float64, 0, len(q.inputs))
		for _, text := range q.inputs {
			vectors = append(vectors, s.script.embed(text, q.dimensions))
		}
		return embedding(d, q, vectors, a.usage(s.count(q.inputs), 0).AllInput(), mint)
	case Moderate:
		return moderation(d, q, s.script.flagged, mint)
	case CountTokens:
		return tokenCount(q, a.usage(s.count(q.prompt), 0).AllInput())
	default:
		return modelList(d, q.wire, s.models())
	}
}

// merge returns h with the fields of more, which replace those of h.
func merge(h, more http.Header) http.Header {
	for name, values := range more {
		h[http.CanonicalHeaderKey(name)] = append([]string(nil), values...)
	}
	return h
}

// requestID is the header field in which the dialect d names the call.
func requestID(d v1alpha1.AIDialect, mint func(string) string) http.Header {
	switch d {
	case v1alpha1.AIDialectOpenAI:
		return http.Header{"X-Request-Id": {mint("req_")}}
	case v1alpha1.AIDialectAnthropic:
		return http.Header{"Request-Id": {mint("req_")}}
	case v1alpha1.AIDialectBedrock:
		return http.Header{"X-Amzn-Requestid": {mint("")}}
	default:
		return nil
	}
}

// contentType is the media type of the answer to q.
func contentType(q *request) string {
	switch {
	case !q.stream || q.array:
		return "application/json"
	case q.wire == wireConverse, q.wire == wireInvoke:
		return eventStreamType
	case q.wire == wireOllama:
		return "application/x-ndjson"
	default:
		return "text/event-stream; charset=utf-8"
	}
}

// encode returns the events of the answer: those of a stream, or the halves
// of a document.
func (e *encoder) encode() ([]event, error) {
	if !e.q.stream {
		var doc object
		switch e.q.wire {
		case wireResponses:
			doc = e.response(e.store("resp_"), e.items(), false)
		case wireMessages, wireInvoke:
			doc = e.messagesDocument()
		case wireGemini:
			doc = e.geminiDocument()
		case wireConverse:
			doc = e.converseDocument()
		case wireOllama:
			doc = e.ollamaDocument()
		default:
			doc = e.chatDocument()
		}
		body := e.json(doc)
		return halves(body), e.err
	}
	switch e.q.wire {
	case wireResponses:
		e.responsesStream()
	case wireMessages, wireInvoke:
		e.messagesStream()
	case wireGemini:
		e.geminiStream()
	case wireConverse:
		e.converseStream()
	case wireOllama:
		e.ollamaStream()
	default:
		e.chatStream()
	}
	return e.events, e.err
}

// reported is the failure with which a stream of the dialect d breaks unless
// a test names one: the example of its documentation.
func reported(d v1alpha1.AIDialect) Failure {
	switch d {
	case v1alpha1.AIDialectAnthropic:
		return Overloaded
	case v1alpha1.AIDialectBedrock:
		return ModelFailed
	default:
		return Broken
	}
}

// report returns the error that ends the stream of e at f.At:
//
//   - openai: an error member in place of a chunk
//     (https://github.com/openai/openai-python/blob/main/src/openai/_streaming.py),
//     and the error event of Responses
//     (https://github.com/openai/openai-python/blob/main/src/openai/types/responses/response_error_event.py);
//   - anthropic: an error event
//     (https://platform.claude.com/docs/en/build-with-claude/streaming#error-events);
//   - gemini: the error object in place of a response
//     (https://github.com/googleapis/python-genai/blob/main/google/genai/_api_client.py);
//   - bedrock: an exception of the event stream;
//   - mistral: finish_reason error, the only sign its API documents
//     (https://docs.mistral.ai/openapi.yaml, CompletionResponseStreamChoice);
//   - ollama: an object with an error
//     (https://docs.ollama.com/api/errors#streaming-errors), and on its /v1/
//     surface what openai sends, with the end marker.
func (e *encoder) report(f *Fault) ([]byte, error) {
	failure := f.Failure
	if failure == "" {
		failure = reported(e.d)
	}
	x, err := formOf(e.d, failure, f.Code)
	if err != nil {
		return nil, err
	}
	at, err := index(e.events, f.At)
	if err != nil {
		return nil, fmt.Errorf("Fault: %w", err)
	}
	var out []byte
	switch e.q.wire {
	case wireResponses:
		out = e.sse("error", object{
			{"type", "error"},
			{"code", orNull(x.code != "", x.code)},
			{"message", x.message},
			{"param", nil},
			{"sequence_number", at},
		})
	case wireMessages:
		out = e.sse("error", object{{"type", "error"}, {"error", x.anthropic()}})
	case wireGemini:
		data := e.json(x.google())
		switch {
		case !e.q.array:
			out = append(append([]byte("data: "), data...), "\r\n\r\n"...)
		case at == 0:
			out = append(append([]byte("["), data...), ']')
		default:
			out = append(append([]byte(",\r\n"), data...), ']')
		}
	case wireConverse, wireInvoke:
		name, ok := x.exception(e.q.wire)
		if !ok {
			return nil, fmt.Errorf("the event stream of %s has no exception for the failure %q", e.q.wire, failure)
		}
		out = exceptionOf(name, e.json(object{{"message", x.message}}))
	case wireOllama:
		out = append(e.json(object{{"error", x.message}}), '\n')
	default:
		switch e.d {
		case v1alpha1.AIDialectMistral:
			out = append(e.sse("", object{
				{"id", e.id},
				{"object", "chat.completion.chunk"},
				{"created", created},
				{"model", e.q.model},
				{"choices", []object{{{"index", 0}, {"delta", object{{"content", ""}}}, {"finish_reason", "error"}}}},
				{"usage", nil},
			}), done...)
		case v1alpha1.AIDialectOllama:
			out = append(e.sse("", x.openAI(e.d)), done...)
		default:
			out = e.sse("", x.openAI(e.d))
		}
	}
	return out, e.err
}

// models are the models of the account.
func (s *Server) models() []string {
	if len(s.cfg.Models) == 0 {
		return []string{"mock-model"}
	}
	return s.cfg.Models
}
