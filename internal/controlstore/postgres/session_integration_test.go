// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package postgres

import (
	"context"
	"errors"
	"net/url"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/controlstore/controlstoretest/postgresserver"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
)

// process starts a server of the process kind, which a test may disturb.
func process(t *testing.T, o postgresserver.Options) *server {
	t.Helper()
	return &server{Server: postgresserver.Start(t, postgresserver.Process, o)}
}

// owned opens the database of the server's owner, on a clock that stands.
func (s *server) owned(t *testing.T) *database {
	t.Helper()
	return open(t, s.URL(postgresserver.Owner()), migrations(), clocktest.New(testStart))
}

// TestSchemaNeedsAStatement checks that a user who may not create the schema
// is told the statement to run, which is enough.
func TestSchemaNeedsAStatement(t *testing.T) {
	servers(t, postgresserver.Options{}, func(t *testing.T, s *server) {
		admin := s.admin(t, postgresserver.Database)
		// A name that needs its quotes, as a user that somebody named so has.
		guest := postgresserver.User{Name: `Guest "1"`, Password: "guest"}
		do(t, admin, `CREATE ROLE "Guest ""1""" LOGIN PASSWORD 'guest'`)
		d := open(t, s.URL(guest), migrations(), clocktest.New(testStart))
		_, err := d.setUp(t.Context(), "one")
		if err == nil {
			t.Fatalf("setUp of a user without the right = nil, want an error")
		}
		statement := regexp.MustCompile(`CREATE SCHEMA .*`).FindString(err.Error())
		if want := `CREATE SCHEMA ruralz AUTHORIZATION "Guest ""1"""`; statement != want {
			t.Fatalf("setUp of a user without the right = %v, want the statement %s", err, want)
		}
		do(t, admin, statement)
		if store, err := d.setUp(t.Context(), "one"); err != nil || store != "one" {
			t.Errorf("setUp after the statement = %q, %v, want one", store, err)
		}
	})
}

