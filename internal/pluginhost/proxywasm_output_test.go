// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package pluginhost

import (
	"context"
	"encoding/binary"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/phase"
	ht "github.com/ravindu-rev/ruralz/internal/pluginhost/pluginhosttest"
	"github.com/ravindu-rev/ruralz/internal/pluginhost/proxywasm"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// writes returns the instructions by which g writes parts to the output fd in one write.
func writes(g *ht.Filter, fd int, parts ...string) []byte {
	var iovs []byte
	at := map[string]uint32{}
	for _, s := range parts {
		if _, ok := at[s]; !ok {
			at[s] = g.Text(s)
		}
		iovs = binary.LittleEndian.AppendUint32(binary.LittleEndian.AppendUint32(iovs, at[s]), uint32(len(s))) //nolint:gosec // G115: test strings are short.
	}
	return g.Drop("wasi.fd_write", fd, g.Text(string(iovs)), len(parts), g.Cell())
}

// logged returns the value of the attribute key in line, a line of the text log, and
// false without it.
func logged(t *testing.T, line, key string) (string, bool) {
	t.Helper()
	_, v, ok := strings.Cut(strings.TrimSuffix(line, "\n"), " "+key+"=")
	if !ok {
		return "", false
	}
	if quoted, err := strconv.QuotedPrefix(v); err == nil {
		if v, err = strconv.Unquote(quoted); err != nil {
			t.Fatalf("the log line %s: %v", line, err)
		}
		return v, true
	}
	v, _, _ = strings.Cut(v, " ")
	return v, true
}

// requestLines returns the guest log lines in the log of h: the trace ID of the request
// that a line is for, "-" without one, its level and its text.
func requestLines(t *testing.T, h *harness) []string {
	t.Helper()
	var out []string
	for line := range strings.Lines(h.logs.String()) {
		if msg, _ := logged(t, line, "msg"); msg != "plugin log" {
			continue
		}
		id, ok := logged(t, line, catalog.KeyTraceID)
		if !ok {
			id = "-"
		}
		level, _ := logged(t, line, "level")
		text, _ := logged(t, line, catalog.KeyGuestText)
		out = append(out, id+" "+level+" "+text)
	}
	return out
}

// guestLines is requestLines without the requests.
func guestLines(t *testing.T, h *harness) []string {
	t.Helper()
	out := requestLines(t, h)
	for i, line := range out {
		_, out[i], _ = strings.Cut(line, " ")
	}
	return out
}

// watchedLog is a log that shows f every record before it is written.
type watchedLog struct {
	slog.Handler
	f func(ctx context.Context, msg string, attrs map[string]string)
}

// newWatchedHarness is newHarness with a log that shows f every record.
func newWatchedHarness(t *testing.T, f func(ctx context.Context, msg string, attrs map[string]string)) *harness {
	t.Helper()
	return newHarnessWith(t, func(o *Options) { o.Logger = slog.New(watchedLog{o.Logger.Handler(), f}) })
}

func (w watchedLog) Handle(ctx context.Context, r slog.Record) error {
	attrs := map[string]string{}
	r.Attrs(func(a slog.Attr) bool { attrs[a.Key] = a.Value.String(); return true })
	w.f(ctx, r.Message, attrs)
	return w.Handler.Handle(ctx, r)
}

func (w watchedLog) WithAttrs(as []slog.Attr) slog.Handler {
	return watchedLog{w.Handler.WithAttrs(as), w.f}
}

func (w watchedLog) WithGroup(name string) slog.Handler {
	return watchedLog{w.Handler.WithGroup(name), w.f}
}

// lineCounts are the guest log lines written, truncated and dropped.
type lineCounts = [emit.NumGuestLogResults]int

// TestFilterOutput: the text that a filter writes to its standard output and its standard
// error gives a guest log line per line, however many writes a line comes in, as the
// runtime of Go writes what a panic says. The end of a call ends a line, a trap as well;
// an empty line is none. Of one write the log takes no more than of a call, and a line
// that this cuts ends there.
func TestFilterOutput(t *testing.T) {
	long := strings.Repeat("x", logMessageBytes)
	half := long[:logMessageBytes/2]
	for _, tc := range []struct {
		name string
		body func(g *ht.Filter) [][]byte
		// code is that of a filter that fails behind its text.
		code string
		want []string
		logs lineCounts
	}{
		{
			name: "two lines in one write",
			body: func(g *ht.Filter) [][]byte { return [][]byte{writes(g, 1, "one\ntwo words\n")} },
			want: []string{"INFO one", "INFO two words"}, logs: lineCounts{2, 0, 0},
		},
		{
			name: "a line in several writes",
			body: func(g *ht.Filter) [][]byte {
				return [][]byte{writes(g, 2, "pan"), writes(g, 2, "ic: ", "7"), writes(g, 2, "\n\ngorou"), writes(g, 2, "tine 1\n")}
			},
			want: []string{"ERROR panic: 7", "ERROR goroutine 1"}, logs: lineCounts{2, 0, 0},
		},
		{
			name: "both outputs at a time",
			body: func(g *ht.Filter) [][]byte {
				return [][]byte{writes(g, 1, "out"), writes(g, 2, "error\n"), writes(g, 1, "put\n")}
			},
			want: []string{"ERROR error", "INFO output"}, logs: lineCounts{2, 0, 0},
		},
		{
			name: "no end of a line",
			body: func(g *ht.Filter) [][]byte { return [][]byte{writes(g, 2, "last"), writes(g, 1, "first")} },
			want: []string{"INFO first", "ERROR last"}, logs: lineCounts{2, 0, 0},
		},
		{
			name: "a trap", code: CodeTrap,
			body: func(g *ht.Filter) [][]byte { return [][]byte{writes(g, 2, "fatal"), ht.Op(ht.OpUnreachable)} },
			want: []string{"ERROR fatal"}, logs: lineCounts{1, 0, 0},
		},
		{
			name: "a long line",
			body: func(g *ht.Filter) [][]byte { return [][]byte{writes(g, 1, long), writes(g, 1, "y", "z\nnext\n")} },
			want: []string{"INFO " + long, "INFO next"}, logs: lineCounts{1, 1, 0},
		},
		{
			name: "more than a call logs",
			body: func(g *ht.Filter) [][]byte { return [][]byte{writes(g, 1, long, long, long, long, "\nlost")} },
			want: []string{"INFO " + long}, logs: lineCounts{0, 1, 1},
		},
		{
			name: "a line that a long write cuts",
			body: func(g *ht.Filter) [][]byte {
				return [][]byte{writes(g, 1, long, long, long, half, "\n", long), writes(g, 1, "next\n")}
			},
			want: []string{"INFO " + long, "INFO " + half[1:], "INFO next"}, logs: lineCounts{1, 2, 1},
		},
		{
			name: "empty lines",
			body: func(g *ht.Filter) [][]byte { return [][]byte{writes(g, 1, "\n\none\n\n\ntwo\n\n")} },
			want: []string{"INFO one", "INFO two"}, logs: lineCounts{2, 0, 0},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			g := ht.NewFilter(newest, "wasi.fd_write")
			g.On(onHeaders, nil, append(tc.body(g), ht.I32Const(0))...)
			g.All()
			f := h.filter(filterPlugin(g, v1alpha1.PhaseOnRequestHeaders), buildOpts{})
			if tc.code == "" {
				pass(t, f, phase.OnRequestHeaders, posted(nil, ""))
			} else {
				refusedWith(t, f, phase.OnRequestHeaders, posted(nil, ""), tc.code)
			}
			if got := guestLines(t, h); !slices.Equal(got, tc.want) {
				t.Errorf("the guest log has %q, want %q", got, tc.want)
			}
			if got := h.rec("pol").logs; got != tc.logs {
				t.Errorf("lines written, truncated and dropped = %v, want %v", got, tc.logs)
			}
		})
	}
	t.Run("the start", func(t *testing.T) {
		h := newHarness(t)
		g := ht.NewFilter(newest, "wasi.fd_write")
		g.On("proxy_on_configure", nil, writes(g, 2, "no ", "rules"), ht.I32Const(0))
		g.On(onHeaders, nil, ht.I32Const(0))
		_, err := h.buildFilter(filterPlugin(g, v1alpha1.PhaseOnRequestHeaders), buildOpts{})
		wantCode(t, err, CodeConfigRejected)
		if got, want := guestLines(t, h), []string{"ERROR no rules"}; !slices.Equal(got, want) {
			t.Errorf("the guest log has %q, want %q", got, want)
		}
	})
}

