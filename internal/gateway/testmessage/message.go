// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package testmessage

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/adminapi"
	"github.com/ravindu-rev/ruralz/internal/brokermsg"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// message is a message of a Desk until its end. The mu of the Desk guards what comes after
// news.
type message struct {
	*ingress.Message
	// source is the name of the event source that the message is for, and stream the one
	// that holds it for a source of JetStream.
	source, stream string
	protocol       v1alpha1.UpstreamProtocol
	// news has a token once there is something for follow to look at.
	news chan struct{}

	// at is the consumer whose Work has the message, nil while none has it. stop closes
	// Delivery.Stop then, and cut ends the context of Work.
	at   *consumer
	stop func()
	cut  context.CancelFunc
	// ends is what Work says that becomes of the message, which counts once Work has
	// returned, and letter the dead letter that it has made.
	ends   *adminapi.TestOutcome
	letter *adminapi.TestLetter
	// from is the consumer that gave the message back last. It does not get it again before
	// until.
	from  *consumer
	until time.Time
	// gone is set once nobody waits for the message any more.
	gone bool
	// last is what the message had to wait for last, and says what follow has not said yet.
	last adminapi.TestOutcome
	says *adminapi.TestOutcome
}

// lane is what has an order among the messages: an event source, and for Kafka each topic of
// it, which has one partition here.
type lane struct{ source, topic string }

func (m *message) lane() lane {
	if m.protocol == v1alpha1.UpstreamProtocolKafka {
		return lane{m.source, m.Topic}
	}
	return lane{source: m.source}
}

// newMessage returns in as a message for src. Nobody changes what in holds after that.
func newMessage(src *snapshot.EventSource, in *adminapi.TestMessage) *message {
	m := &ingress.Message{Topic: in.Topic, Key: in.Key, Value: in.Value, ContentType: in.ContentType, Time: in.Time.UTC()}
	for _, h := range in.Headers {
		m.Headers = append(m.Headers, messaging.Header{Name: h.Name, Value: string(h.Value)})
	}
	return &message{Message: m, source: src.Name, stream: src.Stream, protocol: src.Protocol, news: make(chan struct{}, 1)}
}

// arrive makes of the message what the client of a broker hands over, by what
// ingress.Message says of that: it is the nth message, and came now.
func (m *message) arrive(n int, now time.Time) {
	if m.protocol == v1alpha1.UpstreamProtocolNATS {
		slices.SortStableFunc(m.Headers, func(a, b messaging.Header) int { return strings.Compare(a.Name, b.Name) })
	}
	m.Headers = m.Headers[:min(len(m.Headers), ingress.MaxHeaders)]
	switch m.protocol {
	case v1alpha1.UpstreamProtocolKafka:
		m.Position = m.Topic + "/0/" + strconv.Itoa(n)
	case v1alpha1.UpstreamProtocolNATS:
		m.Position = m.stream + "/" + strconv.Itoa(n)
	default:
		return
	}
	if m.Time.IsZero() {
		m.Time = now.UTC()
	}
	if m.protocol == v1alpha1.UpstreamProtocolKafka {
		m.Time = m.Time.Truncate(time.Millisecond)
	}
}

// isFor reports whether snap has the event source of the message, and that reads its topic.
func (m *message) isFor(snap *snapshot.Snapshot) bool {
	if snap == nil {
		return false
	}
	src := snap.EventSources[m.source]
	return src != nil && src.Protocol == m.protocol && reads(src.Protocol, src.Topics, m.Topic)
}

// reads reports whether a message to topic is for one of the topics of an event source of
// protocol.
func reads(protocol v1alpha1.UpstreamProtocol, topics []string, topic string) bool {
	return slices.ContainsFunc(topics, func(filter string) bool { return brokermsg.Overlap(protocol, filter, topic) })
}

// sizeOf returns what whoever sent m decides on of its size.
func sizeOf(m *ingress.Message) int64 {
	n := len(m.Topic) + len(m.Key) + len(m.Value) + len(m.ContentType)
	for _, h := range m.Headers {
		n += len(h.Name) + len(h.Value)
	}
	return int64(n)
}

// say has follow say o of the message.
func (m *message) say(o adminapi.TestOutcome) {
	m.says = &o
	m.look()
}

// look has follow look at the message.
func (m *message) look() {
	select {
	case m.news <- struct{}{}:
	default:
	}
}

// tell takes what Work says of m. After a message that it is paused at the source stands still
// only until Work has it no more, so it is wanted back at once.
func (d *Desk) tell(m *message, p *ingress.Progress) {
	o := outcomeOf(p)
	d.mu.Lock()
	defer d.mu.Unlock()
	switch p.Outcome {
	case 0:
		m.last = o
		m.say(o)
		return
	case ingress.DeadLettered:
		o.DeadLetter = m.letter
	case ingress.Paused:
		m.stop()
	default:
	}
	m.ends = &o
}

// outcomeOf returns p as the answer has it, but for the dead letter.
func outcomeOf(p *ingress.Progress) adminapi.TestOutcome {
	o := adminapi.TestOutcome{Attempts: p.Attempts, Status: p.Last.Status, Code: p.Last.Code, Held: p.Held}
	if p.Letter != nil {
		o.LetterCode, _ = errcode.CodeOf(p.Letter.Err)
		o.LetterDetail = p.Letter.Detail
	}
	switch p.Outcome {
	case ingress.Done:
		o.Result = adminapi.TestDone
	case ingress.DeadLettered:
		o.Result = adminapi.TestDeadLetter
	case ingress.Skipped:
		o.Result = adminapi.TestSkip
	case ingress.Paused:
		o.Result = adminapi.TestPause
	default:
	}
	return o
}

// take takes the dead letter that m becomes.
func (d *Desk) take(m *message, t *ingress.Taken) {
	l := letterOf(t)
	d.mu.Lock()
	defer d.mu.Unlock()
	m.letter = l
}

// letterOf returns t as its broker would have it, with the ID as the header that its client
// writes.
func letterOf(t *ingress.Taken) *adminapi.TestLetter {
	m := t.Message
	l := &adminapi.TestLetter{Upstream: t.Upstream, Topic: m.Topic, Key: m.Key, Value: m.Value}
	switch {
	case m.Null && t.Protocol == v1alpha1.UpstreamProtocolKafka:
		l.Value = nil
	case m.Value == nil:
		l.Value = []byte{}
	}
	for _, h := range m.Headers {
		l.Headers = append(l.Headers, adminapi.TestHeader{Name: h.Name, Value: []byte(h.Value)})
	}
	if m.ID != "" {
		l.Headers = append(l.Headers, adminapi.TestHeader{Name: brokermsg.IDHeader(t.Protocol), Value: []byte(m.ID)})
	}
	return l
}
