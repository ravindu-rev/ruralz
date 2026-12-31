// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package conversion

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/telemetry/aggregate"
	"github.com/ravindu-rev/ruralz/internal/telemetry/aggregate/aggregatetest"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// counted is a webhook with the registry it records in.
type counted struct {
	*Webhook
	clk *clocktest.Fake
	reg *aggregate.Registry
}

func newCounted(t *testing.T) counted {
	t.Helper()
	clk := clocktest.New(start())
	reg, err := aggregate.New(aggregate.Options{Clock: clk, Stripes: 1, Families: catalog.ControlFamilies()})
	if err != nil {
		t.Fatal(err)
	}
	m, err := NewMetrics(reg)
	if err != nil {
		t.Fatal(err)
	}
	return counted{Webhook: newWebhook(WebhookOptions{Converters: withMoved(t), Clock: clk, Metrics: m}, small()), clk: clk, reg: reg}
}

// series returns what the webhook's series hold, those at 0 aside: each
// result with its requests, and then the requests that were timed with the
// seconds they took together.
func (c counted) series(t *testing.T) string {
	t.Helper()
	moved, err := aggregatetest.Moved(t.Context(), c.reg, "ruralz_control_crd_")
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, s := range moved {
		switch s.Name {
		case "ruralz_control_crd_conversions_total":
			out = append(out, fmt.Sprintf("%s %v", strings.Join(s.Labels, " "), s.Value))
		case "ruralz_control_crd_conversion_duration_seconds":
			out = append(out, fmt.Sprintf("%d in %vs", s.Count, s.Value))
		default:
			t.Errorf("another series: %+v", s)
		}
	}
	return strings.Join(out, ", ")
}

// Every request that the webhook answers counts once, by what became of it. One
// that is none of the API server's counts nowhere, and neither does one whose
// sender is gone.
func TestWebhookCounts(t *testing.T) {
	good := reviewOf("u", beta, stored(alpha, "Route", "cart"))
	spec := func(member string) string {
		return reviewOf("u", "ruralz.io/v2", stored(alpha, "Route", "good"), `{"apiVersion":"`+alpha+`","kind":"Route","metadata":{"name":"cart"},"spec":{`+member+`}}`)
	}
	for name, tc := range map[string]struct {
		method, path string
		body         io.Reader
		// before has something happen to the webhook first.
		before func(h *Webhook)
		status int
		want   string
	}{
		"an object":              {body: strings.NewReader(good), status: 200, want: "converted 1, 1 in 0s"},
		"a list of two versions": {body: strings.NewReader(spec("")), status: 200, want: "converted 1, 1 in 0s"},
		"an empty list":          {body: strings.NewReader(reviewOf("u", beta)), status: 200, want: "converted 1, 1 in 0s"},
		"an object its converter refuses": {
			body: strings.NewReader(spec(`"refuse":true`)), status: 200, want: "refused 1, 1 in 0s",
		},
		"a version of a later release": {
			body: strings.NewReader(reviewOf("u", "ruralz.io/v3", stored(alpha, "Route", "cart"))), status: 200, want: "refused 1, 1 in 0s",
		},
		"a review that is malformed": {
			body: strings.NewReader(reviewOf("u", beta, `["Route"]`)), status: 200, want: "refused 1, 1 in 0s",
		},
		"no review":       {body: strings.NewReader("hello"), status: 400, want: "refused 1, 1 in 0s"},
		"a body too long": {body: strings.NewReader(good + strings.Repeat(" ", 4<<20)), status: 413, want: "refused 1, 1 in 0s"},
		"a body that does not arrive": {
			body: io.MultiReader(strings.NewReader(`{"kind"`), errReader{errors.New("i/o timeout")}), status: 400, want: "refused 1, 1 in 0s",
		},
		"no room for the text": {
			body:   strings.NewReader(good + strings.Repeat(" ", FirstText)),
			before: func(h *Webhook) { h.text.left = 0 }, status: 503, want: "busy 1, 1 in 0s",
		},
		"a converter that fails": {body: strings.NewReader(spec(`"broken":true`)), status: 500, want: "failed 1, 1 in 0s"},
		"another path":           {path: "/", body: strings.NewReader(good), status: 404},
		"another method":         {method: http.MethodPut, body: strings.NewReader(good), status: 405},
	} {
		t.Run(name, func(t *testing.T) {
			c := newCounted(t)
			if tc.before != nil {
				tc.before(c.Webhook)
			}
			method, path := http.MethodPost, Path
			if tc.method != "" {
				method = tc.method
			}
			if tc.path != "" {
				path = tc.path
			}
			req := httptest.NewRequestWithContext(t.Context(), method, path, tc.body)
			req.Header.Set("Content-Type", "application/json")
			if a := send(t, c, req); a.status != tc.status {
				t.Errorf("answer = %d %q, want %d", a.status, clip(a.body, 200), tc.status)
			}
			if got := c.series(t); got != tc.want {
				t.Errorf("series = %q, want %q", got, tc.want)
			}
		})
	}
	t.Run("a sender that is gone", func(t *testing.T) {
		c := newCounted(t)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, Path, io.MultiReader(strings.NewReader(`{"kind"`), errReader{ctx.Err()}))
		req.Header.Set("Content-Type", "application/json")
		c.ServeHTTP(httptest.NewRecorder(), req)
		if got := c.series(t); got != "" {
			t.Errorf("series = %q, want none", got)
		}
	})
}

