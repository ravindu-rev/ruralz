// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package pluginhosttest

import (
	"encoding/binary"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// FilterModule is the module from which a guest of the proxy-wasm ABI imports.
const FilterModule = "env"

// Filter is a guest of the proxy-wasm ABI under construction, called a filter: the
// marker of its version, a memory of four pages, an allocator, and the callbacks that a
// test gives it. Every callback and every start function first writes its name and its
// arguments to the trace, which a test reads from the memory of the filter. Its
// signatures are those of the specification and no table of the host.
//
// The memory holds cells from 64 on, constant data from 16 KiB on, the trace from
// 64 KiB on and what the allocator gives from 128 KiB on, where it starts over once it
// is at the end.
type Filter struct {
	M Module
	// Markers are the exports that name the version; NewFilter sets the one of its
	// version.
	Markers []string
	// Allocator is the export by which the host gets memory: proxy_on_memory_allocate,
	// unless the test changes it. "" exports none.
	Allocator string

	version            string
	funcs              map[string]uint32
	exports            map[string]uint32
	cell, data         uint32
	heap, traced       uint32 // globals
	trace, alloc, mark uint32 // functions
}

// The memory of a Filter.
const (
	filterCells uint32 = 64
	filterData  uint32 = 16 << 10
	filterTrace uint32 = 64 << 10
	filterHeap  uint32 = 128 << 10
	filterPages uint32 = 4
	filterEnd          = filterPages << 16
	traceEntry  uint32 = 16
	maxTrace    uint32 = 4000
)

// unset is what a cell holds before anything is written there.
const unset = 1<<64 - 1

// Cell is the address of eight bytes in a filter's memory, for a status or a number
// that a host function answers with.
type Cell uint32

// Out is where a host function writes the address of a value that it gives, and behind
// that its length.
type Out uint32

// FilterType returns the signature of a host function of the proxy-wasm ABI, in any
// version, or of a function of WASI that filters import, under a name of the form
// "wasi.fd_write". Those of 0.1.0 alone have the result that its SDKs expect.
func FilterType(name string) FuncType {
	takes := func(n int) FuncType { return Sig(slices.Repeat([]ValType{I32}, n), I32) }
	if fn, ok := strings.CutPrefix(name, "wasi."); ok {
		switch fn {
		case "fd_write", "poll_oneoff":
			return takes(4)
		case "fd_seek":
			return Sig(Params(I32, I64, I32, I32), I32)
		case "fd_fdstat_get", "environ_get", "environ_sizes_get", "args_get", "args_sizes_get", "clock_res_get", "random_get":
			return takes(2)
		case "clock_time_get":
			return Sig(Params(I32, I64, I32), I32)
		case "fd_close":
			return takes(1)
		case "sched_yield":
			return takes(0)
		case "proc_exit":
			return Sig(Params(I32))
		}
		panic("pluginhosttest: no signature for the WASI function " + fn)
	}
	switch name {
	case "proxy_done", "proxy_continue_request", "proxy_continue_response", "proxy_clear_route_cache":
		return takes(0)
	case "proxy_get_log_level", "proxy_get_current_time_nanoseconds", "proxy_set_tick_period_milliseconds",
		"proxy_continue_stream", "proxy_close_stream", "proxy_set_effective_context", "proxy_grpc_cancel", "proxy_grpc_close":
		return takes(1)
	case "proxy_get_configuration", "proxy_get_header_map_size", "proxy_get_metric", "pthread_equal":
		return takes(2)
	case "proxy_log", "proxy_get_buffer_status", "proxy_get_header_map_pairs", "proxy_set_header_map_pairs",
		"proxy_remove_header_map_value", "proxy_get_status", "proxy_register_shared_queue", "proxy_enqueue_shared_queue",
		"proxy_dequeue_shared_queue":
		return takes(3)
	case "proxy_define_metric", "proxy_get_property", "proxy_set_property", "proxy_grpc_send":
		return takes(4)
	case "proxy_get_buffer_bytes", "proxy_set_buffer_bytes", "proxy_get_header_map_value", "proxy_add_header_map_value",
		"proxy_replace_header_map_value", "proxy_set_shared_data", "proxy_get_shared_data", "proxy_resolve_shared_queue":
		return takes(5)
	case "proxy_call_foreign_function":
		return takes(6)
	case "proxy_send_local_response":
		return takes(8)
	case "proxy_grpc_stream":
		return takes(9)
	case "proxy_http_call":
		return takes(10)
	case "proxy_grpc_call":
		return takes(12)
	case "proxy_record_metric", "proxy_increment_metric":
		return Sig(Params(I32, I64), I32)
	case "emscripten_notify_memory_growth":
		return Sig(Params(I32))
	}
	panic("pluginhosttest: no signature for the host function " + name)
}

// FilterFunctions returns the names of the host functions of the proxy-wasm ABI, those
// of every version.
func FilterFunctions() []string {
	return []string{
		"proxy_log", "proxy_get_log_level", "proxy_get_current_time_nanoseconds", "proxy_set_tick_period_milliseconds",
		"proxy_get_configuration", "proxy_get_buffer_bytes", "proxy_get_buffer_status", "proxy_set_buffer_bytes",
		"proxy_get_header_map_size", "proxy_get_header_map_pairs", "proxy_set_header_map_pairs", "proxy_get_header_map_value",
		"proxy_add_header_map_value", "proxy_replace_header_map_value", "proxy_remove_header_map_value",
		"proxy_continue_stream", "proxy_close_stream", "proxy_continue_request", "proxy_continue_response", "proxy_clear_route_cache",
		"proxy_get_status", "proxy_send_local_response", "proxy_http_call", "proxy_grpc_call", "proxy_grpc_stream", "proxy_grpc_send",
		"proxy_grpc_cancel", "proxy_grpc_close", "proxy_register_shared_queue", "proxy_resolve_shared_queue",
		"proxy_enqueue_shared_queue", "proxy_dequeue_shared_queue", "proxy_set_shared_data", "proxy_get_shared_data",
		"proxy_define_metric", "proxy_record_metric", "proxy_increment_metric", "proxy_get_metric", "proxy_get_property",
		"proxy_set_property", "proxy_call_foreign_function", "proxy_set_effective_context", "proxy_done",
	}
}

// callbackParams returns how many arguments a callback of a filter of version takes,
// and whether it has a result.
func callbackParams(version, name string) (params int, result bool) {
	switch name {
	case "_initialize", "_start", "__wasm_call_ctors":
		return 0, false
	case "main":
		return 2, true
	case "proxy_on_context_create":
		return 2, false
	case "proxy_on_vm_start", "proxy_on_configure":
		return 2, true
	case "proxy_on_tick", "proxy_on_log", "proxy_on_delete":
		return 1, false
	case "proxy_on_done", "proxy_on_new_connection":
		return 1, true
	case "proxy_on_request_headers", "proxy_on_response_headers":
		if version == "0.1.0" {
			return 2, true
		}
		return 3, true
	case "proxy_on_request_body", "proxy_on_response_body", "proxy_on_downstream_data", "proxy_on_upstream_data":
		return 3, true
	case "proxy_on_request_trailers", "proxy_on_response_trailers":
		return 2, true
	case "proxy_on_downstream_connection_close", "proxy_on_upstream_connection_close", "proxy_on_queue_ready":
		return 2, false
	case "proxy_on_http_call_response":
		return 5, false
	case "proxy_on_grpc_receive_initial_metadata", "proxy_on_grpc_receive", "proxy_on_grpc_receive_trailing_metadata",
		"proxy_on_grpc_close", "proxy_on_foreign_function":
		return 3, false
	}
	panic("pluginhosttest: no signature for the callback " + name)
}

// traceNames are the names that a trace holds as numbers.
func traceNames() []string {
	return []string{
		"_initialize", "_start", "__wasm_call_ctors", "main", "proxy_on_context_create", "proxy_on_vm_start", "proxy_on_configure",
		"proxy_on_tick", "proxy_on_request_headers", "proxy_on_request_body", "proxy_on_request_trailers", "proxy_on_response_headers",
		"proxy_on_response_body", "proxy_on_response_trailers", "proxy_on_done", "proxy_on_log", "proxy_on_delete",
		"proxy_on_new_connection", "proxy_on_downstream_data", "proxy_on_upstream_data", "proxy_on_downstream_connection_close",
		"proxy_on_upstream_connection_close", "proxy_on_queue_ready", "proxy_on_http_call_response",
		"proxy_on_grpc_receive_initial_metadata", "proxy_on_grpc_receive", "proxy_on_grpc_receive_trailing_metadata",
		"proxy_on_grpc_close", "proxy_on_foreign_function",
	}
}

// NewFilter returns a filter of a version, such as 0.2.1, that imports the host
// functions named; a name of the form "wasi.fd_write" imports one of WASI.
func NewFilter(version string, imports ...string) *Filter {
	f := &Filter{
		Markers:   []string{"proxy_abi_version_" + strings.ReplaceAll(version, ".", "_")},
		Allocator: "proxy_on_memory_allocate", version: version,
		funcs: map[string]uint32{}, exports: map[string]uint32{}, cell: filterCells, data: filterData,
	}
	for _, name := range imports {
		module, fn := FilterModule, name
		if s, ok := strings.CutPrefix(name, "wasi."); ok {
			module, fn = WASIModule, s
		}
		f.funcs[name] = f.M.ImportFunc(module, fn, FilterType(name))
	}
	f.M.Memory(filterPages, 0, false)
	f.M.Export("memory", KindMemory, 0)
	f.heap = f.M.Global(I32, true, int64(filterHeap))
	f.traced = f.M.Global(I32, true, 0)
	return f
}

// Cell returns a new cell.
func (f *Filter) Cell() Cell { return Cell(f.newCell()) }

// Out returns a new place for a value.
func (f *Filter) Out() Out { return Out(f.newCell()) }

// newCell returns the address of eight new bytes, which hold unset until a host function
// writes there.
func (f *Filter) newCell() uint32 {
	p := f.cell
	if f.cell += 8; f.cell > filterData {
		panic("pluginhosttest: the filter has too many cells")
	}
	f.M.Data(p, binary.LittleEndian.AppendUint64(nil, unset))
	return p
}

// Text places s in the constant data and returns its address.
func (f *Filter) Text(s string) uint32 {
	p := f.data
	f.M.Data(p, []byte(s))
	if f.data += uint32(len(s)) + 8; f.data > filterTrace { //nolint:gosec // G115: test strings are short.
		panic("pluginhosttest: the filter has too much constant data")
	}
	return p
}

// push returns the instructions that push args: an int and a uint32 as an i32, an int64
// as an i64, a string as the address and the length of a constant, an Out as its two
// addresses, a Cell as its address, and a []byte as the instructions that it is.
func (f *Filter) push(args []any) []byte {
	var out []byte
	for _, a := range args {
		switch v := a.(type) {
		case []byte:
			out = append(out, v...)
		case int:
			out = append(out, I32Const(int32(v))...) //nolint:gosec // G115: a test argument is the bit pattern of an i32.
		case uint32:
			out = append(out, Addr(v)...)
		case int64:
			out = append(out, I64Const(v)...)
		case string:
			out = append(out, Addr(f.Text(v))...)
			out = append(out, I32Const(Size(len(v)))...)
		case Out:
			out = append(out, Addr(uint32(v))...)
			out = append(out, Addr(uint32(v)+4)...)
		case Cell:
			out = append(out, Addr(uint32(v))...)
		default:
			panic(fmt.Sprintf("pluginhosttest: an argument of type %T", a))
		}
	}
	return out
}

// Call returns the instructions that call the imported host function name with args
// (push), which leave its result.
func (f *Filter) Call(name string, args ...any) []byte {
	fn, ok := f.funcs[name]
	if !ok {
		panic("pluginhosttest: host function " + name + " is not imported")
	}
	return Code(f.push(args), Call(fn))
}

// Do returns the instructions that call the host function name with args and keep its
// status in to.
func (f *Filter) Do(to Cell, name string, args ...any) []byte {
	return Code(Addr(uint32(to)), f.Call(name, args...), I32Store(0))
}

// Drop is Do without the status.
func (f *Filter) Drop(name string, args ...any) []byte {
	return Code(f.Call(name, args...), Op(OpDrop))
}

// Typed exports a function under name with a signature of the test's own.
func (f *Filter) Typed(name string, t FuncType, body ...[]byte) {
	f.helpers()
	f.exports[name] = f.M.Func(t, nil, body...)
}

// On exports the callback or start function name with a body, after which comes the
// result of a callback that has one. Its locals come behind its arguments.
func (f *Filter) On(name string, locals []Locals, body ...[]byte) {
	f.helpers()
	n, result := callbackParams(f.version, name)
	number := slices.Index(traceNames(), name)
	args := [][]byte{I32Const(Size(number))}
	for i := range uint32(3) {
		if i < uint32(n) { //nolint:gosec // G115: a callback has few arguments.
			args = append(args, LocalGet(i))
		} else {
			args = append(args, I32Const(0))
		}
	}
	t := FuncType{Params: slices.Repeat([]ValType{I32}, n)}
	if result {
		t.Results = []ValType{I32}
	}
	body = append([][]byte{Code(args...), Call(f.trace)}, body...)
	if _, ok := f.exports[name]; ok {
		panic("pluginhosttest: the callback " + name + " is there already")
	}
	f.exports[name] = f.M.Func(t, locals, body...)
}

// All exports the callbacks of the ABI that the filter does not have yet, as the SDKs
// do: each goes on, starts or ends without more.
func (f *Filter) All() {
	for _, name := range traceNames() {
		if _, ok := f.exports[name]; ok || !strings.HasPrefix(name, "proxy_on_") {
			continue
		}
		switch _, result := callbackParams(f.version, name); {
		case !result:
			f.On(name, nil)
		case name == "proxy_on_vm_start", name == "proxy_on_configure", name == "proxy_on_done":
			f.On(name, nil, I32Const(1))
		default:
			f.On(name, nil, I32Const(0))
		}
	}
}

// helpers defines the functions that every filter has.
func (f *Filter) helpers() {
	if f.trace != 0 {
		return
	}
	// trace(name, a, b, c) writes one entry, until there are maxTrace of them.
	f.trace = f.M.Func(Sig(Params(I32, I32, I32, I32)), []Locals{{N: 1, Type: I32}},
		GlobalGet(f.traced), I32Const(Size(int(maxTrace))), Op(OpI32LtU), If(BlockEmpty),
		GlobalGet(f.traced), I32Const(Size(int(traceEntry))), Op(OpI32Mul), Addr(filterTrace+traceEntry), Op(OpI32Add), LocalSet(4),
		LocalGet(4), LocalGet(0), I32Store(0),
		LocalGet(4), LocalGet(1), I32Store(4),
		LocalGet(4), LocalGet(2), I32Store(8),
		LocalGet(4), LocalGet(3), I32Store(12),
		GlobalGet(f.traced), I32Const(1), Op(OpI32Add), GlobalSet(f.traced),
		Addr(filterTrace), GlobalGet(f.traced), I32Store(0),
		End())
	// alloc(n) returns n bytes behind those of the last call, and from the start once
	// they do not fit there; 0 for more than it has at all.
	const room = filterEnd - filterHeap
	f.alloc = f.M.Func(Sig(Params(I32), I32), []Locals{{N: 1, Type: I32}},
		LocalGet(0), I32Const(7), Op(OpI32Add), I32Const(-8), Op(OpI32And), LocalSet(0),
		LocalGet(0), I32Const(Size(int(room))), Op(OpI32GtU), If(BlockEmpty), I32Const(0), Op(OpReturn), End(),
		GlobalGet(f.heap), LocalGet(0), Op(OpI32Add), Addr(filterEnd), Op(OpI32GtU), If(BlockEmpty), Addr(filterHeap), GlobalSet(f.heap), End(),
		GlobalGet(f.heap), LocalSet(1),
		GlobalGet(f.heap), LocalGet(0), Op(OpI32Add), GlobalSet(f.heap),
		LocalGet(1))
	f.mark = f.M.Func(Sig(nil), nil)
}

// Alloc replaces the body of the allocator, whose argument is the size and which leaves
// an address.
func (f *Filter) Alloc(body ...[]byte) {
	f.helpers()
	f.M.SetBody(f.alloc, body...)
}

// Func defines a helper function.
func (f *Filter) Func(t FuncType, locals []Locals, body ...[]byte) uint32 {
	f.helpers()
	return f.M.Func(t, locals, body...)
}

// Encode returns the binary.
func (f *Filter) Encode() []byte {
	f.helpers()
	for _, name := range slices.Sorted(maps.Keys(f.exports)) {
		f.M.ExportFunc(name, f.exports[name])
	}
	for _, name := range f.Markers {
		f.M.ExportFunc(name, f.mark)
	}
	if f.Allocator != "" {
		f.M.ExportFunc(f.Allocator, f.alloc)
	}
	return f.M.Encode()
}

// Memory is the memory of a running filter.
type Memory interface {
	Read(offset, n uint32) ([]byte, bool)
}

// word returns the i32 at p.
func word(m Memory, p uint32) uint32 {
	b, ok := m.Read(p, 4)
	if !ok {
		panic("pluginhosttest: a read outside the filter's memory")
	}
	return binary.LittleEndian.Uint32(b)
}

// Int returns the i32 in a cell, such as a status, and -1 for one that nobody wrote.
func (c Cell) Int(m Memory) int32 { return int32(word(m, uint32(c))) } //nolint:gosec // G115: an i32 is its bit pattern.

// Long returns the u64 in a cell.
func (c Cell) Long(m Memory) uint64 {
	return uint64(word(m, uint32(c))) | uint64(word(m, uint32(c)+4))<<32
}

// Value returns the value that a host function gave, and false when none has written
// there.
func (o Out) Value(m Memory) (string, bool) {
	if Cell(o).Long(m) == unset {
		return "", false
	}
	b, ok := m.Read(word(m, uint32(o)), word(m, uint32(o)+4))
	if !ok {
		panic("pluginhosttest: a value outside the filter's memory")
	}
	return string(b), true
}

// Trace returns the calls that the host has made into the filter of version whose
// memory m is, each as its name with its arguments, such as proxy_on_tick(1).
func Trace(version string, m Memory) []string {
	names := traceNames()
	out := make([]string, 0, 16)
	for i := range word(m, filterTrace) {
		at := filterTrace + traceEntry*(i+1)
		name := names[word(m, at)]
		n, _ := callbackParams(version, name)
		var args []string
		for j := range uint32(min(n, 3)) { //nolint:gosec // G115: a callback has few arguments.
			args = append(args, fmt.Sprint(word(m, at+4+4*j)))
		}
		out = append(out, name+"("+strings.Join(args, ",")+")")
	}
	return out
}

// Pairs returns a header map as the ABI writes it, of names and values in turn.
func Pairs(namesAndValues ...string) string {
	if len(namesAndValues)%2 != 0 {
		panic("pluginhosttest: a name without a value")
	}
	le := binary.LittleEndian
	out := le.AppendUint32(nil, uint32(len(namesAndValues)/2)) //nolint:gosec // G115: a test map is short.
	for _, s := range namesAndValues {
		out = le.AppendUint32(out, uint32(len(s))) //nolint:gosec // G115: test strings are short.
	}
	for _, s := range namesAndValues {
		out = append(append(out, s...), 0)
	}
	return string(out)
}
