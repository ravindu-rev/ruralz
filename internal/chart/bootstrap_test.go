// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package chart

import (
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/join"
	"github.com/ravindu-rev/ruralz/internal/testkit/kubeapi"
)

// marker returns the install marker's data.
func (s *site) marker() map[string]string {
	data, _ := s.api.Data(kubeapi.ConfigMaps, markerName)
	return data
}

// TestBootstrap brings up an install of three replicas: with the bootstrap
// credential the Job reads the fingerprints, writes them, gives each
// further ordinal a join token of its own, writes the marker, and ends
// once every replica joined.
func TestBootstrap(t *testing.T) {
	s := newSite(t)
	s.running(0, outcomeServe)
	s.pod(1, podState{outcome: outcomeJoin})
	s.pod(2, podState{outcome: outcomeJoin, restarts: 2})
	c := s.bootstrap(3)
	asleep(t, s.clk, watchInterval)

	if got, want := s.called(), []string{"GET /api/v1/trust", "POST /api/v1/replicas", "POST /api/v1/replicas"}; !slices.Equal(got, want) {
		t.Errorf("the REST calls are %q, want %q", got, want)
	}
	if got, want := s.writes(), []string{"create " + pinsName + " 201", "create " + joinSecret + " 201", "update " + joinSecret + " 200", "create " + markerName + " 201"}; !slices.Equal(got, want) {
		t.Errorf("the writes are %q, want the fingerprints, the tokens and then the marker: %q", got, want)
	}
	pins, _ := s.api.Data(kubeapi.ConfigMaps, pinsName)
	if len(pins) != 2 || pins["serverCaSha256"] != s.serverCA || pins["trustRootSha256"] != s.trustRoot {
		t.Errorf("the fingerprint ConfigMap holds %v", pins)
	}
	one, two := s.record(1), s.record(2)
	if one.PodUID != "uid-1" || one.JoinRestarts != 0 || two.PodUID != "uid-2" || two.JoinRestarts != 2 || one.Token == two.Token {
		t.Errorf("the tokens are %+v and %+v, want one for each pod's current run", one, two)
	}
	for _, rec := range []joinRecord{one, two} {
		if tok, err := join.ParseToken(rec.Token); err != nil || !rec.Expires.Equal(tok.Expires) {
			t.Errorf("the record %+v does not hold its token's expiry (%v)", rec, err)
		}
	}
	if m := s.marker(); m[markerInstalled] != "2027-01-01T00:00:00Z" || m[markerJoined] != "" {
		t.Errorf("the marker holds %v before the replicas joined", m)
	}
	c.logs("waiting for the replicas to join")

	s.pod(1, podState{outcome: outcomeJoin, joined: true, ready: true})
	s.clk.Advance(watchInterval)
	asleep(t, s.clk, watchInterval)
	if m := s.marker(); m[markerJoined] != "" {
		t.Errorf("the marker holds %v while a replica waits", m)
	}
	s.pod(2, podState{outcome: outcomeJoin, joined: true, restarts: 2})
	s.clk.Advance(watchInterval)
	c.ends(ExitOK)
	if m := s.marker(); m[markerJoined] != "true" || m[markerInstalled] != "2027-01-01T00:00:00Z" {
		t.Errorf("the marker holds %v once every replica joined", m)
	}
	if got := s.called(); len(got) != 0 {
		t.Errorf("the replicas that joined cost the REST calls %q", got)
	}
	for _, token := range append(slices.Clone(s.minted), restKey) {
		if strings.Contains(c.stdout.String(), token) {
			t.Error("the log holds a credential")
		}
	}
	for _, name := range []string{pinsName, markerName} {
		o, _ := s.api.Object(kubeapi.ConfigMaps, name)
		meta, _ := o["metadata"].(map[string]any)
		labels, _ := meta["labels"].(map[string]any)
		if labels["app.kubernetes.io/instance"] != "r1" {
			t.Errorf("%s has the labels %v", name, labels)
		}
	}
}

