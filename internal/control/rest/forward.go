// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rest

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"sync"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/raft"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/netaddr"
	"github.com/ravindu-rev/ruralz/internal/portlimit"
)

// Bounds of the requests that a follower forwards (targets)
// (docs/architecture/04-control-plane-and-gitops.md "Port limits"). Each has a
// connection to 8092 of the leader, which alone knows who sent it.
const (
	// MaxForwards is how many requests a follower has with the leader at a
	// time.
	MaxForwards = maxCalls + maxUploads
	// maxCalls is how many of them are no uploads. Such a request has a place
	// only while the leader works on it: its body is read before, and its
	// answer goes on to the client after.
	maxCalls = 400
	// maxUploads is how many of them are uploads, whose bodies are too long to
	// be read before. An upload has its place while its client sends, but none
	// of those above.
	maxUploads = 100
	// maxWaiting is how many bytes a replica holds of the bodies that it reads
	// before, those of these calls and, when it leads, of the calls that need no
	// credential.
	maxWaiting = 64 << 20
	// addressShare is the part of each bound that the clients of one source
	// address have at most: a quarter, as a load balancer or a NAT brings many
	// clients under one address.
	addressShare = 4
	// maxWholeAnswer is the longest answer that a follower reads whole before
	// it goes on to the client, no more than net/http holds of one anyway. The
	// leader names the length of a refusal, and not that of a long answer,
	// which it streams.
	maxWholeAnswer = 4 << 10
	// firstRead is the room that a body starts with that is read before.
	firstRead = 512
)

// hopHeaders are dropped when a follower forwards a request.
func hopHeaders() []string {
	return []string{"Connection", "Keep-Alive", "Proxy-Connection", "Te", "Trailer", "Transfer-Encoding", "Upgrade", headerForwardedFor}
}

