// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package upstream

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"sync"
	"time"

	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// defaultGrace is Options.Grace when it is zero: the grace period of a retired
// snapshot (docs/architecture/03-data-plane.md "Why no in-flight request is
// dropped").
const defaultGrace = 30 * time.Second

// errGrace is why a client of a broker is closed that still has messages.
var errGrace = errors.New("upstream: the grace period of the client is over")

// ends are the clients of brokers that take no further message and wait to be
// closed. Run closes them, each on a goroutine of its own, since a client waits for
// what its broker has not confirmed yet. There are as many of them as messages wait
// for their confirmation at most, one that has none being closed at once. Without a
// Run nothing is waited for.
type ends struct {
	mu      sync.Mutex
	running bool
	queue   []*brokerClient
	// open counts the clients of the Node that are not closed yet, and fewer is
	// closed, and made anew, each time that one of them is.
	open  int
	fewer chan struct{}
}

// add queues c, which was retired.
func (e *ends) add(c *brokerClient) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.queue = append(e.queue, c)
}

// opened counts a client, and closed uncounts one.
func (e *ends) opened() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.open++
}

func (e *ends) closed() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.open--
	close(e.fewer)
	e.fewer = make(chan struct{})
}

// take empties the queue for a Run, or for somebody else while there is none.
func (e *ends) take(run bool) []*brokerClient {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.running != run {
		return nil
	}
	q := e.queue
	e.queue = nil
	return q
}

// run says whether a Run closes the clients from now on.
func (e *ends) run(on bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.running = on
}

// endBrokers starts to close the clients that were retired since the last call, on
// goroutines of Run.
func (m *Manager) endBrokers(ctx context.Context, wg *sync.WaitGroup) {
	for _, c := range m.ends.take(true) {
		wg.Go(func() { c.end(ctx) })
	}
}

// sweep closes the clients that were retired while no Run is there to do it, before
// the Node has begun to serve and after it has ended.
func (m *Manager) sweep() {
	queue := m.ends.take(false)
	if len(queue) == 0 {
		return
	}
	over, cancel := context.WithCancelCause(context.Background())
	cancel(errGrace)
	for _, c := range queue {
		c.end(over)
	}
}

// end closes c once the messages that it took have ended, and at c.by or the end of
// ctx at the latest: what it still has then fails. Afterwards c holds nothing of
// any message. A panic in the client ends it too, and nothing else
// (docs/architecture/03-data-plane.md "Goroutines"); the log names its type and not its
// value, which could hold a part of a message.
func (c *brokerClient) end(ctx context.Context) {
	rt := c.l.b.rt
	ctx, dl := resilience.WithDeadline(ctx, rt.m.clk, c.by, errGrace)
	defer dl.Cancel()
	defer c.l.closed()
	defer func() {
		if v := recover(); v != nil {
			rt.m.log.ErrorContext(ctx, msgBrokerPanic, catalog.KeyUpstream, rt.name,
				catalog.KeyPanicType, fmt.Sprintf("%T", v), catalog.KeyStack, string(debug.Stack()))
		}
	}()
	select {
	case <-c.idle:
	case <-ctx.Done():
	}
	c.pub.Close(ctx)
}

// AwaitBrokers returns once every client of a message broker is closed, which takes
// until the last message is confirmed after the snapshots have closed, or with the
// cause of ctx. A Drain calls it after the last request has ended
// (docs/architecture/07-multi-protocol.md "Connections to brokers").
func (m *Manager) AwaitBrokers(ctx context.Context) error {
	for {
		m.ends.mu.Lock()
		open, fewer := m.ends.open, m.ends.fewer
		m.ends.mu.Unlock()
		if open == 0 {
			return nil
		}
		select {
		case <-fewer:
		case <-ctx.Done():
			return context.Cause(ctx)
		}
	}
}
