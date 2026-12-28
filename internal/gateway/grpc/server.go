// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package grpc

import (
	"context"
	"errors"
	"net/http"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/grpc/protocol"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor"
	"github.com/ravindu-rev/ruralz/internal/grpc/transcode"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// Config is a Route whose calls a Server serves.
type Config struct {
	// Forward sends a call to one of the Route's Upstreams.
	Forward snapshot.Forwarder
	// Service and Method are the match.grpc of the Route. Without a Method it
	// matches every one of the service.
	Service, Method string
	// Sets holds the descriptors of the Route's Upstreams, in their order, nil for
	// one that has none.
	Sets []*descriptor.Set
	// Whole tells that a Policy or a CEL field of the Route reads whole messages.
	// Validation has the descriptors prove every method unary then that the Route
	// matches and they declare, so a call to any other method finds none.
	Whole bool
	// Rules say which request each call is to an http Upstream, and Upstreams names
	// those of the Route in their order. Both are nil for grpc Upstreams.
	Rules     *transcode.Reverse
	Upstreams []string
	// Limits are those of the Revision.
	Limits snapshot.Limits
}

// Server serves the calls of one Route.
type Server struct {
	lib       *Library
	forward   snapshot.Forwarder
	methods   map[string]*method
	whole     bool
	rules     *transcode.Reverse
	upstreams []string
	limits    snapshot.Limits
}

var (
	_ snapshot.Server     = (*Server)(nil)
	_ snapshot.Replayable = (*Server)(nil)
)

// Server returns the Server of a Route.
func (l *Library) Server(c Config) *Server {
	return &Server{
		lib: l, forward: c.Forward, methods: methodsOf(c.Service, c.Method, c.Sets), whole: c.Whole,
		rules: c.Rules, upstreams: c.Upstreams, limits: c.Limits,
	}
}

// Serve implements snapshot.Server.
func (s *Server) Serve(ctx context.Context, c snapshot.Call) {
	r := c.Request(ctx)
	p, ok := protocol.Of(r)
	if !ok {
		noCall(ctx, c, r)
		return
	}
	c.CountAs(emit.ProtoGRPC)
	x := c.Exchange()
	// A message is no representation that a client could want a range of.
	delete(x.Header(), "Range")
	delete(x.Header(), "If-Range")
	v := &served{s: s, c: c, r: r, m: s.methods[x.Path()]}
	v.t, v.unfit = termsOf(p, r)
	if v.unfit == nil {
		v.unfit = v.unserved()
	}
	if p.Protocol == protocol.ConnectUnary || s.rules != nil || v.m != nil && v.m.unary {
		v.unary(ctx)
		return
	}
	v.stream(ctx)
}

// errNoSaved is the error of a request that no Response Cache kept an answer to.
var errNoSaved = errors.New("grpc: the saved request is no Connect GET")

// GateSaved implements snapshot.Replayable. The one call whose answer the Response
// Cache keeps is a Connect GET.
func (s *Server) GateSaved(ctx context.Context, path string, r *http.Request, gate func(context.Context, *snapshot.Message) error) error {
	p, ok := protocol.Of(r)
	if !ok || !p.Get {
		return errNoSaved
	}
	v := &served{s: s, r: r, m: s.methods[path]}
	if v.t, v.unfit = termsOf(p, r); v.unfit == nil {
		v.unfit = v.unserved()
	}
	if v.unfit != nil {
		return v.unfit
	}
	m, release := v.message()
	defer release()
	return gate(ctx, m)
}

// noCall answers a request that is no call. The preflight of a browser is one: it
// asks for the cors Policy of the Route, which answers it. For any other request
// the Route matches nothing.
func noCall(ctx context.Context, c snapshot.Call, r *http.Request) {
	var gen *filter.Response
	if r.Method == http.MethodOptions && r.Header.Get("Origin") != "" && r.Header.Get("Access-Control-Request-Method") != "" {
		gen = c.Phase(ctx, phase.OnRequestHeaders)
	}
	if gen == nil {
		gen = c.Problem(codeNoProcedure)
	}
	c.Refuse(ctx, gen)
	c.Answer(ctx)
}

// served is one call that a Server serves.
type served struct {
	s *Server
	c snapshot.Call
	// r is the request as the client sent it, whose header section no Policy
	// changed.
	r *http.Request
	t *terms
	// m describes the method, nil for one that the descriptors do not.
	m *method
	// unfit is why the Node cannot serve the call, whatever its messages are. The
	// client learns of it once the auth Policies let the call pass.
	unfit error
	// streams tells that the messages of the call stream.
	streams bool
}

// json reports whether the client speaks JSON.
func (v *served) json() bool { return v.t.call.Codec == protocol.JSON }

// unserved returns the fault of a call that the Route has no procedure for, by
// what its header section says, nil for any other.
func (v *served) unserved() error {
	c := v.t.call
	switch {
	case c.Codec != protocol.Proto && c.Codec != protocol.JSON:
		return unserved("the codec of the call is not supported, only proto and json are")
	case c.Protocol == protocol.GRPC && (v.r.ProtoMajor > 2 || !v.r.ProtoAtLeast(1, 1)):
		return unserved("gRPC needs HTTP/2")
	case v.json() && v.m == nil:
		return unserved("a JSON call needs descriptors of its method")
	case c.Get && (v.m == nil || !v.m.safe):
		return unserved("the method is not known to be free of side effects, so it takes no GET")
	case v.m == nil && (v.s.whole || v.s.rules != nil):
		return unserved("the descriptors do not have the method")
	case v.s.rules != nil && !v.m.unary:
		return unserved(transcode.ErrStreams.Error())
	default:
		return nil
	}
}

// begin runs the first Phase of the call within the time that its client gives it
// and reports whether the call goes on. The auth Policies decide in it, before a
// byte of a message is read or decompressed.
func (v *served) begin(ctx context.Context) bool {
	if v.t.timed {
		v.c.Within(v.t.timeout)
	}
	if !v.phase(ctx, phase.OnRequestHeaders) {
		return false
	}
	if v.unfit != nil {
		v.refuse(ctx, v.unfit)
		return false
	}
	return true
}

// phase runs ph and reports whether the call goes on. It has its answer when a
// Policy ended it.
func (v *served) phase(ctx context.Context, ph phase.Phase) bool {
	gen := v.c.Phase(ctx, ph)
	if gen != nil {
		v.end(ctx, gen)
	}
	return gen == nil
}

// end answers a call that gen ends before its leg.
func (v *served) end(ctx context.Context, gen *filter.Response) {
	r := v.c.Refuse(ctx, gen)
	v.conclude(ctx, r, v.outcome(&r))
}

// refuse answers a call with the RZ code of err and with what it says for the
// client.
func (v *served) refuse(ctx context.Context, err error) {
	code, _ := errcode.CodeOf(err)
	gen := v.c.Problem(code)
	gen.Detail = detailOf(err)
	v.end(ctx, gen)
}

// fail answers a call with the RZ code of err, the error of its leg or of what the
// Node had no room for. That of a client that left gets no answer.
func (v *served) fail(ctx context.Context, err error) {
	if r, ok := v.c.Fail(ctx, err); ok {
		v.conclude(ctx, r, v.outcome(&r))
	}
}

// reading ends the reads of the request with ctx. done returns once nothing of it
// runs any more.
func (v *served) reading(ctx context.Context) (done func()) {
	ended := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(ended)
		v.c.StopReading()
	})
	return func() {
		if !stop() {
			<-ended
		}
	}
}