// TestFilterOutputOfARequest: a line of output is for the context that the filter acted
// on when it began the line, whoever makes another one the effective context before the
// line ends. So it has the trace ID of that request and none of its credentials. What the
// filter writes while it acts on another context has none of the request of its call
// either.
func TestFilterOutputOfARequest(t *testing.T) {
	const (
		root, idle, a, b = rootContext, 2, 3, 4
		ofA, ofB         = "Bearer token-of-a", "Bearer token-of-b"
	)
	// step has the filter act on the context on and write text to fd.
	type step struct {
		on, fd int
		text   string
	}
	for _, tc := range []struct {
		name string
		// tick is what the filter does in its timer while the requests a and b wait for
		// it, and call what it does in the callback of b while a waits. The request idle
		// does not wait.
		tick, call []step
		want       []string
	}{
		{
			name: "another request",
			tick: []step{{a, 2, ofA}, {b, 2, "\n" + ofB}},
			want: []string{"a ERROR [REDACTED]", "b ERROR [REDACTED]"},
		},
		{
			name: "both outputs",
			tick: []step{{a, 1, ofA}, {a, 2, ofA}, {b, 1, "\n"}, {b, 2, "\n"}},
			want: []string{"a INFO [REDACTED]", "a ERROR [REDACTED]"},
		},
		{
			name: "the root context",
			tick: []step{{a, 1, ofA}, {root, 1, "\nfor none"}},
			want: []string{"a INFO [REDACTED]", "- INFO for none"},
		},
		{
			name: "from the root context",
			tick: []step{{root, 1, "for none"}, {a, 1, "\n" + ofA}},
			want: []string{"- INFO for none", "a INFO [REDACTED]"},
		},
		{
			name: "the end of the call",
			tick: []step{{a, 1, ofA}},
			want: []string{"a INFO [REDACTED]"},
		},
		{
			name: "the same request again",
			tick: []step{{a, 1, "Bearer "}, {a, 1, "token-of-a\n"}},
			want: []string{"a INFO [REDACTED]"},
		},
		{
			name: "a context that there is none of",
			tick: []step{{a, 1, "Bearer "}, {99, 1, "token-of-a\n"}},
			want: []string{"a INFO [REDACTED]"},
		},
		{
			name: "from the request of the call",
			call: []step{{b, 1, ofB}, {a, 1, "\n" + ofA + "\n"}},
			want: []string{"b INFO [REDACTED]", "a INFO [REDACTED]"},
		},
		{
			name: "back to the request of the call",
			call: []step{{a, 1, ofA}, {b, 1, "\n" + ofB + "\n"}},
			want: []string{"a INFO [REDACTED]", "b INFO [REDACTED]"},
		},
		{
			name: "a request that does not wait",
			call: []step{{idle, 1, "for the idle one"}, {b, 1, "\nfor b"}},
			want: []string{"- INFO for the idle one", "b INFO for b"},
		},
		{
			name: "the credentials of the request of the call",
			call: []step{{a, 1, ofB}, {idle, 1, ofB}, {root, 1, ofB}},
			want: []string{"a INFO [REDACTED]", "- INFO [REDACTED]", "- INFO [REDACTED]"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			g := ht.NewFilter(newest, fnTick, fnEffective, "wasi.fd_write")
			code := func(steps []step) (out []byte) {
				for _, s := range steps {
					out = append(append(out, g.Drop(fnEffective, s.on)...), writes(g, s.fd, s.text)...)
				}
				return out
			}
			g.On("proxy_on_configure", nil, g.Drop(fnTick, 100), ht.I32Const(1))
			g.On(onHeaders, nil,
				ht.LocalGet(0), ht.I32Const(b), ht.Op(ht.OpI32Eq), ht.If(ht.BlockEmpty), code(tc.call), ht.End(),
				ht.LocalGet(0), ht.I32Const(idle), ht.Op(ht.OpI32Ne)) // All but the idle one pause.
			g.On("proxy_on_tick", nil, code(tc.tick))
			p := routePlugin(g, 1)
			p.caps = everyCapability(v1alpha1.CapabilityCredentialsRead)
			f := h.filter(p, buildOpts{})
			begun(t, f)
			var waits []<-chan filter.Result
			for _, r := range []struct{ id, credential string }{{"a", ofA}, {"b", ofB}} {
				x := posted(http.Header{"Authorization": {r.credential}}, "")
				x.ID = r.id
				waits = append(waits, h.pausing(t.Context(), f, phase.OnRequestHeaders, x))
			}
			if tc.tick != nil {
				h.armed(tickMinimum, 1)
				h.clk.Advance(tickMinimum)
				h.armed(tickMinimum, 1) // The tick is over.
			}
			_ = f.Close()
			for _, done := range waits {
				wantOutcome(t, "a request that waited", done, filter.CannotDecide, CodeNoInstance)
			}
			if got := requestLines(t, h); !slices.Equal(got, tc.want) {
				t.Errorf("the guest log has\n  %q\nwant\n  %q", got, tc.want)
			}
		})
	}
}

