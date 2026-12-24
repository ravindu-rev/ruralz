// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rest

import (
	"context"
	"log/slog"
	"net/http"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/tracing"
)

// Tracer starts the spans of the requests, as the telemetry runtime's tracer
// does.
type Tracer interface {
	// StartRequest returns the context a request is served in, and its
	// trace, whose ID is the request ID.
	StartRequest(ctx context.Context, r tracing.Request) (context.Context, tracing.ServedRequest)
}

// untraced gives the requests an ID and no span.
type untraced struct{}

// StartRequest implements Tracer.
func (untraced) StartRequest(ctx context.Context, _ tracing.Request) (context.Context, tracing.ServedRequest) {
	return ctx, tracing.ServedRequest{ID: newRequestID(), Inject: func(http.Header) {}, End: func(tracing.RequestEnd) {}}
}

// traced returns what a request's span says of it
// (docs/architecture/10-observability.md "Span model"): the pattern of its
// path, never the path, and no credential.
func (s *Server) traced(r *http.Request, st *state) tracing.Request {
	t := tracing.Request{
		Header: r.Header, Forwarded: st.forwarded, Method: r.Method, Route: s.ops[st.name].Path, Operation: st.name,
		Scheme: "http", Host: r.Host, Protocol: r.Proto, Client: st.source, UserAgent: r.UserAgent(),
	}
	if r.TLS != nil {
		t.Scheme = "https"
	}
	if st.forwarded {
		// 8090 serves TLS alone, so a replica forwards what came over it.
		t.Scheme, t.Host = "https", r.Header.Get(headerForwardedHost)
	}
	return t
}

// statusWriter records how a request is answered, for its metric, its span
// and the log.
type statusWriter struct {
	http.ResponseWriter
	status int
	// code is the RZ code of a refusal or a failure, and failure an error
	// that has none.
	code    string
	failure error
	// forwarded is true for a request another replica forwarded, which is
	// told the code beside the answer.
	forwarded bool
	// gone is true once the client took no more of the answer, and left
	// reports whether it went away while the request was served.
	gone bool
	left func() bool
}

// WriteHeader records the status.
func (w *statusWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

// Write answers 200 unless a status went out.
func (w *statusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(b)
	w.gone = w.gone || err != nil
	return n, err
}

// Unwrap returns the writer of the connection, for http.ResponseController.
func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// Flush flushes a streamed response.
func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// refused notes the code of a problem document before its status goes out,
// and the error behind it when that has no code of its own. A request that
// fails once its client went away fails because of it, and nobody would
// read the answer, so it ends without one.
func (w *statusWriter) refused(status int, code string, failure error) {
	if status >= http.StatusInternalServerError && w.left() {
		panic(http.ErrAbortHandler)
	}
	w.code, w.failure = code, failure
	if w.forwarded {
		w.Header().Set(headerForwardedCode, code)
	}
}

// abort breaks an answer off that failed after its status went out, so the
// client never takes it for complete.
func abort(w http.ResponseWriter, err error) {
	if a, ok := w.(*statusWriter); ok {
		a.code, _ = errcode.CodeOf(err)
	}
	panic(http.ErrAbortHandler)
}

// ended counts a request, ends its span and logs a failure without a code.
// A request that was not answered to its end was broken off here, unless
// the client went away, which is no failure and leaves nothing to count
// when no status went out before.
func (s *Server) ended(ctx context.Context, name string, a *statusWriter, end func(tracing.RequestEnd), whole bool) {
	e := tracing.RequestEnd{Status: a.status, Code: a.code, Aborted: !whole && !a.gone && !a.left()}
	switch {
	case e.Status != 0:
		s.count(name, e.Status)
	case whole:
		e.Status = http.StatusOK
		s.count(name, e.Status)
	case e.Aborted:
		s.count(name, http.StatusInternalServerError)
	}
	end(e)
	if a.failure != nil {
		s.o.Logger.ErrorContext(ctx, "REST request failed", slog.String(catalog.KeyError, a.failure.Error()))
	}
}
