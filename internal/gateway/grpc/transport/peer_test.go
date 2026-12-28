// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package transport

import (
	"bufio"
	"encoding/binary"
	"io"
	"net"
	"sync"
	"testing"
)

// HTTP/2 frame types and flags that a peer uses (RFC 9113 section 6).
const (
	frameData      = 0x0
	frameHeaders   = 0x1
	frameRST       = 0x3
	framePing      = 0x6
	frameGoAway    = 0x7
	frameWindow    = 0x8
	flagEnd        = 0x1
	flagAck        = 0x1
	flagEndHeaders = 0x4
	refusedStream  = 0x7
)

// frame is an HTTP/2 frame.
type frame struct {
	kind, flags byte
	stream      uint32
	payload     []byte
}

// peer is the server's end of one HTTP/2 connection, for a test that decides
// which frame goes out when.
type peer struct {
	net.Conn
	// n numbers the connections of a listener from 0.
	n int
	r *bufio.Reader
	w sync.Mutex
}

// listen serves connections with serve, one goroutine for each, and returns the
// address. The preface was read and answered by the frames of settings.
func listen(t *testing.T, serve func(p *peer), settings func(n int) []byte) string {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var all sync.WaitGroup
	var mu sync.Mutex
	var open []net.Conn
	all.Go(func() {
		for n := 0; ; n++ {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			open = append(open, c)
			mu.Unlock()
			all.Go(func() {
				defer func() { _ = c.Close() }()
				p := &peer{Conn: c, n: n, r: bufio.NewReader(c)}
				if _, err := io.ReadFull(p.r, make([]byte, len("PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n"))); err != nil {
					return
				}
				var s []byte
				if settings != nil {
					s = settings(n)
				}
				p.send(frame{kind: typeSettings, payload: s})
				serve(p)
			})
		}
	})
	t.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		for _, c := range open {
			_ = c.Close()
		}
		mu.Unlock()
		all.Wait()
	})
	return ln.Addr().String()
}

// maxStreams are the settings that allow n streams.
func maxStreams(n uint32) []byte {
	return binary.BigEndian.AppendUint32([]byte{0, maxConcurrentStreams}, n)
}

// send writes frames in one piece.
func (p *peer) send(frames ...frame) {
	var b []byte
	for _, f := range frames {
		size := binary.BigEndian.AppendUint32(nil, uint32(len(f.payload))) //nolint:gosec // G115: the payloads of tests are small.
		b = append(append(b, size[1:]...), f.kind, f.flags)
		b = binary.BigEndian.AppendUint32(b, f.stream)
		b = append(b, f.payload...)
	}
	p.w.Lock()
	defer p.w.Unlock()
	_, _ = p.Write(b)
}

// any returns the client's next frame, whatever it is, and answers its settings. ok is
// false once the connection ended.
func (p *peer) any() (f frame, ok bool) {
	var h [frameHeader]byte
	if _, err := io.ReadFull(p.r, h[:]); err != nil {
		return f, false
	}
	f = frame{kind: h[3], flags: h[4], stream: binary.BigEndian.Uint32(h[5:])}
	f.payload = make([]byte, int(h[0])<<16|int(h[1])<<8|int(h[2]))
	if _, err := io.ReadFull(p.r, f.payload); err != nil {
		return f, false
	}
	if f.kind == typeSettings && f.flags&flagAck == 0 {
		p.send(frame{kind: typeSettings, flags: flagAck})
	}
	return f, true
}

// next returns the client's next frame of a call, or a PING's answer. ok is false once
// the connection ended.
func (p *peer) next() (f frame, ok bool) {
	for {
		f, ok := p.any()
		if !ok || f.kind == frameHeaders || f.kind == frameData || f.kind == frameRST || f.kind == framePing {
			return f, ok
		}
	}
}

// call returns the stream of the client's next call.
func (p *peer) call() (stream uint32, ok bool) {
	for {
		f, ok := p.next()
		if !ok || f.kind == frameHeaders {
			return f.stream, ok
		}
	}
}

// block encodes a header block in literal fields without Huffman coding (RFC
// 7541 section 6.2.2). A status of 200 comes first unless the block is a trailer.
func block(trailer bool, fields ...string) []byte {
	var b []byte
	if !trailer {
		b = []byte{0x88}
	}
	for i, s := range fields {
		if i%2 == 0 {
			b = append(b, 0)
		}
		b = append(b, byte(len(s))) //nolint:gosec // G115: the fields of tests are short.
		b = append(b, s...)
	}
	return b
}

// headers are the response headers of a stream.
func headers(stream uint32) frame {
	return frame{kind: frameHeaders, flags: flagEndHeaders, stream: stream, payload: block(false, "content-type", "application/grpc")}
}

// trailer ends a stream with a status code.
func trailer(stream uint32, status string) frame {
	return frame{kind: frameHeaders, flags: flagEndHeaders | flagEnd, stream: stream, payload: block(true, "grpc-status", status)}
}

// data is a message, or whatever else stands in its place.
func data(stream uint32, b []byte) frame { return frame{kind: frameData, stream: stream, payload: b} }

// answer sends a whole response with one message.
func (p *peer) answer(stream uint32, message []byte) {
	p.send(headers(stream), data(stream, message), trailer(stream, "0"))
}

// goAway tells the client that streams above last were not looked at and that no
// more come.
func goAway(last uint32) frame {
	return frame{kind: frameGoAway, payload: binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint32(nil, last), 0)}
}

// refuse ends a stream that the server did not look at.
func refuse(stream uint32) frame {
	return frame{kind: frameRST, stream: stream, payload: binary.BigEndian.AppendUint32(nil, refusedStream)}
}

// ping asks for an answer, which comes once the client read what was sent before.
func ping() frame { return frame{kind: framePing, payload: make([]byte, 8)} }
