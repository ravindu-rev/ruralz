// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package upstream

import (
	"context"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/brokermsg"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

const (
	// noteNames begins the names of the headers that say what became of a message.
	noteNames = "ruralz-dead-letter-"
	// idHeader has the ID of a message with Kafka and MQTT.
	idHeader = "ruralz-message-id"
	// typeHeader becomes the property Content Type of a message of MQTT.
	typeHeader = "content-type"
)

var _ snapshot.LetterLegs = (*Set)(nil)

// PublishLetter implements snapshot.LetterLegs. No Route bounds the leg, so it has
// spec.timeout of the Upstream, or the time that a Route has by default.
func (s *Set) PublishLetter(ctx context.Context, upstream string, l *snapshot.Letter) (final bool, err error) {
	u, ok := s.ups[upstream]
	if !ok {
		return true, unknownUpstream(upstream, filter.ErrNotAvailable)
	}
	o := &snapshot.Outbound{Stripe: l.Stripe}
	if u.res.Timeout <= 0 {
		o.Deadline = u.rt.m.clk.Now().Add(resilience.DefaultRouteTimeout)
	}
	p := &publication{u: u, o: o, letter: l}
	if l.Take != nil {
		err = p.handOver()
	} else {
		_, err = p.run(ctx)
	}
	if err == nil {
		return false, nil
	}
	switch code, _ := errcode.CodeOf(err); code {
	case codeFault, codeRequestTooLarge, codeMessage:
		return true, err
	default:
		return p.final, err
	}
}

// handOver makes the message that the first attempt of run would send, and gives it to
// whoever takes the letter in the place of the broker (snapshot.Letter.Take). The Upstream
// needs no client for that.
func (p *publication) handOver() error {
	u := p.u
	if u.broker == nil || !u.broker.publishes() {
		return &LegError{Upstream: u.name, Err: errcode.Wrap(codeFault, errNoTopic)}
	}
	if !u.rt.broker.enter() {
		return &LegError{Upstream: u.name, Err: resilience.GateUnconfirmed.Err()}
	}
	p.msg = newOutgoing(u.rt.broker)
	defer p.msg.leave()
	if err := p.write(); err != nil {
		return err
	}
	p.letter.Take(u.broker.protocol, &p.msg.Message)
	return nil
}

// keep adds to g, which has the texts of its Upstream, what those leave of the letter l,
// and returns what the list of its headers takes in the buffer budget. The content type of
// the message goes first, and its headers follow in their order. Left out are those whose
// place another one takes, by its name in any letter case, and those that the protocol
// cannot carry. Kafka alone has keys.
func (g *outgoing) keep(b *brokerSettings, l *snapshot.Letter) int64 {
	m, own := l.Message, g.Headers
	if b.protocol == v1alpha1.UpstreamProtocolKafka && b.texts.keyExpr == nil {
		g.Key = m.Key
	}
	if g.ID == "" && brokermsg.CheckText(b.protocol, m.ID) == nil {
		g.ID = m.ID
	}
	taken := make(map[string]bool, len(own)+1)
	for _, h := range own {
		taken[strings.ToLower(h.Name)] = true
	}
	g.Headers = make([]messaging.Header, 0, 1+len(m.Headers)+len(own)+len(l.Notes))
	add := func(hs []messaging.Header, replaced func(name string) bool) {
		for _, h := range hs {
			if name := strings.ToLower(h.Name); !taken[name] && !replaced(name) && brokermsg.Carries(b.protocol, h.Name, h.Value) {
				g.Headers = append(g.Headers, h)
			}
		}
	}
	never := func(string) bool { return false }
	if l.ContentType != "" {
		add([]messaging.Header{{Name: typeHeader, Value: l.ContentType}}, never)
	}
	written := g.ID != "" && b.protocol != v1alpha1.UpstreamProtocolNATS
	add(m.Headers, func(name string) bool {
		return strings.HasPrefix(name, noteNames) || name == idHeader && written
	})
	g.Headers = append(g.Headers, own...)
	add(l.Notes, never)
	return messaging.HeaderBytes(len(g.Headers))
}
