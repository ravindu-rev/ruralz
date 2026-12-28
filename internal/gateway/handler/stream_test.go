// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/handler/handlertest"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream/sse"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/problem"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Codes of failures the stream tests make.
const (
	codePlugin    = "RZ-PLG-001"
	codeGuardrail = "RZ-AI-010"
	codeTooLarge  = stream.CodeTooLarge
)

// eventHeader returns the header section of an event stream with kv, further
// fields by name and value.
func eventHeader(kv ...string) http.Header {
	h := http.Header{"Content-Type": {sse.MediaType}}
	for i := 0; i+1 < len(kv); i += 2 {
		h.Set(kv[i], kv[i+1])
	}
	return h
}

// partBody is an Upstream body that returns a part per Read and then err, or
// io.EOF for nil.
type partBody struct {
	parts []string
	err   error
}

func (b *partBody) Read(p []byte) (int, error) {
	if len(b.parts) == 0 {
		if b.err != nil {
			return 0, b.err
		}
		return 0, io.EOF
	}
	n := copy(p, b.parts[0])
	if b.parts[0] = b.parts[0][n:]; b.parts[0] == "" {
		b.parts = b.parts[1:]
	}
	return n, nil
}

func (*partBody) Close() error { return nil }

// events is a Forwarder answering 200 with header h and parts, a read each,
// then err, or the end of the body for nil.
func events(h http.Header, err error, parts ...string) snapshot.Forwarder {
	return answer(func() *snapshot.UpstreamResponse {
		return &snapshot.UpstreamResponse{Status: http.StatusOK, Header: h.Clone(), Body: &partBody{parts: slices.Clone(parts), err: err}}
	})
}

// onChunk is a custom-class Policy that calls f with each message.
func onChunk(f func(c filter.Chunk) filter.Result) *snapshot.Policy {
	return handlertest.Policy("chunks", phase.ClassCustom, v1alpha1.PolicyTypePlugin, filterFunc(func(_ context.Context, _ phase.Phase, x filter.Exchange) filter.Result {
		return f(x.Chunk())
	}), phase.OnChunk)
}

// pass is an onChunk Policy that lets every message through.
func pass() *snapshot.Policy {
	return onChunk(func(filter.Chunk) filter.Result { return filter.Next() })
}

// onEventB is an onChunk Policy that runs f on the event with the data b and
// lets any other through.
func onEventB(f func(c filter.Chunk) filter.Result) *snapshot.Policy {
	return onChunk(func(c filter.Chunk) filter.Result {
		if e := sse.Parse(c.Data()); string(e.Data) == "b" {
			return f(c)
		}
		return filter.Next()
	})
}

// open makes p fail open.
func open(p *snapshot.Policy) *snapshot.Policy {
	p.FailureMode = v1alpha1.FailureModeOpen
	return p
}

// errorEvent splits a body that ends with an error event into what came
// before it and the event's problem document.
func errorEvent(t *testing.T, body string) (string, problem.Document) {
	t.Helper()
	before, _, ok := strings.Cut(body, "event: error\n")
	if !ok || !strings.HasSuffix(body, "\n\n") {
		t.Fatalf("the client got %q, want an error event at its end", body)
	}
	e := sse.Parse([]byte(body[len(before):]))
	d, err := problem.Decode(e.Data)
	if err != nil || string(e.Name) != "error" || strings.Count(body[len(before):], "\n\n") != 1 {
		t.Fatalf("the stream ends with %q (%v), want one error event with a problem document", body[len(before):], err)
	}
	return before, d
}

// retryHint splits a body that ends with a retry hint into what came before
// it and the hint.
func retryHint(t *testing.T, body string) (string, time.Duration) {
	t.Helper()
	i := strings.LastIndex(body, "retry: ")
	if i < 0 {
		t.Fatalf("the client got %q, want a retry hint at its end", body)
	}
	ms, err := strconv.Atoi(strings.TrimRight(body[i+len("retry: "):], "\n"))
	d := time.Duration(ms) * time.Millisecond
	if err != nil || d < stream.MinRetry || d > stream.MaxRetry {
		t.Fatalf("the stream ends with %q, want a retry of 1 to 10 s", body[i:])
	}
	return body[:i], d
}

// liveBody is an Upstream body whose parts the test sends, a read each, and
// that a stream which goes away interrupts.
type liveBody struct {
	ctx   context.Context //nolint:containedctx // the leg's context, as a transport body holds it.
	parts chan string
	stop  chan struct{}
	once  sync.Once
	reads atomic.Int32
}

func newLive() *liveBody { return &liveBody{parts: make(chan string), stop: make(chan struct{})} }

func (b *liveBody) Read(p []byte) (int, error) {
	b.reads.Add(1)
	select {
	case s, more := <-b.parts:
		if !more {
			return 0, io.EOF
		}
		return copy(p, s), nil
	case <-b.stop:
		return 0, errors.New("interrupted")
	case <-b.ctx.Done():
		return 0, b.ctx.Err()
	}
}

func (*liveBody) Close() error { return nil }
func (b *liveBody) Interrupt() { b.once.Do(func() { close(b.stop) }) }

// forward answers 200 with header h and b.
func (b *liveBody) forward(h http.Header) snapshot.Forwarder {
	return handlertest.ForwardFunc(func(ctx context.Context, _ *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
		b.ctx = ctx
		return &snapshot.UpstreamResponse{Status: http.StatusOK, Header: h.Clone(), Body: b, Upstream: "orders", Endpoint: "10.0.0.1:80", Attempts: 1}, nil
	})
}

// liveClient is a client that reads its response while it is written: each
// flush hands the test what came since the last.
type liveClient struct {
	t       *testing.T
	hdr     http.Header
	flushed chan string
	done    chan bool

	mu         sync.Mutex
	status     int
	fresh, all strings.Builder
	// stall has every write wait until it is closed, or until a deadline in
	// the past cut the client off; stalled gets a value per write that does.
	stall   chan struct{}
	stalled chan struct{}
	cut     chan struct{}
	once    sync.Once
}

func (c *liveClient) Header() http.Header { return c.hdr }

func (c *liveClient) WriteHeader(status int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.status == 0 {
		c.status = status
	}
}

