// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package upstream

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
	"io"
	"net"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// frame returns an HTTP/2 frame of the given type.
func frame(kind byte, payload []byte) []byte {
	b := binary.BigEndian.AppendUint32(nil, uint32(len(payload))) //nolint:gosec // the payloads of the cases are short
	return slices.Concat(b[1:], []byte{kind, 0, 0, 0, 0, 0}, payload)
}

// settingsFrame returns a SETTINGS frame with the given names and values.
func settingsFrame(entries ...uint32) []byte {
	var b []byte
	for e := range slices.Chunk(entries, 2) {
		b = binary.BigEndian.AppendUint16(b, uint16(e[0])) //nolint:gosec // the names of the cases are short
		b = binary.BigEndian.AppendUint32(b, e[1])
	}
	return frame(frameSettings, b)
}

// piecewise is a connection from which each read gets at most size bytes.
type piecewise struct {
	net.Conn
	r    io.Reader
	size int
}

func (c *piecewise) Read(p []byte) (int, error) { return c.r.Read(p[:min(len(p), c.size)]) }

// TestShortFrames: a server's SETTINGS_MAX_FRAME_SIZE goes on as maxFrame where
// it is more, in whatever pieces it comes, and all else goes on as it is.
func TestShortFrames(t *testing.T) {
	data := frame(0, settingsFrame(settingMaxFrame, 1<<20))
	for _, tt := range []struct {
		name     string
		in, want []byte
	}{
		{"no setting", settingsFrame(), settingsFrame()},
		{"other settings", settingsFrame(1, 1<<20, 3, 250, 4, 1<<20, 6, 1<<24-1), settingsFrame(1, 1<<20, 3, 250, 4, 1<<20, 6, 1<<24-1)},
		{"the shortest that there is", settingsFrame(settingMaxFrame, 16<<10), settingsFrame(settingMaxFrame, 16<<10)},
		{"a byte less than maxFrame", settingsFrame(settingMaxFrame, maxFrame-1), settingsFrame(settingMaxFrame, maxFrame-1)},
		{"maxFrame", settingsFrame(settingMaxFrame, maxFrame), settingsFrame(settingMaxFrame, maxFrame)},
		{"a byte more", settingsFrame(settingMaxFrame, maxFrame+1), settingsFrame(settingMaxFrame, maxFrame)},
		{"more in the third byte", settingsFrame(settingMaxFrame, 0xff00), settingsFrame(settingMaxFrame, maxFrame)},
		{"more in the second byte", settingsFrame(settingMaxFrame, 1<<16), settingsFrame(settingMaxFrame, maxFrame)},
		{"net/http's own", settingsFrame(settingMaxFrame, 1<<20), settingsFrame(settingMaxFrame, maxFrame)},
		{"the longest that there is", settingsFrame(settingMaxFrame, 1<<24-1), settingsFrame(settingMaxFrame, maxFrame)},
		{"longer than there is", settingsFrame(settingMaxFrame, 1<<24), settingsFrame(settingMaxFrame, 1<<24)},
		{"longer than there is in every byte", settingsFrame(settingMaxFrame, 1<<32-1), settingsFrame(settingMaxFrame, 1<<32-1)},
		{"shorter than there is", settingsFrame(settingMaxFrame, 1), settingsFrame(settingMaxFrame, 1)},
		{
			"among others, and twice",
			settingsFrame(3, 1<<20, settingMaxFrame, 1<<20, 4, 1<<20, settingMaxFrame, 40_000, 0x0105, 1<<20),
			settingsFrame(3, 1<<20, settingMaxFrame, maxFrame, 4, 1<<20, settingMaxFrame, maxFrame, 0x0105, 1<<20),
		},
		{
			"behind other frames",
			slices.Concat(settingsFrame(3, 250), settingsFrame(), data, frame(8, []byte{0, 0, 0, 5}), settingsFrame(settingMaxFrame, 1<<20), data),
			slices.Concat(settingsFrame(3, 250), settingsFrame(), data, frame(8, []byte{0, 0, 0, 5}), settingsFrame(settingMaxFrame, maxFrame), data),
		},
		{
			"behind settings that end early",
			slices.Concat(frame(frameSettings, []byte{0, 4, 0, 0}), settingsFrame(settingMaxFrame, 1<<20)),
			slices.Concat(frame(frameSettings, []byte{0, 4, 0, 0}), settingsFrame(settingMaxFrame, maxFrame)),
		},
		{"a server that speaks HTTP/1.1", []byte("HTTP/1.1 400 Bad Request\r\n\r\n"), []byte("HTTP/1.1 400 Bad Request\r\n\r\n")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for size := 1; size <= len(tt.in); size++ {
				got, err := io.ReadAll(&shortFrames{Conn: &piecewise{r: bytes.NewReader(tt.in), size: size}})
				if err != nil || !bytes.Equal(got, tt.want) {
					t.Fatalf("in pieces of %d bytes: %x, %v, want %x", size, got, err, tt.want)
				}
			}
		})
	}
}

