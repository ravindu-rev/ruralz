// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package gateway

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/gateway/admin"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress/ingresstest"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/messagingtest"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
)

// TestRunDrainsAfterAPanic: the goroutine that schedules the health checks, which the
// Upstream Manager started, panics while a request waits for its Upstream. That ends the
// Node in order: the fault is logged once, with the stack of that goroutine, readiness
// fails, the request gets its answer, and the Node exits 1 once it has drained
// (docs/architecture/03-data-plane.md "Goroutines").
func TestRunDrainsAfterAPanic(t *testing.T) {
	held, release := make(chan struct{}), make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/held" {
			close(held)
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		_, _ = io.WriteString(w, "orders:"+r.URL.Path) //nolint:gosec // G705: a plain-text test answer.
	}))
	t.Cleanup(up.Close)
	f := newFixture(t, up.Listener.Addr().String())
	bundle, err := os.ReadFile(f.bundle)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, f.bundle, strings.Replace(string(bundle), "  endpoints:\n",
		"  healthCheck:\n    active: {path: /healthz, interval: 1s}\n  endpoints:\n", 1))

	var broken atomic.Bool
	schedule := goroutinetest.PanicIn("health.(*Prober).Run(")
	n := startNode(t, f.env(nil), func(p *process) {
		clk, err := p.clock()
		if err != nil {
			t.Fatal(err)
		}
		used := goroutinetest.OnUse(clk, func() {
			if broken.Load() {
				schedule()
			}
		})
		p.clock = func() (clock.Clock, error) { return used, nil }
	})
	ready := func() int {
		code, _, _ := get(t.Context(), "http://127.0.0.1:"+strconv.Itoa(f.adminPort)+admin.PathReadyz, false)
		return code
	}
	n.eventually("/readyz ready", func() bool { return ready() == http.StatusOK })

	type answer struct {
		code int
		body string
	}
	answered := make(chan answer, 1)
	go func() {
		code, _, body := get(t.Context(), "http://127.0.0.1:"+strconv.Itoa(f.webPort)+"/held", false)
		answered <- answer{code: code, body: body}
	}()
	select {
	case <-held:
	case got := <-answered:
		t.Fatalf("GET /held = %d %q before its Upstream had it", got.code, got.body)
	case <-time.After(realBound):
		t.Fatal("the request never reached its Upstream")
	}

	broken.Store(true)
	n.eventually("the Drain started", func() bool { return len(records(n.logs.String(), "drain started")) == 1 })
	if code := ready(); code != http.StatusServiceUnavailable {
		t.Errorf("/readyz = %d during the Drain, want %d", code, http.StatusServiceUnavailable)
	}
	select {
	case got := <-answered:
		t.Errorf("GET /held = %d %q before its Upstream answered", got.code, got.body)
	default:
		close(release)
		if got := <-answered; got.code != http.StatusOK || got.body != "orders:/held" {
			t.Errorf("GET /held = %d %q, want 200 %q", got.code, got.body, "orders:/held")
		}
	}
	if code := n.wait(); code != ExitRuntime {
		t.Errorf("Run() = %d after the panic, want %d", code, ExitRuntime)
	}

	logs := n.logs.String()
	panics := records(logs, "a part of the Node panicked")
	if len(panics) != 1 {
		t.Fatalf("the process log tells %d times of a panic, want once:\n%s", len(panics), logs)
	}
	p := panics[0]
	if stack, _ := p["stack"].(string); p["part"] != "upstream manager" || p["panic_type"] != "string" ||
		!strings.Contains(stack, goroutinetest.Place) || !strings.Contains(stack, "health.(*Prober).Run(") {
		t.Errorf("the panic is logged as %v, want the part that started the goroutine, the type of the value and the goroutine's own stack", p)
	}
	goroutinetest.NoValue(t, "the process log", logs)
	if stopped := records(logs, "a part of the Node stopped"); len(stopped) != 0 {
		t.Errorf("the process log tells again of the part: %v", stopped)
	}
	started := records(logs, "drain started")
	if want := "upstream manager: panicked with a value of type string"; len(started) != 1 || started[0]["error"] != want {
		t.Errorf("the Drain started as %v, want once with the error %q", started, want)
	}
	if failed := records(logs, "drain step failed"); len(failed) != 0 {
		t.Errorf("steps of the Drain failed: %v", failed)
	}
}

