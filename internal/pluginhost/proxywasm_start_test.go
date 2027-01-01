// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package pluginhost

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/phase"
	ht "github.com/ravindu-rev/ruralz/internal/pluginhost/pluginhosttest"
	"github.com/ravindu-rev/ruralz/internal/pluginhost/proxywasm"
	"github.com/ravindu-rev/ruralz/internal/secret"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestFilterStart: the host runs the start function of the toolchain that made the
// module, one way of starting alone, and then tells the filter of its root context, of
// its VM and of its configuration, in this order.
func TestFilterStart(t *testing.T) {
	rest := []string{"proxy_on_context_create(1,0)", "proxy_on_vm_start(1,0)", "proxy_on_configure(1,2)"}
	for _, tc := range []struct {
		name    string
		exports []string
		want    []string
	}{
		{"_initialize and main", []string{"_initialize", "main", "_start", "__wasm_call_ctors"}, []string{"_initialize()", "main(0,0)"}},
		{"_initialize", []string{"_initialize", "_start", "__wasm_call_ctors"}, []string{"_initialize()"}},
		{"_start", []string{"_start", "main", "__wasm_call_ctors"}, []string{"_start()"}},
		{"the constructors", []string{"__wasm_call_ctors", "main"}, []string{"__wasm_call_ctors()"}},
		{"nothing", nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			g := ht.NewFilter(newest)
			for _, name := range tc.exports {
				if name == "main" {
					g.On(name, nil, ht.I32Const(0))
				} else {
					g.On(name, nil)
				}
			}
			g.All()
			f := h.filter(filterPlugin(g, v1alpha1.PhaseOnRequestHeaders), buildOpts{})
			if got, want := ht.Trace(newest, sole(t, f).mem()), append(slices.Clone(tc.want), rest...); !slices.Equal(got, want) {
				t.Errorf("start of the filter = %q, want %q", got, want)
			}
		})
	}
}

// TestFilterConfiguration: proxy_on_configure learns the length of the configuration and
// reads it: the config of the Policy as canonical JSON, with the values of its secrets, or
// the one text of a configSchema that marks it; proxy_on_vm_start has an empty one.
func TestFilterConfiguration(t *testing.T) {
	token := map[string]any{"type": "object", "properties": map[string]any{"token": map[string]any{"x-ruralz-secret": true}}}
	text := func(more map[string]any) map[string]any {
		field := map[string]any{"type": "string", "x-ruralz-raw": true}
		maps.Copy(field, more)
		return map[string]any{"type": "object", "additionalProperties": false, "properties": map[string]any{"text": field}}
	}
	for _, tc := range []struct {
		name           string
		schema, config map[string]any
		want           string
	}{
		{name: "no config", want: `{}`},
		{name: "JSON", config: map[string]any{"b": []any{1, 2.5, "x"}, "a": map[string]any{"d": nil, "c": true}}, want: `{"a":{"c":true,"d":null},"b":[1,2.5,"x"]}`},
		{name: "a secret in JSON", schema: token, config: map[string]any{"token": ref("/token")}, want: `{"token":"s3cret"}`},
		{name: "a text", schema: text(nil), config: map[string]any{"text": "SecRuleEngine On\n"}, want: "SecRuleEngine On\n"},
		{name: "a secret text", schema: text(map[string]any{"x-ruralz-secret": true}), config: map[string]any{"text": ref("/token")}, want: "s3cret"},
		{name: "no text", schema: text(nil)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			start := newProbe(newest, fnGetBuffer, fnBufferStatus)
			configure := &probe{g: start.g}
			start.gives("", fnGetBuffer, proxywasm.BufferVMConfiguration, 0, -1)
			configure.gives(tc.want, fnGetBuffer, proxywasm.BufferPluginConfiguration, 0, -1)
			configure.status(proxywasm.StatusOK, fnBufferStatus, proxywasm.BufferPluginConfiguration, start.g.Cell(), start.g.Cell())
			start.g.On(exportVMStart, nil, start.code, ht.I32Const(1))
			start.g.On(exportFilterConfigure, nil, configure.code, ht.I32Const(1))
			start.g.All()
			p := filterPlugin(start.g, v1alpha1.PhaseOnRequestHeaders)
			p.schema, p.config = tc.schema, tc.config
			f := h.filter(p, buildOpts{secrets: secretTable{secret.Ref{Provider: "file", Name: "/token"}: []byte("s3cret")}})
			start.check(t, sole(t, f))
			configure.check(t, sole(t, f))
			if got, want := ht.Trace(newest, sole(t, f).mem()), fmt.Sprintf("proxy_on_configure(1,%d)", len(tc.want)); !slices.Contains(got, want) {
				t.Errorf("start of the filter = %q, want %s", got, want)
			}
		})
	}
}

