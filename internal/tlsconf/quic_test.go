// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package tlsconf

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"slices"
	"testing"
)

// The HTTP/3 side of a listener: TLS 1.3 whatever tls.minVersion says, ALPN
// h3, the certificates and the client-certificate rule of the TCP side, the
// request mode recorded through the handshake's context. The handshakes run
// between two tls.QUICConn values, without packets.

// quicPeer is one side of an in-memory QUIC handshake.
type quicPeer struct {
	conn *tls.QUICConn
	done bool
	err  error // the peer's own QUICErrorEvent
}

// quicOutcome is what both sides of a handshake ended with.
type quicOutcome struct {
	client, server       tls.ConnectionState
	clientErr, serverErr error
	// tickets counts the session tickets the server sent.
	tickets int
}

// quicHandshake runs one handshake: ctx is the context of the server's side,
// as a QUIC server hands the connection's. It stops at the first side that
// failed and reports each side's own error.
func quicHandshake(ctx context.Context, t *testing.T, server, client *tls.Config) quicOutcome {
	t.Helper()
	srv := &quicPeer{conn: tls.QUICServer(&tls.QUICConfig{TLSConfig: server})}
	cli := &quicPeer{conn: tls.QUICClient(&tls.QUICConfig{TLSConfig: client})}
	defer func() { _, _ = srv.conn.Close(), cli.conn.Close() }()
	srv.conn.SetTransportParameters(nil)
	cli.conn.SetTransportParameters(nil)
	var out quicOutcome
	finish := func() quicOutcome {
		out.client, out.server = cli.conn.ConnectionState(), srv.conn.ConnectionState()
		out.clientErr, out.serverErr = cli.err, srv.err
		return out
	}
	if cli.err = cli.conn.Start(t.Context()); cli.err != nil { //nolint:contextcheck // ctx is the server's, which a case may cancel.
		return finish()
	}
	if srv.err = srv.conn.Start(ctx); srv.err != nil {
		return finish()
	}
	for idle, from, to := 0, cli, srv; idle < 2; {
		ev := from.conn.NextEvent()
		switch ev.Kind {
		case tls.QUICNoEvent:
			idle++
			from, to = to, from
			continue
		case tls.QUICWriteData:
			if from == srv && srv.done {
				out.tickets++
			}
			if to.err = to.conn.HandleData(ev.Level, ev.Data); to.err != nil {
				return finish()
			}
		case tls.QUICHandshakeDone:
			from.done = true
			if from == srv {
				if srv.err = srv.conn.SendSessionTicket(tls.QUICSessionTicketOptions{}); srv.err != nil {
					return finish()
				}
			}
		case tls.QUICErrorEvent:
			from.err = ev.Err
			return finish()
		default:
			// Secrets and transport parameters: no packets are protected.
		}
		idle = 0
	}
	if !cli.done || !srv.done {
		t.Fatalf("handshake stalled: client done %v, server done %v", cli.done, srv.done)
	}
	return finish()
}

// quicClientFor is clientFor for an HTTP/3 client.
func quicClientFor(ca *testCA, sni string) *tls.Config {
	c := clientFor(ca, sni)
	c.MinVersion = tls.VersionTLS13
	c.NextProtos = []string{ProtoH3}
	return c
}

func (f *listenerFixture) quicServer() *tls.Config {
	return QUICServer(ServerOptions{State: f.state.Load})
}

// TestQUICServerVersionAndALPN serves TLS 1.3 with ALPN h3 under both
// values of tls.minVersion, and only that protocol.
func TestQUICServerVersionAndALPN(t *testing.T) {
	for _, minVersion := range []string{Version13, Version12} {
		t.Run("minVersion "+minVersion, func(t *testing.T) {
			f := newListenerFixture(t)
			f.set(t, ListenerOptions{MinVersion: minVersion})
			base := f.quicServer()
			for name, cfg := range map[string]*tls.Config{"listener": base, "state": f.state.Load().QUICConfig()} {
				if cfg.MinVersion != tls.VersionTLS13 || cfg.MaxVersion != tls.VersionTLS13 || !slices.Equal(cfg.NextProtos, []string{"h3"}) {
					t.Fatalf("%s configuration: TLS %x to %x, ALPN %q", name, cfg.MinVersion, cfg.MaxVersion, cfg.NextProtos)
				}
			}
			out := quicHandshake(t.Context(), t, base, quicClientFor(f.ca, "api.example.com"))
			if out.clientErr != nil || out.serverErr != nil {
				t.Fatalf("handshake: client %v, server %v", out.clientErr, out.serverErr)
			}
			if out.server.Version != tls.VersionTLS13 || out.server.NegotiatedProtocol != ProtoH3 {
				t.Fatalf("negotiated %x %q", out.server.Version, out.server.NegotiatedProtocol)
			}
			// The TCP side of the same state keeps its own list.
			if got := f.state.Load().Config().NextProtos; !slices.Equal(got, NextProtos()) {
				t.Fatalf("the TCP side offers %q", got)
			}

			h2 := quicClientFor(f.ca, "api.example.com")
			h2.NextProtos = NextProtos()
			if out := quicHandshake(t.Context(), t, base, h2); out.serverErr == nil {
				t.Fatal("a QUIC client that offers no h3 was accepted")
			}
		})
	}
}

