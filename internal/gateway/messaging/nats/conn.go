// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package nats

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/wire"
)

// A stream whose leader changes listens on its subjects again after a moment. A
// message that nobody took goes out this often and this far apart (target), as
// the library does it, before the client says that there is no stream. Nobody has
// such a message, so this makes no duplicate.
const (
	asks     = 3
	askAgain = 250 * time.Millisecond
)

// The library drops what the server sends beyond so many replies, or bytes of
// them, that the client has not read yet (target).
const (
	mostReplies    = 16 << 10
	mostReplyBytes = 4 << 20
)

// conn is a connection over which messages go out.
type conn struct {
	*line
	// stream has to store each message; empty for any stream.
	stream string
	known  *subjects

	// The lock of the line guards these. waiting are the messages that wait for
	// their confirmation, by the last token of their reply subject.
	waiting map[uint64]*pending
	last    uint64
	// users counts the messages on this connection. Once it is retired it takes
	// no more, and unused is closed after the last one.
	users   int
	retired bool
	unused  chan struct{}
}

// pending is a message that waits for its confirmation.
type pending struct {
	subject string
	answer  chan error
}

func newConn(clk clock.Clock, known *subjects, stream, inbox string) *conn {
	c := &conn{line: newLine(clk, inbox), known: known, stream: stream, unused: make(chan struct{}), waiting: map[uint64]*pending{}}
	c.denied = c.forbid
	return c
}

// forbid ends the messages that wait on subject, to which the Node may not
// publish.
func (c *conn) forbid(subject string, cause error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, p := range c.waiting {
		if p.subject == subject {
			p.end(messaging.Refused(messaging.ReasonNotAllowed, cause))
		}
	}
}

// end gives the message its answer, unless it has one.
func (p *pending) end(answer error) {
	select {
	case p.answer <- answer:
	default:
	}
}

// listen subscribes to the confirmations.
func (c *conn) listen(ctx context.Context) error {
	if c.inbox == "" {
		return nil
	}
	sub, err := c.lib.Subscribe(c.inbox+"*", c.hear)
	if err != nil {
		return c.refused(err)
	}
	if err := sub.SetPendingLimits(mostReplies, mostReplyBytes); err != nil {
		return err
	}
	return c.allowed(ctx)
}

// hear takes what comes to the subscription, on a goroutine of the library.
func (c *conn) hear(m *nats.Msg) { c.wire.Guard(func() { c.confirm(m) }) }

// confirm takes a reply to a message.
func (c *conn) confirm(m *nats.Msg) {
	token, err := strconv.ParseUint(strings.TrimPrefix(m.Subject, c.inbox), 36, 64)
	if err != nil {
		return
	}
	ok, answer := confirmation(m)
	if !ok {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if p := c.waiting[token]; p != nil {
		p.end(answer)
	}
}

// Publish implements wire.Session.
func (c *conn) Publish(ctx context.Context, m *messaging.Message, hold *wire.Hold) error {
	if !c.enter() {
		return wire.ErrUnsent
	}
	defer c.leave()
	headers := c.headers(m)
	if len(headers) > 0 && !c.lib.HeadersSupported() {
		return messaging.Refused(messaging.ReasonInvalid, errNoHeaders)
	}
	if size, most := int64(len(headers)+len(m.Value)), c.lib.MaxPayload(); most > 0 && size > most {
		return messaging.Refused(messaging.ReasonTooLarge, fmt.Errorf("%d bytes with the headers, and max_payload of the server is %d", size, most))
	}
	if c.inbox == "" {
		_, err := c.wire.Deliver(ctx, hold, nil, head(m, "", headers), m.Value, []byte("\r\n"))
		return err
	}
	for n := 1; ; n++ {
		err := c.ask(ctx, m, headers, hold)
		switch {
		case err == nil:
			c.known.taken(m.Topic)
			return nil
		case !errors.Is(err, errNobody):
			return err
		case n == asks:
			return c.known.lost(m.Topic)
		}
		if err := c.pause(ctx); err != nil {
			return err
		}
	}
}

// ask sends m once and waits for what becomes of it.
func (c *conn) ask(ctx context.Context, m *messaging.Message, headers []byte, hold *wire.Hold) error {
	p := &pending{subject: m.Topic, answer: make(chan error, 1)}
	c.mu.Lock()
	c.last++
	token := c.last
	c.waiting[token] = p
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		delete(c.waiting, token)
	}()
	reply := c.inbox + strconv.FormatUint(token, 36)
	_, err := c.wire.Deliver(ctx, hold, p.answer, head(m, reply, headers), m.Value, []byte("\r\n"))
	return err
}

// pause waits before a message that nobody took goes out again. The connection
// may end meanwhile, and then the message goes out on the next one.
func (c *conn) pause(ctx context.Context) error {
	t := c.clk.NewTimer(askAgain)
	defer t.Stop()
	select {
	case <-t.C():
		return nil
	case <-ctx.Done():
		return context.Cause(ctx)
	case <-c.wire.Done():
		return wire.ErrUnsent
	}
}

// headers returns the header block of m: its headers in their order, its ID and
// the stream that has to store it.
func (c *conn) headers(m *messaging.Message) []byte {
	var b []byte
	add := func(name, value string) {
		if b == nil {
			b = append(make([]byte, 0, 256), "NATS/1.0\r\n"...)
		}
		b = append(b, name...)
		b = append(b, ": "...)
		b = append(b, value...)
		b = append(b, "\r\n"...)
	}
	for _, h := range m.Headers {
		add(h.Name, h.Value)
	}
	if m.ID != "" {
		add(nats.MsgIdHdr, m.ID)
	}
	if c.stream != "" {
		add(nats.ExpectedStreamHdr, c.stream)
	}
	if b == nil {
		return nil
	}
	return append(b, "\r\n"...)
}

// head returns what goes out before the value of m.
func head(m *messaging.Message, reply string, headers []byte) []byte {
	b := make([]byte, 0, len("HPUB ")+len(m.Topic)+len(reply)+len(headers)+2*20+4)
	if headers == nil {
		b = append(b, "PUB "...)
	} else {
		b = append(b, "HPUB "...)
	}
	b = append(append(b, m.Topic...), ' ')
	if reply != "" {
		b = append(append(b, reply...), ' ')
	}
	if headers != nil {
		b = append(strconv.AppendInt(b, int64(len(headers)), 10), ' ')
	}
	b = strconv.AppendInt(b, int64(len(headers)+len(m.Value)), 10)
	return append(append(b, "\r\n"...), headers...)
}

// enter counts a message on the connection, unless it is retired.
func (c *conn) enter() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.retired {
		return false
	}
	c.users++
	return true
}

func (c *conn) leave() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.users--
	c.rest()
}

// retire lets the connection take no more messages.
func (c *conn) retire() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.retired = true
	c.rest()
}

// rest closes unused once nobody uses the connection any more, under mu.
func (c *conn) rest() {
	if c.retired && c.users == 0 {
		close(c.unused)
	}
}
