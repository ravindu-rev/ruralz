// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package pluginhost

import (
	"context"
	"errors"
	"fmt"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/pluginhost/proxywasm"
)

// hostFunc is one Host Function of Plugin ABI v1, or one WASI shim import:
// its signature, the one Capability it needs, the Phases it is valid in
// and whether rz_configure may call it
// (docs/architecture/05-wasm-plugin-system.md "Host Function table"). It is one
// function of the proxy-wasm ABI as well, which decides by itself when it is valid
// (docs/architecture/05-wasm-plugin-system.md "Host functions of a filter").
type hostFunc struct {
	name   string
	params []api.ValueType
	// capability is the Capability the import requests; capNone for a WASI
	// import that needs none.
	capability capability
	// phases are the Phases a Phase call may call it in.
	phases phase.Set
	// configure allows the call from rz_configure: log, clock, random and
	// crypto.
	configure bool
	// fn runs the function on the call's stack and returns its i32 result.
	fn func(c *call, m api.Memory, stack []uint64) int32
	// void marks a function without a result (proc_exit).
	void bool

	// The rest is for functions of the proxy-wasm ABI.

	// uses are the Capabilities that fn checks itself on each call, by what the
	// filter asks of it.
	uses capSet
	// back is fn for a function that calls the filter's allocator, in the context
	// of the call.
	back func(ctx context.Context, c *call, m api.Memory, stack []uint64) int32
	// maybeVoid links an import without a result too: the specification of 0.1.0
	// gives the function none, and the SDKs of that version one.
	maybeVoid bool
	// unserved marks a function that the adapter links and does not serve: fn only
	// gives the answer with which a filter goes on. One without params links under
	// any signature.
	unserved bool
}

const (
	i32 = api.ValueTypeI32
	i64 = api.ValueTypeI64
)

// sig returns a parameter list.
func sig(ts ...api.ValueType) []api.ValueType { return ts }

// Phase sets of the Host Function table.
func allPhases() phase.Set {
	var s phase.Set
	for p := phase.OnRequestHeaders; p < phase.Count; p++ {
		s = s.Add(p)
	}
	return s
}

// beforeCommit are the Phases before the response is committed: every
// request and response Phase through onResponse.
func beforeCommit() phase.Set {
	return phase.Of(phase.OnRequestHeaders, phase.OnRequestBody, phase.OnRoute, phase.OnUpstreamRequest,
		phase.OnUpstreamResponseHeaders, phase.OnUpstreamResponseBody, phase.OnResponse)
}

