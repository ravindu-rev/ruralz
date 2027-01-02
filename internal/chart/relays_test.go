// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package chart

import (
	"bytes"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/control/join"
	"github.com/ravindu-rev/ruralz/internal/kube"
	"github.com/ravindu-rev/ruralz/internal/testkit/kubeapi"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
	"github.com/ravindu-rev/ruralz/internal/ulid"
)

// Names of the tests' release of relays, and the home Region's REST API.
const (
	volumesName = "r1-control-relay-ids"
	relayName   = "r1-control-stream.edge.svc:8091"
	homeHost    = "control.shop.example"
	homeToken   = "rzapi1.regional.a-test-credential"
)

// homeRegion is a home Region: its REST API behind one address, and the relays
// that its deployment has on record, those of every release.
type homeRegion struct {
	t   *testing.T
	clk *clocktest.Fake
	ca  *pki.CA
	// addr is where its server listens.
	addr string

	mu       sync.Mutex
	pins     trust
	clusters []string
	// replicas and relays are in one list of the REST API, which tells them apart
	// by their membership.
	replicas, relays []member
	// noRelays is a release that has none: it reads no document, and each join
	// token that it mints is a replica's.
	noRelays bool
	minted   []string
	calls    []string
	fail     map[string]answered
}

// newAuthority returns a certificate authority that is valid at epoch.
func newAuthority(t *testing.T) *pki.CA {
	t.Helper()
	ca, err := pki.NewCA(pki.CAOptions{NotBefore: epoch().Add(-time.Hour), NotAfter: epoch().AddDate(1, 0, 0)})
	if err != nil {
		t.Fatal(err)
	}
	return ca
}

// newHome returns a home Region with the Clusters prod-eu and prod-us and no
// relay.
func newHome(t *testing.T) *homeRegion {
	t.Helper()
	h := &homeRegion{
		t: t, clk: clocktest.New(epoch()), ca: newAuthority(t), clusters: []string{"prod-eu", "prod-us"}, fail: map[string]answered{},
		pins: trust{TrustRoot: fingerprint([]byte("the trust root")), ServerCA: fingerprint([]byte("the server CA"))},
	}
	h.addr = serveTLS(t, h.ca, homeHost, h)
	return h
}

// serveTLS serves handler under a certificate that ca issued for host and that
// is valid at epoch, and returns where.
func serveTLS(t *testing.T, ca *pki.CA, host string, handler http.Handler) string {
	t.Helper()
	return serveUntil(t, ca, host, epoch().AddDate(0, 1, 0), handler)
}

// serveUntil is serveTLS with a certificate that ends at end.
func serveUntil(t *testing.T, ca *pki.CA, host string, end time.Time, handler http.Handler) string {
	t.Helper()
	leaf, err := ca.Issue(pki.LeafOptions{Server: true, CommonName: "control", DNSNames: []string{host}, NotBefore: epoch().Add(-time.Hour), NotAfter: end})
	if err != nil {
		t.Fatal(err)
	}
	cert, err := tls.X509KeyPair(append(bytes.Clone(leaf.CertPEM), ca.CertPEM...), leaf.KeyPEM)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13})
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second, ErrorLog: slog.NewLogLogger(slog.DiscardHandler, slog.LevelError)}
	done := make(chan struct{})
	go func() { defer close(done); _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close(); <-done })
	return ln.Addr().String()
}

// set changes the home Region under the lock that its server takes.
func (h *homeRegion) set(change func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	change()
}

// refuses has the REST API answer call with f.
func (h *homeRegion) refuses(call string, f answered) {
	h.set(func() { h.fail[call] = f })
}

// called returns the calls that the REST API got so far and forgets them.
func (h *homeRegion) called() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := h.calls
	h.calls = nil
	return out
}

// tokens returns the join tokens minted so far.
func (h *homeRegion) tokens() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.minted)
}

// relayIDs returns the server IDs of the relays on record.
func (h *homeRegion) relayIDs() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []string
	for _, r := range h.relays {
		out = append(out, r.ServerID)
	}
	return out
}

// joins puts a relay on record that reported just now.
func (h *homeRegion) joins(id, address string) {
	now := h.clk.Now()
	h.set(func() {
		h.relays = append(h.relays, member{ServerID: id, Address: address, Membership: membershipRelay, LastReport: &now})
	})
}

// joinsAs is joins for a relay that joined just now, as its server ID says. It
// returns that ID, in which name takes the random part.
func (h *homeRegion) joinsAs(name, address string) string {
	h.t.Helper()
	id, err := ulid.New(h.clk.Now(), strings.NewReader(fmt.Sprintf("%-10s", name)))
	if err != nil {
		h.t.Fatal(err)
	}
	h.joins(id.String(), address)
	return id.String()
}

// reports has the relay id report just now.
func (h *homeRegion) reports(id string) {
	now := h.clk.Now()
	h.set(func() {
		i := slices.IndexFunc(h.relays, func(r member) bool { return r.ServerID == id })
		h.relays[i].LastReport = &now
	})
}