// TestFilterRefusesToStart: a filter that says no, or that fails while it starts, keeps
// the Policy from activating with RZ-CFG-051, in the words that help with it.
func TestFilterRefusesToStart(t *testing.T) {
	const fails = "the filter did not start with the Policy config: "
	no := func(name string) func(g *ht.Filter) {
		return func(g *ht.Filter) { g.On(name, nil, ht.I32Const(0)) }
	}
	trap := func(name string) func(g *ht.Filter) {
		return func(g *ht.Filter) {
			if name == exportMain {
				g.On(exportInitialize, nil)
			}
			g.On(name, nil, ht.Op(ht.OpUnreachable))
		}
	}
	for _, tc := range []struct {
		name   string
		change func(g *ht.Filter)
		msg    string
	}{
		{"proxy_on_vm_start returns false", no(exportVMStart), fails + "proxy_on_vm_start returned false"},
		{"proxy_on_configure returns false", no(exportFilterConfigure), fails + "proxy_on_configure returned false"},
		{"_initialize traps", trap(exportInitialize), fails + "_initialize: "},
		{"main traps", trap(exportMain), fails + "main: "},
		{"_start traps", trap(exportStart), fails + "_start: "},
		{"the constructors trap", trap(exportConstructors), fails + "__wasm_call_ctors: "},
		{"proxy_on_context_create traps", trap(exportContextCreate), fails + "proxy_on_context_create: "},
		{"proxy_on_vm_start traps", trap(exportVMStart), fails + "proxy_on_vm_start: "},
		{"proxy_on_configure traps", trap(exportFilterConfigure), fails + "proxy_on_configure: "},
		{"_start exits", func(g *ht.Filter) { g.On(exportStart, nil, g.Call("wasi.proc_exit", 0)) }, "the guest called proc_exit"},
		{"a function that the Plugin may not use", func(g *ht.Filter) {
			g.On(exportFilterConfigure, nil, g.Drop(fnSetShared, "k", "v", 0), ht.I32Const(1))
		}, "proxy_set_shared_data needs the Capability state.write, which the Plugin does not have"},
		{"a trap behind such a function", func(g *ht.Filter) {
			g.On(exportStart, nil, g.Call(fnSetShared, "k", "v", 0), ht.If(ht.BlockEmpty), ht.Op(ht.OpUnreachable), ht.End())
		}, "proxy_set_shared_data needs the Capability state.write, which the Plugin does not have"},
		{"a start function of the module that calls the host", func(g *ht.Filter) {
			g.M.Start(g.Func(ht.Sig(nil), nil, g.Drop(fnMapValue, mapRequest, "x-a", 64, 68)))
		}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			g := ht.NewFilter(newest, "wasi.proc_exit", fnSetShared, fnMapValue)
			tc.change(g)
			g.All()
			p := filterPlugin(g, v1alpha1.PhaseOnRequestHeaders)
			p.caps = everyCapability(v1alpha1.CapabilityStateWrite)
			_, err := h.buildFilter(p, buildOpts{})
			if tc.msg == "" {
				if err != nil {
					t.Fatalf("Build = %v, want a filter: the function only says that there is no request", err)
				}
				return
			}
			wantCode(t, err, CodeConfigRejected)
			if !strings.Contains(err.Error(), tc.msg) {
				t.Errorf("Build = %q, want it to mention %q", err, tc.msg)
			}
			if IsTransient(err) {
				t.Errorf("%v is transient, want one that every Node reproduces", err)
			}
			h.waitNothingLeft()
		})
	}
}

// TestFilterStartDeadline: the whole start of an instance has 10 s, past which it fails
// as one that may pass elsewhere, in words that name the Policy and the Plugin. Before
// that the log tells for which Plugin the activation waits.
func TestFilterStartDeadline(t *testing.T) {
	const waits = `level=INFO msg="activation waits for the instances of a plugin to start" policy=pol plugin=p`
	h := newHarness(t)
	g := ht.NewFilter(newest)
	g.On(exportFilterConfigure, nil, ht.Loop(ht.BlockEmpty), ht.Br(0), ht.End(), ht.I32Const(1))
	g.All()
	done := make(chan error, 1)
	go func() {
		_, err := h.buildFilter(filterPlugin(g, v1alpha1.PhaseOnRequestHeaders), buildOpts{})
		done <- err
	}()
	h.armed(startTimeout, 1)
	h.clk.Advance(waitLogged - 1)
	if logs := h.logs.String(); strings.Contains(logs, waits) {
		t.Errorf("a line for a wait of less than %v:\n%s", waitLogged, logs)
	}
	h.clk.Advance(1)
	if logs := h.logs.String(); strings.Count(logs, waits) != 1 {
		t.Errorf("after %v there is no line %s in\n%s", waitLogged, waits, logs)
	}
	h.clk.Advance(startTimeout - waitLogged - 1)
	select {
	case err := <-done:
		t.Fatalf("the start ended before its deadline: %v", err)
	default:
	}
	h.clk.Advance(1)
	err := <-done
	wantCode(t, err, CodeConfigRejected)
	if want := `Policy "pol", Plugin "p": the filter did not start and take its configuration within 10 s`; !IsTransient(err) || !strings.Contains(err.Error(), want) {
		t.Errorf("Build = %q, transient %t, want a transient error with %q", err, IsTransient(err), want)
	}
	h.waitNothingLeft()
}

// TestFilterStartCalls: the start of a filter makes more calls of host functions than a
// call for a request may, since it reads as much as it needs to begin its work.
func TestFilterStartCalls(t *testing.T) {
	const clock = "proxy_get_current_time_nanoseconds"
	h := newHarness(t)
	g := ht.NewFilter(newest, clock)
	now := g.Cell()
	many := ht.Repeat(callBudget+1, g.Drop(clock, now))
	g.On(exportFilterConfigure, nil, many, ht.I32Const(1))
	g.On(onHeaders, nil, many, ht.I32Const(0))
	g.All()
	f := h.filter(filterPlugin(g, v1alpha1.PhaseOnRequestHeaders), buildOpts{})
	refusedWith(t, f, phase.OnRequestHeaders, posted(nil, ""), CodeMisuse)
}

// cancelingRand ends an activation once a guest asks it for random bytes.
type cancelingRand struct{ cancel context.CancelFunc }