// abiFuncs returns the Host Functions of the ruralz.plugin.v1 module, in
// the table's order. Each needs exactly one Capability; nothing is
// ambient.
func abiFuncs() []hostFunc {
	all := allPhases()
	reqWrite := phase.Of(phase.OnRequestHeaders, phase.OnRequestBody, phase.OnUpstreamRequest)
	respRead := phase.Of(phase.OnUpstreamResponseHeaders, phase.OnUpstreamResponseBody, phase.OnResponse, phase.OnLog, phase.OnChunk)
	respWrite := phase.Of(phase.OnUpstreamResponseHeaders, phase.OnUpstreamResponseBody, phase.OnResponse)
	send := phase.Of(phase.OnRequestHeaders, phase.OnRequestBody, phase.OnRoute, phase.OnUpstreamRequest)
	ctxSet := all &^ phase.Of(phase.OnLog)
	stateIncr := beforeCommit().Add(phase.OnLog)
	return []hostFunc{
		{name: "log", params: sig(i32, i32, i32), capability: capLogWrite, phases: all, configure: true, fn: hostLog},
		{name: "clock_now", params: sig(i32), capability: capClockRead, phases: all, configure: true, fn: hostClockNow},
		{name: "random_bytes", params: sig(i32, i32), capability: capRandomRead, phases: all, configure: true, fn: hostRandomBytes},
		{name: "request_info", params: sig(i32, i32, i32), capability: capRequestMetadataRead, phases: all, fn: hostRequestInfo},
		{name: "request_header_get", params: sig(i32, i32, i32, i32), capability: capRequestHeadersRead, phases: all, fn: hostRequestHeaderGet},
		{name: "request_headers_list", params: sig(i32, i32), capability: capRequestHeadersRead, phases: all, fn: hostRequestHeadersList},
		{name: "request_header_set", params: sig(i32, i32, i32, i32), capability: capRequestHeadersWrite, phases: reqWrite, fn: hostRequestHeaderSet},
		{name: "request_header_remove", params: sig(i32, i32), capability: capRequestHeadersWrite, phases: reqWrite, fn: hostRequestHeaderRemove},
		{name: "request_body_read", params: sig(i64, i32, i32), capability: capRequestBodyRead, phases: phase.Of(phase.OnRequestBody), fn: hostRequestBodyRead},
		{name: "request_body_replace", params: sig(i32, i32), capability: capRequestBodyWrite, phases: phase.Of(phase.OnRequestBody), fn: hostRequestBodyReplace},
		{name: "consumer_info", params: sig(i32, i32, i32), capability: capConsumerRead, phases: all, fn: hostConsumerInfo},
		{name: "response_header_get", params: sig(i32, i32, i32, i32), capability: capResponseHeadersRead, phases: respRead, fn: hostResponseHeaderGet},
		{name: "response_header_set", params: sig(i32, i32, i32, i32), capability: capResponseHeadersWrite, phases: respWrite, fn: hostResponseHeaderSet},
		{name: "response_body_read", params: sig(i64, i32, i32), capability: capResponseBodyRead, phases: phase.Of(phase.OnUpstreamResponseBody), fn: hostResponseBodyRead},
		{name: "response_body_replace", params: sig(i32, i32), capability: capResponseBodyWrite, phases: phase.Of(phase.OnUpstreamResponseBody), fn: hostResponseBodyReplace},
		{name: "response_send", params: sig(i32, i32, i32), capability: capResponseSend, phases: send, fn: hostResponseSend},
		{name: "chunk_read", params: sig(i32, i32, i32), capability: capStreamRead, phases: phase.Of(phase.OnChunk), fn: hostChunkRead},
		{name: "chunk_replace", params: sig(i32, i32), capability: capStreamWrite, phases: phase.Of(phase.OnChunk), fn: hostChunkReplace},
		{name: "context_get", params: sig(i32, i32, i32, i32), capability: capContextUse, phases: all, fn: hostContextGet},
		{name: "context_set", params: sig(i32, i32, i32, i32), capability: capContextUse, phases: ctxSet, fn: hostContextSet},
		{name: "state_get", params: sig(i32, i32, i32, i32), capability: capStateRead, phases: beforeCommit(), fn: hostStateGet},
		{name: "state_incr", params: sig(i32, i32, i64, i64, i32), capability: capStateWrite, phases: stateIncr, fn: hostStateIncr},
		{name: "metric_add", params: sig(i32, i32, i64), capability: capMetricsWrite, phases: all, fn: hostMetricAdd},
		{name: "crypto_digest", params: sig(i32, i32, i32, i32, i32), capability: capCryptoUse, phases: all, configure: true, fn: hostCryptoDigest},
		{name: "crypto_hmac", params: sig(i32, i32, i32, i32, i32, i32, i32), capability: capCryptoUse, phases: all, configure: true, fn: hostCryptoHMAC},
		{name: "crypto_key_sign", params: sig(i32, i32, i32, i32, i32), capability: capCryptoUse, phases: all, configure: true, fn: hostCryptoKeySign},
		{name: "crypto_key_verify", params: sig(i32, i32, i32, i32, i32), capability: capCryptoUse, phases: all, configure: true, fn: hostCryptoKeyVerify},
		{name: "crypto_key_hmac", params: sig(i32, i32, i32, i32, i32), capability: capCryptoUse, phases: all, configure: true, fn: hostCryptoKeyHMAC},
	}
}

// hostFuncs returns what a guest of abi may import from module; nil for a module
// that the host does not have.
func hostFuncs(abi guestABI, module string) []hostFunc {
	switch {
	case abi == guestNative && module == abiModule:
		return abiFuncs()
	case abi == guestNative && module == wasiModule:
		return nativeWASIFuncs()
	case abi == guestFilter && module == filterModule:
		return filterFuncs()
	case abi == guestFilter && (module == wasiModule || module == wasiUnstable):
		return filterWASIFuncs()
	default:
		return nil
	}
}

// lookupImport returns the Host Function that an import of a guest of abi names,
// by module and name.
func lookupImport(abi guestABI, module, name string) (hostFunc, bool) {
	for _, f := range hostFuncs(abi, module) {
		if f.name == name {
			return f, true
		}
	}
	return hostFunc{}, false
}

// signature returns f's signature as value type bytes, as the structure
// check reads an import's.
func (f hostFunc) signature() funcType {
	t := funcType{params: make([]byte, len(f.params))}
	copy(t.params, f.params)
	if !f.void {
		t.results = []byte{valI32}
	}
	return t
}

