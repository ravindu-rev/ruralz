// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai/usage"
	"github.com/ravindu-rev/ruralz/internal/cel/celtest"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/handler/handlertest"
	"github.com/ravindu-rev/ruralz/internal/gateway/rollout"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/redact"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/testkit/wspeer"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestAccessLogWhen checks Gateway.spec.telemetry.accessLog.when over the
// onLog variables: a false result writes no record, a true one writes it,
// and a runtime error writes it and counts
// ruralz_telemetry_access_log_cel_errors_total. response.code is the RZ code
// that the request ended with, also when that came behind the response, and ""
// without one, as for an error of the Upstream.
func TestAccessLogWhen(t *testing.T) {
	refused := handlertest.ForwardFunc(func(context.Context, *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
		return nil, errcode.Wrap(codeUpstreamTimeout, errors.New("deadline"))
	})
	breaks := handlertest.ForwardFunc(func(context.Context, *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
		return &snapshot.UpstreamResponse{Status: http.StatusOK, Header: http.Header{}, Body: &errReader{data: []byte("par"), err: errors.New("connection reset")}}, nil
	})
	tests := []struct {
		name    string
		src     string
		forward snapshot.Forwarder
		records int
		errors  int64
	}{
		{"false", `response.status >= 500`, ok(), 0, 0},
		{"true", `response.status >= 500`, handlertest.Respond("orders", http.StatusBadGateway, http.Header{}, ""), 1, 0},
		{"upstream and duration", `upstream.name == "orders" && duration >= duration("0s")`, ok(), 1, 0},
		{"runtime error", `request.headers["x-missing"] == "a"`, ok(), 1, 1},
		{"a response without a code", `response.code != ""`, ok(), 0, 0},
		{"the code is empty", `response.code == "" && !has(response.code)`, ok(), 1, 0},
		{"an error of the Upstream has no code", `response.code != ""`, handlertest.Respond("orders", http.StatusBadGateway, http.Header{}, ""), 0, 0},
		{"a response of the Node has its code", `response.status == 504 && response.code == "` + codeUpstreamTimeout + `"`, refused, 1, 0},
		{"a response that breaks off", `response.status == 200 && response.code == "` + codeAfterCommit + `"`, breaks, 1, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			k := newKit(t)
			when := celtest.Program(t, expr.Site{Place: expr.PlaceAccessLogWhen}, tt.src)
			k.publish(handlertest.Spec{AccessLogWhen: when, Routes: []handlertest.Route{route("r", tt.forward)}})
			k.get("/")
			if n := len(k.alog.Records()); n != tt.records {
				t.Errorf("records = %d, want %d", n, tt.records)
			}
			if n := k.node.CELErrors.Value(); n != tt.errors {
				t.Errorf("access log CEL errors = %d, want %d", n, tt.errors)
			}
		})
	}
}

// TestAccessLogWhenOfAnEndedRequest checks that accessLog.when judges the answer that
// the client got, not the one it stands for: the 503 of a Drain whose deadline passed
// after the Upstream had answered.
func TestAccessLogWhenOfAnEndedRequest(t *testing.T) {
	const gone = `response.status == 503 && response.code == "` + codeDrain + `" && !("x-from" in response.headers)`
	from := http.Header{"X-From": {"orders"}}
	coded := eventHeader("Content-Encoding", "gzip", "X-From", "orders")
	for _, tt := range []struct {
		name   string
		header http.Header
		ps     []*snapshot.Policy
		when   string
	}{
		{"in the place of a response", from, nil, gone + ` && upstream.name == "orders"`},
		{"in the place of the Node's own answer", coded, []*snapshot.Policy{pass()}, gone},
	} {
		for _, when := range []string{tt.when, `response.status != 503`} {
			t.Run(tt.name+", "+when, func(t *testing.T) {
				k := newKit(t)
				rt := route("r", handlertest.ForwardFunc(func(ctx context.Context, _ *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
					k.ended(ctx)
					return &snapshot.UpstreamResponse{Status: http.StatusOK, Header: tt.header, Body: newTracked("data: a\n\n"), Upstream: "orders"}, nil
				}), tt.ps...)
				rt.Body = snapshot.BodyNeeds{ResponseGate: tt.ps != nil}
				k.publish(handlertest.Spec{AccessLogWhen: celtest.Program(t, expr.Site{Place: expr.PlaceAccessLogWhen}, when), Routes: []handlertest.Route{rt}})
				wantProblem(t, k.get("/"), http.StatusServiceUnavailable, codeDrain)
				want := 0
				if when == tt.when {
					want = 1
				}
				if n := len(k.alog.Records()); n != want {
					t.Errorf("records = %d, want %d", n, want)
				}
				if n := k.node.CELErrors.Value(); n != 0 {
					t.Errorf("access log CEL errors = %d, want 0", n)
				}
			})
		}
	}
}

