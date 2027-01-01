// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package chart

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/testkit/kubeapi"
)

// apiToken is a standing credential.
const apiToken = "rzapi1.replacement"

// newInstalled returns a complete install of three replicas, whose members
// report to the leader, with the replacement Job's credential in place.
func newInstalled(t *testing.T) *site {
	t.Helper()
	return installOn(t, newSite(t))
}

// installOn is newInstalled on a site without a pod.
func installOn(t *testing.T, s *site) *site {
	t.Helper()
	s.installed()
	s.credential = apiToken
	s.store(apiToken)
	for i := range 3 {
		outcome := outcomeServe
		if i > 0 && !s.postgres {
			outcome = outcomeJoin
		}
		s.running(i, outcome)
		s.members = append(s.members, member{ServerID: fmt.Sprintf("server-%d", i), Address: address(i), Membership: "voter", LastReport: &time.Time{}})
		*s.members[i].LastReport = epoch()
	}
	return s
}

// lose replaces the pod of an ordinal by one with an empty volume, a
// minute after the replica's last report, and stops its REST API.
func (s *site) lose(ordinal int) {
	s.t.Helper()
	s.clk.Advance(time.Minute)
	s.set(func() { delete(s.listeners, ip(ordinal)+":8090") })
	s.pod(ordinal, podState{uid: fmt.Sprintf("uid-%d-new", ordinal), outcome: outcomeJoin, key: fingerprint([]byte("a new key")), since: s.clk.Now()})
}

// memberIDs returns the members' server IDs.
func (s *site) memberIDs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, m := range s.members {
		out = append(out, m.ServerID)
	}
	return out
}

// TestReplaceBeforeInstall: without the marker the Job does nothing, even
// while pods wait.
func TestReplaceBeforeInstall(t *testing.T) {
	s := newInstalled(t)
	s.api.Delete(kubeapi.ConfigMaps, markerName)
	s.lose(1)
	s.store("")
	s.replace().ends(ExitOK)
	if got := s.called(); len(got) != 0 {
		t.Errorf("the REST calls are %q, want none", got)
	}
	if got := s.writes(); len(got) != 0 {
		t.Errorf("the writes are %q, want none", got)
	}
}

// TestReplaceNothingWaits: a healthy install costs one read of the
// fingerprints and no write, and the API server sees who asks.
func TestReplaceNothingWaits(t *testing.T) {
	s := newInstalled(t)
	s.replace().ends(ExitOK)
	if got, want := s.called(), []string{"GET /api/v1/trust"}; !slices.Equal(got, want) {
		t.Errorf("the REST calls are %q, want %q", got, want)
	}
	if got := s.writes(); len(got) != 0 {
		t.Errorf("the writes are %q, want none", got)
	}
	for _, r := range s.api.Requests() {
		if r.UserAgent != "ruralz-control-kube" {
			t.Errorf("the User-Agent of %s %s is %q", r.Verb, r.Name, r.UserAgent)
		}
	}
}

// TestReplacePins: the fingerprint ConfigMap follows what Ruralz Control
// reports, and is made when it is missing.
func TestReplacePins(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(s *site)
		want   []string
	}{
		"another trust root": {func(s *site) { s.trustRoot = fingerprint([]byte("a new root")) }, []string{"update " + pinsName + " 200"}},
		"another server CA":  {func(s *site) { s.serverCA = fingerprint([]byte("a new CA")) }, []string{"update " + pinsName + " 200"}},
		"no ConfigMap":       {func(s *site) { s.api.Delete(kubeapi.ConfigMaps, pinsName) }, []string{"create " + pinsName + " 201"}},
	} {
		t.Run(name, func(t *testing.T) {
			s := newInstalled(t)
			tc.change(s)
			s.replace().ends(ExitOK)
			if got := s.writes(); !slices.Equal(got, tc.want) {
				t.Errorf("the writes are %q, want %q", got, tc.want)
			}
			if pins, _ := s.api.Data(kubeapi.ConfigMaps, pinsName); pins[pinServerCA] != s.serverCA || pins[pinTrustRoot] != s.trustRoot {
				t.Errorf("the fingerprint ConfigMap holds %v", pins)
			}
		})
	}
}

