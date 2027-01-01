// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package pluginhost

import (
	"context"
	"log/slog"
	"time"

	"github.com/tetratelabs/wazero/api"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/pluginhost/proxywasm"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// pwLog is proxy_log(level, p, l): one guest log line. The Node has no level below
// debug and none above error.
func pwLog(c *call, m api.Memory, stack []uint64) int32 {
	level, p, l := u32(stack, 0), u32(stack, 1), u32(stack, 2)
	if level > proxywasm.LevelCritical {
		return proxywasm.StatusBadArgument
	}
	msg, ok := taken(m, p, l)
	if !ok {
		return proxywasm.StatusInvalidMemoryAccess
	}
	to := levelInfo
	switch level {
	case proxywasm.LevelTrace, proxywasm.LevelDebug:
		to = levelDebug
	case proxywasm.LevelWarn:
		to = levelWarn
	case proxywasm.LevelError, proxywasm.LevelCritical:
		to = levelError
	}
	c.guestLog(c.reqCtx, to, msg[:min(len(msg), logMessageBytes)], len(msg) > logMessageBytes)
	return proxywasm.StatusOK
}

// pwLogLevel is proxy_get_log_level(out): the lowest level that the Node writes.
func pwLogLevel(c *call, m api.Memory, stack []uint64) int32 {
	out := u32(stack, 0)
	if !inside(m, 4, out) {
		return proxywasm.StatusInvalidMemoryAccess
	}
	level := proxywasm.LevelError
	for _, l := range []struct {
		node   slog.Level
		filter uint32
	}{
		{slog.LevelDebug, proxywasm.LevelDebug},
		{slog.LevelInfo, proxywasm.LevelInfo},
		{slog.LevelWarn, proxywasm.LevelWarn},
	} {
		if c.b.logger.Enabled(c.logContext(c.reqCtx), l.node) {
			level = l.filter
			break
		}
	}
	m.WriteUint32Le(out, level)
	return proxywasm.StatusOK
}

// pwCurrentTime is proxy_get_current_time_nanoseconds(out).
func pwCurrentTime(c *call, m api.Memory, stack []uint64) int32 {
	out := u32(stack, 0)
	if !inside(m, 8, out) {
		return proxywasm.StatusInvalidMemoryAccess
	}
	m.WriteUint64Le(out, uint64(c.e.clk.Now().UnixNano()))
	return proxywasm.StatusOK
}

// pwSetTickPeriod is proxy_set_tick_period_milliseconds(ms): the timer of the
// instance, whatever context asks for it. 0 stops it, and a period below the
// shortest one is the shortest.
func pwSetTickPeriod(c *call, _ api.Memory, stack []uint64) int32 {
	period := time.Duration(u32(stack, 0)) * time.Millisecond
	if period > 0 {
		period = max(period, tickMinimum)
	}
	c.pw.pi.setPeriod(period)
	return proxywasm.StatusOK
}

// pwGetConfiguration is proxy_get_configuration(at, size) of 0.1.0: the
// configuration of the VM, which is empty, in proxy_on_vm_start, and that of the
// Plugin later.
func pwGetConfiguration(ctx context.Context, c *call, m api.Memory, stack []uint64) int32 {
	var v []byte
	if !c.pw.starting {
		v = c.inst.p.config
	}
	return c.give(ctx, m, v, u32(stack, 0), u32(stack, 1))
}

// buffer returns what the host function name reads in, or, with write, changes in a
// buffer of a filter. A body is there in its own callback only.
func (c *call) buffer(name string, id uint32, write bool) ([]byte, int32) {
	var (
		read, change capability
		in           phase.Set
	)
	switch id {
	case proxywasm.BufferRequestBody:
		read, change, in = capRequestBodyRead, capRequestBodyWrite, phase.Of(phase.OnRequestBody)
	case proxywasm.BufferResponseBody:
		read, change, in = capResponseBodyRead, capResponseBodyWrite, phase.Of(phase.OnUpstreamResponseBody)
	case proxywasm.BufferVMConfiguration, proxywasm.BufferPluginConfiguration:
		switch {
		case write:
			return nil, proxywasm.StatusBadArgument
		case id == proxywasm.BufferPluginConfiguration:
			return c.inst.p.config, proxywasm.StatusOK
		default:
			return nil, proxywasm.StatusOK
		}
	case proxywasm.BufferDownstreamData, proxywasm.BufferUpstreamData, proxywasm.BufferHTTPCallResponseBody,
		proxywasm.BufferGRPCCallMessage, proxywasm.BufferForeignFunctionArguments:
		return nil, proxywasm.StatusNotFound
	default:
		return nil, proxywasm.StatusBadArgument
	}
	needs := read
	if write {
		needs = change
	}
	if !c.may(name, needs) {
		return nil, proxywasm.StatusInternalFailure
	}
	if c.x == nil || !in.Has(c.ph) {
		return nil, proxywasm.StatusNotFound
	}
	b, err := c.x.Message().Body(c.reqCtx)
	if err != nil {
		return nil, proxywasm.StatusNotFound
	}
	return b, proxywasm.StatusOK
}

// pwGetBuffer is proxy_get_buffer_bytes(buffer, start, max, at, size): the bytes from
// start on, no more than max; none behind the end.
func pwGetBuffer(ctx context.Context, c *call, m api.Memory, stack []uint64) int32 {
	start, most, at, size := uint64(u32(stack, 1)), uint64(u32(stack, 2)), u32(stack, 3), u32(stack, 4)
	b, status := c.buffer("proxy_get_buffer_bytes", u32(stack, 0), false)
	if status != proxywasm.StatusOK {
		return status
	}
	n := uint64(len(b))
	start = min(start, n)
	return c.give(ctx, m, b[start:min(start+most, n)], at, size)
}

// pwBufferStatus is proxy_get_buffer_status(buffer, size, flags): the length of a
// buffer. It has no flags.
func pwBufferStatus(c *call, m api.Memory, stack []uint64) int32 {
	size, flags := u32(stack, 1), u32(stack, 2)
	b, status := c.buffer("proxy_get_buffer_status", u32(stack, 0), false)
	switch {
	case status != proxywasm.StatusOK:
		return status
	case !inside(m, 4, size, flags):
		return proxywasm.StatusInvalidMemoryAccess
	}
	m.WriteUint32Le(size, uint32(len(b))) //nolint:gosec // G115: a body is far below 4 GiB.
	m.WriteUint32Le(flags, 0)
	return proxywasm.StatusOK
}

// pwSetBuffer is proxy_set_buffer_bytes(buffer, start, size, p, l): the l bytes at p
// take the place of the size bytes from start on. So they go ahead of a body with 0
// and 0, and behind it with a start past its end. A body over its limit, or one that
// the buffer budget has no room for, is StatusInternalFailure and stays as it was.
func pwSetBuffer(c *call, m api.Memory, stack []uint64) int32 {
	id, start, size := u32(stack, 0), uint64(u32(stack, 1)), uint64(u32(stack, 2))
	old, status := c.buffer("proxy_set_buffer_bytes", id, true)
	if status != proxywasm.StatusOK {
		return status
	}
	v, ok := taken(m, u32(stack, 3), u32(stack, 4))
	if !ok {
		return proxywasm.StatusInvalidMemoryAccess
	}
	n := uint64(len(old))
	start = min(start, n)
	head, tail := old[:start], old[min(start+size, n):]
	length := int64(len(head) + len(v) + len(tail))
	limit := c.b.limits.MaxRequestBodyBytes
	if id == proxywasm.BufferResponseBody {
		limit = c.b.limits.MaxResponseBodyBytes
		if leg := c.x.Leg(); leg != nil && leg.MaxBodyBytes > 0 {
			limit = leg.MaxBodyBytes
		}
	}
	if limit > 0 && length > limit {
		return proxywasm.StatusInternalFailure
	}
	b, held, err := c.kept(head, v, tail)
	if err != nil {
		return proxywasm.StatusInternalFailure
	}
	if c.x.Message().SetReservedBody(c.reqCtx, b, held) != nil {
		c.x.Release(held)
		return proxywasm.StatusInternalFailure
	}
	return proxywasm.StatusOK
}

// pwContinueStream is proxy_continue_stream(stream).
func pwContinueStream(c *call, _ api.Memory, stack []uint64) int32 {
	return c.goOn(u32(stack, 0))
}

// pwContinueRequest and pwContinueResponse are what 0.1.0 has instead.
func pwContinueRequest(c *call, _ api.Memory, _ []uint64) int32 {
	return c.goOn(proxywasm.StreamRequest)
}

func pwContinueResponse(c *call, _ api.Memory, _ []uint64) int32 {
	return c.goOn(proxywasm.StreamResponse)
}

// goOn ends the pause of the effective context in a direction, also one that the
// callback in progress is about to ask for. There is nothing to end for a request
// that does not wait.
func (c *call) goOn(stream uint32) int32 {
	pc := c.pw.on
	switch stream {
	case proxywasm.StreamRequest, proxywasm.StreamResponse:
	case proxywasm.StreamDownstream, proxywasm.StreamUpstream:
		return proxywasm.StatusOK // A request has no stream of a connection that could wait.
	default:
		return proxywasm.StatusBadArgument
	}
	if pc == nil {
		return proxywasm.StatusBadArgument
	}
	if c.x != nil && c.ph.CanShortCircuit() == (stream == proxywasm.StreamRequest) {
		pc.resumed = true
		pc.awake()
	}
	return proxywasm.StatusOK
}

// pwCloseStream is proxy_close_stream(stream): the client gets an answer without a
// body, as the Node has no response that it only breaks off: 403 for a request and
// 502 in the place of a response.
func pwCloseStream(c *call, _ api.Memory, stack []uint64) int32 {
	stream := u32(stack, 0)
	switch stream {
	case proxywasm.StreamRequest, proxywasm.StreamResponse:
	case proxywasm.StreamDownstream, proxywasm.StreamUpstream:
		return proxywasm.StatusOK // A request has no stream of a connection to close.
	default:
		return proxywasm.StatusBadArgument
	}
	if !c.answers() || c.ph.CanShortCircuit() != (stream == proxywasm.StreamRequest) {
		return proxywasm.StatusBadArgument
	}
	status := closedRequest
	if stream == proxywasm.StreamResponse {
		status = closedResponse
	}
	c.answer(&filter.Response{Status: status}, 0)
	return proxywasm.StatusOK
}

// answers reports whether the effective context can answer its request now: in a
// Phase before the response is committed, and once.
func (c *call) answers() bool {
	return c.x != nil && beforeCommit().Has(c.ph) && c.pw.on.sent == nil
}

// answer makes r, whose body holds held bytes of the buffer budget, the answer of the
// effective context.
func (c *call) answer(r *filter.Response, held int64) {
	pc := c.pw.on
	pc.sent, pc.held = r, held
	pc.awake()
}

// pwSendLocalResponse is proxy_send_local_response(status, details, body, headers,
// grpcStatus): the answer that ends the request, or takes the place of its response.
// The details are for the logs of another host, and nobody reads them here. A gRPC
// call with a status of its own gets that, with the body as its message.
func pwSendLocalResponse(c *call, m api.Memory, stack []uint64) int32 {
	status, grpcStatus := s32(stack), int32(u32(stack, 7)) //nolint:gosec // G115: an i32 argument is its bit pattern.
	_, readable := taken(m, u32(stack, 1), u32(stack, 2))
	body, hasBody := taken(m, u32(stack, 3), u32(stack, 4))
	pairs, hasPairs := taken(m, u32(stack, 5), u32(stack, 6))
	if !readable || !hasBody || !hasPairs {
		return proxywasm.StatusInvalidMemoryAccess
	}
	fields, err := proxywasm.ReadFields(pairs, mapEntries)
	if err != nil || !c.answers() || status < 200 || status > 599 {
		return proxywasm.StatusBadArgument
	}
	r := &filter.Response{Status: int(status)}
	if r.Header = c.answerHeader(fields); r.Header == nil {
		return proxywasm.StatusBadArgument
	}
	if media, call := mediaOfCall(c.requestHeader()); call && grpcStatus >= 0 {
		answerGRPC(r, media, grpcStatus, body)
		c.answer(r, 0)
		return proxywasm.StatusOK
	}
	var held int64
	if len(body) > 0 {
		if r.Body, held, err = c.kept(body); err != nil {
			return proxywasm.StatusInternalFailure
		}
	}
	c.answer(r, held)
	return proxywasm.StatusOK
}

// pwGetStatus is proxy_get_status(code, at, size): the status of the outbound call
// whose answer a callback reads, and OK without one, as here always.
func pwGetStatus(ctx context.Context, c *call, m api.Memory, stack []uint64) int32 {
	code := u32(stack, 0)
	if !inside(m, 4, code) {
		return proxywasm.StatusInvalidMemoryAccess
	}
	if status := c.give(ctx, m, nil, u32(stack, 1), u32(stack, 2)); status != proxywasm.StatusOK {
		return status
	}
	m.WriteUint32Le(code, 0)
	return proxywasm.StatusOK
}

// pwSetSharedData is proxy_set_shared_data(key, value, cas).
func pwSetSharedData(c *call, m api.Memory, stack []uint64) int32 {
	key, hasKey := taken(m, u32(stack, 0), u32(stack, 1))
	value, hasValue := taken(m, u32(stack, 2), u32(stack, 3))
	if !hasKey || !hasValue {
		return proxywasm.StatusInvalidMemoryAccess
	}
	c.work(len(key))
	if len(value) <= proxywasm.SharedDataBytes { // Nothing keeps a longer one.
		kept := make([]byte, len(value))
		c.copyBytes(kept, value)
		value = kept
	}
	shared := c.inst.p.pw.shared
	status := shared.data.Set(key, value, u32(stack, 4))
	if status == proxywasm.StatusInternalFailure && shared.full.CompareAndSwap(false, true) {
		keys, size := shared.data.Len()
		c.e.log.LogAttrs(c.logContext(c.reqCtx), slog.LevelWarn, "plugin shared data is full",
			slog.String(catalog.KeyPolicy, c.b.policy), slog.String(catalog.KeyPlugin, c.b.plugin),
			slog.Int(catalog.KeyCount, keys), slog.Int(catalog.KeyBytes, size))
	}
	return status
}

// pwGetSharedData is proxy_get_shared_data(key, at, size, cas).
func pwGetSharedData(ctx context.Context, c *call, m api.Memory, stack []uint64) int32 {
	key, ok := taken(m, u32(stack, 0), u32(stack, 1))
	out := u32(stack, 4)
	if !ok || !inside(m, 4, out) {
		return proxywasm.StatusInvalidMemoryAccess
	}
	c.work(len(key))
	value, cas, ok := c.inst.p.pw.shared.data.Get(key)
	if !ok {
		return proxywasm.StatusNotFound
	}
	if status := c.give(ctx, m, value, u32(stack, 2), u32(stack, 3)); status != proxywasm.StatusOK {
		return status
	}
	m.WriteUint32Le(out, cas)
	return proxywasm.StatusOK
}

// pwDefineMetric is proxy_define_metric(type, name, out).
func pwDefineMetric(c *call, m api.Memory, stack []uint64) int32 {
	name, ok := taken(m, u32(stack, 1), u32(stack, 2))
	out := u32(stack, 3)
	if !ok || !inside(m, 4, out) {
		return proxywasm.StatusInvalidMemoryAccess
	}
	id, status := c.inst.p.pw.metrics.Define(u32(stack, 0), name)
	if status == proxywasm.StatusOK {
		m.WriteUint32Le(out, id)
	}
	return status
}

// count adds n to the guest event of the counter name: the 17th event of the Policy
// and every later one stay inside the filter.
func (c *call) count(name string, n uint64) {
	if n == 0 {
		return
	}
	if event := proxywasm.EventName(name); c.b.events.bind(event) {
		c.b.tel.guestEvent(c.stripe(), event, n)
	}
}

// pwIncrementMetric is proxy_increment_metric(metric, delta).
func pwIncrementMetric(c *call, _ api.Memory, stack []uint64) int32 {
	name, n, status := c.inst.p.pw.metrics.Increment(u32(stack, 0), s64(stack, 1))
	c.count(name, n)
	return status
}

// pwRecordMetric is proxy_record_metric(metric, value).
func pwRecordMetric(c *call, _ api.Memory, stack []uint64) int32 {
	name, n, status := c.inst.p.pw.metrics.Record(u32(stack, 0), stack[1])
	c.count(name, n)
	return status
}

// pwGetMetric is proxy_get_metric(metric, out).
func pwGetMetric(c *call, m api.Memory, stack []uint64) int32 {
	out := u32(stack, 1)
	if !inside(m, 8, out) {
		return proxywasm.StatusInvalidMemoryAccess
	}
	v, status := c.inst.p.pw.metrics.Get(u32(stack, 0))
	if status == proxywasm.StatusOK {
		m.WriteUint64Le(out, v)
	}
	return status
}

// pwForeignFunction is proxy_call_foreign_function: the Node has no function of its
// own to offer.
func pwForeignFunction(_ *call, m api.Memory, stack []uint64) int32 {
	if _, ok := taken(m, u32(stack, 0), u32(stack, 1)); !ok {
		return proxywasm.StatusInvalidMemoryAccess
	}
	return proxywasm.StatusNotFound
}

// The Node serves no outbound call and no shared queue, and the functions for them say
// so by a status that every SDK gives to the filter, which then decides: on one that it
// does not expect of a function, the SDK for Rust ends the instance
// (docs/architecture/05-wasm-plugin-system.md "Host functions of a filter").

// pwCannotCall answers that a call or a stream to another service cannot be made.
func pwCannotCall(*call, api.Memory, []uint64) int32 { return proxywasm.StatusInternalFailure }

// pwNotThere answers that there is no such call, stream or queue.
func pwNotThere(*call, api.Memory, []uint64) int32 { return proxywasm.StatusNotFound }

// emptyQueue is the number of every shared queue that a filter registers.
const emptyQueue = 1

// pwRegisterQueue is proxy_register_shared_queue(name, at): the ABI has no status by
// which that could fail, so the filter gets the number of a queue that stays empty.
func pwRegisterQueue(_ *call, m api.Memory, stack []uint64) int32 {
	if _, ok := taken(m, u32(stack, 0), u32(stack, 1)); !ok || !m.WriteUint32Le(u32(stack, 2), emptyQueue) {
		return proxywasm.StatusInvalidMemoryAccess
	}
	return proxywasm.StatusOK
}

// pwQueueEmpty answers that nothing waits in a shared queue.
func pwQueueEmpty(*call, api.Memory, []uint64) int32 { return proxywasm.StatusEmpty }

// pwSetEffectiveContext is proxy_set_effective_context(context).
func pwSetEffectiveContext(c *call, _ api.Memory, stack []uint64) int32 {
	id := u32(stack, 0)
	if id <= rootContext {
		c.act(c.reqCtx, nil)
		return proxywasm.StatusOK
	}
	pc := c.pw.pi.contexts[id]
	if pc == nil {
		return proxywasm.StatusBadArgument
	}
	c.act(c.reqCtx, pc)
	return proxywasm.StatusOK
}

// pwDone is proxy_done: the filter has finished with a context for which
// proxy_on_done returned false. The host did not wait for that.
func pwDone(c *call, _ api.Memory, _ []uint64) int32 {
	pc := c.pw.on
	if pc == nil || !pc.deferred {
		return proxywasm.StatusNotFound
	}
	pc.deferred = false
	return proxywasm.StatusOK
}