// ServeHTTP is the REST API. Each problem that it answers holds the credential
// it was sent, as one of a careless server may.
func (h *homeRegion) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	defer h.mu.Unlock()
	call, sent := r.Method+" "+r.URL.Path, r.Header.Get("Authorization")
	h.calls = append(h.calls, call)
	reply := func(status int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if v != nil {
			_ = json.NewEncoder(w).Encode(v)
		}
	}
	problem := func(status int, code, detail string) {
		reply(status, map[string]any{"status": status, "code": code, "detail": detail + ", sent with " + sent})
	}
	mint := func(says map[string]any, clusters ...string) {
		expires := h.clk.Now().Add(join.TokenLifetime)
		token := joinToken(len(h.minted)+1, expires, clusters...)
		h.minted = append(h.minted, token)
		says["token"], says["peer"], says["expires"] = token, "home-control-0.peers.home.svc:8092", expires
		reply(http.StatusCreated, says)
	}
	id, one := strings.CutPrefix(r.URL.Path, "/api/v1/replicas/")
	f, failing := h.fail[call]
	switch {
	case sent != "Bearer "+homeToken:
		problem(http.StatusUnauthorized, "RZ-CP-026", "the credential is not valid")
	case failing:
		problem(f.status, f.code, "a test failure")
	case call == "GET /api/v1/trust":
		reply(http.StatusOK, h.pins)
	case call == "GET /api/v1/replicas":
		reply(http.StatusOK, map[string]any{"replicas": slices.Concat(h.replicas, h.relays)})
	case call == "POST /api/v1/replicas" && h.noRelays:
		mint(map[string]any{})
	case call == "POST /api/v1/replicas":
		var doc relayTokenRequest
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&doc); err != nil || doc.Role != roleRelay || len(doc.Clusters) == 0 || r.Header.Get("Content-Type") != "application/json" {
			problem(http.StatusBadRequest, "RZ-CP-025", "no request for the token of a relay")
			return
		}
		for _, c := range doc.Clusters {
			if !slices.Contains(h.clusters, c) {
				problem(http.StatusNotFound, "RZ-CP-025", "the Cluster "+c+" is not defined")
				return
			}
		}
		mint(map[string]any{"role": doc.Role, "clusters": doc.Clusters}, doc.Clusters...)
	case one && r.Method == http.MethodDelete:
		n := len(h.replicas) + len(h.relays)
		h.replicas = slices.DeleteFunc(h.replicas, func(m member) bool { return m.ServerID == id })
		h.relays = slices.DeleteFunc(h.relays, func(m member) bool { return m.ServerID == id })
		if len(h.replicas)+len(h.relays) == n {
			problem(http.StatusNotFound, "", "no such server")
			return
		}
		reply(http.StatusNoContent, nil)
	default:
		problem(http.StatusNotFound, "", "no such path")
	}
}

// joinToken returns a join token as a leader mints it: that of a relay of
// clusters, or without any that of a replica.
func joinToken(n int, expires time.Time, clusters ...string) string {
	content := map[string]any{
		"id": fmt.Sprintf("t%d", n), "secret": make([]byte, 32), "peer": "home-control-0.peers.home.svc:8092",
		"peerCa": fingerprint([]byte("the peer CA")), "expires": expires,
	}
	if len(clusters) > 0 {
		content["role"], content["clusters"] = "relay", clusters
	}
	b, _ := json.Marshal(content)
	return join.TokenPrefix + base64.RawURLEncoding.EncodeToString(b)
}

// relaySite is a release of relays with the Kubernetes API that its Job calls,
// beside a home Region that it reaches as homeHost:8090.
type relaySite struct {
	*site
	home     *homeRegion
	clusters string
}

// newRelaySite returns a release for the Cluster prod-eu without a pod, whose
// Secret the operator made.
func newRelaySite(t *testing.T, home *homeRegion) *relaySite {
	t.Helper()
	// The rights that the chart gives the Job.
	s := &relaySite{home: home, clusters: "prod-eu", site: newSiteWith(t, home.clk, []kubeapi.Rule{
		{Resource: kubeapi.Pods, Verbs: []string{"list"}},
		{Resource: kubeapi.ConfigMaps, Verbs: []string{"get", "update"}, Names: []string{pinsName, volumesName}},
		{Resource: kubeapi.ConfigMaps, Verbs: []string{"create"}},
		{Resource: kubeapi.Secrets, Verbs: []string{"get", "update"}, Names: []string{joinSecret}},
		{Resource: kubeapi.Secrets, Verbs: []string{"create"}},
	})}
	s.store(homeToken)
	s.storeCA(home.ca.CertPEM)
	s.reaches(home.addr)
	return s
}

// reaches has the address of the home Region lead to the server at addr, or to
// none.
func (s *relaySite) reaches(addr string) {
	s.set(func() { s.listeners[homeHost+":8090"] = addr })
}

// storeCA writes the key ca.crt of the Job's Secret; nil removes it.
func (s *relaySite) storeCA(pem []byte) {
	s.t.Helper()
	path := filepath.Join(s.dir, secretCA)
	if pem == nil {
		_ = os.Remove(path)
		return
	}
	if err := os.WriteFile(path, pem, 0o600); err != nil {
		s.t.Fatal(err)
	}
}

// job runs the Job once. It checks its exit code, and that of all it wrote the
// join Secret alone holds a join token, and nothing the API token.
func (s *relaySite) job(want int) *command {
	s.t.Helper()
	c := start(s.t, s.env, "replace-relays", "--statefulset", statefulSet, "--selector", "app.kubernetes.io/component=control",
		"--labels", "app.kubernetes.io/instance=r1", "--join-secret", joinSecret, "--pins", pinsName, "--record", volumesName,
		"--home", "https://"+homeHost+":8090", "--credential", filepath.Join(s.dir, "credential"), "--ca-file", filepath.Join(s.dir, secretCA),
		"--clusters", s.clusters, "--advertise", relayName, "--replacement-secret", standing)
	c.ends(want)
	wrote := c.stdout.String() + c.stderr.String()
	for _, name := range []string{pinsName, volumesName} {
		for k, v := range s.data(name) {
			wrote += k + v
		}
	}
	for _, secret := range append(s.home.tokens(), homeToken, "a-test-credential") {
		if strings.Contains(wrote, secret) {
			s.t.Errorf("what the Job wrote holds %q:\n%s", secret, wrote)
		}
	}
	return c
}

// data returns the data of a ConfigMap, nil for one that does not exist.
func (s *relaySite) data(name string) map[string]string {
	data, _ := s.api.Data(kubeapi.ConfigMaps, name)
	return data
}

// recorded checks what the Job wrote down, by pod.
func (s *relaySite) recorded(want map[string]string) {
	s.t.Helper()
	if got := s.data(volumesName); !maps.Equal(got, want) {
		s.t.Errorf("the volumes written down are %v, want %v", got, want)
	}
}

// runs sets the pod of an ordinal to one that runs the relay id, which joined
// just now.
func (s *relaySite) runs(ordinal int, id string) {
	s.pod(ordinal, podState{outcome: outcomeJoin, relay: id, joined: true, ready: true, since: s.clk.Now()})
	s.home.joins(id, relayName)
}