// secure returns the TLS setting of an Upstream whose CA bundle is caRef.
func secure() *v1alpha1.UpstreamTLS {
	return &v1alpha1.UpstreamTLS{CACertificate: &v1alpha1.SecretValue{SecretRef: v1alpha1.SecretRef{Provider: v1alpha1.SecretProviderFile, Name: caRef().Name}}}
}

// farEnd returns the near end of an in-memory connection, a TLS configuration of
// a server at the far one that speaks HTTP/2, and the secrets with its CA.
func farEnd(t *testing.T) (near, far net.Conn, cfg *tls.Config, secrets secretStore) {
	t.Helper()
	ca, err := pki.NewCA(pki.CAOptions{})
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := ca.Server("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err = leaf.ServerTLS(nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg.NextProtos = []string{alpnH2}
	near, far = net.Pipe()
	return near, far, cfg, secretStore{caRef(): ca.CertPEM}
}

// TestHTTP2Settings: an HTTP/2 server learns first that 256 KiB of a response may
// come before somebody reads it, and that no frame may be longer than 64 KiB.
func TestHTTP2Settings(t *testing.T) {
	near, raw, cfg, secrets := farEnd(t)
	defer func() { _ = raw.Close() }()
	far := tls.Server(raw, cfg)
	f := newFixture(t)
	f.m = NewManager(Options{Clock: f.clk, Rand: lowSource{}, Dial: func(context.Context, string, string) (net.Conn, error) { return near, nil }})
	u := newUpstream("orders", "127.0.0.1:8443")
	u.Spec.TLS = secure()
	u.Spec.Retries = &v1alpha1.Retries{Attempts: ptr[int32](0)}
	leg := goLeg(t.Context(), f.upstream(f.compile(secrets, Config{Upstream: u}), "orders"), outbound(exchange(http.MethodGet, "/"), nil))

	const preface = "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n"
	b := make([]byte, len(preface)+frameHeader)
	if _, err := io.ReadFull(far, b); err != nil {
		t.Fatal(err)
	}
	head := b[len(preface):]
	b = make([]byte, int(head[0])<<16|int(head[1])<<8|int(head[2]))
	if _, err := io.ReadFull(far, b); err != nil || head[3] != frameSettings {
		t.Fatalf("the first frame has the type %d: %v", head[3], err)
	}
	got := map[uint16]uint32{}
	for e := range slices.Chunk(b, settingBytes) {
		got[binary.BigEndian.Uint16(e)] = binary.BigEndian.Uint32(e[settingName:])
	}
	const windowOfStream = 4
	if got[windowOfStream] != 256<<10 || got[settingMaxFrame] != 64<<10 {
		t.Errorf("the server got a window of %d bytes and frames of %d, want 256 and 64 KiB", got[windowOfStream], got[settingMaxFrame])
	}
	_ = raw.Close()
	if res := await(t, leg); res.err == nil {
		t.Error("the leg has an answer from a server that is gone")
	}
}

// oneConn is a listener that accepts the one connection c.
type oneConn struct {
	c      chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func (l *oneConn) Accept() (net.Conn, error) {
	select {
	case c := <-l.c:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *oneConn) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (*oneConn) Addr() net.Addr { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 8443} }

// TestHTTP2ResponseAhead: an HTTP/2 Endpoint gets 256 KiB of a response out
// before somebody reads it, the rest as it is read, and responses that nobody
// reads do not hold up another one on their connection.
func TestHTTP2ResponseAhead(t *testing.T) {
	const size, piece = 5 << 20, 4 << 10
	synctest.Test(t, func(t *testing.T) {
		var sent [8]atomic.Int64
		near, far, cfg, secrets := farEnd(t)
		ln := &oneConn{c: make(chan net.Conn, 1), closed: make(chan struct{})}
		ln.c <- far
		srv := &http.Server{TLSConfig: cfg, ReadHeaderTimeout: time.Hour, Protocols: new(http.Protocols), Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			i, err := strconv.Atoi(r.URL.Path[1:])
			if err != nil {
				return
			}
			for range size / piece {
				n, err := w.Write(make([]byte, piece))
				if sent[i].Add(int64(n)); err != nil {
					return
				}
			}
		})}
		srv.Protocols.SetHTTP2(true)
		var wg sync.WaitGroup
		wg.Go(func() { _ = srv.ServeTLS(ln, "", "") })

		f := &fixture{t: t}
		f.m = NewManager(Options{Clock: clock.Real(), Rand: lowSource{}, Dial: func(context.Context, string, string) (net.Conn, error) { return near, nil }})
		u := newUpstream("orders", "127.0.0.1:8443")
		u.Spec.TLS = secure()
		orders := f.upstream(f.compile(secrets, Config{Upstream: u}), "orders")
		get := func(path string) *snapshot.UpstreamResponse {
			o := outbound(exchange(http.MethodGet, path), nil)
			o.Deadline = time.Now().Add(time.Hour)
			r, err := orders.Leg(t.Context(), o, Target{})
			if err != nil {
				t.Fatalf("Leg: %v", err)
			}
			return r
		}
		var waiting []*snapshot.UpstreamResponse
		for i := range sent {
			waiting = append(waiting, get("/"+strconv.Itoa(i)))
		}
		time.Sleep(time.Second)
		for i := range sent {
			// The server's net/http holds up to a piece.
			if n := sent[i].Load(); n < 256<<10-piece || n > 256<<10+2*piece {
				t.Errorf("the Endpoint got %d bytes of the response %d out, want 256 KiB", n, i)
			}
		}
		if b := readAll(t, get("/none")); b != "" {
			t.Errorf("got %q", b)
		}
		for i, r := range waiting {
			if b := readAll(t, r); len(b) != size {
				t.Errorf("read %d bytes of the response %d, want %d", len(b), i, size)
			}
		}
		_, _, _ = srv.Close(), near.Close(), far.Close()
		wg.Wait()
	})
}

