// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package postgres

import (
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/controlstoretest/postgresserver"
)

// TestFailoverToASynchronousStandby checks that a failover to a standby for
// which every commit waited loses nothing: no proposal is accepted while no
// server takes writes, the replicas find the promoted one by themselves, and
// one without any data of its own loads the whole log from there.
func TestFailoverToASynchronousStandby(t *testing.T) {
	s := process(t, postgresserver.Options{TLS: true})
	l := s.live(t)
	standby := s.Standby(true)
	both := at(t, s.URL(postgresserver.Owner(), s.Addr(), standby.Addr()), l.name)
	l.join(both, "a", "b", "c")
	l.write("one")
	l.write("two")
	l.wantAudits("one", "two")
	lead := l.leader()
	s.Crash()
	if _, err := lead.Propose(t.Context(), audit("lost")); !errors.Is(err, controlstore.ErrNoLeader) {
		t.Errorf("Propose while no server takes writes = %v, want RZ-CP-004", err)
	}
	standby.Promote()
	l.write("three")
	l.join(both, "d")
	l.write("four")
	l.wantAudits("one", "two", "three", "four")
	for _, r := range l.all {
		if h := r.Halted(); h != nil {
			t.Errorf("replica %s halted: %v", r.id, h)
		}
	}
}

// TestFailoverToAStandbyThatLagged checks that no replica goes on with a
// standby that lacks an entry which the replica applied. It halts instead, and
// goes on once the right server is back.
func TestFailoverToAStandbyThatLagged(t *testing.T) {
	s := process(t, postgresserver.Options{TLS: true})
	l := s.live(t)
	standby := s.Standby(false)
	l.join(at(t, s.URL(postgresserver.Owner(), s.Addr(), standby.Addr()), l.name), "a", "b", "c")
	l.write("one")
	l.wantAudits("one")
	until(t, "the entry on the standby", func() bool { return len(writtenOn(t, standby, l.name)) == len(writtenOn(t, s.Server, l.name)) })
	standby.Stop()
	l.write("two")
	l.wantAudits("one", "two")
	s.Crash()
	standby.Restart()
	standby.Promote()
	l.wantDiverged()
	// A start does not help either.
	l.reopen()
	l.wantDiverged()
	standby.Stop()
	s.Restart()
	l.reopen()
	l.write("three")
	l.wantAudits("one", "two", "three")
}

// writtenOn returns what the log of a database holds on one server.
func writtenOn(t *testing.T, s *postgresserver.Server, database string) []string {
	t.Helper()
	c, err := pgx.Connect(t.Context(), at(t, s.URL(postgresserver.Admin()), database))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close(t.Context()) }()
	return written(t, c)
}

// TestDatabaseFromAnOldDump checks that no replica goes on with an older copy of
// the database, neither one that serves nor one that starts, and that each
// goes on once the right database is back.
func TestDatabaseFromAnOldDump(t *testing.T) {
	servers(t, postgresserver.Options{TLS: true}, func(t *testing.T, s *server) {
		l := s.live(t)
		l.join("", "a", "b")
		l.write("one")
		l.wantAudits("one")
		l.stop()
		admin := s.admin(t, postgresserver.Database)
		old, right := l.name+"_old", l.name+"_right"
		do(t, admin, "CREATE DATABASE "+old+" TEMPLATE "+l.name+" OWNER "+postgresserver.Owner().Name)
		l.reopen()
		l.write("two")
		l.wantAudits("one", "two")
		// Nobody is connected to a database that gets another name.
		do(t, admin, "ALTER DATABASE "+l.name+" ALLOW_CONNECTIONS false")
		do(t, admin, "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = $1", l.name)
		do(t, admin, "ALTER DATABASE "+l.name+" RENAME TO "+right)
		do(t, admin, "ALTER DATABASE "+old+" RENAME TO "+l.name)
		l.wantDiverged()
		l.reopen()
		l.wantDiverged()
		do(t, admin, "DROP DATABASE "+l.name)
		do(t, admin, "ALTER DATABASE "+right+" RENAME TO "+l.name)
		do(t, admin, "ALTER DATABASE "+l.name+" ALLOW_CONNECTIONS true")
		l.reopen()
		l.write("three")
		l.wantAudits("one", "two", "three")
	})
}
