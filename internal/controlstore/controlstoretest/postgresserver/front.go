// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package postgresserver

import (
	"bytes"
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/url"
	"sync"

	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
)

// Front has clients in another network namespace reach a server of the process
// kind, as they would a managed one: at an address of theirs, over encrypted
// connections alone, with a certificate for that address.
type Front struct {
	// CA is the certificate of its authority, in PEM form.
	CA []byte

	addr string
	conf *tls.Config
}

// NewFront returns the front of a server at addr, HOST:PORT, with an authority
// of its own. Serve has it take connections.
func NewFront(addr string) (*Front, error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	ca, err := pki.NewCA(pki.CAOptions{CommonName: "Ruralz Test PostgreSQL CA"})
	if err != nil {
		return nil, err
	}
	leaf, err := ca.Server(host)
	if err != nil {
		return nil, err
	}
	conf, err := leaf.ServerTLS(nil)
	if err != nil {
		return nil, err
	}
	return &Front{CA: ca.CertPEM, addr: addr, conf: conf}, nil
}

// URL returns the connection string of the Owner through f, for a client that
// finds f's CA in the file caFile.
func (f *Front) URL(caFile string) string {
	u := Owner()
	return (&url.URL{
		Scheme: "postgresql", User: url.UserPassword(u.Name, u.Password), Host: f.addr, Path: "/" + Database,
		RawQuery: url.Values{"sslmode": {"verify-full"}, "sslrootcert": {caFile}}.Encode(),
	}).String()
}

// Serve joins each connection that ln takes to one with the server at the Unix
// socket (Server.Socket), until ln is closed. It returns once the last of them
// has ended, as each does with its client, with the server or with ctx.
func (f *Front) Serve(ctx context.Context, ln net.Listener, socket string) {
	var busy sync.WaitGroup
	defer busy.Wait()
	for {
		client, err := ln.Accept()
		if err != nil {
			return
		}
		busy.Go(func() { f.join(ctx, client, socket) })
	}
}

// join joins a client's connection to one with the server at socket, until
// either ends or ctx does. The client has to ask for encryption first, as
// PostgreSQL's protocol has it: with a message of 8 bytes, its length and a
// code, which the server answers with an S before the handshake.
func (f *Front) join(ctx context.Context, client net.Conn, socket string) {
	defer context.AfterFunc(ctx, func() { _ = client.Close() })()
	defer func() { _ = client.Close() }()
	request := make([]byte, 8)
	if _, err := io.ReadFull(client, request); err != nil || !bytes.Equal(request, []byte{0, 0, 0, 8, 4, 210, 22, 47}) {
		return
	}
	if _, err := client.Write([]byte{'S'}); err != nil {
		return
	}
	outer := tls.Server(client, f.conf)
	if err := outer.HandshakeContext(ctx); err != nil {
		return
	}
	server, err := (&net.Dialer{}).DialContext(ctx, "unix", socket)
	if err != nil {
		return
	}
	var sent sync.WaitGroup
	sent.Go(func() {
		_, _ = io.Copy(server, outer)
		_ = server.Close()
	})
	_, _ = io.Copy(outer, server)
	_ = outer.Close()
	sent.Wait()
}