func (c *liveClient) Write(p []byte) (int, error) {
	c.mu.Lock()
	stall := c.stall
	c.mu.Unlock()
	if stall != nil {
		c.stalled <- struct{}{}
		select {
		case <-stall:
		case <-c.cut:
			return 0, os.ErrDeadlineExceeded
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.fresh.Write(p)
	c.all.Write(p)
	return len(p), nil
}

func (c *liveClient) FlushError() error {
	c.mu.Lock()
	s := c.fresh.String()
	c.fresh.Reset()
	c.mu.Unlock()
	c.flushed <- s
	return nil
}

func (*liveClient) SetReadDeadline(time.Time) error { return nil }
func (c *liveClient) SetWriteDeadline(d time.Time) error {
	if d.Before(time.Unix(2, 0)) {
		c.once.Do(func() { close(c.cut) })
	}
	return nil
}

// stallFrom has the client read nothing from its next write on.
func (c *liveClient) stallFrom() (resume func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	stall := make(chan struct{})
	c.stall = stall
	return func() {
		c.mu.Lock()
		c.stall = nil
		c.mu.Unlock()
		close(stall)
	}
}

// next returns what the next flush brought.
func (c *liveClient) next() string {
	c.t.Helper()
	select {
	case s := <-c.flushed:
		return s
	case <-time.After(10 * time.Second):
		c.t.Fatal("timed out waiting for the client's next bytes")
		return ""
	}
}

// began waits for the header section of a stream, which goes out before its
// first message.
func (c *liveClient) began() {
	c.t.Helper()
	if s := c.next(); s != "" {
		c.t.Fatalf("the first flush brought %q, want the header section alone", s)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.status != http.StatusOK {
		c.t.Fatalf("status = %d at the first flush, want 200", c.status)
	}
}

// ends waits for the end of the exchange and returns all the client got and
// whether the handler aborted.
func (c *liveClient) ends() (string, bool) {
	c.t.Helper()
	select {
	case aborted := <-c.done:
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.all.String(), aborted
	case <-time.After(10 * time.Second):
		c.t.Fatal("timed out waiting for the end of the exchange")
		return "", false
	}
}

func newLiveClient(t *testing.T) *liveClient {
	return &liveClient{
		t: t, hdr: http.Header{}, flushed: make(chan string, 256), done: make(chan bool, 1),
		stalled: make(chan struct{}, 256), cut: make(chan struct{}),
	}
}

// serve has h answer r to c, whose done then gets whether h aborted.
func (c *liveClient) serve(h http.Handler, r *http.Request) {
	aborted := true
	defer func() {
		if v := recover(); v != nil {
			if err, ok := v.(error); !ok || !errors.Is(err, http.ErrAbortHandler) {
				panic(v)
			}
		}
		c.done <- aborted
	}()
	h.ServeHTTP(c, r)
	aborted = false
}

// live serves GET target to a liveClient.
func (k *kit) live(target string) *liveClient {
	k.t.Helper()
	return k.liveDo(httptest.NewRequestWithContext(k.t.Context(), http.MethodGet, target, nil))
}

// liveDo serves r to a liveClient.
func (k *kit) liveDo(r *http.Request) *liveClient {
	k.t.Helper()
	c := newLiveClient(k.t)
	go c.serve(k.h, r)
	return c
}

// at returns a Route on path prefix /name with timeout, forwarding to f.
func at(name string, timeout time.Duration, f snapshot.Forwarder, ps ...*snapshot.Policy) handlertest.Route {
	return handlertest.Route{
		Name: name, Match: &v1alpha1.RouteMatch{Path: &v1alpha1.PathMatch{Prefix: "/" + name}},
		Forward: f, Policies: ps, Timeout: timeout,
	}
}

// TestEventStreamCopy checks an event stream no Policy reads: its header
// section goes out before the first event is in, without a Content-Length, and
// every read of the Upstream at once and unchanged, wherever it cuts the
// stream. The exchange counts as a session under the label sse: its lifetime
// in the session histogram and in no request's, its gateway-added time ending
// at header commit, no message counts, since nobody read the messages.
func TestEventStreamCopy(t *testing.T) {
	k := newKit(t)
	tap := subscribe(t, k)
	up := newLive()
	k.publish(handlertest.Spec{Routes: []handlertest.Route{route("r", up.forward(eventHeader("Content-Length", "9999", "X-Up", "1")))}})
	c := k.live("/")
	c.began()
	if cl, ok := c.hdr["Content-Length"]; ok || c.hdr.Get("X-Up") != "1" || c.hdr.Get("Content-Type") != sse.MediaType {
		t.Errorf("header = %v (Content-Length %q), want the Upstream's without its length", c.hdr, cl)
	}
	parts := []string{"\xef\xbb", "\xbf: hi\r\n", "data: a\r", "\n\r\nda", "ta: b\n\n:", "\rdata: cut"}
	for _, p := range parts {
		up.parts <- p
		if got := c.next(); got != p {
			t.Fatalf("the client got %q, want %q at once", got, p)
		}
	}
	if n := k.units.LongLived(); n != 1 {
		t.Errorf("long-lived operations = %d while the stream is open, want 1", n)
	}
	k.clk.Advance(7 * time.Second)
	close(up.parts)
	body, aborted := c.ends()
	if aborted || body != strings.Join(parts, "") {
		t.Errorf("aborted %t, body %q, want every byte as it came", aborted, body)
	}
	rec := k.record()
	if rec.Protocol != protoSSE || rec.Status != http.StatusOK || rec.Code != "" || rec.Duration != 7*time.Second || rec.ResponseBytes != int64(len(body)) {
		t.Errorf("record = %+v, want 200 sse, 7s and %d bytes", rec, len(body))
	}
	if rec.Messages || rec.GatewayDuration != 0 || rec.GatewayDurationSkipped {
		t.Errorf("record = messages %t, gateway duration %v (skipped %t), want no counts and 0", rec.Messages, rec.GatewayDuration, rec.GatewayDurationSkipped)
	}
	lh, rh := k.plan.ListenerHandles(handlertest.ListenerName), k.plan.RouteHandles("r")
	if v := lh.Sessions[emit.ProtoSSE].Values(); !slices.Equal(v, []uint64{uint64(7 * time.Second)}) {
		t.Errorf("session durations = %v, want one of 7s", v)
	}
	if v := rh.Duration.Values(); len(v) != 0 {
		t.Errorf("request durations = %v, want none for a session", v)
	}
	if v := lh.Gateway.Values(); !slices.Equal(v, []uint64{0}) {
		t.Errorf("gateway durations = %v, want one, which ended at header commit", v)
	}
	if ev := lh.Requests.Events(); len(ev) != 1 || ev[0] != (handlertest.ListenerRequest{Protocol: emit.ProtoSSE, Status: http.StatusOK, Origin: emit.OriginUpstream}) {
		t.Errorf("listener requests = %+v, want one sse 200 from the Upstream", ev)
	}
	if s := rh.Requests.Statuses(); !slices.Equal(s, []int{http.StatusOK}) {
		t.Errorf("route requests = %v, want [200]", s)
	}
	<-tap.lines
	if line := tap.String(); !strings.Contains(line, `"protocol":"sse"`) || strings.Contains(line, "messagesOut") {
		t.Errorf("tap line %s, want protocol sse without message counts", line)
	}
	if n := k.units.LongLived(); n != 0 || k.units.InUse() != 0 {
		t.Errorf("units = %d long-lived of %d after the stream, want none", n, k.units.InUse())
	}
}

// timedBody is an Upstream body whose every read takes a while, marked on ex as
// the Upstream layer marks it.
type timedBody struct {
	io.ReadCloser
	clk  *clocktest.Fake
	ex   emit.Excluder
	read time.Duration
}

func (b *timedBody) Read(p []byte) (int, error) {
	b.ex.Enter(b.clk.Now())
	b.clk.Advance(b.read)
	n, err := b.ReadCloser.Read(p)
	b.ex.Leave(b.clk.Now())
	return n, err
}

// timedWriter is a client whose every write takes a while.
type timedWriter struct {
	*httptest.ResponseRecorder
	clk   *clocktest.Fake
	write time.Duration
}

func (w *timedWriter) Write(p []byte) (int, error) {
	w.clk.Advance(w.write)
	return w.ResponseRecorder.Write(p)
}

// TestGatewayTimeEnds checks where the time that the gateway adds to a request
// ends (docs/architecture/10-observability.md "Gateway-added time"): at the last
// byte of a response, and at the header section of an event stream. What the
// Upstream, the Policies and the client take for the events after that is no part
// of it, nor does it make the measurement a clock anomaly.
func TestGatewayTimeEnds(t *testing.T) {
	const (
		headers, wait = 2 * time.Millisecond, 30 * time.Millisecond
		read, chunk   = 5 * time.Second, 7 * time.Millisecond
		write, onLog  = 3 * time.Second, 11 * time.Millisecond
	)
	parts := []string{"data: a\n\n", "data: b\n\n"}
	tests := []struct {
		name   string
		header http.Header
		chunks bool
		want   time.Duration
	}{
		{"events copied", eventHeader(), false, headers},
		{"events read by a Policy", eventHeader(), true, headers},
		{"another response", http.Header{"Content-Type": {"text/plain"}}, false, headers},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			k := newKit(t)
			takes := func(d time.Duration) filter.Filter {
				return filterFunc(func(context.Context, phase.Phase, filter.Exchange) filter.Result {
					k.clk.Advance(d)
					return filter.Next()
				})
			}
			ps := []*snapshot.Policy{
				handlertest.Policy("before", phase.ClassAdmission, v1alpha1.PolicyTypeRateLimit, takes(headers), phase.OnRequestHeaders),
				handlertest.Policy("after", phase.ClassCustom, v1alpha1.PolicyTypePlugin, takes(onLog), phase.OnLog),
			}
			if tt.chunks {
				ps = append(ps, handlertest.Policy("chunks", phase.ClassCustom, v1alpha1.PolicyTypePlugin, takes(chunk), phase.OnChunk))
			}
			k.publish(handlertest.Spec{Routes: []handlertest.Route{{
				Name: "r", Timeout: time.Hour, Policies: ps,
				Forward: handlertest.ForwardFunc(func(_ context.Context, o *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
					o.Excluder.Enter(k.clk.Now())
					k.clk.Advance(wait)
					o.Excluder.Leave(k.clk.Now())
					body := &timedBody{ReadCloser: &partBody{parts: slices.Clone(parts)}, clk: k.clk, ex: o.Excluder, read: read}
					return &snapshot.UpstreamResponse{Status: http.StatusOK, Header: tt.header.Clone(), Body: body}, nil
				}),
			}}})
			w := &timedWriter{ResponseRecorder: httptest.NewRecorder(), clk: k.clk, write: write}
			k.h.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil))
			if got := w.Body.String(); got != strings.Join(parts, "") {
				t.Fatalf("the client got %q, want both parts", got)
			}
			rec, upstream := k.record(), wait+time.Duration(len(parts)+1)*read
			if rec.GatewayDuration != tt.want || rec.GatewayDurationSkipped || rec.UpstreamDuration != upstream {
				t.Errorf("record = gateway duration %v (skipped %t), Upstream %v, want %v and %v", rec.GatewayDuration, rec.GatewayDurationSkipped, rec.UpstreamDuration, tt.want, upstream)
			}
			want := []uint64{uint64(tt.want)} //nolint:gosec // G115: no result is negative.
			if v := k.plan.ListenerHandles(handlertest.ListenerName).Gateway.Values(); !slices.Equal(v, want) {
				t.Errorf("gateway durations = %v, want %v", v, want)
			}
			if n := k.node.Skipped.Value(); n != 0 {
				t.Errorf("%d measurements were skipped as a clock anomaly, want none", n)
			}
		})
	}
}