// TestAccessLogOfSessions covers accessLog.when over WebSocket sessions, in direct mode
// and on a shared connection (docs/architecture/10-observability.md "Access logs"). The
// response.status of a session is that of its 101, whatever ends it, so response.code
// selects the one that fails, and not the one that ends in good order.
func TestAccessLogOfSessions(t *testing.T) {
	const when = "  telemetry:\n    accessLog:\n      when: 'response.status >= 400 || response.code != \"\"'\n"
	for _, tt := range []struct {
		name, upstream string
		shared         bool
	}{
		{name: "direct", upstream: "  protocol: websocket\n  endpoints:\n"},
		{name: "on a shared connection", upstream: sharedChat, shared: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n := talks{edge: when, docs: []string{
				resource("Upstream", "chat", tt.upstream+"    - address: \"chat.example:9000\"\n"),
				resource("Route", "chat", "  match:\n    path:\n      exact: /chat\n  upstreams:\n    - name: chat\n"),
			}}.open(t)

			g := n.join("/chat", "")
			s := n.socket()
			if u := (wspeer.Mux{Peer: s.Peer}); tt.shared {
				open := u.WantOpen()
				g.leaves()
				u.WantClosed(open.Session, 1000, "")
			} else {
				g.Bye(1000, "")
				s.WantGoodbye(1000, "")
				g.ends(1000, "")
			}
			if recs := n.alog.Records(); len(recs) != 0 {
				t.Errorf("records of a session that ends in good order = %+v, want none", recs)
			}

			g = n.join("/chat", "")
			if tt.shared {
				wspeer.Mux{Peer: s.Peer}.WantOpen()
			} else {
				s = n.socket()
			}
			s.Leave()
			g.ends(1011, "")
			if rec := n.record(); rec.Status != 1011 || rec.Code != codeAfterCommit {
				t.Errorf("record of a session whose Upstream vanishes = %d %q, want 1011 %s", rec.Status, rec.Code, codeAfterCommit)
			}
			if v := n.node.CELErrors.Value(); v != 0 {
				t.Errorf("access log CEL errors = %d, want 0", v)
			}
		})
	}
}

// TestAccessLogOfModelCalls checks that a request with an attempt at an
// AIProvider is logged with its usage records whatever accessLog.when selects,
// without evaluating it, and whether or not it is sampled, and that one whose
// calls made no attempt is left to accessLog.when.
func TestAccessLogOfModelCalls(t *testing.T) {
	answered := usage.Record{AIModel: "support-chat", Attempts: []usage.Attempt{{Provider: "openai-prod", Model: "gpt-4.1-mini", Settlement: usage.SettlementReported}}}
	failed := usage.Record{Attempts: []usage.Attempt{{Provider: "openai-prod", Model: "omni-moderation-latest", Settlement: usage.SettlementFailed}}}
	blocked := usage.Record{AIModel: "support-chat", Guardrails: []usage.Guardrail{{Policy: "words", Phase: phase.OnRequestBody, Action: usage.GuardrailBlock}}}
	for _, tt := range []struct {
		name     string
		when     string
		sampling float64
		calls    []usage.Record
		logged   bool
	}{
		{"a call, not selected", `false`, 0, []usage.Record{answered}, true},
		{"a call of a sampled request, not selected", `false`, 1, []usage.Record{answered}, true},
		{"an attempt that failed", `false`, 0, []usage.Record{failed}, true},
		{"a call without an attempt before one with it", `false`, 0, []usage.Record{blocked, answered}, true},
		{"a when that fails", `request.headers["x-missing"] == "a"`, 0, []usage.Record{answered}, true},
		{"no attempt, not selected", `false`, 0, []usage.Record{blocked}, false},
		{"no attempt, selected", `true`, 0, []usage.Record{blocked}, true},
		{"no call, not selected", `false`, 1, nil, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			k := newKit(t)
			fwd := handlertest.ForwardFunc(func(_ context.Context, o *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
				for _, c := range tt.calls {
					o.X.AddUsage(c)
				}
				return &snapshot.UpstreamResponse{Status: http.StatusOK, Header: http.Header{}, Body: newTracked("ok"), Upstream: "llm"}, nil
			})
			when := celtest.Program(t, expr.Site{Place: expr.PlaceAccessLogWhen}, tt.when)
			k.publish(handlertest.Spec{AccessLogWhen: when, TraceSampling: tt.sampling, Routes: []handlertest.Route{route("r", fwd)}})
			k.get("/")
			recs := k.alog.Records()
			if !tt.logged {
				if len(recs) != 0 {
					t.Errorf("records = %+v, want none", recs)
				}
				return
			}
			if len(recs) != 1 || !reflect.DeepEqual(recs[0].AI, tt.calls) || recs[0].Sampled != (tt.sampling == 1) {
				t.Errorf("records = %+v, want one with %+v, sampled as the request", recs, tt.calls)
			}
			if n := k.node.CELErrors.Value(); n != 0 {
				t.Errorf("access log CEL errors = %d, want 0", n)
			}
		})
	}
}

