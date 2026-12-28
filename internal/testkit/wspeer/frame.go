// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package wspeer

import (
	"bytes"
	"crypto/subtle"
	"encoding/binary"
	"fmt"
	"io"
)

// What the first byte of a frame is made of (RFC 6455 section 5.2): FIN, the
// reserved bit that marks a compressed message (RFC 7692 section 6), and the
// opcode.
const (
	Fin        = 0x80
	Compressed = 0x40

	Continuation = 0x0
	Text         = 0x1
	Binary       = 0x2
	Close        = 0x8
	Ping         = 0x9
	Pong         = 0xa

	// Opcode masks the opcode.
	Opcode = 0x0f
)

// Close codes that stand for what no close frame says: NoStatus for one without
// a code, and None for a connection that ends without a close frame.
const (
	NoStatus = 1005
	None     = 0
)

// Key returns what every frame of a client is masked with, those of Peer.Echo
// aside.
func Key() [4]byte { return [4]byte{0x9a, 0x01, 0xf0, 0x37} }

// Frame is a frame as it was read, its payload unmasked.
type Frame struct {
	First   byte
	Masked  bool
	Key     [4]byte
	Payload []byte
}

// String shows the frame in a failure.
func (f Frame) String() string {
	if len(f.Payload) > 40 {
		return fmt.Sprintf("%#x with %d bytes", f.First, len(f.Payload))
	}
	return fmt.Sprintf("%#x %q", f.First, f.Payload)
}

// Encode returns the frame with the first byte first and the payload p, its
// length in the shortest form, masked as a client's or not.
func Encode(first byte, p []byte, masked bool) []byte {
	return EncodeLength(first, p, masked, shortest(len(p)))
}

// EncodeLength is Encode with the length in so many bits: 7, 16 or 64.
func EncodeLength(first byte, p []byte, masked bool, bits int) []byte {
	var key []byte
	if masked {
		k := Key()
		key = k[:]
	}
	b := appendHeader(make([]byte, 0, maxHeader+len(p)), first, key, len(p), bits)
	at := len(b)
	b = append(b, p...)
	mask(b[at:], key)
	return b
}

// maxHeader is the most a frame's header takes.
const maxHeader = 14

// shortest returns the bits of the shortest form of the length n.
func shortest(n int) int {
	switch {
	case n > 0xffff:
		return 64
	case n > 125:
		return 16
	default:
		return 7
	}
}

// appendHeader appends the header of a frame to b: its first byte, its masking
// key, nil without one, and the length n of its payload in so many bits.
func appendHeader(b []byte, first byte, key []byte, n, bits int) []byte {
	var masked byte
	if key != nil {
		masked = 0x80
	}
	switch bits {
	case 16:
		b = binary.BigEndian.AppendUint16(append(b, first, masked|126), uint16(n)) //nolint:gosec // G115: a test asks for no more than the bits hold.
	case 64:
		b = binary.BigEndian.AppendUint64(append(b, first, masked|127), uint64(n)) //nolint:gosec // G115: the length of a slice.
	default:
		b = append(b, first, masked|byte(n)) //nolint:gosec // G115: a test asks for no more than the bits hold.
	}
	return append(b, key...)
}

// mask applies key, nil for none, to b, the payload of a frame. It takes many
// bytes at a time: a loop over them costs more than all else a test does under
// the race detector, which looks at each access.
func mask(b, key []byte) {
	if key == nil {
		return
	}
	for stream := bytes.Repeat(key, min(len(b)/len(key)+1, 1<<10)); len(b) > 0; {
		b = b[subtle.XORBytes(b, b, stream):]
	}
}

// header reads the header of the next frame of r: its first byte, its masking
// key, nil without one, and the length of its payload. A length that is not in
// its shortest form is an error, since the Node always writes that.
func header(r io.Reader) (first byte, key []byte, n int64, err error) {
	var b [8]byte
	if _, err := io.ReadFull(r, b[:2]); err != nil {
		return 0, nil, 0, err
	}
	first, n = b[0], int64(b[1]&0x7f)
	if b[1]&0x80 != 0 {
		key = make([]byte, 4)
	}
	if n >= 126 {
		least, wide := int64(126), b[:2]
		if n == 127 {
			least, wide = 0x10000, b[:]
		}
		if _, err := io.ReadFull(r, wide); err != nil {
			return 0, nil, 0, fmt.Errorf("a frame cut in its header: %w", err)
		}
		n = 0
		for _, c := range wide {
			n = n<<8 | int64(c)
		}
		if n < least {
			return 0, nil, 0, fmt.Errorf("a length of %d in %d bytes", n, len(wide))
		}
	}
	if _, err := io.ReadFull(r, key); err != nil {
		return 0, nil, 0, fmt.Errorf("a frame cut in its header: %w", err)
	}
	return first, key, n, nil
}

// Decode reads the next frame of r, which has its length in the shortest form.
func Decode(r io.Reader) (Frame, error) {
	first, key, n, err := header(r)
	if err != nil {
		return Frame{}, err
	}
	f := Frame{First: first, Masked: key != nil, Payload: make([]byte, n)}
	copy(f.Key[:], key)
	if _, err := io.ReadFull(r, f.Payload); err != nil {
		return Frame{}, fmt.Errorf("a frame cut in its payload: %w", err)
	}
	mask(f.Payload, key)
	return f, nil
}

// ClosePayload returns the payload of a close frame with code and reason, codes
// that no frame may carry included.
func ClosePayload(code int, reason string) []byte {
	return append([]byte{byte(code >> 8), byte(code)}, reason...) //nolint:gosec // G115: a close code has 16 bits.
}

// ReadClose returns what the payload p of a close frame says, NoStatus for an
// empty one.
func ReadClose(p []byte) (code int, reason string) {
	if len(p) < 2 {
		return NoStatus, ""
	}
	return int(p[0])<<8 | int(p[1]), string(p[2:])
}