// TestEventStreamPolicies checks the onChunk Policies of an event stream: each
// sees one event at a time and never a comment, what it leaves is forwarded
// before the next event is read, and a stream that one of them ends early ends
// as "Termination per protocol" says. The Response Cache's copy holds what the
// leg delivered, and is only whole when the stream is.
func TestEventStreamPolicies(t *testing.T) {
	const in = ": hi\n\ndata: a\n\n: busy\ndata: b\r\n\r\nid: 3\ndata: c\n\n"
	fail := func(filter.Chunk) filter.Result { return filter.Undecided("", errors.New("trap")) }
	tests := []struct {
		name   string
		policy func() *snapshot.Policy
		want   string
		code   string // that of the error event behind want
		status int
		out    int64
		whole  bool
	}{
		{"passed on", pass, in, "", 0, 3, true},
		{"replaced", func() *snapshot.Policy {
			return onEventB(func(c filter.Chunk) filter.Result {
				if err := c.Replace([]byte("data: B")); err != nil {
					t.Errorf("Replace: %v", err)
				}
				return filter.Next()
			})
		}, ": hi\n\ndata: a\n\n: busy\ndata: B\n\nid: 3\ndata: c\n\n", "", 0, 3, true},
		{"taken out", func() *snapshot.Policy {
			return onEventB(func(c filter.Chunk) filter.Result {
				_ = c.Replace(nil)
				return filter.Next()
			})
		}, ": hi\n\ndata: a\n\n: busy\nid: 3\ndata: c\n\n", "", 0, 3, true},
		{"ended on purpose", func() *snapshot.Policy {
			return onEventB(func(c filter.Chunk) filter.Result {
				c.End("")
				return filter.Next()
			})
		}, ": hi\n\ndata: a\n\n: busy\ndata: b\r\n\r\n", "", 0, 2, false},
		{"ended with a code", func() *snapshot.Policy {
			return onEventB(func(c filter.Chunk) filter.Result {
				c.End(codeGuardrail)
				return filter.Next()
			})
		}, ": hi\n\ndata: a\n\n: busy\ndata: b\r\n\r\n", codeGuardrail, http.StatusBadRequest, 2, false},
		{"failed closed", func() *snapshot.Policy { return onEventB(fail) }, ": hi\n\ndata: a\n\n: busy\n", codePlugin, http.StatusBadGateway, 2, false},
		{"failed open", func() *snapshot.Policy { return open(onEventB(fail)) }, in, "", 0, 3, true},
		{"over the cap, though open", func() *snapshot.Policy {
			return open(onEventB(func(c filter.Chunk) filter.Result {
				return filter.Undecided("", c.Replace([]byte("data: "+strings.Repeat("b", 64))))
			}))
		}, ": hi\n\ndata: a\n\n: busy\n", codeTooLarge, http.StatusBadGateway, 2, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			k := newKit(t)
			tee := &teeFilter{}
			parts := []string{in[:3], in[3:20], in[20:33], in[33:]}
			k.publish(handlertest.Spec{Limits: snapshot.Limits{MaxChunkBytes: 32}, Routes: []handlertest.Route{{
				Name: "r", Forward: events(eventHeader(), nil, parts...), Body: snapshot.BodyNeeds{ResponseTee: true},
				Policies: []*snapshot.Policy{
					handlertest.Policy("cache", phase.ClassCache, v1alpha1.PolicyTypeCache, tee, phase.OnResponse), tt.policy(),
				},
			}}})
			res := k.get("/")
			if res.aborted || res.Code != http.StatusOK {
				t.Fatalf("aborted %t, status %d, want a stream that ends in order", res.aborted, res.Code)
			}
			body := res.Body.String()
			if tt.code != "" {
				var d problem.Document
				if body, d = errorEvent(t, body); d.Code != tt.code || d.Status != tt.status || len(d.RequestID) != 32 {
					t.Errorf("error event = %+v, want %s with status %d", d, tt.code, tt.status)
				}
			}
			if body != tt.want {
				t.Errorf("the client got %q, want %q", body, tt.want)
			}
			rec := k.record()
			if rec.Status != http.StatusOK || rec.Code != tt.code || !rec.Messages || rec.MessagesIn != 0 || rec.MessagesOut != tt.out || rec.ResponseBytes != int64(res.Body.Len()) {
				t.Errorf("record = %d %q, messages %t %d/%d, %d bytes, want 200 %q, 0/%d, %d", rec.Status, rec.Code, rec.Messages, rec.MessagesIn, rec.MessagesOut, rec.ResponseBytes, tt.code, tt.out, res.Body.Len())
			}
			if tee.complete != tt.whole || (tt.whole && string(tee.body) != in) {
				t.Errorf("the cache's copy = %q, complete %t, want the leg's bytes, complete %t", tee.body, tee.complete, tt.whole)
			}
			if c := k.node.Responses.Codes(); len(c) != 0 {
				t.Errorf("node responses = %v, want none: the Upstream answered", c)
			}
			if k.budget.Used() != 0 || k.units.LongLived() != 0 {
				t.Errorf("%d bytes and %d long-lived units held after the stream", k.budget.Used(), k.units.LongLived())
			}
		})
	}
}

// TestEventStreamSeenByPolicies checks what an onChunk Policy reads: the bytes
// of one whole event, however the Upstream's reads cut them, and after a
// replacement by another Policy those.
func TestEventStreamSeenByPolicies(t *testing.T) {
	k := newKit(t)
	var seen []string
	first := onChunk(func(c filter.Chunk) filter.Result {
		seen = append(seen, "first "+string(c.Data()))
		_ = c.Replace([]byte(strings.ToUpper(string(c.Data()))))
		return filter.Next()
	})
	second := onChunk(func(c filter.Chunk) filter.Result {
		seen = append(seen, "second "+string(c.Data()))
		if !c.ToClient() {
			t.Error("an event of the Upstream goes to it")
		}
		return filter.Next()
	})
	// Response order is the reverse of the request order the Route lists.
	k.publish(handlertest.Spec{Routes: []handlertest.Route{route("r", events(eventHeader(), nil, "data: a", "\n", ": in it\n", "\n: no\n", "data: b\n\n"), second, first)}})
	if res := k.get("/"); res.Body.String() != "DATA: A\n: IN IT\n\n: no\nDATA: B\n\n" {
		t.Errorf("the client got %q", res.Body.String())
	}
	want := []string{
		"first data: a\n: in it\n\n", "second DATA: A\n: IN IT\n\n",
		"first data: b\n\n", "second DATA: B\n\n",
	}
	if !slices.Equal(seen, want) {
		t.Errorf("the Policies saw %q, want %q", seen, want)
	}
}

