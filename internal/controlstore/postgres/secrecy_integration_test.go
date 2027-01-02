// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/controlstoretest"
	"github.com/ravindu-rev/ruralz/internal/controlstore/controlstoretest/postgresserver"
)

// found returns the tables of a database in which a column of a row holds the
// text, as the superuser reads them.
func found(t *testing.T, admin *pgx.Conn, text string) []string {
	t.Helper()
	rows, err := admin.Query(t.Context(), `SELECT format('%I.%I', schemaname, tablename) FROM pg_tables WHERE schemaname IN ('ruralz', 'public') ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	tables, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	var in []string
	for _, table := range tables {
		rows, err := admin.Query(t.Context(), "SELECT * FROM "+table)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			values, err := rows.Values()
			if err != nil {
				t.Fatal(err)
			}
			for _, v := range values {
				b, ok := v.([]byte)
				if !ok {
					b = fmt.Append(nil, v)
				}
				if holds(b, text) && !slices.Contains(in, table) {
					in = append(in, table)
				}
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
	}
	return in
}

// TestDatabaseHoldsNoCredentials checks that nothing which could be read of a
// forwarded request or of its answer is ever in the database: not in any column
// of any table, nor in any letter that was there for a moment.
func TestDatabaseHoldsNoCredentials(t *testing.T) {
	servers(t, postgresserver.Options{TLS: true}, func(t *testing.T, s *server) {
		canaries := []string{"canary-of-a-session-cookie", "canary-of-an-api-token", "canary-of-an-enroll-request", "canary-of-an-enroll-response"}
		settings := controlstoretest.Settings{
			StatusHandler: func(context.Context, controlstore.PeerIdentity, string, json.RawMessage) (json.RawMessage, error) {
				return json.Marshal(canaries[3])
			},
			ForwardHandler: func(_ context.Context, c *controlstore.PeerConn) { _, _ = io.Copy(c, c) },
		}
		l := s.live(t)
		for _, id := range []controlstore.ServerID{"a", "b"} {
			r := l.add(id, "")
			l.open(r, settings)
			until(t, "replica "+string(id)+" a voter", r.voter)
		}
		// The superuser keeps a copy of every letter.
		admin := s.admin(t, l.name)
		do(t, admin, `CREATE TABLE public.passed (LIKE ruralz.mail)`)
		do(t, admin, `CREATE FUNCTION public.pass() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER AS
			'BEGIN INSERT INTO public.passed SELECT NEW.*; RETURN NEW; END'`)
		do(t, admin, `CREATE TRIGGER pass BEFORE INSERT ON ruralz.mail FOR EACH ROW EXECUTE FUNCTION public.pass()`)

		request := "POST /api/v1/rollouts HTTP/1.1\r\nCookie: session=" + canaries[0] + "\r\nAuthorization: Bearer " + canaries[1] + "\r\n\r\n"
		b := l.known("b")
		conn, err := b.DialLeader(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = conn.Close() }()
		if _, err := io.WriteString(conn, request); err != nil {
			t.Fatal(err)
		}
		echoed := make([]byte, len(request))
		if _, err := io.ReadFull(conn, echoed); err != nil || string(echoed) != request {
			t.Fatalf("the leader echoes %q, %v", echoed, err)
		}
		answer, err := b.SendStatus(t.Context(), "enroll", json.RawMessage(`{"token":"`+canaries[2]+`"}`))
		if err != nil || !strings.Contains(string(answer), canaries[3]) {
			t.Fatalf("SendStatus = %s, %v", answer, err)
		}
		letters := 0
		if err := admin.QueryRow(t.Context(), `SELECT count(DISTINCT type) FROM public.passed WHERE length(body) > 0`).Scan(&letters); err != nil || letters < 5 {
			t.Errorf("the superuser saw %d types of letters, %v, want a request and its answer, and a stream with its bytes", letters, err)
		}
		for _, canary := range canaries {
			if in := found(t, admin, canary); len(in) > 0 {
				t.Errorf("%q is in %v", canary, in)
			}
		}
		// The search finds what is there.
		l.write("canary-of-the-audit-log")
		if in := found(t, admin, "canary-of-the-audit-log"); !slices.Contains(in, "ruralz.entry") {
			t.Errorf("an entry of the audit log is in %v, want ruralz.entry", in)
		}
	})
}

// TestConnectionStringStaysSecret checks that a replica whose password is wrong
// waits and says so, and needs no restart once its connection string is right,
// also when the password changes while it runs. Neither its log nor what it
// says holds a part of the connection string.
func TestConnectionStringStaysSecret(t *testing.T) {
	s := process(t, postgresserver.Options{TLS: true})
	l := s.live(t)
	with := func(password string) string {
		u, err := url.Parse(at(t, s.URL(postgresserver.Owner()), l.name))
		if err != nil {
			t.Fatal(err)
		}
		u.User = url.UserPassword(u.User.Username(), password)
		return u.String()
	}
	const wrong, next = "canary-of-a-wrong-password", "canary-of-the-next-password"
	r := l.add("a", with(wrong))
	l.open(r, controlstoretest.Settings{})
	until(t, "the reason why it waits", func() bool { return strings.Contains(r.Waiting(), "the password is wrong") })
	said := r.Waiting()
	r.connect(with(postgresserver.Owner().Password))
	until(t, "it leads", func() bool { return r.LeaderInfo() == 1 })

	admin := s.admin(t, postgresserver.Database)
	do(t, admin, `ALTER ROLE ruralz PASSWORD '`+next+`'`)
	do(t, admin, `SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE usename = 'ruralz'`)
	before := strings.Count(r.logs.text(), "the password is wrong")
	until(t, "the old password refused", func() bool { return strings.Count(r.logs.text(), "the password is wrong") > before })
	r.connect(with(next))
	l.write("one")
	l.wantAudits("one")
	r.stop()

	u, err := url.Parse(with(next))
	if err != nil {
		t.Fatal(err)
	}
	for _, part := range []string{wrong, next, postgresserver.Owner().Password, u.Host, u.Port(), l.name, s.CAFile()} {
		if strings.Contains(said, part) || strings.Contains(r.logs.text(), part) {
			t.Errorf("the replica tells %q of its connection string", part)
		}
	}
}
