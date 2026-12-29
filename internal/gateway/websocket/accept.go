// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package websocket

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"

	coder "github.com/coder/websocket"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/cors"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/websocket/handshake"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/problem"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// RZ codes of a handshake no session follows.
const (
	// codeHandshake is 400: the request is no opening handshake.
	codeHandshake = "RZ-RT-017"
	// codeVersion is 426: the client speaks another version of the protocol.
	codeVersion = "RZ-RT-030"
)

// tinyBuffer is the size of the buffers the library gets for a client's hop,
// the least package bufio makes. It reads the frames' headers through one, and
// writes nothing.
const tinyBuffer = 16

// guardMargin is what the request handler's own bound of a write to the client
// has on top of the session's, so that a write past the latter still has
// CloseTimeout to be taken, with the close frame behind it.
const guardMargin = CloseTimeout + time.Second

// Admit admits the session that the request of c asks for, whatever its protocol
// does with the messages: the request is an opening handshake (Check), the request
// Phases of phases let it pass, in that order, and it counts among the long-lived
// operations from then on. A protocol whose messages are requests of their own runs
// onRequestBody on those, so it is not among the Phases of the handshake then.
// writeTimeout is the longest write bound that the session may have. r is the
// request as the client sent it, for Welcome. ok is false when no session follows:
// the client then has its answer.
func Admit(ctx context.Context, c snapshot.Call, writeTimeout time.Duration, phases ...phase.Phase) (r *http.Request, ok bool) {
	r = c.Request(ctx)
	refused := Check(c, r)
	for _, ph := range phases {
		if refused == nil {
			refused = c.Phase(ctx, ph)
		}
	}
	if refused != nil {
		c.Refuse(ctx, refused)
		c.Answer(ctx)
		return nil, false
	}
	if err := c.LongLived(snapshot.LongLived{WriteTimeout: writeTimeout + guardMargin}); err != nil {
		Fail(ctx, c, err)
		return nil, false
	}
	return r, true
}

// Ends of a handshake that have no code of their own.
var (
	// errAnswered is a session in whose place a Policy answers.
	errAnswered = errors.New("websocket: a Policy answers in the place of the session")
	// errGone is a request that was aborted, because its client went away.
	errGone = errors.New("websocket: nobody waits for the session any more")
)

// Fail answers the client, which has no session because of err: with the RZ code of
// err, or with what a Policy put in the place of the session.
func Fail(ctx context.Context, c snapshot.Call, err error) {
	switch {
	case errors.Is(err, errGone):
		return
	case errors.Is(err, errAnswered):
	default:
		if _, live := c.Fail(ctx, err); !live {
			return
		}
	}
	c.Answer(ctx)
}

// Welcome answers the handshake r, that of Admit, with the 101 res as the response
// Phases leave it, and returns the hop to the client. ok is false when no session
// follows: the client then has its answer.
//
// The 101 is an Upstream's, which has seen the handshake and has judged it, or the
// Node's own (snapshot.UpstreamResponse.Live), which not every page may have (offer).
func (e *Engine) Welcome(ctx context.Context, c snapshot.Call, r *http.Request, res *snapshot.UpstreamResponse, s Settings) (client *Conn, ok bool) {
	reply, err := offer(ctx, c, r, res)
	if err != nil {
		Fail(ctx, c, err)
		return nil, false
	}
	return e.Accept(c, r, reply, s)
}

// offer runs the response Phases on res, the 101 for the handshake r, that of Admit,
// and returns what they left of it. err says why there is no session, for Fail. A page
// of another origin gets the Node's own 101 only if it could read that as the answer to
// any other request, since its browser asks nobody (docs/architecture/07-multi-protocol.md
// "Pages of other origins").
func offer(ctx context.Context, c snapshot.Call, r *http.Request, res *snapshot.UpstreamResponse) (snapshot.Reply, error) {
	reply, live := c.Respond(ctx, res)
	switch {
	case !live:
		return snapshot.Reply{}, errGone
	case reply.Generated || reply.Status != http.StatusSwitchingProtocols:
		return snapshot.Reply{}, errAnswered
	case res.Live && cors.Foreign(c.Exchange(), r.Header) && !readable(c, r, reply.Header):
		return snapshot.Reply{}, errOrigin
	}
	return reply, nil
}