// TestQUICServerCertificates serves the certificates of the TCP side: by
// SNI, the first by name without one, and a rotated one to the next
// handshake.
func TestQUICServerCertificates(t *testing.T) {
	f := newListenerFixture(t)
	srv := f.quicServer()
	served := func(sni string) string {
		t.Helper()
		out := quicHandshake(t.Context(), t, srv, quicClientFor(f.ca, sni))
		if out.clientErr != nil || out.serverErr != nil {
			t.Fatalf("SNI %s: client %v, server %v", sni, out.clientErr, out.serverErr)
		}
		return out.client.PeerCertificates[0].Subject.CommonName
	}
	for sni, want := range map[string]string{"api.example.com": "b-api", "rsa.example.com": "c-rsa", "127.0.0.1": "a-default"} {
		if got := served(sni); got != want {
			t.Errorf("SNI %s: served %q, want %q", sni, got, want)
		}
	}
	next := f.ca.issue(t, leafOpts{cn: "b-api-v2", dns: []string{"api.example.com"}})
	f.store.rotate(ref("b-api.crt"), next.certPEM)
	f.store.rotate(ref("b-api.key"), next.keyPEM)
	if got := served("api.example.com"); got != "b-api-v2" {
		t.Errorf("after the rotation: served %q", got)
	}
}

// TestQUICServerClientCertMode asks for a client certificate exactly while
// the published state does, records the mode on the recorder of the
// handshake's context, leaves the certificate unverified, and sends no
// session ticket that would let a later handshake skip the request.
func TestQUICServerClientCertMode(t *testing.T) {
	f := newListenerFixture(t)
	srv := f.quicServer()
	clientCA := newCA(t, "client-ca")
	cl := clientCA.issue(t, leafOpts{cn: "client", eku: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}})
	pair, err := tls.X509KeyPair(cl.certPEM, cl.keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	c := quicClientFor(f.ca, "api.example.com")
	asked := 0
	c.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
		asked++
		return &pair, nil
	}
	for _, request := range []bool{false, true, false} {
		f.set(t, ListenerOptions{RequestClientCert: request})
		asked = 0
		var rec ClientCertRequest
		rec.SetClientCertRequested(!request)
		out := quicHandshake(WithClientCertRecorder(t.Context(), &rec), t, srv, c)
		if out.clientErr != nil || out.serverErr != nil {
			t.Fatalf("request mode %v: client %v, server %v", request, out.clientErr, out.serverErr)
		}
		want := 0
		if request {
			want = 1
		}
		if rec.ClientCertRequested() != request || asked != want || len(out.server.PeerCertificates) != want {
			t.Fatalf("request mode %v: recorded %v, asked %d times, %d certificates",
				request, rec.ClientCertRequested(), asked, len(out.server.PeerCertificates))
		}
		if len(out.server.VerifiedChains) != 0 {
			t.Fatal("the listener verified a client certificate (auth.mtls does)")
		}
		if got := 1 - out.tickets; got != want {
			t.Fatalf("request mode %v: %d session tickets", request, out.tickets)
		}
	}
	// A context without a recorder still completes the handshake.
	if out := quicHandshake(t.Context(), t, srv, c); out.serverErr != nil {
		t.Fatalf("no recorder: %v", out.serverErr)
	}
}

func TestQUICServerNoState(t *testing.T) {
	f := newListenerFixture(t)
	for name, o := range map[string]ServerOptions{
		"nil state":         {State: func() *ListenerState { return nil }},
		"no State function": {},
	} {
		out := quicHandshake(t.Context(), t, QUICServer(o), quicClientFor(f.ca, "api.example.com"))
		if !errors.Is(out.serverErr, ErrNoListenerState) {
			t.Errorf("%s: %v", name, out.serverErr)
		}
	}
}
