// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package mockai

import (
	"encoding/binary"
	"hash/crc32"
)

// eventStreamType is the media type of an AWS event stream.
const eventStreamType = "application/vnd.amazon.eventstream"

// stringHeader is the type of a header whose value is a string.
const stringHeader = 7

// eventMessage frames one message of an AWS event stream
// (https://smithy.io/2.0/aws/amazon-eventstream.html): the length of the
// message and of its headers and the CRC-32 of those two, the headers, the
// payload, and the CRC-32 of all of that.
func eventMessage(headers [][2]string, payload []byte) []byte {
	var h []byte
	for _, f := range headers {
		h = append(h, byte(len(f[0]))) //nolint:gosec // G115: the names are literals of this package, shorter than 256 bytes
		h = append(append(h, f[0]...), stringHeader)
		h = binary.BigEndian.AppendUint16(h, uint16(len(f[1]))) //nolint:gosec // G115: the values are literals of this package, shorter than 64 KiB
		h = append(h, f[1]...)
	}
	const prelude, checksum = 8, 4
	total := prelude + checksum + len(h) + len(payload) + checksum
	b := binary.BigEndian.AppendUint32(nil, uint32(total)) //nolint:gosec // G115: a message is far below 4 GiB, which a test would have to hold
	b = binary.BigEndian.AppendUint32(b, uint32(len(h)))   //nolint:gosec // G115: at most a few headers of this package
	b = binary.BigEndian.AppendUint32(b, crc32.ChecksumIEEE(b))
	b = append(append(b, h...), payload...)
	return binary.BigEndian.AppendUint32(b, crc32.ChecksumIEEE(b))
}

// eventOf frames an event of a Bedrock stream, exceptionOf an exception its
// operation declares.
func eventOf(kind string, payload []byte) []byte {
	return eventMessage([][2]string{{":event-type", kind}, {":content-type", "application/json"}, {":message-type", "event"}}, payload)
}

func exceptionOf(kind string, payload []byte) []byte {
	return eventMessage([][2]string{{":exception-type", kind}, {":content-type", "application/json"}, {":message-type", "exception"}}, payload)
}