// TestServerSpanOfModelCalls checks that the server span of a sampled request
// names the virtual model it called and the candidates that were tried.
func TestServerSpanOfModelCalls(t *testing.T) {
	call := usage.Record{AIModel: "support-chat", Attempts: []usage.Attempt{
		{Candidate: "primary", Settlement: usage.SettlementFailed}, {Candidate: "backup", Settlement: usage.SettlementReported},
	}}
	for _, tt := range []struct {
		name              string
		sampling          float64
		calls             []usage.Record
		model, candidates string
	}{
		{"a fallback", 1, []usage.Record{call}, "support-chat", "[support-chat/primary support-chat/backup]"},
		{"no model call", 1, nil, "", ""},
		{"a request that is not sampled", 0, []usage.Record{call}, "", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			k := newKit(t)
			fwd := handlertest.ForwardFunc(func(_ context.Context, o *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
				for _, c := range tt.calls {
					o.X.AddUsage(c)
				}
				return &snapshot.UpstreamResponse{Status: http.StatusOK, Header: http.Header{}, Body: newTracked("ok"), Upstream: "llm"}, nil
			})
			k.publish(handlertest.Spec{TraceSampling: tt.sampling, Routes: []handlertest.Route{route("r", fwd)}})
			k.get("/")
			spans := k.tracer.Spans("server")
			if len(spans) != 1 {
				t.Fatalf("%d server spans, want one", len(spans))
			}
			if m, c := spans[0].Attr(catalog.AttrGenAIRequestModel), spans[0].Attr(catalog.AttrAICandidates); m != tt.model || c != tt.candidates {
				t.Errorf("virtual model %q, candidates %q, want %q and %q", m, c, tt.model, tt.candidates)
			}
		})
	}
}

// TestAccessLogWhenOnPreRouting checks that a pre-routing refusal is
// selected by the same accessLog.when.
func TestAccessLogWhenOnPreRouting(t *testing.T) {
	k := newKit(t)
	when := celtest.Program(t, expr.Site{Place: expr.PlaceAccessLogWhen}, `response.status == 404`)
	k.publish(handlertest.Spec{AccessLogWhen: when})
	k.get("/")
	if rec := k.record(); rec.Route != unmatchedRoute || rec.Status != http.StatusNotFound {
		t.Errorf("record = %s %d, want _unmatched 404", rec.Route, rec.Status)
	}
}

