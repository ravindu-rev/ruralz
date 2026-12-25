// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration && linux

package topologies_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/adminapi"
	"github.com/ravindu-rev/ruralz/internal/nodedir"
	"github.com/ravindu-rev/ruralz/internal/testkit/faultproxy"
	"github.com/ravindu-rev/ruralz/internal/testkit/promtext"
	"github.com/ravindu-rev/ruralz/internal/testkit/topology"
)

// The degraded reasons of a Node that the scenarios watch
// (docs/architecture/10-observability.md "Degraded states").
const (
	detached         = "detached"
	lkgBoot          = "lkg_boot"
	nodeCountUnknown = "node_count_unknown"
	memoryMultiNode  = "state_store_memory_multi_node"
	breakerOpen      = "state_store_breaker_open"
	revocationGap    = "revocation_sequence_gap"
	detachedSeconds  = "ruralz_node_detached_seconds"
	degradedInfo     = "ruralz_node_degraded_info"
)

// degraded returns the reasons a Node is degraded for, sorted.
func (r *rig) degraded(t *testing.T, n adminPort) ([]string, error) {
	t.Helper()
	m, err := metrics(t.Context(), n)
	if err != nil {
		return nil, err
	}
	reasons := map[string]bool{}
	for _, s := range m.Samples(degradedInfo, nil) {
		if s.Value == 1 {
			reasons[s.Labels["reason"]] = true
		}
	}
	return slices.Sorted(maps.Keys(reasons)), nil
}

// degrades waits until every Node of nodes is degraded for exactly the
// reasons want, beside those that hold here throughout: the mock Upstreams
// and the listeners are cleartext.
func (r *rig) degrades(t *testing.T, factor time.Duration, want []string, nodes ...*topology.Node) {
	t.Helper()
	want = slices.Sorted(slices.Values(append([]string{"cleartext_hop"}, want...)))
	for _, n := range nodes {
		r.until(t, factor, fmt.Sprintf("%s is degraded for %q", n.Name(), want), func() error {
			got, err := r.degraded(t, n)
			if err == nil && !slices.Equal(got, want) {
				err = fmt.Errorf("it is degraded for %q", got)
			}
			return err
		})
	}
}

// degradedFor waits until every Node of nodes is degraded for each of
// reasons, whatever else it is degraded for.
func (r *rig) degradedFor(t *testing.T, factor time.Duration, reasons []string, nodes ...*topology.Node) {
	t.Helper()
	for _, n := range nodes {
		r.until(t, factor, fmt.Sprintf("%s is degraded for %q", n.Name(), reasons), func() error {
			got, err := r.degraded(t, n)
			for _, reason := range reasons {
				if err == nil && !slices.Contains(got, reason) {
					err = fmt.Errorf("it is degraded for %q", got)
				}
			}
			return err
		})
	}
}

// attached waits until every Node of nodes has a Control Stream and its
// Cluster's revocations up to now.
func (r *rig) attached(t *testing.T, factor time.Duration, nodes ...*topology.Node) {
	t.Helper()
	for _, n := range nodes {
		r.until(t, factor, n.Name()+" is attached to Ruralz Control", func() error {
			got, err := r.degraded(t, n)
			if err == nil && (slices.Contains(got, detached) || slices.Contains(got, revocationGap)) {
				err = fmt.Errorf("it is degraded for %q", got)
			}
			return err
		})
	}
}

// admits sends requests of the Consumer with key to path of the Node, one
// after another, and returns how many it admitted. It refuses the others
// for the limit. The clock stands meanwhile, so that no call to the State
// Store, which has milliseconds, runs out of time as the clock moves.
func (r *rig) admits(t *testing.T, n *topology.Node, path, key string, requests int) int {
	t.Helper()
	defer r.pace.at(held)()
	admitted := 0
	for range requests {
		a, err := r.get(t.Context(), "http://"+n.Host().Port(httpPort)+path, key)
		switch {
		case err != nil:
			t.Fatal(err)
		case a.status == http.StatusOK:
			admitted++
		case a.status != http.StatusTooManyRequests:
			t.Fatalf("GET %s of %s = %d %s", path, n.Name(), a.status, a.body)
		}
	}
	return admitted
}

// atMinute runs f with the clock held at the start of a minute, so that
// what it sends falls into one window of a limit per minute.
func (r *rig) atMinute(t *testing.T, f func()) {
	t.Helper()
	defer r.pace.at(held)()
	now := r.Now()
	r.skips(t, now.Truncate(time.Minute).Add(time.Minute).Sub(now))
	f()
}

// failsOpen checks that each Node, whose State Store is away, admits want
// requests of a limit in a minute: what it allows a key while it cannot ask
// what the others admit. The minute in which it finds that out also holds
// what it admitted before.
func (r *rig) failsOpen(t *testing.T, key string, want int, nodes ...*topology.Node) {
	t.Helper()
	for _, n := range nodes {
		r.admits(t, n, burstPath, key, 1)
	}
	r.atMinute(t, func() {
		for _, n := range nodes {
			if got := r.admits(t, n, burstPath, key, sharedLimit); got != want {
				t.Errorf("%s admits %d requests a minute of a limit of %d without the State Store, want %d", n.Name(), got, sharedLimit, want)
			}
		}
	})
}

