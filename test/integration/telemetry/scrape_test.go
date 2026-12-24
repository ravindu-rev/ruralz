// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration && linux

package telemetry

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/gateway/admin"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockup"
	"github.com/ravindu-rev/ruralz/internal/testkit/topology"
)

// Scrape bounds (docs/architecture/10-observability.md "Observability
// principles", targets).
const (
	// scrapeSlots is how many scrapes encode at once.
	scrapeSlots = 4
	// scrapeWait is how long a scrape waits for a slot before 503.
	scrapeWait = 10 * time.Second
	// scrapeSlack is how far past scrapeWait the clock moves, for a scrape
	// whose wait begins only once the clock moves.
	scrapeSlack = 5 * time.Second
)

// manyRoutes returns the documents of count Routes named <prefix>-NNNN to
// the Upstream u, each its own path prefix.
func manyRoutes(prefix string, count int, timeout string) string {
	var b strings.Builder
	for i := range count {
		name := fmt.Sprintf("%s-%04d", prefix, i)
		b.WriteString(routeDoc(name, "/"+name, timeout))
	}
	return b.String()
}

// stuckScrape is a /metrics request whose client never reads the body:
// over HTTP/2 with a stream window of 1 KiB, the Node's write of a large
// exposition blocks once the window is spent, so the scrape keeps its slot
// while its headers have already arrived.
type stuckScrape struct {
	resp *http.Response
	tr   *http.Transport
}

// startStuckScrape sends GET /metrics on its own HTTP/2 connection and
// returns once the response headers arrived: the scrape holds a slot.
func startStuckScrape(t *testing.T, top *topology.Topology, n *topology.Node) *stuckScrape {
	t.Helper()
	tr := &http.Transport{
		TLSClientConfig: top.ClientTLS(), ForceAttemptHTTP2: true,
		HTTP2: &http.HTTP2Config{MaxReceiveBufferPerStream: 1 << 10},
	}
	req, err := http.NewRequestWithContext(context.WithoutCancel(t.Context()), http.MethodGet, n.AdminURL()+"/metrics", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+n.MetricsToken())
	resp, err := (&http.Client{Transport: tr}).Do(req) //nolint:bodyclose // stuckScrape.close closes it at the test's end
	if err != nil {
		t.Fatal(err)
	}
	s := &stuckScrape{resp: resp, tr: tr}
	t.Cleanup(s.close)
	if resp.StatusCode != http.StatusOK || resp.ProtoMajor != 2 {
		t.Fatalf("stuck scrape = %d over %s, want 200 over HTTP/2", resp.StatusCode, resp.Proto)
	}
	return s
}

// close resets the scrape's stream, which ends its write and frees its
// slot, and closes its connection.
func (s *stuckScrape) close() {
	_ = s.resp.Body.Close()
	s.tr.CloseIdleConnections()
}

// scrapeAnswer is the outcome of a request to the admin port: its status
// and HTTP major version, or its error.
type scrapeAnswer struct {
	status, major int
	err           error
}

// startQueuedScrape sends GET /metrics while every slot is taken and
// returns the channel its answer comes on once the Node has read it: a
// request sent after it on the same HTTP/2 connection, whose requests the
// Node reads in order, has its answer.
func startQueuedScrape(t *testing.T, top *topology.Topology, n *topology.Node) <-chan scrapeAnswer {
	t.Helper()
	tr := &http.Transport{TLSClientConfig: top.ClientTLS(), ForceAttemptHTTP2: true, MaxConnsPerHost: 1}
	t.Cleanup(tr.CloseIdleConnections)
	send := func(ctx context.Context, path string) scrapeAnswer {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, n.AdminURL()+path, nil)
		if err != nil {
			return scrapeAnswer{err: err}
		}
		if path == admin.PathMetrics {
			req.Header.Set("Authorization", "Bearer "+n.MetricsToken())
		}
		resp, err := (&http.Client{Transport: tr}).Do(req)
		if err != nil {
			return scrapeAnswer{err: err}
		}
		return scrapeAnswer{status: resp.StatusCode, major: resp.ProtoMajor, err: resp.Body.Close()}
	}
	healthy := func() {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), eventuallyTimeout)
		defer cancel()
		if a := send(ctx, admin.PathHealthz); a.err != nil || a.status != http.StatusOK || a.major != 2 {
			t.Fatalf("GET %s = %d over HTTP/%d, %v; want 200 over HTTP/2", admin.PathHealthz, a.status, a.major, a.err)
		}
	}
	healthy()
	written := make(chan struct{})
	ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{
		WroteHeaders: sync.OnceFunc(func() { close(written) }),
	})
	answered := make(chan scrapeAnswer, 1)
	go func() { answered <- send(ctx, admin.PathMetrics) }()
	select {
	case <-written:
	case a := <-answered:
		t.Fatalf("the scrape ended before it was sent: %d, %v", a.status, a.err)
	}
	healthy()
	return answered
}

// TestScrapeSlots checks the /metrics bounds: with four scrapes encoding
// at once, a fifth waits 10 s of the clock for a slot and then gets 503,
// and a scrape after the four end gets 200. The clock moves once the Node
// has read the fifth, and the wait is a Node timer the clock drives, so
// its answer comes well before 10 s of real time. That the wait is 10 s to
// the nanosecond is the unit test's, TestScrapeWaitFollowsTheClock.
func TestScrapeSlots(t *testing.T) {
	requireClock(t)
	top := newTopology(t, topology.Config{})
	mock, err := top.StartMockUpstream(mockup.Config{})
	if err != nil {
		t.Fatal(err)
	}
	// 100 Routes make an exposition of hundreds of KiB, far above the
	// stuck scrapes' 1 KiB stream window.
	n := startNode(t, top, topology.NodeOptions{Bundle: []byte(gatewayDoc("") + upstreamDoc(mock.Addr()) + manyRoutes("r", 100, ""))})
	stuck := make([]*stuckScrape, scrapeSlots)
	for i := range stuck {
		stuck[i] = startStuckScrape(t, top, n)
	}
	// A wait on real time would end after the limit, which starts before
	// the scrape does.
	limit := time.NewTimer(scrapeWait)
	defer limit.Stop()
	began := top.Now()
	fifth := startQueuedScrape(t, top, n)
	const step = 500 * time.Millisecond
	tick := time.NewTicker(topology.PollInterval)
	defer tick.Stop()
	var got scrapeAnswer
	for waiting := true; waiting; {
		select {
		case got = <-fifth:
			waiting = false
		case <-limit.C:
			t.Fatalf("the fifth scrape had no answer after %v of the clock and %v of real time: its wait does not follow the clock",
				top.Now().Sub(began), scrapeWait)
		case <-tick.C:
			// The clock stops past the end of the wait, however long the
			// answer takes to arrive.
			if top.Now().Sub(began) < scrapeWait+scrapeSlack {
				if err := top.Advance(t.Context(), step); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	if got.err != nil || got.status != http.StatusServiceUnavailable {
		t.Fatalf("the fifth scrape = %d, %v; want 503", got.status, got.err)
	}
	if waited := top.Now().Sub(began); waited < scrapeWait {
		t.Errorf("the fifth scrape answered after %v of the clock, want its 10 s wait", waited)
	}
	for _, s := range stuck {
		s.close()
	}
	eventually(t, "a scrape once the slots are free", func() bool {
		resp, err := n.AdminAs(t.Context(), admin.PathMetrics, topology.Metrics)
		return err == nil && resp.Status == http.StatusOK
	})
}
