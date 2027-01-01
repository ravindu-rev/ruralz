// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package pluginhost

import (
	"context"
	"errors"
	"fmt"

	"github.com/tetratelabs/wazero/api"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/pluginhost/proxywasm"
)

// pwCall is what a call into a filter has beside what every guest call has.
type pwCall struct {
	pi *pwInstance
	// own is the context that the call is for, and nil in a call for the root
	// context: the start, the timer and the end of an instance. x is its request and
	// ph the Phase it is in; without x the request is over.
	own *pwContext
	x   filter.Exchange
	ph  phase.Phase
	// root is the binding of a call for the root context.
	root *binding
	// starting is set while proxy_on_vm_start runs, which has the configuration of
	// the VM and not that of the Plugin.
	starting bool

	// on is the effective context, which the host functions act on: own, until the
	// filter names another one. nil is the root context.
	on *pwContext
	// lent tells that on waits with its request for the filter to go on, and that
	// this call holds its lock.
	lent bool

	// lines are the lines that the call is writing to the standard output and the
	// standard error, both for the effective context.
	lines [2]outputLine
}

// newFilterCall returns a call on pi for the context own, whose request is x in Phase
// ph. Both are nil in a call for the root context, for which b counts and logs.
func (p *pool) newFilterCall(ctx context.Context, pi *pwInstance, b *binding, own *pwContext, x filter.Exchange, ph phase.Phase) *call {
	c := &call{
		e: p.e, b: b, inst: pi.inst, reqCtx: ctx,
		pw: &pwCall{pi: pi, own: own, x: x, ph: ph, root: b},
	}
	c.act(ctx, own)
	return c
}

// serve makes own the context that the call is for from here on, and acts on it.
func (c *call) serve(ctx context.Context, own *pwContext) {
	c.act(ctx, nil)
	c.endLines(ctx) // act has ended none when the filter acts on the root context already.
	c.pw.own = own
	c.act(ctx, own)
}

// act makes pc the effective context; nil is the root context. A context whose
// request is not waiting has no request to act on, as its Phases run elsewhere. A line
// of output that the filter has begun is for the context that it leaves, so it ends
// while the call still has the request of that.
func (c *call) act(ctx context.Context, pc *pwContext) {
	w := c.pw
	if pc == w.on {
		return
	}
	c.endLines(ctx)
	if w.lent {
		w.on.mu.Unlock()
		w.lent = false
	}
	w.on, c.x, c.ph, c.b = pc, nil, 0, w.root
	switch pc {
	case nil:
	case w.own:
		c.x, c.ph, c.b = w.x, w.ph, pc.b
	default:
		c.b = pc.b
		pc.mu.Lock()
		if !pc.waiting {
			pc.mu.Unlock()
			return
		}
		w.lent = true
		c.x, c.ph = pc.x, pc.ph
	}
}

// inPhase reports whether the call acts on a request in a Phase.
func (c *call) inPhase() bool {
	if c.pw != nil {
		return c.x != nil
	}
	return !c.configuring
}

