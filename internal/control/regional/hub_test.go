// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package regional

import (
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// fetch has the replica at homeA send an object to a relay, and returns its
// bytes.
func (r *relay) fetch(t *testing.T, d controlstore.Digest) (string, error) {
	t.Helper()
	var data []byte
	err := r.net.Fetch(t.Context(), homeA, d, func(_ controlstore.ObjectHeader, body io.Reader) error {
		var err error
		data, err = io.ReadAll(body)
		return err
	})
	return string(data), err
}

// TestContentOfARevision has the relays of two Environments ask for everything
// that a Revision of one of them has: the relay of its Environment gets the form,
// the pinned file and the plan of the delivery, and everything else is answered
// like something that is not there.
func TestContentOfARevision(t *testing.T) {
	bubble(t, func(t *testing.T) {
		r := newRegion(t)
		r.open(homeA)
		rev := r.revision("prod", "one")
		plan, acks := object(controlstore.KindPlan, "plan"), object(controlstore.KindPlan, "acks")
		for bucket, o := range map[string]controlstore.Object{fleet.BucketDeliveries: plan, fleet.BucketRolloutAcks: acks} {
			op, err := fleet.Put(bucket, "eu", fleet.Delivery{Cluster: "eu"}, controlstore.Cond{}, o.Digest())
			if err != nil {
				t.Fatal(err)
			}
			r.store([]controlstore.Object{o}, op)
		}
		loose := object(controlstore.KindRevision, "stored, and named by no record")
		if err := r.PutContent(t.Context(), loose); err != nil {
			t.Fatal(err)
		}
		eu, us := r.relay(relayEU, "", nil, homeA), r.relay(relayUS, "", nil, homeA)
		absent := controlstore.Sum([]byte("nowhere"))
		for name, tc := range map[string]struct {
			digest controlstore.Digest
			eu     string
		}{
			"the form":                     {rev.Digest, "form of one"},
			"the pinned file":              {rev.Pinned[0], "file of one"},
			"the plan of the delivery":     {plan.Digest(), "plan"},
			"the source tree":              {rev.Source, ""},
			"the diff":                     {rev.Diff, ""},
			"an object of the Rollout":     {acks.Digest(), ""},
			"an object that no record has": {loose.Digest(), ""},
		} {
			for who, rel := range map[string]*relay{"eu": eu, "us": us} {
				want := tc.eu
				if who == "us" {
					want = ""
				}
				got, err := rel.fetch(t, tc.digest)
				if want != "" {
					if err != nil || got != want {
						t.Errorf("the relay of %s gets %s: %q, %v, want %q", who, name, got, err, want)
					}
					continue
				}
				_, none := rel.fetch(t, absent)
				if !isNotFound(err) || got != "" || none == nil || err.Error() != strings.ReplaceAll(none.Error(), absent.String(), tc.digest.String()) {
					t.Errorf("the relay of %s asks for %s: %q, %v, and for nothing: %v", who, name, got, err, none)
				}
			}
		}
	})
}

// TestRequestsOnTheirWay: the leader gets what a relay asks with the name that
// its certificate gives it, and the relay the leader's answer.
func TestRequestsOnTheirWay(t *testing.T) {
	bubble(t, func(t *testing.T) {
		r := newRegion(t)
		h := r.open(homeA)
		rel := r.relay(relayEU, "", nil, homeA)
		r.loads(rel)
		for name, tc := range map[string]struct {
			answer controlstore.StatusResponse
			want   string
			code   string
		}{
			"an answer":             {controlstore.StatusResponse{Accepted: true, Payload: json.RawMessage(`{"index":7}`)}, `{"index":7}`, ""},
			"an answer of nothing":  {controlstore.StatusResponse{Accepted: true}, "", ""},
			"a refusal with a code": {controlstore.StatusResponse{Code: "RZ-CP-002", Detail: "no such token"}, "", "RZ-CP-002: no such token"},
			"a refusal without one": {controlstore.StatusResponse{Detail: "malformed"}, "", "malformed"},
			"no leader":             {controlstore.StatusResponse{Code: noLeader}, "", "RZ-CP-004: RZ-CP-004: no leader"},
		} {
			var from controlstore.ServerID
			var asked controlstore.StatusRequest
			h.answer(func(id controlstore.ServerID, req controlstore.StatusRequest) controlstore.StatusResponse {
				if req.Kind == "nodeEnroll" {
					from, asked = id, req
				}
				return tc.answer
			})
			got, err := rel.SendStatus(t.Context(), "nodeEnroll", json.RawMessage(`{"n":1}`))
			var refused *controlstore.StatusError
			if string(got) != tc.want || (err != nil) != (tc.code != "") || err != nil && (!errors.As(err, &refused) || !strings.Contains(err.Error(), tc.code)) {
				t.Errorf("%s: %s, %v, want %q with the refusal %q", name, got, err, tc.want, tc.code)
			}
			if from != relayEU || string(asked.Payload) != `{"n":1}` {
				t.Errorf("%s: the leader was asked %s of %q", name, asked.Payload, from)
			}
		}
		// What only replicas may ask goes nowhere.
		h.answer(func(_ controlstore.ServerID, req controlstore.StatusRequest) controlstore.StatusResponse {
			if req.Replica == nil {
				t.Errorf("the leader gets a request of kind %q of a relay", req.Kind)
			}
			return controlstore.StatusResponse{Accepted: true}
		})
		for _, kind := range []string{controlstore.StatusRelayed, controlstore.StatusPosition} {
			if got, err := rel.SendStatus(t.Context(), kind, json.RawMessage(`{"relay":"relay-us"}`)); err == nil {
				t.Errorf("a request of kind %q is answered with %s", kind, got)
			}
		}
	})
}

// TestConnectionsOfARelay: a relay has no more requests and objects under way
// than it may have, whatever it opens, and keeps nobody else from theirs.
func TestConnectionsOfARelay(t *testing.T) {
	bubble(t, func(t *testing.T) {
		r := newRegion(t)
		h := r.open(homeA)
		eu, us := r.relay(relayEU, "", nil, homeA), r.relay(relayUS, "", nil, homeA)
		r.loads(eu)
		r.loads(us)
		release := make(chan struct{})
		h.answer(func(_ controlstore.ServerID, req controlstore.StatusRequest) controlstore.StatusResponse {
			if req.Kind == "slow" {
				<-release
			}
			return controlstore.StatusResponse{Accepted: true}
		})
		ask := func(rel *relay, kind string) error {
			_, err := rel.net.Ask(t.Context(), homeA, controlstore.StatusRequest{Kind: kind})
			return err
		}
		var asking sync.WaitGroup
		for range maxRequests {
			asking.Go(func() {
				if err := ask(eu, "slow"); err != nil {
					t.Errorf("one of %d requests: %v", maxRequests, err)
				}
			})
		}
		synctest.Wait()
		if err := ask(eu, "quick"); err == nil {
			t.Errorf("a relay has more than %d requests under way", maxRequests)
		}
		if err := ask(us, "quick"); err != nil {
			t.Errorf("the other relay cannot ask meanwhile: %v", err)
		}
		close(release)
		asking.Wait()
		synctest.Wait()
		if err := ask(eu, "quick"); err != nil {
			t.Errorf("once its requests are answered the relay cannot ask: %v", err)
		}

		rev := r.revision("prod", "one")
		pass(time.Second)
		var open []io.Closer
		for range maxReads {
			conn, _, err := eu.net.Dial(t.Context(), homeA, controlstore.ClassContent)
			if err != nil {
				t.Fatal(err)
			}
			open = append(open, conn)
		}
		synctest.Wait()
		if got, err := eu.fetch(t, rev.Digest); err == nil {
			t.Errorf("a relay has more than %d connections for objects, and gets %q", maxReads, got)
		}
		for _, c := range open {
			_ = c.Close()
		}
		synctest.Wait()
		if got, err := eu.fetch(t, rev.Digest); err != nil {
			t.Errorf("once its connections ended the relay gets %q, %v", got, err)
		}
	})
}

// TestHubCountsItsRelays: a replica tells how many relays it feeds.
func TestHubCountsItsRelays(t *testing.T) {
	bubble(t, func(t *testing.T) {
		r := newRegion(t)
		h := r.open(homeA)
		eu, us := r.relay(relayEU, "", nil, homeA), r.relay(relayUS, "", nil, homeA)
		r.loads(eu)
		r.loads(us)
		if got := h.hub.Relays(); got != 2 {
			t.Errorf("the replica feeds %d relays, want 2", got)
		}
		_ = us.Shutdown(t.Context())
		pass(time.Second)
		if got := h.hub.Relays(); got != 1 {
			t.Errorf("after one stopped the replica feeds %d relays, want 1", got)
		}
	})
}

// TestHubServesItsClassesAlone: a class that no relay may open ends at once.
func TestHubServesItsClassesAlone(t *testing.T) {
	r := newRegion(t)
	hub := NewHub(HubConfig{Store: &home{region: r}})
	for _, class := range controlstore.Classes() {
		if !class.Admits(controlstore.RoleRelay) {
			hub.Serve(t.Context(), &controlstore.PeerConn{Class: class})
		}
	}
	admitted := slices.DeleteFunc(controlstore.Classes(), func(c controlstore.Class) bool { return !c.Admits(controlstore.RoleRelay) })
	if got := Classes(); !slices.Equal(slices.Sorted(slices.Values(got)), slices.Sorted(slices.Values(admitted))) {
		t.Errorf("the Hub serves %v, and 8092 admits relays to %v", got, admitted)
	}
}
