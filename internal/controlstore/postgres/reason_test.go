// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
)

// listener is a server of a test that is no PostgreSQL. It runs serve on each
// connection.
func listener(t *testing.T, serve func(net.Conn)) (port string) {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			serve(c)
			_ = c.Close()
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		<-done
	})
	_, port, _ = net.SplitHostPort(ln.Addr().String())
	return port
}

// encrypted serves TLS with the certificate of a leaf, as PostgreSQL begins it.
func encrypted(t *testing.T, leaf *pki.Leaf) string {
	t.Helper()
	cfg, err := leaf.ServerTLS(nil)
	if err != nil {
		t.Fatal(err)
	}
	return listener(t, func(c net.Conn) {
		request := make([]byte, 8)
		if _, err := io.ReadFull(c, request); err != nil {
			return
		}
		if _, err := c.Write([]byte("S")); err != nil {
			return
		}
		_ = tls.Server(c, cfg).HandshakeContext(t.Context())
	})
}

// TestReasonsWithoutAServer checks what an operator is told of a server that
// cannot be reached, without a part of the connection string.
func TestReasonsWithoutAServer(t *testing.T) {
	withoutEnvironment(t)
	ca, err := pki.NewCA(pki.CAOptions{CommonName: "Ruralz Test PostgreSQL CA"})
	if err != nil {
		t.Fatal(err)
	}
	other, err := pki.NewCA(pki.CAOptions{CommonName: "Ruralz Test PostgreSQL CA"})
	if err != nil {
		t.Fatal(err)
	}
	authority := filepath.Join(t.TempDir(), "ca.crt")
	if err := ca.WriteFile(authority); err != nil {
		t.Fatal(err)
	}
	checked := "?sslmode=verify-full&sslrootcert=" + filepath.ToSlash(authority)
	leaf := func(ca *pki.CA, hosts ...string) *pki.Leaf {
		l, err := ca.Server(hosts...)
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	closes := listener(t, func(c net.Conn) { _, _ = c.Read(make([]byte, 1024)) })
	for _, tc := range []struct {
		name, port, query, want string
	}{
		{"closes the connection", closes, "?sslmode=disable", "there is no connection to the database: the server closed it"},
		{"takes no encryption", listener(t, func(c net.Conn) {
			if _, err := io.ReadFull(c, make([]byte, 8)); err == nil {
				_, _ = c.Write([]byte("N"))
			}
		}), checked, "there is no connection to the database: "},
		{"another authority", encrypted(t, leaf(other, "127.0.0.1")), checked, "the certificate of the server is signed by no authority that this replica trusts"},
		{"another host name", encrypted(t, leaf(ca, "db.example.test")), checked, "the certificate of the server is for another host name"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			text := "postgresql://someone:s3cret@127.0.0.1:" + tc.port + "/store" + tc.query
			d, err := openDatabase(t.Context(), func() (string, error) { return text, nil }, migrations(), clocktest.New(testStart), goroutine.Fault.Raise)
			if err != nil {
				t.Fatalf("openDatabase: %v", err)
			}
			defer d.close()
			for name, err := range map[string]error{
				"a read":             second(d.observe(t.Context(), 0)),
				"a write":            second(d.renew(t.Context(), lease{})),
				"a bulk transaction": second(d.content(t.Context(), chainStart("x"))),
			} {
				if err == nil || !strings.Contains(err.Error(), tc.want) || errors.Is(err, errOutcomeUnknown) {
					t.Errorf("%s = %v, want %q, and that it changed nothing", name, err, tc.want)
				}
				wantNoPart(t, err, "someone", "s3cret", "127.0.0.1", tc.port, "/store")
			}
		})
	}
}

// second returns the error of a call.
func second[T any](_ T, err error) error { return err }

// TestUnreadableConnectionString checks that a connection string that cannot be
// read or used ends Open at once, and a later one the next connection.
func TestUnreadableConnectionString(t *testing.T) {
	withoutEnvironment(t)
	unreadable := errors.New("open postgres-url: permission denied")
	if _, err := openDatabase(t.Context(), func() (string, error) { return "", unreadable }, migrations(), clocktest.New(testStart), goroutine.Fault.Raise); !errors.Is(err, unreadable) {
		t.Errorf("openDatabase without its connection string = %v, want the reason", err)
	}
	if _, err := openDatabase(t.Context(), func() (string, error) { return "postgresql://db.example.test/store", nil }, migrations(), clocktest.New(testStart), goroutine.Fault.Raise); !errors.Is(err, errURLPlain) {
		t.Errorf("openDatabase of a plain connection = %v, want %v", err, errURLPlain)
	}
	text, err := "postgresql://someone:s3cret@127.0.0.1:1/store", error(nil) //nolint:gosec // G101: a password of no database.
	d, oerr := openDatabase(t.Context(), func() (string, error) { return text, err }, migrations(), clocktest.New(testStart), goroutine.Fault.Raise)
	if oerr != nil {
		t.Fatalf("openDatabase: %v", oerr)
	}
	defer d.close()
	text = "postgresql://someone:s3cret@db.example.test/store" //nolint:gosec // G101: a password of no database.
	if got := second(d.observe(t.Context(), 0)); !errors.Is(got, errURLPlain) {
		t.Errorf("observe after the connection string became a plain one = %v, want %v", got, errURLPlain)
	}
	err = unreadable
	if got := second(d.observe(t.Context(), 0)); !errors.Is(got, unreadable) {
		t.Errorf("observe after the connection string became unreadable = %v, want the reason", got)
	}
}