// TestStreamSlowReader checks a client that reads slowly: its stream reads
// nothing more from its Upstream while a write waits, and every other request
// of the Node goes on.
func TestStreamSlowReader(t *testing.T) {
	for name, ps := range map[string][]*snapshot.Policy{"copied": nil, "subscribed": {pass()}} {
		t.Run(name, func(t *testing.T) {
			k := newKit(t)
			up := newLive()
			k.publish(handlertest.Spec{Routes: []handlertest.Route{at("slow", 0, up.forward(eventHeader()), ps...), at("fast", 0, ok())}})
			c := k.live("/slow")
			c.began()
			resume := c.stallFrom()
			up.parts <- "data: a\n\n"
			<-c.stalled
			for range 3 {
				if res := k.get("/fast"); res.Code != http.StatusOK || res.Body.String() != "hello" {
					t.Fatalf("a request beside the stalled stream = %d %q, want 200 hello", res.Code, res.Body.String())
				}
			}
			if n := up.reads.Load(); n != 1 {
				t.Errorf("the Upstream was read %d times while the client did not read, want 1", n)
			}
			resume()
			if got := c.next(); got != "data: a\n\n" {
				t.Errorf("the client got %q, want the event it stalled on", got)
			}
			up.parts <- "data: b\n\n"
			if got := c.next(); got != "data: b\n\n" {
				t.Errorf("the client got %q, want the next event", got)
			}
			close(up.parts)
			if _, aborted := c.ends(); aborted {
				t.Error("the stream aborted")
			}
		})
	}
}

// TestStreamUpstreamFails checks an Upstream that fails in the middle of a
// committed event stream: between two events its client gets an error event
// with the RZ-UP code, and inside one, or in a content coding, where nothing
// can be said, a cut response, so that it never takes half an event for whole.
// With a subscriber the client is always between two events, since half an
// event reaches nobody.
func TestStreamUpstreamFails(t *testing.T) {
	reset, coded := errors.New("reset"), errcode.Wrap(codeUpstreamTimeout, errors.New("timeout"))
	tests := []struct {
		name   string
		header http.Header
		err    error
		policy *snapshot.Policy
		parts  []string
		want   string
		code   string
		event  bool
	}{
		{"before the first event", eventHeader(), reset, nil, nil, "", codeAfterCommit, true},
		{"between events", eventHeader(), reset, nil, []string{"data: a\n\n"}, "data: a\n\n", codeAfterCommit, true},
		{"with a code of its own", eventHeader(), coded, nil, []string{"data: a\n\n"}, "data: a\n\n", codeUpstreamTimeout, true},
		{"inside an event", eventHeader(), reset, nil, []string{"data: a\n\ndata: b"}, "data: a\n\ndata: b", codeAfterCommit, false},
		{"behind a line of an event", eventHeader(), reset, nil, []string{"data: a\n\ndata: b\n"}, "data: a\n\ndata: b\n", codeAfterCommit, false},
		{"in a coding", eventHeader("Content-Encoding", "gzip"), reset, nil, []string{"\x1f\x8b\n\n"}, "\x1f\x8b\n\n", codeAfterCommit, false},
		{"subscribed, between events", eventHeader(), reset, pass(), []string{"data: a\n\n"}, "data: a\n\n", codeAfterCommit, true},
		{"subscribed, inside an event", eventHeader(), coded, pass(), []string{"data: a\n\ndata: b"}, "data: a\n\n", codeUpstreamTimeout, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			k := newKit(t)
			rt := route("r", events(tt.header, tt.err, tt.parts...))
			if tt.policy != nil {
				rt.Policies = []*snapshot.Policy{tt.policy}
			}
			k.publish(handlertest.Spec{Routes: []handlertest.Route{rt}})
			res := k.get("/")
			body := res.Body.String()
			if res.aborted == tt.event {
				t.Errorf("aborted %t, want %t", res.aborted, !tt.event)
			}
			if tt.event {
				var d problem.Document
				if body, d = errorEvent(t, body); d.Code != tt.code || d.Title == "" {
					t.Errorf("error event = %+v, want %s", d, tt.code)
				}
			}
			if body != tt.want {
				t.Errorf("the client got %q, want %q", body, tt.want)
			}
			if rec := k.record(); rec.Status != http.StatusOK || rec.Code != tt.code {
				t.Errorf("record = %d %q, want 200 %s", rec.Status, rec.Code, tt.code)
			}
		})
	}
}

// TestStreamRouteTimeout checks the Route deadline of a committed event
// stream: it ends as an Upstream that failed, RZ-UP-009, and the wait for
// buffer budget ends with it.
func TestStreamRouteTimeout(t *testing.T) {
	for name, ps := range map[string][]*snapshot.Policy{"copied": nil, "subscribed": {pass()}} {
		t.Run(name, func(t *testing.T) {
			k := newKit(t)
			up := newLive()
			k.publish(handlertest.Spec{Routes: []handlertest.Route{at("r", 5*time.Second, up.forward(eventHeader()), ps...)}})
			c := k.live("/r")
			c.began()
			up.parts <- "data: a\n\n"
			c.next()
			k.clk.Advance(5 * time.Second)
			body, aborted := c.ends()
			before, d := errorEvent(t, body)
			if aborted || before != "data: a\n\n" || d.Code != codeAfterCommit {
				t.Errorf("aborted %t, the client got %q and %+v, want RZ-UP-009 behind the event", aborted, before, d)
			}
			if rec := k.record(); rec.Code != codeAfterCommit {
				t.Errorf("record code = %q, want RZ-UP-009", rec.Code)
			}
		})
	}
}

// TestStreamClientLeaves checks a client that goes away from an open event
// stream: that is no failure, so nothing is written, and the record has no
// code.
func TestStreamClientLeaves(t *testing.T) {
	for name, ps := range map[string][]*snapshot.Policy{"copied": nil, "subscribed": {pass()}} {
		t.Run(name, func(t *testing.T) {
			k := newKit(t)
			up := newLive()
			k.publish(handlertest.Spec{Routes: []handlertest.Route{route("r", up.forward(eventHeader()), ps...)}})
			ctx, leave := context.WithCancel(t.Context())
			c := k.liveDo(httptest.NewRequestWithContext(ctx, http.MethodGet, "/", nil))
			c.began()
			up.parts <- "data: a\n\n"
			c.next()
			leave()
			if body, aborted := c.ends(); !aborted || body != "data: a\n\n" {
				t.Errorf("aborted %t, body %q, want an abort that says nothing", aborted, body)
			}
			if rec := k.record(); rec.Status != http.StatusOK || rec.Code != "" {
				t.Errorf("record = %d %q, want 200 without a code", rec.Status, rec.Code)
			}
			if k.budget.Used() != 0 || k.units.InUse() != 0 {
				t.Errorf("%d bytes and %d units held after the client left", k.budget.Used(), k.units.InUse())
			}
		})
	}
}

// TestLongLivedShare checks the share of long-lived operations: event streams
// count in it on every Route from their response headers on, one past it is
// 503 RZ-RT-005 before commit, its place is free again once a stream ended,
// and requests that are none take their units as if it were not there, a
// download without a length and a response without content included.
func TestLongLivedShare(t *testing.T) {
	k := newKit(t, func(o *kitOptions) { o.units = 4 })
	var bodies []*liveBody
	open := handlertest.ForwardFunc(func(ctx context.Context, o *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
		b := newLive()
		bodies = append(bodies, b)
		return b.forward(eventHeader()).Forward(ctx, o)
	})
	final := make(chan filter.Final, 16)
	logger := func() *snapshot.Policy {
		return handlertest.Policy("quota", phase.ClassAdmission, v1alpha1.PolicyTypeQuota, &finisher{f: func(x filter.Exchange) { final <- x.Final() }}, phase.OnLog)
	}
	download := newLive()
	k.publish(handlertest.Spec{Routes: []handlertest.Route{
		at("events", 0, open, logger()), at("chunks", 0, open, pass()),
		at("plain", 0, ok()), at("download", 0, download.forward(http.Header{})),
	}})
	first, second := k.live("/events"), (*liveClient)(nil)
	first.began()
	second = k.live("/chunks")
	second.began()
	if n := k.units.LongLived(); n != 2 {
		t.Fatalf("long-lived operations = %d, want 2, half of 4 units", n)
	}
	for _, target := range []string{"/events", "/chunks"} {
		wantProblem(t, k.get(target), http.StatusServiceUnavailable, codeFull)
	}
	if f := <-final; f.LegStatus != http.StatusOK || f.Status != http.StatusServiceUnavailable || f.Code != codeFull {
		t.Errorf("Final = %+v, want 503 RZ-RT-005 over a leg that answered 200", f)
	}
	if k.budget.Used() != stream.Reservation {
		t.Errorf("%d bytes reserved, want those of the one stream with a subscriber", k.budget.Used())
	}
	if res := k.do(httptest.NewRequestWithContext(t.Context(), http.MethodHead, "/events", nil)); res.Code != http.StatusOK {
		t.Errorf("HEAD of an event stream = %d with the share full, want 200: it has no events", res.Code)
	}
	<-final
	if res := k.get("/plain"); res.Code != http.StatusOK {
		t.Errorf("an ordinary request = %d with the share full, want 200", res.Code)
	}
	d := k.live("/download")
	download.parts <- "x"
	if d.next() != "x" || k.units.LongLived() != 2 || k.units.InUse() != 3 {
		t.Errorf("a download holds %d long-lived units of %d, want it to count as an ordinary request", k.units.LongLived(), k.units.InUse())
	}
	close(download.parts)
	d.ends()
	close(bodies[0].parts)
	first.ends()
	again := k.live("/chunks")
	again.began()
	for _, b := range bodies[len(bodies)-1:] {
		close(b.parts)
	}
	again.ends()
	close(bodies[1].parts)
	second.ends()
	if k.units.LongLived() != 0 || k.units.InUse() != 0 || k.budget.Used() != 0 {
		t.Errorf("%d long-lived of %d units and %d bytes held at the end, want none", k.units.LongLived(), k.units.InUse(), k.budget.Used())
	}
}

