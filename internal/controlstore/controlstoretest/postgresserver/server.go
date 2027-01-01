// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package postgresserver

import (
	"fmt"
	"net"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
	"github.com/ravindu-rev/ruralz/internal/testkit/proc"
)

// Database is the database of a server that its Owner owns.
const Database = "ruralz"

// User is a role of a server that may log in.
type User struct{ Name, Password string }

// Owner returns the user who owns the database, and nothing else on the
// server, as whom the replicas connect. The password holds characters that a
// connection string has to encode.
func Owner() User {
	return User{Name: "ruralz", Password: "ruralz:test/p@ss%word"}
}

// Admin returns the superuser.
func Admin() User {
	return User{Name: "postgres", Password: "postgres-test-password"} //nolint:gosec // G101: a test server's password.
}

// Options configures a server.
type Options struct {
	// TLS has the server take encrypted connections alone. Its certificate is
	// for the name localhost, and for no address.
	TLS bool
}

// Server is a running PostgreSQL server.
type Server struct {
	tb   testing.TB
	kind Kind
	addr string
	tls  *tlsFiles

	// The rest is the process kind's.
	l      *launcher
	name   string
	dir    string
	socket string
	// extra are the arguments of this server beside those of every one.
	extra []string

	mu   sync.Mutex
	proc *proc.Process
}

// tlsFiles are the files of a server's certificate.
type tlsFiles struct {
	ca, cert, key string
	leaf          *pki.Leaf
}

// Start starts a server of kind k for tb, which ends with tb. Where k cannot
// run, it fails tb when the environment asks for the kind, and skips tb with
// the reason when it does not.
func Start(tb testing.TB, k Kind, o Options) *Server {
	tb.Helper()
	p, skip, err := realHost().gate(k)
	switch {
	case err != nil:
		tb.Fatalf("postgresserver: %s: %v", k, err)
	case skip != "":
		tb.Skipf("postgresserver: %s skipped: %s", k, skip)
	}
	var files *tlsFiles
	if o.TLS {
		if files, err = writeTLS(tb.TempDir()); err != nil {
			tb.Fatalf("postgresserver: %v", err)
		}
	}
	var s *Server
	if k == Process {
		s, err = startProcess(tb, p, files)
	} else {
		s, err = startContainer(tb, k, files)
	}
	if err != nil {
		tb.Fatalf("postgresserver: start %s: %v", k, err)
	}
	return s
}

// writeTLS writes a new authority, and a certificate of it for localhost.
func writeTLS(dir string) (*tlsFiles, error) {
	ca, err := pki.NewCA(pki.CAOptions{CommonName: "Ruralz Test PostgreSQL CA"})
	if err != nil {
		return nil, err
	}
	leaf, err := ca.Server(localhost)
	if err != nil {
		return nil, err
	}
	f := &tlsFiles{ca: filepath.Join(dir, "ca.crt"), leaf: leaf}
	if f.cert, f.key, err = leaf.WriteFiles(dir, "server"); err != nil {
		return nil, err
	}
	return f, ca.WriteFile(f.ca)
}

// localhost is the name in the certificates.
const localhost = "localhost"

// Kind returns the kind of the server.
func (s *Server) Kind() Kind { return s.kind }

// Addr returns the address of the server, HOST:PORT.
func (s *Server) Addr() string { return s.addr }

// CAFile returns the file of the authority of its certificate, "" without TLS.
func (s *Server) CAFile() string {
	if s.tls == nil {
		return ""
	}
	return s.tls.ca
}

// Socket returns the Unix socket of a server of the process kind, which a
// process in another network namespace reaches too.
func (s *Server) Socket() string {
	_, port, _ := net.SplitHostPort(s.addr)
	return filepath.Join(s.socket, ".s.PGSQL."+port)
}

// SocketURL returns the connection string of u at the Unix socket of a server
// of the process kind.
func (s *Server) SocketURL(u User) string {
	_, port, _ := net.SplitHostPort(s.addr)
	q := url.Values{"host": {s.socket}, "port": {port}, "sslmode": {"disable"}}
	return (&url.URL{Scheme: "postgresql", User: url.UserPassword(u.Name, u.Password), Path: "/" + Database, RawQuery: q.Encode()}).String()
}

// URL returns the connection string of u to the database, at the addresses
// addrs, tried in this order, or at the server's own without any.
func (s *Server) URL(u User, addrs ...string) string {
	if len(addrs) == 0 {
		addrs = []string{s.addr}
	}
	q := url.Values{"sslmode": {"disable"}}
	if s.tls != nil {
		q = url.Values{"sslmode": {"verify-full"}, "sslrootcert": {s.tls.ca}}
	}
	return (&url.URL{
		Scheme: "postgresql", User: url.UserPassword(u.Name, u.Password), Host: strings.Join(addrs, ","), Path: "/" + Database, RawQuery: q.Encode(),
	}).String()
}

// Via returns the address at which the clients of the server reach addr, the
// address of a proxy on this machine in front of it: under the host name that
// the certificate of the server has.
func (s *Server) Via(addr string) string {
	host, _, _ := net.SplitHostPort(s.addr)
	_, port, _ := net.SplitHostPort(addr)
	return net.JoinHostPort(host, port)
}

// statements returns the SQL that makes the owner and the database, one
// statement each.
func statements() []string {
	o := Owner()
	return []string{
		fmt.Sprintf("CREATE ROLE %s LOGIN PASSWORD '%s'", o.Name, o.Password),
		fmt.Sprintf("CREATE DATABASE %s OWNER %s", Database, o.Name),
	}
}

// accessRules returns the client authentication of a server: every user with
// its password, over an encrypted connection when encrypted.
func accessRules(encrypted bool) string {
	connection := "host"
	if encrypted {
		connection = "hostssl"
	}
	return "local all all scram-sha-256\n" +
		"host replication all all scram-sha-256\n" +
		connection + " all all all scram-sha-256\n"
}

// outputBytes is how much of a server's output an error shows.
const outputBytes = 8 << 10

// tail returns the end of out.
func tail(out string) string {
	if len(out) > outputBytes {
		return "..." + out[len(out)-outputBytes:]
	}
	return out
}
