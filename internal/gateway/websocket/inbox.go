// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package websocket

import (
	"context"
	"sync"

	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// codeSlow is the client of a multiplexed session that the Node can hold no
// messages for: none of the buffer budget is left, or the client takes nothing.
const codeSlow = "RZ-RT-035"

const (
	// messageCost is what a message counts beside its payload among those that wait
	// and that limits.maxChunkBytes has room for, so that empty ones fill it too.
	messageCost = 64
	// parcelBytes is the memory of a parcel without its data.
	parcelBytes = 48
)

// takes returns the memory of a message with a payload of n bytes in an inbox.
func takes(n int) int { return int(jsonval.AllocSize(int64(n), false)) + parcelBytes }

// inbox has the messages for the client of a multiplexed session: the one on its
// way there and those that wait behind it. The reader of the shared connection puts
// them there and waits for nothing, since the messages of every other session are
// behind: a client that falls too far behind loses its session instead
// (docs/architecture/07-multi-protocol.md "Multiplexing").
type inbox struct {
	// max is limits.maxChunkBytes: the most that one message has, and that all of
	// those that wait take together.
	max int
	// held is charged with what a message takes for as long as the inbox has it.
	held holder
	// gate is that of the session: a message in the inbox is in hand.
	gate *gate

	mu sync.Mutex
	// first is the oldest message, and busy says that it is on its way out. size is
	// what those that wait count against max. The one on its way out does not: its
	// client may have all of it already, and what comes next may be the answer to
	// what the client said then.
	first, last *parcel
	busy        bool
	size        int
	// end is how the session ends once the messages before it went out, none
	// while it has no Status. Nothing comes behind it.
	end End
	// shut is set once the session is over.
	shut bool
	// ready has an element once there may be something new for next.
	ready chan struct{}
}

// parcel is a message in an inbox.
type parcel struct {
	text bool
	data []byte
	next *parcel
}

// cost returns what a message with a payload of n bytes counts while it waits.
func cost(n int) int { return n + messageCost }

// newInbox returns the inbox of a session whose messages have maxMessage bytes at
// most, charged to held, and are in hand of g.
func newInbox(maxMessage int, held holder, g *gate) *inbox {
	return &inbox{max: maxMessage, held: held, gate: g, ready: make(chan struct{}, 1)}
}

// put has the message with the payload p wait for the client; lost says why there
// is none. A session that ends or goes away takes no message any more. Nor does one
// whose message is over the cap: it ends with that, behind the messages that came
// before. now is the end of a session whose client is too far behind, for the caller
// to end it with at once. err is that of an Upstream whose data is not what it says,
// which counts whoever the message is for.
func (b *inbox) put(p payload, lost loss) (now End, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.shut || b.end.Status != 0 || !b.gate.enter() {
		return End{}, p.check()
	}
	n := p.size()
	var refused End
	switch {
	case lost == lossLimit || n > b.max:
		refused = Both(CodeTooLarge, stream.CodeTooLarge)
	case lost != lossBudget && b.size != 0 && b.size+cost(n) > b.max:
		refused = Both(CodeTryAgain, stream.CodeTooLarge)
	case lost == lossBudget || !b.held.Reserve(takes(n)):
		refused = Both(CodeTryAgain, codeSlow)
	}
	if refused.Status != 0 {
		b.gate.leave()
		if err := p.check(); err != nil {
			return End{}, err
		}
		b.stop(refused)
		if refused.Status == CodeTryAgain {
			now = refused
		}
		return now, nil
	}
	data, err := p.decode()
	if err != nil {
		b.gate.leave()
		b.held.Release(takes(n))
		return End{}, err
	}
	m := &parcel{text: !p.binary, data: data}
	if b.first == nil {
		b.first = m
	} else {
		b.last.next = m
	}
	b.last = m
	b.size += cost(n)
	b.wake()
	return End{}, nil
}

// finish has the session end with e once the messages in the inbox went out,
// unless something ended it before.
func (b *inbox) finish(e End) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.end.Status == 0 {
		b.stop(e)
	}
}

// stop has nothing come behind the messages in the inbox but e. The caller holds
// mu.
func (b *inbox) stop(e End) {
	b.end = e
	b.wake()
}

// wake has next look again.
func (b *inbox) wake() {
	select {
	case b.ready <- struct{}{}:
	default:
	}
}

// next returns the message that waits longest, once there is one, which is on its way
// out until done. Without one it returns the end behind them, and none once ctx ended.
func (b *inbox) next(ctx context.Context) (*parcel, End) {
	for {
		if m, e := b.front(); m != nil || e.Status != 0 {
			return m, e
		}
		select {
		case <-b.ready:
		case <-ctx.Done():
			return nil, End{}
		}
	}
}

// front is next without the wait.
func (b *inbox) front() (*parcel, End) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.first == nil {
		return nil, b.end
	}
	b.busy = true
	b.size -= cost(len(b.first.data))
	return b.first, End{}
}

// done ends the use of the message next returned last.
func (b *inbox) done() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.busy = false
	b.drop()
}

// drop lets go of the first message, which waits for nothing any more, and then of
// the bytes reserved for it. The caller holds mu.
func (b *inbox) drop() {
	m := b.first
	n := len(m.data)
	if b.first = m.next; b.first == nil {
		b.last = nil
	}
	m.data, m.next = nil, nil
	b.held.Release(takes(n))
	b.gate.leave()
}

// clear lets go of every message once the session is over, but of one that is on
// its way out only once that is done.
func (b *inbox) clear() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.shut = true
	var out *parcel
	if b.busy {
		// The message on its way out is the first one, and stays so.
		out = b.first
		b.first = out.next
	}
	b.size = 0
	for b.first != nil {
		b.drop()
	}
	if out != nil {
		out.next = nil
		b.first, b.last = out, out
	}
}
