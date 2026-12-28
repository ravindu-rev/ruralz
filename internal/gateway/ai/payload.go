// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package ai

import (
	"errors"
	"io"
	"sync"
)

// errDropped is the error of a read of a body that the Node has let go of.
var errDropped = errors.New("ai: the call of the request is over")

// payload is the body of a call as transports read it. They may do so on a
// goroutine of their own even when the answer is there or the attempt is over,
// while the bytes may be those of the client, in memory that goes back with the
// end of the request. So every read copies under a lock, and fails once the
// payload is dropped.
type payload struct {
	mu   sync.Mutex
	data []byte
	// size is the length of the payload, dropped says that data is gone, and busy
	// is the number of readers that have still to give out some of it.
	size    int
	dropped bool
	busy    int
}

// newPayload returns the payload of data.
func newPayload(data []byte) *payload { return &payload{data: data, size: len(data)} }

// reader returns a reader of the whole payload, for http.Request.Body and for
// what GetBody returns.
func (p *payload) reader() io.ReadCloser {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.size > 0 {
		p.busy++
	}
	return &payloadReader{p: p}
}

// drop lets go of the bytes, whoever still wants to read them.
func (p *payload) drop() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.data, p.dropped = nil, true
}

// idle reports whether no transport needs the bytes any more: each has read all of
// them, or closed the body. One of HTTP/2 closes it with the end of the answer only.
func (p *payload) idle() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.busy == 0
}

// payloadReader reads a payload from its first byte on.
type payloadReader struct {
	p      *payload
	at     int
	closed bool
}

// Read implements io.Reader.
func (r *payloadReader) Read(b []byte) (int, error) {
	r.p.mu.Lock()
	defer r.p.mu.Unlock()
	switch {
	case r.closed:
		return 0, errDropped
	case r.at == r.p.size:
		return 0, io.EOF
	case r.p.dropped:
		return 0, errDropped
	}
	n := copy(b, r.p.data[r.at:])
	if r.at += n; r.at == r.p.size {
		r.p.busy--
	}
	return n, nil
}

// Close implements io.Closer. A transport may close a body twice.
func (r *payloadReader) Close() error {
	r.p.mu.Lock()
	defer r.p.mu.Unlock()
	if !r.closed && r.at < r.p.size {
		r.p.busy--
	}
	r.closed = true
	return nil
}

// unread is the body of the request that the Policies of the Upstream see. They
// read the client's through filter.Message, and one that they put in its place
// replaces this one, which is how the Forwarder tells.
type unread struct{}

// Read implements io.Reader.
func (unread) Read([]byte) (int, error) { return 0, io.EOF }

// Close implements io.Closer.
func (unread) Close() error { return nil }
