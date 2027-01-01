// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package nats

import (
	"bytes"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
)

const (
	// longestLine is the longest line that a server may send (target). The
	// longest one, INFO, names the servers of a cluster.
	longestLine = 64 << 10
	// largestReply is the largest message that a server may send to a client that
	// publishes (target). It gets nothing but confirmations.
	largestReply = 64 << 10
	// largestMessage is the largest one for a client that consumes: what max_payload
	// of a server can be at most, and room for the headers that the server adds
	// (target). The server at the other end of the connection need not be the one
	// that took the message, so its own max_payload says nothing.
	largestMessage = ingress.MaxMessageBytes + 64<<10
	// largestHeaders is the largest header block of a message (target): the 64 KiB
	// that a stream takes with one, and as much for the headers that the server
	// adds. The library makes up to 50 times as much of it, or a little more.
	largestHeaders = 128 << 10
)

var (
	errLine     = fmt.Errorf("a line of the server is longer than %d bytes", longestLine)
	errProtocol = errors.New("the server does not speak the protocol of NATS")
)

// watch follows what a server sends before the library reads it. The library
// keeps a line until it ends, and makes room for a message as large as the server
// says and for many times its headers, so a watch ends the connection when one of
// these is over its bound.
type watch struct {
	// largest is the largest message that may come.
	largest int
	// info gets what an INFO says, and complain the text of an error. They return
	// why the connection ends with it, or nil when it goes on.
	info     func(text []byte) error
	complain func(text string) error
	// pong, when not nil, is told each PONG.
	pong func()

	line []byte
	// rest is how much of a message is still to come, its line end included.
	rest int
}

// see takes the next bytes of the server.
func (w *watch) see(p []byte) error {
	for len(p) > 0 {
		if w.rest > 0 {
			n := min(w.rest, len(p))
			w.rest -= n
			p = p[n:]
			continue
		}
		end := bytes.IndexByte(p, '\n') + 1
		n := end
		if end == 0 {
			n = len(p)
		}
		if len(w.line)+n > longestLine {
			return errLine
		}
		w.line = append(w.line, p[:n]...)
		p = p[n:]
		if end == 0 {
			return nil
		}
		err := w.read(strings.TrimRight(string(w.line), "\r\n"))
		w.line = w.line[:0]
		if err != nil {
			return err
		}
	}
	return nil
}

// read takes one line.
func (w *watch) read(line string) error {
	verb, rest, _ := strings.Cut(line, " ")
	switch verb = strings.ToUpper(verb); verb {
	case "MSG", "HMSG":
		before, size, err := sizeIn(rest)
		headers := 0
		if err == nil && verb == "HMSG" {
			_, headers, err = sizeIn(before)
		}
		switch {
		case err != nil:
			return fmt.Errorf("%w: %.40q", errProtocol, line)
		case size > w.largest:
			return fmt.Errorf("a message of the server has %d bytes, more than %d", size, w.largest)
		case headers > largestHeaders:
			return fmt.Errorf("a message of the server has %d bytes of headers, more than %d", headers, largestHeaders)
		}
		w.rest = size + len("\r\n")
	case "INFO":
		return w.info([]byte(rest))
	case "-ERR":
		return w.complain(strings.Trim(strings.TrimSpace(rest), "'"))
	case "PONG":
		if w.pong != nil {
			w.pong()
		}
	case "PING", "+OK":
	default:
		return fmt.Errorf("%w: %.40q", errProtocol, line)
	}
	return nil
}

// sizeIn returns the size that a line ends with, and what is before it.
func sizeIn(line string) (before string, size int, err error) {
	at := strings.LastIndexByte(line, ' ')
	if size, err = strconv.Atoi(line[at+1:]); err == nil && size < 0 {
		err = errProtocol
	}
	return line[:max(at, 0)], size, err
}
