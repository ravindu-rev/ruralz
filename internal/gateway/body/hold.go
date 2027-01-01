// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package body

import (
	"errors"
	"slices"
	"sync"

	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
)

// errStreamed is returned by Hold for a body that is not in memory.
var errStreamed = errors.New("body: a streamed request body cannot be held")

var _ snapshot.BodyHolder = (*Request)(nil)

// hold is the memory of one gated body that somebody still reads when its Request
// has let go of it: the last one to read it gives it back.
type hold struct {
	mu      sync.Mutex
	readers int
	gate    Buffer
	acct    Account
}

// Hold implements snapshot.BodyHolder. The array of a gate serves no other body, and
// its place stays reserved, until the last release, whatever becomes of q: its Reset,
// another body in the place of this one, and the next request that uses q.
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
	return slices.Clip(q.cur), q.hold.enter(), nil
}

// enter adds somebody who reads the body until they call leave.
func (h *hold) enter() (leave func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.readers++
	return sync.OnceFunc(h.leave)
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