// empties replaces the pod of an ordinal by one that waits on an empty volume, a
// minute after its relay stopped, and returns its UID.
func (s *relaySite) empties(ordinal int) string {
	s.clk.Advance(time.Minute)
	uid := fmt.Sprintf("uid-%d-%s", ordinal, s.clk.Now().Format("1504"))
	s.pod(ordinal, podState{uid: uid, outcome: outcomeJoin, since: s.clk.Now()})
	return uid
}

// TestRelaysFirstInstall: pods of a new release that wait at once each get a
// join token of their own, which names the role relay and the release's
// Clusters, and the fingerprint ConfigMap holds what the home Region reports.
// While they join the next run changes nothing.
func TestRelaysFirstInstall(t *testing.T) {
	s := newRelaySite(t, newHome(t))
	s.clusters = "prod-eu,prod-us"
	for i := range 2 {
		s.pod(i, podState{outcome: outcomeJoin})
	}
	s.job(ExitOK)
	if got, want := s.home.called(), []string{"GET /api/v1/trust", "GET /api/v1/replicas", "POST /api/v1/replicas", "POST /api/v1/replicas"}; !slices.Equal(got, want) {
		t.Errorf("the REST calls are %q, want %q", got, want)
	}
	for i := range 2 {
		rec := s.record(i)
		token, err := readToken(rec.Token)
		if err != nil || token.Role != roleRelay || !slices.Equal(token.Clusters, []string{"prod-eu", "prod-us"}) {
			t.Errorf("the token of pod %d names %+v, %v", i, token, err)
		}
		if rec.PodUID != fmt.Sprintf("uid-%d", i) || !rec.Expires.Equal(epoch().Add(join.TokenLifetime)) {
			t.Errorf("the record of pod %d is for the pod %q and ends at %v", i, rec.PodUID, rec.Expires)
		}
	}
	if s.record(0).Token == s.record(1).Token {
		t.Error("both pods got the same token")
	}
	if got, want := s.data(pinsName), map[string]string{pinServerCA: s.home.pins.ServerCA, pinTrustRoot: s.home.pins.TrustRoot}; !maps.Equal(got, want) {
		t.Errorf("the fingerprint ConfigMap holds %v, want %v", got, want)
	}
	s.recorded(nil)
	writes := len(s.writes())
	s.job(ExitOK)
	if got, want := s.home.called(), []string{"GET /api/v1/trust", "GET /api/v1/replicas"}; !slices.Equal(got, want) || len(s.writes()) != writes {
		t.Errorf("the next run calls %q and writes %q", got, s.writes()[writes:])
	}
}

// TestRelaysPins: the fingerprint ConfigMap follows what the home Region
// reports.
func TestRelaysPins(t *testing.T) {
	s := newRelaySite(t, newHome(t))
	s.runs(0, "server-a")
	s.job(ExitOK)
	s.home.set(func() { s.home.pins.TrustRoot = fingerprint([]byte("a new root")) })
	s.job(ExitOK)
	if got := s.data(pinsName); got[pinTrustRoot] != fingerprint([]byte("a new root")) || got[pinServerCA] != s.home.pins.ServerCA {
		t.Errorf("the fingerprint ConfigMap holds %v", got)
	}
}

// TestRelaysAreWrittenDown: the ConfigMap says which relay each pod's volume
// holds, whichever of the two containers reports it, and also while the home
// Region does not answer or its Secret does not exist.
func TestRelaysAreWrittenDown(t *testing.T) {
	want := map[string]string{"r1-control-0": `{"serverId":"server-a"}`, "r1-control-1": `{"serverId":"server-b"}`}
	for name, tc := range map[string]struct {
		change func(s *relaySite)
		code   int
	}{
		"with all it takes":                  {func(*relaySite) {}, ExitOK},
		"a home Region that does not answer": {func(s *relaySite) { s.reaches("") }, ExitFailure},
		"no Secret":                          {func(s *relaySite) { s.store(""); s.storeCA(nil) }, ExitOK},
		"a credential that it does not take": {func(s *relaySite) { s.store("rzapi1.another") }, ExitFailure},
		"a Secret without its second key":    {func(s *relaySite) { s.storeCA(nil) }, ExitFailure},
		"a join Secret that it may not touch": {func(s *relaySite) {
			s.pod(2, podState{outcome: outcomeJoin})
			s.api.Fail(1, "get", kubeapi.Secrets, joinSecret, http.StatusForbidden)
		}, ExitFailure},
	} {
		t.Run(name, func(t *testing.T) {
			s := newRelaySite(t, newHome(t))
			s.pod(0, podState{outcome: outcomeServe, relay: "server-a", ready: true})
			s.pod(1, podState{outcome: outcomeJoin, relay: "server-b", joined: true})
			tc.change(s)
			s.job(tc.code)
			s.recorded(want)
		})
	}
}

// TestRelayLostVolume: the relay that was on a volume that is gone is removed
// at the home Region, its pod gets a token, and every other relay stays. Once
// the pod has joined anew, that relay is the one written down.
func TestRelayLostVolume(t *testing.T) {
	s := newRelaySite(t, newHome(t))
	s.runs(0, "server-a")
	s.runs(1, "server-b")
	s.home.joins("server-x", relayName)
	s.home.joins("server-y", "control.apac.shop.example:8091")
	s.job(ExitOK)
	s.home.called()
	uid := s.empties(1)
	c := s.job(ExitOK)
	if got, want := s.home.called(), []string{"GET /api/v1/trust", "GET /api/v1/replicas", "DELETE /api/v1/replicas/server-b", "POST /api/v1/replicas"}; !slices.Equal(got, want) {
		t.Errorf("the REST calls are %q, want %q", got, want)
	}
	if got, want := s.home.relayIDs(), []string{"server-a", "server-x", "server-y"}; !slices.Equal(got, want) {
		t.Errorf("the relays on record are %q, want %q", got, want)
	}
	if rec := s.record(1); rec.Token == "" || rec.PodUID != uid {
		t.Errorf("the pod's record is %+v, want a token for %s", rec, uid)
	}
	for _, want := range []string{"relay removed", `"server_id":"server-b"`} {
		if !strings.Contains(c.stdout.String(), want) {
			t.Errorf("the log lacks %s:\n%s", want, c.stdout)
		}
	}
	s.recorded(map[string]string{"r1-control-0": `{"serverId":"server-a"}`})
	s.pod(1, podState{uid: uid, outcome: outcomeJoin, relay: "server-c", joined: true, since: s.clk.Now()})
	s.home.joins("server-c", relayName)
	s.job(ExitOK)
	if got, want := s.home.called(), []string{"GET /api/v1/trust", "GET /api/v1/replicas"}; !slices.Equal(got, want) {
		t.Errorf("after the join the REST calls are %q, want %q", got, want)
	}
	s.recorded(map[string]string{"r1-control-0": `{"serverId":"server-a"}`, "r1-control-1": `{"serverId":"server-c"}`})
}