// TestAccessLogWhenOfALargeRequest checks that accessLog.when keeps its cost limit over
// a request that was refused for its size, of which it reads more than any other
// expression of the Revision can: passing that limit is a runtime error, which writes
// the record.
func TestAccessLogWhenOfALargeRequest(t *testing.T) {
	// It costs 0.01 units for each byte of the header times each of the text.
	src := `request.headers["x-large"].contains("` + strings.Repeat("z", 450) + `")`
	when, iss := celtest.Compiler(t).NewBuilder(nil, celtest.Caps(nil)).Compile(celtest.At(expr.PlaceAccessLogWhen), src)
	if when == nil {
		t.Fatalf("accessLog.when: %+v", iss)
	}
	for _, tt := range []struct {
		name            string
		size            int
		status          int
		records, errors int64
	}{
		{"within the limit of the Revision", 60 << 10, http.StatusNotFound, 0, 0},
		{"over it", 250 << 10, http.StatusRequestHeaderFieldsTooLarge, 1, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			k := newKit(t)
			k.publish(handlertest.Spec{AccessLogWhen: when})
			r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://api.example/", http.NoBody)
			r.Header.Set("X-Large", strings.Repeat("a", tt.size))
			if w := k.do(r); w.Code != tt.status {
				t.Errorf("status %d, want %d", w.Code, tt.status)
			}
			if n := int64(len(k.alog.Records())); n != tt.records {
				t.Errorf("records = %d, want %d", n, tt.records)
			}
			if n := k.node.CELErrors.Value(); n != tt.errors {
				t.Errorf("access log CEL errors = %d, want %d", n, tt.errors)
			}
		})
	}
}

// TestAccessRecordFields checks the record fields the handler fills: the
// server span context and sampling, the TLS version, the request body
// bytes, the gateway-added and Upstream durations, and an exemplar on the
// Route duration of a sampled request.
func TestAccessRecordFields(t *testing.T) {
	k := newKit(t)
	fwd := handlertest.ForwardFunc(func(_ context.Context, o *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
		rd, err := o.Body.Open()
		if err != nil {
			return nil, err
		}
		var b bytes.Buffer
		_, _ = b.ReadFrom(rd)
		_ = rd.Close()
		o.Excluder.Enter(k.clk.Now())
		k.clk.Advance(30 * time.Millisecond)
		o.Excluder.Leave(k.clk.Now())
		k.clk.Advance(5 * time.Millisecond)
		return &snapshot.UpstreamResponse{Status: http.StatusOK, Header: http.Header{"Content-Length": {"2"}}, Body: newTracked("ok"), Upstream: "orders"}, nil
	})
	k.publish(handlertest.Spec{Routes: []handlertest.Route{route("r", fwd)}})
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "https://api.example/r", strings.NewReader("hello"))
	r.TLS = &tls.ConnectionState{Version: tls.VersionTLS13}
	trace := "0af7651916cd43dd8448eb211c80319c"
	r.Header.Set("Traceparent", "00-"+trace+"-b7ad6b7169203331-01")
	k.do(r)
	rec := k.record()
	if hex.EncodeToString(rec.TraceID[:]) != trace || !rec.Sampled || rec.SpanID == ([8]byte{}) {
		t.Errorf("record trace = %x sampled %t span %x, want the remote trace, sampled, with the server span", rec.TraceID, rec.Sampled, rec.SpanID)
	}
	if rec.TLSVersion != "1.3" || rec.RequestBytes != 5 || rec.ResponseBytes != 2 {
		t.Errorf("record = tls %q request %d response %d bytes, want 1.3, 5 and 2", rec.TLSVersion, rec.RequestBytes, rec.ResponseBytes)
	}
	if rec.UpstreamDuration != 30*time.Millisecond || rec.GatewayDuration != 5*time.Millisecond || rec.Duration != 35*time.Millisecond {
		t.Errorf("durations = upstream %v gateway %v total %v, want 30ms, 5ms and 35ms", rec.UpstreamDuration, rec.GatewayDuration, rec.Duration)
	}
	if ex := k.plan.RouteHandles("r").Duration.Exemplars(); len(ex) != 1 || hex.EncodeToString(ex[0].TraceID[:]) != trace {
		t.Errorf("exemplars = %+v, want one with the request's trace", ex)
	}
	if v := k.plan.ListenerHandles(handlertest.ListenerName).RequestBody.Values(); !slices.Equal(v, []uint64{5}) {
		t.Errorf("request body sizes = %v, want [5]", v)
	}
}

