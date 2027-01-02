// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
)

// fell ends every message and forgets all that the client knows, for a panic may
// have left any of it half done. To the messages it is the end of their connection,
// and to the state of the client too, so that the client begins anew at the pace of
// a broker that is away. s is the sender that panicked; nil stands for the session
// and for the library, which tells the client of its connections.
func (p *publisher) fell(s *sender, f goroutine.Fault) *messaging.Error {
	why := &messaging.Error{Kind: resilience.KindReset, Err: p.set.Panicked(f)}
	p.mu.Lock()
	defer p.unlock()
	if s != nil {
		for _, b := range s.batches {
			b.on = false
		}
	}
	for r := range p.all {
		p.leave(r, why)
		if r.batch == nil || !r.batch.on {
			// The others are in a request, and its sender gives them back.
			p.free(r)
		}
	}
	for _, old := range p.senders {
		old.stir()
	}
	p.view = newView()
	p.enlist()
	p.abort(why)
	return why
}

// told, with goroutine.Catch, is for what the library calls on a goroutine of its
// own, where nobody else would notice a panic.
func (p *publisher) told(f goroutine.Fault) { _ = p.fell(nil, f) }
