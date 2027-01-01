// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package tlsconf

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"sync/atomic"

	"github.com/ravindu-rev/ruralz/internal/errcode"
)

// ErrNoListenerState fails a handshake when the listener has no current
// TLS state (the State function returned nil).
var ErrNoListenerState = errors.New("tlsconf: listener has no TLS state")

// maxUnwrap bounds the NetConn chain walked to find a ClientCertRecorder.
const maxUnwrap = 8

// ListenerOptions describes one https or mqtts listener in one snapshot.
type ListenerOptions struct {
	// MinVersion is listeners[].tls.minVersion: "" or "1.3" (default) or
	// "1.2".
	MinVersion string
	// Certs serves the listener's tls.certificates by SNI.
	Certs *CertIndex
	// RequestClientCert is true exactly when some Route bound to the
	// https listener attaches auth.mtls in its effective chain, or when the
	// Policy that signs the devices of the mqtts listener in is one.
	RequestClientCert bool
	// MQTT is set for an mqtts listener: devices connect to it, which speak
	// MQTT and nothing else.
	MQTT bool
}

// ListenerState is the immutable TLS state of one listener in one
// snapshot, with its per-state *tls.Config, and the one of its HTTP/3 side,
// which an mqtts listener has none of, built once. The listener's Server and
// QUICServer configurations read the current state per handshake, so a Hot
// Reload reaches new handshakes only.
type ListenerState struct {
	minVersion        uint16
	certs             *CertIndex
	requestClientCert bool
	cfg               *tls.Config
	quic              *tls.Config
}

// NewListenerState validates o and builds the per-state configuration:
// the minimum version, the TLS12Suites, ALPN h2 and http/1.1, certificates
// from o.Certs and, with RequestClientCert, tls.RequestClientCert (an
// unverified client certificate; auth.mtls verifies it against its own
// anchors). With RequestClientCert, session tickets are off so every
// connection's handshake requests the certificate afresh: a resumed
// session would skip the request. The configuration of the HTTP/3 side
// differs in two fields only: TLS 1.3 whatever the minimum version says,
// because QUIC runs on no older one, and ALPN h3. With MQTT the
// configuration offers mqtt in ALPN and nothing else, so a device that names
// no protocol is served, and a client that names others alone is refused in
// the handshake (docs/architecture/07-multi-protocol.md "MQTT listeners"). An
// unknown MinVersion or a nil Certs is RZ-CFG-005.
func NewListenerState(o ListenerOptions) (*ListenerState, error) {
	minVersion, err := ParseMinVersion(o.MinVersion)
	if err != nil {
		return nil, err
	}
	if o.Certs == nil {
		return nil, errcode.Errorf(codeSchema, "a listener over TLS needs a certificate index")
	}
	cfg := &tls.Config{
		MinVersion:     minVersion,
		MaxVersion:     tls.VersionTLS13,
		CipherSuites:   TLS12Suites(),
		NextProtos:     NextProtos(),
		GetCertificate: o.Certs.GetCertificate,
		ClientAuth:     tls.NoClientCert,
	}
	if o.RequestClientCert {
		cfg.ClientAuth = tls.RequestClientCert
		cfg.SessionTicketsDisabled = true
	}
	s := &ListenerState{
		minVersion:        minVersion,
		certs:             o.Certs,
		requestClientCert: o.RequestClientCert,
		cfg:               cfg,
	}
	if o.MQTT {
		cfg.NextProtos = []string{ProtoMQTT}
		return s, nil
	}
	s.quic = cfg.Clone()
	s.quic.MinVersion = tls.VersionTLS13
	s.quic.NextProtos = []string{ProtoH3}
	return s, nil
}

// MinVersion returns the minimum TLS version.
func (s *ListenerState) MinVersion() uint16 { return s.minVersion }

// RequestClientCert reports whether handshakes request a client
// certificate.
func (s *ListenerState) RequestClientCert() bool { return s.requestClientCert }

// Certs returns the certificate index.
func (s *ListenerState) Certs() *CertIndex { return s.certs }

// Config returns the per-state configuration returned to handshakes. It is
// shared: callers must not modify it.
func (s *ListenerState) Config() *tls.Config { return s.cfg }

// QUICConfig returns the per-state configuration returned to HTTP/3
// handshakes, nil for an mqtts listener. It is shared: callers must not
// modify it.
func (s *ListenerState) QUICConfig() *tls.Config { return s.quic }