// TestStateStoreTime checks the time of a request whose Policy waits for the
// State Store: it is the record's state_store_duration, and neither
// gateway-added nor Upstream I/O (docs/architecture/10-observability.md
// "Gateway-added time"). The next request starts from none.
func TestStateStoreTime(t *testing.T) {
	k := newKit(t)
	trip := 7 * time.Millisecond
	limit := handlertest.Policy("limit", phase.ClassAdmission, v1alpha1.PolicyTypeRateLimit, filterFunc(func(_ context.Context, _ phase.Phase, x filter.Exchange) filter.Result {
		if trip > 0 {
			b := x.StateBudget()
			b.Begin(k.clk.Now())
			k.clk.Advance(trip)
			b.Spend(trip)
		}
		k.clk.Advance(time.Millisecond)
		return filter.Next()
	}), phase.OnRequestHeaders)
	rt := route("r", handlertest.ForwardFunc(func(_ context.Context, o *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
		o.Excluder.Enter(k.clk.Now())
		k.clk.Advance(30 * time.Millisecond)
		o.Excluder.Leave(k.clk.Now())
		return &snapshot.UpstreamResponse{Status: http.StatusOK, Header: http.Header{"Content-Length": {"2"}}, Body: newTracked("ok"), Upstream: "orders"}, nil
	}))
	rt.Policies = []*snapshot.Policy{limit}
	k.publish(handlertest.Spec{Routes: []handlertest.Route{rt}})
	for i, want := range []time.Duration{trip, 0} {
		trip = want
		k.get("/r")
		recs := k.alog.Records()
		rec := recs[len(recs)-1]
		if len(recs) != i+1 || rec.StateStoreDuration != want || rec.UpstreamDuration != 30*time.Millisecond ||
			rec.GatewayDuration != time.Millisecond || rec.Duration != want+31*time.Millisecond {
			t.Errorf("request %d: State Store %v, Upstream %v, gateway %v of %v, want %v, 30ms and 1ms", i, rec.StateStoreDuration, rec.UpstreamDuration, rec.GatewayDuration, rec.Duration, want)
		}
	}
}

// TestServerSpan checks the server span: its attributes at start, the
// matched Route, the Revision, and the status and code at its end.
func TestServerSpan(t *testing.T) {
	k := newKit(t)
	snap := k.publish(handlertest.Spec{Routes: []handlertest.Route{route("r", handlertest.ForwardFunc(func(context.Context, *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
		return nil, errUpstream("RZ-UP-005")
	}))}})
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://api.example/v1?q=1", nil)
	r.Header.Set("User-Agent", "probe/1")
	k.do(r)
	spans := k.tracer.Spans("server")
	if len(spans) != 1 {
		t.Fatalf("server spans = %d, want 1", len(spans))
	}
	s := spans[0]
	if s.Name != http.MethodGet || s.Server.Listener != handlertest.ListenerName || s.Server.Path != "/v1" || s.Server.UserAgent != "probe/1" || s.Server.Protocol != protoHTTP1 || s.Server.Scheme != "http" || s.Server.Port != 8080 {
		t.Errorf("server span = %s %+v", s.Name, s.Server)
	}
	if s.Attr(catalog.AttrRoute) != "r" || s.Attr(catalog.AttrRevision) != snap.Revision.Digest.Short() {
		t.Errorf("span attributes = %v, want route r and the Revision", s.Attrs)
	}
	if ended, status, code := s.Done(); !ended || status != http.StatusServiceUnavailable || code != "RZ-UP-005" {
		t.Errorf("span end = %t %d %s, want 503 RZ-UP-005", ended, status, code)
	}
}

// reachForwarder is a Forwarder that marks Outbound.Reached when reach is
// set, then fails with code.
func reachForwarder(reach bool, code string) snapshot.Forwarder {
	return handlertest.ForwardFunc(func(_ context.Context, o *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
		if reach {
			o.Reached.Store(true)
		}
		return nil, errUpstream(code)
	})
}