// TestBootstrapOnPostgres: with the Control Store in PostgreSQL the Job waits
// for a replica that answers, whichever it is, publishes the fingerprints and
// writes the marker of a complete install. It mints nothing, reads no Secret
// and waits for no other replica.
func TestBootstrapOnPostgres(t *testing.T) {
	s := newSiteOn(t, true)
	c := s.bootstrap(3)
	asleep(t, s.clk, time.Second)
	c.logs(errNoReplica.Error())
	s.pod(0, podState{}) // Its volume container still waits for a file.
	s.running(2, outcomeServe)
	s.clk.Advance(time.Second)
	c.ends(ExitOK)
	if got, want := s.called(), []string{"GET /api/v1/trust"}; !slices.Equal(got, want) {
		t.Errorf("the REST calls are %q, want %q", got, want)
	}
	if got, want := s.writes(), []string{"create " + pinsName + " 201", "create " + markerName + " 201"}; !slices.Equal(got, want) {
		t.Errorf("the writes are %q, want %q", got, want)
	}
	if m := s.marker(); m[markerJoined] != "true" || m[markerInstalled] == "" {
		t.Errorf("the marker holds %v, want a complete install", m)
	}
	for _, r := range s.api.Requests() {
		if r.Resource == kubeapi.Secrets {
			t.Errorf("the Job asked for a Secret: %+v", r)
		}
	}
	s.bootstrap(3).ends(ExitOK)
	if got := s.called(); len(got) != 0 {
		t.Errorf("a second run makes the REST calls %q, want none", got)
	}
}

// TestBootstrapComplete: with the marker's record that all joined, a run
// has nothing to do and needs no credential.
func TestBootstrapComplete(t *testing.T) {
	s := newSite(t)
	s.installed()
	s.store("")
	s.running(0, outcomeServe)
	s.pod(1, podState{outcome: outcomeJoin})
	s.bootstrap(3).ends(ExitOK)
	if got := s.called(); len(got) != 0 {
		t.Errorf("the REST calls are %q, want none", got)
	}
	if got := s.writes(); len(got) != 0 {
		t.Errorf("the writes are %q, want none", got)
	}
}

// TestBootstrapWaitsForOrdinalZero: until a replica answers the Job writes
// nothing and tries again with a growing delay, reporting each reason
// once.
func TestBootstrapWaitsForOrdinalZero(t *testing.T) {
	s := newSite(t)
	c := s.bootstrap(1)
	asleep(t, s.clk, time.Second) // no pod
	c.logs(errNoReplica.Error())
	s.pod(0, podState{outcome: outcomeServe, key: fingerprint([]byte("a key"))})
	s.clk.Advance(time.Second)
	asleep(t, s.clk, 2*time.Second) // nothing listens yet
	c.logs("connection refused")
	s.running(0, outcomeServe)
	s.set(func() { s.fail["GET /api/v1/trust"] = answered{http.StatusServiceUnavailable, join.CodeNoLeader} })
	s.clk.Advance(2 * time.Second)
	asleep(t, s.clk, 4*time.Second) // no leader yet
	c.logs(join.CodeNoLeader)
	s.set(func() { clear(s.fail); s.trustRoot = "" })
	s.clk.Advance(4 * time.Second)
	asleep(t, s.clk, 8*time.Second) // no trust root yet
	c.logs("no trust root or server CA yet")
	if got := s.writes(); len(got) != 0 {
		t.Errorf("the writes are %q before a replica answered", got)
	}
	s.set(func() { s.trustRoot = fingerprint([]byte("the trust root")) })
	s.clk.Advance(8 * time.Second)
	c.ends(ExitOK)
	if m := s.marker(); m[markerJoined] != "true" {
		t.Errorf("the marker holds %v, want an install of one replica complete", m)
	}
	if _, ok := s.api.Data(kubeapi.Secrets, joinSecret); ok {
		t.Error("an install of one replica has a join Secret")
	}
}

// TestBootstrapWaitsForTheCredential: a credential file the kubelet has
// not mounted yet is read once it exists.
func TestBootstrapWaitsForTheCredential(t *testing.T) {
	s := newSite(t)
	s.running(0, outcomeServe)
	s.store("")
	c := s.bootstrap(1)
	asleep(t, s.clk, time.Second)
	c.logs("the bootstrap credential file")
	s.store(restKey)
	s.clk.Advance(time.Second)
	c.ends(ExitOK)
}