// TestReplaceWithoutCredential: without the standing credential the Job
// succeeds while nothing waits; a pod that waits fails it, and the message
// names the pod and the Secret to create.
func TestReplaceWithoutCredential(t *testing.T) {
	s := newInstalled(t)
	s.store("")
	s.replace().ends(ExitOK)
	s.lose(2)
	c := s.replace()
	c.ends(ExitFailure)
	for _, w := range []string{"r1-control-2", standing, "API token"} {
		if !strings.Contains(c.stdout.String(), w) {
			t.Errorf("the log does not name %q:\n%s", w, c.stdout)
		}
	}
	if got := s.called(); len(got) != 0 {
		t.Errorf("the REST calls are %q, want none", got)
	}
	s.give(2, joinRecord{Token: "rzjoin1.x", PodUID: "uid-2-new", Expires: s.clk.Now().Add(time.Hour)})
	s.replace().ends(ExitOK)
}

// TestReplaceLostVolume: a pod that waits on an empty volume gets a token
// after the replica that held its address is removed, whether that was a
// voter or a pending member; the other replicas and their tokens stay.
func TestReplaceLostVolume(t *testing.T) {
	for _, membership := range []string{"voter", "nonVoter", "pending"} {
		t.Run(membership, func(t *testing.T) {
			s := newInstalled(t)
			s.members[1].Membership = membership
			if membership == "pending" {
				s.members[1].LastReport = nil
			}
			s.give(1, joinRecord{Token: "rzjoin1.old", PodUID: "uid-1", Expires: epoch().Add(time.Hour)})
			s.give(2, joinRecord{Token: "rzjoin1.two", PodUID: "uid-2", Expires: epoch().Add(time.Hour)})
			s.lose(1)
			s.replace().ends(ExitOK)
			want := []string{"GET /api/v1/trust", "GET /api/v1/replicas", "DELETE /api/v1/replicas/server-1", "POST /api/v1/replicas"}
			if got := s.called(); !slices.Equal(got, want) {
				t.Errorf("the REST calls are %q, want %q", got, want)
			}
			if got, want := s.memberIDs(), []string{"server-0", "server-2"}; !slices.Equal(got, want) {
				t.Errorf("the members are %q, want %q", got, want)
			}
			rec := s.record(1)
			if rec.Token != s.lastMinted() || rec.PodUID != "uid-1-new" || !rec.Expires.Equal(s.clk.Now().Add(time.Hour)) {
				t.Errorf("the pod's record is %+v", rec)
			}
			if s.record(2).Token != "rzjoin1.two" {
				t.Errorf("another pod's record is %+v", s.record(2))
			}
			s.replace().ends(ExitOK)
			if got, want := s.called(), []string{"GET /api/v1/trust"}; !slices.Equal(got, want) {
				t.Errorf("the next run calls %q, want the pod's token kept", got)
			}
		})
	}
}

// TestReplaceAfterARefusedToken: the pod whose token was refused gets
// another, after a member at its address, which had made the leader refuse
// it, is removed.
func TestReplaceAfterARefusedToken(t *testing.T) {
	s := newInstalled(t)
	s.lose(1)
	s.give(1, joinRecord{Token: "rzjoin1.x", PodUID: "uid-1-new", Expires: s.clk.Now().Add(time.Hour)})
	s.pod(1, podState{uid: "uid-1-new", outcome: outcomeJoin, since: s.clk.Now(), restarts: 1, message: `{"error":"refused","refused":"` + fingerprint([]byte("rzjoin1.x")) + `"}`})
	s.replace().ends(ExitOK)
	if got, want := s.memberIDs(), []string{"server-0", "server-2"}; !slices.Equal(got, want) {
		t.Errorf("the members are %q, want %q", got, want)
	}
	if rec := s.record(1); rec.Token != s.lastMinted() || rec.JoinRestarts != 1 {
		t.Errorf("the pod's record is %+v, want a token for the container's second run", rec)
	}
}

// TestReplaceAfterARestart: when only the join container started again its
// earlier run may have joined, so the pod gets a token and its member
// stays.
func TestReplaceAfterARestart(t *testing.T) {
	s := newInstalled(t)
	s.lose(1)
	s.members[1] = member{ServerID: "server-new", Address: address(1), Membership: "pending"}
	s.give(1, joinRecord{Token: "rzjoin1.x", PodUID: "uid-1-new", Expires: s.clk.Now().Add(time.Hour)})
	s.pod(1, podState{uid: "uid-1-new", outcome: outcomeJoin, since: s.clk.Now(), restarts: 1, message: `{"error":"killed"}`})
	s.replace().ends(ExitOK)
	if got, want := s.called(), []string{"GET /api/v1/trust", "GET /api/v1/replicas", "POST /api/v1/replicas"}; !slices.Equal(got, want) {
		t.Errorf("the REST calls are %q, want %q", got, want)
	}
	if rec := s.record(1); rec.Token != s.lastMinted() || rec.JoinRestarts != 1 {
		t.Errorf("the pod's record is %+v", rec)
	}
}