// TestCheckVacant checks that a restore learns beforehand whether the database
// can take it, and that asking changes nothing there.
func TestCheckVacant(t *testing.T) {
	s := process(t, postgresserver.Options{TLS: true})
	admin := s.admin(t, postgresserver.Database)
	schemas := func() (n int) {
		t.Helper()
		if err := admin.QueryRow(t.Context(), `SELECT count(*) FROM pg_namespace WHERE nspname = 'ruralz'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	check := func(u postgresserver.User) error {
		return CheckVacant(t.Context(), func() (string, error) { return s.URL(u), nil })
	}
	if err := check(postgresserver.Owner()); err != nil || schemas() != 0 {
		t.Errorf("CheckVacant of an empty database = %v and %d schemas, want nil and none", err, schemas())
	}
	do(t, admin, `CREATE ROLE guest LOGIN PASSWORD 'guest'`)
	if err := check(postgresserver.User{Name: "guest", Password: "guest"}); err == nil || !strings.Contains(err.Error(), "CREATE SCHEMA ruralz AUTHORIZATION guest") {
		t.Errorf("CheckVacant of a user without the right = %v, want the statement to run", err)
	}
	if err := check(postgresserver.User{Name: "nobody", Password: "guest"}); err == nil || !strings.Contains(err.Error(), "the server lets no connection in") {
		t.Errorf("CheckVacant of an unknown user = %v, want that the server lets none in", err)
	}
	if _, err := s.owned(t).setUp(t.Context(), "one"); err != nil {
		t.Fatal(err)
	}
	if err := check(postgresserver.Owner()); !errors.Is(err, errOtherDeployment) {
		t.Errorf("CheckVacant of a database that holds a Control Store = %v, want %v", err, errOtherDeployment)
	}
}

// TestForeignSchema checks that the tables of somebody else are left alone.
func TestForeignSchema(t *testing.T) {
	s := process(t, postgresserver.Options{})
	admin := s.admin(t, postgresserver.Database)
	do(t, admin, `CREATE SCHEMA ruralz AUTHORIZATION ruralz`)
	do(t, admin, `CREATE TABLE ruralz.report (id int)`)
	d := s.owned(t)
	if _, err := d.setUp(t.Context(), "one"); !errors.Is(err, errOccupied) {
		t.Errorf("setUp beside other tables = %v, want %v", err, errOccupied)
	}
	do(t, admin, `DROP TABLE ruralz.report`)
	if store, err := d.setUp(t.Context(), "one"); err != nil || store != "one" {
		t.Errorf("setUp in an empty schema = %q, %v, want one", store, err)
	}
}

// setting returns a setting of a session of the pool.
func setting(t *testing.T, p *pgxpool.Pool, name string) string {
	t.Helper()
	var v string
	if err := p.QueryRow(t.Context(), `SELECT coalesce(current_setting($1, true), '')`, name).Scan(&v); err != nil {
		t.Fatalf("setting %s: %v", name, err)
	}
	return v
}

// TestSessionSettings checks that what the driver relies on holds whatever the
// server, the database and the user have as their defaults: above all that a
// commit lasts once the server reports it. The defaults of this user leave a
// session time enough to set itself up, which takes one round trip.
func TestSessionSettings(t *testing.T) {
	servers(t, postgresserver.Options{}, func(t *testing.T, s *server) {
		admin := s.admin(t, postgresserver.Database)
		for name, value := range map[string]string{
			"synchronous_commit": "off", "default_transaction_isolation": "serializable", "search_path": "public", "statement_timeout": "1h",
			"lock_timeout": "1h", "idle_in_transaction_session_timeout": "1h", "idle_session_timeout": "1h", "client_encoding": "LATIN1",
		} {
			do(t, admin, `ALTER ROLE ruralz SET `+name+` = '`+value+`'`)
		}
		if setting(t, adminPool(t, s), "server_version_num") >= "170000" {
			do(t, admin, `ALTER ROLE ruralz SET transaction_timeout = '1h'`)
		}
		d := s.owned(t)
		for name, want := range map[string][2]string{
			"synchronous_commit": {"on", "on"}, "default_transaction_isolation": {"read committed", "read committed"}, "search_path": {"", ""},
			"statement_timeout": {"3s", "0"}, "lock_timeout": {"3s", "10s"}, "idle_in_transaction_session_timeout": {"3s", "30s"},
			"idle_session_timeout": {"0", "0"}, "client_encoding": {"UTF8", "UTF8"}, "application_name": {"ruralz-control", "ruralz-control"},
		} {
			if got := [2]string{setting(t, d.short, name), setting(t, d.bulk, name)}; got != want {
				t.Errorf("%s of a short and of a bulk session is %q, want %q", name, got, want)
			}
		}
		if got := setting(t, d.short, "transaction_timeout"); got != "" && got != "0" {
			t.Errorf("transaction_timeout is %q, want none", got)
		}
		do(t, admin, `ALTER ROLE ruralz SET synchronous_commit = remote_apply`)
		if got := setting(t, s.owned(t).short, "synchronous_commit"); got != "remote_apply" {
			t.Errorf("synchronous_commit is %q, want the stronger remote_apply of the user", got)
		}
	})
}

// adminPool returns a pool of the superuser.
func adminPool(t *testing.T, s *server) *pgxpool.Pool {
	t.Helper()
	p, err := pgxpool.New(t.Context(), s.URL(postgresserver.Admin()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	return p
}

// TestSessionOfAnother checks that a pooler that gives each transaction
// another session is found out: no commit would be sure to last, and no
// notification to arrive.
func TestSessionOfAnother(t *testing.T) {
	d := process(t, postgresserver.Options{}).owned(t)
	if _, err := d.setUp(t.Context(), "one"); err != nil {
		t.Fatalf("setUp: %v", err)
	}
	if _, err := d.observe(t.Context(), 0); err != nil {
		t.Fatalf("observe: %v", err)
	}
	// Another client had the session meanwhile, or the server another one.
	if _, err := d.short.Exec(t.Context(), `RESET ALL`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.observe(t.Context(), 0); !errors.Is(err, errOtherSession) {
		t.Errorf("observe in a session that is not its = %v, want %v", err, errOtherSession)
	}
	if _, err := d.short.Exec(t.Context(), `DEALLOCATE ALL`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.observe(t.Context(), 0); !errors.Is(err, errOtherSession) {
		t.Errorf("observe in a session without its statements = %v, want %v", err, errOtherSession)
	}
}

// TestReasonsOfTheServer checks what an operator is told when the server lets
// a replica not in, without a part of the connection string.
func TestReasonsOfTheServer(t *testing.T) {
	s := process(t, postgresserver.Options{TLS: true})
	owner := postgresserver.Owner()
	stranger, err := pki.NewCA(pki.CAOptions{CommonName: "Ruralz Test PostgreSQL CA"})
	if err != nil {
		t.Fatal(err)
	}
	authority := t.TempDir() + "/ca.crt"
	if err := stranger.WriteFile(authority); err != nil {
		t.Fatal(err)
	}
	admin := s.admin(t, postgresserver.Database)
	do(t, admin, `CREATE ROLE locked NOLOGIN PASSWORD 'pw'`)
	do(t, admin, `CREATE DATABASE private OWNER postgres`)
	do(t, admin, `REVOKE ALL ON DATABASE private FROM PUBLIC`)
	do(t, admin, `CREATE ROLE single LOGIN PASSWORD 'pw' CONNECTION LIMIT 0`)
	with := func(change func(u *url.URL, q url.Values)) string {
		u, err := url.Parse(s.URL(owner))
		if err != nil {
			t.Fatal(err)
		}
		q := u.Query()
		change(u, q)
		u.RawQuery = q.Encode()
		return u.String()
	}
	for _, tc := range []struct{ name, text, want string }{
		{"wrong password", s.URL(postgresserver.User{Name: owner.Name, Password: "wr0ng-password"}), "the password is wrong or missing (SQLSTATE 28P01)"},
		{"unknown user", s.URL(postgresserver.User{Name: "nobody-here", Password: "wr0ng-password"}), "the password is wrong or missing (SQLSTATE 28P01)"},
		{"user who may not log in", s.URL(postgresserver.User{Name: "locked", Password: "pw"}), "the user may not log in, or not from here (SQLSTATE 28000)"},
		{"too many connections", s.URL(postgresserver.User{Name: "single", Password: "pw"}), "it has as many clients as it takes (SQLSTATE 53300)"},
		{"unknown database", at(t, s.URL(owner), "no-such-store"), "it has no database of that name (SQLSTATE 3D000)"},
		{"database of somebody else", at(t, s.URL(owner), "private"), "the user may not use the database (SQLSTATE 42501)"},
		{"unknown parameter", with(func(_ *url.URL, q url.Values) { q.Set("no_such_setting", "1") }), "the connection string holds a parameter that it does not take (SQLSTATE 42704)"},
		{"no encryption", with(func(_ *url.URL, q url.Values) { q.Set("sslmode", "disable") }), "the user may not log in, or not from here (SQLSTATE 28000)"},
		{"another host name", with(func(u *url.URL, _ url.Values) { u.Host = "127.0.0.1:" + u.Port() }), "the certificate of the server is for another host name"},
		{"another authority", with(func(_ *url.URL, q url.Values) { q.Set("sslrootcert", authority) }), "the certificate of the server is signed by no authority that this replica trusts"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u, err := url.Parse(tc.text)
			if err != nil {
				t.Fatal(err)
			}
			password, _ := u.User.Password()
			_, err = open(t, tc.text, migrations(), clocktest.New(testStart)).setUp(t.Context(), "one")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("setUp = %v, want %q", err, tc.want)
			}
			wantNoPart(t, err, password, u.User.Username()+`"`, u.Hostname()+":", u.Port(), strings.TrimPrefix(u.Path, "/")+`"`, "no_such_setting")
		})
	}
}

// TestPasswordChange checks that a new connection reads the connection string
// again, so a changed password needs no restart.
func TestPasswordChange(t *testing.T) {
	s := process(t, postgresserver.Options{})
	owner := postgresserver.Owner()
	var text atomic.Value
	text.Store(s.URL(owner))
	d, err := openDatabase(t.Context(), func() (string, error) { return text.Load().(string), nil }, migrations(), clocktest.New(testStart), goroutine.Fault.Raise)
	if err != nil {
		t.Fatalf("openDatabase: %v", err)
	}
	defer d.close()
	if _, err := d.setUp(t.Context(), "one"); err != nil {
		t.Fatalf("setUp: %v", err)
	}
	admin := s.admin(t, postgresserver.Database)
	do(t, admin, `ALTER ROLE ruralz PASSWORD 'the next one'`)
	// The open connection goes on; a new one needs the new password.
	if _, err := d.observe(t.Context(), 0); err != nil {
		t.Errorf("observe on the open connection: %v", err)
	}
	do(t, admin, `SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE usename = 'ruralz'`)
	until(t, "the password is refused", func() bool {
		_, err := d.observe(t.Context(), 0)
		return err != nil && strings.Contains(err.Error(), "the password is wrong")
	})
	owner.Password = "the next one"
	text.Store(s.URL(owner))
	if _, err := d.observe(t.Context(), 0); err != nil {
		t.Errorf("observe with the new password: %v", err)
	}
}

// TestUnixSocket checks that a server on the same machine works at its Unix
// socket.
func TestUnixSocket(t *testing.T) {
	s := process(t, postgresserver.Options{})
	d := open(t, s.SocketURL(postgresserver.Owner()), migrations(), clocktest.New(testStart))
	if store, err := d.setUp(t.Context(), "one"); err != nil || store != "one" {
		t.Errorf("setUp at the socket = %q, %v, want one", store, err)
	}
}

// until waits until something holds, and asks again and again. It ends only a
// broken test.
func until(t *testing.T, what string, holds func() bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	for !holds() {
		select {
		case <-ctx.Done():
			t.Fatalf("not in time: %s", what)
		case <-time.After(20 * time.Millisecond):
		}
	}
}
