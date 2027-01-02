// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package transport

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockgrpc"
)

// patience bounds the wait for what other goroutines do. No test passes or fails
// by how much of it is used up.
const patience = 30 * time.Second

// maxMessage is the limit of the messages in tests that do not name another.
const maxMessage = 8 << 20

// rig is a pool to one address, on a clock that the test moves.
type rig struct {
	*Pool
	addr  string
	clk   *clocktest.Fake
	dials atomic.Int64
}

// newRig returns a pool to addr whose options change changes.
func newRig(t *testing.T, addr string, change func(*Options)) *rig {
	t.Helper()
	r := &rig{addr: addr, clk: clocktest.New(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))}
	o := Options{
		Clock: r.clk,
		Dial: func(ctx context.Context) (net.Conn, error) {
			r.dials.Add(1)
			return (&net.Dialer{}).DialContext(ctx, "tcp", addr)
		},
		PrefaceTimeout: time.Second,
		IdleTimeout:    90 * time.Second,
		MaxHeaderBytes: 16 << 10,
	}
	if change != nil {
		change(&o)
	}
	r.Pool = NewPool(o)
	t.Cleanup(func() {
		r.CloseIdleConnections()
		eventually(t, "the pool to be empty", func() bool {
			r.CloseIdleConnections()
			r.mu.Lock()
			defer r.mu.Unlock()
			return len(r.members) == 0 && len(r.opening()) == 0
		})
	})
	return r
}

// wrap returns the conn of a connection whose goroutines do not panic.
func wrap(t *testing.T, c net.Conn) *conn {
	return newConn(c, func() {}, func() {}, func(f goroutine.Fault) { t.Error(f) })
}

// opening returns the connections being opened, for a caller with the mutex.
func (r *rig) opening() []*dialing { return r.Pool.dials }

// eventually waits until cond holds.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for end := time.Now().Add(patience); !cond(); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("waited %v for %s", patience, what)
		}
	}
}

// server starts a gRPC server for the test.
func server(t *testing.T, c mockgrpc.Config) *mockgrpc.Server {
	t.Helper()
	s, err := mockgrpc.Start(t.Context(), c)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

// raw starts an HTTP/2 server that answers with h.
func raw(t *testing.T, h http.HandlerFunc) *mockgrpc.Raw {
	t.Helper()
	s, err := mockgrpc.StartRaw(t.Context(), nil, h)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

// request returns the request of a call.
func (r *rig) request(ctx context.Context, c *Call, header http.Header, body io.ReadCloser, size int64) *http.Request {
	if c.MaxMessage == 0 {
		c.MaxMessage = maxMessage
	}
	if header == nil {
		header = http.Header{}
	}
	return (&http.Request{
		Method:        http.MethodPost,
		URL:           &url.URL{Scheme: "http", Host: r.addr, Path: "/a.B/C"},
		Header:        header,
		Body:          body,
		ContentLength: size,
	}).WithContext(With(ctx, c))
}

// reply is the answer to a unary call: the header section of the response, the
// length that it says and the trailers. Its StatusCode is 0 when none came.
type reply struct {
	StatusCode      int
	Header, Trailer http.Header
	ContentLength   int64
}

// unary sends a unary call and returns its answer, with the message read.
func (r *rig) unary(ctx context.Context, c *Call, header http.Header, msg string) (reply, string, error) {
	resp, err := r.RoundTrip(r.request(ctx, c, header, io.NopCloser(bytes.NewReader([]byte(msg))), int64(len(msg))))
	if err != nil {
		return reply{}, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	return reply{resp.StatusCode, resp.Header, resp.Trailer, resp.ContentLength}, string(b), err
}

// uplink is the client's side of a streamed call, whose messages run sends.
type uplink struct {
	run  func(s Sender)
	runs sync.WaitGroup

	mu     sync.Mutex
	starts int
	held   int
}

func (u *uplink) Read([]byte) (int, error) { return 0, errors.New("an uplink is not read") }

func (u *uplink) Close() error { return errors.New("an uplink is not closed by the pool") }

func (u *uplink) Start(s Sender) {
	u.mu.Lock()
	u.starts++
	u.mu.Unlock()
	if u.run != nil {
		u.runs.Go(func() { u.run(s) })
	}
}

func (u *uplink) Hold() {
	u.mu.Lock()
	u.held++
	u.mu.Unlock()
}

// counts returns how often the uplink was started and held.
func (u *uplink) counts() (starts, held int) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.starts, u.held
}

// sending returns an uplink that sends the messages and ends.
func sending(msgs ...string) *uplink {
	return &uplink{run: func(s Sender) {
		for _, m := range msgs {
			if s.Send([]byte(m)) != nil {
				return
			}
		}
		_ = s.CloseSend()
	}}
}

// stream opens a streamed call.
func (r *rig) stream(ctx context.Context, c *Call, up *uplink) (*http.Response, error) {
	return r.RoundTrip(r.request(ctx, c, nil, up, -1))
}

// messagesOf reads the messages of a streamed call's body to its end, whose
// io.EOF is no error.
func messagesOf(body io.Reader) ([]string, error) {
	var out []string
	for {
		m, err := next(body)
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return out, err
		}
		out = append(out, m)
	}
}

// next reads one message of a streamed call's body, which is not compressed.
func next(body io.Reader) (string, error) {
	m, zipped, err := nextRaw(body)
	if err == nil && zipped {
		return "", errors.New("the message is compressed")
	}
	return m, err
}

// nextRaw reads one message of a streamed call's body as it came.
func nextRaw(body io.Reader) (m string, zipped bool, err error) {
	var head [prefix]byte
	if _, err := io.ReadFull(body, head[:]); err != nil {
		return "", false, err
	}
	if head[0] > zippedFlag {
		return "", false, fmt.Errorf("the flags of a message are %#x", head[0])
	}
	b := make([]byte, binary.BigEndian.Uint32(head[1:]))
	if _, err := io.ReadFull(body, b); err != nil {
		return "", false, fmt.Errorf("in a message: %w", errors.Join(err, io.ErrUnexpectedEOF))
	}
	return string(b), head[0] == zippedFlag, nil
}