// TestAdmitsEventStreams checks what the leg of a Route asks before it takes a
// response for good (Outbound.Admit): only an event stream with content needs a
// place in the share, one for the request however often it asks, and a refused
// request stays refused.
func TestAdmitsEventStreams(t *testing.T) {
	k := newKit(t, func(o *kitOptions) { o.units = 2 })
	served := 0
	k.publish(handlertest.Spec{Routes: []handlertest.Route{route("r", handlertest.ForwardFunc(func(_ context.Context, o *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
		served++
		first, had := served == 1, k.units.LongLived()
		if !o.Admit(http.StatusOK, http.Header{}) || !o.Admit(http.StatusNoContent, eventHeader()) || k.units.LongLived() != had {
			t.Errorf("request %d: a response without events needs a place", served)
		}
		// One unit in two may be long-lived, and the first request takes it.
		for range 2 {
			if got := o.Admit(http.StatusOK, eventHeader()); got != first {
				t.Errorf("request %d: Admit = %t, want %t", served, got, first)
			}
		}
		if n := k.units.LongLived(); n != 1 {
			t.Errorf("request %d: %d places taken, want 1", served, n)
		}
		if first {
			k.get("/") //nolint:contextcheck // the second request is another client's.
		}
		return textResp(http.StatusOK, ""), nil
	}))}})
	k.get("/")
	if served != 2 || k.units.LongLived() != 0 {
		t.Errorf("%d requests served and %d places still taken, want 2 and none", served, k.units.LongLived())
	}
	k.publish(handlertest.Spec{Routes: []handlertest.Route{route("r", handlertest.ForwardFunc(func(_ context.Context, o *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
		if !o.Admit(http.StatusOK, eventHeader()) || k.units.LongLived() != 0 {
			t.Error("the answer to a HEAD request needs a place")
		}
		return textResp(http.StatusOK, ""), nil
	}))}})
	k.do(httptest.NewRequestWithContext(t.Context(), http.MethodHead, "/", nil))
}

// TestStreamWithoutBudget checks a subscribed event stream the buffer budget
// has no room for: 503 RZ-RT-004 before commit, while one nobody reads needs
// none.
func TestStreamWithoutBudget(t *testing.T) {
	k := newKit(t)
	var spent []*stream.Stream
	for {
		s, err := stream.Open(stream.Config{Budget: k.budget, MaxChunk: 1})
		if err != nil {
			break
		}
		spent = append(spent, s)
	}
	k.publish(handlertest.Spec{Routes: []handlertest.Route{
		at("subscribed", 0, events(eventHeader(), nil, "data: a\n\n"), pass()), at("copied", 0, events(eventHeader(), nil, "data: a\n\n")),
	}})
	wantProblem(t, k.get("/subscribed"), http.StatusServiceUnavailable, codeBudget)
	if res := k.get("/copied"); res.Code != http.StatusOK || res.Body.String() != "data: a\n\n" {
		t.Errorf("an event stream nobody reads = %d %q, want it copied", res.Code, res.Body.String())
	}
	for _, s := range spent {
		s.Close()
	}
	if res := k.get("/subscribed"); res.Code != http.StatusOK {
		t.Errorf("status = %d with room in the budget, want 200", res.Code)
	}
}

// TestCodedStreamWithSubscribers checks an event stream in a content coding,
// which no Policy can read: a closed one answers in its place, before commit,
// and an open one lets it through unread.
func TestCodedStreamWithSubscribers(t *testing.T) {
	const raw = "\x1f\x8bnot for a Policy\n\n"
	for _, gate := range []bool{false, true} {
		k := newKit(t)
		body := snapshot.BodyNeeds{ResponseGate: gate}
		closed := at("closed", 0, events(eventHeader("Content-Encoding", "gzip"), nil, raw), pass())
		opened := at("open", 0, events(eventHeader("Content-Encoding", "gzip"), nil, raw), open(onChunk(func(filter.Chunk) filter.Result {
			t.Error("a Policy got a chunk of a coded stream")
			return filter.Next()
		})))
		closed.Body, opened.Body = body, body
		k.publish(handlertest.Spec{Routes: []handlertest.Route{closed, opened}})
		wantProblem(t, k.get("/closed"), http.StatusBadGateway, codePlugin)
		if res := k.get("/open"); res.Code != http.StatusOK || res.Body.String() != raw {
			t.Errorf("gated %t: an open Policy let %d %q through, want the stream", gate, res.Code, res.Body.String())
		}
		if modes := k.alog.Records()[1].FailureModes; len(modes) != 1 {
			t.Errorf("gated %t: failure modes = %v, want the one applied", gate, modes)
		}
	}
}