// lengths remembers the longest buffer that somebody reads r into.
type lengths struct {
	r       io.Reader
	longest atomic.Int64
}

func (l *lengths) Read(p []byte) (int, error) {
	l.longest.Store(max(l.longest.Load(), int64(len(p))))
	return l.r.Read(p)
}

// TestRequestBuffer: over HTTP/1.1 and HTTP/2 the body of a request goes out
// through a buffer of at most 32 KiB, also to a server that takes frames of
// 1 MiB, as net/http's does (docs/architecture/03-data-plane.md "Bounded
// resources").
func TestRequestBuffer(t *testing.T) {
	const size = 2 << 20
	for _, tt := range []struct {
		name  string
		start func(*testing.T, http.HandlerFunc) *server
		major int
	}{
		{"HTTP/1.1", func(t *testing.T, h http.HandlerFunc) *server { return newServer(t, h) }, 1},
		{"HTTP/2", newTLSServer, 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var got atomic.Int64
			srv := tt.start(t, func(_ http.ResponseWriter, r *http.Request) {
				n, _ := io.Copy(io.Discard, r.Body)
				got.Store(n)
			})
			f := newFixture(t)
			u := newUpstream("orders", srv.addr)
			var secrets secretStore
			if tt.major == 2 {
				u.Spec.TLS = secure()
				secrets = caStore(srv.Server)
			}
			orders := f.upstream(f.compile(secrets, Config{Upstream: u}), "orders")
			send := func(b *body.Request) {
				o := outbound(exchange(http.MethodPost, "/"), nil)
				o.Body = b
				r, err := orders.Leg(t.Context(), o, Target{})
				if err != nil {
					t.Fatalf("Leg: %v", err)
				}
				readAll(t, r)
			}
			// The first response tells what frames the server takes.
			send(emptyBody())
			if v := srv.last().ProtoMajor; v != tt.major {
				t.Fatalf("the Endpoint got a request over HTTP/%d", v)
			}
			for _, length := range []int64{-1, size} {
				b := &lengths{r: bytes.NewReader(make([]byte, size))}
				q := &body.Request{}
				q.SetStream(b, length, size)
				send(q)
				if n := b.longest.Load(); got.Load() != size || n > 32<<10 {
					t.Errorf("a body with the declared length %d goes out through a buffer of %d bytes, and %d of its %d bytes arrive", length, n, got.Load(), size)
				}
			}
		})
	}
}