// links reports whether an import of signature t can be linked to f.
func (f hostFunc) links(t funcType) bool {
	want := f.signature()
	switch {
	case f.unserved && f.params == nil:
		for _, p := range t.params {
			if p != valI32 && p != valI64 {
				return false
			}
		}
		return string(t.results) == string(want.results)
	case f.maybeVoid && len(t.results) == 0:
		return string(t.params) == string(want.params)
	default:
		return t.equal(want.params, want.results)
	}
}

// as returns f with the signature t, which it links.
func (f hostFunc) as(t funcType) hostFunc {
	f.params = append([]api.ValueType(nil), t.params...)
	f.void = len(t.results) == 0
	return f
}

// errNoCall reports a Host Function call outside any guest call, such as
// from a start function: the host traps the guest.
var errNoCall = errors.New("pluginhost: Host Function called outside a Phase call or rz_configure")

// errOutOfBounds reports a guest pointer and length outside its linear
// memory: the host traps the guest, never itself.
var errOutOfBounds = errors.New("pluginhost: guest buffer out of bounds")

// instantiateHost instantiates in rt the host modules that the guest of info
// imports from, each with the functions that it imports, under the signatures by
// which it does. checkArtifact has accepted the imports.
func instantiateHost(ctx context.Context, rt wazero.Runtime, info *moduleInfo) error {
	type function struct{ module, name string }
	abi := guestABIOf(info)
	builders := map[string]wazero.HostModuleBuilder{}
	var order []string
	linked := map[function]bool{}
	for _, im := range info.imports {
		id := function{im.module, im.name}
		if linked[id] {
			continue
		}
		linked[id] = true
		f, ok := lookupImport(abi, im.module, im.name)
		if !ok {
			return fmt.Errorf("the host does not implement %s.%s", im.module, im.name)
		}
		b := builders[im.module]
		if b == nil {
			b = rt.NewHostModuleBuilder(im.module)
			builders[im.module] = b
			order = append(order, im.module)
		}
		f = f.as(im.typ)
		b.NewFunctionBuilder().WithGoModuleFunction(gate(f), f.params, f.resultTypes()).WithName(f.name).Export(f.name)
	}
	for _, name := range order {
		if _, err := builders[name].Instantiate(ctx); err != nil {
			return err
		}
	}
	return nil
}

// resultTypes returns f's results: i32, none for a void function.
func (f hostFunc) resultTypes() []api.ValueType {
	if f.void {
		return nil
	}
	return []api.ValueType{i32}
}

// gate wraps f with the checks every import passes before its body runs
// (docs/architecture/05-wasm-plugin-system.md "Contract"): the call budget,
// the Capability (re-checked on every call), rz_configure's subset and the
// Phase. ERR_BUDGET, ERR_DENIED and ERR_PHASE are sticky: the call then
// fails with RZ-PLG-006 whatever the guest returns.
func gate(f hostFunc) api.GoModuleFunc {
	return func(ctx context.Context, mod api.Module, stack []uint64) {
		c, _ := ctx.Value(callKey{}).(*call)
		if c == nil {
			panic(errNoCall)
		}
		r := c.enter(ctx, f, mod.Memory(), stack)
		if !f.void {
			stack[0] = uint64(uint32(r)) //nolint:gosec // G115: an i32 result travels as its bit pattern.
		}
	}
}

// enter runs f for c after the checks, and ends a call past its deadline, and a
// start that nobody waits for: a guest without a loop goes from one Host Function
// to the next uninterrupted. The start of a filter makes as many calls as it
// needs, since no request waits for it.
func (c *call) enter(ctx context.Context, f hostFunc, m api.Memory, stack []uint64) int32 {
	if c.timer != nil && c.timer.fired.Load() || c.unwanted() {
		panic(errOverdue)
	}
	c.hostCalls++
	if c.hostCalls > callBudget && (c.pw == nil || !c.configuring) {
		return c.stick(errBudget, "the call made more than the Host Function call budget")
	}
	if c.pw != nil {
		return c.enterFilter(ctx, f, m, stack)
	}
	if f.capability != capNone && !c.b.caps.has(f.capability) {
		return c.stick(errDenied, "the Capability "+f.capability.String()+" is not granted")
	}
	if c.configuring {
		if !f.configure {
			return c.stick(errPhase, f.name+" is not available to rz_configure")
		}
	} else if !c.validPhase(f) {
		return c.stick(errPhase, f.name+" is not valid in "+c.ph.String())
	}
	return f.fn(c, m, stack)
}