// TestRelayLostWhileTheHomeRegionIsAway: a relay that is lost while the home
// Region does not answer is removed once it does, also when its pod has joined
// as another one by then, with a token that the operator gave it.
func TestRelayLostWhileTheHomeRegionIsAway(t *testing.T) {
	s := newRelaySite(t, newHome(t))
	s.runs(0, "server-a")
	s.job(ExitOK)
	s.empties(0)
	s.reaches("")
	s.job(ExitFailure)
	s.recorded(map[string]string{"r1-control-0": `{"lost":["server-a"]}`})
	s.runs(0, "server-b")
	s.job(ExitFailure)
	s.recorded(map[string]string{"r1-control-0": `{"serverId":"server-b","lost":["server-a"]}`})
	s.reaches(s.home.addr)
	s.job(ExitOK)
	if got, want := s.home.relayIDs(), []string{"server-b"}; !slices.Equal(got, want) {
		t.Errorf("the relays on record are %q, want %q", got, want)
	}
	s.recorded(map[string]string{"r1-control-0": `{"serverId":"server-b"}`})
}

// TestRelayStillReports: a relay that reports to the home Region after its pod
// found the volume empty runs somewhere. It stays, and the Job fails and says
// so, but the pod gets its token. Once it is silent it is removed.
func TestRelayStillReports(t *testing.T) {
	s := newRelaySite(t, newHome(t))
	s.runs(0, "server-a")
	s.job(ExitOK)
	uid := s.empties(0)
	s.clk.Advance(time.Second)
	s.home.reports("server-a")
	c := s.job(ExitFailure)
	if !strings.Contains(c.stdout.String(), "relay server-a, which the volume of pod r1-control-0 held before, still reports to the home Region and is not removed") {
		t.Errorf("the log does not say why the Job failed:\n%s", c.stdout)
	}
	if got, want := s.home.relayIDs(), []string{"server-a"}; !slices.Equal(got, want) {
		t.Errorf("the relays on record are %q, want %q", got, want)
	}
	if rec := s.record(0); rec.Token == "" || rec.PodUID != uid {
		t.Errorf("the pod's record is %+v, want a token", rec)
	}
	s.recorded(map[string]string{"r1-control-0": `{"lost":["server-a"]}`})
	s.clk.Advance(aliveWindow)
	s.job(ExitOK)
	if got := s.home.relayIDs(); len(got) != 0 {
		t.Errorf("the relays on record are %q, want none", got)
	}
	s.recorded(map[string]string{})
}

// TestRelayRemovedAlready: a lost relay that the operator removed is forgotten
// without a word, whether the home Region's list lacks it already or only the
// removal finds out.
func TestRelayRemovedAlready(t *testing.T) {
	for name, tc := range map[string]struct {
		gone  func(h *homeRegion)
		calls []string
	}{
		"before the list": {func(h *homeRegion) { h.set(func() { h.relays = nil }) }, []string{"GET /api/v1/trust", "GET /api/v1/replicas", "POST /api/v1/replicas"}},
		"after the list": {
			func(h *homeRegion) { h.refuses("DELETE /api/v1/replicas/server-a", answered{http.StatusNotFound, ""}) },
			[]string{"GET /api/v1/trust", "GET /api/v1/replicas", "DELETE /api/v1/replicas/server-a", "POST /api/v1/replicas"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newRelaySite(t, newHome(t))
			s.runs(0, "server-a")
			s.job(ExitOK)
			s.empties(0)
			s.home.called()
			tc.gone(s.home)
			s.job(ExitOK)
			if got := s.home.called(); !slices.Equal(got, tc.calls) {
				t.Errorf("the REST calls are %q, want %q", got, tc.calls)
			}
			s.recorded(map[string]string{})
			if s.record(0).Token == "" {
				t.Error("the pod got no token")
			}
		})
	}
}

// TestStrangeRelays: a silent relay at the release's address that none of its
// pods is known to have run stays, and the log names it with the call that
// removes it. One that reports, that joined just now, as its server ID tells, or
// that is at another address is not worth a word, nor is one that a pod of the
// release runs, or a replica.
func TestStrangeRelays(t *testing.T) {
	s := newRelaySite(t, newHome(t))
	s.runs(0, "server-a")
	s.home.set(func() {
		s.home.replicas = []member{{ServerID: "server-voter", Address: relayName, Membership: "voter"}}
	})
	stray := s.home.joinsAs("stray", relayName)
	s.home.joinsAs("elsewhere", "control.apac.shop.example:8091")
	other := s.home.joinsAs("other", relayName)
	silent := func() {
		s.home.set(func() { s.home.relays[len(s.home.relays)-1].LastReport = nil })
	}
	silent()
	c := s.job(ExitOK)
	if strings.Contains(c.stdout.String(), "silent") {
		t.Errorf("right after the joins the log is\n%s", c.stdout)
	}
	s.clk.Advance(strangerAge)
	s.home.joinsAs("young", relayName)
	silent()
	s.home.reports(other)
	s.home.called()
	c = s.job(ExitOK)
	if n := strings.Count(c.stdout.String(), "silent relay"); n != 1 {
		t.Errorf("%d relays are named, want one:\n%s", n, c.stdout)
	}
	for _, want := range []string{`"server_id":"` + stray + `"`, `"address":"` + relayName + `"`, "DELETE /api/v1/replicas/SERVER_ID"} {
		if !strings.Contains(c.stdout.String(), want) {
			t.Errorf("the log lacks %s:\n%s", want, c.stdout)
		}
	}
	if got, want := s.home.called(), []string{"GET /api/v1/trust", "GET /api/v1/replicas"}; !slices.Equal(got, want) {
		t.Errorf("the REST calls are %q, want %q", got, want)
	}
	// Its pod may be away for long: what is written down is known.
	s.api.SetPod(kubeapi.Pod{Name: "r1-control-0", UID: "uid-0", Labels: map[string]string{"app.kubernetes.io/component": "control"}})
	if c = s.job(ExitOK); strings.Contains(c.stdout.String(), "server-a") {
		t.Errorf("the relay of a pod that is away is named:\n%s", c.stdout)
	}
}

