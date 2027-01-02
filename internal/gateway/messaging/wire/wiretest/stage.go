// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package wiretest

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"slices"
	"sync"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
)

// Stage has brokers that the test plays itself, for what no real one does on
// demand. All of it is in memory, so a test with it can run in a bubble of
// testing/synctest, where time passes only once nobody has anything left to do. What
// one side of a connection writes waits until the other reads it, but for PlayTLS.
type Stage struct {
	// Clock is the clock of the clients.
	Clock *clocktest.Fake

	mu      sync.Mutex
	parts   map[string]part
	dialed  []string
	open    map[net.Conn]struct{}
	running sync.WaitGroup
}

// part is what a broker does with each connection, and how those come about.
type part struct {
	script func(conn net.Conn)
	ends   func() (ours, theirs net.Conn)
}

// NewStage returns a stage on which nobody plays. Its connections end with the
// test.
func NewStage(t *testing.T) *Stage {
	t.Helper()
	s := &Stage{Clock: clocktest.New(Epoch()), parts: map[string]part{}, open: map[net.Conn]struct{}{}}
	t.Cleanup(func() {
		s.Leave()
		s.running.Wait()
	})
	return s
}

// Play lets script answer each connection to address from now on, and nobody
// without a script. A connection ends with its script.
func (s *Stage) Play(address string, script func(conn net.Conn)) {
	s.cast(address, part{script, net.Pipe})
}

// PlayTLS is Play for a broker with TLS, whose connections take what nobody reads
// yet: both sides of a handshake may write at once, such as a client that refuses the
// certificate while the broker still sends.
func (s *Stage) PlayTLS(address string, script func(conn net.Conn)) {
	s.cast(address, part{script, wide})
}

func (s *Stage) cast(address string, p part) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.parts[address] = p
}

// Leave ends the connections that are open.
func (s *Stage) Leave() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for c := range s.open {
		_ = c.Close()
	}
}

// Dial is the Dial of a messaging.Connection.
func (s *Stage) Dial(_ context.Context, network, address string) (net.Conn, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dialed = append(s.dialed, address)
	p := s.parts[address]
	if p.script == nil {
		return nil, &net.OpError{Op: "dial", Net: network, Err: errors.New("connection refused")}
	}
	ours, theirs := p.ends()
	s.open[theirs] = struct{}{}
	s.running.Go(func() { //nolint:contextcheck // The broker is no goroutine of the client, whose labels the context has.
		defer func() {
			_ = theirs.Close()
			s.mu.Lock()
			defer s.mu.Unlock()
			delete(s.open, theirs)
		}()
		Unlabeled()
		p.script(theirs)
	})
	return ours, nil
}

// Asked returns the addresses that the clients went to.
func (s *Stage) Asked() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.dialed)
}

// Producer returns the settings of a client of the stage, with acks all.
func (s *Stage) Producer(address ...string) messaging.Producer {
	return Producer(s.Clock, s.Dial, address...)
}

// Trust is a CA with the certificates of a server and of a client.
type Trust struct {
	t              *testing.T
	CA             *pki.CA
	server, client *pki.Leaf
}

// NewTrust returns a CA whose server has the given names.
func NewTrust(t *testing.T, names ...string) *Trust {
	t.Helper()
	ca, err := pki.NewCA(pki.CAOptions{})
	if err != nil {
		t.Fatal(err)
	}
	s, err := ca.Server(names...)
	if err != nil {
		t.Fatal(err)
	}
	c, err := ca.Client("ruralz")
	if err != nil {
		t.Fatal(err)
	}
	return &Trust{t: t, CA: ca, server: s, client: c}
}

// Files returns the files of a server that runs outside the test, by name: its
// certificate, its key, and the CA of its clients.
func (tr *Trust) Files() map[string]string {
	return map[string]string{
		"server.crt": string(tr.server.ChainPEM), "server.key": string(tr.server.KeyPEM), "ca.crt": string(tr.CA.CertPEM),
	}
}

// Server returns the settings of the server, which asks for a client certificate
// when mutual.
func (tr *Trust) Server(mutual bool) *tls.Config {
	tr.t.Helper()
	var clients *pki.CA
	if mutual {
		clients = tr.CA
	}
	cfg, err := tr.server.ServerTLS(clients)
	if err != nil {
		tr.t.Fatal(err)
	}
	return cfg
}

// Client returns the TLS of a messaging.Connection, with a client certificate
// when mutual.
func (tr *Trust) Client(mutual bool) func(host string) *tls.Config {
	tr.t.Helper()
	var own *pki.Leaf
	if mutual {
		own = tr.client
	}
	cfg, err := pki.ClientTLS(tr.CA, own)
	if err != nil {
		tr.t.Fatal(err)
	}
	return func(host string) *tls.Config {
		c := cfg.Clone()
		c.ServerName = host
		return c
	}
}
