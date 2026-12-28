// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package grpc

import (
	"compress/gzip"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"net/http"

	"connectrpc.com/connect"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// compressFrom is the least size of a message that is compressed for a client
// that takes it so. A smaller one takes one packet either way
// (docs/architecture/07-multi-protocol.md "Compression").
const compressFrom = 1 << 10

// outlet is where the messages of an answer go. connect-go writes the header section
// ahead of them and the end behind them. The Server writes the messages itself, out of
// the memory that they stand in: connect-go would copy each one, and compress it, into
// memory that it keeps and nobody counts.
type outlet struct {
	// call is the answer as connect-go has it, and w what both write to.
	call   *connect.ServerStream[frame]
	w      *flusher
	prefix [prefixBytes]byte
}

// open sends the header section, ahead of a first message that may be long in coming.
func (o *outlet) open() error { return o.call.Send(nil) }

// trailer returns the metadata behind the messages.
func (o *outlet) trailer() http.Header { return o.call.ResponseTrailer() }

// send sends msg, which is compressed when zipped says so. The header section is out.
func (o *outlet) send(msg []byte, zipped bool) error {
	n := uint64(len(msg))
	if n > math.MaxUint32 {
		return fmt.Errorf("grpc: a message of %d bytes is too long for an envelope", n)
	}
	o.prefix[0] = 0
	if zipped {
		o.prefix[0] = flagCompressed
	}
	binary.BigEndian.PutUint32(o.prefix[1:], uint32(n))
	if _, err := o.w.Write(o.prefix[:]); err != nil {
		return err
	}
	if _, err := o.w.Write(msg); err != nil {
		return err
	}
	o.w.Flush()
	return nil
}

// only sends the one message of an answer, together with the header section.
func (o *outlet) only(msg []byte, zipped bool) error {
	o.w.held = true
	err := o.open()
	o.w.held = false
	if err != nil {
		return err
	}
	return o.send(msg, zipped)
}

// flusher is the http.ResponseWriter of an answer. While held is set nothing goes out
// that waits for what comes behind it.
type flusher struct {
	http.ResponseWriter
	held bool
}

var _ http.Flusher = (*flusher)(nil)

// Flush implements http.Flusher.
func (f *flusher) Flush() {
	if f.held {
		return
	}
	if w, ok := f.ResponseWriter.(http.Flusher); ok {
		w.Flush()
	}
}

// deflated returns the most bytes that n bytes take once they are compressed: where
// they do not get shorter, every 64 KiB of them have five more, and the whole a header
// and a trailer.
func deflated(n int64) int64 { return n + n>>11 + 64 }

// deflate writes p to to, compressed. What it takes to compress is more than most
// messages are, so there are no more at once than the Node has processors: no work of
// one ever waits.
func (l *Library) deflate(to *jsonval.Buffer, p []byte) error {
	l.deflating <- struct{}{}
	defer func() { <-l.deflating }()
	z, _ := l.deflaters.Get().(*gzip.Writer)
	defer func() {
		z.Reset(io.Discard)
		l.deflaters.Put(z)
	}()
	z.Reset(appender{to})
	if _, err := z.Write(p); err != nil {
		return err
	}
	return z.Close()
}

// appender writes to a Buffer, whose error is that of a text that does not fit.
type appender struct{ to *jsonval.Buffer }

// Write implements io.Writer.
func (a appender) Write(p []byte) (int, error) {
	if a.to.Append(p); a.to.Err() != nil {
		return 0, a.to.Err()
	}
	return len(p), nil
}