// TestGatedEventStream checks an event stream on a Route that reads responses
// whole: it counts in ruralz_sse_buffered_total, the onChunk Policies of the
// client see its events once, behind onResponse, and one that is over the
// limit or does not end is refused.
func TestGatedEventStream(t *testing.T) {
	const in = "data: a\n\ndata: b\n\n"
	gate := snapshot.BodyNeeds{ResponseGate: true}
	t.Run("whole", func(t *testing.T) {
		k := newKit(t)
		var order []string
		seen := onChunk(func(c filter.Chunk) filter.Result {
			order = append(order, string(sse.Parse(c.Data()).Data))
			_ = c.Replace([]byte("data: seen"))
			return filter.Next()
		})
		rt := route("r", events(eventHeader("Content-Length", "18"), nil, "data: a\n", "\ndata: b\n\n"), seen,
			handlertest.Policy("t", phase.ClassTransform, v1alpha1.PolicyTypeTransformResponse, filterFunc(func(ctx context.Context, _ phase.Phase, x filter.Exchange) filter.Result {
				b, err := x.Message().Body(ctx)
				order = append(order, "onResponse "+string(b))
				if err != nil {
					t.Errorf("Body: %v", err)
				}
				return filter.Next()
			}), phase.OnResponse))
		rt.Body = gate
		k.publish(handlertest.Spec{Routes: []handlertest.Route{rt}})
		res := k.get("/")
		if res.aborted || res.Body.String() != "data: seen\n\ndata: seen\n\n" || res.Header().Get("Content-Length") != "" {
			t.Errorf("aborted %t, the client got %q %v", res.aborted, res.Body.String(), res.Header())
		}
		if want := []string{"onResponse " + in, "a", "b"}; !slices.Equal(order, want) {
			t.Errorf("order = %q, want %q", order, want)
		}
		rec := k.record()
		if rec.Protocol != protoSSE || !rec.Messages || rec.MessagesOut != 2 {
			t.Errorf("record = %+v, want an sse session with 2 messages out", rec)
		}
		if n := k.plan.RouteHandles("r").Buffered.Value(); n != 1 {
			t.Errorf("buffered event streams = %d, want 1", n)
		}
		if k.units.LongLived() != 0 || k.budget.Used() != 0 {
			t.Errorf("%d long-lived units and %d bytes held after it", k.units.LongLived(), k.budget.Used())
		}
	})
	t.Run("without a subscriber", func(t *testing.T) {
		k := newKit(t)
		rt := route("r", events(eventHeader(), nil, in))
		rt.Body = gate
		k.publish(handlertest.Spec{Routes: []handlertest.Route{rt}})
		if res := k.get("/"); res.Body.String() != in || res.Header().Get("Content-Length") != "18" {
			t.Errorf("the client got %q %v, want the whole body with its length", res.Body.String(), res.Header())
		}
		if rec := k.record(); rec.Protocol != protoSSE || rec.Messages {
			t.Errorf("record = %+v, want an sse session without message counts", rec)
		}
	})
	t.Run("a failure at the replay", func(t *testing.T) {
		k := newKit(t)
		rt := route("r", events(eventHeader(), nil, in), onEventB(func(filter.Chunk) filter.Result { return filter.Undecided("", errors.New("trap")) }))
		rt.Body = gate
		k.publish(handlertest.Spec{Routes: []handlertest.Route{rt}})
		res := k.get("/")
		if before, d := errorEvent(t, res.Body.String()); res.aborted || before != "data: a\n\n" || d.Code != codePlugin {
			t.Errorf("aborted %t, the client got %q and %+v, want the first event and RZ-PLG-001", res.aborted, before, d)
		}
	})
	t.Run("over the limit", func(t *testing.T) {
		k := newKit(t)
		rt := route("r", events(eventHeader(), nil, in), pass())
		rt.Body = gate
		k.publish(handlertest.Spec{Limits: snapshot.Limits{MaxResponseBodyBytes: 10}, Routes: []handlertest.Route{rt}})
		wantProblem(t, k.get("/"), http.StatusBadGateway, "RZ-UP-010")
		if k.budget.Used() != 0 {
			t.Errorf("%d bytes held after the refusal", k.budget.Used())
		}
	})
	t.Run("not over in time", func(t *testing.T) {
		k := newKit(t)
		up := newLive()
		rt := at("r", 5*time.Second, up.forward(eventHeader()))
		rt.Body = gate
		k.publish(handlertest.Spec{Routes: []handlertest.Route{rt}})
		c := k.live("/r")
		up.parts <- "data: a\n\n"
		k.clk.Advance(5 * time.Second)
		if body, _ := c.ends(); c.status != http.StatusGatewayTimeout || !strings.Contains(body, codeStreamTimeout) {
			t.Errorf("response = %d %q, want 504 RZ-RT-034", c.status, body)
		}
		if rec := k.record(); rec.Code != codeStreamTimeout {
			t.Errorf("record code = %q, want RZ-RT-034", rec.Code)
		}
	})
}

// TestStoredEventStreamReplays checks the event streams the Node holds whole
// without a gate, because the Response Cache stored them or an onResponse
// Policy set them: the client's onChunk Policies see their events, a stored one
// takes no place in the share, and one that cannot be passed through them is
// refused before commit.
func TestStoredEventStreamReplays(t *testing.T) {
	const in = "data: a\n\ndata: b\n\n"
	upper := func() *snapshot.Policy {
		return onChunk(func(c filter.Chunk) filter.Result {
			_ = c.Replace([]byte(strings.ToUpper(string(c.Data()))))
			return filter.Next()
		})
	}
	stored := func(h http.Header, body string) *snapshot.Policy {
		return handlertest.Policy("cache", phase.ClassCache, v1alpha1.PolicyTypeCache, filterFunc(func(context.Context, phase.Phase, filter.Exchange) filter.Result {
			return filter.Reply(&filter.Response{Status: http.StatusOK, Header: h, Body: []byte(body), Cached: true})
		}), phase.OnRequestHeaders)
	}
	never := handlertest.ForwardFunc(func(context.Context, *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
		t.Error("a stored response went to the Upstream")
		return textResp(http.StatusOK, ""), nil
	})
	t.Run("cached", func(t *testing.T) {
		k := newKit(t, func(o *kitOptions) { o.units = 1 }) // no room in the share
		k.publish(handlertest.Spec{Routes: []handlertest.Route{route("r", never, stored(eventHeader(), in), upper())}})
		if res := k.get("/"); res.Code != http.StatusOK || res.Body.String() != "DATA: A\n\nDATA: B\n\n" {
			t.Errorf("the client got %d %q, want the events as the Policy left them", res.Code, res.Body.String())
		}
		if rec := k.record(); rec.MessagesOut != 2 || rec.Protocol != protoSSE {
			t.Errorf("record = %+v, want 2 messages out", rec)
		}
	})
	t.Run("cached, in a coding", func(t *testing.T) {
		k := newKit(t)
		k.publish(handlertest.Spec{Routes: []handlertest.Route{route("r", never, stored(eventHeader("Content-Encoding", "br"), in), upper())}})
		wantProblem(t, k.get("/"), http.StatusBadGateway, codePlugin)
	})
	t.Run("cached, without room", func(t *testing.T) {
		k := newKit(t)
		k.publish(handlertest.Spec{Routes: []handlertest.Route{route("r", never, stored(eventHeader(), in), upper())}})
		for {
			s, err := stream.Open(stream.Config{Budget: k.budget, MaxChunk: 1})
			if err != nil {
				break
			}
			defer s.Close()
		}
		wantProblem(t, k.get("/"), http.StatusServiceUnavailable, codeBudget)
	})
	t.Run("set by onResponse", func(t *testing.T) {
		k := newKit(t)
		set := handlertest.Policy("t", phase.ClassTransform, v1alpha1.PolicyTypeTransformResponse, filterFunc(func(ctx context.Context, _ phase.Phase, x filter.Exchange) filter.Result {
			if err := x.Message().SetBody(ctx, []byte(in)); err != nil {
				t.Errorf("SetBody: %v", err)
			}
			return filter.Next()
		}), phase.OnResponse)
		k.publish(handlertest.Spec{Routes: []handlertest.Route{route("r", events(eventHeader(), nil, "data: the Upstream's\n\n"), upper(), set)}})
		if res := k.get("/"); res.Body.String() != "DATA: A\n\nDATA: B\n\n" {
			t.Errorf("the client got %q, want the new body through the Policy", res.Body.String())
		}
		if rec := k.record(); rec.MessagesOut != 2 {
			t.Errorf("messages out = %d, want 2", rec.MessagesOut)
		}
		if k.budget.Used() != 0 {
			t.Errorf("%d bytes held after it", k.budget.Used())
		}
	})
	t.Run("generated", func(t *testing.T) {
		k := newKit(t)
		made := handlertest.Policy("gen", phase.ClassAdmission, v1alpha1.PolicyTypeHeaders, filterFunc(func(context.Context, phase.Phase, filter.Exchange) filter.Result {
			return filter.Reply(&filter.Response{Status: http.StatusOK, Header: eventHeader(), Body: []byte(in)})
		}), phase.OnRequestHeaders)
		k.publish(handlertest.Spec{Routes: []handlertest.Route{route("r", never, made, upper())}})
		if res := k.get("/"); res.Body.String() != in {
			t.Errorf("the client got %q, want the generated body as it is: it has no messages", res.Body.String())
		}
	})
}

// TestGeneratedReplyHasNoUpstreamBody checks a response an onResponse Policy
// puts in the place of an Upstream's: without a body of its own it has none,
// and never the Upstream's.
func TestGeneratedReplyHasNoUpstreamBody(t *testing.T) {
	for name, f := range map[string]snapshot.Forwarder{
		"download":     handlertest.Respond("orders", http.StatusOK, http.Header{}, "the Upstream's"),
		"event stream": events(eventHeader(), nil, "data: the Upstream's\n\n"),
	} {
		t.Run(name, func(t *testing.T) {
			k := newKit(t)
			replace := handlertest.Policy("t", phase.ClassTransform, v1alpha1.PolicyTypeHeaders, filterFunc(func(_ context.Context, _ phase.Phase, x filter.Exchange) filter.Result {
				x.ReplaceResponse(&filter.Response{Status: http.StatusAccepted, Header: http.Header{"X-Own": {"1"}}})
				return filter.Next()
			}), phase.OnResponse)
			k.publish(handlertest.Spec{Routes: []handlertest.Route{route("r", f, replace, pass())}})
			res := k.get("/")
			if res.Code != http.StatusAccepted || res.Header().Get("X-Own") != "1" || res.Body.Len() != 0 {
				t.Errorf("response = %d %v %q, want the 202 without a body", res.Code, res.Header(), res.Body.String())
			}
		})
	}
}