// counts waits until each Node decides a limit with the count in its State
// Store again, which its answer then names.
func (r *rig) counts(t *testing.T, key string, nodes ...*topology.Node) {
	t.Helper()
	for _, n := range nodes {
		r.until(t, realTime, n.Name()+" counts in its State Store", func() error {
			a, err := r.get(t.Context(), "http://"+n.Host().Port(httpPort)+burstPath, key)
			if err == nil && a.header.Get("RateLimit") == "" {
				err = fmt.Errorf("it answers %d with %v", a.status, a.header)
			}
			return err
		})
	}
}

// store takes the State Store cell away from the Nodes, or brings it back.
func (r *rig) store(t *testing.T, away bool, nodes ...*topology.Node) {
	t.Helper()
	const name = "cell"
	for _, n := range nodes {
		proxies, ok := n.StateStoreProxy(name)
		if !ok {
			t.Fatalf("%s has no State Store %s", n.Name(), name)
		}
		goes(t, away, proxies...)
	}
}

// goes takes what the proxies pass connections on to away, or brings it
// back.
func goes(t *testing.T, away bool, proxies ...*faultproxy.Proxy) {
	t.Helper()
	var mode faultproxy.Mode = faultproxy.Pass{}
	if away {
		mode = faultproxy.Reset{}
	}
	for _, p := range proxies {
		if err := p.SetMode(mode); err != nil {
			t.Fatal(err)
		}
	}
}

// answers checks what the Node answers to a client: its orders to a Consumer
// with key, by the release version, and nothing to anyone else.
func (r *rig) answers(t *testing.T, key, version string, nodes ...*topology.Node) {
	t.Helper()
	for _, n := range nodes {
		r.answersAt(t, n.Host(), key, version)
	}
}

// answersAt is answers for the Node on a host.
func (r *rig) answersAt(t *testing.T, h *topology.Host, key, version string) {
	t.Helper()
	a, err := r.get(t.Context(), "http://"+h.Port(httpPort)+ordersPath, key)
	if err != nil {
		t.Fatal(err)
	}
	if a.status != http.StatusOK || a.header.Get("X-Release") != version {
		t.Errorf("the Node on %s answers its orders %d %s from release %q, want release %s", h.Name(), a.status, a.body, a.header.Get("X-Release"), version)
	}
	r.refusesAt(t, h, "", "RZ-AUTH-001")
}

// revokedCode is the code of a request whose API key is revoked.
const revokedCode = "RZ-AUTH-004"

// refuses checks that the Node refuses a request for its orders with key, or
// without one, by code.
func (r *rig) refuses(t *testing.T, key, code string, nodes ...*topology.Node) {
	t.Helper()
	for _, n := range nodes {
		r.refusesAt(t, n.Host(), key, code)
	}
}

// refusesAt is refuses for the Node on a host.
func (r *rig) refusesAt(t *testing.T, h *topology.Host, key, code string) {
	t.Helper()
	a, err := r.get(t.Context(), "http://"+h.Port(httpPort)+ordersPath, key)
	if err != nil {
		t.Fatal(err)
	}
	var p problem
	if a.status != http.StatusUnauthorized || json.Unmarshal(a.body, &p) != nil || p.Code != code {
		t.Errorf("the Node on %s answers a request without a valid credential %d %s, want 401 %s", h.Name(), a.status, a.body, code)
	}
}

// revoked waits until each Node refuses the API key key, which was revoked.
func (r *rig) revoked(t *testing.T, key string, nodes ...*topology.Node) {
	t.Helper()
	for _, n := range nodes {
		r.until(t, realTime, n.Name()+" refuses the revoked API key", func() error {
			a, err := r.get(t.Context(), "http://"+n.Host().Port(httpPort)+ordersPath, key)
			if err == nil && a.status != http.StatusUnauthorized {
				err = fmt.Errorf("it answers %d", a.status)
			}
			return err
		})
	}
	r.refuses(t, key, revokedCode, nodes...)
}

// asksForToken waits until each Node says that it has to enroll again and
// that the Enrollment token in its file, which has enrolled it once, does
// not.
func (r *rig) asksForToken(t *testing.T, nodes ...*topology.Node) {
	t.Helper()
	for _, n := range nodes {
		r.until(t, fast, n.Name()+" asks for a new Enrollment token", func() error {
			stdout, _ := n.Process().Output()
			if !strings.Contains(string(stdout), "the Enrollment token already enrolled this Node") {
				return errors.New("it does not")
			}
			return nil
		})
	}
}

// rejected returns how many Revisions the Node rejected with code.
func (r *rig) rejected(t *testing.T, n *topology.Node, code string) float64 {
	t.Helper()
	m, err := metrics(t.Context(), n)
	if err != nil {
		t.Fatal(err)
	}
	return m.Sum("ruralz_config_activations_total", promtext.L("result", "rejected", "code", code))
}

