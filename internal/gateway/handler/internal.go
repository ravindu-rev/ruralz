// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"

	"github.com/ravindu-rev/ruralz/internal/clientaddr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/routematch"
)

// Forwarding fields in which an internal request names its client, and the scheme
// with which that sent its request.
const (
	headerForwardedFor   = "X-Forwarded-For"
	headerForwardedProto = "X-Forwarded-Proto"
)

// internal runs q, a request a Filter of st's Route makes for st's client, as
// a request of its own, and returns its response (filter.Exchange.Internal;
// docs/architecture/03-data-plane.md "Internal requests"). It takes the path
// of a client's request, from the in-flight unit through request hardening,
// the Router and the Filter Chain to onLog, on this goroutine and on the
// snapshot st pinned; only its response goes to the caller instead of to a
// socket. The time it takes is its own, not st's gateway-added time. A client
// that left meanwhile gets no answer from st either.
func (st *state) internal(ctx context.Context, q *filter.InternalRequest) (*filter.InternalResponse, error) {
	if st.route == nil || st.route.Internal == nil {
		return nil, filter.ErrNotAvailable
	}
	fields, ok := st.route.Internal.Targets[q.Route]
	if !ok {
		return nil, filter.ErrNotAvailable
	}
	h, timer := st.h, st.x.Timer()
	start := h.clk.Now()
	timer.Enter(start)
	defer func() { timer.Leave(h.clk.Now()) }()

	r := st.internalRequest(q, fields) //nolint:contextcheck // begin gives the request the context of this call.
	w := &internalAnswer{}
	w.body.Reset(st.x.Exchange(), 0)
	if !h.units.TryAcquire(1) {
		// As a client's request that finds the ceiling full: no record, no
		// /tap event.
		h.writeBareProblem(w, r, codeFull, &st.decision)
		h.countBare(r, st.conn, codeFull)
		return w.response(codeFull)
	}
	in, _ := h.states.Get().(*state)
	defer h.putState(in)
	in.caller, in.only = st, q.Route
	whole := in.serveInternal(ctx, w, r)
	switch {
	case st.clientGone():
		st.abort = true
		return w.refuse(filter.ErrNoResponse)
	case !whole:
		return w.refuse(filter.ErrNoResponse)
	case in.generated:
		return w.response(in.code)
	case int64(len(w.body.Bytes())) > st.snap.Gateway.Limits.MaxResponseBodyBytes:
		// The Upstream's body was within the limit, so a Policy of the Route
		// wrote this one.
		return w.refuse(filter.ErrTooLarge)
	default:
		return w.response("")
	}
}

// serveInternal is serve for the internal request r of st.caller, whose pin
// holds the snapshot for both; it reports whether w has the whole response.
// The abort that ends a client's request ends the internal one alone.
func (st *state) serveInternal(ctx context.Context, w http.ResponseWriter, r *http.Request) (whole bool) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	defer func() { whole = !aborted(recover()) }()
	c := st.caller
	st.begin(w, r, c.conn, st.h.clk.Now(), cancel)
	defer st.release()
	defer st.recoverFault(ctx)
	st.snap = c.snap
	st.handle(ctx)
	return true
}

// aborted takes what recover returned at the end of a request that no server of net/http
// runs, and reports whether the request was aborted: it is over, and the one who runs it
// goes on. Any other panic passes on.
func aborted(v any) bool {
	if v == nil {
		return false
	}
	if err, ok := v.(error); ok && errors.Is(err, http.ErrAbortHandler) {
		return true
	}
	panic(v)
}

// decide makes the sampling decision of the request: a client's from its
// traceparent and the snapshot's ratio, an internal one's from that of the
// request it is made for, whose span its own is a child of.
func (st *state) decide() {
	if c := st.caller; c != nil {
		st.h.tracer.DecideChild(&c.decision, &st.decision)
		return
	}
	st.h.tracer.Decide(st.r.Header, st.snap.Gateway.TraceSampling, &st.decision)
}

// elsewhere reports whether the Router gave an internal request to another
// Route than the one it is for. No Policy of its caller has decided on that
// one, so it is not run: the request matched no Route it may use.
func (st *state) elsewhere(res *snapshot.MatchResult) bool {
	return st.caller != nil && res.Err == nil && res.Route >= 0 && int(res.Route) < len(st.snap.Routes) &&
		st.snap.Routes[res.Route].Name != st.only
}

// keep keeps what the internal requests of the Route may need of the header
// section, before a Policy of the Route changes it: copies of the named fields,
// since an auth Policy takes the credential it reads out of the request, and the
// scheme that a trusted proxy names.
func (st *state) keep(fields []string) {
	if st.src.PeerTrusted {
		st.outerScheme, _ = clientaddr.Target(st.src.IP, st.r.Header, "", "")
	}
	if st.kept == nil {
		st.kept = make(http.Header, len(fields))
	}
	for _, k := range fields {
		if vs := st.r.Header[k]; len(vs) > 0 {
			st.kept[k] = slices.Clone(vs)
		}
	}
}

// lend records the credentials an internal request came with, before a Policy
// of its Route runs. They are there for those Policies, which judge the client
// by them as they do on a request of its own, and never for an Upstream: a
// token is meant for the Node it was sent to
// (docs/architecture/06-ai-llm-gateway.md "MCP Server").
func (st *state) lend() {
	fields := st.caller.route.Internal.Targets[st.only]
	if st.lent == nil {
		st.lent = make(http.Header, len(fields))
	}
	for _, k := range fields {
		if vs := st.r.Header[k]; len(vs) > 0 {
			// Without spare capacity a Policy that adds a value moves the
			// others to an array of its own.
			vs = slices.Clip(vs)
			st.r.Header[k], st.lent[k] = vs, vs
		}
	}
}

