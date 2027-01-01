// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package eventstream reads and writes the messages of an AWS event stream,
// the framing of Bedrock's ConverseStream and InvokeModelWithResponseStream
// (docs/architecture/06-ai-llm-gateway.md "Streaming"). A message is, in
// big-endian order, its whole length, the length of its headers and the
// CRC-32 of these two (the prelude), then its headers, its payload and the
// CRC-32 of everything before
// (https://smithy.io/2.0/aws/amazon-eventstream.html).
package eventstream

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"iter"
	"math"
	"slices"
)

// Sizes of the fixed parts of a message.
const (
	// PreludeBytes is the length of the prelude, its checksum included.
	PreludeBytes = 12
	// Overhead is the length of a message without headers and payload.
	Overhead = PreludeBytes + checksumBytes

	checksumBytes = 4
	// headerBytes is the length of the shortest header.
	headerBytes = 3
	// fewHeaders is the number of headers whose names Parse compares without
	// taking memory. Bedrock sends three.
	fewHeaders = 16
)

// ContentType is the media type of an event stream.
const ContentType = "application/vnd.amazon.eventstream"

// Names of the headers that say what a message is.
const (
	// HeaderMessageType is "event", "exception" or "error".
	HeaderMessageType = ":message-type"
	// HeaderEventType names the event of a message of type "event".
	HeaderEventType = ":event-type"
	// HeaderExceptionType names the exception of one of type "exception".
	HeaderExceptionType = ":exception-type"
	// HeaderErrorCode names the error of one of type "error", which has no
	// payload.
	HeaderErrorCode = ":error-code"
	// HeaderErrorMessage describes that error.
	HeaderErrorMessage = ":error-message"
	// HeaderContentType is the media type of the payload.
	HeaderContentType = ":content-type"
)

// Sentinel errors. After either the stream has to end, since nothing says
// where the next message starts.
var (
	// ErrChecksum reports a message or a prelude whose checksum is wrong.
	ErrChecksum = errors.New("eventstream: checksum mismatch")
	// ErrMalformed reports a message whose lengths or headers contradict
	// each other.
	ErrMalformed = errors.New("eventstream: malformed message")
)

// Type is the type of a header value.
type Type uint8

// Header value types, with their numbers on the wire.
const (
	TypeTrue Type = iota
	TypeFalse
	TypeByte
	TypeInt16
	TypeInt32
	TypeInt64
	TypeBytes
	TypeString
	TypeTimestamp
	TypeUUID
)

// Header is one header of a message, which it aliases. Value holds the bytes
// of its value without a length prefix, and is empty for the two booleans.
type Header struct {
	Name  []byte
	Type  Type
	Value []byte
}

// Message is one message of a stream. Both parts alias the frame it was
// parsed from.
type Message struct {
	// HeaderBlock is the encoded headers, as Append takes them back.
	HeaderBlock []byte
	// Payload is the message's body: JSON for every Bedrock event.
	Payload []byte
}

// FrameLen returns the length of the message that starts with prelude, of
// at least PreludeBytes bytes, after checking the prelude's own checksum:
// a wrong length would make everything after it unreadable.
func FrameLen(prelude []byte) (int64, error) {
	if len(prelude) < PreludeBytes {
		return 0, fmt.Errorf("%w: a prelude of %d bytes", ErrMalformed, len(prelude))
	}
	total, headers := binary.BigEndian.Uint32(prelude), binary.BigEndian.Uint32(prelude[4:])
	if crc32.ChecksumIEEE(prelude[:8]) != binary.BigEndian.Uint32(prelude[8:]) {
		return 0, fmt.Errorf("%w in the prelude", ErrChecksum)
	}
	if int64(total) < Overhead+int64(headers) {
		return 0, fmt.Errorf("%w: %d bytes hold no headers of %d bytes", ErrMalformed, total, headers)
	}
	return int64(total), nil
}

// Cost returns the memory that Parse takes for frame at most, in bytes: 4 for
// each of its headers where there may be more than 16.
func Cost(frame []byte) int64 {
	if len(frame) < PreludeBytes {
		return 0
	}
	n := min(int64(binary.BigEndian.Uint32(frame[4:])), int64(len(frame))) / headerBytes
	if n <= fewHeaders {
		return 0
	}
	return 4 * n
}

// Parse reads one whole message and checks both checksums and the headers.
func Parse(frame []byte) (Message, error) {
	total, err := FrameLen(frame)
	if err != nil {
		return Message{}, err
	}
	if total != int64(len(frame)) {
		return Message{}, fmt.Errorf("%w: a frame of %d bytes states %d", ErrMalformed, len(frame), total)
	}
	end := len(frame) - checksumBytes
	if crc32.ChecksumIEEE(frame[:end]) != binary.BigEndian.Uint32(frame[end:]) {
		return Message{}, fmt.Errorf("%w in the message", ErrChecksum)
	}
	payload := PreludeBytes + int(binary.BigEndian.Uint32(frame[4:]))
	m := Message{HeaderBlock: frame[PreludeBytes:payload:payload], Payload: frame[payload:end:end]}
	if err := checkHeaders(m.HeaderBlock); err != nil {
		return Message{}, err
	}
	return m, nil
}

