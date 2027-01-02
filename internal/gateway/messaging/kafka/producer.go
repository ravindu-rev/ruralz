// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"errors"
	"math"
	"time"

	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kmsg"

	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
)

// errNoProducerID is the cause while no broker has given the client a producer
// ID.
var errNoProducerID = errors.New("no broker has given a producer ID yet")

// producer is the client as an idempotent producer, which it is with acks all:
// every batch has numbers by which a broker finds one that it has already, and
// one that is missing before it.
type producer struct {
	// begin are the numbers with which a partition begins; they have no ID while
	// the client has none.
	begin numbers
	// due is when to ask for an ID; zero for not now. since is since when the
	// client needs one, tries how many answers in a row did not help, and why
	// what the last one said.
	due, since time.Time
	tries      int
	why        *messaging.Error
	// refused is why the client refuses every message until then.
	refused *messaging.Error
	until   time.Time
}

// enlist has the session ask for a producer ID: at once, or a while later if the
// last answers did not help.
func (p *publisher) enlist() {
	if !p.idempotent || p.id.begin.id >= 0 || !p.id.due.IsZero() {
		return
	}
	now := p.clk.Now()
	p.id.due = now
	if p.id.tries == 0 {
		p.id.since = now
	} else {
		p.id.due = now.Add(askAgain().Pause(p.id.tries, p.rand.Uint64()))
	}
	p.poke()
}

// aboutProducer asks for a producer ID.
func aboutProducer() *kmsg.InitProducerIDRequest { return kmsg.NewPtrInitProducerIDRequest() }

// enlisted takes the answer to that question.
func (p *publisher) enlisted(a *kmsg.InitProducerIDResponse) {
	p.mu.Lock()
	defer p.unlock()
	p.id.due = time.Time{}
	said := brokerError(a.ErrorCode, nil)
	switch {
	case a.ErrorCode == 0 && a.ProducerID >= 0:
		p.id = producer{begin: numbers{id: a.ProducerID, epoch: a.ProducerEpoch}}
		for _, part := range p.work {
			p.rouse(part)
		}
		return
	case notPermitted(a.ErrorCode):
		p.disable(messaging.Refused(messaging.ReasonNotAllowed, said))
		return
	case a.ErrorCode == kerr.UnsupportedVersion.Code:
		p.disable(messaging.Refused(messaging.ReasonUnsupported, said))
		return
	case a.ErrorCode == 0:
		said = errNoProducerID
	}
	p.id.why = messaging.Refused(messaging.ReasonBusy, said)
	p.id.tries++
	p.enlist()
}

// disable fails the messages that need a producer ID, and those of a moment to
// come. A batch that has its numbers goes on.
func (p *publisher) disable(why *messaging.Error) {
	p.id.refused, p.id.until = why, p.clk.Now().Add(refusalAge)
	p.id.tries, p.id.why = 0, nil
	for _, t := range p.topics {
		for _, r := range t.waiting {
			p.fail(r, why)
		}
		t.waiting = nil
		for _, part := range t.parts {
			for _, r := range part.queue {
				p.fail(r, why)
			}
			part.queue = nil
		}
	}
}

// number gives b the next numbers of its partition.
func (p *publisher) number(b *batch) {
	part := b.part
	if part.numbers.id != p.id.begin.id {
		part.numbers = p.id.begin
	}
	b.numbers = part.numbers
}

// restart has the next batch of part begin anew. The client does so when it
// cannot know which number the broker expects.
func (p *publisher) restart(part *partition) {
	if part.numbers.id >= 0 && part.numbers.id == p.id.begin.id {
		p.raise()
	}
	part.numbers = p.id.begin
}

// raise begins a new epoch, in which every partition can begin anew. A broker
// refuses what comes late from an older one.
func (p *publisher) raise() {
	if p.id.begin.epoch < math.MaxInt16 {
		p.id.begin.epoch++
		return
	}
	p.id.begin = noNumbers()
	p.enlist()
}