// TestReplaceSeveralVolumes: every pod that waits is served in one run,
// and a member no longer listed needs no removal.
func TestReplaceSeveralVolumes(t *testing.T) {
	s := newInstalled(t)
	s.lose(1)
	s.lose(2)
	s.members = slices.Delete(s.members, 2, 3)
	s.replace().ends(ExitOK)
	want := []string{"GET /api/v1/trust", "GET /api/v1/replicas", "DELETE /api/v1/replicas/server-1", "POST /api/v1/replicas", "POST /api/v1/replicas"}
	if got := s.called(); !slices.Equal(got, want) {
		t.Errorf("the REST calls are %q, want %q", got, want)
	}
	if s.record(1).PodUID != "uid-1-new" || s.record(2).PodUID != "uid-2-new" || s.record(1).Token == s.record(2).Token {
		t.Errorf("the records are %+v and %+v", s.record(1), s.record(2))
	}
}

// TestReplaceKeepsARunningReplica: a member that reported since the pod's
// volume ended runs somewhere, so it is not removed and the Job fails,
// after it served the other pods.
func TestReplaceKeepsARunningReplica(t *testing.T) {
	s := newInstalled(t)
	s.lose(1)
	s.lose(2)
	s.clk.Advance(time.Minute)
	*s.members[1].LastReport = s.clk.Now().Add(-5 * time.Second)
	c := s.replace()
	c.ends(ExitFailure)
	if got, want := s.memberIDs(), []string{"server-0", "server-1"}; !slices.Equal(got, want) {
		t.Errorf("the members are %q, want %q", got, want)
	}
	if !strings.Contains(c.stdout.String(), "replica server-1 runs at its address") {
		t.Errorf("the log does not say why:\n%s", c.stdout)
	}
	if s.record(1).Token != "" || s.record(2).Token != s.lastMinted() {
		t.Errorf("the records are %+v and %+v", s.record(1), s.record(2))
	}
	s.clk.Advance(aliveWindow)
	s.replace().ends(ExitOK)
	if got, want := s.memberIDs(), []string{"server-0"}; !slices.Equal(got, want) {
		t.Errorf("after the member went silent the members are %q, want %q", got, want)
	}
}

// TestReplaceRefusedRemoval: a removal Ruralz Control refuses, as one that
// would leave no quorum, fails the Job and mints nothing for that pod; one
// that is gone already is no failure.
func TestReplaceRefusedRemoval(t *testing.T) {
	for name, tc := range map[string]struct {
		answer answered
		want   int
		minted int
	}{
		"no quorum left": {answered{http.StatusConflict, "RZ-CP-019"}, ExitFailure, 0},
		"gone already":   {answered{http.StatusNotFound, ""}, ExitOK, 1},
	} {
		t.Run(name, func(t *testing.T) {
			s := newInstalled(t)
			s.lose(1)
			s.fail["DELETE /api/v1/replicas/server-1"] = tc.answer
			c := s.replace()
			c.ends(tc.want)
			if len(s.minted) != tc.minted {
				t.Errorf("%d tokens minted, want %d", len(s.minted), tc.minted)
			}
			if tc.want == ExitFailure && !strings.Contains(c.stdout.String(), tc.answer.code) {
				t.Errorf("the log does not hold the answer:\n%s", c.stdout)
			}
		})
	}
}