// TestUpstreamReached checks Final.UpstreamReached: true once an attempt
// reached an Upstream, false when none did, also on a pooled state that
// served a reaching request before.
func TestUpstreamReached(t *testing.T) {
	k := newKit(t)
	var mu sync.Mutex
	var finals []filter.Final
	logger := &finisher{f: func(x filter.Exchange) {
		mu.Lock()
		defer mu.Unlock()
		finals = append(finals, x.Final())
	}}
	var reach atomic.Bool
	fwd := handlertest.ForwardFunc(func(ctx context.Context, o *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
		return reachForwarder(reach.Load(), "RZ-UP-004").Forward(ctx, o)
	})
	k.publish(handlertest.Spec{Routes: []handlertest.Route{route("r", fwd,
		handlertest.Policy("quota", phase.ClassAdmission, v1alpha1.PolicyTypeQuota, logger, phase.OnRequestHeaders, phase.OnLog))}})
	reach.Store(true)
	k.get("/")
	reach.Store(false)
	k.get("/")
	mu.Lock()
	defer mu.Unlock()
	if len(finals) != 2 || !finals[0].UpstreamReached || finals[1].UpstreamReached {
		t.Fatalf("finals = %+v, want reached then not", finals)
	}
	if finals[0].Refunds() || !finals[1].Refunds() {
		t.Errorf("refunds = %t, %t; want a reached failure charged and an unreached one refunded", finals[0].Refunds(), finals[1].Refunds())
	}
}

// tapWriter is a goroutine-safe ResponseWriter for a /tap subscription.
type tapWriter struct {
	mu      sync.Mutex
	hdr     http.Header
	buf     bytes.Buffer
	started chan struct{}
	lines   chan struct{}
	once    sync.Once
}

func (w *tapWriter) Header() http.Header { return w.hdr }
func (w *tapWriter) WriteHeader(int)     { w.once.Do(func() { close(w.started) }) }
func (w *tapWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	w.buf.Write(p)
	w.mu.Unlock()
	select {
	case w.lines <- struct{}{}:
	default:
	}
	return len(p), nil
}
func (*tapWriter) SetWriteDeadline(time.Time) error { return nil }
func (*tapWriter) FlushError() error                { return nil }

