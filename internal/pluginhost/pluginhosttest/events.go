// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package pluginhosttest

// markedEvent is the longest event EventMarker reads: what its config, in the
// comment, leaves of the scratch buffer.
const markedEvent = int(ScratchLen) - 64

// EventMarker returns a guest that reads and replaces every event of an event
// stream: it writes its config, of up to 60 bytes, as a comment line before the
// event, which has at most 448 bytes and lines that end in LF, and it ends the
// stream behind an event whose data ends in "stop". Its Plugin subscribes to
// onChunk with stream.read and stream.write.
func EventMarker() []byte {
	const at, n = 0, 1 // The locals: where the event starts, and its length.
	g := NewGuest("chunk_read", "chunk_replace")
	// The comment is ": ", the config and LF, and the event follows it.
	config, end := Addr(Scratch+2), Code(Addr(Scratch+2), g.ConfigLen(), Op(OpI32Add))
	g.Phase("rz_on_chunk", []Locals{{N: 2, Type: I32}},
		Addr(Scratch), g.Str(": "), MemoryCopy(),
		config, g.ConfigPtr(), g.ConfigLen(), MemoryCopy(),
		end, g.Str("\n"), MemoryCopy(),
		end, I32Const(1), Op(OpI32Add), LocalSet(at),
		g.Call("chunk_read", LocalGet(at), I32Const(Size(markedEvent)), Addr(Scratch-8)), LocalSet(n),
		Check(g.Call("chunk_replace", Addr(Scratch),
			LocalGet(at), LocalGet(n), Op(OpI32Add), Addr(Scratch), Op(OpI32Sub)), 0),
		// The result is 2, the end of the stream, where the four bytes before
		// the event's two line ends are "stop", and else 0.
		LocalGet(at), LocalGet(n), Op(OpI32Add), I32Const(6), Op(OpI32Sub), I32Load(0),
		I32Const(0x706f7473), Op(OpI32Eq), I32Const(1), Op(OpI32Shl))
	return g.Encode()
}
