// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/graphql"
	"github.com/ravindu-rev/ruralz/internal/gateway/grpc/protocol"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	gql "github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// PrefixWindow is how long a client may take to send the beginning of a request
// body that its Route depends on (target;
// docs/architecture/07-multi-protocol.md "Route selection by operation").
const PrefixWindow = time.Second

// maxMatches is how often the Router is asked for the Route of one request: with
// what stands before its body, then with the type of its operation and with the
// name, or with both at once.
const maxMatches = 3

// match asks the Router for the Route of the request. Where a Route with
// match.graphql comes next, the Router asks back for the operation that the
// request carries (snapshot.MatchResult.Undecided): the request is then read as
// far as that Route compares it, and matched again. refused is the answer to a
// request that no Route gets for what was read of it; one that could not be read
// has st.abort set and gets none.
func (st *state) match(ctx context.Context, router snapshot.Router) (res snapshot.MatchResult, refused *filter.Response) {
	q := st.x.MatchRequest()
	for range maxMatches {
		res = router.Match(q, st.x.ParamBuf())
		if !res.Undecided {
			if st.elsewhere(&res) {
				res = snapshot.MatchResult{Route: -1}
			}
			return res, nil
		}
		if refused = st.readOperation(ctx, &q.Operation, res.Needs); refused != nil || st.abort {
			return res, refused
		}
	}
	return res, st.nodeResponse(codeFault)
}

// readOperation adds to op the members needs of the operation that the request
// carries (docs/architecture/07-multi-protocol.md "Route selection by
// operation"), or returns the answer to a request that has none that runs, or
// whose operation does not show in time or in the beginning of its body. No
// match.graphql matches a request that carries none: an upgrade, whose session has
// operations of its own, a request in neither form of a GraphQL request, a GET that
// names no part of one and has no body, and a call in JSON, which is not read.
func (st *state) readOperation(ctx context.Context, op *snapshot.Operation, needs gql.Needs) *filter.Response {
	if !op.Read {
		carries := carriesOperation(st.r)
		op.Call = carries && callInJSON(st.r)
		if op.None = op.Call || !carries; op.None {
			op.Read = true
			return nil
		}
	}
	needs = gql.Needs{Type: needs.Type || op.Known.Type, Name: needs.Name || op.Known.Name}
	seen, refused, err := st.selector(ctx, needs)
	switch {
	case errors.Is(err, gql.ErrNoOperation):
		op.Read, op.None = true, true
		return nil
	case err != nil:
		return graphql.Refusal(st.r.Header["Accept"], err)
	case refused != nil || st.abort:
		return refused
	}
	op.Read, op.Known, op.Selector = true, needs, seen
	return nil
}

// carriesOperation reports whether r may carry a GraphQL operation: a GET, or a
// POST whose Content-Type names JSON to any reader of it. One that names it in a
// way that is refused, on two lines or among other types, carries one too: it may
// not go to a Route that matches less.
func carriesOperation(r *http.Request) bool {
	switch {
	case upgradesToWebSocket(r):
		return false
	case r.Method == http.MethodGet:
		return true
	default:
		return r.Method == http.MethodPost && jsonval.ClaimsJSON(r.Header[headerContentType])
	}
}

// callInJSON reports whether r is a gRPC, gRPC-Web or Connect call whose messages are
// JSON. A unary Connect call has to say so in Connect-Protocol-Version: without it, it
// is JSON like any other. What a GET is shows in its query string.
func callInJSON(r *http.Request) bool {
	c, ok := protocol.Sure(r)
	return ok && !c.Get && c.Codec == protocol.JSON
}

