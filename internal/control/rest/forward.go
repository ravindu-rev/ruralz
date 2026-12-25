// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rest

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"sync"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/raft"
	"github.com/ravindu-rev/ruralz/internal/errcode"
)

// hopHeaders are dropped when a follower forwards a request.
func hopHeaders() []string {
	return []string{"Connection", "Keep-Alive", "Proxy-Connection", "Te", "Trailer", "Transfer-Encoding", "Upgrade", headerForwardedFor}
}

// forward sends a request this follower may not serve to the leader over
// the 8092 ruralz-forward class, with the client address it saw and its
// span as the parent of the leader's, and copies the leader's answer back.
func (s *Server) forward(w http.ResponseWriter, r *http.Request, st *state) {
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
	if err != nil && st.late() {
		err = errLate()
	}
	if clientFailed(err) {
		s.problem(w, st.id, 0, err)
		return
	}
	if errors.Is(err, raft.ErrSilent) {
		// Without the address that was dialed and what net/http adds.
		err = raft.ErrSilent
	}
	if err != nil {
		s.problem(w, st.id, http.StatusServiceUnavailable, errcode.Errorf(controlstore.CodeNoLeader, "forward to the leader: %v", err))
		return
	}
	defer func() { _ = resp.Body.Close() }()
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
	if _, err := io.Copy(w, resp.Body); err != nil {
		abort(w, err)
	}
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
