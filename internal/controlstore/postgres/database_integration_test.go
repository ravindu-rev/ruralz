// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package postgres

import (
	"fmt"
	"net/url"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/controlstore/controlstoretest/postgresserver"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
)

// server is a PostgreSQL server of a test, whose superuser the test is.
type server struct {
	*postgresserver.Server
	databases int
}

// servers runs a test against every kind of server.
func servers(t *testing.T, o postgresserver.Options, run func(t *testing.T, s *server)) {
	for _, k := range postgresserver.Kinds() {
		t.Run(string(k), func(t *testing.T) { run(t, &server{Server: postgresserver.Start(t, k, o)}) })
	}
}

// at returns the connection string text with another database.
func at(t *testing.T, text, database string) string {
	t.Helper()
	u, err := url.Parse(text)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + database
	return u.String()
}

// admin connects the superuser to a database of the server.
func (s *server) admin(t *testing.T, database string) *pgx.Conn {
	t.Helper()
	c, err := pgx.Connect(t.Context(), at(t, s.URL(postgresserver.Admin()), database))
	if err != nil {
		t.Fatalf("the superuser cannot connect: %v", err)
	}
	t.Cleanup(func() { _ = c.Close(t.Context()) })
	return c
}

// do runs SQL on a connection.
func do(t *testing.T, c *pgx.Conn, sql string, args ...any) {
	t.Helper()
	if _, err := c.Exec(t.Context(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

// empty makes another database of the owner, and returns its name.
func (s *server) empty(t *testing.T) string {
	t.Helper()
	s.databases++
	name := fmt.Sprintf("test_%d", s.databases)
	do(t, s.admin(t, postgresserver.Database), "CREATE DATABASE "+name+" OWNER "+postgresserver.Owner().Name)
	return name
}

// open opens the database that the connection string text leads to, as a
// replica that knows the schema versions ms does, on the clock clk.
func open(t *testing.T, text string, ms []migration, clk *clocktest.Fake) *database {
	t.Helper()
	d, err := openDatabase(t.Context(), func() (string, error) { return text, nil }, ms, clk, goroutine.Fault.Raise)
	if err != nil {
		t.Fatalf("openDatabase: %v", err)
	}
	t.Cleanup(d.close)
	return d
}

// twoMigrations returns the schema versions of this release, and one more.
func twoMigrations() []migration {
	return slices.Concat(migrations(), []migration{{version: 2, up: []string{
		`ALTER TABLE ruralz.deployment ADD COLUMN second text`,
		`CREATE TABLE ruralz.second (id bigint PRIMARY KEY)`,
	}}})
}

// TestDatabaseTables holds the tables in PostgreSQL to what the rules of the
// driver rely on.
func TestDatabaseTables(t *testing.T) {
	servers(t, postgresserver.Options{TLS: true}, func(t *testing.T, s *server) {
		testTables(t, func(t *testing.T) *rig {
			name, clk := s.empty(t), clocktest.New(testStart)
			admin := s.admin(t, name)
			return &rig{
				t: t, clk: clk,
				open: func(newest int) tables {
					return open(t, at(t, s.URL(postgresserver.Owner()), name), twoMigrations()[:newest], clk)
				},
				pass: func(d time.Duration) { passIn(t, admin, d) },
				back: func(d time.Duration) { passIn(t, admin, -d) },
			}
		})
	})
}

// passIn has d pass by every time that the database holds. A negative d is as
// if the database's clock had been set back.
func passIn(t *testing.T, admin *pgx.Conn, d time.Duration) {
	t.Helper()
	ago := fmt.Sprintf("interval '%d microseconds'", d.Microseconds())
	do(t, admin, `UPDATE ruralz.deployment SET renewed_at = renewed_at - `+ago+`, expires_at = expires_at - `+ago+`, successor_until = successor_until - `+ago)
	do(t, admin, `UPDATE ruralz.content SET stored_at = stored_at - `+ago+`, unreferenced_since = unreferenced_since - `+ago)
	do(t, admin, `UPDATE ruralz.mail SET sent_at = sent_at - `+ago)
}