// withheld counts the values in the credential fields of an internal request
// that are still the ones it came with, after the request Phases: no leg may
// send them (snapshot.Outbound.Withheld). A Policy that set a field wrote a
// value of its own there, whatever it says, which the leg sends.
func (st *state) withheld() map[string]int {
	var out map[string]int
	for k, lent := range st.lent {
		if n := untouched(st.r.Header[k], lent); n > 0 {
			if out == nil {
				out = make(map[string]int, len(st.lent))
			}
			out[k] = n
		}
	}
	return out
}

// untouched returns how many leading values of a header field are those it came
// with: all of came as long as no Policy wrote the field, or when one only added
// to it, and none of a field that a Policy set or removed. A field that no
// Policy wrote still has the array it came with.
func untouched(now, came []string) int {
	switch {
	case len(came) == 0 || len(now) < len(came):
		return 0
	case &now[0] == &came[0], len(now) > len(came) && slices.Equal(now[:len(came)], came):
		return len(came)
	default:
		return 0
	}
}

// internalRequest builds the HTTP request of q for st's client. What it takes
// over from the client's request is the connection it came on, with its TLS
// state and its peer, the port of its authority, and the header fields of
// internalHeader. Its context is that of the client's connection, which ends
// when the client leaves.
func (st *state) internalRequest(q *filter.InternalRequest, fields []string) *http.Request {
	c := st.r
	u := &url.URL{RawQuery: q.RawQuery}
	routematch.SetRequestPath(u, q.Path)
	r := &http.Request{
		Method: q.Method, URL: u, Host: q.Host + portOf(c.Host),
		Proto: c.Proto, ProtoMajor: c.ProtoMajor, ProtoMinor: c.ProtoMinor,
		Header: st.internalHeader(q, fields), Body: http.NoBody,
		TLS: c.TLS, RemoteAddr: c.RemoteAddr,
	}
	if q.ContentType != "" {
		r.Body, r.ContentLength = io.NopCloser(bytes.NewReader(q.Body)), int64(len(q.Body))
	}
	return r.WithContext(c.Context())
}

// portOf returns the port the authority of a request names, with its colon, and
// "" without one. The client reaches both Routes by one listener, so with it
// the URI of an internal request is the one the client itself would use for the
// Route: the Upstream is told the same authority, and an invalidation of the
// Response Cache reaches the same entries.
func portOf(authority string) string {
	_, port, err := net.SplitHostPort(authority)
	if err != nil {
		return ""
	}
	if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
		return ""
	}
	return ":" + port
}

// internalHeader returns the header section of q: the credentials among fields
// as the client sent them, the trace context of st's span, the client address and
// the client's scheme where a trusted proxy named them, since the connection is that
// proxy's then, and the fields of the content. No other field of the client's request
// crosses (docs/architecture/06-ai-llm-gateway.md "MCP Server").
func (st *state) internalHeader(q *filter.InternalRequest, fields []string) http.Header {
	hdr := make(http.Header, len(fields)+6)
	for _, k := range fields {
		if vs := st.kept[k]; len(vs) > 0 {
			hdr[k] = slices.Clone(vs)
		}
	}
	st.h.tracer.Inject(st.r.Context(), &st.decision, hdr)
	if st.src.FromHeader {
		hdr[headerForwardedFor] = []string{st.src.IP.String()}
	}
	if st.outerScheme != "" {
		hdr[headerForwardedProto] = []string{st.outerScheme}
	}
	if q.ContentType != "" {
		hdr[headerContentType] = []string{q.ContentType}
		hdr[headerContentLength] = []string{strconv.Itoa(len(q.Body))}
	}
	return hdr
}

// internalAnswer is the http.ResponseWriter of an internal request: it keeps the
// response for the Filter that made the request. The array of the body is
// reserved from the buffer budget before it is made, and stays so until the
// client's request ends. It has no deadline and nothing to flush.
type internalAnswer struct {
	hdr    http.Header
	status int
	body   jsonval.Buffer
}

// Header implements http.ResponseWriter.
func (w *internalAnswer) Header() http.Header {
	if w.hdr == nil {
		w.hdr = make(http.Header)
	}
	return w.hdr
}

// WriteHeader implements http.ResponseWriter; only the first final status
// counts.
func (w *internalAnswer) WriteHeader(status int) {
	if w.status == 0 && status >= http.StatusOK {
		w.status = status
	}
}

// Write implements http.ResponseWriter: it keeps a copy of p, or fails for
// good when the buffer budget has no room for it.
func (w *internalAnswer) Write(p []byte) (int, error) {
	w.WriteHeader(http.StatusOK)
	w.body.Append(p)
	if err := w.body.Err(); err != nil {
		return 0, err
	}
	return len(p), nil
}

// response returns what was written, with the RZ code of a response the Node
// generated.
func (w *internalAnswer) response(code string) (*filter.InternalResponse, error) {
	switch err := w.body.Err(); {
	case err != nil:
		return w.refuse(err)
	case w.status == 0:
		return w.refuse(filter.ErrNoResponse)
	}
	return &filter.InternalResponse{Status: w.status, Code: code, Header: w.Header().Clone(), Body: w.body.Bytes()}, nil
}

// refuse returns err in place of the response, whose memory nothing keeps.
func (w *internalAnswer) refuse(err error) (*filter.InternalResponse, error) {
	w.body.Drop()
	return nil, err
}