// TestTwoRelayReleases: two releases of the same names in two Kubernetes
// clusters have one home Region. Each Job removes what its own pod lost and
// nothing of the other's.
func TestTwoRelayReleases(t *testing.T) {
	h := newHome(t)
	one, two := newRelaySite(t, h), newRelaySite(t, h)
	two.clusters = "prod-us"
	one.runs(0, "server-one")
	two.runs(0, "server-two")
	one.job(ExitOK)
	two.job(ExitOK)
	one.empties(0)
	one.job(ExitOK)
	two.job(ExitOK)
	if got, want := h.relayIDs(), []string{"server-two"}; !slices.Equal(got, want) {
		t.Errorf("after the first release's loss the relays are %q, want %q", got, want)
	}
	one.runs(0, "server-one-again")
	two.empties(0)
	one.job(ExitOK)
	two.job(ExitOK)
	if got, want := h.relayIDs(), []string{"server-one-again"}; !slices.Equal(got, want) {
		t.Errorf("after the second release's loss the relays are %q, want %q", got, want)
	}
	for s, want := range map[*relaySite]string{one: "prod-eu", two: "prod-us"} {
		if token, err := readToken(s.record(0).Token); err != nil || !slices.Equal(token.Clusters, []string{want}) {
			t.Errorf("a token names %q, %v; want %q", token.Clusters, err, want)
		}
	}
}

// TestRelayRecordGivesNoRight: what somebody writes into the ConfigMap removes
// no replica of the home Region and no relay that runs, and a text that names
// no server ID is not used.
func TestRelayRecordGivesNoRight(t *testing.T) {
	s := newRelaySite(t, newHome(t))
	now := s.clk.Now()
	s.home.set(func() {
		s.home.replicas = []member{{ServerID: "server-voter", Address: "home-control-0.peers.home.svc:8092", Membership: "voter", LastReport: &now}}
	})
	s.home.joins("server-other", "control.apac.shop.example:8091")
	s.api.SetData(kubeapi.ConfigMaps, volumesName, map[string]string{
		"r1-control-0": `{"lost":["server-voter","../access/users/admin","server-other"]}`, "r1-control-1": "x", "r1-control-2": `{"serverId":"a b"}`,
	})
	c := s.job(ExitFailure)
	if !strings.Contains(c.stdout.String(), "relay server-other, which the volume of pod r1-control-0 held before, still reports") {
		t.Errorf("the log is\n%s", c.stdout)
	}
	if got, want := s.home.called(), []string{"GET /api/v1/trust", "GET /api/v1/replicas"}; !slices.Equal(got, want) {
		t.Errorf("the REST calls are %q, want %q", got, want)
	}
	s.recorded(map[string]string{"r1-control-0": `{"lost":["server-other"]}`})
}

// TestRelaysWithoutTheSecret: without the Secret the Job has nothing to do while
// no pod waits. A pod that waits fails it, and the message names the pod, the
// Secret and its keys. Half a Secret is a mistake in any case.
func TestRelaysWithoutTheSecret(t *testing.T) {
	for name, tc := range map[string]struct {
		token string
		ca    string
		waits bool
		code  int
		want  []string
	}{
		"nothing waits":                    {code: ExitOK},
		"a pod waits":                      {waits: true, code: ExitFailure, want: []string{"pod r1-control-0 waits for a join token", "the Secret " + standing, "the key token", "the key ca.crt"}},
		"no token":                         {ca: "x", code: ExitFailure, want: []string{"the Secret " + standing + " has no key token"}},
		"no authority":                     {token: homeToken, code: ExitFailure, want: []string{"the key ca.crt of the Secret " + standing + " holds no PEM certificate"}},
		"an authority that is none":        {token: homeToken, ca: "x", code: ExitFailure, want: []string{"the key ca.crt of the Secret " + standing + " holds no PEM certificate"}},
		"a token that is no one's":         {token: homeToken + " x", ca: "x", waits: true, code: ExitFailure, want: []string{"holds no single token"}},
		"a token that no header can carry": {token: "x\x01", ca: "x", code: ExitFailure, want: []string{"holds no single token"}},
	} {
		t.Run(name, func(t *testing.T) {
			s := newRelaySite(t, newHome(t))
			s.store(tc.token)
			s.storeCA(nil)
			if tc.ca != "" {
				s.storeCA([]byte(tc.ca))
			}
			if tc.waits {
				s.pod(0, podState{outcome: outcomeJoin})
			}
			c := s.job(tc.code)
			for _, w := range tc.want {
				if !strings.Contains(c.stdout.String(), w) {
					t.Errorf("the log does not say %q:\n%s", w, c.stdout)
				}
			}
			if got := s.home.called(); len(got) != 0 {
				t.Errorf("the REST calls are %q, want none", got)
			}
		})
	}
}

