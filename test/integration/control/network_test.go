// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration && linux

package control_test

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"time"
)

// errCut answers a dial of an instance that is cut off.
var errCut = errors.New("the instance is cut off")

// link is the network of one instance: the connections it accepted and
// those it dialed. Cutting it ends them at once and refuses every other, as
// the end of a process does, so nothing the instance does from then on
// reaches anyone.
type link struct {
	mu    sync.Mutex
	cut   bool
	conns map[*linked]struct{}
}

func newLink() *link { return &link{conns: map[*linked]struct{}{}} }

// linked is a connection of a link.
type linked struct {
	net.Conn
	l *link
}

// Close closes the connection and forgets it.
func (c *linked) Close() error {
	c.l.mu.Lock()
	delete(c.l.conns, c)
	c.l.mu.Unlock()
	return c.Conn.Close()
}

// track takes a connection into the link, nil when it is cut.
func (l *link) track(c net.Conn) *linked {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.cut {
		_ = c.Close()
		return nil
	}
	t := &linked{Conn: c, l: l}
	l.conns[t] = struct{}{}
	return t
}

// dial opens a connection of the instance.
func (l *link) dial(ctx context.Context, network, address string) (net.Conn, error) {
	var d net.Dialer
	c, err := d.DialContext(ctx, network, address)
	if err != nil {
		return nil, err
	}
	if t := l.track(c); t != nil {
		return t, nil
	}
	return nil, errCut
}

// listen returns ln as a listener of the instance.
func (l *link) listen(ln net.Listener) net.Listener { return &linkedListener{Listener: ln, l: l} }

// linkedListener accepts the connections of a link.
type linkedListener struct {
	net.Listener
	l *link
}

// Accept returns the next connection the link takes.
func (ln *linkedListener) Accept() (net.Conn, error) {
	for {
		c, err := ln.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if t := ln.l.track(c); t != nil {
			return t, nil
		}
	}
}

// sever cuts the instance off.
func (l *link) sever() {
	l.mu.Lock()
	l.cut = true
	conns := l.conns
	l.conns = map[*linked]struct{}{}
	l.mu.Unlock()
	for c := range conns {
		_ = c.Conn.Close()
	}
}

// severed reports whether the instance is cut off.
func (l *link) severed() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.cut
}

// mend lets the instance have connections again.
func (l *link) mend() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.cut = false
}

// front is a load balancer, such as the address by which one Node knows Ruralz
// Control and that leads to the 8091 of the replicas: a connection goes to the
// next target that takes it.
type front struct {
	ln net.Listener

	mu      sync.Mutex
	targets func() []string
	next    int
	conns   map[net.Conn]struct{}
	wg      sync.WaitGroup
}

// newFront starts a front whose connections go to what targets returns, in
// turn from the one at first on. It takes connections from here on, those of
// a stranger that knew the port before as well.
func newFront(t *testing.T, first int, targets func() []string) *front {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &front{ln: ln, targets: targets, next: first, conns: map[net.Conn]struct{}{}}
	ctx, cancel := context.WithCancel(context.WithoutCancel(t.Context()))
	f.wg.Go(func() { f.serve(ctx) })
	t.Cleanup(func() {
		_ = ln.Close()
		cancel()
		f.wg.Wait()
	})
	return f
}

// address is the front's own.
func (f *front) address() string { return f.ln.Addr().String() }

// aim sends the connections from now on to what targets returns.
func (f *front) aim(targets func() []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.targets = targets
}

// hangUp ends the connections there are.
func (f *front) hangUp() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for c := range f.conns {
		_ = c.Close()
	}
}

// serve forwards the connections of the listener.
func (f *front) serve(ctx context.Context) {
	for {
		c, err := f.ln.Accept()
		if err != nil {
			return
		}
		f.wg.Go(func() { f.forward(ctx, c) })
	}
}

// forward forwards one connection until either side or the front ends it.
func (f *front) forward(ctx context.Context, c net.Conn) {
	up := f.connect(ctx)
	if up == nil {
		_ = c.Close()
		return
	}
	f.mu.Lock()
	f.conns[c], f.conns[up] = struct{}{}, struct{}{}
	f.mu.Unlock()
	end := func() {
		_ = c.Close()
		_ = up.Close()
	}
	defer context.AfterFunc(ctx, end)()
	var wg sync.WaitGroup
	wg.Go(func() { _, _ = io.Copy(up, c); end() })
	wg.Go(func() { _, _ = io.Copy(c, up); end() })
	wg.Wait()
	f.mu.Lock()
	delete(f.conns, c)
	delete(f.conns, up)
	f.mu.Unlock()
}

// connect connects to the next target that takes a connection.
func (f *front) connect(ctx context.Context) net.Conn {
	f.mu.Lock()
	find, first := f.targets, f.next
	f.next++
	f.mu.Unlock()
	targets := find()
	d := net.Dialer{Timeout: 5 * time.Second}
	for i := range targets {
		if c, err := d.DialContext(ctx, "tcp", targets[(first+i)%len(targets)]); err == nil {
			return c
		}
	}
	return nil
}