// unconfigured checks that the Node is not ready for want of a Revision.
func unconfigured(t *testing.T, n *topology.Node) error {
	t.Helper()
	doc, status, err := n.Readyz(t.Context())
	if err == nil && (status != http.StatusServiceUnavailable || len(doc.Reasons) != 1 || doc.Reasons[0].Reason != adminapi.ReasonNoRevision) {
		err = fmt.Errorf("it answers %d %+v", status, doc)
	}
	return err
}

// blocks checks that the Plugin of the blocked Route answers in place of the
// Upstream.
func (r *rig) blocks(t *testing.T, key string, nodes ...*topology.Node) {
	t.Helper()
	for _, n := range nodes {
		a, err := r.get(t.Context(), "http://"+n.Host().Port(httpPort)+blockedPath, key)
		if err != nil || a.status != http.StatusForbidden || string(a.body) != blockedBody {
			t.Errorf("%s answers %d %s, %v; want the Plugin's 403", n.Name(), a.status, a.body, err)
		}
	}
}

// nodeID returns the node.id of a Node, from its identity.
func nodeID(t *testing.T, n *topology.Node) string {
	t.Helper()
	d, err := nodedir.Open(n.DataDir())
	if err != nil {
		t.Fatal(err)
	}
	b, err := d.ReadFile(filepath.Join("identity", "node-id"), 1<<10)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(b))
}

// nodeCount returns the Node count that a Node uses, from the file that keeps
// it for a restart: the Node writes a count once it uses it.
func nodeCount(n *topology.Node) (int, error) {
	d, err := nodedir.Open(n.DataDir())
	if err != nil {
		return 0, err
	}
	b, err := d.ReadFile(nodedir.NodeCountFile, 4<<10)
	if err != nil {
		return 0, err
	}
	var kept struct {
		Count int `json:"count"`
	}
	err = json.Unmarshal(b, &kept)
	return kept.Count, err
}

// lastKnownGood waits until every Node would boot the Revision digest.
func (r *rig) lastKnownGood(t *testing.T, factor time.Duration, digest string, nodes ...*topology.Node) {
	t.Helper()
	for _, n := range nodes {
		r.until(t, factor, fmt.Sprintf("the Last-Known-Good of %s is %s", n.Name(), digest), func() error {
			resp, err := n.Admin(t.Context(), "/debug/snapshots")
			if err != nil {
				return err
			}
			var s struct {
				LastKnownGood *string `json:"lastKnownGood"`
			}
			if err := json.Unmarshal(resp.Body, &s); err != nil {
				return err
			}
			if s.LastKnownGood == nil || *s.LastKnownGood != digest {
				return fmt.Errorf("it is %s", resp.Body)
			}
			return nil
		})
	}
}

// bootsDetached starts a Node again while nothing answers its Control
// Stream, and checks that it boots its Last-Known-Good, the Revision digest,
// once it waited five seconds for a delivery, and not before.
func (r *rig) bootsDetached(t *testing.T, digest string, n *topology.Node) {
	t.Helper()
	defer r.pace.at(held)()
	if err := n.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), waitLimit)
	defer cancel()
	if _, err := n.Process().WaitOutput(ctx, regexp.MustCompile("the Control Stream could not be opened")); err != nil {
		t.Fatal(err)
	}
	const wait = 5 * time.Second
	if err := r.Advance(t.Context(), wait-time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if doc, status, err := n.Readyz(t.Context()); err == nil {
		t.Errorf("%s answers %d %+v before it waited %s for a delivery", n.Name(), status, doc, wait)
	}
	if err := r.Advance(t.Context(), time.Millisecond); err != nil {
		t.Fatal(err)
	}
	r.serves(t, held, digest, n)
}

// stays checks at each poll that what the check describes holds, for as long
// as passes on the clock.
func (r *rig) stays(t *testing.T, passes time.Duration, what string, check func() error) {
	t.Helper()
	defer r.pace.at(fast)()
	tick := time.NewTicker(clockTick)
	defer tick.Stop()
	for start := r.Now(); r.Now().Sub(start) < passes; <-tick.C {
		if err := check(); err != nil {
			t.Fatalf("%s no longer after %s: %v", what, r.Now().Sub(start), err)
		}
	}
}

// ends stops a server and checks its exit code, as a service manager does.
func ends(t *testing.T, stop func() (int, error)) {
	t.Helper()
	if code, err := stop(); err != nil || code != 0 {
		t.Fatalf("it exits with %d, %v; want 0", code, err)
	}
}

// gauge returns the value of a gauge that a server exports, or an error
// while it does not.
func gauge(m promtext.Set, name string, labels ...string) (float64, error) {
	if !m.Has(name, promtext.L(labels...)) {
		return 0, errors.New("no " + name)
	}
	return m.Sum(name, promtext.L(labels...)), nil
}