// validPhase reports whether f may run in c's Phase: its table Phases, and
// for consumer_info the Phases after the auth Filter class, so not
// onRequestHeaders for a Policy of class cors or auth.
func (c *call) validPhase(f hostFunc) bool {
	if !f.phases.Has(c.ph) {
		return false
	}
	if f.capability == capConsumerRead && c.ph == phase.OnRequestHeaders {
		return c.b.class > phase.ClassAuth
	}
	return true
}

// stick records a sticky error, the first one winning, and returns what the
// guest gets for it: the error itself, and a filter StatusInternalFailure, since
// the proxy-wasm ABI has no number for any of them.
func (c *call) stick(code int32, why string) int32 {
	if c.sticky == 0 {
		c.sticky, c.stickyWhy = code, why
	}
	if c.pw != nil {
		return proxywasm.StatusInternalFailure
	}
	return code
}

// view returns the n bytes at p of guest memory m in place. The guest does not
// run during a Host Function, so nothing changes them until that returns. The
// host never retains guest pointers: a Host Function copies what it keeps, once
// it knows that this is not too much. A range outside the memory traps the guest.
func view(m api.Memory, p, n uint32) []byte {
	if n == 0 {
		return nil
	}
	b, ok := m.Read(p, n)
	if !ok {
		panic(errOutOfBounds)
	}
	return b
}

// text returns a copy of the n bytes at p of guest memory m, a text for which most
// bytes are the limit. Of one that is longer it has one byte more than that, which
// is what a check of its length needs.
func text(m api.Memory, p, n uint32, most int) string {
	b := view(m, p, n)
	return string(b[:min(len(b), most+1)])
}

// kept returns a copy of parts, one behind the other, that outlives the call, as
// guest memory does not, and how many bytes of the buffer budget it holds: they are
// reserved before the copy is made, and given back when the deadline ends it. The
// error is the budget's, which has no room for it.
func (c *call) kept(parts ...[]byte) ([]byte, int64, error) {
	n := 0
	for _, b := range parts {
		n += len(b)
	}
	held := jsonval.AllocSize(int64(n), false)
	if err := c.x.Reserve(held); err != nil {
		return nil, 0, err
	}
	whole := false
	defer func() {
		if !whole {
			c.x.Release(held)
		}
	}()
	out := make([]byte, n)
	rest := out
	for _, b := range parts {
		c.copyBytes(rest, b)
		rest = rest[len(b):]
	}
	whole = true
	return out, held, nil
}

// checkRange traps the guest when [o, o+n) is outside memory m.
func checkRange(m api.Memory, o, n uint32) {
	if uint64(o)+uint64(n) > uint64(m.Size()) {
		panic(errOutOfBounds)
	}
}

// output writes v to the guest buffer (o, cap) and returns len(v): above
// cap nothing is written, so the guest retries with a larger buffer. The
// whole buffer must lie in memory, written or not.
func output[T string | []byte](c *call, m api.Memory, o, capacity uint32, v T) int32 {
	checkRange(m, o, capacity)
	c.work(len(v))
	if len(v) <= int(capacity) {
		copy(view(m, o, uint32(len(v))), v) //nolint:gosec // G115: v is no longer than the buffer.
	}
	return lenResult(len(v))
}

// partial writes as much of v as fits in (o, cap) and returns the bytes
// written: body and chunk reads, which stream through a fixed buffer.
func (c *call) partial(m api.Memory, o, capacity uint32, v []byte) int32 {
	checkRange(m, o, capacity)
	buf := view(m, o, capacity)
	n := min(len(v), len(buf))
	c.copyBytes(buf, v[:n])
	return lenResult(n)
}

// lenResult returns a length as an i32 result; a length past the i32
// range, impossible within linear memory limits, is ERR_LIMIT.
func lenResult(n int) int32 {
	if n > 1<<31-1 {
		return errLimit
	}
	return int32(n) //nolint:gosec // G115: n is checked against the i32 range.
}

// u32 returns stack slot i as an unsigned i32 argument.
func u32(stack []uint64, i int) uint32 { return uint32(stack[i]) } //nolint:gosec // G115: an i32 argument is its low 32 bits.

// s32 returns the first stack slot as a signed i32 argument: every signed
// i32 argument of the ABI, a level, a field, a status, an algorithm or a
// key handle, comes first.
func s32(stack []uint64) int32 { return int32(uint32(stack[0])) } //nolint:gosec // G115: an i32 argument is its low 32 bits.

// s64 returns stack slot i as a signed i64 argument.
func s64(stack []uint64, i int) int64 { return int64(stack[i]) } //nolint:gosec // G115: an i64 argument is its bit pattern.