// TestReplaceOnPostgres: with the Control Store in PostgreSQL a pod that lost
// its volume runs a new replica by itself. The Job removes the member at its
// address that is silent while another one reports from there, and no other: not
// one whose address no running replica has, which may be the pod's own, nor two
// that both run. It mints nothing and reads no Secret.
func TestReplaceOnPostgres(t *testing.T) {
	type report struct {
		id      string
		ordinal int
		age     time.Duration // of its last report; negative without one
	}
	all := []report{{"server-0", 0, 0}, {"server-1", 1, 0}, {"server-2", 2, 0}}
	for name, tc := range map[string]struct {
		members []report
		removed []string
	}{
		"every replica runs":                       {members: all},
		"a replica that is away":                   {members: []report{all[0], {"server-1", 1, time.Hour}, all[2]}},
		"a pod with a new volume":                  {members: []report{all[0], {"server-1", 1, time.Hour}, all[2], {"server-new", 1, 0}}, removed: []string{"server-1"}},
		"a member that never reported":             {members: []report{all[0], {"server-1", 1, -1}, {"server-new", 1, 0}}, removed: []string{"server-1"}},
		"a pod that lost its volume twice":         {members: []report{{"server-1", 1, 2 * time.Hour}, {"server-new", 1, time.Hour}, {"server-newer", 1, 0}}, removed: []string{"server-1", "server-new"}},
		"the new replica does not report yet":      {members: []report{all[0], {"server-1", 1, time.Hour}, {"server-new", 1, -1}}},
		"the new replica is silent as well":        {members: []report{all[0], {"server-1", 1, time.Hour}, {"server-new", 1, aliveWindow}}},
		"two replicas that both run":               {members: []report{all[0], {"server-1", 1, aliveWindow - time.Second}, {"server-new", 1, 0}}},
		"a silent member at the address of no pod": {members: append(slices.Clone(all), report{"server-9", 9, time.Hour}, report{"server-10", 9, 0})},
	} {
		t.Run(name, func(t *testing.T) {
			s := installOn(t, newSiteOn(t, true))
			now := s.clk.Now()
			s.members = nil
			for _, m := range tc.members {
				r := member{ServerID: m.id, Address: address(m.ordinal), Membership: "voter"}
				if m.age >= 0 {
					at := now.Add(-m.age)
					r.LastReport = &at
				}
				s.members = append(s.members, r)
			}
			s.replace().ends(ExitOK)
			want := []string{"GET /api/v1/trust", "GET /api/v1/replicas"}
			for _, id := range tc.removed {
				want = append(want, "DELETE /api/v1/replicas/"+id)
			}
			if got := s.called(); !slices.Equal(got, want) {
				t.Errorf("the REST calls are %q, want %q", got, want)
			}
			for _, r := range s.api.Requests() {
				if r.Resource == kubeapi.Secrets {
					t.Errorf("the Job asked for a Secret: %+v", r)
				}
			}
		})
	}
}

// TestReplaceOnPostgresGoesOn: a removal that Ruralz Control refuses fails the
// Job after it removed the others, and without the credential, which an
// operator need not have created, the Job has nothing to do.
func TestReplaceOnPostgresGoesOn(t *testing.T) {
	s := installOn(t, newSiteOn(t, true))
	silent := s.clk.Now().Add(-time.Hour)
	for i := range 2 {
		s.members = append(s.members, member{ServerID: fmt.Sprintf("old-%d", i), Address: address(i), Membership: "voter", LastReport: &silent})
	}
	s.fail["DELETE /api/v1/replicas/old-0"] = answered{http.StatusConflict, "RZ-CP-019"}
	c := s.replace()
	c.ends(ExitFailure)
	c.logs("pod r1-control-0: removing replica old-0")
	if got, want := s.memberIDs(), []string{"server-0", "server-1", "server-2", "old-0"}; !slices.Equal(got, want) {
		t.Errorf("the members are %q, want %q", got, want)
	}
	s.called()
	s.store("")
	s.replace().ends(ExitOK)
	if got := s.called(); len(got) != 0 {
		t.Errorf("without a credential the REST calls are %q, want none", got)
	}
}

// TestReplacePodJoinedMeanwhile: a pod that joined after the Job first saw
// it waits no longer when the Job acts, so its member stays.
func TestReplacePodJoinedMeanwhile(t *testing.T) {
	s := newInstalled(t)
	s.lose(1)
	lists := 0
	s.api.Before(func(r kubeapi.Request) {
		if r.Verb != "list" {
			return
		}
		if lists++; lists == 2 {
			s.pod(1, podState{uid: "uid-1-new", outcome: outcomeJoin, joined: true})
		}
	})
	s.replace().ends(ExitOK)
	if got, want := s.called(), []string{"GET /api/v1/trust", "GET /api/v1/replicas"}; !slices.Equal(got, want) {
		t.Errorf("the REST calls are %q, want %q", got, want)
	}
}

// TestReplaceConflict: a join Secret another writer changed between the
// read and the write keeps that change, and gets the token.
func TestReplaceConflict(t *testing.T) {
	s := newInstalled(t)
	s.give(2, joinRecord{Token: "rzjoin1.two"})
	s.lose(1)
	changed := false
	s.api.Before(func(r kubeapi.Request) {
		if r.Verb == "update" && r.Name == joinSecret && !changed {
			changed = true
			s.give(2, joinRecord{Token: "rzjoin1.new"})
		}
	})
	s.replace().ends(ExitOK)
	if s.record(1).Token != s.lastMinted() || s.record(2).Token != "rzjoin1.new" {
		t.Errorf("the records are %+v and %+v", s.record(1), s.record(2))
	}
	if got, want := s.writes(), []string{"update " + joinSecret + " 409", "update " + joinSecret + " 200"}; !slices.Equal(got, want) {
		t.Errorf("the writes are %q, want %q", got, want)
	}
}

