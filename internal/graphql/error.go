// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package graphql

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/graphql/syntax"
)

// The codes of an Error (docs/architecture/03-data-plane.md "Error codes").
const (
	// CodeNotJSON refuses a request body that is not strict JSON.
	CodeNotJSON = "RZ-RT-028"
	// CodeBeyondPrefix refuses a request whose operation lies beyond the
	// body prefix that match.graphql reads.
	CodeBeyondPrefix = "RZ-RT-032"
	// CodeRefused refuses an operation: its syntax, an operation limit, an
	// untrusted document or a bound of a session.
	CodeRefused = "RZ-RT-033"
	// CodeTooLarge refuses a request that takes more memory than its Budget
	// has, which no limit of an operation says.
	CodeTooLarge = "RZ-RT-003"
	// CodeResult fails a fixed operation whose result has no value to
	// answer with, and one across subgraphs that has no result: their
	// answers do not fit together, or it is larger than a response may be.
	// In a result it is the code of a request to a subgraph that has failed
	// without a code of its own, and of a value that does not fit its field.
	CodeResult = "RZ-RT-015"
	// CodeUpstream is the code of a request to a subgraph that was answered
	// with a status other than 2xx and without a GraphQL result.
	CodeUpstream = "RZ-UP-011"
	// CodeChunk ends an operation with a result that is larger than one
	// message to a client may be.
	CodeChunk = "RZ-RT-013"
	// CodeQueryNotFound and CodeQueryNotSupported are the codes the
	// automatic persisted queries protocol gives its two answers, which tell
	// a client to send the document and refuse nothing.
	CodeQueryNotFound     = "PERSISTED_QUERY_NOT_FOUND"
	CodeQueryNotSupported = "PERSISTED_QUERY_NOT_SUPPORTED"
)

// The messages of the automatic persisted queries protocol, which clients
// compare.
const (
	messageQueryNotFound     = "PersistedQueryNotFound"
	messageQueryNotSupported = "PersistedQueryNotSupported"
)

// Error is a request, an operation or a result that Ruralz refuses. Message
// is one line in fixed words and never quotes what the client or an Upstream
// sent.
type Error struct {
	// Code is that of the refusal, empty for one that only a session tells of and that
	// has none.
	Code    string
	Message string
	// Position is the place in the document the error is about; the zero
	// Position for none.
	Position syntax.Position
	// Limit names the field of the validation.graphql config whose limit the
	// operation passes, for the operator; empty for any other refusal.
	Limit string
	// Cause is what is behind the refusal, for a log and never for a
	// client: what kept a persisted query from being looked up, or why the
	// engine has no plan for a valid operation. It is nil for a fault of the
	// client's.
	Cause error
}

// Error returns "<code>: <message>", with the place if there is one.
func (e *Error) Error() string {
	s := e.Code + ": " + e.Message
	if e.Position.Line > 0 {
		s += " at " + e.Position.String()
	}
	return s
}

// Unwrap returns the Cause.
func (e *Error) Unwrap() error { return e.Cause }

// Explain returns the message with the cause after it, for the operator whose
// Bundle holds the document, and never for a client.
func (e *Error) Explain() string {
	if e.Cause == nil {
		return e.Message
	}
	return e.Message + ": " + e.Cause.Error()
}

// limits reports whether e is about a limit that the configuration sets, and
// not about what the operation says.
func (e *Error) limits() bool { return e.Limit != "" || e.Code == CodeTooLarge }

// Hint names the field that sets the limit e is about, for the operator whose
// Bundle holds the document, or returns "" for any other refusal.
func (e *Error) Hint() string {
	switch {
	case e.Limit != "":
		return "config." + e.Limit + " of a validation.graphql Policy sets the limit"
	case e.Code == CodeTooLarge:
		return "it may take " + strconv.Itoa(decodedTimes) + " times limits.maxRequestBodyBytes of the Gateway"
	default:
		return ""
	}
}

// Status returns the HTTP status of a response with e before commit. The two
// answers of the persisted queries protocol are results with an error, as
// clients expect them, so their status is 200.
func (e *Error) Status() int {
	switch e.Code {
	case CodeQueryNotFound, CodeQueryNotSupported:
		return http.StatusOK
	case CodeBeyondPrefix, CodeTooLarge:
		return http.StatusRequestEntityTooLarge
	case CodeResult, CodeUpstream, CodeChunk:
		return http.StatusBadGateway
	default:
		return http.StatusBadRequest
	}
}