// A request takes the time from its arrival to its answer: that of its body and
// that of the wait for its turn, whatever becomes of it.
func TestWebhookTimes(t *testing.T) {
	c := newCounted(t)
	ask := func(body io.Reader) chan int {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, Path, body)
		req.Header.Set("Content-Type", "application/json")
		out := make(chan int, 1)
		go func() {
			rec := httptest.NewRecorder()
			c.ServeHTTP(rec, req)
			out <- rec.Code
		}()
		return out
	}
	// waits returns once a request waits for the turn that the test holds.
	waits := func() {
		t.Helper()
		if err := c.clk.BlockUntilDue(t.Context(), c.clk.Now().Add(MaxWait)); err != nil {
			t.Fatal(err)
		}
	}
	good := reviewOf("u", beta, stored(alpha, "Route", "cart"))
	c.slots <- struct{}{}
	reader, writer := io.Pipe()
	served := ask(reader)
	if _, err := io.WriteString(writer, good[:7]); err != nil {
		t.Fatal(err)
	}
	c.clk.Advance(2 * time.Second)
	if _, err := io.WriteString(writer, good[7:]); err != nil {
		t.Fatal(err)
	}
	_ = writer.Close()
	waits()
	c.clk.Advance(1500 * time.Millisecond)
	<-c.slots
	if status := <-served; status != http.StatusOK {
		t.Fatalf("answer = %d, want 200", status)
	}
	if got, want := c.series(t), "converted 1, 1 in 3.5s"; got != want {
		t.Errorf("series = %q, want %q", got, want)
	}

	c.slots <- struct{}{}
	late := ask(strings.NewReader(good))
	waits()
	c.clk.Advance(MaxWait)
	if status := <-late; status != http.StatusServiceUnavailable {
		t.Fatalf("answer without a turn = %d, want 503", status)
	}
	if got, want := c.series(t), "converted 1, busy 1, 2 in 13.5s"; got != want {
		t.Errorf("series = %q, want %q", got, want)
	}
}

// refusing is a registry without one of the series.
type refusing struct {
	Meter
	name string
}

func (r refusing) Counter(name string, values ...string) (emit.Counter, error) {
	if name == r.name {
		return nil, errors.New("no such family")
	}
	return r.Meter.Counter(name, values...)
}

func (r refusing) Histogram(name string, values ...string) (emit.Histogram, error) {
	if name == r.name {
		return nil, errors.New("no such family")
	}
	return r.Meter.Histogram(name, values...)
}

// A registry that lacks a series is an error, never a webhook that ends at its
// first request.
func TestMetricsNeedTheirSeries(t *testing.T) {
	c := newCounted(t)
	for _, name := range []string{catalog.ControlCRDConversionsTotal, catalog.ControlCRDConversionDurationSeconds} {
		if m, err := NewMetrics(refusing{Meter: c.reg, name: name}); m != nil || err == nil || err.Error() != "conversion: no such family" {
			t.Errorf("without %s: %v, %v", name, m, err)
		}
	}
}