func (w *tapWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

// subscribe opens a /tap subscription on the kit's hub until the test
// ends.
func subscribe(t *testing.T, k *kit) *tapWriter {
	t.Helper()
	w := &tapWriter{hdr: http.Header{}, started: make(chan struct{}), lines: make(chan struct{}, 16)}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		k.tap.ServeHTTP(w, httptest.NewRequestWithContext(ctx, http.MethodGet, "/tap", nil))
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	<-w.started
	return w
}

// TestTapRedactsCredentials checks the /tap event of a finished exchange:
// published while a subscriber listens, with the Route, status and
// Upstream, and the values of the fixed credential headers and of every
// auth.api-key config.header of the Revision redacted.
func TestTapRedactsCredentials(t *testing.T) {
	k := newKit(t)
	// No sensitive word in the name: only the Revision's set redacts it.
	header := "X-Shop-Credential"
	keys := &hub.Resource{
		ID:     hub.ID{Kind: v1alpha1.KindPolicy, Name: "keys"},
		Object: &v1alpha1.Policy{Metadata: v1alpha1.ObjectMeta{Name: "keys"}, Spec: v1alpha1.PolicySpec{Type: v1alpha1.PolicyTypeAuthAPIKey}},
		Config: &v1alpha1.AuthAPIKeyConfig{Header: &header},
	}
	k.publish(handlertest.Spec{Validated: &hub.Validated{Bundle: hub.NewBundle([]*hub.Resource{keys})}, Routes: []handlertest.Route{route("r", ok())}})
	w := subscribe(t, k)
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://api.example/r", nil)
	r.Header.Set(header, "shop-secret")
	r.Header.Set("Authorization", "Bearer token-secret")
	r.Header.Set("X-Plain", "visible")
	k.do(r)
	<-w.lines
	line := w.String()
	for _, want := range []string{`"route":"r"`, `"status":200`, `"upstream":"orders"`, `"x-plain":["visible"]`, `"x-shop-credential":["` + redact.Marker + `"]`, `"authorization":["` + redact.Marker + `"]`} {
		if !strings.Contains(line, want) {
			t.Errorf("tap line %s lacks %s", line, want)
		}
	}
	if strings.Contains(line, "secret") {
		t.Errorf("tap line %s shows a credential", line)
	}
}

// TestCredentialSet checks the /tap credential set of a Revision: the
// fixed credential headers, and each auth.api-key config.header, the
// default x-api-key when unset.
func TestCredentialSet(t *testing.T) {
	custom := "X-Shop-Credential"
	policy := func(name string, cfg *v1alpha1.AuthAPIKeyConfig) *hub.Resource {
		return &hub.Resource{
			ID:     hub.ID{Kind: v1alpha1.KindPolicy, Name: name},
			Object: &v1alpha1.Policy{Metadata: v1alpha1.ObjectMeta{Name: name}, Spec: v1alpha1.PolicySpec{Type: v1alpha1.PolicyTypeAuthAPIKey}},
			Config: cfg,
		}
	}
	set := credentialSet(&hub.Validated{Bundle: hub.NewBundle([]*hub.Resource{policy("a", &v1alpha1.AuthAPIKeyConfig{Header: &custom}), policy("b", &v1alpha1.AuthAPIKeyConfig{})})})
	for name, want := range map[string]bool{"x-shop-credential": true, "X-Api-Key": true, "Authorization": true, "Cookie": true, "X-Plain": false} {
		if got := set.Credential(name); got != want {
			t.Errorf("Credential(%q) = %t, want %t", name, got, want)
		}
	}
	if d := credentialSet(nil); !d.Credential("Authorization") || d.Credential("X-Shop-Credential") {
		t.Error("credentialSet(nil) is not the default set")
	}
}

// TestNoTapWithoutSubscribers checks that no event is built while nobody
// subscribes, and that the hub sees the subscriber count go back to zero.
func TestNoTapWithoutSubscribers(t *testing.T) {
	k := newKit(t)
	k.publish(handlertest.Spec{Routes: []handlertest.Route{route("r", ok())}})
	k.get("/")
	if k.tap.Active() || k.tap.Subscribers() != 0 {
		t.Errorf("hub active %t with %d subscribers, want none", k.tap.Active(), k.tap.Subscribers())
	}
}

// TestRolloutCounts checks what a snapshot's Rollout counts, once per
// finished request: every answer, its 5xx statuses and the Policy
// rejections, the 500 of a recovered fault included, and nothing for a
// client that left before any answer.
func TestRolloutCounts(t *testing.T) {
	deny := func(status int) *snapshot.Policy {
		return handlertest.Policy("jwt", phase.ClassAuth, v1alpha1.PolicyTypeAuthJWT, filterFunc(func(context.Context, phase.Phase, filter.Exchange) filter.Result {
			return filter.Deny(status, "RZ-AUTH-001", nil)
		}), phase.OnRequestHeaders)
	}
	answered := func(status int) snapshot.Forwarder {
		return handlertest.Respond("orders", status, http.Header{}, "")
	}
	for _, tt := range []struct {
		name  string
		route handlertest.Route
		gone  bool
		want  rollout.Counts
	}{
		{name: "an answer", route: route("r", ok()), want: rollout.Counts{Requests: 1}},
		{name: "an Upstream's 5xx", route: route("r", answered(http.StatusBadGateway)), want: rollout.Counts{Requests: 1, ServerErrors: 1}},
		{name: "an Upstream's 4xx is no rejection", route: route("r", answered(http.StatusForbidden)), want: rollout.Counts{Requests: 1}},
		{name: "a Policy rejection", route: route("r", ok(), deny(http.StatusUnauthorized)), want: rollout.Counts{Requests: 1, Rejections: 1}},
		{name: "no Route", route: handlertest.Route{Name: "r", Forward: ok(), Match: &v1alpha1.RouteMatch{Hosts: []string{"other.example"}}}, want: rollout.Counts{Requests: 1}},
		{name: "a fault", route: route("r", handlertest.ForwardFunc(func(context.Context, *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
			panic("boom")
		})), want: rollout.Counts{Requests: 1, ServerErrors: 1}},
		{name: "a client that left", gone: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			k := newKit(t)
			tr := rollout.New(1)
			h := tr.Handle("rollout")
			tr.Activate(h)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tt.gone {
				tt.route = route("r", handlertest.ForwardFunc(func(c context.Context, _ *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
					cancel()
					<-c.Done()
					return nil, errcode.Wrap("RZ-UP-003", c.Err())
				}))
			}
			k.publish(handlertest.Spec{Rollout: h, Routes: []handlertest.Route{tt.route}})
			k.do(httptest.NewRequestWithContext(ctx, http.MethodGet, "/", nil))
			if got := tr.Counts()["rollout"]; got != tt.want {
				t.Errorf("counts %+v, want %+v", got, tt.want)
			}
		})
	}
}
