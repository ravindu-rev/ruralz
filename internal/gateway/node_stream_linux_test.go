// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package gateway

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/gateway/admin"
	"github.com/ravindu-rev/ruralz/internal/gateway/drain"
	ht "github.com/ravindu-rev/ruralz/internal/pluginhost/pluginhosttest"
	"github.com/ravindu-rev/ruralz/internal/signing/signingtest"
)

// liveUpstream answers every request with an event stream: the event "open"
// at once, then each piece the test puts into the request path's feed, until
// the request ends.
type liveUpstream struct {
	addr  string
	feeds map[string]chan string
	// left gets the path of each request that ended.
	left chan string
}

// newLiveUpstream returns a liveUpstream with a feed for each of paths.
func newLiveUpstream(t *testing.T, paths ...string) *liveUpstream {
	t.Helper()
	u := &liveUpstream{feeds: map[string]chan string{}, left: make(chan string, 16)}
	for _, p := range paths {
		u.feeds[p] = make(chan string)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() { u.left <- r.URL.Path }()
		w.Header().Set("Content-Type", "text/event-stream")
		send := func(s string) {
			_, _ = io.WriteString(w, s)
			_ = http.NewResponseController(w).Flush()
		}
		send("data: open\n\n")
		for {
			select {
			case s := <-u.feeds[r.URL.Path]:
				send(s)
			case <-r.Context().Done():
				return
			}
		}
	}))
	t.Cleanup(srv.Close)
	u.addr = srv.Listener.Addr().String()
	return u
}

// gone waits until the request for each of paths ended at the Upstream.
func (u *liveUpstream) gone(t *testing.T, paths ...string) {
	t.Helper()
	want := map[string]bool{}
	for _, p := range paths {
		want[p] = true
	}
	for len(want) > 0 {
		select {
		case p := <-u.left:
			delete(want, p)
		case <-time.After(realBound):
			t.Fatalf("the Upstream still serves %v", want)
		}
	}
}

// liveStream is an event stream a test client reads.
type liveStream struct {
	t    *testing.T
	path string
	resp *http.Response
	br   *bufio.Reader
}

// openStream opens the event stream at path through c and reads its first
// event.
func openStream(t *testing.T, c *http.Client, web, path string) *liveStream {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*realBound)
	t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, web+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	s := &liveStream{t: t, path: path, resp: resp, br: bufio.NewReader(resp.Body)}
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("GET %s = %d %q, want an event stream", path, resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	s.want("data: open\n\n")
	return s
}

// want reads the next len(text) bytes and fails the test unless they are
// text.
func (s *liveStream) want(text string) {
	s.t.Helper()
	b := make([]byte, len(text))
	if n, err := io.ReadFull(s.br, b); err != nil || string(b) != text {
		s.t.Fatalf("%s over %s: read %q, %v; want %q", s.path, s.resp.Proto, b[:n], err, text)
	}
}

// rest returns what the stream still holds, which has to end cleanly.
func (s *liveStream) rest() string {
	s.t.Helper()
	b, err := io.ReadAll(s.br)
	if err != nil {
		s.t.Errorf("%s over %s ended with %v behind %q, want a clean end", s.path, s.resp.Proto, err, b)
	}
	return string(b)
}

// streamClients returns a client that speaks HTTP/1.1 and one that speaks
// HTTP/2 to an http listener, by the path of the stream each opens.
func streamClients(t *testing.T) map[string]*http.Client {
	t.Helper()
	out := map[string]*http.Client{}
	for path, h2 := range map[string]bool{"/http1": false, "/http2": true} {
		var p http.Protocols
		p.SetHTTP1(!h2)
		p.SetUnencryptedHTTP2(h2)
		tr := &http.Transport{Proxy: nil, Protocols: &p}
		t.Cleanup(tr.CloseIdleConnections)
		out[path] = &http.Client{Transport: tr}
	}
	return out
}

// writeStreams writes f's Bundle with a Route that serves streams for an
// hour, whose label revision tells it from the last one.
func (f fixture) writeStreams(t *testing.T, revision int) {
	t.Helper()
	writeFile(t, f.bundle, "apiVersion: ruralz/v1alpha1\nkind: Gateway\nmetadata:\n  name: edge\nspec:\n  admin:\n    port: "+strconv.Itoa(f.adminPort)+
		"\n  listeners:\n    - name: web\n      protocol: http\n      port: "+strconv.Itoa(f.webPort)+"\n"+
		"---\napiVersion: ruralz/v1alpha1\nkind: Upstream\nmetadata:\n  name: orders\nspec:\n  protocol: http\n  endpoints:\n    - address: \""+f.upstream+"\"\n"+
		"---\napiVersion: ruralz/v1alpha1\nkind: Route\nmetadata:\n  name: orders\n  labels: {revision: r"+strconv.Itoa(revision)+"}\n"+
		"spec:\n  match:\n    path:\n      prefix: /\n  timeout: 1h\n  upstreams:\n    - name: orders\n")
}

