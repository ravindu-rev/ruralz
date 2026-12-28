// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package sse

import "time"

// Position is where in an event stream its last byte leaves a client, told
// from its last three bytes, so that a stream which is copied and not read
// can still be ended in its own words. The zero value is the beginning of a
// stream.
type Position struct {
	// last holds the last bytes, the latest one last, each XORed with LF: at
	// the beginning of a stream a client is where blank lines leave it.
	last [3]byte
}

// Write records that b was sent.
func (p *Position) Write(b []byte) {
	for _, c := range b[max(len(b)-len(p.last), 0):] {
		p.last = [3]byte{p.last[1], p.last[2], c ^ '\n'}
	}
}

// Between reports whether the client has every event whole: at the beginning
// and behind a blank line. A line that no blank line follows may belong to an
// event, a comment line too.
func (p *Position) Between() bool {
	before := p.back(1)
	if p.back(0) == '\n' && before == '\r' {
		// They end one line together.
		before = p.back(2)
	}
	return !p.midLine() && !inLine(before)
}

// midLine reports whether the last line has not ended.
func (p *Position) midLine() bool { return inLine(p.back(0)) }

// back returns the byte n before the last.
func (p *Position) back(n int) byte { return p.last[len(p.last)-1-n] ^ '\n' }

// inLine reports whether a line goes on behind c.
func inLine(c byte) bool { return c != '\n' && c != '\r' }

// AppendRetry appends the hint that has the client wait d before it connects
// again, for a stream that ends here with nothing wrong. It ends the line it
// interrupts. Only between events does it add the blank line after which
// every client has read it: elsewhere that would hand the client an event
// the stream was cut in.
func (p *Position) AppendRetry(dst []byte, d time.Duration) []byte {
	if p.midLine() {
		dst = append(dst, '\n')
	}
	dst = appendRetry(dst, d)
	if p.Between() {
		dst = append(dst, '\n')
	}
	return dst
}

// AppendError appends the event that ends a stream with an error: its name is
// error and its data the problem document of the RZ code. It may only follow
// whole events (Position.Between).
func AppendError(dst, problem []byte) []byte {
	e := Event{Name: []byte("error"), Data: problem, HasData: true}
	return e.Append(dst)
}
