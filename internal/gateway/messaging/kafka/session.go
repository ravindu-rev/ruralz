// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/twmb/franz-go/pkg/kmsg"

	"github.com/ravindu-rev/ruralz/internal/goroutine"
)

const (
	// lookEvery is how long the client lets a broker be silent before it makes
	// sure that one still answers (target). It also keeps one connection open.
	lookEvery = 10 * time.Second
	// lookGap is the shortest time between two such questions, however often a
	// connection ends or a message meets a broker that is away (target).
	lookGap = time.Second
	// topicsGap is the time that the questions about topics have between them,
	// however many wrong names the messages have, and topicsBurst how many may come
	// at once after a while without any (targets).
	topicsGap   = 100 * time.Millisecond
	topicsBurst = 10
	// maxNames is the largest number of topics in one question (target).
	maxNames = 250
)

// stretch is a session that a panic ends too, one of its own or of a sender.
func (p *publisher) stretch(ctx context.Context, up func()) (err error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	p.mu.Lock()
	p.abort = cancel
	p.mu.Unlock()
	defer goroutine.Catch(func(f goroutine.Fault) { err = p.fell(nil, f) })
	return p.session(ctx, up)
}

// session is one stretch of time in which a broker answers. It asks one question
// at a time of one broker, and of another one when that one fails. The messages
// go out beside it, each to the broker that leads its partition.
func (p *publisher) session(ctx context.Context, up func()) error {
	node, err := p.c.find(ctx)
	if err != nil {
		return err
	}
	p.heard(node, false)
	up()
	t := p.clk.NewTimer(time.Hour)
	defer t.Stop()
	for {
		req, topics, at := p.question()
		if req == nil {
			t.ResetAt(at)
			select {
			case <-ctx.Done():
				return context.Cause(ctx)
			case <-p.asks:
			case <-t.C():
			}
			continue
		}
		resp, err := p.c.ask(ctx, node, req)
		vain := err != nil
		if m, ok := resp.(*kmsg.MetadataResponse); vain || ok && p.c.moved(m) {
			// The library learns of other brokers from a question of this kind alone.
			if node, err = p.c.find(ctx); err != nil {
				return err
			}
		}
		p.heard(node, vain)
		if vain {
			continue
		}
		switch a := resp.(type) {
		case *kmsg.InitProducerIDResponse:
			p.enlisted(a)
		case *kmsg.MetadataResponse:
			p.learn(topics, a, p.c.brokers)
		}
	}
}

// question returns what to ask now with the topics that it is about, or the time
// until which there is nothing to ask.
func (p *publisher) question() (kmsg.Request, []*topic, time.Time) {
	p.mu.Lock()
	defer p.unlock()
	now := p.clk.Now()
	next := p.looks
	sooner := func(t time.Time) {
		if t.Before(next) {
			next = t
		}
	}
	if !p.id.due.IsZero() {
		if at := later(p.id.due, p.gap); at.After(now) {
			sooner(at)
		} else {
			return aboutProducer(), nil, time.Time{}
		}
	}
	var due []*topic
	from := later(p.gap, p.spent.Add(-(topicsBurst-1)*topicsGap))
	for t := range p.due {
		if at := later(t.due, from); at.After(now) {
			sooner(at)
		} else {
			due = append(due, t)
		}
	}
	if len(due) > 0 {
		slices.SortFunc(due, func(a, b *topic) int {
			if c := a.due.Compare(b.due); c != 0 {
				return c
			}
			return strings.Compare(a.name, b.name)
		})
		// An answer that the client did not get may have been too large.
		due = due[:min(len(due), max(1, maxNames>>p.vain))]
		names := make([]string, len(due))
		for i, t := range due {
			names[i] = t.name
		}
		p.spent = later(p.spent, now).Add(topicsGap)
		return aboutTopics(names), due, time.Time{}
	}
	if next.After(now) {
		return nil, nil, next
	}
	return aboutBrokers(), nil, time.Time{}
}

// heard says that node answers now, and keeps the connection to it. vain says
// that the question before that got no answer.
func (p *publisher) heard(node int32, vain bool) {
	p.mu.Lock()
	defer p.unlock()
	now := p.clk.Now()
	p.kept, p.looked, p.looks = node, now, now.Add(lookEvery)
	p.tidy(now)
	if !vain {
		p.vain = 0
		return
	}
	p.vain = min(p.vain+1, 8)
	p.gap = now.Add(askAgain().Pause(p.vain, p.rand.Uint64()))
}

// look has the session make sure soon that a broker answers.
func (p *publisher) look(now time.Time) {
	if at := later(now, p.looked.Add(lookGap)); at.Before(p.looks) {
		p.looks = at
		p.poke()
	}
}

// lost is told that a connection to node has ended.
func (p *publisher) lost(node int32) {
	defer goroutine.Catch(p.told)
	p.mu.Lock()
	defer p.unlock()
	if s := p.senders[node]; s != nil {
		// It may be the one that the messages take: the next one waits for another.
		s.used = time.Time{}
	}
	p.look(p.clk.Now())
	if p.acks() != 0 {
		return
	}
	// A broker has no other way to say that it does not take a message that asks
	// for no answer. It may lead the partition no more.
	for _, t := range p.topics {
		for _, part := range t.parts {
			if part.leader == node {
				part.stale = true
			}
		}
	}
	for _, part := range p.work {
		if part.stale && part.busy() {
			p.want(part.topic)
		}
	}
}

// poke wakes the session.
func (p *publisher) poke() {
	select {
	case p.asks <- struct{}{}:
	default:
	}
}

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}
