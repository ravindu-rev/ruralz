// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package statestore

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// burst sends many GET requests at once, each one HTTP/2 frame written
// ahead, on connections opened before. A client of net/http takes longer to
// send thousands of them on a busy machine, above all under the race
// detector, than the State Store's replies can be held.
type burst struct {
	e *env
	// admitted and refused are how a body reads that the Upstream sent, and
	// one of a request the State client skipped: a burst decodes no header.
	admitted, refused []byte
	conns             []*burstConn
	// passed and skipped count the answers, and failed is the first other
	// one, or the first error.
	passed, skipped atomic.Int64
	failed          atomic.Pointer[error]
	readers         sync.WaitGroup
}

// burstConn is one connection of a burst.
type burstConn struct {
	nc net.Conn
	r  *bufio.Reader
	// requests is how many requests the connection sends, within the
	// streams the server allows.
	requests int
}

// The frame types, flags and the setting of RFC 9113 that a burst needs.
const (
	frameData, frameHeaders, frameReset  = 0x0, 0x1, 0x3
	frameSettings, framePing, frameLeave = 0x4, 0x6, 0x7
	frameWindow                          = 0x8
	flagAck, flagEndStream, flagEndHead  = 0x1, 0x1, 0x4
	settingStreams                       = 0x3
	frameHead                            = 9
	// moreWindow is what a connection takes of answers beside the 64 KiB
	// every one does.
	moreWindow = 1 << 20
)

// frame returns an HTTP/2 frame.
func frame(kind, flags byte, stream uint32, payload []byte) []byte {
	n := len(payload)
	b := append(make([]byte, 0, frameHead+n), byte(n>>16), byte(n>>8), byte(n), kind, flags) //nolint:gosec // G115: a frame of a few bytes.
	return append(binary.BigEndian.AppendUint32(b, stream), payload...)
}

// frame reads the next frame of the server.
func (c *burstConn) frame() (kind, flags byte, stream uint32, payload []byte, err error) {
	var head [frameHead]byte
	if _, err = io.ReadFull(c.r, head[:]); err != nil {
		return 0, 0, 0, nil, err
	}
	payload = make([]byte, int(head[0])<<16|int(head[1])<<8|int(head[2]))
	_, err = io.ReadFull(c.r, payload)
	return head[3], head[4], binary.BigEndian.Uint32(head[5:]), payload, err
}

// requestHead returns the HPACK block of a GET request of path with the
// header given as names and values: the static entries of the method and
// the scheme, and literals that no table keeps (RFC 7541), so it is the
// same in every request. Names and values are shorter than 127 bytes.
func requestHead(authority, path string, header ...string) []byte {
	text := func(b []byte, s string) []byte { return append(append(b, byte(len(s))), s...) } //nolint:gosec // G115: below 127.
	b := text([]byte{0x82, 0x86, 0x01}, authority)
	b = text(append(b, 0x04), path)
	for i := 0; i+1 < len(header); i += 2 {
		b = text(text(append(b, 0x00), header[i]), header[i+1])
	}
	return b
}

// openBurst opens the connections that n requests to the Node's web
// listener need, by prior knowledge of h2c, which end timeout from now.
func openBurst(e *env, n int, timeout time.Duration) *burst {
	e.t.Helper()
	b := &burst{e: e, refused: []byte(`"code":"RZ-STS-004"`)}
	e.t.Cleanup(func() {
		for _, c := range b.conns {
			_ = c.nc.Close()
		}
		b.readers.Wait()
	})
	for left := n; left > 0; {
		c, err := b.open(time.Now().Add(timeout))
		if err != nil {
			e.t.Fatalf("a connection of the burst: %v", err)
		}
		c.requests = min(c.requests, left)
		left -= c.requests
	}
	return b
}

// open opens a connection and reads how many streams the server allows.
func (b *burst) open(deadline time.Time) (*burstConn, error) {
	nc, err := (&net.Dialer{}).DialContext(b.e.t.Context(), "tcp", strings.TrimPrefix(b.e.node.URL("web"), "http://"))
	if err != nil {
		return nil, err
	}
	c := &burstConn{nc: nc, r: bufio.NewReader(nc)}
	b.conns = append(b.conns, c)
	hello := bytes.Join([][]byte{
		[]byte("PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n"), frame(frameSettings, 0, 0, nil),
		frame(frameWindow, 0, 0, binary.BigEndian.AppendUint32(nil, moreWindow)),
	}, nil)
	if _, err := nc.Write(hello); errors.Join(err, nc.SetDeadline(deadline)) != nil {
		return nil, errors.Join(err, errors.New("the preface was not sent"))
	}
	for {
		kind, flags, _, settings, err := c.frame()
		if err != nil {
			return nil, err
		}
		if kind != frameSettings || flags&flagAck != 0 {
			continue
		}
		for ; len(settings) >= 6; settings = settings[6:] {
			if binary.BigEndian.Uint16(settings) == settingStreams {
				c.requests = int(binary.BigEndian.Uint32(settings[2:]))
			}
		}
		if c.requests == 0 {
			return nil, errors.New("the server does not say how many streams it allows")
		}
		_, err = nc.Write(frame(frameSettings, flagAck, 0, nil))
		return c, err
	}
}

// send sends the requests and has their answers counted.
func (b *burst) send(path string, header ...string) {
	for _, c := range b.conns {
		head := requestHead(c.nc.RemoteAddr().String(), path, header...)
		var all []byte
		for i := range c.requests {
			all = append(all, frame(frameHeaders, flagEndStream|flagEndHead, uint32(2*i+1), head)...)
		}
		b.readers.Go(func() { b.read(c) })
		b.readers.Go(func() {
			if _, err := c.nc.Write(all); err != nil {
				b.fail(fmt.Errorf("send the burst: %w", err))
			}
		})
	}
}

// read counts the answers of c until every request has one.
func (b *burst) read(c *burstConn) {
	bodies := map[uint32][]byte{}
	var seen []byte
	defer func() { b.e.top.Capture("inflight-client", seen) }()
	for left := c.requests; left > 0; {
		kind, flags, stream, payload, err := c.frame()
		switch {
		case err != nil:
			b.fail(fmt.Errorf("%d requests without an answer: %w", left, err))
			return
		case kind == frameLeave:
			b.fail(errors.New("the server ended a connection of the burst"))
			return
		case kind == frameReset:
			b.fail(errors.New("the server reset a request"))
			left--
		case kind == framePing && flags&flagAck == 0:
			if _, err := c.nc.Write(frame(framePing, flagAck, 0, payload)); err != nil {
				b.fail(err)
			}
		case kind == frameData:
			bodies[stream] = append(bodies[stream], payload...)
		}
		if (kind == frameData || kind == frameHeaders) && flags&flagEndStream != 0 {
			left--
			seen = append(seen, bodies[stream]...)
			b.count(bodies[stream])
		}
	}
}

// count counts an answer by its body.
func (b *burst) count(body []byte) {
	switch {
	case bytes.Equal(body, b.admitted):
		b.passed.Add(1)
	case bytes.Contains(body, b.refused):
		b.skipped.Add(1)
	default:
		b.fail(statusError{response{header: http.Header{}, body: body}})
	}
}

// fail keeps the first failure.
func (b *burst) fail(err error) { b.failed.CompareAndSwap(nil, &err) }