// TestRunDrainsAfterAPanicOfAnEventSource: the goroutine of an event source panics as it
// waits for its next try to start a consumer, while a message of another source waits for its
// Upstream. That ends the Node in order: the fault is logged once, the message gets its answer
// and is confirmed, every step of the Drain comes to its end, the one that waits for the event
// sources included, and the Node exits 1 (docs/architecture/03-data-plane.md "Goroutines").
func TestRunDrainsAfterAPanicOfAnEventSource(t *testing.T) {
	const place = "eventsource.(*source).wait("
	k, answer := natsKind(), make(chan struct{})
	up := newTaker(t, func(ctx context.Context, _ string) int {
		select {
		case <-answer:
		case <-ctx.Done():
		}
		return http.StatusOK
	})
	b, f := ingresstest.NewBroker(t, k.kind, 0), newFixture(t, up.addr)
	f.read(t, reading{brokerKind: k, sources: k.source("orders", "") + k.source("stock", ""), names: "orders, stock"})
	var broken atomic.Bool
	wait := goroutinetest.PanicIn(place)
	n := f.startReader(t, b, messagingtest.NewBroker(), func(p *process) {
		clk, err := p.clock()
		if err != nil {
			t.Fatal(err)
		}
		used := goroutinetest.OnUse(clk, func() {
			if broken.Load() {
				wait()
			}
		})
		p.clock = func() (clock.Clock, error) { return used, nil }
		opens := p.consumers[k.protocol]
		p.consumers[k.protocol] = func(s ingress.Subscription) (ingress.Consumer, error) {
			if slices.Contains(s.Topics, "stock.>") {
				return nil, errors.New("no consumer for this source")
			}
			return opens(s)
		}
	})
	b.Publish(0, k.messageOf("orders", "an order"))
	n.still("the message at its Upstream", func() bool { return len(up.requests()) == 1 })

	broken.Store(true)
	n.eventually("the Drain started", func() bool { return len(records(n.logs.String(), "drain started")) == 1 })
	if len(b.Unconfirmed()) != 1 {
		t.Error("the message is confirmed before its Upstream answered")
	}
	close(answer)
	n.still("the message to be confirmed", func() bool { return len(b.Unconfirmed()) == 0 })
	if code := n.wait(); code != ExitRuntime {
		t.Errorf("Run() = %d after the panic, want %d", code, ExitRuntime)
	}
	if got := up.requests(); !slices.Equal(got, []string{k.requestOf("orders", "an order")}) {
		t.Errorf("the Upstream got %q, want the order once", got)
	}
	if cs := b.Consumers(); len(cs) != 0 || working() {
		t.Errorf("%d consumers are open after the Node ended, and a goroutine of an event source runs: %t", len(cs), working())
	}

	logs := n.logs.String()
	panics := records(logs, "a part of the Node panicked")
	if len(panics) != 1 {
		t.Fatalf("the process log tells %d times of a panic, want once:\n%s", len(panics), logs)
	}
	p := panics[0]
	if stack, _ := p["stack"].(string); p["part"] != "event sources" || p["panic_type"] != "string" ||
		!strings.Contains(stack, goroutinetest.Place) || !strings.Contains(stack, place) {
		t.Errorf("the panic is logged as %v, want the event sources, the type of the value and the source's own stack", p)
	}
	goroutinetest.NoValue(t, "the process log", logs)
	for _, msg := range []string{"drain step failed", "drain step panicked", "drain goes on without a step that still runs"} {
		if failed := records(logs, msg); len(failed) != 0 {
			t.Errorf("the process log has %q: %v", msg, failed)
		}
	}
}
