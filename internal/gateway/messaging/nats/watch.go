// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package nats

import (
	"bytes"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

const (
	// longestLine is the longest line that a server may send (target). The
	// longest one, INFO, names the servers of a cluster.
	longestLine = 64 << 10
	// largestReply is the largest message that a server may send to a client that
	// publishes (target). It gets nothing but confirmations.
	largestReply = 64 << 10
)

var (
	errLine     = fmt.Errorf("a line of the server is longer than %d bytes", longestLine)
	errProtocol = errors.New("the server does not speak the protocol of NATS")
)

// watch follows what a server sends before the library reads it. The library
// keeps a line until it ends and makes room for a message as large as the server
// says, so a watch ends the connection when either is over its bound.
type watch struct {
	// largest is the largest message that may come.
	largest int
	// info gets what an INFO says, and complain the text of an error. They return
	// why the connection ends with it, or nil when it goes on.
	info     func(text []byte) error
	complain func(text string) error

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
	switch strings.ToUpper(verb) {
	case "MSG", "HMSG":
		size, err := strconv.Atoi(rest[strings.LastIndexByte(rest, ' ')+1:])
		if err != nil || size < 0 {
			return fmt.Errorf("%w: %.40q", errProtocol, line)
		}
		if size > w.largest {
			return fmt.Errorf("a message of the server has %d bytes, more than %d", size, w.largest)
		}
		w.rest = size + len("\r\n")
	case "INFO":
		return w.info([]byte(rest))
	case "-ERR":
		return w.complain(strings.Trim(strings.TrimSpace(rest), "'"))
	case "PING", "PONG", "+OK":
	default:
		return fmt.Errorf("%w: %.40q", errProtocol, line)
	}
	return nil
}