// TestFilterOutputOfTheLastCallbacks: an instance that ends has its last callbacks for
// several contexts in one call, and a line never goes on from one of them to the next,
// whatever context the filter acts on meanwhile.
func TestFilterOutputOfTheLastCallbacks(t *testing.T) {
	for _, tc := range []struct {
		name string
		// on is the context that the filter acts on in every callback, 0 for that of the
		// callback.
		on int
	}{
		{"each for its own", 0},
		{"each for the root context", rootContext},
		{"each for the second request", 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			g := ht.NewFilter(newest, fnEffective, "wasi.fd_write")
			var act []byte
			if tc.on > 0 {
				act = g.Drop(fnEffective, tc.on)
			}
			g.On("proxy_on_delete", nil, act, writes(g, 1, "bye"))
			f := h.fullPool(g, 1)
			x, y := begun(t, f), begun(t, f)
			end := occupy(t, f, home(x))
			f.Finish(t.Context(), x)
			f.Finish(t.Context(), y)
			_ = f.Close()
			end()
			if got, want := requestLines(t, h), []string{"- INFO bye", "- INFO bye", "- INFO bye"}; !slices.Equal(got, want) {
				t.Errorf("the guest log has %q, want a line for each context", got)
			}
		})
	}
}

// TestFilterOutputBeforeTheRequestGoesOn: a line that the filter has begun for a request
// that waits is in the log before that request can go on, as it takes the headers of the
// request to write it.
func TestFilterOutputBeforeTheRequestGoesOn(t *testing.T) {
	for _, tc := range []struct {
		name string
		then func(g *ht.Filter) []byte
		// code is what the request gets in the end.
		code string
	}{
		{"another context", func(g *ht.Filter) []byte { return g.Drop(fnEffective, rootContext) }, CodeNoInstance},
		{"the end of the call", func(*ht.Filter) []byte { return nil }, CodeNoInstance},
		{"a trap", func(*ht.Filter) []byte { return ht.Op(ht.OpUnreachable) }, CodeTrap},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var pc *pwContext
			lines := 0
			h := newWatchedHarness(t, func(_ context.Context, msg string, _ map[string]string) {
				if msg != "plugin log" {
					return
				}
				lines++
				if pc.mu.TryLock() {
					pc.mu.Unlock()
					t.Error("the request can go on while the log takes its line")
				}
			})
			f := h.fullPool(timed(func(g *ht.Filter) []byte { return ht.Code(writes(g, 1, "for the request"), tc.then(g)) }, "wasi.fd_write"), 1)
			done := h.pausing(t.Context(), f, phase.OnRequestHeaders, posted(nil, ""))
			pc = sole(t, f).contexts[2]
			h.armed(tickMinimum, 1)
			h.clk.Advance(tickMinimum)
			if tc.code == CodeNoInstance {
				h.armed(tickMinimum, 1) // The tick is over.
				_ = f.Close()
			}
			wantOutcome(t, "the request", done, filter.CannotDecide, tc.code)
			if lines != 1 {
				t.Errorf("the guest log has %d lines, want 1", lines)
			}
		})
	}
}

