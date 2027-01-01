// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package messagingtest

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/faultlog"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
)

// msgPanic is the message of a record about a panic.
const msgPanic = "message broker client panic recovered"

// Panics is a log that has the panics which a client recovers from, each written as the
// Upstream Manager writes it (docs/architecture/03-data-plane.md "Faults").
type Panics struct{ log *goroutinetest.Log }

// Hear returns a log that hears of the panics of a client with the settings c.
func Hear(c *messaging.Connection) *Panics {
	logger, log := goroutinetest.NewLog()
	c.OnRecover = func(f goroutine.Fault) { logger.Error(msgPanic, faultlog.Attrs(f)...) }
	return &Panics{log: log}
}

// Count returns how many panics the client has told of so far.
func (p *Panics) Count() int { return len(p.log.Records(msgPanic)) }

// String returns the log.
func (p *Panics) String() string { return p.log.String() }

// Once checks that the client has told of goroutinetest.Panic one time, which the log
// has at error with the type of the value and the stack of the place. The value may be a
// part of a message, so that neither the log has it nor one of said, which are the
// states and the errors that the client gave out.
func (p *Panics) Once(t testing.TB, said ...any) {
	t.Helper()
	p.log.Fault(t, msgPanic)
	Hides(t, goroutinetest.Value, append(said, p)...)
}

// Hides checks that none of said has value in its text.
func Hides(t testing.TB, value string, said ...any) {
	t.Helper()
	for _, s := range said {
		if text := fmt.Sprintf("%v %+v", s, s); strings.Contains(text, value) {
			t.Errorf("a %T has the value %q: %s", s, value, text)
		}
	}
}

// Spoil has a connection of a client with the settings c panic with goroutinetest.Panic,
// once, as goroutinetest.Value goes over it, which is the value of a message then: as
// the client writes the message, or as it reads it.
func Spoil(c *messaging.Connection) {
	dial, panicked := c.Dial, &atomic.Bool{}
	c.Dial = func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := dial(ctx, network, address)
		if err != nil {
			return nil, err
		}
		return &spoiled{Conn: conn, panicked: panicked}, nil
	}
}

// spoiled is a connection of Spoil.
type spoiled struct {
	net.Conn
	panicked *atomic.Bool

	mu sync.Mutex
	// came and went are what went over the connection so far, either way.
	came, went []byte
}

// Read implements net.Conn.
func (s *spoiled) Read(p []byte) (int, error) {
	n, err := s.Conn.Read(p)
	s.see(&s.came, p[:n])
	return n, err
}

// Write implements net.Conn.
func (s *spoiled) Write(p []byte) (int, error) {
	s.see(&s.went, p)
	return s.Conn.Write(p)
}

// see adds p to all, and panics once that has the value.
func (s *spoiled) see(all *[]byte, p []byte) {
	s.mu.Lock()
	*all = append(*all, p...)
	found := bytes.Contains(*all, []byte(goroutinetest.Value))
	s.mu.Unlock()
	if found && s.panicked.CompareAndSwap(false, true) {
		goroutinetest.Panic()
	}
}