// TestRelaysHomeRegionFails: each way in which the home Region does not give a
// token ends the Job with a text that says what to do, and no pod gets a token.
// The credential reaches neither a server that is not verified nor the target of
// a redirect, and nothing the Job wrote holds it. Once the failure is mended the
// next run gives the pod its token.
func TestRelaysHomeRegionFails(t *testing.T) {
	elsewhere := func(t *testing.T, s *relaySite, calls *[]string) http.Handler {
		target := serveTLS(t, s.home.ca, "elsewhere.shop.example", http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { *calls = append(*calls, r.URL.Path) }))
		s.set(func() { s.listeners["elsewhere.shop.example:443"] = target })
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "https://elsewhere.shop.example"+r.URL.Path, http.StatusTemporaryRedirect) //nolint:gosec // G710: the host is a constant of the test.
		})
	}
	trustOnly, all := []string{"GET /api/v1/trust"}, []string{"GET /api/v1/trust", "GET /api/v1/replicas", "POST /api/v1/replicas"}
	refuse := func(s *relaySite, f answered, calls ...string) {
		for _, c := range calls {
			s.home.refuses(c, f)
		}
	}
	for name, tc := range map[string]struct {
		change func(t *testing.T, s *relaySite, calls *[]string)
		calls  []string
		want   []string
	}{
		"no answer": {func(_ *testing.T, s *relaySite, _ *[]string) { s.reaches("") }, nil, []string{"reading the trust fingerprints", "https://control.shop.example:8090/api/v1/trust", "connection refused"}},
		"a certificate of another authority": {
			func(t *testing.T, s *relaySite, _ *[]string) {
				s.reaches(serveTLS(t, newAuthority(t), homeHost, s.home))
			}, nil, []string{"certificate signed by unknown authority", "the key ca.crt of the Secret " + standing, "control.relay.home.api"},
		},
		"a certificate of another name": {
			func(t *testing.T, s *relaySite, _ *[]string) {
				s.reaches(serveTLS(t, s.home.ca, "console.shop.example", s.home))
			}, nil, []string{"valid for console.shop.example, not control.shop.example", "to name the host of control.relay.home.api"},
		},
		"a certificate that expired": {
			func(t *testing.T, s *relaySite, _ *[]string) {
				s.reaches(serveUntil(t, s.home.ca, homeHost, epoch().Add(-time.Second), s.home))
			}, nil, []string{"certificate has expired"},
		},
		"a redirect": {
			func(t *testing.T, s *relaySite, calls *[]string) {
				s.reaches(serveTLS(t, s.home.ca, homeHost, elsewhere(t, s, calls)))
			}, nil, []string{"answered 307", "no redirect is followed"},
		},
		"401": {func(_ *testing.T, s *relaySite, _ *[]string) { s.store("rzapi1.revoked.a-test-credential") }, trustOnly, []string{"401 RZ-CP-026", "the API token in the Secret " + standing + " expired, was revoked"}},
		"403": {
			func(_ *testing.T, s *relaySite, _ *[]string) {
				refuse(s, answered{http.StatusForbidden, "RZ-CP-007"}, all...)
			}, all,
			[]string{"403 RZ-CP-007", "admin of the whole deployment", "trust.get, replicas.list, replicas.create and replicas.delete", "listing the relays", "minting a join token for pod r1-control-0"},
		},
		"404 for a Cluster": {
			func(_ *testing.T, s *relaySite, _ *[]string) { s.clusters = "prod-eu,prod-mars" }, all,
			[]string{"404 RZ-CP-025: the Cluster prod-mars is not defined", "each Cluster of control.config.relay.clusters has to be defined there"},
		},
		"a release without relays": {func(_ *testing.T, s *relaySite, _ *[]string) { s.home.set(func() { s.home.noRelays = true }) }, all, []string{"admits no relay of these Clusters", "upgrade its replicas first"}},
		"as many relays as it may have": {
			func(_ *testing.T, s *relaySite, _ *[]string) {
				refuse(s, answered{http.StatusConflict, "RZ-CP-025"}, all[2])
			}, all,
			[]string{"minting a join token for pod r1-control-0", "409 RZ-CP-025"},
		},
		"no leader": {
			func(_ *testing.T, s *relaySite, _ *[]string) {
				refuse(s, answered{http.StatusServiceUnavailable, join.CodeNoLeader}, all...)
			}, all,
			[]string{"503 " + join.CodeNoLeader},
		},
		"no trust root yet": {func(_ *testing.T, s *relaySite, _ *[]string) { s.home.set(func() { s.home.pins.TrustRoot = "" }) }, trustOnly, []string{"the deployment has no trust root or server CA yet"}},
	} {
		t.Run(name, func(t *testing.T) {
			s := newRelaySite(t, newHome(t))
			pins := s.home.pins
			s.pod(0, podState{outcome: outcomeJoin})
			var strayed []string
			tc.change(t, s, &strayed)
			c := s.job(ExitFailure)
			for _, w := range tc.want {
				if !strings.Contains(c.stdout.String(), w) {
					t.Errorf("the log does not say %q:\n%s", w, c.stdout)
				}
			}
			if got := s.home.called(); !slices.Equal(got, tc.calls) || len(strayed) != 0 {
				t.Errorf("the REST calls are %q and elsewhere %q, want %q", got, strayed, tc.calls)
			}
			if _, ok := s.api.Data(kubeapi.Secrets, joinSecret); ok {
				t.Errorf("the pod's record is %+v, want none", s.record(0))
			}
			// The failure is mended.
			s.home.set(func() { clear(s.home.fail); s.home.noRelays, s.home.pins = false, pins })
			s.clusters = "prod-eu"
			s.store(homeToken)
			s.reaches(s.home.addr)
			s.job(ExitOK)
			if token, err := readToken(s.record(0).Token); err != nil || token.Role != roleRelay {
				t.Errorf("the pod's token names %+v, %v", token, err)
			}
		})
	}
}

