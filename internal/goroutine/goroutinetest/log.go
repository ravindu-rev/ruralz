// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package goroutinetest

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// Log is what a logger wrote, one record a line.
type Log struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

// NewLog returns a logger and the Log that it writes to.
func NewLog() (*slog.Logger, *Log) {
	l := &Log{}
	return slog.New(slog.NewTextHandler(l, nil)), l
}

// Write implements io.Writer.
func (l *Log) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(b)
}

// String returns the records so far.
func (l *Log) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// Records returns the records so far whose message is msg.
func (l *Log) Records(msg string) []string {
	var found []string
	for line := range strings.Lines(l.String()) {
		if strings.Contains(line, " msg=\""+msg+"\" ") {
			found = append(found, line)
		}
	}
	return found
}

// Fault checks that one record tells of the panic of Panic: at error, with the message
// msg, the type and the stack of the panic, and the attributes attrs, such as
// "upstream=orders". No record may have its value.
func (l *Log) Fault(t testing.TB, msg string, attrs ...string) {
	t.Helper()
	NoValue(t, "the log", l.String())
	found := l.Records(msg)
	if len(found) != 1 {
		t.Errorf("%d records say %q, want 1; the log is\n%s", len(found), msg, l)
		return
	}
	for _, want := range append([]string{"level=ERROR", "panic_type=string", Place}, attrs...) {
		if !strings.Contains(found[0], want) {
			t.Errorf("the record of the panic is\n%s\nwithout %q", found[0], want)
		}
	}
}

// Logger returns a logger to next that panics, once, at the first record with
// the message msg.
func Logger(next slog.Handler, msg string) *slog.Logger {
	return slog.New(&handler{Handler: next, msg: msg, done: &atomic.Bool{}})
}

// handler is the slog.Handler of a Logger.
type handler struct {
	slog.Handler
	msg  string
	done *atomic.Bool
}

// Enabled implements slog.Handler: every record comes here, whatever next takes.
func (*handler) Enabled(context.Context, slog.Level) bool { return true }

// Handle implements slog.Handler.
func (h *handler) Handle(ctx context.Context, r slog.Record) error {
	if r.Message == h.msg && h.done.CompareAndSwap(false, true) {
		Panic()
	}
	if !h.Handler.Enabled(ctx, r.Level) {
		return nil
	}
	return h.Handler.Handle(ctx, r)
}

// WithAttrs implements slog.Handler.
func (h *handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &handler{Handler: h.Handler.WithAttrs(attrs), msg: h.msg, done: h.done}
}

// WithGroup implements slog.Handler.
func (h *handler) WithGroup(name string) slog.Handler {
	return &handler{Handler: h.Handler.WithGroup(name), msg: h.msg, done: h.done}
}
