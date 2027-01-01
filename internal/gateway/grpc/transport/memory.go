// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package transport

import (
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"sync"

	"google.golang.org/grpc/mem"

	"github.com/ravindu-rev/ruralz/internal/goroutine"
)

// Memory is what the messages of a server are charged to. One goroutine at a time
// uses it: the one that reads the response or, while that waits for a message, one
// that makes room for it.
type Memory interface {
	// Reserve takes n bytes, and fails when they are not to be had at once. size is
	// the length of the message that is about to arrive in them, and 0 for what is
	// made of one that arrived.
	Reserve(size, n int64) error
	// Await is Reserve for a message that waits for its memory, until ctx ends. A
	// Memory of which nobody waits for any fails as Reserve does.
	Await(ctx context.Context, size, n int64) error
	// Release gives back n of the bytes.
	Release(n int64)
}

// uncounted is the Memory of a call that names none.
type uncounted struct{}

func (uncounted) Reserve(int64, int64) error                { return nil }
func (uncounted) Await(context.Context, int64, int64) error { return nil }
func (uncounted) Release(int64)                             {}

const (
	// piece is the memory that a message lies in, one behind the other: a server fills
	// the frames that it sends, whose payload is no longer than that (RFC 9113 section
	// 4.2), and each gets a buffer of its own.
	piece = 16 << 10
	// inflating is what a gzip reader takes, with what it looks back at.
	inflating = 48 << 10
)

// buffers returns the memory that grpc-go reads messages into, in powers of two up to
// the piece of a full frame: a server that does not fill its frames has a message take
// no more than twice its length.
func buffers() mem.BufferPool {
	p, err := mem.NewBinaryTieredBufferPool(11, 12, 13, 14)
	if err != nil {
		return mem.DefaultBufferPool()
	}
	return p
}

// taken returns what a message of size bytes takes as it arrives, with the prefix
// before it.
func taken(size int64) int64 { return (size + prefix + piece - 1) / piece * piece }

// arrived is a message of a server, in the memory that it arrived in or was
// decompressed into.
type arrived struct {
	data *mem.Reader
	// zipped tells that it is still compressed.
	zipped bool
	// held is what is reserved for it. One that fits into the window of its stream has
	// nothing reserved: that much of a stream comes before anybody asks for it.
	held int64
}

// read reads on in the message, and gives back what was reserved for the pieces that
// were read.
func (a *arrived) read(m Memory, p []byte) (int, error) {
	if a.data == nil {
		return 0, io.EOF
	}
	n, err := a.data.Read(p)
	left := int64(a.data.Remaining())
	if left == 0 {
		a.drop(m)
	} else if keep := taken(left) + piece; keep < a.held {
		m.Release(a.held - keep)
		a.held = keep
	}
	return n, err
}

// drop lets go of the message.
func (a *arrived) drop(m Memory) {
	if a.data != nil {
		_ = a.data.Close()
	}
	held := a.held
	*a = arrived{}
	if held > 0 {
		m.Release(held)
	}
}

// room is what orders the reservations of a call. They are made on the goroutine that
// reads its messages, but for the memory of one that is about to arrive.
type room struct {
	mu sync.Mutex
	// reading is set while the reader waits for a message.
	reading bool
	// held is what was reserved for it meanwhile, and wait the wait for that.
	held int64
	wait *wait
}

// wait is the wait of a message for its memory.
type wait struct {
	stop context.CancelFunc
	// done is closed once it is over. held is what was reserved then, and err why there
	// is no memory for the message: fault when that is a panic.
	done  chan struct{}
	held  int64
	err   error
	fault *goroutine.Fault
}