// TestRelaysGoOn: a run that any one request fails ends with a failure and
// leaves what the next minute's run completes: the lost relay removed, the pod
// with a token, and the fingerprints current.
func TestRelaysGoOn(t *testing.T) {
	kubernetes := func(verb, resource, name string) func(*relaySite) {
		return func(s *relaySite) { s.api.Fail(1, verb, resource, name, http.StatusForbidden) }
	}
	home := func(call string) func(*relaySite) {
		return func(s *relaySite) { s.home.refuses(call, answered{http.StatusBadGateway, ""}) }
	}
	for name, fail := range map[string]func(*relaySite){
		"listing the pods":             kubernetes("list", kubeapi.Pods, ""),
		"reading the volumes":          kubernetes("get", kubeapi.ConfigMaps, volumesName),
		"writing the volumes":          kubernetes("update", kubeapi.ConfigMaps, volumesName),
		"reading the join Secret":      kubernetes("get", kubeapi.Secrets, joinSecret),
		"writing the join Secret":      kubernetes("create", kubeapi.Secrets, ""),
		"reading the fingerprints":     kubernetes("get", kubeapi.ConfigMaps, pinsName),
		"writing the fingerprints":     kubernetes("update", kubeapi.ConfigMaps, pinsName),
		"asking for the fingerprints":  home("GET /api/v1/trust"),
		"listing the relays":           home("GET /api/v1/replicas"),
		"removing the lost relay":      home("DELETE /api/v1/replicas/server-a"),
		"minting the join token":       home("POST /api/v1/replicas"),
		"forgetting what it removed":   func(s *relaySite) { s.failForgetting() },
		"a credential that is no good": func(s *relaySite) { s.store("two tokens") },
	} {
		t.Run(name, func(t *testing.T) {
			s := newRelaySite(t, newHome(t))
			s.runs(0, "server-a")
			s.job(ExitOK)
			uid := s.empties(0)
			s.home.set(func() { s.home.pins.TrustRoot = fingerprint([]byte("a new root")) })
			fail(s)
			s.job(ExitFailure)
			s.api.Before(nil)
			s.home.set(func() { clear(s.home.fail) })
			s.store(homeToken)
			s.job(ExitOK)
			if got := s.home.relayIDs(); len(got) != 0 {
				t.Errorf("the relays on record are %q, want none", got)
			}
			s.recorded(map[string]string{})
			if rec := s.record(0); rec.Token == "" || rec.PodUID != uid {
				t.Errorf("the pod's record is %+v, want a token", rec)
			}
			if got := s.data(pinsName); got[pinTrustRoot] != fingerprint([]byte("a new root")) {
				t.Errorf("the fingerprint ConfigMap holds %v", got)
			}
		})
	}
}

// failForgetting has the second write of the ConfigMap of the volumes fail,
// that after a removal.
func (s *relaySite) failForgetting() {
	writes := 0
	s.api.Before(func(r kubeapi.Request) {
		if r.Verb == "update" && r.Name == volumesName {
			if writes++; writes == 1 {
				s.api.Fail(1, "update", kubeapi.ConfigMaps, volumesName, http.StatusForbidden)
			}
		}
	})
}

// TestRelaysRemovalRefused: a removal that the home Region refuses fails the
// Job and is tried again, and does not keep the pod from its token.
func TestRelaysRemovalRefused(t *testing.T) {
	s := newRelaySite(t, newHome(t))
	s.runs(0, "server-a")
	s.job(ExitOK)
	s.empties(0)
	s.home.refuses("DELETE /api/v1/replicas/server-a", answered{http.StatusForbidden, "RZ-CP-007"})
	c := s.job(ExitFailure)
	if !strings.Contains(c.stdout.String(), "pod r1-control-0: removing relay server-a") {
		t.Errorf("the log does not name the relay:\n%s", c.stdout)
	}
	if s.record(0).Token == "" {
		t.Error("the pod got no token")
	}
	s.recorded(map[string]string{"r1-control-0": `{"lost":["server-a"]}`})
}

// TestRelaysConflict: what another writer changed in the ConfigMap between the
// Job's read and its write stays.
func TestRelaysConflict(t *testing.T) {
	s := newRelaySite(t, newHome(t))
	s.api.SetData(kubeapi.ConfigMaps, volumesName, map[string]string{"r1-control-1": `{"serverId":"server-b"}`})
	s.runs(0, "server-a")
	changed := false
	s.api.Before(func(r kubeapi.Request) {
		if r.Verb == "update" && r.Name == volumesName && !changed {
			changed = true
			s.api.SetData(kubeapi.ConfigMaps, volumesName, map[string]string{"r1-control-1": `{"serverId":"server-c"}`})
		}
	})
	s.job(ExitOK)
	s.recorded(map[string]string{"r1-control-0": `{"serverId":"server-a"}`, "r1-control-1": `{"serverId":"server-c"}`})
}

// TestRelayTokensInTheSecret: the Job keeps a token that its pod can join with,
// also one that the operator put there as the REST API answered it or alone,
// and replaces any other.
func TestRelayTokensInTheSecret(t *testing.T) {
	expires := epoch().Add(time.Hour)
	value := func(rec joinRecord) string {
		b, _ := json.Marshal(rec)
		return string(b)
	}
	good := joinToken(90, expires, "prod-us", "prod-eu", "prod-apac")
	for name, tc := range map[string]struct {
		value string
		pod   podState
		keep  bool
	}{
		"the token alone":                         {value: good + "\n", keep: true},
		"the answer of the REST API":              {value: `{"token":"` + good + `","peer":"home-control-0.peers.home.svc:8092","expires":"` + expires.Format(time.RFC3339) + `"}`, keep: true},
		"the Job's own":                           {value: value(joinRecord{Token: good, PodUID: "uid-0", Expires: expires}), keep: true},
		"another pod's":                           {value: value(joinRecord{Token: good, PodUID: "uid-before", Expires: expires})},
		"one that expired":                        {value: joinToken(91, epoch().Add(-expiryMargin), "prod-eu", "prod-us")},
		"one that lacks a Cluster":                {value: joinToken(92, expires, "prod-eu", "prod-apac")},
		"a replica's":                             {value: joinToken(93, expires)},
		"one that the leader refused":             {value: good, pod: podState{restarts: 1, message: `{"error":"x","refused":"` + fingerprint([]byte(good)) + `"}`}},
		"one that a run of the container may use": {value: value(joinRecord{Token: good, PodUID: "uid-0", Expires: expires}), pod: podState{restarts: 1, message: `{"error":"killed"}`}},
		"no token":                                {value: "x"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newRelaySite(t, newHome(t))
			s.clusters = "prod-eu,prod-us"
			tc.pod.outcome = outcomeJoin
			s.pod(0, tc.pod)
			s.api.SetData(kubeapi.Secrets, joinSecret, map[string]string{"r1-control-0": tc.value, "r1-control-1": "another's"})
			s.job(ExitOK)
			data, _ := s.api.Data(kubeapi.Secrets, joinSecret)
			if kept := data["r1-control-0"] == tc.value; kept != tc.keep || kept == (len(s.home.tokens()) == 1) {
				t.Errorf("the token was kept: %v, and %d were minted", kept, len(s.home.tokens()))
			}
			if data["r1-control-1"] != "another's" {
				t.Errorf("another pod's value is %q", data["r1-control-1"])
			}
			if !tc.keep && s.record(0).JoinRestarts != tc.pod.restarts {
				t.Errorf("the record is for run %d of the container, want %d", s.record(0).JoinRestarts, tc.pod.restarts)
			}
		})
	}
}