func (r *cancelingRand) Read(p []byte) (int, error) {
	r.cancel()
	return zeroReader{}.Read(p)
}

// TestFilterStartEndsWithItsActivation: the first instance of a pool starts for the
// activation that waits for it, and ends with that, be it in a loop or from one host
// function to the next.
func TestFilterStartEndsWithItsActivation(t *testing.T) {
	for _, tc := range []struct {
		name string
		rest func(g *ht.Filter) []byte
	}{
		{"in a loop", func(*ht.Filter) []byte { return ht.Code(ht.Loop(ht.BlockEmpty), ht.Br(0), ht.End()) }},
		{"at its next host function", func(g *ht.Filter) []byte { return g.Drop(fnLog, proxywasm.LevelInfo, "goes on") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			h := newHarnessWith(t, func(o *Options) { o.Rand = &cancelingRand{cancel} })
			g := ht.NewFilter(newest, "wasi.random_get", fnLog)
			g.On(exportFilterConfigure, nil, g.Drop("wasi.random_get", g.Cell(), 8), tc.rest(g), ht.I32Const(1))
			g.All()
			p := filterPlugin(g, v1alpha1.PhaseOnRequestHeaders)
			if _, err := h.buildAny(ctx, h.bundleOf(p), p.policy, buildOpts{}); !errors.Is(err, context.Canceled) {
				t.Errorf("Build = %v, want the end of the activation", err)
			}
			if strings.Contains(h.logs.String(), "goes on") {
				t.Error("the filter goes on with its start")
			}
			h.waitNothingLeft()
			h.wantFailures(map[string]int{})
		})
	}
}

// steered is a filter that starts at once with the first instance of each config. Every
// other instance of its Plugin does in its start what steer says: it goes on for as long
// as that is hangs, returns false for refuses, and starts at once for works.
func steered() *ht.Filter {
	g := ht.NewFilter(newest, fnGetBuffer, fnGetShared, fnSetShared)
	config, how, cas := g.Out(), g.Out(), g.Cell()
	key := ht.Code(ht.Addr(uint32(config)), ht.I32Load(0), ht.Addr(uint32(config)+4), ht.I32Load(0))
	starts := ht.Code(ht.I32Const(1), ht.Op(ht.OpReturn))
	says := func(letter rune) []byte {
		return ht.Code(ht.Addr(uint32(how)), ht.I32Load(0), ht.I32Load8U(0), ht.I32Const(letter), ht.Op(ht.OpI32Eq))
	}
	g.On(exportFilterConfigure, nil,
		g.Drop(fnGetBuffer, proxywasm.BufferPluginConfiguration, 0, 1024, config),
		g.Call(fnGetShared, key, how, cas), ht.If(ht.BlockEmpty), g.Drop(fnSetShared, key, "there", 0), starts, ht.End(),
		ht.Loop(ht.BlockEmpty),
		g.Call(fnGetShared, "steer", how, cas), ht.If(ht.BlockEmpty), starts, ht.End(),
		says('h'), ht.BrIf(0),
		ht.End(),
		says('r'), ht.Op(ht.OpI32Eqz))
	return g
}

// What steer says.
const (
	hangs   = "hangs"
	refuses = "refuses"
	works   = "works"
)

// steer says what the instances of the Plugin of f do in their start from now on.
func steer(t *testing.T, f *pwFilter, how string) {
	t.Helper()
	if got := f.pool.pw.shared.data.Set([]byte("steer"), []byte(how), 0); got != proxywasm.StatusOK {
		t.Fatalf("Set = %d, want OK", got)
	}
}

// starting returns how many instances of the pool of f are starting.
func starting(f *pwFilter) int {
	f.pool.mu.Lock()
	defer f.pool.mu.Unlock()
	return f.pool.pw.starting
}

// begin waits until n instances of the pool of f are starting, of which the filter runs
// in running.
func (h *harness) begin(f *pwFilter, n, running int) {
	h.t.Helper()
	eventually(h.t, fmt.Sprintf("%d instances are starting", n), func() bool { return starting(f) == n })
	h.armed(startTimeout, running)
}

// compute has the pool of f find that n of its instances had a call at a time just now.
func (h *harness) compute(f *pwFilter, n int) {
	h.t.Helper()
	f.pool.mu.Lock()
	f.pool.peaks.note(h.clk.Now(), n, n)
	f.pool.mu.Unlock()
	f.pool.fill(h.t.Context())
}

// starts waits until this many starts of instances run on the Node, and this many wait
// for their turn.
func (h *harness) starts(run, wait int) {
	h.t.Helper()
	eventually(h.t, fmt.Sprintf("%d starts run and %d wait", run, wait), func() bool {
		h.e.turns.mu.Lock()
		defer h.e.turns.mu.Unlock()
		return h.e.managerWorkers()-h.e.turns.free == run && h.e.turns.waiting.Len() == wait
	})
}