// goodbyes are the two reasons a stream has to go away for, as the retirement
// of its snapshot and a Drain give them.
func goodbyes(k *kit, s *snapshot.Snapshot) map[string]func() {
	return map[string]func(){
		codeGrace: func() { k.streams.Retire(&s.Streams) },
		codeDrain: func() { k.streams.Drain(0) },
	}
}

// TestStreamGoesAway checks an open event stream whose snapshot becomes
// closing or whose Node drains: it ends with a retry hint, as nothing failed,
// without waiting for its Upstream's next event, and the bytes of an event the
// client has a part of are never made to look whole.
func TestStreamGoesAway(t *testing.T) {
	tests := []struct {
		name   string
		policy []*snapshot.Policy
		sent   []string
		want   string // what comes before the hint
		tail   string // the blank line behind it, which only fits between events
	}{
		{"copied, before the first event", nil, nil, "", "\n"},
		{"copied, between events", nil, []string{"data: a\n\n"}, "data: a\n\n", "\n"},
		{"copied, inside a line", nil, []string{"data: a\n\ndata: b"}, "data: a\n\ndata: b\n", ""},
		{"copied, inside an event", nil, []string{"data: a\n\ndata: b\n"}, "data: a\n\ndata: b\n", ""},
		{"subscribed, between events", []*snapshot.Policy{pass()}, []string{"data: a\n\n"}, "data: a\n\n", "\n"},
		{"subscribed, behind a comment", []*snapshot.Policy{pass()}, []string{"data: a\n\n", ": x"}, "data: a\n\n: x\n", "\n"},
	}
	for _, tt := range tests {
		for _, why := range []string{codeGrace, codeDrain} {
			t.Run(tt.name+" "+why, func(t *testing.T) {
				k := newKit(t)
				up := newLive()
				s := k.publish(handlertest.Spec{Routes: []handlertest.Route{route("r", up.forward(eventHeader()), tt.policy...)}})
				c := k.live("/")
				c.began()
				for _, p := range tt.sent {
					up.parts <- p
					c.next()
				}
				goodbyes(k, s)[why]()
				body, aborted := c.ends()
				_, after := retryHint(t, body)
				want := tt.want + "retry: " + strconv.FormatInt(after.Milliseconds(), 10) + "\n" + tt.tail
				if aborted || body != want {
					t.Errorf("aborted %t, the client got %q, want %q", aborted, body, want)
				}
				if rec := k.record(); rec.Status != http.StatusOK || rec.Code != "" {
					t.Errorf("record = %d %q, want 200 without a code: nothing failed", rec.Status, rec.Code)
				}
			})
		}
	}
}

// TestStreamGoesAwayWithAMessageInHand checks a message a Policy is at when the
// stream has to go away: the client gets it whole, and then the hint.
func TestStreamGoesAwayWithAMessageInHand(t *testing.T) {
	k := newKit(t)
	up := newLive()
	entered, leave := make(chan struct{}), make(chan struct{})
	s := k.publish(handlertest.Spec{Routes: []handlertest.Route{route("r", up.forward(eventHeader()), onChunk(func(filter.Chunk) filter.Result {
		close(entered)
		<-leave
		return filter.Next()
	}))}})
	c := k.live("/")
	c.began()
	up.parts <- "data: a\n\ndata: b\n\n"
	<-entered
	k.streams.Retire(&s.Streams)
	close(leave)
	body, aborted := c.ends()
	if before, _ := retryHint(t, body); aborted || before != "data: a\n\n" {
		t.Errorf("aborted %t, the client got %q, want the event and the hint", aborted, body)
	}
	if rec := k.record(); rec.Code != "" || rec.MessagesOut != 1 {
		t.Errorf("record = %q with %d messages, want none and 1", rec.Code, rec.MessagesOut)
	}
}

// TestStreamGoesAwayWithoutWords checks a stream in a content coding, to which
// nothing can be added: told to go away it is cut, with the code of why in the
// record, so its client connects again.
func TestStreamGoesAwayWithoutWords(t *testing.T) {
	for _, why := range []string{codeGrace, codeDrain} {
		k := newKit(t)
		up := newLive()
		s := k.publish(handlertest.Spec{Routes: []handlertest.Route{route("r", up.forward(eventHeader("Content-Encoding", "gzip")))}})
		c := k.live("/")
		c.began()
		up.parts <- "\x1f\x8b"
		c.next()
		goodbyes(k, s)[why]()
		if body, aborted := c.ends(); !aborted || body != "\x1f\x8b" {
			t.Errorf("%s: aborted %t, body %q, want the stream cut", why, aborted, body)
		}
		if rec := k.record(); rec.Status != http.StatusOK || rec.Code != why {
			t.Errorf("record = %d %q, want 200 %s", rec.Status, rec.Code, why)
		}
	}
}

// TestStreamGoesAwayBehindItsBody checks a body whose reads nobody can end:
// its stream goes away behind the next bytes.
func TestStreamGoesAwayBehindItsBody(t *testing.T) {
	k := newKit(t)
	up := newLive()
	s := k.publish(handlertest.Spec{Routes: []handlertest.Route{route("r", handlertest.ForwardFunc(func(ctx context.Context, _ *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
		up.ctx = ctx
		return &snapshot.UpstreamResponse{Status: http.StatusOK, Header: eventHeader(), Body: struct{ io.ReadCloser }{up}}, nil
	}))}})
	c := k.live("/")
	c.began()
	k.streams.Retire(&s.Streams)
	up.parts <- "data: a\n\n"
	body, aborted := c.ends()
	if before, _ := retryHint(t, body); aborted || before != "data: a\n\n" {
		t.Errorf("aborted %t, the client got %q, want the event and the hint", aborted, body)
	}
}

// TestCompletionStaysOnDrain checks the event stream of an ai Route: a Drain
// leaves it alone, since it ends by itself, and a snapshot that becomes closing
// does not.
func TestCompletionStaysOnDrain(t *testing.T) {
	k := newKit(t)
	up := newLive()
	rt := route("r", up.forward(eventHeader()))
	rt.Protocol, rt.Body = v1alpha1.UpstreamProtocolAI, snapshot.BodyNeeds{RequestGate: true}
	rt.Decoder = handlertest.DecoderFunc(func(context.Context, filter.Exchange) (any, *filter.Response) { return "decoded", nil })
	s := k.publish(handlertest.Spec{Routes: []handlertest.Route{rt}})
	c := k.live("/")
	c.began()
	k.streams.Drain(0)
	up.parts <- "data: a\n\n"
	if got := c.next(); got != "data: a\n\n" {
		t.Fatalf("the client got %q during the Drain, want the completion to go on", got)
	}
	k.streams.Retire(&s.Streams)
	body, _ := c.ends()
	if before, _ := retryHint(t, body); before != "data: a\n\n" {
		t.Errorf("the client got %q, want the hint once the snapshot retires", body)
	}
}

// TestStreamHardEnd checks the hard end of the ending protocol: the stream is
// cut with its code, and says nothing more.
func TestStreamHardEnd(t *testing.T) {
	for name, ps := range map[string][]*snapshot.Policy{"copied": nil, "subscribed": {pass()}} {
		t.Run(name, func(t *testing.T) {
			k := newKit(t)
			up := newLive()
			k.publish(handlertest.Spec{Routes: []handlertest.Route{route("r", up.forward(eventHeader()), ps...)}})
			c := k.live("/")
			c.began()
			up.parts <- "data: a\n\n"
			c.next()
			k.ended(t.Context())
			if body, aborted := c.ends(); !aborted || body != "data: a\n\n" {
				t.Errorf("aborted %t, the client got %q, want the stream cut behind the event", aborted, body)
			}
			if rec := k.record(); rec.Code != codeDrain {
				t.Errorf("record code = %q, want RZ-RT-016", rec.Code)
			}
		})
	}
}

