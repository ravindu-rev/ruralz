// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/netip"
	"os"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ravindu-rev/ruralz/internal/tlsconf"
)

// The reasons why a connection string is refused. None repeats a part of it,
// as it holds a password, and a broken one holds it anywhere.
var (
	errURLEmpty = errors.New("it is empty")
	errURL      = errors.New("PostgreSQL has no such connection string: write postgresql://USER:PASSWORD@HOST:PORT/DATABASE?sslmode=verify-full, " +
		"special characters percent-encoded, or the same as key=value pairs, and check its port, its sslmode and the files that it names")
	errURLPlain = errors.New("the connection has to be encrypted, with a checked certificate and host name: set sslmode=verify-full, " +
		"and sslrootcert to the authority of the server's certificate; only a server on the same machine, " +
		"at a loopback address or a Unix socket, may do without")
)

// maxURLFile bounds the file of a connection string (target).
const maxURLFile = 64 << 10

// URLFile returns a Config.URL that reads the connection string from the file
// at path, which controlStore.postgres.urlFile names, anew for every call.
func URLFile(path string) func() (string, error) {
	return func() (string, error) {
		f, err := os.Open(path) //nolint:gosec // G304: the operator's controlStore.postgres.urlFile.
		if err != nil {
			return "", err
		}
		defer func() { _ = f.Close() }()
		b, err := io.ReadAll(io.LimitReader(f, maxURLFile+1))
		if err != nil {
			return "", err
		}
		if len(b) > maxURLFile {
			return "", fmt.Errorf("%s is over %d bytes", path, maxURLFile)
		}
		return string(b), nil
	}
}

// CheckURL returns why text cannot be the connection string of a Control
// Store, or nil: PostgreSQL has to understand it, and the connection has to be
// encrypted, with a checked certificate and host name, unless the server is on
// the same machine.
func CheckURL(text string) error {
	_, err := parseURL(text)
	return err
}

// parseURL reads a connection string. What it leaves out comes from the PG*
// environment variables and the files that PostgreSQL's own clients read. An
// encrypted connection has the versions and cipher suites of every other one
// of Ruralz (docs/architecture/08-security-and-identity.md "Transport
// security").
func parseURL(text string) (*pgxpool.Config, error) {
	if text = strings.TrimSpace(text); text == "" {
		return nil, errURLEmpty
	}
	cfg, err := pgxpool.ParseConfig(text)
	if err != nil {
		var pe *fs.PathError
		if errors.As(err, &pe) {
			return nil, fmt.Errorf("a file that it names, as sslrootcert, sslcert or sslkey, cannot be read: %w", pe.Err)
		}
		return nil, errURL
	}
	c := &cfg.ConnConfig.Config
	// Whatever pgx does not know goes to the server as the name of a setting,
	// and so does the whole URL of something else.
	for name := range c.RuntimeParams {
		if strings.ContainsFunc(name, func(r rune) bool { return !isNameRune(r) }) {
			return nil, errURL
		}
	}
	servers := append([]*pgconn.FallbackConfig{{Host: c.Host, Port: c.Port, TLSConfig: c.TLSConfig}}, c.Fallbacks...)
	for _, s := range servers {
		if !isLocal(s.Host, s.Port) && (s.TLSConfig == nil || s.TLSConfig.InsecureSkipVerify) {
			return nil, errURLPlain
		}
		if s.TLSConfig != nil {
			s.TLSConfig.MinVersion, s.TLSConfig.CipherSuites = tls.VersionTLS12, tlsconf.TLS12Suites()
		}
	}
	c.LookupFunc = lookup(c.LookupFunc)
	return cfg, nil
}

// isNameRune reports whether the name of a setting of PostgreSQL may hold r.
func isNameRune(r rune) bool {
	return r == '_' || r == '.' || '0' <= r && r <= '9' || 'a' <= r && r <= 'z' || 'A' <= r && r <= 'Z'
}

// localhost is the name of the same machine.
const localhost = "localhost"

// isLocal reports whether a server of a connection string is on the same
// machine: at a Unix socket, at a loopback address, or at localhost, which
// lookup holds to one.
func isLocal(host string, port uint16) bool {
	if network, _ := pgconn.NetworkAddress(host, port); network == "unix" {
		return true
	}
	return strings.EqualFold(host, localhost) || isLoopback(host)
}

// isLoopback reports whether text is a loopback address.
func isLoopback(text string) bool {
	a, err := netip.ParseAddr(text)
	return err == nil && a.Unmap().IsLoopback()
}

// lookup returns next for every name but localhost, which has only the
// loopback addresses that next knows: whoever answers the lookup must not
// lead an unencrypted connection to another machine.
func lookup(next pgconn.LookupFunc) pgconn.LookupFunc {
	return func(ctx context.Context, host string) ([]string, error) {
		addrs, err := next(ctx, host)
		if err != nil || !strings.EqualFold(host, localhost) {
			return addrs, err
		}
		var loopback []string
		for _, a := range addrs {
			if isLoopback(a) {
				loopback = append(loopback, a)
			}
		}
		if loopback == nil {
			return nil, &net.DNSError{Err: "no loopback address", Name: localhost, IsNotFound: true}
		}
		return loopback, nil
	}
}
