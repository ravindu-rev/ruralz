// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package nats

import (
	"bufio"
	"crypto/tls"
	"io"
	"net"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/wire/wiretest"
)

// greeting is what a server says first that has all that a client needs.
const greeting = `INFO {"server_id":"S","version":"2.11.0","proto":1,"headers":true,"max_payload":1048576}`

// stage is a wiretest.Stage whose brokers are servers of NATS.
type stage struct{ *wiretest.Stage }

func newStage(t *testing.T) *stage {
	t.Helper()
	return &stage{wiretest.NewStage(t)}
}

// play lets script answer each connection to address from now on, and nobody
// without a script.
func (s *stage) play(address string, script func(p *peer)) {
	if script == nil {
		s.Play(address, nil)
		return
	}
	s.Play(address, func(conn net.Conn) { script(newPeer(conn)) })
}

// peer is the server's end of a connection.
type peer struct {
	conn net.Conn
	from *bufio.Reader
	// mute says that it answers no ping.
	mute atomic.Bool
}

func newPeer(conn net.Conn) *peer { return &peer{conn: conn, from: bufio.NewReader(conn)} }

func (p *peer) say(line string) { _, _ = io.WriteString(p.conn, line+"\r\n") }

// secure says the INFO and starts TLS. The client has sent the beginning of TLS
// by then, which here waits until somebody reads it.
func (p *peer) secure(info string, cfg *tls.Config) *peer {
	if _, err := p.from.Peek(1); err != nil {
		return p
	}
	p.say(info)
	return newPeer(tls.Server(&peeked{Conn: p.conn, from: p.from}, cfg))
}

// peeked is a connection of which a reader holds the next bytes.
type peeked struct {
	net.Conn
	from *bufio.Reader
}

func (p *peeked) Read(b []byte) (int, error) { return p.from.Read(b) }

// next returns the next line of the client and, for a message, what follows it.
// ok is false once the client has left.
func (p *peer) next() (line, payload string, ok bool) {
	line, err := p.from.ReadString('\n')
	if err != nil {
		return "", "", false
	}
	line = strings.TrimSuffix(line, "\r\n")
	if verb, _, _ := strings.Cut(line, " "); verb != "PUB" && verb != "HPUB" {
		return line, "", true
	}
	n, err := strconv.Atoi(line[strings.LastIndexByte(line, ' ')+1:])
	if err != nil {
		return "", "", false
	}
	b := make([]byte, n+2)
	if _, err := io.ReadFull(p.from, b); err != nil {
		return "", "", false
	}
	return line, string(b[:n]), true
}

// welcome plays the server until the client with acks all is connected.
func (p *peer) welcome() {
	p.say(greeting)
	for pings := 0; pings < 2; {
		line, _, ok := p.next()
		if !ok {
			return
		}
		if line == "PING" {
			pings++
			p.say("PONG")
		}
	}
}

// serve answers the pings of the client until it leaves, and gives each message
// to take.
func (p *peer) serve(take func(line, payload string)) {
	for {
		line, payload, ok := p.next()
		switch {
		case !ok:
			return
		case line == "PING" && !p.mute.Load():
			p.say("PONG")
		case strings.HasPrefix(line, "PUB ") || strings.HasPrefix(line, "HPUB "):
			take(line, payload)
		}
	}
}

// confirm answers the message of line as a stream does.
func (p *peer) confirm(line, _ string) { p.reply(line, stored(nil)) }

// reply answers the message of line with body, if it asks for an answer.
func (p *peer) reply(line, body string) {
	if to := replyTo(line); to != "" {
		p.say("MSG " + to + " 1 " + strconv.Itoa(len(body)) + "\r\n" + body)
	}
}

// replyTo returns the reply subject of a message.
func replyTo(line string) string {
	f := strings.Fields(line)
	if f[0] == "HPUB" {
		f = f[:len(f)-1]
	}
	if len(f) < 4 {
		return ""
	}
	return f[2]
}

func (*peer) ignore(string, string) {}