// activated returns how many Revisions n has activated.
func (n *testNode) activated() int { return len(records(n.logs.String(), "revision activated")) }

// goodbye is what an event stream ends with that its Node asks to go away: a
// retry hint from 1 to 10 s.
var goodbye = regexp.MustCompile(`^retry: ([1-9][0-9]{3}|10000)\n\n$`)

// TestRunEndsEventStreamsOfAClosingSnapshot checks live event streams across
// Hot Reloads (docs/architecture/03-data-plane.md "Why no in-flight request is
// dropped"), over HTTP/1.1 and HTTP/2: they go on while their snapshot is only
// retired, and the reload that makes it closing, with a stream on each of the
// two snapshots behind it, ends them with a retry hint, cleanly, well before
// the grace period would reset them; their Upstream's requests end with them,
// the snapshot is freed, and nothing counts as ended by the retirement. The
// streams of the other snapshots go on.
func TestRunEndsEventStreamsOfAClosingSnapshot(t *testing.T) {
	up := newLiveUpstream(t, "/http1", "/http2", "/r1", "/r2", "/r3")
	f := newFixture(t, up.addr)
	f.writeStreams(t, 0)
	n := startNode(t, f.env(nil))
	ctx := t.Context()
	adminURL := "http://127.0.0.1:" + strconv.Itoa(f.adminPort)
	web := "http://127.0.0.1:" + strconv.Itoa(f.webPort)
	n.eventually("/readyz ready", func() bool { code, _, _ := get(ctx, adminURL+admin.PathReadyz, false); return code == http.StatusOK })

	first, later := map[string]*liveStream{}, map[string]*liveStream{}
	clients := streamClients(t)
	for path, c := range clients {
		first[path] = openStream(t, c, web, path)
	}
	// send passes event through each of streams.
	send := func(streams map[string]*liveStream, event string) {
		for path, s := range streams {
			up.feeds[path] <- event
			s.want(event)
		}
	}
	for i := 1; i <= 3; i++ {
		revision := "r" + strconv.Itoa(i)
		f.writeStreams(t, i)
		n.eventually("Revision "+revision, func() bool { return n.activated() == i+1 })
		if i < 3 {
			send(first, "data: "+revision+"\n\n")
		}
		later["/"+revision] = openStream(t, clients["/http1"], web, "/"+revision)
	}
	for path, s := range first {
		if got := s.rest(); !goodbye.MatchString(got) {
			t.Errorf("%s over %s ended with %q, want a retry hint", path, s.resp.Proto, got)
		}
	}
	up.gone(t, "/http1", "/http2")
	n.eventually("the snapshot freed", func() bool {
		_, _, body := get(ctx, adminURL+admin.PathSnapshots, true)
		return !strings.Contains(body, `"closing"`) && strings.Contains(body, `"active"`)
	})
	send(later, "data: more\n\n")

	_, _, metrics := get(ctx, adminURL+admin.PathMetrics, true)
	for _, line := range []string{
		`ruralz_snapshot_retirement_ended_total 0`,
		`ruralz_http_session_duration_seconds_count{listener="web",protocol="sse"} 2`,
	} {
		if !strings.Contains(metrics, "\n"+line+"\n") {
			t.Errorf("/metrics has no line %q", line)
		}
	}
	for _, s := range later {
		_ = s.resp.Body.Close()
	}
	up.gone(t, "/r1", "/r2", "/r3")
	if code := n.stop(); code != ExitOK {
		t.Errorf("Run() = %d, want %d\n%s", code, ExitOK, n.logs.String())
	}
}

// lowSource is a rand.Source that draws every jitter as its least value. It is
// not zero, which rand.Rand would draw again without end for most bounds.
type lowSource struct{}

func (lowSource) Uint64() uint64 { return 1 }