// requestKey is the context key under which the tests keep the name of a request.
type requestKey struct{}

// TestFilterLogContext: what is logged for a filter is in the context of a request, by
// which it has the trace of that, only while the filter acts on the request for which it
// is called. It is in none while the filter acts for another request or for the root
// context, in its timer, whichever request had the filter start that, and in its last
// callbacks, although the end of a request brings them on.
func TestFilterLogContext(t *testing.T) {
	type entry struct{ text, request string }
	watched := func(t *testing.T, hook func(text string)) (*harness, func() []entry) {
		log := make(chan entry, 32)
		h := newWatchedHarness(t, func(ctx context.Context, msg string, attrs map[string]string) {
			text, name := attrs[catalog.KeyGuestText], "-"
			if msg != "plugin log" {
				text = msg
			}
			if v, ok := ctx.Value(requestKey{}).(string); ok {
				name = v
			}
			log <- entry{text, name}
			hook(text)
		})
		return h, func() (out []entry) {
			for len(log) > 0 {
				out = append(out, <-log)
			}
			return out
		}
	}
	of := func(t *testing.T, name string) context.Context {
		return context.WithValue(t.Context(), requestKey{}, name)
	}
	says := func(g *ht.Filter, text string) []byte { return g.Drop(fnLog, proxywasm.LevelInfo, text) }
	check := func(t *testing.T, got []entry, want ...entry) {
		t.Helper()
		if !slices.Equal(got, want) {
			t.Errorf("the log has\n  %q\nwant\n  %q", got, want)
		}
	}

	t.Run("calls and the timer", func(t *testing.T) {
		h, entries := watched(t, func(string) {})
		g := ht.NewFilter(newest, fnTick, fnEffective, fnLog)
		second := []byte{}
		for _, s := range []struct {
			on   int
			text string
		}{{3, "b in its call"}, {2, "a in the call of b"}, {rootContext, "none in the call of b"}, {3, "b again"}} {
			second = append(append(second, g.Drop(fnEffective, s.on)...), says(g, s.text)...)
		}
		g.On(onHeaders, nil,
			ht.LocalGet(0), ht.I32Const(2), ht.Op(ht.OpI32Eq), ht.If(ht.BlockEmpty),
			g.Drop(fnTick, 100), says(g, "a in its call"), ht.Op(ht.OpElse), second, ht.End(),
			ht.LocalGet(0), ht.I32Const(2), ht.Op(ht.OpI32Eq)) // The first request waits.
		g.On("proxy_on_tick", nil, says(g, "the timer"), g.Drop(fnEffective, 2), says(g, "a in the timer"), ht.Op(ht.OpUnreachable))
		f := h.fullPool(g, 1)
		done := h.pausing(of(t, "a"), f, phase.OnRequestHeaders, posted(nil, ""))
		f.Handle(of(t, "b"), phase.OnRequestHeaders, posted(nil, ""))
		h.armed(tickMinimum, 1)
		h.clk.Advance(tickMinimum)
		wantOutcome(t, "the first request", done, filter.CannotDecide, CodeTrap)
		check(t, entries(),
			entry{"a in its call", "a"},
			entry{"b in its call", "b"}, entry{"a in the call of b", "-"}, entry{"none in the call of b", "-"}, entry{"b again", "b"},
			entry{"the timer", "-"}, entry{"a in the timer", "-"}, entry{"plugin timer failed", "-"})
	})

	t.Run("the end of the instance", func(t *testing.T) {
		var f *pwFilter
		h, entries := watched(t, func(text string) {
			if text == "the last call" {
				_ = f.Close() // The instance ends with the call that is in progress.
			}
		})
		g := ht.NewFilter(newest, fnLog)
		g.On(onHeaders, nil, says(g, "the last call"), ht.I32Const(0))
		g.On("proxy_on_done", nil, says(g, "done"), ht.I32Const(1))
		f = h.fullPool(g, 1)
		f.Handle(of(t, "a"), phase.OnRequestHeaders, posted(nil, ""))
		check(t, entries(), entry{"the last call", "a"}, entry{"done", "-"})
	})

	t.Run("the end of a request", func(t *testing.T) {
		h, entries := watched(t, func(string) {})
		g := ht.NewFilter(newest, fnLog)
		g.On("proxy_on_done", nil, says(g, "done"), ht.I32Const(1))
		f := h.fullPool(g, 1)
		x := begun(t, f)
		f.Finish(of(t, "a"), x)
		check(t, entries(), entry{"done", "a"})
	})
}

