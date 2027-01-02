// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package pluginhosttest

// RootFilter returns a filter with two root contexts, each registered under a root ID,
// as the C++ SDK does it: at its start an instance reads the property plugin_root_id and
// picks the one of that name. The root context refuses answers every request with 403,
// its root ID as the body; the root context marks adds the field X-Filter with its root ID
// to the request; and under any other root ID, or without one, the filter does nothing. It
// runs in onRequestHeaders with response.send and request.headers.write.
func RootFilter(version, refuses, marks string) *Filter {
	const answers, adds = 1, 2
	g := NewFilter(version, "proxy_get_property", "proxy_send_local_response", "proxy_add_header_map_value")
	id, root := g.Out(), g.M.Global(I32, true, 0)
	// same(at, n) tells whether the root ID of the instance is the n bytes at at.
	same := g.Func(Sig(Params(I32, I32), I32), []Locals{{N: 1, Type: I32}},
		Addr(uint32(id)+4), I32Load(0), LocalGet(1), Op(OpI32Ne), If(BlockEmpty), I32Const(0), Op(OpReturn), End(),
		Loop(BlockEmpty),
		LocalGet(2), LocalGet(1), Op(OpI32Eq), If(BlockEmpty), I32Const(1), Op(OpReturn), End(),
		LocalGet(0), LocalGet(2), Op(OpI32Add), I32Load8U(0),
		Addr(uint32(id)), I32Load(0), LocalGet(2), Op(OpI32Add), I32Load8U(0),
		Op(OpI32Ne), If(BlockEmpty), I32Const(0), Op(OpReturn), End(),
		LocalGet(2), I32Const(1), Op(OpI32Add), LocalSet(2), Br(0),
		End(),
		Op(OpUnreachable))
	registered := func(name string, as int32) []byte {
		return Code(g.push([]any{name}), Call(same), If(BlockEmpty), I32Const(as), GlobalSet(root), End())
	}
	g.On("proxy_on_context_create", nil,
		LocalGet(1), Op(OpI32Eqz), If(BlockEmpty),
		g.Drop("proxy_get_property", "plugin_root_id", id), registered(refuses, answers), registered(marks, adds),
		End())
	g.On("proxy_on_request_headers", nil,
		GlobalGet(root), I32Const(answers), Op(OpI32Eq), If(BlockEmpty),
		g.Drop("proxy_send_local_response", 403, "refused", refuses, Pairs(), -1), I32Const(1), Op(OpReturn),
		End(),
		GlobalGet(root), I32Const(adds), Op(OpI32Eq), If(BlockEmpty), g.Drop("proxy_add_header_map_value", 0, "x-filter", marks), End(),
		I32Const(0))
	g.All()
	return g
}
