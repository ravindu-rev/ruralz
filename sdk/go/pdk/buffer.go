// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package pdk

// initialOutput is the first capacity an output buffer gets; a larger
// value comes back as its full length and the read is retried once with
// that capacity.
const initialOutput = 256

// readOutput runs one output-buffer Host Function call, call(o, c), until
// its value fits: the host returns the full length, writing nothing when
// it passes the capacity, so a larger buffer is allocated and the call
// retried. The buffers the host wrote into are zeroed before they are
// dropped; the result is a fresh copy.
func readOutput(call func(buf []byte) int32) ([]byte, error) {
	buf := make([]byte, initialOutput)
	for {
		n := call(buf)
		if n < 0 {
			clear(buf)
			return nil, errOf(n)
		}
		if int(n) <= len(buf) {
			out := make([]byte, n)
			copy(out, buf[:n])
			clear(buf)
			return out, nil
		}
		clear(buf)
		buf = make([]byte, n)
	}
}

// readStream reads a body or chunk through read(buf), which returns the
// bytes it wrote, 0 at the end, until the end.
func readStream(read func(buf []byte) int32) ([]byte, error) {
	buf := make([]byte, 4096)
	defer clear(buf)
	var out []byte
	for {
		n := read(buf)
		if n < 0 {
			clear(out)
			return nil, errOf(n)
		}
		if n == 0 {
			return out, nil
		}
		out = append(out, buf[:n]...)
	}
}
