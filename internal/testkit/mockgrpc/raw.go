// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package mockgrpc

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"time"
)

// Raw is an HTTP/2 server on loopback, without HTTP/1.1, whose handler writes its
// responses itself: a response without a status, one that is no gRPC at all, a
// stream that breaks off.
type Raw struct {
	addr      string
	srv       *http.Server
	served    chan struct{}
	handlers  sync.WaitGroup
	closeOnce sync.Once
}

// StartRaw starts a server that answers with h until Close is called or ctx
// ends, over TLS when tlsConfig is not nil. A handler breaks its stream off with
// panic(http.ErrAbortHandler).
func StartRaw(ctx context.Context, tlsConfig *tls.Config, h http.Handler) (*Raw, error) {
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("mockgrpc: listen: %w", err)
	}
	r := &Raw{addr: ln.Addr().String(), served: make(chan struct{})}
	protocols := new(http.Protocols)
	if tlsConfig != nil {
		tlsConfig = tlsConfig.Clone()
		protocols.SetHTTP2(true)
	} else {
		protocols.SetUnencryptedHTTP2(true)
	}
	r.srv = &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			r.handlers.Add(1)
			defer r.handlers.Done()
			h.ServeHTTP(w, req)
		}),
		TLSConfig:         tlsConfig,
		Protocols:         protocols,
		ReadHeaderTimeout: 10 * time.Second,
		ErrorLog:          slog.NewLogLogger(slog.DiscardHandler, slog.LevelError),
		BaseContext:       func(net.Listener) context.Context { return context.WithoutCancel(ctx) },
	}
	go func() {
		defer close(r.served)
		if tlsConfig != nil {
			_ = r.srv.ServeTLS(ln, "", "")
			return
		}
		_ = r.srv.Serve(ln)
	}()
	context.AfterFunc(ctx, r.Close)
	return r, nil
}

// Addr returns the listen address (host:port).
func (r *Raw) Addr() string { return r.addr }

// Close closes every connection and waits for the handlers. It is idempotent.
func (r *Raw) Close() {
	r.closeOnce.Do(func() {
		_ = r.srv.Close()
		<-r.served
		r.handlers.Wait()
	})
}

// Frame returns message m behind the five bytes gRPC puts before one that is not
// compressed.
func Frame(m []byte) []byte {
	out := make([]byte, 5, 5+len(m))
	binary.BigEndian.PutUint32(out[1:], uint32(len(m))) //nolint:gosec // G115: the messages of tests are small.
	return append(out, m...)
}