// filterFuncs returns the host functions of the proxy-wasm ABI, those of every
// version, since SDKs import what the version of their marker does not have
// (docs/architecture/05-wasm-plugin-system.md "Host functions of a filter"). Two
// functions of Emscripten come with them.
func filterFuncs() []hostFunc {
	var (
		none      capSet
		readMap   = none.add(capRequestHeadersRead).add(capRequestMetadataRead).add(capResponseHeadersRead)
		writeMap  = none.add(capRequestHeadersWrite).add(capResponseHeadersWrite)
		readBody  = none.add(capRequestBodyRead).add(capResponseBodyRead)
		writeBody = none.add(capRequestBodyWrite).add(capResponseBodyWrite)
	)
	n := func(k int) []api.ValueType {
		ts := make([]api.ValueType, k)
		for i := range ts {
			ts[i] = i32
		}
		return ts
	}
	type run = func(*call, api.Memory, []uint64) int32
	type runBack = func(context.Context, *call, api.Memory, []uint64) int32
	one := func(name string, params []api.ValueType, needs capability, fn run) hostFunc {
		return hostFunc{name: name, params: params, capability: needs, fn: fn}
	}
	picks := func(name string, params []api.ValueType, uses capSet, fn run) hostFunc {
		return hostFunc{name: name, params: params, capability: capNone, uses: uses, fn: fn}
	}
	gives := func(name string, params []api.ValueType, uses capSet, back runBack) hostFunc {
		return hostFunc{name: name, params: params, capability: capNone, uses: uses, back: back}
	}
	old := func(name string, fn run) hostFunc { // of 0.1.0, which gives it no result
		return hostFunc{name: name, capability: capNone, fn: fn, maybeVoid: true}
	}
	unserved := func(name string, params []api.ValueType, answer run) hostFunc {
		return hostFunc{name: name, params: params, capability: capNone, fn: answer, unserved: true}
	}
	return []hostFunc{
		one("proxy_log", n(3), capLogWrite, pwLog),
		picks("proxy_get_log_level", n(1), none, pwLogLevel),
		one("proxy_get_current_time_nanoseconds", n(1), capClockRead, pwCurrentTime),
		one("proxy_set_tick_period_milliseconds", n(1), capClockRead, pwSetTickPeriod),
		gives("proxy_get_configuration", n(2), none, pwGetConfiguration),
		gives("proxy_get_buffer_bytes", n(5), readBody, pwGetBuffer),
		picks("proxy_get_buffer_status", n(3), readBody, pwBufferStatus),
		picks("proxy_set_buffer_bytes", n(5), writeBody, pwSetBuffer),
		picks("proxy_get_header_map_size", n(2), readMap, pwMapSize),
		gives("proxy_get_header_map_pairs", n(3), readMap, pwGetMap),
		picks("proxy_set_header_map_pairs", n(3), writeMap, pwSetMap),
		gives("proxy_get_header_map_value", n(5), readMap, pwGetMapValue),
		picks("proxy_add_header_map_value", n(5), writeMap, pwAddMapValue),
		picks("proxy_replace_header_map_value", n(5), writeMap, pwReplaceMapValue),
		picks("proxy_remove_header_map_value", n(3), writeMap, pwRemoveMapValue),
		picks("proxy_continue_stream", n(1), none, pwContinueStream),
		one("proxy_close_stream", n(1), capResponseSend, pwCloseStream),
		old("proxy_continue_request", pwContinueRequest),
		old("proxy_continue_response", pwContinueResponse),
		old("proxy_clear_route_cache", pwNothing),
		gives("proxy_get_status", n(3), none, pwGetStatus),
		one("proxy_send_local_response", n(8), capResponseSend, pwSendLocalResponse),
		one("proxy_set_shared_data", n(5), capStateWrite, pwSetSharedData),
		{name: "proxy_get_shared_data", params: n(5), capability: capStateRead, back: pwGetSharedData},
		one("proxy_define_metric", n(4), capMetricsWrite, pwDefineMetric),
		one("proxy_record_metric", sig(i32, i64), capMetricsWrite, pwRecordMetric),
		one("proxy_increment_metric", sig(i32, i64), capMetricsWrite, pwIncrementMetric),
		one("proxy_get_metric", n(2), capMetricsWrite, pwGetMetric),
		gives("proxy_get_property", n(4), readMap, pwGetProperty),
		one("proxy_set_property", n(4), capContextUse, pwSetProperty),
		picks("proxy_call_foreign_function", n(6), none, pwForeignFunction),
		picks("proxy_set_effective_context", n(1), none, pwSetEffectiveContext),
		picks("proxy_done", nil, none, pwDone),
		unserved("proxy_http_call", nil, pwCannotCall),
		unserved("proxy_grpc_call", nil, pwCannotCall),
		unserved("proxy_grpc_stream", nil, pwCannotCall),
		unserved("proxy_grpc_send", nil, pwNotThere),
		unserved("proxy_grpc_cancel", nil, pwNotThere),
		unserved("proxy_grpc_close", nil, pwNotThere),
		unserved("proxy_register_shared_queue", n(3), pwRegisterQueue),
		unserved("proxy_resolve_shared_queue", nil, pwNotThere),
		unserved("proxy_enqueue_shared_queue", nil, pwNotThere),
		unserved("proxy_dequeue_shared_queue", nil, pwQueueEmpty),
		{name: "emscripten_notify_memory_growth", params: n(1), capability: capNone, fn: pwNothing, void: true},
		picks("pthread_equal", n(2), none, pwThreadEqual),
	}
}

