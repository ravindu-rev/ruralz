// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package nats

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/wire"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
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

// conn is a connection to one server.
type conn struct {
	clk clock.Clock
	// stream has to store each message; empty for any stream.
	stream string
	known  *subjects
	// inbox is what the reply subjects of the connection begin with; empty where
	// no message is confirmed.
	inbox string
	// wire and lib are set when the connection is open.
	wire *wire.Conn
	lib  *nats.Conn
	// clear says that the connection has no TLS, and doubtful that the first INFO
	// came before TLS: anybody on the way can have written it.
	clear, doubtful bool

	mu sync.Mutex
	// greeted says that the first INFO came, and signedIn that the server has
	// taken the sign-in.
	greeted, signedIn bool
	// noInbox is why the server lets the client not listen at inbox.
	noInbox error
	// told are the addresses of the servers of the cluster.
	told []string
	// leaves is closed when the server says that it shuts down.
	leaves chan struct{}

	// waiting are the messages that wait for their confirmation, by the last
	// token of their reply subject.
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
	return &conn{
		clk: clk, known: known, stream: stream, inbox: inbox,
		leaves: make(chan struct{}), unused: make(chan struct{}), waiting: map[uint64]*pending{},
	}
}

// inform takes the INFO of the server, which it sends again when the cluster
// changes or it shuts down. It returns why the connection ends with it.
func (c *conn) inform(text []byte) error {
	var says info
	if err := json.Unmarshal(text, &says); err != nil {
		return fmt.Errorf("%w: %w", errProtocol, err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	// The library would go on and show the credentials.
	if c.clear && !c.greeted && says.TLSRequired {
		return &messaging.Error{Kind: resilience.KindTLS, Err: errNeedsTLS}
	}
	if c.greeted || !c.doubtful {
		c.told = says.ConnectURLs
	}
	c.greeted = true
	if says.LameDuck {
		select {
		case <-c.leaves:
		default:
			close(c.leaves)
		}
	}
	return nil
}

// cluster returns the addresses of the servers of the cluster, as far as the
// server told them.
func (c *conn) cluster() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.told
}

// complain takes an error of the server and returns why the connection ends
// with it. It goes on after a missing permission, which names a subject.
func (c *conn) complain(text string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if quoted, ok := strings.CutPrefix(text, noPublish); ok {
		if subject, ok := subjectOf(quoted); ok {
			c.forbid(subject, said(text))
		}
		return nil
	}
	if strings.HasPrefix(text, noSubscribe) || strings.EqualFold(text, "maximum subscriptions exceeded") {
		c.noInbox = messaging.Refused(messaging.ReasonSignIn, fmt.Errorf("%w: %w", errNoInbox, said(text)))
		return nil
	}
	if strings.HasPrefix(text, violation) {
		return nil
	}
	return farewell(text, c.signedIn)
}

// forbid ends the messages that wait on subject, to which the Node may not
// publish, under mu.
func (c *conn) forbid(subject string, cause error) {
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

// refused returns why the library could not sign in with err: what the server
// said, or that it cannot check an NKey.
func (c *conn) refused(err error) error {
	var known *messaging.Error
	switch {
	case errors.As(c.wire.Err(), &known):
		return known
	case errors.Is(err, nats.ErrNkeysNotSupported):
		return messaging.Refused(messaging.ReasonSignIn, err)
	}
	return err
}

// listen subscribes to the confirmations. It returns once the server has dealt
// with that, since it says later and only in an error that it may not be.
func (c *conn) listen() error {
	c.mu.Lock()
	c.signedIn = true
	c.mu.Unlock()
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
	if err := c.lib.FlushTimeout(forever); err != nil {
		return c.refused(err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.noInbox
}

// hear takes what comes to the subscription, on a goroutine of the library.
func (c *conn) hear(m *nats.Msg) { wire.Guard(func() { c.confirm(m) }, c.wire.Fail) }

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

// Why implements wire.Session.
func (c *conn) Why() *messaging.Error {
	err := c.wire.Err()
	if err == nil {
		return nil
	}
	var known *messaging.Error
	if errors.As(err, &known) {
		return known
	}
	if last := c.lib.LastError(); last != nil && errors.Is(err, wire.ErrClosed) {
		err = last // The library ended it.
	}
	return wire.Broken(err)
}

// Cut implements wire.Session.
func (c *conn) Cut(cause error) { c.wire.Fail(cause) }

// close ends the connection and waits until it holds no message any more, also
// when the library panics.
func (c *conn) close() {
	defer c.wire.Wait()
	defer func() { _ = c.wire.Close() }()
	if c.lib != nil {
		c.lib.Close()
	}
}
