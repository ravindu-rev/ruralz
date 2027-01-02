// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package testrun

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"github.com/coder/websocket"

	"github.com/ravindu-rev/ruralz/internal/goroutine"
)

// session runs a websocket case: it opens a session, checks the status and the
// headers of the handshake's answer, runs the steps in order and sees the
// target close the session with closeCode, or closes it with 1000.
func (p *prepared) session(ctx context.Context) []string {
	conn, resp, err := websocket.Dial(ctx, p.url.String(), &websocket.DialOptions{
		HTTPClient: p.client.Client, HTTPHeader: p.header, Host: p.host, Subprotocols: p.req.subprotocols,
	})
	if err == nil {
		defer func() { _ = conn.CloseNow() }()
	}
	if resp != nil && resp.Body != nil {
		defer func() { _ = resp.Body.Close() }()
	}
	if cause := ended(ctx); cause != nil {
		return []string{p.unanswered(ctx, cause)}
	}
	if resp == nil {
		if ue, ok := errors.AsType[*url.Error](err); ok {
			err = ue
		}
		return []string{p.unanswered(ctx, err)}
	}
	fails := p.checkHead(resp)
	switch {
	case errors.Is(err, websocket.ErrBadStatus):
		return fails
	case err != nil:
		return append(fails, "the WebSocket handshake failed: "+p.secrets.hide(sessionText(err)))
	case p.exp.status != http.StatusSwitchingProtocols:
		// The case expects no session.
		_ = conn.Close(websocket.StatusNormalClosure, "")
		return fails
	}
	conn.SetReadLimit(p.held)
	in := newInbox(p.held)
	reading, ctx := goroutine.NewGroup(ctx)
	defer reading.Stop()
	reading.Go(func() { in.fill(ctx, conn) })
	defer func() {
		// A target that left the session open gets the close frame. One that
		// ended it or broke the protocol sends none in return, for which
		// Close would wait.
		if in.over() == nil {
			_ = conn.Close(websocket.StatusNormalClosure, "")
		}
	}()
	for i := range p.steps {
		if unmet := p.step(ctx, conn, in, i); len(unmet) > 0 {
			return append(fails, unmet...)
		}
	}
	if p.exp.closeCode != 0 {
		fails = append(fails, p.checkClose(ctx, in)...)
	}
	return fails
}

// step runs steps[i] and returns how it failed, which ends the case: the
// steps after it answer to it.
func (p *prepared) step(ctx context.Context, conn *websocket.Conn, in *inbox, i int) []string {
	s, path := p.steps[i], fmt.Sprintf("steps[%d]", i)
	if !s.send {
		got, err := in.take(ctx)
		switch {
		case err == nil:
			return p.checkMessage(path, s.message, got)
		case timedOut(ctx):
			return []string{path + ": no message within " + bound()}
		case errors.Is(err, websocket.ErrMessageTooBig):
			return []string{path + " is larger than " + formatSize(p.held)}
		default:
			return []string{path + ": " + p.sessionEnd(err, "before a message came")}
		}
	}
	kind, data, err := s.message.wire()
	if err != nil {
		return []string{path + ": " + err.Error()}
	}
	if err = in.over(); err == nil {
		if err = conn.Write(ctx, kind, data); err == nil {
			return nil
		}
		// The session ended, and what the target sent last says why.
		err = in.wait(ctx)
	}
	switch {
	case timedOut(ctx):
		return []string{path + ": the message was not sent within " + bound()}
	case p.exp.closeCode != 0 && i == len(p.steps)-1:
		// A target may close the session over a message without reading all
		// of it: the close code is what the case expects of that.
		return nil
	default:
		return []string{path + ": " + p.sessionEnd(err, "before the message was sent")}
	}
}

// wire returns the kind and the bytes of the message that c gives.
func (c content) wire() (websocket.MessageType, []byte, error) {
	switch c.as {
	case "text":
		return websocket.MessageText, []byte(c.text), nil
	case "json":
		b, err := encodeJSON(c.json)
		return websocket.MessageText, b, err
	default:
		return websocket.MessageBinary, c.bytes, nil
	}
}

// checkMessage returns where got, the message that the step at path awaited,
// differs from want: text and base64 are exact, json is a subset of the
// decoded message.
func (p *prepared) checkMessage(path string, want content, got message) []string {
	switch {
	case want.as == "base64" && !got.binary:
		return []string{path + " is a text message, want a binary one"}
	case want.as != "base64" && got.binary:
		return []string{path + " is a binary message, want a text one"}
	}
	switch want.as {
	case "text":
		if string(got.data) != want.text {
			return []string{fmt.Sprintf("%s.text is %q, want %q", path, p.secrets.hide(string(got.data)), want.text)}
		}
	case "json":
		v, ok := oneJSON(got.data)
		if !ok {
			return []string{path + " is not one JSON value"}
		}
		return p.secrets.subset(path+".json", want.json, v)
	default:
		if !bytes.Equal(got.data, want.bytes) {
			return []string{fmt.Sprintf("%s.base64 is %s, want %s", path, p.secrets.text(octets(got.data)), secrets(nil).text(octets(want.bytes)))}
		}
	}
	return nil
}