// Check returns the response that refuses r, the request c serves, as an
// opening handshake (RFC 6455 section 4.2.1), nil for one that is: 400
// RZ-RT-017 for one that no client of the protocol sends, and 426 RZ-RT-030
// with the version there is for one that asks for another. A Server checks
// before any Phase runs.
func Check(c snapshot.Call, r *http.Request) *filter.Response {
	h := r.Header
	key := h[handshake.FieldKey]
	switch {
	case r.Method != http.MethodGet, r.ContentLength != 0,
		!handshake.Has(h, handshake.FieldConnection, handshake.Upgrade), !handshake.Has(h, handshake.FieldUpgrade, handshake.Token):
		return c.Problem(codeHandshake)
	case !slices.Equal(h[handshake.FieldVersion], []string{handshake.Version}):
		gen := c.Problem(codeVersion)
		gen.Header = http.Header{
			handshake.FieldConnection: {handshake.Upgrade}, handshake.FieldUpgrade: {handshake.Token}, handshake.FieldVersion: {handshake.Version},
		}
		return gen
	case len(key) != 1 || !handshake.ValidKey(strings.TrimSpace(key[0])):
		return c.Problem(codeHandshake)
	default:
		return nil
	}
}

// Accept commits reply, a 101, as the answer to r, the opening handshake that
// c serves as it was before any Phase changed it, takes the connection over
// from net/http and returns the hop to the client. The subprotocol is the one
// in reply, when the client offered it; s decides on compression, whose
// offer every other extension of r is dropped beside. ok is false when there
// is no hop, because the request was ended first: the client then has its
// answer, or the connection ends.
func (e *Engine) Accept(c snapshot.Call, r *http.Request, reply snapshot.Reply, s Settings) (conn *Conn, ok bool) {
	w := c.Writer()
	if end := c.Commit(reply); end != "" {
		problem.Write(w, problem.Problem{
			Title: problem.Title(end, http.StatusServiceUnavailable), Status: http.StatusServiceUnavailable, Code: end, RequestID: c.Exchange().RequestID(),
		}, nil)
		return nil, false
	}
	h := w.Header()
	for _, f := range []string{handshake.FieldExtensions, "Content-Length", "Transfer-Encoding", "Trailer"} {
		delete(h, f)
	}
	conn = e.newConn(s)
	if p := chosen(h); p != "" && handshake.Has(r.Header, handshake.FieldProtocol, p) {
		conn.subprotocol = p
	} else {
		delete(h, handshake.FieldProtocol)
	}
	conn.in.client = true
	if s.Compression {
		var answer string
		if answer, conn.out.window = handshake.Answer(r.Header); answer != "" {
			h[handshake.FieldExtensions], conn.in.deflate = []string{answer}, true
		}
	}
	lib, err := coder.Accept(&takeover{ResponseWriter: w, conn: conn}, r, &coder.AcceptOptions{
		// Whoever answers the handshake has judged where it comes from: the
		// Upstream, or offer.
		InsecureSkipVerify: true, CompressionMode: coder.CompressionDisabled,
	})
	if err != nil {
		c.Abort()
		return nil, false
	}
	lib.SetReadLimit(-1)
	conn.lib = lib
	c.CountAs(emit.ProtoWebSocket)
	return conn, true
}

// chosen returns the subprotocol h, the header section of a 101, selects, ""
// for none.
func chosen(h http.Header) string {
	if v := h[handshake.FieldProtocol]; len(v) == 1 {
		return strings.TrimSpace(v[0])
	}
	return ""
}

// takeover is the response writer the library accepts a handshake on: the
// connection it takes over becomes that of conn, and the library gets the
// frames of its wire.
type takeover struct {
	http.ResponseWriter
	conn *Conn
}

// Hijack implements http.Hijacker.
func (t *takeover) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hj, ok := t.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, http.ErrNotSupported
	}
	raw, brw, err := hj.Hijack()
	if err != nil {
		return nil, nil, err
	}
	c := t.conn
	// net/http's reader reads through what ends the request's context when a
	// read fails. The session takes the reader, with what the client sent
	// behind its handshake, off it.
	var src io.Reader = raw
	if early, _ := brw.Peek(brw.Reader.Buffered()); len(early) > 0 {
		src = io.MultiReader(bytes.NewReader(bytes.Clone(early)), raw)
	}
	brw.Reader.Reset(src)
	c.in.src, c.out.dst, c.cut = brw.Reader, raw, cutter(raw)
	c.shut = func() { _ = raw.Close() }
	f := &feed{Conn: raw, wire: &c.in}
	return f, bufio.NewReadWriter(bufio.NewReaderSize(f, tinyBuffer), bufio.NewWriterSize(f, tinyBuffer)), nil
}

// cutter returns what ends the connection c at once: below its TLS session,
// whose goodbye would wait for a client that takes nothing.
func cutter(c net.Conn) func() {
	for in := c; ; {
		if t, ok := in.(*tls.Conn); ok {
			c = t.NetConn()
			break
		}
		w, ok := in.(interface{ NetConn() net.Conn })
		if !ok {
			break
		}
		in = w.NetConn()
	}
	return func() { _ = c.Close() }
}
