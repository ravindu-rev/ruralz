// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package postgres

import (
	"errors"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/controlstoretest"
	"github.com/ravindu-rev/ruralz/internal/controlstore/controlstoretest/postgresserver"
	"github.com/ravindu-rev/ruralz/internal/testkit/faultproxy"
)

// closed reports whether the channel is closed.
func closed(c <-chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}

// TestStalledLeaderGivesWay checks that a leader whose database says nothing any
// more stops leading before another replica leads, accepts no proposal from
// then on, and follows once the database answers it again.
func TestStalledLeaderGivesWay(t *testing.T) {
	s := process(t, postgresserver.Options{})
	l, g := s.live(t), s.gate(t)
	l.join(at(t, g.url(s), l.name), "a")
	l.join("", "b", "c")
	l.write("one")
	a := l.known("a")
	lead, err := a.AwaitLeadership(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	g.keep(faultproxy.Down)
	until(t, "another leader", func() bool {
		leads, others := a.LeaderInfo() == 1, l.known("b").LeaderInfo()+l.known("c").LeaderInfo()
		if leads && others > 0 || others > 1 {
			t.Errorf("more than one replica leads: a %v, others %d", leads, others)
		}
		return others == 1
	})
	if !closed(lead.Lost()) {
		t.Error("another replica leads, and the former leader's term is not over")
	}
	if _, err := a.Propose(t.Context(), audit("lost")); !errors.Is(err, controlstore.ErrNoLeader) {
		t.Errorf("Propose on the former leader = %v, want RZ-CP-004", err)
	}
	l.write("two")
	g.cut()
	l.wantAudits("one", "two")
	l.write("three")
	l.wantAudits("one", "two", "three")
}

// TestProposalOverABrokenConnection checks that a proposal whose connection
// broke before its transaction reached the server, or before the answer came
// back, succeeds all the same, and is in the log once.
func TestProposalOverABrokenConnection(t *testing.T) {
	const text = "an entry whose connection breaks"
	for _, tc := range []struct {
		name string
		lost faultproxy.Direction
	}{{"request lost", faultproxy.Up}, {"answer lost", faultproxy.Down}} {
		t.Run(tc.name, func(t *testing.T) {
			s := process(t, postgresserver.Options{})
			l, g := s.live(t), s.gate(t)
			l.join(at(t, g.url(s), l.name), "a")
			l.join("", "b")
			l.write("one")
			admin := s.admin(t, l.name)
			inLog := func() bool {
				for _, e := range written(t, admin) {
					if holds([]byte(e), text) {
						return true
					}
				}
				return false
			}
			kept := g.keepFrom(text, tc.lost)
			ended := make(chan error, 1)
			go func() {
				_, err := l.known("a").Propose(t.Context(), audit(text))
				ended <- err
			}()
			<-kept
			if tc.lost == faultproxy.Down {
				until(t, "the entry in the log", inLog)
			} else if inLog() {
				t.Error("the entry is in the log although its request was held back")
			}
			g.cut()
			if err := <-ended; err != nil {
				t.Errorf("Propose over a connection that broke = %v", err)
			}
			l.wantAudits("one", text)
			l.write("three")
			l.wantAudits("one", text, "three")
		})
	}
}

// TestServerAway checks what a deployment does while its server is away, after
// an orderly stop and after a crash, and once it is back: nobody leads,
// proposals fail with RZ-CP-004, a replica that starts waits and says why, and
// then everything goes on where it was.
func TestServerAway(t *testing.T) {
	for name, end := range map[string]func(*postgresserver.Server){
		"stopped": (*postgresserver.Server).Stop, "crashed": (*postgresserver.Server).Crash,
	} {
		t.Run(name, func(t *testing.T) {
			s := process(t, postgresserver.Options{TLS: true})
			l := s.live(t)
			l.join("", "a", "b", "c")
			l.write("one")
			l.wantAudits("one")
			leader := l.leader()
			lead, err := leader.AwaitLeadership(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			end(s.Server)
			if _, err := leader.Propose(t.Context(), audit("lost")); !errors.Is(err, controlstore.ErrNoLeader) {
				t.Errorf("Propose without a server = %v, want RZ-CP-004", err)
			}
			if !closed(lead.Lost()) {
				t.Error("the proposal failed for want of a leader, and the term is not over")
			}
			d := l.add("d", "")
			l.open(d, controlstoretest.Settings{})
			until(t, "the reason why a new replica waits", func() bool { return strings.Contains(d.Waiting(), "connect") })
			if d.loaded() || closed(d.Ready()) {
				t.Error("a replica is ready that never reached its database")
			}
			for _, r := range l.all {
				if r.LeaderInfo() != 0 || r.Halted() != nil {
					t.Errorf("without a server, replica %s leads %v, and halted %v", r.id, r.LeaderInfo() == 1, r.Halted())
				}
			}
			s.Restart()
			until(t, "the new replica a voter", d.voter)
			l.write("two")
			l.wantAudits("one", "two")
			until(t, "the reports of every replica", func() bool { return len(l.leader().LiveReports()) == len(l.all) })
			for _, r := range l.all {
				if got := r.Waiting(); got != "" {
					t.Errorf("replica %s still waits: %s", r.id, got)
				}
			}
		})
	}
}
