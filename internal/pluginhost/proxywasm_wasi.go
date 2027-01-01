// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package pluginhost

import (
	"bytes"
	"context"
	"encoding/binary"

	"github.com/tetratelabs/wazero/api"

	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// filterWASIFuncs returns the WASI functions of a filter: those of a Plugin ABI v1
// guest (wasiFuncs), and the answers that the runtimes of the SDKs for filters count
// on (docs/architecture/05-wasm-plugin-system.md "Host functions of a filter", WASI).
// The C library of the C++ SDK looks at its standard output before it writes and
// closes it behind, and the runtimes of Go and Rust give their one thread's turn away
// or sleep, and write what a panic says piece by piece. Nothing of it reaches the
// operating system.
func filterWASIFuncs() []hostFunc {
	answers := map[string]func(*call, api.Memory, []uint64) int32{
		"fd_close":      pwWASIClose,
		"fd_seek":       pwWASISeek,
		"fd_fdstat_get": pwWASIStat,
		"fd_write":      pwWASIWrite,
		"poll_oneoff":   pwWASIPoll,
	}
	funcs := wasiFuncs()
	for i, f := range funcs {
		if fn, ok := answers[f.name]; ok {
			funcs[i].fn = fn
		}
	}
	return append(funcs, hostFunc{name: "sched_yield", capability: capNone, fn: wasiNoArgs})
}

// outputLine is the line that a call is writing to an output: as much of it as a guest
// log line takes, and whether it is longer.
type outputLine struct {
	text []byte
	cut  bool
}

// pwWASIWrite is fd_write(fd, iovs, n, out): a line of text is a guest log line, however
// many writes it comes in, and an empty one is none. Of one write the log takes as much
// as of a call, and nothing once it is full. The rest counts once as dropped, and the
// line that it cuts ends there.
func pwWASIWrite(c *call, m api.Memory, stack []uint64) int32 {
	most := logCallBytes
	if c.logFull() {
		most = 0
	}
	text, total, errno := c.written(m, stack, most)
	if errno != wasiSuccess {
		return errno
	}
	fd, read := u32(stack, 0), uint64(len(text))
	line := &c.pw.lines[fd-1]
	for len(text) > 0 && !c.logFull() {
		c.work(logLineBytes) // Even an empty line takes its time.
		part, rest, ended := bytes.Cut(text, []byte{'\n'})
		room := logMessageBytes - len(line.text)
		line.text, line.cut = append(line.text, part[:min(len(part), room)]...), line.cut || len(part) > room
		if ended {
			c.endLine(c.reqCtx, fd)
		}
		text = rest
	}
	if len(text) > 0 || total > read {
		line.cut = true
		c.endLine(c.reqCtx, fd)
		c.b.tel.guestLog(c.stripe(), emit.GuestLogDropped)
	}
	return wasiSuccess
}

// endLine writes the line that the call is writing to the output fd to the guest log.
func (c *call) endLine(ctx context.Context, fd uint32) {
	line := &c.pw.lines[fd-1]
	if len(line.text) > 0 {
		c.guestLog(ctx, outputLevel(fd), line.text, line.cut)
	}
	*line = outputLine{text: line.text[:0]}
}

// endLines ends the lines of both outputs, as the filter is about to act on another
// context, or the call is over: the next one is for something else, or there is none
// after a trap.
func (c *call) endLines(ctx context.Context) {
	c.endLine(ctx, 1)
	c.endLine(ctx, 2)
}

// pwWASIClose is fd_close(fd), which changes nothing.
func pwWASIClose(_ *call, _ api.Memory, stack []uint64) int32 {
	if !isOutput(u32(stack, 0)) {
		return wasiBadf
	}
	return wasiSuccess
}

// pwWASISeek is fd_seek(fd, offset, whence, out): an output is at 0 always.
func pwWASISeek(_ *call, m api.Memory, stack []uint64) int32 {
	switch {
	case !isOutput(u32(stack, 0)):
		return wasiBadf
	case !m.WriteUint64Le(u32(stack, 3), 0):
		return wasiFault
	default:
		return wasiSuccess
	}
}

// pwWASIStat is fd_fdstat_get(fd, out): a filter may only write to the standard output
// and the standard error.
func pwWASIStat(_ *call, m api.Memory, stack []uint64) int32 {
	const (
		size       = 24 // of a __wasi_fdstat_t: type, flags, rights, rights to pass on
		rightsAt   = 8
		rightWrite = 1 << 6
	)
	out := u32(stack, 1)
	if !isOutput(u32(stack, 0)) {
		return wasiBadf
	}
	if !inside(m, size, out) {
		return wasiFault
	}
	var stat [size]byte
	binary.LittleEndian.PutUint64(stat[rightsAt:], rightWrite)
	m.Write(out, stat[:])
	return wasiSuccess
}

// pwWASIPoll is poll_oneoff(in, out, n, events), by which a runtime sleeps: it returns
// at once and without an event.
func pwWASIPoll(_ *call, m api.Memory, stack []uint64) int32 {
	if !m.WriteUint32Le(u32(stack, 3), 0) {
		return wasiFault
	}
	return wasiSuccess
}