// TestReasonOfAnError checks the text and the kind that each error of a
// transaction becomes.
func TestReasonOfAnError(t *testing.T) {
	withoutEnvironment(t)
	d, err := openDatabase(t.Context(), func() (string, error) { return "postgresql://someone:s3cret@127.0.0.1/store", nil }, migrations(), clocktest.New(testStart), goroutine.Fault.Raise)
	if err != nil {
		t.Fatalf("openDatabase: %v", err)
	}
	defer d.close()
	refused := func(code, severity, text string) error {
		return fmt.Errorf("call: %w", &pgconn.PgError{Code: code, Severity: "FEHLER", SeverityUnlocalized: severity, Message: text})
	}
	stopped, cancel := context.WithCancelCause(t.Context())
	stops := errors.New("the replica stops")
	cancel(stops)
	own := errors.New("the database holds a digest of 3 bytes")
	for _, tc := range []struct {
		name string
		ctx  context.Context
		err  error
		// want is the text, and is what the error wraps, when set.
		want string
		is   error
		// unknown says that the transaction may have committed.
		unknown bool
	}{
		{name: "refused", err: refused("23502", "ERROR", "null value in column index"), want: "the database refused it: null value in column index (SQLSTATE 23502)"},
		{name: "refused with a secret", err: refused("XX000", "ERROR", "what is s3cret?"), want: "the database refused it (SQLSTATE XX000)"},
		{name: "lock not free", err: refused("55P03", "ERROR", "canceling statement due to lock timeout"), is: errTookTooLong},
		{name: "too slow", err: refused("57014", "ERROR", "canceling statement due to statement timeout"), is: errTookTooLong},
		{name: "no tables", err: refused("42P01", "ERROR", "relation does not exist"), is: errNoDeployment},
		{name: "no schema", err: refused("3F000", "ERROR", "schema does not exist"), is: errNoDeployment},
		{name: "statement of another session", err: refused("26000", "ERROR", "prepared statement does not exist"), is: errOtherSession},
		{name: "session ended", err: refused("57P01", "FATAL", "terminating connection due to administrator command"), want: "terminating connection due to administrator command", unknown: true},
		{name: "rolled back", err: pgx.ErrTxCommitRollback, want: pgx.ErrTxCommitRollback.Error()},
		{name: "broken", err: fmt.Errorf("receive: %w", io.ErrUnexpectedEOF), want: "the connection to the database broke: the server closed it", unknown: true},
		{name: "broken with a name", err: errors.New("read tcp 127.0.0.1:5432: reset"), want: "its cause names a part of the connection string", unknown: true},
		{name: "replica stops", ctx: stopped, err: context.Canceled, is: stops, unknown: true},
		{name: "own", err: told{own}, is: own, unknown: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := tc.ctx
			if ctx == nil {
				ctx = t.Context()
			}
			read, wrote := d.refused(ctx, tc.err), d.ended(ctx, tc.err)
			for _, err := range []error{read, wrote} {
				if tc.is != nil && !errors.Is(err, tc.is) || !strings.Contains(err.Error(), tc.want) {
					t.Errorf("the reason is %v, want %q %v", err, tc.want, tc.is)
				}
				wantNoPart(t, err, "someone", "s3cret", "127.0.0.1")
			}
			if errors.Is(read, errOutcomeUnknown) {
				t.Errorf("a read of unknown outcome: %v", read)
			}
			if errors.Is(wrote, errOutcomeUnknown) != tc.unknown {
				t.Errorf("a write ended with %v, want an unknown outcome %v", wrote, tc.unknown)
			}
		})
	}
	if d.refused(t.Context(), nil) != nil || d.ended(t.Context(), nil) != nil {
		t.Errorf("a transaction that went through has a reason")
	}
}