// TestFilterCallbacksBeginOnTheirContext: a callback begins on the context that it is
// for, whatever context the one before it in the same call has made the effective one,
// and the number of header fields that it is told is that of its request.
func TestFilterCallbacksBeginOnTheirContext(t *testing.T) {
	h := newHarness(t)
	first := newProbe(newest, fnEffective, fnMapValue)
	g := first.g
	last := &probe{g: g}
	for _, p := range []*probe{first, last} {
		p.gives("1", fnMapValue, mapRequest, "x-a")
	}
	g.On("proxy_on_context_create", nil, g.Drop(fnEffective, rootContext))
	g.On("proxy_on_done", nil, g.Drop(fnEffective, rootContext), ht.I32Const(1))
	g.On("proxy_on_log", nil, last.code)
	f := h.filter(filterPlugin(first.in(onHeaders), v1alpha1.PhaseOnRequestHeaders, v1alpha1.PhaseOnLog), buildOpts{})
	x := posted(http.Header{"X-A": {"1"}}, "")
	pass(t, f, phase.OnRequestHeaders, x)
	pass(t, f, phase.OnLog, x)
	first.check(t, sole(t, f))
	last.check(t, sole(t, f))
	wantTrace(t, newest, sole(t, f), "proxy_on_context_create(2,1)", "proxy_on_request_headers(2,5,1)",
		"proxy_on_done(2)", "proxy_on_log(2)", "proxy_on_delete(2)")
}