// receive takes the next message of the server. The rest of one that is larger than
// the window of its stream comes once its memory is reserved (admit).
func (c *call) receive() error {
	r := &c.room
	r.mu.Lock()
	r.reading = true
	r.mu.Unlock()
	err := c.stream.RecvMsg(&c.in)
	r.mu.Lock()
	r.reading = false
	w, held := r.wait, r.held
	r.wait, r.held = nil, 0
	r.mu.Unlock()
	var fault *goroutine.Fault
	if w != nil {
		w.stop()
		<-w.done
		held += w.held
		c.short, fault = w.err, w.fault
	}
	if err == nil && fault == nil {
		c.in.held = held
		return nil
	}
	if held > 0 {
		c.memory.Release(held)
	}
	if fault != nil {
		c.in.drop(c.memory)
		fault.Raise()
	}
	return err
}

// admit reserves the memory of a message of size bytes that the call reads and that
// its server may not send on its own, and reports whether the server may now. Where
// the message has to wait, it returns false and calls open once it has its memory. A
// call that cannot have it ends. It runs on the goroutine that writes to the
// connection, which never waits here.
func (c *call) admit(size int64, open func()) bool {
	r := &c.room
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.reading {
		// The call is over, and its server learns that next.
		return true
	}
	n := taken(size)
	if c.memory.Reserve(size, n) == nil {
		r.held += n
		return true
	}
	ctx, stop := context.WithCancel(c)
	w := &wait{stop: stop, done: make(chan struct{})}
	r.wait = w
	c.m.c.waits.Go(func() {
		// What the server learns then goes out on the connection that all calls share.
		defer goroutine.Catch(c.m.c.broke)
		defer stop()
		c.await(ctx, w, size, n)
		if w.err != nil {
			c.cancel(w.err)
		} else if w.held > 0 {
			open()
		}
	})
	return false
}

// await reserves the n bytes that a message of size bytes waits for, and ends w with what
// came of it. A panic is the call's alone: it goes on where the call reads the message
// (receive).
func (c *call) await(ctx context.Context, w *wait, size, n int64) {
	defer close(w.done)
	defer goroutine.Catch(func(f goroutine.Fault) { w.fault, w.err = &f, f.Err() })
	switch err := c.memory.Await(ctx, size, n); {
	case err == nil:
		w.held = n
	case ctx.Err() == nil:
		w.err = err
	}
}

// inflate decompresses the message that came into memory that it reserves as it goes.
// What it returns without having it is as for a message that did not arrive.
func (c *call) inflate() error {
	from := c.in.arrived
	c.in.arrived = arrived{}
	defer from.drop(c.memory)
	if c.short = c.memory.Reserve(0, inflating); c.short != nil {
		return c.short
	}
	defer c.memory.Release(inflating)
	z := c.p.inflater()
	defer c.p.keep(z)
	err := z.Reset(from.data)
	var out mem.BufferSlice
	var size, held int64
	defer func() {
		out.Free()
		if c.in.data == nil && held > 0 {
			c.memory.Release(held)
		}
	}()
	for err == nil {
		if c.short = c.memory.Reserve(0, piece); c.short != nil {
			return c.short
		}
		held += piece
		b, n := c.p.buffers.Get(piece), 0
		for n < piece && err == nil {
			var more int
			more, err = z.Read((*b)[n:])
			n += more
		}
		*b = (*b)[:n]
		out = append(out, mem.NewBuffer(b, c.p.buffers))
		if size += int64(n); size > c.in.limit {
			c.in.over = true
			return errOver
		}
	}
	if !errors.Is(err, io.EOF) {
		return fmt.Errorf("a message is no gzip: %w", err)
	}
	c.in.arrived = arrived{data: out.Reader(), held: held}
	return nil
}

// inflater returns a gzip reader, which the caller gives back with keep.
func (p *Pool) inflater() *gzip.Reader {
	if z, ok := p.inflaters.Get().(*gzip.Reader); ok {
		return z
	}
	return new(gzip.Reader)
}

// keep takes back a gzip reader and has it forget what it read from.
func (p *Pool) keep(z *gzip.Reader) {
	_ = z.Reset(new(mem.Reader))
	p.inflaters.Put(z)
}