// ClientCertRecorder is implemented by the listener's connection record:
// the Server configuration records on it whether the handshake requested a
// client certificate, so an auth.mtls Route reached over a connection that
// requested none gets 421 RZ-AUTH-008 and one that requested one but got
// none gets 401 RZ-AUTH-001.
type ClientCertRecorder interface {
	// SetClientCertRequested records the handshake's request mode.
	SetClientCertRequested(requested bool)
}

// ClientCertRequest is an embeddable ClientCertRecorder.
type ClientCertRequest struct{ requested atomic.Bool }

// SetClientCertRequested implements ClientCertRecorder.
func (r *ClientCertRequest) SetClientCertRequested(requested bool) { r.requested.Store(requested) }

// ClientCertRequested reports the recorded mode.
func (r *ClientCertRequest) ClientCertRequested() bool { return r.requested.Load() }

// recorderKey is the context key of WithClientCertRecorder.
type recorderKey struct{}

// WithClientCertRecorder returns a copy of ctx that carries r. A QUIC
// handshake runs on no connection of its own, only on one that names its
// addresses, so QUICServer finds the recorder in the handshake's context.
func WithClientCertRecorder(ctx context.Context, r ClientCertRecorder) context.Context {
	return context.WithValue(ctx, recorderKey{}, r)
}

// ServerOptions configures the Server and QUICServer configurations of a
// listener.
type ServerOptions struct {
	// State returns the listener's state from the currently published
	// snapshot; it is called once per handshake and must not block.
	State func() *ListenerState
}

// state returns the current state, or ErrNoListenerState without one.
func (o ServerOptions) state() (*ListenerState, error) {
	if o.State != nil {
		if st := o.State(); st != nil {
			return st, nil
		}
	}
	return nil, ErrNoListenerState
}

// Server returns the static configuration of an https or mqtts listener: every
// handshake reads o.State() in GetConfigForClient, records the request
// mode on the connection (ClientCertRecorder, found on the connection or
// through its NetConn chain) and continues with the state's configuration.
// Its own fields (TLS 1.2 minimum, TLS12Suites, ALPN) satisfy
// http.Server.ServeTLS and the HTTP/2 cipher checks; the state decides the
// negotiated version.
//
// The configuration does not observe handshakes. crypto/tls has no hook
// that runs after a successful handshake: VerifyConnection runs before the
// client's last flight is read (in TLS 1.3 right after the server's own
// flight), so it also fires for handshakes the client then rejects. The
// listener measures the handshake outcome around its own completed
// tls.Conn.HandshakeContext call instead: a nil error observes
// ruralz_listener_tls_handshake_duration_seconds from accept, an error
// counts ruralz_listener_connections_total{result="tls_failure"}.
func Server(o ServerOptions) *tls.Config {
	return &tls.Config{
		MinVersion:   tls.VersionTLS12,
		MaxVersion:   tls.VersionTLS13,
		CipherSuites: TLS12Suites(),
		NextProtos:   NextProtos(),
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			st, err := o.state()
			if err != nil {
				return nil, err
			}
			recordClientCertMode(hello.Conn, st.requestClientCert)
			return st.cfg, nil
		},
	}
}

// QUICServer returns the static configuration of the HTTP/3 side of an
// https listener with http3: true. As in Server, every handshake reads
// o.State(), so both sides serve the same certificates and ask for a
// client certificate under the same rule, and records the request mode, on
// the ClientCertRecorder of its context (WithClientCertRecorder). QUIC
// needs TLS 1.3, so tls.minVersion 1.2 reaches the TCP side only. The
// configuration holds the session ticket keys, which crypto/tls rotates,
// so a listener keeps one for as long as its UDP socket lives.
func QUICServer(o ServerOptions) *tls.Config {
	return &tls.Config{
		MinVersion: tls.VersionTLS13,
		MaxVersion: tls.VersionTLS13,
		NextProtos: []string{ProtoH3},
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			st, err := o.state()
			if err != nil {
				return nil, err
			}
			if st.quic == nil {
				return nil, ErrNoListenerState
			}
			if r, ok := hello.Context().Value(recorderKey{}).(ClientCertRecorder); ok {
				r.SetClientCertRequested(st.requestClientCert)
			}
			return st.quic, nil
		},
	}
}

// recordClientCertMode finds the ClientCertRecorder on c or its NetConn
// chain and records requested.
func recordClientCertMode(c net.Conn, requested bool) {
	for range maxUnwrap {
		if c == nil {
			return
		}
		if r, ok := c.(ClientCertRecorder); ok {
			r.SetClientCertRequested(requested)
			return
		}
		u, ok := c.(interface{ NetConn() net.Conn })
		if !ok {
			return
		}
		c = u.NetConn()
	}
}