// TestFilterOutputBudget: a line of output takes at least 256 bytes of what a call logs,
// so short lines fill the log, whichever output they are for. From then on a write counts
// once as dropped, as a line of proxy_log does. An empty line takes nothing, and no line
// takes from the budget of host function calls.
func TestFilterOutputBudget(t *testing.T) {
	const (
		level = "proxy_get_log_level"
		full  = logCallBytes / logLineBytes
	)
	line, short := strings.Repeat("x", 1<<10-1), strings.Repeat("x\n", logCallBytes/2)
	calls := func(g *ht.Filter, n int) []byte { return ht.Repeat(n, g.Drop(level, g.Cell())) }
	for _, tc := range []struct {
		name string
		body func(g *ht.Filter) [][]byte
		// more is set when the calls of the body are too many.
		more bool
		logs lineCounts
	}{
		{
			name: "a write of short lines",
			body: func(g *ht.Filter) [][]byte { return [][]byte{writes(g, 1, short)} },
			logs: lineCounts{full, 0, 1},
		},
		{
			name: "as many short lines as fit",
			body: func(g *ht.Filter) [][]byte { return [][]byte{writes(g, 1, short[:2*full])} },
			logs: lineCounts{full, 0, 0},
		},
		{
			name: "writes behind it",
			body: func(g *ht.Filter) [][]byte {
				return [][]byte{writes(g, 1, short), writes(g, 2, "a\nb\n"), writes(g, 1, ""), writes(g, 1, "c")}
			},
			logs: lineCounts{full, 0, 3},
		},
		{
			name: "a line of proxy_log behind it",
			body: func(g *ht.Filter) [][]byte {
				return [][]byte{writes(g, 1, short), g.Drop(fnLog, proxywasm.LevelInfo, "a line")}
			},
			logs: lineCounts{full, 0, 2},
		},
		{
			name: "a line begun before it",
			body: func(g *ht.Filter) [][]byte { return [][]byte{writes(g, 2, "begun"), writes(g, 1, short)} },
			logs: lineCounts{full, 0, 2},
		},
		{
			name: "both outputs",
			body: func(g *ht.Filter) [][]byte { return [][]byte{writes(g, 1, short[:2*(full-4)]), writes(g, 2, short)} },
			logs: lineCounts{full, 0, 1},
		},
		{
			name: "long lines, which take what they have",
			body: func(g *ht.Filter) [][]byte {
				return [][]byte{ht.Repeat(15, writes(g, 1, line, "\n")), writes(g, 1, line, line, "\n", short[:8])}
			},
			logs: lineCounts{15 + 4, 0, 1},
		},
		{
			name: "empty lines",
			body: func(g *ht.Filter) [][]byte {
				return [][]byte{ht.Repeat(8, writes(g, 1, strings.Repeat("\n", logCallBytes))), writes(g, 1, short[:2*full])}
			},
			logs: lineCounts{full, 0, 0},
		},
		{
			name: "every other call behind it",
			body: func(g *ht.Filter) [][]byte { return [][]byte{writes(g, 1, short), calls(g, callBudget-2)} },
			logs: lineCounts{full, 0, 1},
		},
		{
			name: "one call more",
			body: func(g *ht.Filter) [][]byte { return [][]byte{writes(g, 1, short), calls(g, callBudget-1)} },
			more: true, logs: lineCounts{full, 0, 1},
		},
		{
			name: "a line in every call",
			body: func(g *ht.Filter) [][]byte { return [][]byte{ht.Repeat(callBudget-1, writes(g, 1, "x\n"))} },
			logs: lineCounts{full, 0, callBudget - 1 - full},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			g := ht.NewFilter(newest, "wasi.fd_write", level, fnLog, fnAddValue)
			g.On(onHeaders, nil, ht.Code(tc.body(g)...), g.Drop(fnAddValue, mapRequest, "x-after", "1"), ht.I32Const(0))
			g.All()
			f := h.filter(filterPlugin(g, v1alpha1.PhaseOnRequestHeaders), buildOpts{})
			for n := 1; n <= 2; n++ { // Every call has a log of its own.
				x := posted(nil, "")
				if tc.more {
					refusedWith(t, f, phase.OnRequestHeaders, x, CodeMisuse)
				} else if pass(t, f, phase.OnRequestHeaders, x); x.Hdr.Get("X-After") != "1" {
					t.Error("the host function behind the output did nothing")
				}
				want := tc.logs
				for i := range want {
					want[i] *= n
				}
				if got := h.rec("pol").logs; got != want {
					t.Errorf("lines written, truncated and dropped after %d calls = %v, want %v", n, got, want)
				}
				if got := len(guestLines(t, h)); got != want[emit.GuestLogWritten] {
					t.Errorf("the guest log has %d lines after %d calls, want %d", got, n, want[emit.GuestLogWritten])
				}
			}
		})
	}
}