// TestRunEndsEventStreamsWithTheDrain checks a live event stream across a
// Drain (docs/operations/02-zero-downtime-upgrades-and-hot-reload.md "Drain
// timeline defaults"), over HTTP/1.1 and HTTP/2: it goes on through the accept
// window and ends with a retry hint, cleanly, at its time of the jitter
// window, here the window's start, so the Node exits 0 with no work left for
// the Drain deadline.
func TestRunEndsEventStreamsWithTheDrain(t *testing.T) {
	up := newLiveUpstream(t, "/http1", "/http2")
	f := newFixture(t, up.addr)
	f.writeStreams(t, 0)
	n := startNode(t, f.env(nil), func(p *process) { p.rand = lowSource{} })
	ctx := t.Context()
	n.eventually("/readyz ready", func() bool {
		code, _, _ := get(ctx, "http://127.0.0.1:"+strconv.Itoa(f.adminPort)+admin.PathReadyz, false)
		return code == http.StatusOK
	})
	streams := map[string]*liveStream{}
	for path, c := range streamClients(t) {
		streams[path] = openStream(t, c, "http://127.0.0.1:"+strconv.Itoa(f.webPort), path)
	}

	n.cancel()
	n.still("the Drain started", func() bool { return len(records(n.logs.String(), "drain started")) == 1 })
	n.clk.Advance(drain.AcceptWindow - time.Nanosecond)
	for path, s := range streams {
		up.feeds[path] <- "data: window\n\n"
		s.want("data: window\n\n")
	}
	n.clk.Advance(time.Nanosecond)
	for path, s := range streams {
		if got := s.rest(); got != "retry: 1000\n\n" {
			t.Errorf("%s over %s ended with %q, want the retry hint of 1 s", path, s.resp.Proto, got)
		}
	}
	up.gone(t, "/http1", "/http2")
	if code := n.stop(); code != ExitOK {
		t.Errorf("Run() = %d, want %d\n%s", code, ExitOK, n.logs.String())
	}
	if r := records(n.logs.String(), "drain deadline reached"); len(r) != 1 || r[0]["ended"] != float64(0) {
		t.Errorf("deadline records %v, want one with no request ended", r)
	}
}

// TestRunPassesEventsThroughPlugins runs a Plugin that reads and replaces
// every event of a stream, and ends it, at Gateway, Route and Upstream scope of
// one Route (docs/architecture/07-multi-protocol.md "Chunk model"): an event
// passes the Upstream's Policy first, then the Route's and the Gateway's, and
// reaches the client before the next one is read; the stream a Plugin ends is
// complete for its client, and the Upstream sends no more.
func TestRunPassesEventsThroughPlugins(t *testing.T) {
	signer := signingtest.NewKey(t)
	s, image := pushPlugin(t, ht.EventMarker(), signer)
	up := newLiveUpstream(t, "/http1", "/http2")
	f := newFixture(t, up.addr)
	policy := func(scope string) string {
		return "---\napiVersion: ruralz/v1alpha1\nkind: Policy\nmetadata:\n  name: mark-" + scope +
			"\nspec:\n  type: plugin\n  plugin: mark\n  failureMode: closed\n  config: {scope: " + scope + "}\n"
	}
	attach := func(scope string) string { return "  policies:\n    - name: mark-" + scope + "\n" }
	writeFile(t, f.bundle, "apiVersion: ruralz/v1alpha1\nkind: Gateway\nmetadata:\n  name: edge\nspec:\n  admin:\n    port: "+strconv.Itoa(f.adminPort)+
		"\n  listeners:\n    - name: web\n      protocol: http\n      port: "+strconv.Itoa(f.webPort)+"\n"+attach("gateway")+
		"---\napiVersion: ruralz/v1alpha1\nkind: Upstream\nmetadata:\n  name: orders\nspec:\n  protocol: http\n  endpoints:\n    - address: \""+f.upstream+"\"\n"+attach("upstream")+
		"---\napiVersion: ruralz/v1alpha1\nkind: Plugin\nmetadata:\n  name: mark\nspec:\n  image: "+image+
		"\n  abi: ruralz.plugin.v1\n  phases: [onChunk]\n  capabilities: [stream.read, stream.write]\n"+
		policy("gateway")+policy("route")+policy("upstream")+
		"---\napiVersion: ruralz/v1alpha1\nkind: Route\nmetadata:\n  name: orders\nspec:\n  match:\n    path:\n      prefix: /\n  timeout: 1h\n  upstreams:\n    - name: orders\n"+attach("route"))
	n := startNode(t, pluginEnv(t, f, signer), func(p *process) { p.roots = s.RootCAs() })
	n.serving()

	const marks = ": {\"scope\":\"gateway\"}\n: {\"scope\":\"route\"}\n: {\"scope\":\"upstream\"}\n"
	for path, c := range streamClients(t) {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://127.0.0.1:"+strconv.Itoa(f.webPort)+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		st := &liveStream{t: t, path: path, resp: resp, br: bufio.NewReader(resp.Body)}
		st.want(marks + "data: open\n\n")
		up.feeds[path] <- "data: two\n\n"
		st.want(marks + "data: two\n\n")
		up.feeds[path] <- "data: stop\n\ndata: never\n\n"
		if got := st.rest(); got != marks+"data: stop\n\n" {
			t.Errorf("%s over %s ended with %q, want the event the Plugins ended it after", path, resp.Proto, got)
		}
	}
	up.gone(t, "/http1", "/http2")
	if code := n.stop(); code != ExitOK {
		t.Errorf("Run() = %d, want %d\n%s", code, ExitOK, n.logs.String())
	}
}