// checkHeaders reports headers that do not fill block exactly, have no name
// or an unknown type, or repeat a name.
func checkHeaders(block []byte) error {
	n := 0
	for rest := block; len(rest) > 0; n++ {
		_, next, ok := cutHeader(rest)
		if !ok {
			return fmt.Errorf("%w: a header that is cut off or of an unknown type", ErrMalformed)
		}
		rest = next
	}
	var few [fewHeaders]uint32
	names := few[:0]
	if n > len(few) {
		names = make([]uint32, 0, n)
	}
	for rest := block; len(rest) > 0; {
		names = append(names, uint32(len(block)-len(rest))) //nolint:gosec // the prelude has the length of the block in 32 bits
		_, rest, _ = cutHeader(rest)
	}
	name := func(at uint32) []byte {
		h, _, _ := cutHeader(block[at:])
		return h.Name
	}
	slices.SortFunc(names, func(a, b uint32) int { return bytes.Compare(name(a), name(b)) })
	for i := 1; i < len(names); i++ {
		if bytes.Equal(name(names[i-1]), name(names[i])) {
			return fmt.Errorf("%w: a repeated header", ErrMalformed)
		}
	}
	return nil
}

// cutHeader reads the first header of block.
func cutHeader(block []byte) (h Header, rest []byte, ok bool) {
	n := int(block[0])
	if n == 0 || len(block) < 2+n {
		return Header{}, nil, false
	}
	h.Name, h.Type, rest = block[1:1+n:1+n], Type(block[1+n]), block[2+n:]
	size := 0
	switch h.Type {
	case TypeTrue, TypeFalse:
	case TypeByte:
		size = 1
	case TypeInt16:
		size = 2
	case TypeInt32:
		size = 4
	case TypeInt64, TypeTimestamp:
		size = 8
	case TypeUUID:
		size = 16
	case TypeBytes, TypeString:
		if len(rest) < 2 {
			return Header{}, nil, false
		}
		size = int(binary.BigEndian.Uint16(rest))
		rest = rest[2:]
	default:
		return Header{}, nil, false
	}
	if len(rest) < size {
		return Header{}, nil, false
	}
	h.Value = rest[:size:size]
	return h, rest[size:], true
}

// Headers yields the headers of a parsed message.
func (m Message) Headers() iter.Seq[Header] {
	return func(yield func(Header) bool) {
		for block := m.HeaderBlock; len(block) > 0; {
			h, rest, ok := cutHeader(block)
			if !ok || !yield(h) {
				return
			}
			block = rest
		}
	}
}

// Text returns the value of the string header name, which aliases the message,
// and nil when the message has none.
func (m Message) Text(name string) []byte {
	for h := range m.Headers() {
		if string(h.Name) == name && h.Type == TypeString {
			return h.Value
		}
	}
	return nil
}

// WithText returns m with value in its string header name, and every other
// byte of its headers as it was. A message without that header is returned
// as it is.
func (m Message) WithText(name, value string) (Message, error) {
	for block := m.HeaderBlock; len(block) > 0; {
		h, rest, ok := cutHeader(block)
		if !ok {
			break
		}
		if string(h.Name) == name && h.Type == TypeString {
			out := make([]byte, 0, len(m.HeaderBlock)-len(h.Value)+len(value))
			out, err := AppendHeader(append(out, m.HeaderBlock[:len(m.HeaderBlock)-len(block)]...), name, value)
			if err != nil {
				return Message{}, err
			}
			out = append(out, rest...)
			m.HeaderBlock = out
			return m, nil
		}
		block = rest
	}
	return m, nil
}

// Append appends m as a frame to dst.
func Append(dst []byte, m Message) ([]byte, error) {
	total := int64(Overhead) + int64(len(m.HeaderBlock)) + int64(len(m.Payload))
	if total > math.MaxUint32 {
		return dst, fmt.Errorf("%w: a message of %d bytes", ErrMalformed, total)
	}
	start := len(dst)
	if n := int(total); cap(dst)-len(dst) < n {
		// This takes the memory once in any build, whereas slices.Grow takes it
		// twice in one with the race detector.
		dst = append(make([]byte, 0, len(dst)+n), dst...)
	}
	dst = binary.BigEndian.AppendUint32(dst, uint32(total))
	dst = binary.BigEndian.AppendUint32(dst, uint32(len(m.HeaderBlock))) //nolint:gosec // a part of total
	dst = binary.BigEndian.AppendUint32(dst, crc32.ChecksumIEEE(dst[start:]))
	dst = append(dst, m.HeaderBlock...)
	dst = append(dst, m.Payload...)
	return binary.BigEndian.AppendUint32(dst, crc32.ChecksumIEEE(dst[start:])), nil
}

// AppendHeader appends the string header name to a header block. A name of
// 1 to 255 bytes and a value of up to 65,535 bytes fit; anything else is
// ErrMalformed.
func AppendHeader(block []byte, name, value string) ([]byte, error) {
	if len(name) == 0 || len(name) > math.MaxUint8 || len(value) > math.MaxUint16 {
		return block, fmt.Errorf("%w: a header name of %d bytes with a value of %d", ErrMalformed, len(name), len(value))
	}
	block = append(block, byte(len(name))) //nolint:gosec // G115: 1 to 255 by the check above
	block = append(block, name...)
	block = append(block, byte(TypeString))
	block = binary.BigEndian.AppendUint16(block, uint16(len(value))) //nolint:gosec // bounded by the check above
	return append(block, value...), nil
}
