// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package h3

import (
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"testing"

	"github.com/quic-go/quic-go/http3"

	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
)

// BenchmarkCount measures what the count of the unread request data costs: a
// small request, an upload and a download over loopback, client included,
// with the count and without it.
func BenchmarkCount(b *testing.B) {
	const large = 10 << 20
	content := make([]byte, large)
	for _, tt := range []struct {
		name     string
		up, down int
	}{{"request", 0, 1 << 10}, {"upload", large, 0}, {"download", 0, large}} {
		for _, counted := range []bool{false, true} {
			b.Run(fmt.Sprintf("%s/counted=%t", tt.name, counted), func(b *testing.B) {
				rt, url := serveBench(b, counted, func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.Copy(io.Discard, r.Body)
					for left := tt.down; left > 0; left -= 32 << 10 {
						_, _ = w.Write(content[:min(left, 32<<10)])
					}
				})
				b.SetBytes(int64(tt.up + tt.down))
				for b.Loop() {
					req, err := http.NewRequestWithContext(b.Context(), http.MethodPost, url, bytes.NewReader(content[:tt.up]))
					if err != nil {
						b.Fatal(err)
					}
					res, err := rt.RoundTrip(req)
					if err != nil {
						b.Fatal(err)
					}
					n, err := io.Copy(io.Discard, res.Body)
					_ = res.Body.Close()
					if n != int64(tt.down) || err != nil {
						b.Fatalf("the response has %d bytes, %v", n, err)
					}
				}
			})
		}
	}
}

// serveBench serves h on loopback and returns a client for it.
func serveBench(b *testing.B, counted bool, h http.HandlerFunc) (rt http.RoundTripper, url string) {
	b.Helper()
	ca, err := pki.NewCA(pki.CAOptions{})
	if err != nil {
		b.Fatal(err)
	}
	leaf, err := ca.Server("127.0.0.1")
	if err != nil {
		b.Fatal(err)
	}
	cert, err := leaf.TLSCertificate()
	if err != nil {
		b.Fatal(err)
	}
	pc, err := (&net.ListenConfig{}).ListenPacket(b.Context(), "udp4", "127.0.0.1:0")
	if err != nil {
		b.Fatal(err)
	}
	ep, err := Listen(pc, Config{
		TLS:              &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13, NextProtos: []string{http3.NextProtoH3}},
		Admit:            func(ctx context.Context, _ net.Addr) (context.Context, error) { return ctx, nil },
		HandshakeTimeout: headerTimeout, IdleTimeout: idleTimeout,
	})
	if err != nil {
		b.Fatal(err)
	}
	if !counted {
		ep.Suspend()
		ep.quic.Tracer = nil
		ep.Resume()
		counts := h
		h = func(w http.ResponseWriter, r *http.Request) {
			// Nothing tells the count which streams ended.
			u := r.Context().Value(servedKey{}).(*served).unread
			u.mu.Lock()
			u.gone = u.opened
			u.mu.Unlock()
			counts(w, r)
		}
	}
	srv := NewServer(Options{Handler: h, ReadHeaderTimeout: headerTimeout, IdleTimeout: idleTimeout, MaxHeaderBytes: maxHeaderBytes})
	served := make(chan struct{})
	go func() {
		defer close(served)
		if c, err := ep.Accept(); err == nil {
			srv.Serve(c)
		}
	}()
	tr := &http3.Transport{TLSClientConfig: &tls.Config{RootCAs: ca.Pool(), MinVersion: tls.VersionTLS13}, DisableCompression: true}
	b.Cleanup(func() {
		_ = tr.Close()
		_ = srv.Close()
		_ = ep.Close()
		<-served
		_ = pc.Close()
	})
	return tr, "https://" + pc.LocalAddr().String() + "/"
}