// Append appends e as one GraphQL error, the form an error message on a
// session carries too: its message, its place in locations and its code, if it
// has one, in extensions.code.
func (e *Error) Append(dst []byte) []byte {
	dst = append(dst, `{"message":`...)
	dst = appendJSON(dst, e.Message)
	if e.Position.Line > 0 {
		dst = append(dst, `,"locations":[{"line":`...)
		dst = strconv.AppendInt(dst, int64(e.Position.Line), 10)
		dst = append(dst, `,"column":`...)
		dst = strconv.AppendInt(dst, int64(e.Position.Column), 10)
		dst = append(dst, `}]`...)
	}
	if e.Code != "" {
		dst = append(dst, `,"extensions":{"code":`...)
		dst = append(appendJSON(dst, e.Code), '}')
	}
	return append(dst, '}')
}

// AppendResult appends the body of a response that holds e alone: a GraphQL
// result with one error and no data.
func (e *Error) AppendResult(dst []byte) []byte {
	dst = append(dst, `{"errors":[`...)
	dst = e.Append(dst)
	return append(dst, `]}`...)
}

// Answer returns the response that e is before commit, for a client that sent
// these Accept header fields: its status, its header fields and its body.
func (e *Error) Answer(accept []string) (status int, header http.Header, body []byte) {
	header = http.Header{"Content-Type": {ResultMediaType(accept)}, "Cache-Control": {"no-store"}}
	return e.Status(), header, e.AppendResult(nil)
}

// Registered returns the code that a Node records of a response with e. The
// two answers of the persisted queries protocol are no failures and have none.
func (e *Error) Registered() string {
	if e.Code == CodeQueryNotFound || e.Code == CodeQueryNotSupported {
		return ""
	}
	return e.Code
}

// The media types of a GraphQL result.
const (
	// MediaTypeResult is the media type of GraphQL over HTTP, whose status
	// says whether the operation ran.
	MediaTypeResult = "application/graphql-response+json"
	// MediaTypeJSON is what clients from before it take.
	MediaTypeJSON = "application/json"
	// MediaTypeEvents is that of the results of a subscription over HTTP, the
	// events of a stream of Server-Sent Events.
	MediaTypeEvents = "text/event-stream"
)

// ResultMediaType returns the media type of a result the Node writes for a
// client that sent these Accept header fields: MediaTypeResult for one that
// names it, MediaTypeJSON for any other.
func ResultMediaType(accept []string) string {
	if takes(accept, MediaTypeResult) {
		return MediaTypeResult
	}
	return MediaTypeJSON
}

// AcceptsEvents reports whether a client that sent these Accept header fields
// takes the results of a subscription over HTTP. It names MediaTypeEvents for
// that: a client that takes anything reads one result.
func AcceptsEvents(accept []string) bool { return takes(accept, MediaTypeEvents) }

// OnlyEvents reports whether a client that sent these Accept header fields takes nothing
// but an event stream, as the EventSource of a browser does: they name MediaTypeEvents, and
// beside it nothing that they do not refuse. A media range such as */* is something else.
func OnlyEvents(accept []string) bool {
	events := false
	for _, line := range accept {
		for part := range strings.SplitSeq(line, ",") {
			t, params, _ := strings.Cut(part, ";")
			switch t = strings.TrimSpace(t); {
			case t == "" || refused(params):
			case strings.EqualFold(t, MediaTypeEvents):
				events = true
			default:
				return false
			}
		}
	}
	return events
}

// takes reports whether the Accept header fields in accept name mediaType, and
// do not refuse it. A media range such as */* does not name it.
func takes(accept []string, mediaType string) bool {
	for _, line := range accept {
		for part := range strings.SplitSeq(line, ",") {
			t, params, _ := strings.Cut(part, ";")
			if strings.EqualFold(strings.TrimSpace(t), mediaType) && !refused(params) {
				return true
			}
		}
	}
	return false
}

// refused reports whether the parameters of a media range have a quality of
// zero, by which a client refuses the type.
func refused(params string) bool {
	for p := range strings.SplitSeq(params, ";") {
		k, v, _ := strings.Cut(p, "=")
		if !strings.EqualFold(strings.TrimSpace(k), "q") {
			continue
		}
		v = strings.TrimSpace(v)
		return v == "0" || strings.HasPrefix(v, "0.") && strings.Trim(v[2:], "0") == ""
	}
	return false
}

// refusal returns the *Error with which an operation is refused, about the
// byte offset off of its document, or about no place for a negative one.
func refusal(document string, off int, message string) *Error {
	e := &Error{Code: CodeRefused, Message: message}
	if off >= 0 {
		e.Position = syntax.PositionOf(document, off)
	}
	return e
}

// refuse is refusal without a place in the document.
func refuse(message string) *Error { return refusal("", -1, message) }

// syntaxError returns the refusal of a document the syntax package does not
// read, and the error of the memory that reading it takes as it is.
func syntaxError(document string, err error) error {
	var e *syntax.Error
	if errors.As(err, &e) {
		return refusal(document, e.Offset, e.Msg)
	}
	return err
}