// forward sends a request this follower may not serve to the leader over
// the 8092 ruralz-forward class, with the client address it saw and its
// span as the parent of the leader's, and copies the leader's answer back.
func (s *Server) forward(w http.ResponseWriter, r *http.Request, st *state) {
	leave, err := s.place(r, s.ops[st.name], netaddr.SourceOf(st.source))
	if err != nil {
		s.problem(w, st.id, 0, err)
		return
	}
	defer leave()
	tr := &http.Transport{
		DialContext:            func(ctx context.Context, _, _ string) (net.Conn, error) { return s.o.Store.DialLeader(ctx) },
		DisableKeepAlives:      true,
		MaxResponseHeaderBytes: maxHeaderBytes,
	}
	defer tr.CloseIdleConnections()
	out := r.Clone(r.Context())
	out.RequestURI = ""
	out.URL.Scheme, out.URL.Host, out.Host = "http", "leader", "leader"
	for _, h := range hopHeaders() {
		out.Header.Del(h)
	}
	out.Header.Set(headerForwardedFor, st.source)
	out.Header.Set(headerForwardedHost, r.Host)
	// The transport names itself for a client that names no User-Agent,
	// unless the field is there.
	out.Header.Set("User-Agent", r.UserAgent())
	st.inject(out.Header)
	resp, err := tr.RoundTrip(out)
	if err != nil {
		leave()
		s.forwardFailed(w, st, err)
		return
	}
	defer func() { _ = resp.Body.Close() }()
	answer := io.Reader(resp.Body)
	if n := resp.ContentLength; n >= 0 && n <= maxWholeAnswer {
		// The leader is done with it, however long the client takes.
		var whole bytes.Buffer
		_, broken := whole.ReadFrom(resp.Body)
		_ = resp.Body.Close()
		leave()
		answer = io.MultiReader(&whole, ending{broken})
	}
	if a, ok := w.(*statusWriter); ok {
		a.code = resp.Header.Get(headerForwardedCode)
	}
	for k, vs := range resp.Header {
		if k == HeaderRequestID || k == headerForwardedCode {
			continue
		}
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	if resp.ContentLength < 0 {
		// The leader is streaming: its status goes on at once.
		_ = http.NewResponseController(w).Flush()
	}
	// An answer the leader aborted, such as a failed backup stream, is
	// aborted here too, so the client never takes it for complete.
	if _, err := io.Copy(w, answer); err != nil {
		abort(w, err)
	}
}

// ending is the end of what a reader before it read, with the error that
// ended that, nil for none.
type ending struct{ err error }

// Read implements io.Reader.
func (e ending) Read([]byte) (int, error) { return 0, cmp.Or(e.err, io.EOF) }

// forwardFailed answers a request that got no answer of the leader.
func (s *Server) forwardFailed(w http.ResponseWriter, st *state, err error) {
	if st.body.Late() {
		// Its late body ended the request before the transport read of it.
		err = s.ops[st.name].bodyFailure(portlimit.ErrLate)
	}
	if clientFailed(err) {
		s.problem(w, st.id, 0, err)
		return
	}
	if errors.Is(err, raft.ErrSilent) {
		// Without the address that was dialed and what net/http adds.
		err = raft.ErrSilent
	}
	s.problem(w, st.id, http.StatusServiceUnavailable, errcode.Errorf(controlstore.CodeNoLeader, "forward to the leader: %v", err))
}

// place has a request take its place among those that this follower has with
// the leader, or returns why there is none, RZ-CP-010. The caller calls leave
// once the leader has nothing more to do with the request.
func (s *Server) place(r *http.Request, op Operation, from netaddr.Source) (leave func(), err error) {
	places, done := s.uploads, func() {}
	if !op.upload() {
		places = s.calls
		if done, err = s.await(r, op, from); err != nil {
			return nil, err
		}
	}
	if err := places.take(from, 1); err != nil {
		done()
		return nil, err
	}
	return sync.OnceFunc(func() {
		places.give(from, 1)
		done()
	}), nil
}

// await reads the body of r to its end and has r carry what it read. Until the
// caller calls done these bytes count against maxWaiting, past which a request
// is shed, RZ-CP-010. Those that a client has only announced do not.
func (s *Server) await(r *http.Request, op Operation, from netaddr.Source) (done func(), err error) {
	var body []byte
	done = func() { s.waiting.give(from, int64(cap(body))) }
	for r.Body != http.NoBody {
		if len(body) == cap(body) {
			// The byte past the longest body is for its end.
			size := min(max(firstRead, 2*cap(body)), int(op.MaxBody)+1)
			if err := s.waiting.take(from, int64(size-cap(body))); err != nil {
				done()
				return nil, err
			}
			body = append(make([]byte, 0, size), body...)
		}
		n, err := r.Body.Read(body[len(body):cap(body)])
		body = body[:len(body)+n]
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			done()
			return nil, err
		}
	}
	r.Body, r.ContentLength, r.TransferEncoding = http.NoBody, int64(len(body)), nil
	if len(body) != 0 {
		r.Body = io.NopCloser(bytes.NewReader(body))
	}
	return done, nil
}

// ForwardHandler serves, on the leader, the requests followers forward
// over 8092; only a replica's connection is served.
func (s *Server) ForwardHandler() raft.Handler {
	return func(ctx context.Context, pc *raft.PeerConn) {
		if pc.Peer.Role != controlstore.RoleReplica {
			return
		}
		tc := &trackedConn{Conn: pc, done: make(chan struct{})}
		if !s.fwdLn.push(tc) {
			return
		}
		select {
		case <-tc.done:
		case <-ctx.Done():
			_ = tc.Close()
		}
	}
}

// trackedConn reports its close.
type trackedConn struct {
	net.Conn
	once sync.Once
	done chan struct{}
}

// Close closes the connection once and reports it.
func (c *trackedConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(func() { close(c.done) })
	return err
}

// connListener hands the forwarded connections to the forward server.
type connListener struct {
	mu     sync.Mutex
	ch     chan net.Conn
	closed bool
	done   chan struct{}
}

func newConnListener() *connListener {
	return &connListener{ch: make(chan net.Conn), done: make(chan struct{})}
}

// push hands over one connection; false once closed.
func (l *connListener) push(c net.Conn) bool {
	select {
	case l.ch <- c:
		return true
	case <-l.done:
		return false
	}
}

// Accept returns the next connection.
func (l *connListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.ch:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

// Close stops accepting.
func (l *connListener) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.closed {
		l.closed = true
		close(l.done)
	}
	return nil
}

// Addr names the listener.
func (*connListener) Addr() net.Addr { return forwardAddr{} }

// forwardAddr is the forward listener's address.
type forwardAddr struct{}

func (forwardAddr) Network() string { return "ruralz-forward" }
func (forwardAddr) String() string  { return "ruralz-forward" }
