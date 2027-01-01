// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package relay

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
	"github.com/ravindu-rev/ruralz/internal/signing"
)

// TestFetchFault has a fetch panic: the object is not available to whoever asks for it,
// as after any fetch that failed, and it is fetched again once the hold passed.
func TestFetchFault(t *testing.T) {
	for _, tt := range []struct {
		name string
		// breaks has the next fetch panic, and returns the path of what it
		// fetches with the content.
		breaks func(h *harness) (path, body string)
		series string
	}{
		{"from a registry", func(h *harness) (string, string) {
			clk := goroutinetest.NewClock(h.clk)
			h.relay.o.Registry = func(registry, repository string) (*signing.Repository, error) {
				return signing.NewRepository(signing.Reference{Registry: registry, Repository: repository},
					signing.RegistryOptions{RootCAs: h.upstream.RootCAs(), Clock: clk})
			}
			ref := h.plugin("module", true)
			h.store.record("prod", "one", ref)
			clk.Break()
			raw, _ := h.upstream.Manifest(repository, digestOf(h.t, ref).String())
			return h.path("manifests", digestOf(h.t, ref)), string(raw)
		}, "ruralz_control_relay_fetches_total manifest unavailable"},
		{"from the content store", func(h *harness) (string, string) {
			breaks := goroutinetest.PanicIn("(*Relay).copyPinned(")
			h.store.onRead(func(context.Context) error { breaks(); return nil })
			h.store.pin("prod", "descriptors")
			return pinnedPath("blobs", revision.Sum([]byte("descriptors"))), "descriptors"
		}, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			logger, log := goroutinetest.NewLog()
			h.relay.log = logger
			path, body := tt.breaks(h)
			for range 2 {
				got := do(t, h.relay, http.MethodGet, path)
				if got.StatusCode != http.StatusServiceUnavailable || !strings.Contains(got.body, codeUnavailable) || strings.Contains(got.body, goroutinetest.Value) {
					t.Errorf("after the panic: %d %s, want 503 %s", got.StatusCode, got.body, codeUnavailable)
				}
			}
			log.Fault(t, "Plugin pull relay panic recovered")
			if n := h.meter.values()[tt.series]; tt.series != "" && n != 1 {
				t.Errorf("%s = %d, want 1", tt.series, n)
			}
			if len(h.relay.slots) != 0 || len(h.relay.reads) != 0 {
				t.Errorf("%d registry requests and %d reads stay in flight", len(h.relay.slots), len(h.relay.reads))
			}
			h.clk.Advance(FailureHold)
			if got := do(t, h.relay, http.MethodGet, path); got.StatusCode != http.StatusOK || got.body != body {
				t.Errorf("after the hold: %d %s, want the object", got.StatusCode, got.body)
			}
		})
	}
}

// TestPutFault has what writes a file of the cache panic: nothing of the file stays on
// disk.
func TestPutFault(t *testing.T) {
	c, err := openCache(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	d := revision.Sum([]byte("content"))
	goroutinetest.Check(t, goroutinetest.Caught(func() {
		_ = c.put(d, func(w io.Writer) error {
			_, _ = io.WriteString(w, "cont")
			goroutinetest.Panic()
			return nil
		})
	}))
	if entries, err := os.ReadDir(c.content); err != nil || len(entries) != 0 || c.holds(d) {
		t.Errorf("the cache holds %v, %v, want nothing", entries, err)
	}
	if err := c.put(d, func(w io.Writer) error { _, err := io.WriteString(w, "content"); return err }); err != nil {
		t.Errorf("the next one: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(c.content, d.Hex())); err != nil || string(b) != "content" {
		t.Errorf("the file holds %q, %v", b, err)
	}
}

// TestRunFault has the relay panic outside of a fetch: whoever waits for the object is
// answered, the fetches in flight end, and the panic goes on in Run.
func TestRunFault(t *testing.T) {
	for _, tt := range []struct {
		name string
		// reading is what a read of the content store that is in flight does.
		reading func(ctx context.Context) error
		place   string
	}{
		{"where a result is recorded", func(context.Context) error { return errors.New("away") }, "(*Relay).land("},
		{"where the cache is swept", func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }, "(*Relay).evict("},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			h.store.pin("prod", "descriptors")
			reading := make(chan struct{}, 1)
			h.store.onRead(func(ctx context.Context) error {
				reading <- struct{}{}
				return tt.reading(ctx)
			})
			h.relay.clk = goroutinetest.OnUse(h.clk, goroutinetest.PanicIn(tt.place))
			got := make(chan answered, 1)
			go func() {
				got <- do(t, h.relay, http.MethodGet, pinnedPath("blobs", revision.Sum([]byte("descriptors"))))
			}()
			wait(t, "the read", reading)
			goroutinetest.Check(t, goroutinetest.Run(t, "Run", func() { h.relay.Run(t.Context()) })())
			if got := <-got; got.StatusCode != http.StatusServiceUnavailable {
				t.Errorf("the request that waits gets %d %s, want 503", got.StatusCode, got.body)
			}
			if err := h.relay.do(t.Context(), "another", func(context.Context) error { return nil }); !errors.Is(err, errStopped) {
				t.Errorf("a fetch after it = %v, want %v", err, errStopped)
			}
		})
	}
}
