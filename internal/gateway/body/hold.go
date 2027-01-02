// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package body

import (
	"errors"
	"slices"
	"sync"

	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// errStreamed is returned by Hold for a body that is not in memory.
var errStreamed = errors.New("body: a streamed request body cannot be held")

var _ snapshot.BodyHolder = (*Request)(nil)

// hold is the memory of one gated body that somebody still reads when its Request
// has let go of it: the last one to read it gives it back. Of a lent body it is a
// reservation alone, which is there while anybody reads it.
type hold struct {
	mu      sync.Mutex
	readers int
	gate    Buffer
	acct    Account
}

// Hold implements snapshot.BodyHolder. The array of a gate serves no other body, and
// its place stays reserved, until the last release, whatever becomes of q: its Reset,
// another body in the place of this one, and the next request that uses q. The
// reservation of a lent body is the lender's and ends with the request, so it gets one
// of its own here, which all who hold it share.
func (q *Request) Hold() (b []byte, release func(), err error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	switch q.mode {
	case modeStream:
		return nil, nil, errStreamed
	case modeGated:
	default:
		return nil, func() {}, nil
	}
	if q.hold == nil {
		q.hold = new(hold)
	}
	size := int64(0)
	if q.lent {
		size = int64(len(q.cur))
	}
	release, err = q.hold.enter(size, q.bud, q.stripe)
	if err != nil {
		return nil, nil, err
	}
	return slices.Clip(q.cur), release, nil
}

// enter adds somebody who reads the body until they call leave. The first one to read
// a lent body of size bytes has them reserved from bud; the size is 0 for a body that
// its Request has reserved.
func (h *hold) enter(size int64, bud *Budget, s emit.Stripe) (leave func(), err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if size > 0 && h.readers == 0 {
		h.acct.Bind(bud, Gate, s)
		if err := h.acct.Reserve(size); err != nil {
			return nil, err
		}
	}
	h.readers++
	return sync.OnceFunc(h.leave), nil
}

// leave gives the memory back with the last reader, once the Request has let go of it.
func (h *hold) leave() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.readers--; h.readers > 0 {
		return
	}
	h.gate.Release()
	h.acct.ReleaseAll()
}

// take takes over what a Request that lets go of the body has for it, and leaves it to
// the Request, which gives it back itself, where nobody reads the body any more.
func (h *hold) take(gate *Buffer, acct *Account) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.readers == 0 {
		return
	}
	if gate != nil {
		h.gate, *gate = *gate, Buffer{}
	}
	h.acct, *acct = *acct, Account{}
}

// Detach takes n of the bytes that are charged to a out of it. They stay charged until
// release is called, once, from any goroutine and whatever becomes of a meanwhile. The
// two may need one increment more than a did: ErrBudget says that the budget has none,
// and the bytes are still a's.
func (a *Account) Detach(n int64) (release func(), err error) {
	own := new(Account)
	own.Bind(a.b, a.kind, a.stripe)
	if err := a.Move(n, own); err != nil {
		return nil, err
	}
	return sync.OnceFunc(own.ReleaseAll), nil
}
