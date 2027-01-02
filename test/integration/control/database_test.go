// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration && linux

package control_test

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/controlstore/controlstoretest/postgresserver"
	"github.com/ravindu-rev/ruralz/internal/milestone"
)

// database is the PostgreSQL server that holds the Control Store of a
// deployment. Each replica reaches it by a port of its own on the replica's
// network, so a replica that is cut off is cut off from the database too. The
// server runs in another process: what goes over these ports says when it still
// works for this one.
type database struct {
	*postgresserver.Server
	// away is whether the server does not run.
	away atomic.Bool
	// owed counts the requests that the server has not answered, and heard is
	// when anything went to it or came from it last.
	owed  atomic.Int64
	heard atomic.Pointer[time.Time]
}

// hush is how long nothing goes over the connections of the database before
// this process counts as idle: what a transaction tells the other replicas
// reaches them a moment after its answer.
const hush = 2 * time.Millisecond

// onDatabase has the deployment that is set up next keep its Control Store in
// a PostgreSQL database of its own, as the replicas of a preview build do. It
// skips the test where this machine has no PostgreSQL.
func (s *site) onDatabase(t *testing.T) {
	t.Helper()
	b := &database{Server: postgresserver.Start(t, postgresserver.Process, postgresserver.Options{})}
	b.heard.Store(&time.Time{})
	preview := milestone.Preview()
	s.database, s.runs.serving = b, &preview
}

// works reports whether the server works for this process: it owes an answer,
// or just gave one.
func (b *database) works() bool {
	return b.owed.Load() > 0 || time.Since(*b.heard.Load()) < hush
}

// crash ends the server as the loss of its machine does.
func (b *database) crash() {
	b.away.Store(true)
	b.Crash()
}

// back starts the server again.
func (b *database) back() {
	b.Restart()
	b.away.Store(false)
}

// connect gives a replica its port of the database and the file with its
// connection string.
func (b *database) connect(t *testing.T, r *replica) {
	t.Helper()
	owner := r.d.owner
	ln, err := (&net.ListenConfig{}).Listen(owner.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.WithoutCancel(owner.Context()))
	linked := r.link.listen(ln)
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			c, err := linked.Accept()
			if err != nil {
				return
			}
			wg.Go(func() { b.carry(ctx, c) })
		}
	})
	owner.Cleanup(func() {
		_ = ln.Close()
		cancel()
		wg.Wait()
	})
	r.urlFile = filepath.Join(filepath.Dir(r.config), "database-url")
	writeFile(t, r.urlFile, b.URL(postgresserver.Owner(), ln.Addr().String())+"\n")
}

// carry joins a connection of a replica to one with the server until either
// side or ctx ends it.
func (b *database) carry(ctx context.Context, replica net.Conn) {
	server, err := (&net.Dialer{}).DialContext(ctx, "tcp", b.Addr())
	if err != nil {
		_ = replica.Close()
		return
	}
	end := func() {
		_ = replica.Close()
		_ = server.Close()
	}
	defer context.AfterFunc(ctx, end)()
	var owed atomic.Int64
	asked := &messages{bare: true, each: func(kind byte) {
		if kind == msgStart || kind == msgQuery || kind == msgSync {
			owed.Add(1)
			b.owed.Add(1)
		}
	}}
	answered := &messages{each: func(kind byte) {
		if kind == msgReady {
			owed.Add(-1)
			b.owed.Add(-1)
		}
	}}
	var wg sync.WaitGroup
	wg.Go(func() { _, _ = io.Copy(io.MultiWriter(b, asked, server), replica); end() })
	wg.Go(func() { _, _ = io.Copy(io.MultiWriter(replica, answered, b), server); end() })
	wg.Wait()
	b.owed.Add(-owed.Load())
}

// Write notes that something goes over a connection.
func (b *database) Write(p []byte) (int, error) {
	now := time.Now()
	b.heard.Store(&now)
	return len(p), nil
}

// The messages of PostgreSQL's protocol that end a request and its answer: a
// client ends one with a query or a Sync, or with the first message of a
// connection, which has no type, and the server ends its answer to each with a
// ReadyForQuery.
const (
	msgStart = 0
	msgQuery = 'Q'
	msgSync  = 'S'
	msgReady = 'Z'
)

// messages reads one direction of a connection of PostgreSQL's protocol: each
// message is a byte with its type, its length in four bytes, themselves
// included, and its body.
type messages struct {
	// each is called with the type of every message.
	each func(kind byte)
	// bare says that the next message has no type.
	bare bool
	// head is what came of the type and the length of the next message, and
	// left how much of the body of the one before is still to come.
	head []byte
	left int
}

// Write reads what follows on the connection.
func (m *messages) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 {
		if m.left > 0 {
			k := min(m.left, len(p))
			m.left -= k
			p = p[k:]
			continue
		}
		size := 5
		if m.bare {
			size = 4
		}
		k := min(size-len(m.head), len(p))
		m.head = append(m.head, p[:k]...)
		p = p[k:]
		if len(m.head) < size {
			break
		}
		kind := byte(msgStart)
		if !m.bare {
			kind = m.head[0]
		}
		m.left = int(binary.BigEndian.Uint32(m.head[size-4:])) - 4
		m.head, m.bare = m.head[:0], false
		m.each(kind)
	}
	return n, nil
}
