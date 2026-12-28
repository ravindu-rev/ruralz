// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package protocol

import (
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/anypb"

	"github.com/ravindu-rev/ruralz/internal/gateway/grpc/field"
	"github.com/ravindu-rev/ruralz/internal/grpc/transcode"
	"github.com/ravindu-rev/ruralz/internal/problem"
)

// Codes of the Node whose HTTP status does not say what a call that ends with
// them has.
const (
	codeNoRoute          = "RZ-RT-001"
	codeChunkTooLarge    = "RZ-RT-013"
	codeResponseTooLarge = "RZ-UP-010"
)

// headerTrailer announces the trailer section of a response.
const headerTrailer = "Trailer"

// Errors writes the errors of calls in the protocols of their clients. It is safe
// for concurrent use.
type Errors struct{ w *connect.ErrorWriter }

// NewErrors returns an Errors.
func NewErrors() *Errors { return &Errors{w: connect.NewErrorWriter()} }

// Answer is a whole HTTP response. Its Header announces the names of its Trailer.
type Answer struct {
	Status  int
	Header  http.Header
	Body    []byte
	Trailer http.Header
}

// Answer returns the response that ends c with st, which is not OK, before the
// call had anything else. meta is metadata that goes with st, nil for none.
func (e *Errors) Answer(c Call, st *field.Status, meta http.Header) Answer {
	r := &http.Request{Method: http.MethodPost, Header: http.Header{headerContentType: {c.Binary()}}}
	rec := &recorder{header: http.Header{}}
	// The recorder takes every write.
	_ = e.w.Write(rec, r, Error(st, meta))
	a := rec.answer()
	if c.TextAnswer {
		// The status stands in the header section, so there is no body to encode.
		a.Header[headerContentType] = []string{c.media}
	}
	if c.noTrailers && a.Trailer != nil {
		// gRPC lets the status of an answer without messages stand in its header
		// section, the one place where this client finds it.
		delete(a.Header, headerTrailer)
		maps.Copy(a.Header, a.Trailer)
		a.Trailer = nil
	}
	return a
}

// Error returns st, which is not OK, with the metadata meta as connect-go sends
// it. Text that is no UTF-8 has a replacement there, since no protocol but gRPC
// itself could say it.
func Error(st *field.Status, meta http.Header) *connect.Error {
	err := connect.NewError(connect.Code(st.Code), errors.New(strings.ToValidUTF8(st.Message, "\uFFFD")))
	for _, d := range st.List() {
		// An Any is taken as it is, so there is nothing to fail.
		if detail, e := connect.NewErrorDetail(&anypb.Any{TypeUrl: strings.ToValidUTF8(d.TypeURL, "\uFFFD"), Value: d.Value}); e == nil {
			err.AddDetail(detail)
		}
	}
	maps.Copy(err.Meta(), meta)
	return err
}

// Refused returns the status of a call that the Node, or a Policy of it, answers
// in the place of an Upstream: with the HTTP status of the answer and, unless it
// has none, its RZ code and the detail to it
// (docs/architecture/07-multi-protocol.md "Status mapping").
func Refused(status int, code, detail string) field.Status {
	text := http.StatusText(status)
	if text == "" {
		text = "Refused"
	}
	if code != "" {
		text = code + ": " + problem.Title(code, status)
	}
	if detail != "" {
		text += ": " + detail
	}
	return field.Status{Code: codeOf(status, code), Message: text}
}

// codeOf returns the gRPC code for an answer with the HTTP status and the RZ code
// code.
func codeOf(status int, code string) transcode.Code {
	switch code {
	case codeNoRoute:
		return transcode.Unimplemented
	case codeChunkTooLarge, codeResponseTooLarge:
		return transcode.ResourceExhausted
	}
	switch status {
	case http.StatusRequestHeaderFieldsTooLarge:
		return transcode.ResourceExhausted
	case http.StatusMisdirectedRequest:
		// The connection has none of the credentials that the Route asks for.
		return transcode.Unauthenticated
	}
	if c := transcode.CodeFromHTTP(status); c != transcode.OK {
		return c
	}
	return transcode.Unknown
}

// recorder keeps a response as it was written.
type recorder struct {
	header, sent http.Header
	status       int
	body         []byte
}

// Header implements http.ResponseWriter.
func (r *recorder) Header() http.Header { return r.header }

// WriteHeader implements http.ResponseWriter. What the header map gets later is
// the trailer section, for the names that the header section announced.
func (r *recorder) WriteHeader(status int) {
	if r.status == 0 {
		r.status, r.sent = status, maps.Clone(r.header)
	}
}

// Write implements http.ResponseWriter.
func (r *recorder) Write(p []byte) (int, error) {
	r.WriteHeader(http.StatusOK)
	r.body = append(r.body, p...)
	return len(p), nil
}

// answer returns the response.
func (r *recorder) answer() Answer {
	r.WriteHeader(http.StatusOK)
	a := Answer{Status: r.status, Header: r.sent, Body: r.body}
	if names := r.sent[headerTrailer]; len(names) > 0 {
		sorted := slices.Sorted(strings.SplitSeq(strings.Join(names, ","), ","))
		a.Header[headerTrailer] = []string{strings.Join(sorted, ", ")}
		a.Trailer = make(http.Header, len(sorted))
		for _, k := range sorted {
			a.Trailer[k] = r.header[k]
		}
	}
	return a
}