// TestFilterStartsBeside: the instances that a pool lacks start beside everything else.
// No more of them start at a time than the pool manager has workers, and the pools of
// other Plugins get theirs meanwhile, also on a Node with one worker.
func TestFilterStartsBeside(t *testing.T) {
	for procs, turns := range map[int]int{1: 1, 4: 2} {
		t.Run(fmt.Sprintf("%d processors", procs), func(t *testing.T) {
			h := newHarnessWith(t, func(o *Options) { o.Procs = procs })
			f := h.filter(routePlugin(steered(), 8), buildOpts{})
			steer(t, f, hangs)
			h.compute(f, 3)
			h.begin(f, 3, turns)
			h.starts(turns, 3-turns)

			q := routePlugin(ht.NewFilter(newest), 8)
			q.name, q.policy = "other", "other"
			other := h.filter(q, buildOpts{})
			begun(t, other)
			eventually(t, "another Plugin has an idle instance", func() bool { return len(inService(other)) == 2 })
			native := h.one(headersPlugin(continueGuest()), buildOpts{})
			settled(t, native.pool)

			steer(t, f, works)
			eventually(t, "the pool has the instances that it needs", func() bool { return len(inService(f)) == 4 && starting(f) == 0 })
			h.wantFailures(map[string]int{})
		})
	}
}

// TestFilterStartTurns: a Plugin that hangs in its starts leaves every other one a turn
// at a time, and its own are free for the others when they end. An activation waits for
// no turn with the first instance of a pool, whose start has one all the same.
func TestFilterStartTurns(t *testing.T) {
	h := newHarness(t) // Two starts at a time.
	base := routePlugin(steered(), 8)
	build := func(name, policy string) *pwFilter {
		p := base
		p.name, p.policy, p.config = name, policy, map[string]any{"v": policy}
		f := h.filter(p, buildOpts{})
		steer(t, f, hangs)
		return f
	}
	a, b, c := build("a", "a"), build("b", "b"), build("c", "c")
	h.compute(a, 3)
	h.starts(2, 1) // One Plugin has both turns.
	h.compute(b, 2)
	h.starts(3, 2) // The next one has one beside them,
	h.compute(c, 1)
	h.starts(4, 2) // and so has another one.
	_ = c.Close()
	h.starts(3, 2)

	steer(t, a, works)
	eventually(t, "the first Plugin has its instances", func() bool { return len(inService(a)) == 4 })
	h.starts(2, 0) // Its turns are free for the other one.
	if got := len(inService(build("b", "another"))); got != 1 {
		t.Errorf("a new pool of a Plugin that hangs has %d instances, want its first one", got)
	}
	steer(t, b, works)
	h.starts(0, 0)
	h.wantFailures(map[string]int{})
}

// TestFilterStartingText: a new request that gets no instance while more are starting
// (RZ-PLG-005) is told so.
func TestFilterStartingText(t *testing.T) {
	h := newHarness(t)
	f := h.filter(routePlugin(steered(), 4), buildOpts{})
	steer(t, f, hangs)
	defer occupyAs(t, f, sole(t, f), pwLater)()
	h.compute(f, 2)
	h.begin(f, 2, 2)
	done := h.waiting(f, phase.OnRequestHeaders, posted(nil, ""), 1)
	h.clk.Advance(poolWait)
	r := <-done
	if want := "no idle instance within the wait; the number of instances that are starting is 2"; r.Code != CodeNoInstance || r.Err == nil || r.Err.Error() != want {
		t.Errorf("Handle = %+v (%v), want %s with %q", r, r.Err, CodeNoInstance, want)
	}
	steer(t, f, works)
}

// TestFilterStartFails: an instance that does not start beside the requests is a failure
// of its Policy (RZ-PLG-008) and degrades the pool, which serves on. The next one starts
// after as long as the failed one took, and after 1 s at least, and one at a time until
// one is there.
func TestFilterStartFails(t *testing.T) {
	for _, tc := range []struct {
		name string
		// fails ends the starts that are under way.
		fails func(h *harness, f *pwFilter)
		pause time.Duration
		log   string
	}{
		{"the filter refuses", func(h *harness, f *pwFilter) { steer(h.t, f, refuses) }, startPause, "proxy_on_configure returned false"},
		{
			"the filter takes too long", func(h *harness, _ *pwFilter) { h.clk.Advance(startTimeout) }, startTimeout,
			"the filter did not start and take its configuration within 10 s",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			f := h.filter(routePlugin(steered(), 4), buildOpts{})
			failed := func(n int) {
				t.Helper()
				eventually(t, "the starts have failed", func() bool { return starting(f) == 0 })
				h.wantFailures(map[string]int{CodeBackground: n})
				eventually(t, "the pool counts as degraded", func() bool { return h.status.raised(catalog.ReasonPluginPoolDegraded) })
			}
			steer(t, f, hangs)
			h.compute(f, 3)
			h.begin(f, 3, 2)
			tc.fails(h, f)
			failed(2) // The third one has not begun.
			if !strings.Contains(h.logs.String(), tc.log) {
				t.Errorf("the log does not say why: %s", h.logs.String())
			}
			pass(t, f, phase.OnRequestHeaders, posted(nil, ""))

			steer(t, f, hangs)
			h.clk.Advance(tc.pause - 1)
			f.pool.fill(t.Context())
			if n := starting(f); n != 0 {
				t.Errorf("%d instances start before the pause is over, want none", n)
			}
			h.clk.Advance(1)
			h.begin(f, 1, 1)
			f.pool.fill(t.Context())
			if n := starting(f); n != 1 {
				t.Errorf("%d instances start after one that failed, want one at a time", n)
			}
			tc.fails(h, f)
			failed(3)

			steer(t, f, works)
			h.clk.Advance(tc.pause)
			h.compute(f, 3)
			eventually(t, "the pool has its instances", func() bool { return len(inService(f)) == 4 })
			eventually(t, "the pool no longer counts as degraded", func() bool { return !h.status.raised(catalog.ReasonPluginPoolDegraded) })
		})
	}
}

