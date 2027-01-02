// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package conversion

import (
	"crypto/tls"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/config/convert"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
)

// faulty is the converter of a version whose next conversion panics once it is
// broken.
type faulty struct {
	moved
	broken *atomic.Bool
}

// FromHub implements convert.Converter.
func (c faulty) FromHub(kind string, doc *tree.Node, partial bool) (*tree.Node, diag.List) {
	if c.broken.CompareAndSwap(true, false) {
		goroutinetest.Panic()
	}
	return c.moved.FromHub(kind, doc, partial)
}

// TestRequestFault: a request whose conversion panics is broken off and logged at
// error with the stack, and gives back its turn and its share of the text; the next
// request is converted.
func TestRequestFault(t *testing.T) {
	var broken atomic.Bool
	converters, err := convert.NewRegistry(convert.Lifecycle{}, convert.V1alpha1(), convert.V1beta1(), faulty{broken: &broken})
	if err != nil {
		t.Fatal(err)
	}
	ca, err := pki.NewCA(pki.CAOptions{CommonName: "Server CA"})
	if err != nil {
		t.Fatal(err)
	}
	cert := certificateOf(t, ca)
	log, records := goroutinetest.NewLog()
	h := newWebhook(WebhookOptions{Converters: converters, Logger: log}, small())
	addr := serveWebhook(t, h, func() (*tls.Certificate, error) { return cert, nil })
	c := clientOf(t, ca.Pool(), nil)
	// The text of the request is longer than what it takes of no budget.
	review := reviewOf("u", "ruralz.io/v2", stored(alpha, "Route", "cart")) + strings.Repeat(" ", FirstText)
	convertIt := func() (status int, err error) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://"+addr+Path, strings.NewReader(review))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := c.Do(req)
		if err != nil {
			return 0, err
		}
		_, err = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode, err
	}

	broken.Store(true)
	if status, err := convertIt(); err == nil {
		t.Errorf("a request whose conversion panicked is answered %d", status)
	}
	records.Fault(t, "request handling panic recovered")
	if !h.text.take(small().text) || len(h.slots) != 0 {
		t.Errorf("the request left text or one of %d turns taken", len(h.slots))
	}
	h.text.give(small().text)
	if status, err := convertIt(); err != nil || status != http.StatusOK {
		t.Errorf("the next request is answered %d, %v", status, err)
	}
}

// TestFailuresFault: a panic while a failure is counted leaves the count to the
// requests that come after.
func TestFailuresFault(t *testing.T) {
	clk := goroutinetest.NewClock(clocktest.New(start()))
	log, records := goroutinetest.NewLog()
	f := failures{clk: clk, log: log}
	clk.Break()
	goroutinetest.Check(t, goroutinetest.Caught(func() { f.add(t.Context(), "busy", "") }))
	goroutinetest.Within(t, "the next failure", func() { f.add(t.Context(), "busy", "") })
	if told := records.Records("requests of the Kubernetes API server were not converted"); len(told) != 1 {
		t.Errorf("%d records tell of the next failure, want 1:\n%s", len(told), records)
	}
}
