// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package controlstream

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	controlv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1"
	"github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1/controlv1connect"
)

// TestAbortEndsABlockedSend: sends to a Node that reads nothing block on
// flow control and would never end, and Abort fails the blocked one and the
// Receive beside it at once.
func TestAbortEndsABlockedSend(t *testing.T) {
	ender := make(chan StreamEnder, 1)
	received, sent := make(chan error, 1), make(chan error, 1)
	s := serve(t, handlerFuncs{stream: func(_ context.Context, _ Peer, ss ServerStream) error {
		if _, err := ss.Receive(); err != nil {
			return err
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			_, err := ss.Receive()
			received <- err
		}()
		e, _ := ss.(StreamEnder)
		ender <- e
		var err error
		for err == nil {
			err = ss.Send(&controlv1.StreamResponse{Message: &controlv1.StreamResponse_Snapshot{Snapshot: &controlv1.Snapshot{Chunk: make([]byte, MaxChunkBytes)}}})
		}
		<-done
		sent <- err
		return err
	}})
	st, err := s.client(t, s.nodeCertificate(t)).Open(t.Context(), &controlv1.Hello{})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	e := <-ender
	if e == nil {
		t.Fatal("the stream is no StreamEnder")
	}
	e.Abort()
	for name, ch := range map[string]chan error{"Send": sent, "Receive": received} {
		if err := <-ch; err == nil {
			t.Errorf("%s after Abort succeeded", name)
		}
	}
	e.Abort()
	for err == nil {
		_, err = st.Receive()
	}
	if code, coded := errcode.CodeOf(err); coded {
		t.Errorf("the Node read %s of a reset stream", code)
	}
}

// TestStopReceivingKeepsTheError: a handler that stops its receiving
// goroutine, waits for it and returns an error still sends the Node that
// error.
func TestStopReceivingKeepsTheError(t *testing.T) {
	s := serve(t, handlerFuncs{stream: func(_ context.Context, _ Peer, ss ServerStream) error {
		if _, err := ss.Receive(); err != nil {
			return err
		}
		done := make(chan error, 1)
		go func() {
			_, err := ss.Receive()
			done <- err
		}()
		e, ok := ss.(StreamEnder)
		if !ok {
			return errors.New("the stream is no StreamEnder")
		}
		e.StopReceiving()
		if err := <-done; err == nil {
			return errors.New("Receive returned a message nobody sent")
		}
		return errcode.Errorf(CodeNodeTaken, "a newer stream")
	}})
	st, err := s.client(t, s.nodeCertificate(t)).Open(t.Context(), &controlv1.Hello{})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err = st.Receive(); err == nil {
		t.Fatal("the stream did not end")
	}
	if code, _ := errcode.CodeOf(err); code != CodeNodeTaken {
		t.Errorf("the stream ended with %v, want %s", err, CodeNodeTaken)
	}
}

// TestMalformedReachesTheNode: a message outside its documented form ends
// the stream as InvalidArgument, with the reason.
func TestMalformedReachesTheNode(t *testing.T) {
	err := toWire(fmt.Errorf("%w: a nonce of 3 bytes", ErrMalformed))
	if got := connect.CodeOf(err); got != connect.CodeInvalidArgument || !strings.Contains(err.Error(), "a nonce of 3 bytes") {
		t.Errorf("toWire(ErrMalformed) = %v, want InvalidArgument with the reason", err)
	}
}

// TestRequireUnexpired: a request on a connection whose certificate expired
// after the handshake is refused with RZ-CP-003 in its own protocol, one
// before the expiry or without a certificate passes.
func TestRequireUnexpired(t *testing.T) {
	ca := newAuthority(t, "node CA")
	pair := ca.issue(t, x509.ExtKeyUsageClientAuth)
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	now := leaf.NotAfter
	h := RequireUnexpired(func() time.Time { return now }, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) }))
	serveTo := func(contentType string, state *tls.ConnectionState) *httptest.ResponseRecorder {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, controlv1connect.ControlStreamStreamProcedure, nil)
		r.TLS = state
		if contentType != "" {
			r.Header.Set("Content-Type", contentType)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	node := &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{leaf, ca.cert}}}
	if w := serveTo("application/grpc", node); w.Code != http.StatusTeapot {
		t.Errorf("at the certificate's last instant = %d, want the handler's answer", w.Code)
	}
	now = now.Add(time.Second)
	if w := serveTo("application/grpc", node); w.Code != http.StatusOK || w.Header().Get("Connection") != "close" ||
		w.Header().Get("Grpc-Status") != "7" || !strings.Contains(w.Header().Get("Grpc-Message"), "expired") {
		t.Errorf("gRPC after the expiry = %d %v, want PermissionDenied and the connection closed", w.Code, w.Header())
	}
	if w := serveTo("", node); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), CodeIdentity) {
		t.Errorf("HTTP after the expiry = %d %s, want 403 with %s", w.Code, w.Body, CodeIdentity)
	}
	for name, state := range map[string]*tls.ConnectionState{"no certificate": {}, "no TLS": nil} {
		if w := serveTo("application/grpc", state); w.Code != http.StatusTeapot {
			t.Errorf("%s = %d, want the handler's answer", name, w.Code)
		}
	}
}
