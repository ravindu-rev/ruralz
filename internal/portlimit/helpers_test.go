// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package portlimit

import (
	"context"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/portlimit/portlimittest"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

func epoch() time.Time { return time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC) }

// counter is an emit.Counter that a test reads.
type counter struct{ n atomic.Uint64 }

func (c *counter) Add(_ emit.Stripe, n uint64) { c.n.Add(n) }

// journal keeps the records of a logger.
type journal struct {
	slog.Handler
	mu      sync.Mutex
	records []map[string]any
}

func newJournal() *journal { return &journal{Handler: slog.DiscardHandler} }

func (j *journal) Enabled(context.Context, slog.Level) bool { return true }

func (j *journal) Handle(_ context.Context, r slog.Record) error {
	m := map[string]any{"": r.Message}
	r.Attrs(func(a slog.Attr) bool {
		m[a.Key] = a.Value.Any()
		return true
	})
	j.mu.Lock()
	defer j.mu.Unlock()
	j.records = append(j.records, m)
	return nil
}

// take returns the records since the last call.
func (j *journal) take() []map[string]any {
	j.mu.Lock()
	defer j.mu.Unlock()
	out := j.records
	j.records = nil
	return out
}

// rig is an HTTP server on a Listener over pipes, whose time is a test's.
type rig struct {
	clk   *clocktest.Fake
	pipes *portlimittest.Listener
	ln    *Listener
	srv   *http.Server
}

func serve(t *testing.T, h func(clk *clocktest.Fake) http.Handler) *rig {
	t.Helper()
	r := &rig{clk: clocktest.New(epoch()), pipes: portlimittest.NewListener(t)}
	r.ln = Listen(r.pipes, Options{Clock: r.clk})
	r.srv = &http.Server{Handler: h(r.clk), ReadHeaderTimeout: portlimittest.Waiting, ErrorLog: slog.NewLogLogger(slog.DiscardHandler, slog.LevelDebug)}
	var wg sync.WaitGroup
	wg.Go(func() { _ = r.srv.Serve(r.ln) })
	t.Cleanup(func() {
		_ = r.srv.Close()
		wg.Wait()
	})
	return r
}

func (r *rig) dial(t *testing.T) *portlimittest.Client {
	t.Helper()
	return portlimittest.NewClient(t, r.pipes.Dial(t))
}