// TestStreamWriteWindow checks a client that reads nothing for WriteWindow: its
// stream ends without waiting for the Route deadline, and as that of a client
// that left, with no code. One that takes long for every write, but less, keeps
// its stream.
func TestStreamWriteWindow(t *testing.T) {
	for name, ps := range map[string][]*snapshot.Policy{"copied": nil, "subscribed": {pass()}} {
		t.Run(name, func(t *testing.T) {
			k := newKit(t)
			up := newLive()
			k.publish(handlertest.Spec{Routes: []handlertest.Route{at("r", time.Hour, up.forward(eventHeader()), ps...)}})
			c := k.live("/r")
			c.began()
			for range 3 {
				resume := c.stallFrom()
				up.parts <- "data: a\n\n"
				<-c.stalled
				k.clk.Advance(WriteWindow - time.Second)
				resume()
				if got := c.next(); got != "data: a\n\n" {
					t.Fatalf("the client got %q, want the event it took %v for", got, WriteWindow-time.Second)
				}
			}
			c.stallFrom()
			up.parts <- "data: b\n\n"
			<-c.stalled
			k.clk.Advance(WriteWindow)
			body, aborted := c.ends()
			if aborted || body != strings.Repeat("data: a\n\n", 3) {
				t.Errorf("aborted %t, the client got %q, want its stream to end at the write", aborted, body)
			}
			if rec := k.record(); rec.Status != http.StatusOK || rec.Code != "" {
				t.Errorf("record = %d %q, want 200 without a code", rec.Status, rec.Code)
			}
			if k.units.InUse() != 0 || k.budget.Used() != 0 {
				t.Errorf("%d units and %d bytes held after it", k.units.InUse(), k.budget.Used())
			}
		})
	}
}

// asks is a Decoder's value that says whether its request asks for a stream.
type asks bool

func (a asks) Streamed() bool { return bool(a) }

// TestDecoderAsksForStream checks a request whose Decoder reads that its client
// asks for a stream: it is a long-lived operation before the first
// onRequestBody Policy, which a full share keeps it from, and has the Route's
// deadline for streams, its context and its connection both. Any other request
// of the Route stays an ordinary one.
func TestDecoderAsksForStream(t *testing.T) {
	type seen struct {
		longLived int64
		deadline  time.Time
	}
	run := func(t *testing.T, ask bool, units int64) (*kit, *recordingWriter, []string, seen) {
		t.Helper()
		k := newKit(t, func(o *kitOptions) { o.units = units })
		var (
			phases []string
			got    seen
		)
		k.publish(handlertest.Spec{Routes: []handlertest.Route{{
			Name: "r", Protocol: v1alpha1.UpstreamProtocolAI, Timeout: 5 * time.Second, StreamTimeout: time.Hour,
			Body:    snapshot.BodyNeeds{RequestGate: true},
			Decoder: handlertest.DecoderFunc(func(context.Context, filter.Exchange) (any, *filter.Response) { return asks(ask), nil }),
			Forward: handlertest.ForwardFunc(func(_ context.Context, o *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
				got = seen{longLived: k.units.LongLived(), deadline: o.Deadline}
				return textResp(http.StatusOK, "{}"), nil
			}),
			Policies: []*snapshot.Policy{handlertest.Policy("p", phase.ClassAdmission, v1alpha1.PolicyTypeHeaders, phaseLog(&phases, "p"), phase.OnRequestHeaders, phase.OnRequestBody)},
		}}})
		w := newRecordingWriter()
		k.h.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", strings.NewReader("{}")))
		return k, w, phases, got
	}
	t.Run("a stream", func(t *testing.T) {
		k, w, _, got := run(t, true, 2)
		if w.Code != http.StatusOK || got.longLived != 1 || !got.deadline.Equal(epoch().Add(time.Hour)) {
			t.Errorf("status %d, %d long-lived units, deadline %v, want 200, 1 and an hour", w.Code, got.longLived, got.deadline)
		}
		if last := w.writes[len(w.writes)-1]; !last.Equal(epoch().Add(time.Hour + RouteGrace)) {
			t.Errorf("write deadline = %v, want that of the stream's Route deadline", last)
		}
		if k.units.LongLived() != 0 {
			t.Error("the request kept its place in the share")
		}
		if rec := k.record(); rec.Protocol != protoHTTP1 {
			t.Errorf("protocol = %q for an answer that is no event stream, want http1", rec.Protocol)
		}
	})
	t.Run("no stream", func(t *testing.T) {
		_, w, _, got := run(t, false, 1)
		if w.Code != http.StatusOK || got.longLived != 0 || !got.deadline.Equal(epoch().Add(5*time.Second)) {
			t.Errorf("status %d, %d long-lived units, deadline %v, want 200, 0 and 5 s", w.Code, got.longLived, got.deadline)
		}
	})
	t.Run("a full share", func(t *testing.T) {
		k, w, phases, _ := run(t, true, 1)
		if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), codeFull) {
			t.Errorf("response = %d %q, want 503 RZ-RT-005", w.Code, w.Body.String())
		}
		if !slices.Equal(phases, []string{"p onRequestHeaders"}) {
			t.Errorf("Phases ran = %v, want none behind the refusal", phases)
		}
		if k.units.LongLived() != 0 || k.units.InUse() != 0 {
			t.Error("the refused request kept a unit")
		}
	})
}

// TestStrictRequestBody checks the body of a Route that reads it as JSON: 400
// RZ-RT-028 for one that is not, before the first onRequestBody Policy.
func TestStrictRequestBody(t *testing.T) {
	for _, tt := range []struct {
		name, body string
		status     int
	}{
		{"JSON", `{"a":1}`, http.StatusOK},
		{"a duplicate member", `{"a":1,"a":2}`, http.StatusBadRequest},
		{"no JSON", `a=1`, http.StatusBadRequest},
	} {
		t.Run(tt.name, func(t *testing.T) {
			k := newKit(t, func(o *kitOptions) { o.decode = true })
			var phases []string
			k.publish(handlertest.Spec{Routes: []handlertest.Route{{
				Name: "r", Forward: ok(), Body: snapshot.BodyNeeds{RequestGate: true, StrictJSON: true},
				Policies: []*snapshot.Policy{handlertest.Policy("p", phase.ClassTransform, v1alpha1.PolicyTypeHeaders, phaseLog(&phases, "p"), phase.OnRequestBody)},
			}}})
			r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", strings.NewReader(tt.body))
			r.Header.Set("Content-Type", "application/json")
			res := k.do(r)
			if tt.status == http.StatusOK {
				if res.Code != http.StatusOK || len(phases) != 1 {
					t.Errorf("response = %d after %v, want 200", res.Code, phases)
				}
				return
			}
			wantProblem(t, res, tt.status, "RZ-RT-028")
			if len(phases) != 0 {
				t.Errorf("Phases ran = %v, want none", phases)
			}
		})
	}
}

// TestEventStreamTrailers checks the trailer section behind an event stream:
// its client gets the Upstream's once the stream came whole, copied, through
// Policies or gated, and none behind one that a Filter ended.
func TestEventStreamTrailers(t *testing.T) {
	stop := func() *snapshot.Policy {
		return onEventB(func(c filter.Chunk) filter.Result {
			c.End("")
			return filter.Next()
		})
	}
	for _, tt := range []struct {
		name   string
		policy func() *snapshot.Policy
		gate   bool
		want   string
	}{
		{"copied", nil, false, "7"},
		{"subscribed", pass, false, "7"},
		{"gated", pass, true, "7"},
		{"ended by a Filter", stop, false, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			k := newKit(t)
			rt := route("r", answer(func() *snapshot.UpstreamResponse {
				tr := http.Header{"X-Sum": nil}
				return &snapshot.UpstreamResponse{
					Status: http.StatusOK, Header: eventHeader(), Trailer: tr,
					Body: &trailerBody{r: strings.NewReader("data: a\n\ndata: b\n\ndata: c\n\n"), tr: tr, add: http.Header{"X-Sum": {"7"}}},
				}
			}))
			if tt.policy != nil {
				rt.Policies = []*snapshot.Policy{tt.policy()}
			}
			rt.Body = snapshot.BodyNeeds{ResponseGate: tt.gate}
			k.publish(handlertest.Spec{Routes: []handlertest.Route{rt}})
			res := k.get("/")
			if got := res.Result().Trailer.Get("X-Sum"); got != tt.want || res.aborted {
				t.Errorf("trailer X-Sum = %q behind %q (aborted %t), want %q", got, res.Body.String(), res.aborted, tt.want)
			}
		})
	}
}