// TestFilterStartFailsFirst: the pool knows that a start has failed before another one
// gets its turn, so a start that waits for a turn of its own pool does not begin.
func TestFilterStartFailsFirst(t *testing.T) {
	h := newHarness(t) // Two starts at a time.
	f := h.filter(routePlugin(steered(), 4), buildOpts{})
	steer(t, f, hangs)
	h.compute(f, 3)
	h.starts(2, 1)
	func() {
		h.e.turns.mu.Lock() // No start leaves its turn.
		defer h.e.turns.mu.Unlock()
		steer(t, f, refuses)
		eventually(t, "the pool knows that a start has failed", func() bool {
			f.pool.mu.Lock()
			defer f.pool.mu.Unlock()
			return f.pool.configFailed
		})
	}()
	eventually(t, "the starts have ended", func() bool { return starting(f) == 0 })
	h.wantFailures(map[string]int{CodeBackground: 2})
}

// TestFilterStartEndsWithItsPool: an instance that is starting when nobody needs it any
// more ends at once, which is no failure: its pool closes, the Node stops, or another
// pool has the Policy.
func TestFilterStartEndsWithItsPool(t *testing.T) {
	for _, tc := range []struct {
		name string
		end  func(h *harness, f *pwFilter)
		left bool
	}{
		{"its pool closes", func(_ *harness, f *pwFilter) { _ = f.Close() }, false},
		{"the Node stops", func(h *harness, _ *pwFilter) { h.stop() }, false},
		{"another pool serves", func(h *harness, f *pwFilter) {
			next := *f.b
			next.build++
			f.pool.pwReplaced(h.t.Context(), &next)
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			f := h.filter(routePlugin(steered(), 8), buildOpts{})
			steer(t, f, hangs)
			h.compute(f, 3)
			h.begin(f, 3, 2)
			tc.end(h, f)
			eventually(t, "the starts end", func() bool { return starting(f) == 0 })
			if tc.left {
				if n := len(inService(f)); n != 1 {
					t.Errorf("the pool has %d instances in service, want the one before", n)
				}
			} else {
				h.waitNothingLeft()
			}
			h.wantFailures(map[string]int{})
		})
	}
}

// TestFilterWarm: the pool that takes the place of another one has an instance, and
// starts as many as the other one has needed before its snapshot publishes: those for
// calls at a time, and with half of the cap free those for the requests too. It finds
// the other one by the Policy: a change of the config is a new Policy to the Filters.
func TestFilterWarm(t *testing.T) {
	h := newHarness(t)
	p := routePlugin(steered(), 8)
	f := h.filter(p, buildOpts{})
	hold(t, f.pool, 4)
	for range 3 {
		begun(t, f)
	}
	steer(t, f, hangs)
	p.config = map[string]any{"v": 2}
	done := make(chan *pwFilter, 1)
	go func() { done <- h.filter(p, buildOpts{}) }()
	h.armed(startTimeout, 2)
	select {
	case <-done:
		t.Fatal("the Build did not wait for the instances")
	default:
	}
	steer(t, f, works)
	next := <-done
	if got := len(inService(next)); got != 4 {
		t.Errorf("the pool begins with %d instances, want 3 for the requests and an idle one", got)
	}
	if got := len(inService(f)); got != 4 {
		t.Errorf("the other pool has %d instances before its successor serves, want its 4", got)
	}
}

// TestFilterWarmBound: the Builds of a Revision wait for more than one instance of a pool
// until 30 s after the first of them began, which the log tells. The instances that are
// starting then follow.
func TestFilterWarmBound(t *testing.T) {
	const line = `level=WARN msg="plugin pool serves before all its instances have started" policy=pol plugin=p instances=1 starting=3`
	h := newHarness(t)
	p := routePlugin(steered(), 8)
	f := h.filter(p, buildOpts{})
	revision := &sharedMemo{m: map[any]any{}}
	h.e.warmUntil(revision) // as by the Build of another Policy
	h.clk.Advance(warmTimeout - time.Second)
	h.peaked(f.pool, 3)
	steer(t, f, hangs)
	p.config = map[string]any{"v": 2}
	done := make(chan *pwFilter, 1)
	go func() { done <- h.filter(p, buildOpts{shared: revision}) }()
	h.armed(startTimeout, 2)
	h.armed(time.Second, 2) // The end of the wait, and the line that says that there is one.
	h.clk.Advance(time.Second)
	next := <-done
	if got := len(inService(next)); got != 1 || !strings.Contains(h.logs.String(), line) {
		t.Errorf("the pool begins with %d instances, want 1, and the line %s in\n%s", got, line, h.logs.String())
	}
	pass(t, next, phase.OnRequestHeaders, posted(nil, ""))
	steer(t, f, works)
	eventually(t, "the rest of the instances is there", func() bool { return len(inService(next)) == 4 })
	h.wantFailures(map[string]int{})
}

// TestFilterWarmFailure: the first instance of a pool decides whether the filter takes
// the configuration. One of the others that does not start degrades the pool, and the
// snapshot publishes.
func TestFilterWarmFailure(t *testing.T) {
	h := newHarness(t)
	p := routePlugin(steered(), 8)
	f := h.filter(p, buildOpts{})
	steer(t, f, refuses)
	h.peaked(f.pool, 3)
	p.config = map[string]any{"v": 2}
	next := h.filter(p, buildOpts{})
	if got := len(inService(next)); got != 1 || starting(next) != 0 {
		t.Errorf("the pool begins with %d instances and %d that start, want one alone", got, starting(next))
	}
	if h.rec("pol").failureCount(CodeBackground) == 0 || !h.status.raised(catalog.ReasonPluginPoolDegraded) {
		t.Error("the pool does not count as degraded")
	}
}

