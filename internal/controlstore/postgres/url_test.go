// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
	"github.com/ravindu-rev/ruralz/internal/tlsconf"
)

// withoutEnvironment takes the PG* variables of the machine away from the test.
func withoutEnvironment(t *testing.T) {
	t.Helper()
	for _, v := range os.Environ() {
		if name, _, _ := strings.Cut(v, "="); strings.HasPrefix(name, "PG") {
			t.Setenv(name, "")
		}
	}
	t.Setenv("PGPASSFILE", filepath.Join(t.TempDir(), "none"))
	t.Setenv("PGSERVICEFILE", filepath.Join(t.TempDir(), "none"))
}

// TestCheckURL checks which connection strings a Control Store takes: those
// that PostgreSQL understands, over an encrypted connection with a checked
// certificate and host name unless the server is on the same machine. No
// reason repeats a part of the string.
func TestCheckURL(t *testing.T) {
	withoutEnvironment(t)
	ca, err := pki.NewCA(pki.CAOptions{CommonName: "Ruralz Test PostgreSQL CA"})
	if err != nil {
		t.Fatal(err)
	}
	authority := filepath.Join(t.TempDir(), "ca.crt")
	if err := ca.WriteFile(authority); err != nil {
		t.Fatal(err)
	}
	authority = filepath.ToSlash(authority)
	const full = "sslmode=verify-full"
	for _, tc := range []struct {
		name, text string
		want       error
	}{
		{"checked certificate", "postgresql://someone:s3cret@db.example.test/store?" + full, nil},
		{"the other scheme", "postgres://someone:s3cret@db.example.test:5433/store?" + full, nil},
		{"space around it, as a file has", "\n postgresql://someone:s3cret@db.example.test/store?" + full + " \n", nil},
		{"an authority of its own", "postgresql://someone:s3cret@db.example.test/store?" + full + "&sslrootcert=" + authority, nil},
		{"the authorities of the system", "postgresql://someone:s3cret@db.example.test/store?sslrootcert=system", nil},
		{"key=value pairs", "host=db.example.test user=someone password=s3cret dbname=store " + full, nil},
		{"several servers", "postgresql://someone:s3cret@db1.example.test:5432,db2.example.test:5433/store?" + full, nil},
		{"loopback address", "postgresql://someone:s3cret@127.0.0.1/store?sslmode=disable", nil},
		{"loopback address of IPv6", "postgresql://someone:s3cret@[::1]:5432/store", nil},
		{"localhost", "postgresql://someone:s3cret@LocalHost/store?sslmode=prefer", nil},
		{"Unix socket", "host=/run/db.example.test user=someone password=s3cret dbname=store", nil},

		{"nothing", " \n", errURLEmpty},
		{"no URL", "postgresql://someone:s3cret@db.example.test:port/store", errURL},
		{"another scheme", "mysql://someone:s3cret@db.example.test/store?" + full, errURL},
		{"unknown sslmode", "postgresql://someone:s3cret@db.example.test/store?sslmode=sometimes", errURL},
		{"no sslmode", "postgresql://someone:s3cret@db.example.test/store", errURLPlain},
		{"plain", "postgresql://someone:s3cret@db.example.test/store?sslmode=disable", errURLPlain},
		{"plain when the server asks", "postgresql://someone:s3cret@db.example.test/store?sslmode=allow", errURLPlain},
		{"encrypted without a check", "postgresql://someone:s3cret@db.example.test/store?sslmode=require", errURLPlain},
		{"unchecked host name", "postgresql://someone:s3cret@db.example.test/store?sslmode=verify-ca&sslrootcert=" + authority, errURLPlain},
		{"one server elsewhere", "postgresql://someone:s3cret@127.0.0.1,db.example.test/store?sslmode=disable", errURLPlain},
		{"a name that begins as a loopback one", "postgresql://someone:s3cret@localhost.example.test/store", errURLPlain},
		{"an address that is no loopback one", "postgresql://someone:s3cret@192.0.2.1/store", errURLPlain},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := CheckURL(tc.text)
			if !errors.Is(err, tc.want) {
				t.Errorf("CheckURL = %v, want %v", err, tc.want)
			}
			wantNoPart(t, err, "someone", "s3cret", "example", "192.0.2.1", "store?", "sometimes")
		})
	}
	err = CheckURL("postgresql://someone:s3cret@db.example.test/store?" + full + "&sslrootcert=/missing/authority.crt")
	if err == nil || !strings.Contains(err.Error(), "sslrootcert") || !strings.Contains(err.Error(), "cannot be read") {
		t.Errorf("CheckURL with a missing file = %v, want that it cannot be read", err)
	}
	wantNoPart(t, err, "someone", "s3cret", "example", "/missing")
}

