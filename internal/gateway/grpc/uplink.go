// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package grpc

import (
	"io"
	"sync"

	"github.com/ravindu-rev/ruralz/internal/gateway/grpc/transport"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
)

// uplink leads the messages of a streamed call from its client to the attempt of
// the leg that is under way. The goroutine that reads them uses enter, leave, send,
// last and finish, and the attempts what transport.Uplink has.
//
// The Policies of a request never run at once, so a message passes them only while
// an attempt waits for one: not before its stream to the Upstream is open, and not
// from its response headers on until the response was committed (Hold, resume). One
// that passed them and then found the way closed goes to the next attempt as it is.
type uplink struct {
	mu   sync.Mutex
	cond sync.Cond
	// to takes the messages of the current attempt, nil before the first.
	to transport.Sender
	// held keeps them back, and busy tells that one is with the Policies.
	held, busy bool
	// sent is set once a message went out, after which no attempt can follow.
	sent bool
	// done is set once the client ended its messages, and over once nobody waits
	// for them any more.
	done, over bool
}

var (
	_ transport.Uplink     = (*uplink)(nil)
	_ snapshot.RequestBody = (*messages)(nil)
)

// newUplink returns an uplink without an attempt.
func newUplink() *uplink {
	u := &uplink{}
	u.cond.L = &u.mu
	return u
}

// Start implements transport.Uplink.
func (u *uplink) Start(s transport.Sender) {
	u.mu.Lock()
	u.to, u.held = s, false
	done := u.done
	u.cond.Broadcast()
	u.mu.Unlock()
	if done {
		_ = s.CloseSend()
	}
}

// Hold implements transport.Uplink.
func (u *uplink) Hold() {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.held = true
	for u.busy {
		u.cond.Wait()
	}
}

// resume lets the messages go on to the attempt whose response was committed.
func (u *uplink) resume() {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.held = false
	u.cond.Broadcast()
}

// stop ends every wait: nothing more goes to the Upstream.
func (u *uplink) stop() {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.over = true
	u.cond.Broadcast()
}

// open waits until messages may go to an attempt and reports whether they still
// can. The caller has the lock.
func (u *uplink) open() bool {
	for !u.over && (u.to == nil || u.held) {
		u.cond.Wait()
	}
	return !u.over
}

// enter waits until a message may pass the Policies and reports whether it still
// has to. The attempt then waits for leave.
func (u *uplink) enter() bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.busy = u.open()
	return u.busy
}

// leave tells that the message passed the Policies.
func (u *uplink) leave() {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.busy = false
	u.cond.Broadcast()
}

// send sends m to the attempt under way. An error tells that the call is over, for
// which the response has the reason, and the memory of m may still be in use.
func (u *uplink) send(m []byte) error {
	to, err := u.take()
	if err != nil {
		return err
	}
	return to.Send(m)
}

// last is send for a message behind which the Node ends the call, with late and the
// goodbye of the Upstream as in transport.Sender.
func (u *uplink) last(m []byte, late func()) (*transport.Goodbye, error) {
	to, err := u.take()
	if err != nil {
		return nil, err
	}
	return to.Last(m, late)
}

// take returns the attempt under way for a message that goes out now.
func (u *uplink) take() (transport.Sender, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if !u.open() {
		return nil, errOver
	}
	u.sent = true
	return u.to, nil
}

// finish tells the attempt under way, and any later one, that the client ended its
// messages.
func (u *uplink) finish() {
	u.mu.Lock()
	u.done = true
	to := u.to
	u.mu.Unlock()
	if to != nil {
		_ = to.CloseSend()
	}
}

// Read implements io.Reader. The transport reads no uplink.
func (u *uplink) Read([]byte) (int, error) { return 0, errOver }

// Close implements io.Closer. The end of an attempt ends nothing of the client's.
func (u *uplink) Close() error { return nil }

// messages is the request body of a streamed call.
type messages struct{ up *uplink }

// ContentLength implements snapshot.RequestBody.
func (*messages) ContentLength() int64 { return -1 }

// Replayable implements snapshot.RequestBody: another attempt may follow until the
// first message went out.
func (m *messages) Replayable() bool {
	m.up.mu.Lock()
	defer m.up.mu.Unlock()
	return !m.up.sent
}

// Open implements snapshot.RequestBody.
func (m *messages) Open() (io.ReadCloser, error) {
	if !m.Replayable() {
		return nil, snapshot.ErrNotReplayable
	}
	return m.up, nil
}

// Buffered implements snapshot.RequestBody.
func (*messages) Buffered() []byte { return nil }