// TestFilterWarmWithoutMemory: an older pool keeps its instances as long as the Node may
// refuse the new Revision and go on with it, unless the new pool finds no memory for what
// it needs: then those without a request make room.
func TestFilterWarmWithoutMemory(t *testing.T) {
	for _, tc := range []struct {
		name string
		// free is the number of instances for which the cap has room beside the 4 of the
		// old pool.
		free      int
		old, next int
	}{
		{"room for all", 3, 4, 3},
		{"no room for what it needs", 0, 2, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			p := routePlugin(ht.NewFilter(newest), 8)
			old := h.filter(p, buildOpts{})
			hold(t, old.pool, 4)
			x, y := begun(t, old), begun(t, old)
			old.pool.mu.Lock()
			old.pool.peaks.note(h.clk.Now(), 2, 2) // needs 3 instances
			old.pool.mu.Unlock()
			// A new pool may take the cap and a tenth of it, of which it leaves the rest free.
			room := h.e.nodeCap*(100+swapHeadroom)/100 - h.e.Reserved() - int64(tc.free)*DefaultMemoryBytes
			if !h.e.reserve(room, true) {
				t.Fatal("the other instances do not fit")
			}
			p.config = map[string]any{"v": 2}
			next := h.filter(p, buildOpts{})
			if got := [2]int{len(inService(old)), len(inService(next))}; got != [2]int{tc.old, tc.next} {
				t.Errorf("instances of the old and the new pool = %v, want [%d %d]", got, tc.old, tc.next)
			}
			pass(t, old, phase.OnResponse, x)
			pass(t, old, phase.OnResponse, y)
			h.wantFailures(map[string]int{})
		})
	}
}

// TestFilterRevisionComesBack: a Revision that comes back while a request of its older
// snapshot runs goes on with the pool of that, which gets the instances again that the
// Policy needs by now.
func TestFilterRevisionComesBack(t *testing.T) {
	h := newHarness(t)
	p := routePlugin(ht.NewFilter(newest), 8)
	first := h.filter(p, buildOpts{})
	x := begun(t, first)
	q := p
	q.config = map[string]any{"v": 2}
	second := h.filter(q, buildOpts{previous: first})
	hold(t, second.pool, 4)
	for range 4 {
		begun(t, second)
	}
	eventually(t, "the first pool is down to the instance with a request", func() bool { return instances(first.pool) == 1 })
	between := h.filter(q, buildOpts{previous: second})

	again := h.filter(p, buildOpts{previous: between})
	if again.pool != first.pool {
		t.Fatal("the Revision that comes back has another pool")
	}
	if got, want := len(inService(again)), 4+idleTarget(4); got != want {
		t.Errorf("the pool has %d instances, want %d", got, want)
	}
	begun(t, between)
	first.pool.mu.Lock()
	if first.pool.pw.replaced {
		t.Error("a late request of the snapshot between them takes the pool out of use")
	}
	first.pool.mu.Unlock()
	pass(t, first, phase.OnResponse, x)
	h.wantFailures(map[string]int{})
}

// TestFilterComesBackMeanwhile: the first request of a newer snapshot has the pool of the
// older one give its instances back, on a goroutine of its own. When the Revision of the
// older one comes back before that, or while it is under way, its pool has all that the
// Policy needs, and the rest of that work takes nothing from it.
func TestFilterComesBackMeanwhile(t *testing.T) {
	for _, tc := range []struct {
		name string
		// until does what comes before the Build, and returns what follows it.
		until func(h *harness, first *pwFilter, newer *binding) func()
	}{
		{"before it", func(*harness, *pwFilter, *binding) func() { return func() {} }},
		{"once it is marked", func(_ *harness, first *pwFilter, newer *binding) func() {
			first.pool.pwLeaveService(newer)
			return func() {}
		}},
		{"as an instance says farewell", func(h *harness, first *pwFilter, newer *binding) func() {
			hold(h.t, first.pool, 3)
			first.pool.pwLeaveService(newer)
			pi, ended := first.pool.pwSpare(func() int { return 1 })
			if pi == nil {
				h.t.Fatal("the pool gives no instance back")
			}
			return func() { first.pool.pwFarewell(h.t.Context(), pi, ended) }
		}},
		{"as the starts that it called off still run", func(h *harness, first *pwFilter, newer *binding) func() {
			steer(h.t, first, hangs)
			h.compute(first, 3)
			h.begin(first, 3, 2)
			first.pool.pwLeaveService(newer)
			if got := [2]int{starting(first), instances(first.pool)}; got != [2]int{0, 1} {
				h.t.Errorf("the pool counts %d starts and %d instances once it has called the starts off, want 0 and 1", got[0], got[1])
			}
			steer(h.t, first, works)
			return func() {}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			p := routePlugin(steered(), 8)
			first := h.filter(p, buildOpts{})
			q := p
			q.config = map[string]any{"v": 2}
			second := h.filter(q, buildOpts{previous: first})
			second.pool.mu.Lock()
			second.pool.peaks.note(h.clk.Now(), 4, 4)
			second.pool.mu.Unlock()
			after := tc.until(h, first, second.b)

			again := h.filter(p, buildOpts{previous: second})
			if again.pool != first.pool {
				t.Fatal("the Revision that comes back has another pool")
			}
			want := 4 + idleTarget(4)
			if got := len(inService(again)); got != want {
				t.Errorf("the pool has %d instances, want %d", got, want)
			}
			after()
			first.pool.pwReplaced(t.Context(), second.b)
			first.pool.mu.Lock()
			if first.pool.pw.replaced {
				t.Error("the late work of the snapshot between them takes the pool out of use")
			}
			first.pool.mu.Unlock()
			if got := [2]int{len(inService(again)), instances(again.pool)}; got != [2]int{want, want} {
				t.Errorf("the pool has %d instances in service of %d after that work, want %d of %[3]d", got[0], got[1], want)
			}
			eventually(t, "the memory is that of the instances that there are", func() bool {
				return h.e.Reserved() == int64(instances(first.pool)+instances(second.pool))*DefaultMemoryBytes
			})
			h.wantFailures(map[string]int{})
		})
	}
}