// TestBootstrapContinues: a run that starts again after the marker mints
// only for the replicas that wait without a token they can use, and
// neither reads nor writes the fingerprints again.
func TestBootstrapContinues(t *testing.T) {
	s := newSite(t)
	s.installed()
	s.api.SetData(kubeapi.ConfigMaps, markerName, map[string]string{markerInstalled: "2026-12-31T23:00:00Z"})
	s.running(0, outcomeServe)
	s.pod(1, podState{outcome: outcomeJoin})
	s.pod(2, podState{outcome: outcomeJoin})
	s.give(1, joinRecord{Token: "rzjoin1.x", PodUID: "uid-1", Expires: epoch().Add(time.Hour)})
	c := s.bootstrap(3)
	asleep(t, s.clk, watchInterval)
	if got, want := s.called(), []string{"POST /api/v1/replicas"}; !slices.Equal(got, want) {
		t.Errorf("the REST calls are %q, want %q", got, want)
	}
	if got, want := s.writes(), []string{"update " + joinSecret + " 200"}; !slices.Equal(got, want) {
		t.Errorf("the writes are %q, want %q", got, want)
	}
	if s.record(1).Token != "rzjoin1.x" || s.record(2).Token != s.lastMinted() {
		t.Errorf("the join Secret holds %+v and %+v", s.record(1), s.record(2))
	}
	s.pod(1, podState{outcome: outcomeJoin, joined: true})
	s.pod(2, podState{outcome: outcomeJoin, joined: true})
	s.clk.Advance(watchInterval)
	c.ends(ExitOK)
	if m := s.marker(); m[markerInstalled] != "2026-12-31T23:00:00Z" || m[markerJoined] != "true" {
		t.Errorf("the marker holds %v, want the install's own time and that all joined", m)
	}
}

// TestBootstrapBeforeThePodsExist: a token is minted for each ordinal
// whether its pod exists yet or not, and stays that pod's.
func TestBootstrapBeforeThePodsExist(t *testing.T) {
	s := newSite(t)
	s.running(0, outcomeServe)
	c := s.bootstrap(2)
	asleep(t, s.clk, watchInterval)
	if rec := s.record(1); rec.Token != s.lastMinted() || rec.PodUID != "" {
		t.Errorf("the record of a pod that does not exist is %+v", rec)
	}
	s.pod(1, podState{outcome: outcomeJoin})
	s.clk.Advance(watchInterval)
	asleep(t, s.clk, watchInterval)
	if len(s.minted) != 1 {
		t.Errorf("%d tokens minted, want the first one kept", len(s.minted))
	}
	s.pod(1, podState{outcome: outcomeJoin, joined: true})
	s.clk.Advance(watchInterval)
	c.ends(ExitOK)
}

// TestBootstrapMintsAgain: a waiting pod gets another token after its
// token expired, was refused or was one for an earlier pod of the name.
func TestBootstrapMintsAgain(t *testing.T) {
	for name, change := range map[string]func(s *site, token string){
		"expired": func(s *site, _ string) { s.clk.Jump(join.TokenLifetime + expiryMargin) },
		"refused": func(s *site, token string) {
			s.pod(1, podState{outcome: outcomeJoin, restarts: 1, message: `{"error":"refused","refused":"` + fingerprint([]byte(token)) + `"}`})
		},
		"another pod": func(s *site, _ string) { s.pod(1, podState{uid: "uid-new", outcome: outcomeJoin}) },
	} {
		t.Run(name, func(t *testing.T) {
			s := newSite(t)
			s.running(0, outcomeServe)
			s.pod(1, podState{outcome: outcomeJoin})
			c := s.bootstrap(2)
			asleep(t, s.clk, watchInterval)
			first := s.record(1)
			change(s, first.Token)
			s.clk.Advance(watchInterval)
			asleep(t, s.clk, watchInterval)
			if second := s.record(1); second.Token == first.Token || second.Token != s.lastMinted() || len(s.minted) != 2 {
				t.Errorf("after %d tokens the pod has %+v, want a second one", len(s.minted), second)
			}
			s.pod(1, podState{outcome: outcomeJoin, joined: true})
			s.clk.Advance(watchInterval)
			c.ends(ExitOK)
		})
	}
}