// checkClose waits until the target closes the session, whose messages after
// the last step mean nothing to the case, and returns the failure of the code
// it closes with: 1005 stands for a close frame without a code, and 1006 for a
// connection that ends without a close frame.
func (p *prepared) checkClose(ctx context.Context, in *inbox) []string {
	err := in.wait(ctx)
	if timedOut(ctx) {
		return []string{"the target did not close the session within " + bound()}
	}
	want := websocket.StatusCode(p.exp.closeCode)
	if got := websocket.CloseStatus(err); got == want || (got == -1 && disconnected(err) && want == websocket.StatusAbnormalClosure) {
		return nil
	}
	if websocket.CloseStatus(err) == -1 && !disconnected(err) {
		return []string{p.sessionEnd(err, "before the target closed it")}
	}
	return []string{fmt.Sprintf("%s, want %d", p.sessionEnd(err, ""), want)}
}

// sessionEnd says how the session ended, err being what its reader returned,
// and when.
func (p *prepared) sessionEnd(err error, when string) string {
	if when != "" {
		when = " " + when
	}
	closed, ok := errors.AsType[websocket.CloseError](err)
	switch {
	case ok && closed.Code == websocket.StatusNoStatusRcvd:
		return "the target closed the session without a code" + when
	case ok && closed.Reason == "":
		return fmt.Sprintf("the target closed the session with %d%s", closed.Code, when)
	case ok:
		return fmt.Sprintf("the target closed the session with %d %q%s", closed.Code, p.secrets.hide(closed.Reason), when)
	case disconnected(err):
		return "the target ended the connection without closing the session" + when
	case errors.Is(err, websocket.ErrMessageTooBig):
		return "a message larger than " + formatSize(p.held) + " came" + when
	default:
		return "the session failed" + when + ": " + p.secrets.hide(sessionText(err))
	}
}

// disconnected reports the error of a connection that the target, or the
// network, ended.
func disconnected(err error) bool {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed) {
		return true
	}
	_, ok := errors.AsType[*net.OpError](err)
	return ok
}

// sessionText returns the text of an error of the WebSocket library without
// the words that say which of its calls failed.
func sessionText(err error) string {
	text := err.Error()
	for _, prefix := range []string{"failed to WebSocket dial: ", "failed to get reader: ", "failed to read: "} {
		text = strings.TrimPrefix(text, prefix)
	}
	return text
}

// message is one message of a session.
type message struct {
	binary bool
	data   []byte
}

// messageCost is what a waiting message counts beside its bytes, so that empty
// ones are bounded too.
const messageCost = 64

// inbox holds the messages that a target sent and no step has awaited yet.
// They take at most room bytes, one message aside; the target waits with
// those after them.
type inbox struct {
	mu sync.Mutex
	// changed signals a change of any field below.
	changed *sync.Cond
	queue   []message
	size    int64
	room    int64
	// end is why no message comes any more.
	end error
}

// newInbox returns an empty inbox.
func newInbox(room int64) *inbox {
	in := &inbox{room: room}
	in.changed = sync.NewCond(&in.mu)
	return in
}

// fill reads the messages of conn until the session or ctx ends. It reads
// while the steps run, so that pings are answered, a close frame is seen at
// once, and neither side waits for the other to read.
func (in *inbox) fill(ctx context.Context, conn *websocket.Conn) {
	for {
		kind, data, err := conn.Read(ctx)
		if err == nil {
			err = in.put(ctx, message{binary: kind == websocket.MessageBinary, data: data})
		}
		if err != nil {
			in.mu.Lock()
			in.end = err
			in.changed.Broadcast()
			in.mu.Unlock()
			return
		}
	}
}

// until waits, with the lock held, until ready is true or ctx ends.
func (in *inbox) until(ctx context.Context, ready func() bool) error {
	stop := context.AfterFunc(ctx, func() {
		in.mu.Lock()
		defer in.mu.Unlock()
		in.changed.Broadcast()
	})
	defer stop()
	for !ready() {
		if err := ended(ctx); err != nil {
			return err
		}
		in.changed.Wait()
	}
	return nil
}

// put adds m once there is room for it.
func (in *inbox) put(ctx context.Context, m message) error {
	in.mu.Lock()
	defer in.mu.Unlock()
	if err := in.until(ctx, func() bool { return len(in.queue) == 0 || in.size+m.cost() <= in.room }); err != nil {
		return err
	}
	in.queue = append(in.queue, m)
	in.size += m.cost()
	in.changed.Broadcast()
	return nil
}

// cost is what m counts in an inbox.
func (m message) cost() int64 { return int64(len(m.data)) + messageCost }

// take waits for the next message and removes it; its error is why none
// comes.
func (in *inbox) take(ctx context.Context) (message, error) {
	in.mu.Lock()
	defer in.mu.Unlock()
	if err := in.until(ctx, func() bool { return len(in.queue) > 0 || in.end != nil }); err != nil {
		return message{}, err
	}
	if len(in.queue) == 0 {
		return message{}, in.end
	}
	m := in.queue[0]
	in.queue = in.queue[1:]
	in.size -= m.cost()
	in.changed.Broadcast()
	return m, nil
}

// wait drops every message until none comes any more, and returns why.
func (in *inbox) wait(ctx context.Context) error {
	for {
		if _, err := in.take(ctx); err != nil {
			return err
		}
	}
}

// over returns why no message comes any more, and nil while one may.
func (in *inbox) over() error {
	in.mu.Lock()
	defer in.mu.Unlock()
	return in.end
}
