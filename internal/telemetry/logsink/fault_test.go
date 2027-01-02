// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package logsink

import (
	"context"
	"errors"
	"log/slog"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
)

// brokenWriter is a stdout whose writes panic while broken is set.
type brokenWriter struct {
	syncBuffer
	broken atomic.Bool
}

func (w *brokenWriter) Write(p []byte) (int, error) {
	if w.broken.Load() {
		goroutinetest.Panic()
	}
	return w.syncBuffer.Write(p)
}

// brokenError is an error over another one, and its text panics.
type brokenError struct{ over error }

func (brokenError) Error() string {
	goroutinetest.Panic()
	return ""
}

func (b brokenError) Unwrap() error { return b.over }

// brokenJSON is a value whose JSON panics.
type brokenJSON struct{}

func (brokenJSON) MarshalJSON() ([]byte, error) {
	goroutinetest.Panic()
	return nil, nil
}

// brokenValuer is a value whose form for the log panics.
type brokenValuer struct{}

func (brokenValuer) LogValue() slog.Value {
	goroutinetest.Panic()
	return slog.Value{}
}

// TestPanicOfAnAttribute: an attribute whose own method panics keeps neither its
// record nor the other attributes from the log, which does not have the value of
// the panic.
func TestPanicOfAnAttribute(t *testing.T) {
	const text = "!PANIC: a value of type string"
	for name, tt := range map[string]struct {
		value any
		want  string
	}{
		"error":            {brokenError{errors.New("refused")}, text},
		"error with a URL": {brokenError{&url.Error{Op: "Get", URL: "http://h/", Err: errors.New("refused")}}, text},
		"JSON":             {brokenJSON{}, text},
		"value for a log":  {brokenValuer{}, "LogValue panicked"},
	} {
		t.Run(name, func(t *testing.T) {
			s, out := newSink(t, Options{})
			s.Logger("c").InfoContext(t.Context(), "m", slog.Any("broken", tt.value), slog.String("other", "kept"))
			drain(s)
			line := out.lines(t)[0]
			m := object(t, line)
			if got, _ := m["broken"].(string); !strings.HasPrefix(got, tt.want) || m["other"] != "kept" {
				t.Errorf("the line is %s, want %q for the attribute that panics", line, tt.want)
			}
			goroutinetest.NoValue(t, "the line", line)
		})
	}
}

// TestRunAfterAPanic: a panic of a write goes on in Run, the lines of the batch
// count as lost and give their bytes back, and the next Run writes on.
func TestRunAfterAPanic(t *testing.T) {
	w := &brokenWriter{}
	s, _ := newSink(t, Options{Stdout: w})
	log := s.Logger("c")
	// A Run whose context has ended writes what is queued and returns.
	over, cancel := context.WithCancel(t.Context())
	cancel()
	w.broken.Store(true)
	log.InfoContext(t.Context(), "lost")
	log.InfoContext(t.Context(), "lost")
	goroutinetest.Check(t, goroutinetest.Caught(func() { _ = s.Run(over) }))
	if s.running.Load() {
		t.Error("the worker still counts as running")
	}
	s.final()
	if st := s.Stats(); st.ExportError != 2 || st.QueueFull != 0 {
		t.Errorf("stats %+v, want 2 lines lost to the write", st)
	}
	if n := s.bytes.Load(); n != 0 {
		t.Errorf("%d bytes of the queue are still taken", n)
	}
	w.broken.Store(false)
	log.InfoContext(t.Context(), "written")
	if err := s.Run(over); err != nil {
		t.Errorf("the next Run = %v", err)
	}
	if out := w.String(); strings.Contains(out, "lost") || !strings.Contains(out, "written") {
		t.Errorf("stdout has %q, want the line after the panic alone", out)
	}
	if st := s.Stats(); st.ExportError != 2 {
		t.Errorf("%d lines lost after the second Run, want the 2 of the first", st.ExportError)
	}
}