// TestFilterStartCalledOff: an instance that starts in spite of its pool, which has called
// the start off, closes and gives its memory back, and the pool does not count it.
func TestFilterStartCalledOff(t *testing.T) {
	h := newHarness(t)
	f := h.filter(routePlugin(ht.NewFilter(newest), 8), buildOpts{})
	before := h.e.Reserved()
	if !h.e.reserve(DefaultMemoryBytes, false) || !h.e.hold(f.pool.d) {
		t.Fatal("the instance does not fit")
	}
	inst, err := f.pool.startInstance(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	f.pool.pwStarted(t.Context(), &pwStarting{pool: f.pool, uncounted: true}, inst, 0, nil)
	if !inst.mod.IsClosed() || h.e.Reserved() != before {
		t.Errorf("the instance is closed %t, and the instances reserve %d bytes, want %d", inst.mod.IsClosed(), h.e.Reserved(), before)
	}
	if got := [2]int{len(inService(f)), instances(f.pool)}; got != [2]int{1, 1} {
		t.Errorf("the pool has %d instances in service of %d, want the one before", got[0], got[1])
	}
}

// TestFilterStartFunctions: while it starts a filter may log, read the clock, define its
// metrics, share data and set its timer, for the Plugin and not for a request.
func TestFilterStartFunctions(t *testing.T) {
	h := newHarness(t)
	p := newProbe(newest, fnLog, fnDefine, fnSetShared, fnTick, "proxy_get_current_time_nanoseconds", fnProperty)
	p.ok(fnLog, 2, "a line of the start")
	p.number(1, false, fnDefine, proxywasm.MetricCounter, "m")
	p.ok(fnSetShared, "k", "v", 0)
	p.ok(fnTick, 1000)
	p.number(uint64(epoch().UnixNano()), true, "proxy_get_current_time_nanoseconds")
	p.gives("p", fnProperty, "plugin_name")
	p.g.On(exportFilterConfigure, nil, p.code, ht.I32Const(1))
	p.g.All()
	f := h.filter(filterPlugin(p.g, v1alpha1.PhaseOnRequestHeaders), buildOpts{})
	p.check(t, sole(t, f))
	if want := `msg="plugin log" policy=pol plugin=p truncated=false guest_text="a line of the start"`; !strings.Contains(h.logs.String(), want) {
		t.Errorf("no log line with %s in\n%s", want, h.logs.String())
	}
	if value, _, ok := f.pool.pw.shared.data.Get([]byte("k")); !ok || string(value) != "v" {
		t.Errorf("shared data = %q, %t, want v", value, ok)
	}
}

// TestFilterUnservedWarning: a pool of a filter that imports functions which the Node
// does not serve says so once in the log of the Node, with their names.
func TestFilterUnservedWarning(t *testing.T) {
	const line = `level=WARN msg="plugin imports functions that the node does not serve" policy=pol plugin=p functions="proxy_grpc_call, proxy_http_call"`
	h := newHarness(t)
	g := ht.NewFilter(newest, "proxy_http_call", "proxy_grpc_call", fnLog)
	g.All()
	p := filterPlugin(g, v1alpha1.PhaseOnRequestHeaders)
	f := h.filter(p, buildOpts{})
	if got := strings.Count(h.logs.String(), line); got != 1 {
		t.Errorf("%d log lines with %s, want 1 in\n%s", got, line, h.logs.String())
	}
	h.filter(p, buildOpts{previous: f}) // The same pool.
	if got := strings.Count(h.logs.String(), "does not serve"); got != 1 {
		t.Errorf("%d log lines after a second activation, want 1", got)
	}

	h = newHarness(t)
	g = ht.NewFilter(newest, fnLog)
	g.All()
	h.filter(filterPlugin(g, v1alpha1.PhaseOnRequestHeaders), buildOpts{})
	if strings.Contains(h.logs.String(), "does not serve") {
		t.Errorf("a warning for a filter without such an import:\n%s", h.logs.String())
	}
}

// TestFilterConfigSchema: a configSchema that does not fit the ABI keeps the Policy from
// activating: a key that the host would hold has no function to use it by, and the one
// text of a config is for a filter alone.
func TestFilterConfigSchema(t *testing.T) {
	h := newHarness(t)
	g := ht.NewFilter(newest)
	g.All()
	p := filterPlugin(g, v1alpha1.PhaseOnRequestHeaders)
	p.schema = keySchema()
	p.config = map[string]any{}
	if _, err := h.buildFilter(p, buildOpts{}); err == nil {
		t.Error("a filter with a host-held key builds")
	}
	native := headersPlugin(continueGuest())
	native.name, native.policy = "p", "pol"
	native.schema = map[string]any{"type": "object", "additionalProperties": false, "properties": map[string]any{"text": map[string]any{"type": "string", "x-ruralz-raw": true}}}
	if _, err := h.build(h.bundleOf(native), "pol", buildOpts{}); err == nil {
		t.Error("a guest of Plugin ABI v1 whose config is one text builds")
	}
}

// TestCheckerFilters: the online stage starts a filter with each of its configs as a Node
// does, and warns of the functions that a Node does not serve.
func TestCheckerFilters(t *testing.T) {
	g := ht.NewFilter(newest, fnGetBuffer, "proxy_http_call")
	// The filter takes a config that starts with {"a.
	at := g.Out()
	g.On(exportFilterConfigure, nil,
		g.Drop(fnGetBuffer, proxywasm.BufferPluginConfiguration, 0, 3, at),
		ht.Addr(uint32(at)), ht.I32Load(0), ht.I32Load8U(2), ht.I32Const('a'), ht.Op(ht.OpI32Eq))
	g.All()
	got, err := Checker{}.Check(t.Context(), []hub.PluginCheck{checkPlugin("p", g.Encode(), filterSpec(),
		hub.PluginConfigCheck{Policy: "good", Config: map[string]any{"a": "1"}}, hub.PluginConfigCheck{Policy: "bad", Config: map[string]any{"b": "1"}})})
	if err != nil {
		t.Fatal(err)
	}
	want := []hub.PluginFinding{
		{Plugin: "p", Severity: diag.SeverityWarning, Code: CodeArtifact, Path: diag.Path{diag.Field("spec"), diag.Field("image")}, Message: "the filter imports functions that a Node does not serve, should it call them: proxy_http_call"},
		{Plugin: "p", Policy: "bad", Code: CodeConfigRejected, Path: diag.Path{diag.Field("spec"), diag.Field("config")}, Message: `Policy "bad": the filter did not start with the Policy config: proxy_on_configure returned false`},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Check = %+v, want %+v", got, want)
	}
}

// tellingRand tells of each guest that asks it for random bytes.
type tellingRand chan struct{}

func (r tellingRand) Read(p []byte) (int, error) {
	r <- struct{}{}
	return zeroReader{}.Read(p)
}

// TestCheckerSlowFilters: a filter that does not start in time with a config is a finding
// of that Policy, and says how many others of the Plugin stay unchecked after it, while
// the check goes on with the next Plugin. A check that ends meanwhile says for which
// Policy and Plugin it waited.
func TestCheckerSlowFilters(t *testing.T) {
	// The start of the filter never ends with a config that starts with {"s.
	g := ht.NewFilter(newest, fnGetBuffer, "wasi.random_get")
	at := g.Out()
	g.On(exportFilterConfigure, nil,
		g.Drop(fnGetBuffer, proxywasm.BufferPluginConfiguration, 0, 3, at),
		g.Drop("wasi.random_get", g.Cell(), 8),
		ht.Loop(ht.BlockEmpty),
		ht.Addr(uint32(at)), ht.I32Load(0), ht.I32Load8U(2), ht.I32Const('s'), ht.Op(ht.OpI32Eq), ht.BrIf(0),
		ht.End(), ht.I32Const(1))
	g.All()
	config := func(policy, key string) hub.PluginConfigCheck {
		return hub.PluginConfigCheck{Policy: policy, Config: map[string]any{key: "1"}}
	}
	bin := g.Encode()
	plugin := func(name string, configs ...hub.PluginConfigCheck) hub.PluginCheck {
		spec := filterSpec()
		spec.Capabilities = []v1alpha1.Capability{v1alpha1.CapabilityRandomRead}
		return checkPlugin(name, bin, spec, configs...)
	}
	plugins := []hub.PluginCheck{
		plugin("first", config("one", "a"), config("two", "s"), config("three", "a"), config("four", "s")),
		plugin("second", config("five", "s")),
	}
	type result struct {
		found []hub.PluginFinding
		err   error
	}
	clk, starts := clocktest.New(epoch()), make(tellingRand)
	// check returns the end of a check whose second start goes on.
	check := func(ctx context.Context) <-chan result {
		checked := make(chan result, 1)
		go func() {
			found, err := Checker{Clock: clk, Rand: starts}.Check(ctx, plugins)
			checked <- result{found, err}
		}()
		<-starts
		<-starts
		return checked
	}

	checked := check(t.Context())
	clk.Advance(startTimeout)
	<-starts
	clk.Advance(startTimeout)
	slow := func(plugin, policy, hint string) hub.PluginFinding {
		return hub.PluginFinding{
			Plugin: plugin, Policy: policy, Code: CodeConfigRejected, Path: diag.Path{diag.Field("spec"), diag.Field("config")},
			Message: fmt.Sprintf("Policy %q, Plugin %q: the filter did not start and take its configuration within 10 s", policy, plugin),
			Hint:    hint,
		}
	}
	want := []hub.PluginFinding{
		slow("first", "two", "Policies of this Plugin that are not checked after this one: 2"),
		slow("second", "five", ""),
	}
	if got := <-checked; got.err != nil || !reflect.DeepEqual(got.found, want) {
		t.Errorf("Check = %+v, %v, want %+v", got.found, got.err, want)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	checked = check(ctx)
	cancel()
	if got := <-checked; !errors.Is(got.err, context.Canceled) || !strings.Contains(got.err.Error(), `check Plugin "first" with the config of Policy "two"`) {
		t.Errorf("Check = %+v, %v, want the end of the check with the Plugin and the Policy", got.found, got.err)
	}
}