// TestNote: what the pods' reports make of the records of their volumes.
func TestNote(t *testing.T) {
	holds := func(id string, lost ...string) volumeRecord { return volumeRecord{ServerID: id, Lost: lost} }
	runs := func(ordinal int, id string) replicaPod {
		return replicaPod{Pod: kube.Pod{Name: fmt.Sprintf("c-%d", ordinal)}, report: volumeReport{Outcome: outcomeServe}, relay: id}
	}
	empty := func(ordinal int) replicaPod {
		return replicaPod{Pod: kube.Pod{Name: fmt.Sprintf("c-%d", ordinal)}, report: volumeReport{Outcome: outcomeJoin}}
	}
	away := replicaPod{Pod: kube.Pod{Name: "c-0"}}
	going := empty(0)
	going.Deleting = true
	silent := empty(0)
	silent.join.Done = true
	many := make([]string, maxLost)
	for i := range many {
		many[i] = fmt.Sprintf("s%d", i)
	}
	for name, tc := range map[string]struct {
		before map[string]volumeRecord
		pods   []replicaPod
		want   map[string]volumeRecord
	}{
		"a relay that joined":                          {nil, []replicaPod{runs(0, "a")}, map[string]volumeRecord{"c-0": holds("a")}},
		"the same relay":                               {map[string]volumeRecord{"c-0": holds("a", "z")}, []replicaPod{runs(0, "a")}, map[string]volumeRecord{"c-0": holds("a", "z")}},
		"an empty volume":                              {map[string]volumeRecord{"c-0": holds("a", "z")}, []replicaPod{empty(0)}, map[string]volumeRecord{"c-0": holds("", "z", "a")}},
		"another relay on the volume":                  {map[string]volumeRecord{"c-0": holds("a")}, []replicaPod{runs(0, "b")}, map[string]volumeRecord{"c-0": holds("b", "a")}},
		"a pod that has reported nothing":              {map[string]volumeRecord{"c-0": holds("a")}, []replicaPod{away}, map[string]volumeRecord{"c-0": holds("a")}},
		"a pod that is being deleted":                  {map[string]volumeRecord{"c-0": holds("a")}, []replicaPod{going}, map[string]volumeRecord{"c-0": holds("a")}},
		"a pod whose join reported nothing":            {map[string]volumeRecord{"c-0": holds("a")}, []replicaPod{silent}, map[string]volumeRecord{"c-0": holds("a")}},
		"no pod":                                       {map[string]volumeRecord{"c-0": holds("a")}, nil, map[string]volumeRecord{"c-0": holds("a")}},
		"two pods that swapped their volumes":          {map[string]volumeRecord{"c-0": holds("a"), "c-1": holds("b")}, []replicaPod{runs(0, "b"), runs(1, "a")}, map[string]volumeRecord{"c-0": holds("b"), "c-1": holds("a")}},
		"a lost relay whose volume is back":            {map[string]volumeRecord{"c-0": holds("b", "a")}, []replicaPod{runs(0, "a")}, map[string]volumeRecord{"c-0": holds("a", "b")}},
		"a lost relay beside more than are kept of it": {map[string]volumeRecord{"c-0": holds("a", many...)}, []replicaPod{empty(0)}, map[string]volumeRecord{"c-0": holds("", append(slices.Clone(many[1:]), "a")...)}},
	} {
		got := maps.Clone(tc.before)
		if got == nil {
			got = map[string]volumeRecord{}
		}
		for k, v := range got {
			v.Lost = slices.Clone(v.Lost)
			got[k] = v
		}
		note(got, tc.pods)
		if !maps.EqualFunc(got, tc.want, func(a, b volumeRecord) bool { return a.ServerID == b.ServerID && slices.Equal(a.Lost, b.Lost) }) {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}
}

// TestHomeAddress: the address of a REST API is https:// and a host, with or
// without a port. What is refused is not repeated, for it may hold a password.
func TestHomeAddress(t *testing.T) {
	for in, want := range map[string]string{
		"https://control.shop.example":       "https://control.shop.example",
		"https://control.shop.example:8090":  "https://control.shop.example:8090",
		"https://control.shop.example:8090/": "https://control.shop.example:8090",
		"https://[2001:db8::1]:8090":         "https://[2001:db8::1]:8090",
	} {
		if got, err := homeAddress(in); err != nil || got != want {
			t.Errorf("homeAddress(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{
		"", "control.shop.example:8090", "http://control.shop.example:8090", "https://", "https://:8090", "https://control.shop.example/api",
		"https://control.shop.example:8090?x=hunter2", "https://control.shop.example#hunter2", "https://ops:hunter2@control.shop.example", "https://control.shop.example:hunter2",
	} {
		if got, err := homeAddress(in); err == nil || strings.Contains(err.Error(), "hunter2") {
			t.Errorf("homeAddress(%q) = %q, %v; want an error that does not repeat it", in, got, err)
		}
	}
}

// TestCredentialIsRedacted: a server's text and a transport's error lose the
// credential, and any other error stays what it is.
func TestCredentialIsRedacted(t *testing.T) {
	err := withoutCredential(fmt.Errorf("malformed header %q", "Bearer "+homeToken), homeToken)
	if strings.Contains(err.Error(), homeToken) || !strings.Contains(err.Error(), "malformed header") {
		t.Errorf("the error is %q", err)
	}
	other := &net.OpError{Op: "dial", Err: os.ErrDeadlineExceeded}
	if got := withoutCredential(other, homeToken); got != error(other) { //nolint:errorlint // the very same value has to come back.
		t.Errorf("another error became %v", got)
	}
}