// TestReplaceWithoutTrust: a credential whose scope lacks the
// fingerprints still replaces a lost volume, and the Job reports the
// failure.
func TestReplaceWithoutTrust(t *testing.T) {
	s := newInstalled(t)
	s.lose(1)
	s.fail["GET /api/v1/trust"] = answered{http.StatusForbidden, "RZ-CP-007"}
	c := s.replace()
	c.ends(ExitFailure)
	if !strings.Contains(c.stdout.String(), "reading the trust fingerprints") {
		t.Errorf("the log does not name the failure:\n%s", c.stdout)
	}
	if s.record(1).Token != s.lastMinted() || len(s.minted) != 1 {
		t.Errorf("the pod's record is %+v", s.record(1))
	}
}

// TestReplaceIgnoresOtherPods: a pod that is being deleted, one whose
// volume has not ended, and pods that carry the labels without being the
// StatefulSet's cost nothing.
func TestReplaceIgnoresOtherPods(t *testing.T) {
	s := newInstalled(t)
	s.pod(1, podState{outcome: outcomeJoin, deleting: true})
	s.pod(2, podState{noIP: true})
	labels := map[string]string{"app.kubernetes.io/component": "control"}
	ended := []kubeapi.Container{{Name: containerVolume, Ended: &kubeapi.Ended{Message: `{"outcome":"join"}`}}, {Name: containerJoin, Running: true}}
	for _, name := range []string{"r1-control-x-3", "r1-control-debug", "other-3"} {
		s.api.SetPod(kubeapi.Pod{Name: name, UID: name, IP: "10.0.0.9", Labels: labels, Init: ended})
	}
	s.replace().ends(ExitOK)
	if got, want := s.called(), []string{"GET /api/v1/trust"}; !slices.Equal(got, want) {
		t.Errorf("the REST calls are %q, want %q", got, want)
	}
}

// TestReplaceContinues: a run that any one request fails ends with a
// failure and leaves what the next minute's run completes: the lost
// replica removed and the pod with a token it can use.
func TestReplaceContinues(t *testing.T) {
	kubernetes := func(verb, resource, name string) func(*site) {
		return func(s *site) { s.api.Fail(1, verb, resource, name, http.StatusForbidden) }
	}
	control := func(call string) func(*site) {
		return func(s *site) { s.fail[call] = answered{http.StatusBadGateway, ""} }
	}
	for name, fail := range map[string]func(*site){
		"reading the marker":            kubernetes("get", kubeapi.ConfigMaps, markerName),
		"listing the pods":              kubernetes("list", kubeapi.Pods, ""),
		"reading the join Secret":       kubernetes("get", kubeapi.Secrets, joinSecret),
		"reading the fingerprints":      kubernetes("get", kubeapi.ConfigMaps, pinsName),
		"writing the fingerprints":      kubernetes("update", kubeapi.ConfigMaps, pinsName),
		"writing the join Secret":       kubernetes("update", kubeapi.Secrets, joinSecret),
		"asking for the fingerprints":   control("GET /api/v1/trust"),
		"listing the members":           control("GET /api/v1/replicas"),
		"removing the lost member":      control("DELETE /api/v1/replicas/server-1"),
		"minting the join token":        control("POST /api/v1/replicas"),
		"a credential that is no token": func(s *site) { s.store("two tokens") },
	} {
		t.Run(name, func(t *testing.T) {
			s := newInstalled(t)
			s.give(2, joinRecord{Token: "rzjoin1.two"})
			s.lose(1)
			s.trustRoot = fingerprint([]byte("a new root"))
			fail(s)
			s.replace().ends(ExitFailure)
			s.set(func() { clear(s.fail) })
			s.store(apiToken)
			s.replace().ends(ExitOK)
			if got, want := s.memberIDs(), []string{"server-0", "server-2"}; !slices.Equal(got, want) {
				t.Errorf("the members are %q, want %q", got, want)
			}
			if rec := s.record(1); rec.Token != s.lastMinted() || rec.PodUID != "uid-1-new" {
				t.Errorf("the pod's record is %+v", rec)
			}
			if pins, _ := s.api.Data(kubeapi.ConfigMaps, pinsName); pins[pinTrustRoot] != s.trustRoot {
				t.Errorf("the fingerprint ConfigMap holds %v", pins)
			}
		})
	}
}