// wantNoPart checks that an error repeats none of the parts of a connection
// string.
func wantNoPart(t *testing.T, err error, parts ...string) {
	t.Helper()
	if err == nil {
		return
	}
	for _, p := range parts {
		if strings.Contains(err.Error(), p) {
			t.Errorf("the error repeats %q of the connection string: %v", p, err)
		}
	}
}

// TestVersionsOfTLS checks that the connection to every server of a connection
// string takes TLS 1.2 or newer, and of TLS 1.2 no suite but those that Ruralz
// takes everywhere.
func TestVersionsOfTLS(t *testing.T) {
	withoutEnvironment(t)
	cfg, err := parseURL("postgresql://someone:s3cret@db1.example.test:5432,db2.example.test:5433,127.0.0.1/store?sslmode=verify-full")
	if err != nil {
		t.Fatal(err)
	}
	c := cfg.ConnConfig.Config
	all := map[string]*tls.Config{c.Host: c.TLSConfig}
	for _, f := range c.Fallbacks {
		all[f.Host] = f.TLSConfig
	}
	if len(all) != 3 {
		t.Fatalf("the string has the servers %v, want three", all)
	}
	for host, conf := range all {
		if conf == nil || conf.MinVersion != tls.VersionTLS12 || !slices.Equal(conf.CipherSuites, tlsconf.TLS12Suites()) {
			t.Errorf("the connection to %s has the TLS settings %+v, want 1.2 or newer with the suites of Ruralz", host, conf)
		}
	}
}

// TestURLFile: the connection string is read from its file at every call, so a
// changed password needs no restart; a file that is no connection string by its
// size, or not there, is refused without repeating what it holds.
func TestURLFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "url")
	write := func(text string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	url := URLFile(path)
	if _, err := url(); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("without the file the connection string is refused with %v, want that it does not exist", err)
	}
	for _, want := range []string{"postgresql://a:one@127.0.0.1/store", "postgresql://a:two@127.0.0.1/store\n"} {
		write(want)
		if got, err := url(); err != nil || got != want {
			t.Errorf("the connection string is %q, %v, want %q", got, err, want)
		}
	}
	write("s3cret" + strings.Repeat("x", maxURLFile))
	if got, err := url(); err == nil || got != "" || strings.Contains(err.Error(), "s3cret") {
		t.Errorf("a file of more than %d bytes = %d bytes, %v", maxURLFile, len(got), err)
	}
}

// TestEnvironmentFillsTheGaps checks that what a connection string leaves out
// comes from where PostgreSQL's own clients take it, and is held to the same
// rules.
func TestEnvironmentFillsTheGaps(t *testing.T) {
	withoutEnvironment(t)
	const text = "postgresql://someone@db.example.test/store"
	t.Setenv("PGSSLMODE", "verify-full")
	t.Setenv("PGPASSWORD", "s3cret")
	cfg, err := parseURL(text)
	if err != nil || cfg.ConnConfig.Password != "s3cret" {
		t.Errorf("parseURL with PGSSLMODE and PGPASSWORD = %v, want the password of the environment", err)
	}
	t.Setenv("PGSSLMODE", "require")
	if err := CheckURL(text); !errors.Is(err, errURLPlain) {
		t.Errorf("CheckURL with PGSSLMODE=require = %v, want %v", err, errURLPlain)
	}
}

// TestLocalhostIsThisMachine checks that an unencrypted connection to
// localhost never leads to another machine, whatever the lookup answers.
func TestLocalhostIsThisMachine(t *testing.T) {
	answers := map[string][]string{
		"localhost":       {"192.0.2.7", "127.0.0.1", "::1"},
		"LOCALHOST":       {"192.0.2.7"},
		"db.example.test": {"192.0.2.7"},
	}
	next := pgconn.LookupFunc(func(_ context.Context, host string) ([]string, error) { return answers[host], nil })
	if got, err := lookup(next)(t.Context(), "localhost"); err != nil || !slices.Equal(got, []string{"127.0.0.1", "::1"}) {
		t.Errorf("localhost is at %q, %v, want its loopback addresses", got, err)
	}
	var dns *net.DNSError
	if got, err := lookup(next)(t.Context(), "LOCALHOST"); !errors.As(err, &dns) || !dns.IsNotFound {
		t.Errorf("localhost without a loopback address is at %q, %v, want nowhere", got, err)
	}
	if got, err := lookup(next)(t.Context(), "db.example.test"); err != nil || !slices.Equal(got, []string{"192.0.2.7"}) {
		t.Errorf("another host is at %q, %v, want what the lookup answers", got, err)
	}
}