// TestBootstrapCredentialRefused: once Ruralz Control refuses the
// credential the Job fails, naming the replicas that wait and the Secret
// whose API token lets the replacement Job complete them.
func TestBootstrapCredentialRefused(t *testing.T) {
	for name, tc := range map[string]struct {
		marker bool
		want   []string
	}{
		"before the marker": {want: []string{"r1-control-1", "r1-control-2", standing, "401"}},
		"after the marker":  {marker: true, want: []string{"r1-control-1", "r1-control-2", standing, "401"}},
	} {
		t.Run(name, func(t *testing.T) {
			s := newSite(t)
			s.running(0, outcomeServe)
			s.pod(1, podState{outcome: outcomeJoin})
			s.pod(2, podState{outcome: outcomeJoin})
			if tc.marker {
				s.installed()
				s.api.SetData(kubeapi.ConfigMaps, markerName, map[string]string{markerInstalled: "2026-12-31T23:00:00Z"})
			}
			s.set(func() { s.credential = "" })
			c := s.bootstrap(3)
			c.ends(ExitFailure)
			for _, w := range tc.want {
				if !strings.Contains(c.stdout.String(), w) {
					t.Errorf("the log does not name %q:\n%s", w, c.stdout)
				}
			}
			if got := s.writes(); len(got) != 0 {
				t.Errorf("the writes are %q, want none", got)
			}
		})
	}
	t.Run("nothing waits", func(t *testing.T) {
		s := newSite(t)
		s.running(0, outcomeServe)
		s.set(func() { s.credential = "" })
		c := s.bootstrap(1)
		c.ends(ExitFailure)
		if !strings.Contains(c.stdout.String(), errCredential.Error()) || strings.Contains(c.stdout.String(), standing) {
			t.Errorf("the log is\n%s", c.stdout)
		}
	})
}

// TestBootstrapContinuesAfterFailures: whichever one request fails, the
// Job tries again and completes the install.
func TestBootstrapContinuesAfterFailures(t *testing.T) {
	kubernetes := func(verb, resource, name string) func(*site) {
		return func(s *site) { s.api.Fail(1, verb, resource, name, http.StatusForbidden) }
	}
	for name, fail := range map[string]func(*site){
		"reading the marker":       kubernetes("get", kubeapi.ConfigMaps, markerName),
		"listing the pods":         kubernetes("list", kubeapi.Pods, ""),
		"reading the fingerprints": kubernetes("get", kubeapi.ConfigMaps, pinsName),
		"writing the fingerprints": kubernetes("create", kubeapi.ConfigMaps, pinsName),
		"reading the join Secret":  kubernetes("get", kubeapi.Secrets, joinSecret),
		"writing the join Secret":  kubernetes("create", kubeapi.Secrets, joinSecret),
		"writing the marker":       kubernetes("create", kubeapi.ConfigMaps, markerName),
		"minting the join token":   func(s *site) { s.fail["POST /api/v1/replicas"] = answered{http.StatusBadGateway, ""} },
	} {
		t.Run(name, func(t *testing.T) {
			s := newSite(t)
			s.running(0, outcomeServe)
			s.pod(1, podState{outcome: outcomeJoin})
			fail(s)
			c := s.bootstrap(2)
			asleep(t, s.clk, time.Second)
			c.logs("the install is not complete yet")
			s.set(func() { clear(s.fail) })
			s.clk.Advance(time.Second)
			asleep(t, s.clk, watchInterval)
			if rec := s.record(1); rec.Token != s.lastMinted() || rec.PodUID != "uid-1" {
				t.Errorf("the pod's record is %+v", rec)
			}
			s.pod(1, podState{outcome: outcomeJoin, joined: true})
			s.clk.Advance(watchInterval)
			c.ends(ExitOK)
			if m := s.marker(); m[markerJoined] != "true" || m[markerInstalled] == "" {
				t.Errorf("the marker holds %v", m)
			}
			if pins, _ := s.api.Data(kubeapi.ConfigMaps, pinsName); pins[pinServerCA] != s.serverCA || pins[pinTrustRoot] != s.trustRoot {
				t.Errorf("the fingerprint ConfigMap holds %v", pins)
			}
		})
	}
}

// TestBootstrapStops: a Job deleted while it waits ends with a failure.
func TestBootstrapStops(t *testing.T) {
	s := newSite(t)
	s.running(0, outcomeServe)
	s.pod(1, podState{outcome: outcomeJoin})
	c := s.bootstrap(2)
	asleep(t, s.clk, watchInterval)
	c.stop()
	c.ends(ExitFailure)
}