// pwThreadEqual is pthread_equal of Emscripten: a filter has one thread.
func pwThreadEqual(_ *call, _ api.Memory, stack []uint64) int32 {
	if u32(stack, 0) == u32(stack, 1) {
		return 1
	}
	return 0
}

// pwNothing answers what has no effect here.
func pwNothing(*call, api.Memory, []uint64) int32 { return proxywasm.StatusOK }

// enterFilter runs f for a call into a filter. The functions that serve several
// things under one name check the Capability for what they are asked, on each call.
func (c *call) enterFilter(ctx context.Context, f hostFunc, m api.Memory, stack []uint64) int32 {
	switch {
	case f.capability != capNone && !c.may(f.name, f.capability):
		return proxywasm.StatusInternalFailure
	case f.back != nil:
		return f.back(ctx, c, m, stack)
	default:
		return f.fn(c, m, stack)
	}
}

// may reports whether the Policy has the Capability that the host function name needs
// now. Without it the call has failed (RZ-PLG-006), whatever the filter makes of the
// answer.
func (c *call) may(name string, needs capability) bool {
	if c.b.caps.has(needs) {
		return true
	}
	c.stick(errDenied, name+" needs the Capability "+needs.String()+", which the Plugin does not have")
	return false
}

// taken returns the n bytes at p of guest memory m in place, and false when they are
// not all inside it: a filter gets a status for a wrong pointer.
func taken(m api.Memory, p, n uint32) ([]byte, bool) {
	if n == 0 {
		return nil, true
	}
	return m.Read(p, n)
}

// inside reports whether the n bytes at each place lie inside guest memory m.
func inside(m api.Memory, n uint32, places ...uint32) bool {
	for _, p := range places {
		if uint64(p)+uint64(n) > uint64(m.Size()) {
			return false
		}
	}
	return true
}

// errAllocator is the failure of a filter's allocator, which ends the call.
var errAllocator = errors.New("the filter's allocator failed")

// give writes v into memory that the filter allocates for it, and where that is and
// how long it is to the places at and size. For nothing at all it allocates nothing.
func (c *call) give(ctx context.Context, m api.Memory, v []byte, at, size uint32) int32 {
	if !inside(m, 4, at, size) {
		return proxywasm.StatusInvalidMemoryAccess
	}
	var p uint32
	n := uint32(len(v)) //nolint:gosec // G115: a header block, a body or a configuration is far below 4 GiB.
	if n > 0 {
		if p = c.pw.pi.allocate(ctx, n); p == 0 || !inside(m, n, p) {
			return proxywasm.StatusInvalidMemoryAccess
		}
		c.copyBytes(view(m, p, n), v)
	}
	m.WriteUint32Le(at, p)
	m.WriteUint32Le(size, n)
	return proxywasm.StatusOK
}

// allocate returns n bytes of the filter's memory from its allocator, and 0 when it
// has none. An allocator that asks the host for something that needs memory again
// gets none, as it does not run twice at a time, and neither does a start function of
// the module itself, before which the host calls nothing. Its trap is that of the
// callback in which the host needed it.
func (pi *pwInstance) allocate(ctx context.Context, n uint32) uint32 {
	if pi.allocating || pi.allocator == nil {
		return 0
	}
	pi.allocating = true
	defer func() { pi.allocating = false }()
	res, err := pi.allocator.Call(ctx, uint64(n))
	if err != nil {
		panic(fmt.Errorf("%w: %w", errAllocator, err))
	}
	return uint32(res[0]) //nolint:gosec // G115: an i32 pointer is its low 32 bits.
}