// selector returns the operation of the request as far as needs asks. An error is
// the refusal of the request itself, or gql.ErrNoOperation for a GET that carries none,
// and refused another answer.
func (st *state) selector(ctx context.Context, needs gql.Needs) (seen gql.Selector, refused *filter.Response, err error) {
	r, docs, m := st.r, st.snap.Documents, st.x.Exchange()
	post := r.Method == http.MethodPost
	if post && st.prefix == nil {
		if err := gql.CheckPost(r.Header, r.URL.RawQuery); err != nil {
			return seen, nil, err
		}
	}
	if (post || r.ContentLength != 0) && st.prefix == nil {
		if refused := st.readPrefix(ctx); refused != nil || st.abort {
			return seen, refused, nil
		}
	}
	if post {
		seen, err = gql.SelectBody(ctx, st.prefix.Bytes(), st.prefix.Whole(), needs, docs, m)
		return seen, nil, err
	}
	if st.prefix != nil {
		if err := gql.CheckGet(st.prefix.Bytes()); err != nil {
			return seen, nil, err
		}
	}
	seen, err = gql.SelectQuery(ctx, r.URL.RawQuery, needs, docs, m)
	return seen, nil, err
}

// readPrefix reads the beginning of the request body into st.prefix, as client
// I/O outside gateway-added time, and returns the answer to one that did not come
// in time, is too long or finds no room. A body that cannot be read leaves nothing
// to answer, so the request aborts, unless the ending protocol cut it off, whose
// code the client gets.
func (st *state) readPrefix(ctx context.Context) *filter.Response {
	x, clk := st.x, st.h.clk
	var w readWindow
	if st.caller == nil {
		// The body of an internal request is in memory.
		w.open(st)
	}
	x.Timer().Enter(clk.Now())
	p, err := x.ReadPrefix(ctx, gql.PrefixBytes)
	x.Timer().Leave(clk.Now())
	if w.close() {
		return st.nodeResponse(codePrefixLate)
	}
	if err == nil {
		st.prefix = p
		return nil
	}
	code := body.Code(err, body.SideRequest)
	if code == "" {
		code = st.endedCode()
	}
	if code != "" {
		return st.nodeResponse(code)
	}
	st.abort = true
	return nil
}

// readWindow cuts off the read of a client that takes longer than PrefixWindow. Its
// zero value is no window.
type readWindow struct {
	timer clock.Timer

	mu sync.Mutex
	// closed is set once the read is done, after which the connection's deadlines
	// are left alone, and late once it was cut off.
	closed, late bool
}

// open starts the window of a read of st's client.
func (w *readWindow) open(st *state) {
	w.timer = st.h.clk.AfterFunc(PrefixWindow, func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		if !w.closed {
			w.late = true
			st.cutReads()
		}
	})
}

// close ends the window and reports whether the read was cut off, whatever came of
// it: the client's connection reads no more then.
func (w *readWindow) close() (late bool) {
	if w.timer == nil {
		return false
	}
	w.timer.Stop()
	w.mu.Lock()
	defer w.mu.Unlock()
	w.closed = true
	return w.late
}

// cutReads fails the read of the request body in progress and every later one. A
// connection the ending protocol already ended is left as it is.
func (st *state) cutReads() {
	st.rec.Mu.Lock()
	defer st.rec.Mu.Unlock()
	if st.rec.RC != nil && st.rec.Ended == snapshot.EndNone {
		st.readsCut = true
		_ = st.rec.RC.SetReadDeadline(time.Unix(1, 0))
	}
}

// checkOperation holds a request whose operation the Router asked for to what was
// read of it, now that its body is there whole: one that holds a second operation
// after the first 64 KiB, or a second spelling of a part, is refused, since its
// Upstream could run another operation than the one its Route was chosen by. A
// Route whose Decoder reads GraphQL refuses such a request itself.
func (st *state) checkOperation(rt *snapshot.Route) *filter.Response {
	op := &st.x.MatchRequest().Operation
	if !op.Read || op.None || rt.Decoder != nil && rt.Protocol == v1alpha1.UpstreamProtocolGraphQL {
		return nil
	}
	var err error
	if st.r.Method == http.MethodGet {
		err = gql.CheckQuery(st.r.URL.RawQuery, st.x.Exchange())
	} else {
		b, _ := st.x.RequestBody().Gated()
		err = gql.CheckBody(b, st.x.Exchange())
	}
	if err != nil {
		return graphql.Refusal(st.r.Header["Accept"], err)
	}
	return nil
}
