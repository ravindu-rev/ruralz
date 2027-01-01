// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package chart

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/capin"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/control/join"
	"github.com/ravindu-rev/ruralz/internal/kube"
	"github.com/ravindu-rev/ruralz/internal/testkit/kubeapi"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
)

// Names of the tests' release.
const (
	statefulSet = "r1-control"
	peersHost   = "r1-control-peers.edge.svc"
	joinSecret  = "r1-control-join"
	pinsName    = "r1-enrollment-pins"
	markerName  = "r1-control-installed"
	standing    = "r1-control-replacement"
	restKey     = "rzboot1.a-test-credential"
)

// answered is a failure the fake Ruralz Control answers.
type answered struct {
	status int
	code   string
}

// site is an install: the Kubernetes API, the ruralz-control replicas with
// their 8090 listeners and the deployment behind them.
type site struct {
	t   *testing.T
	clk *clocktest.Fake
	api *kubeapi.Server
	ca  *pki.CA
	dir string
	env environment

	// postgres has the Control Store in PostgreSQL: the Jobs get no
	// --join-secret and no right to one.
	postgres bool

	mu         sync.Mutex
	listeners  map[string]string
	credential string
	trustRoot  string
	serverCA   string
	members    []member
	minted     []string
	calls      []string
	seen       []string
	fail       map[string]answered
}

// jobRules are the grants the chart gives both Jobs, those on the join Secret
// only where replicas join.
func jobRules(postgres bool) []kubeapi.Rule {
	rules := []kubeapi.Rule{
		{Resource: kubeapi.Pods, Verbs: []string{"list"}},
		{Resource: kubeapi.ConfigMaps, Verbs: []string{"get", "update"}, Names: []string{pinsName, markerName}},
		{Resource: kubeapi.ConfigMaps, Verbs: []string{"create"}},
	}
	if postgres {
		return rules
	}
	return append(rules,
		kubeapi.Rule{Resource: kubeapi.Secrets, Verbs: []string{"get", "update"}, Names: []string{joinSecret}},
		kubeapi.Rule{Resource: kubeapi.Secrets, Verbs: []string{"create"}},
	)
}

// newSite returns an install without a pod.
func newSite(t *testing.T) *site {
	t.Helper()
	return newSiteOn(t, false)
}

// newSiteOn is newSite for an install whose Control Store is in PostgreSQL, or
// not.
func newSiteOn(t *testing.T, postgres bool) *site {
	t.Helper()
	s := newSiteWith(t, clocktest.New(epoch()), jobRules(postgres))
	s.postgres = postgres
	return s
}

// newSiteWith is newSite for Jobs of the rights rules, on the clock clk.
func newSiteWith(t *testing.T, clk *clocktest.Fake, rules []kubeapi.Rule) *site {
	t.Helper()
	api, err := kubeapi.New(kubeapi.Options{Namespace: "edge"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(api.Close)
	ca, err := pki.NewCA(pki.CAOptions{NotBefore: epoch().Add(-time.Hour), NotAfter: epoch().AddDate(1, 0, 0)})
	if err != nil {
		t.Fatal(err)
	}
	s := &site{
		t: t, clk: clk, api: api, ca: ca, dir: t.TempDir(), listeners: map[string]string{},
		credential: restKey, trustRoot: fingerprint([]byte("the trust root")), serverCA: capin.Fingerprint(ca.Cert.Raw),
		fail: map[string]answered{},
	}
	account := filepath.Join(s.dir, "account")
	if err := api.Account("job", rules...).WriteFiles(account); err != nil {
		t.Fatal(err)
	}
	s.store(restKey)
	vars := api.Env()
	s.env = environment{
		getenv: func(string) string { return "" }, clock: s.clk, dial: s.dial,
		kube: kube.Options{ServiceAccountDir: account, QPS: -1, LookupEnv: func(n string) (string, bool) { v, ok := vars[n]; return v, ok }},
	}
	return s
}

// store writes the credential the Jobs mount; "" removes it.
func (s *site) store(text string) {
	s.t.Helper()
	path := filepath.Join(s.dir, "credential")
	if text == "" {
		_ = os.Remove(path)
		return
	}
	if err := os.WriteFile(path, []byte(text+"\n"), 0o600); err != nil {
		s.t.Fatal(err)
	}
}

// args returns a Job's command line.
func (s *site) args(command string, more ...string) []string {
	args := []string{
		command, "--statefulset", statefulSet, "--selector", "app.kubernetes.io/component=control", "--labels", "app.kubernetes.io/instance=r1",
		"--pins", pinsName, "--marker", markerName, "--credential", filepath.Join(s.dir, "credential"), "--replacement-secret", standing,
	}
	if !s.postgres {
		args = append(args, "--join-secret", joinSecret)
	}
	return append(args, more...)
}

func (s *site) bootstrap(replicas int) *command {
	return start(s.t, s.env, s.args("bootstrap", "--replicas", fmt.Sprint(replicas))...)
}

func (s *site) replace() *command {
	return start(s.t, s.env, s.args("replace", "--peers", peersHost)...)
}

// dial reaches the listener of a pod's address.
func (s *site) dial(ctx context.Context, network, address string) (net.Conn, error) {
	s.mu.Lock()
	to := s.listeners[address]
	s.mu.Unlock()
	if to == "" {
		return nil, refusedDial()
	}
	return (&net.Dialer{}).DialContext(ctx, network, to)
}

// ip returns the address of the pod of an ordinal.
func ip(ordinal int) string { return fmt.Sprintf("10.0.0.%d", ordinal+1) }

// address returns the 8092 address the pod of an ordinal advertises.
func address(ordinal int) string {
	return fmt.Sprintf("%s-%d.%s:8092", statefulSet, ordinal, peersHost)
}

// serve starts the REST API of the pod of an ordinal under a certificate
// of ca, and returns its key's fingerprint.
func (s *site) serve(ordinal int, ca *pki.CA) string {
	s.t.Helper()
	leaf, err := ca.Issue(pki.LeafOptions{Server: true, CommonName: "control", NotBefore: epoch().Add(-time.Hour), NotAfter: epoch().AddDate(0, 1, 0)})
	if err != nil {
		s.t.Fatal(err)
	}
	cert, err := tls.X509KeyPair(append(bytes.Clone(leaf.CertPEM), ca.CertPEM...), leaf.KeyPEM)
	if err != nil {
		s.t.Fatal(err)
	}
	ln, err := (&net.ListenConfig{}).Listen(s.t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		s.t.Fatal(err)
	}
	srv := &http.Server{
		Handler:           http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { s.answer(w, r, ordinal) }),
		ReadHeaderTimeout: 10 * time.Second,
		TLSConfig:         &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13},
	}
	done := make(chan struct{})
	go func() { defer close(done); _ = srv.ServeTLS(ln, "", "") }()
	s.t.Cleanup(func() { _ = srv.Close(); <-done })
	s.mu.Lock()
	defer s.mu.Unlock()
	s.listeners[net.JoinHostPort(ip(ordinal), "8090")] = ln.Addr().String()
	return fingerprint(leaf.Cert.RawSubjectPublicKeyInfo)
}

// answer is the REST API.
func (s *site) answer(w http.ResponseWriter, r *http.Request, ordinal int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	call := r.Method + " " + r.URL.Path
	s.calls = append(s.calls, call)
	s.seen = append(s.seen, fmt.Sprintf("%d %s", ordinal, r.Header.Get("Authorization")))
	reply := func(status int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if v != nil {
			_ = json.NewEncoder(w).Encode(v)
		}
	}
	f, failing := s.fail[call]
	if !failing {
		f, failing = s.fail[fmt.Sprintf("%d %s", ordinal, call)]
	}
	id, one := strings.CutPrefix(r.URL.Path, "/api/v1/replicas/")
	switch {
	case s.credential == "" || r.Header.Get("Authorization") != "Bearer "+s.credential:
		reply(http.StatusUnauthorized, map[string]any{"status": 401, "code": "RZ-CP-026"})
	case failing:
		reply(f.status, map[string]any{"status": f.status, "code": f.code, "detail": "a test failure"})
	case call == "GET /api/v1/trust":
		reply(http.StatusOK, map[string]any{"trustRootFingerprint": s.trustRoot, "serverCaFingerprint": s.serverCA, "storeEpoch": 1})
	case call == "GET /api/v1/replicas":
		reply(http.StatusOK, map[string]any{"replicas": s.members})
	case call == "POST /api/v1/replicas" && s.postgres:
		reply(http.StatusForbidden, map[string]any{"status": 403, "code": join.CodeRefused})
	case call == "POST /api/v1/replicas":
		tok := join.Token{ID: fmt.Sprintf("t%d", len(s.minted)+1), Secret: make([]byte, 32), Peer: address(0), PeerCA: s.serverCA, Expires: s.clk.Now().Add(join.TokenLifetime)}
		s.minted = append(s.minted, tok.String())
		reply(http.StatusCreated, map[string]any{"token": tok.String(), "peer": tok.Peer, "expires": tok.Expires})
	case one && r.Method == http.MethodDelete:
		n := len(s.members)
		if s.members = slices.DeleteFunc(s.members, func(m member) bool { return m.ServerID == id }); len(s.members) == n {
			reply(http.StatusNotFound, map[string]any{"status": 404})
			return
		}
		reply(http.StatusNoContent, nil)
	default:
		reply(http.StatusNotFound, map[string]any{"status": 404})
	}
}

// set changes the deployment under the lock its server takes.
func (s *site) set(change func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	change()
}

// called returns the calls the REST API got so far and forgets them.
func (s *site) called() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.calls
	s.calls = nil
	return out
}

// lastMinted returns the newest join token.
func (s *site) lastMinted() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.minted) == 0 {
		return ""
	}
	return s.minted[len(s.minted)-1]
}

// podState is how far the pod of an ordinal is.
type podState struct {
	uid     string
	outcome string
	key     string
	// relay is the server ID that the pod of a relay reports: volume where the
	// outcome is serve, join once it joined.
	relay string
	// joined reports that the join container completed.
	joined bool
	// restarts is the join container's restart count, message its last
	// run's termination message.
	restarts int
	message  string
	ready    bool
	deleting bool
	noIP     bool
	// since is when volume ended; epoch when zero.
	since time.Time
}

// pod sets the pod of an ordinal.
func (s *site) pod(ordinal int, st podState) {
	p := kubeapi.Pod{
		Name: fmt.Sprintf("%s-%d", statefulSet, ordinal), UID: st.uid, IP: ip(ordinal), Ready: st.ready, Deleting: st.deleting,
		Labels: map[string]string{"app.kubernetes.io/component": "control"},
	}
	if p.UID == "" {
		p.UID = fmt.Sprintf("uid-%d", ordinal)
	}
	if st.noIP {
		p.IP = ""
	}
	volume := kubeapi.Container{Name: containerVolume, Running: true}
	joining := kubeapi.Container{Name: containerJoin}
	if st.outcome != "" {
		if st.since.IsZero() {
			st.since = epoch()
		}
		rep, done := volumeReport{Outcome: st.outcome, APIKey: st.key}, ""
		if st.outcome == outcomeServe {
			rep.ServerID = st.relay
		} else if st.relay != "" {
			done = `{"serverId":"` + st.relay + `"}`
		}
		b, _ := json.Marshal(rep) //nolint:gosec // G117: a made-up key.
		volume = kubeapi.Container{Name: containerVolume, Ended: &kubeapi.Ended{Message: string(b), At: st.since}}
		joining = kubeapi.Container{Name: containerJoin, Restarts: st.restarts, Running: true}
		if st.restarts > 0 || st.message != "" {
			joining.Last = &kubeapi.Ended{Code: 1, Message: st.message}
			joining.Running = st.restarts > 0
		}
		if st.joined || st.outcome == outcomeServe {
			joining.Running, joining.Ended = false, &kubeapi.Ended{Message: done}
		}
	}
	p.Init = []kubeapi.Container{volume, joining}
	s.api.SetPod(p)
}

// running sets the pod of an ordinal to a replica that serves its REST API
// and starts that.
func (s *site) running(ordinal int, outcome string) {
	s.pod(ordinal, podState{outcome: outcome, key: s.serve(ordinal, s.ca), joined: true, ready: true})
}

// record returns the join Secret's value for the pod of an ordinal.
func (s *site) record(ordinal int) joinRecord {
	s.t.Helper()
	data, _ := s.api.Data(kubeapi.Secrets, joinSecret)
	var rec joinRecord
	if v := data[fmt.Sprintf("%s-%d", statefulSet, ordinal)]; v != "" {
		if err := json.Unmarshal([]byte(v), &rec); err != nil {
			s.t.Fatal(err)
		}
	}
	return rec
}

// give sets the join Secret's value for the pod of an ordinal, keeping the
// others'.
func (s *site) give(ordinal int, rec joinRecord) {
	s.t.Helper()
	b, err := json.Marshal(rec)
	if err != nil {
		s.t.Fatal(err)
	}
	data, _ := s.api.Data(kubeapi.Secrets, joinSecret)
	if data == nil {
		data = map[string]string{}
	}
	data[fmt.Sprintf("%s-%d", statefulSet, ordinal)] = string(b)
	s.api.SetData(kubeapi.Secrets, joinSecret, data)
}

// installed writes the marker and the fingerprints of a complete install.
func (s *site) installed() {
	s.api.SetData(kubeapi.ConfigMaps, markerName, map[string]string{markerInstalled: "2027-01-01T00:00:00Z", markerJoined: "true"})
	s.api.SetData(kubeapi.ConfigMaps, pinsName, map[string]string{pinServerCA: s.serverCA, pinTrustRoot: s.trustRoot})
}

// writes returns the Jobs' writes to the Kubernetes API, in order.
func (s *site) writes() []string {
	var out []string
	for _, r := range s.api.Requests() {
		if r.Verb == "create" || r.Verb == "update" {
			out = append(out, fmt.Sprintf("%s %s %d", r.Verb, r.Name, r.Status))
		}
	}
	return out
}

// TestJudge: what the value of a waiting pod in the join Secret calls for.
func TestJudge(t *testing.T) {
	const token = "rzjoin1.x"
	value := func(rec joinRecord) string {
		b, _ := json.Marshal(rec)
		return string(b)
	}
	now := epoch()
	for name, tc := range map[string]struct {
		value   string
		uid     string
		run     int
		refused string
		want    verdict
	}{
		"no token":                       {want: verdictReplace},
		"a malformed value":              {value: "x", want: verdictReplace},
		"a value without a token":        {value: "{}", want: verdictReplace},
		"a usable token":                 {value: value(joinRecord{Token: token, PodUID: "u", Expires: now.Add(time.Hour)}), uid: "u", want: verdictKeep},
		"minted before the pod existed":  {value: value(joinRecord{Token: token, Expires: now.Add(time.Hour)}), uid: "u", want: verdictKeep},
		"minted for another pod":         {value: value(joinRecord{Token: token, PodUID: "before", Expires: now.Add(time.Hour)}), uid: "u", want: verdictReplace},
		"expired just now":               {value: value(joinRecord{Token: token, PodUID: "u", Expires: now.Add(-expiryMargin + time.Second)}), uid: "u", want: verdictKeep},
		"expired for a minute":           {value: value(joinRecord{Token: token, PodUID: "u", Expires: now.Add(-expiryMargin)}), uid: "u", want: verdictReplace},
		"refused":                        {value: value(joinRecord{Token: token, PodUID: "u", Expires: now.Add(time.Hour)}), uid: "u", refused: fingerprint([]byte(token)), want: verdictReplace},
		"refused, and started again":     {value: value(joinRecord{Token: token, PodUID: "u", Expires: now.Add(time.Hour)}), uid: "u", run: 1, refused: fingerprint([]byte(token)), want: verdictReplace},
		"another one refused before":     {value: value(joinRecord{Token: token, PodUID: "u", JoinRestarts: 1, Expires: now.Add(time.Hour)}), uid: "u", run: 1, refused: "sha256:x", want: verdictKeep},
		"minted for an ended run":        {value: value(joinRecord{Token: token, PodUID: "u", Expires: now.Add(time.Hour)}), uid: "u", run: 1, want: verdictRenew},
		"an ended run and another pod's": {value: value(joinRecord{Token: token, PodUID: "before", Expires: now.Add(time.Hour)}), uid: "u", run: 1, want: verdictReplace},
	} {
		pod := replicaPod{Pod: kube.Pod{UID: tc.uid}, join: kube.InitContainer{Run: tc.run}, refused: tc.refused}
		if got := judge(tc.value, pod, now); got != tc.want {
			t.Errorf("%s: judge = %d, want %d", name, got, tc.want)
		}
	}
}

// TestTrustAtFirstContact: a Job sends its credential only to a server
// whose certificate carries the key the pod reported, or that a pinned
// server CA signed.
func TestTrustAtFirstContact(t *testing.T) {
	other, err := pki.NewCA(pki.CAOptions{NotBefore: epoch().Add(-time.Hour), NotAfter: epoch().AddDate(1, 0, 0)})
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		// server signs the certificate served; report is the key the pod
		// reports, "served" for the one served; pin is the pinned CA.
		server func(s *site) *pki.CA
		report string
		pin    func(s *site) string
		want   bool
	}{
		"the reported key before any pin":         {report: "served", want: true},
		"the reported key beside another CA":      {server: func(*site) *pki.CA { return other }, report: "served", pin: func(s *site) string { return s.serverCA }, want: true},
		"another key before any pin":              {report: fingerprint([]byte("another"))},
		"another key under the pinned CA":         {report: fingerprint([]byte("another")), pin: func(s *site) string { return s.serverCA }, want: true},
		"no reported key under the pinned CA":     {pin: func(s *site) string { return s.serverCA }, want: true},
		"another key under another CA":            {server: func(*site) *pki.CA { return other }, report: fingerprint([]byte("another")), pin: func(s *site) string { return s.serverCA }},
		"no reported key and no pin":              {},
		"another key under a replaced pinned pin": {report: fingerprint([]byte("another")), pin: func(*site) string { return fingerprint([]byte("a CA of before")) }},
	} {
		t.Run(name, func(t *testing.T) {
			s := newSite(t)
			ca := s.ca
			if tc.server != nil {
				ca = tc.server(s)
			}
			key := s.serve(0, ca)
			pod := replicaPod{Pod: kube.Pod{Name: "r1-control-0", IP: ip(0)}, report: volumeReport{Outcome: outcomeServe, APIKey: tc.report}}
			if tc.report == "served" {
				pod.report.APIKey = key
			}
			a := &restAPI{p: &program{environment: s.env}, credential: restKey, pods: []replicaPod{pod}}
			if tc.pin != nil {
				a.serverCA = tc.pin(s)
			}
			got, err := a.trust(t.Context())
			if (err == nil) != tc.want {
				t.Errorf("trust = %+v, %v; want an answer: %v", got, err, tc.want)
			}
			if err == nil && (got.ServerCA != s.serverCA || got.TrustRoot != s.trustRoot) {
				t.Errorf("trust = %+v", got)
			}
			if sent := s.called(); (len(sent) > 0) != tc.want {
				t.Errorf("the server got %q; want a request: %v", sent, tc.want)
			}
		})
	}
}

// TestCallAsksTheNextReplica: a replica that cannot be reached, has no
// address or no leader to forward to is passed over; any other answer is
// final.
func TestCallAsksTheNextReplica(t *testing.T) {
	s := newSite(t)
	pods := make([]replicaPod, 5)
	for i := range pods {
		pods[i] = replicaPod{Pod: kube.Pod{Name: fmt.Sprintf("r1-control-%d", i), IP: ip(i)}, report: volumeReport{Outcome: outcomeServe, APIKey: "sha256:none"}}
	}
	pods[0].IP = ""         // not scheduled
	pods[1].Deleting = true // about to stop
	pods[1].report.APIKey = s.serve(1, s.ca)
	pods[3].report.APIKey = s.serve(3, s.ca)
	pods[4].report.APIKey = s.serve(4, s.ca)
	s.fail["3 GET /api/v1/trust"] = answered{http.StatusServiceUnavailable, "RZ-CP-004"}
	a := &restAPI{p: &program{environment: s.env}, credential: restKey, pods: pods}
	if _, err := a.trust(t.Context()); err != nil {
		t.Fatal(err)
	}
	if want := []string{"3 Bearer " + restKey, "4 Bearer " + restKey}; !slices.Equal(s.seen, want) {
		t.Errorf("the replicas asked = %q, want %q", s.seen, want)
	}
	s.set(func() { s.fail["3 GET /api/v1/trust"] = answered{http.StatusForbidden, "RZ-CP-007"}; s.seen = nil })
	if _, err := a.trust(t.Context()); !hasStatus(err, http.StatusForbidden) || !strings.Contains(err.Error(), "403 RZ-CP-007: a test failure") {
		t.Errorf("a refusal = %v, want the answer itself", err)
	}
	if len(s.seen) != 1 {
		t.Errorf("a refusal was asked again: %q", s.seen)
	}
	s.set(func() { s.fail["GET /api/v1/trust"] = answered{http.StatusServiceUnavailable, "RZ-CP-004"} })
	if _, err := a.trust(t.Context()); err == nil || !strings.Contains(err.Error(), "pod r1-control-2:") || !strings.Contains(err.Error(), "pod r1-control-4:") {
		t.Errorf("without a leader = %v, want each replica's failure", err)
	}
	if _, err := (&restAPI{p: a.p, credential: restKey, pods: pods[:1]}).trust(t.Context()); err == nil || !strings.Contains(err.Error(), errNoReplica.Error()) {
		t.Errorf("without a replica = %v", err)
	}
}

// TestLateAnswerIsNoAnswer: an answer that comes once its call has ended, as
// the empty 200 of a server that saw its client leave, is none.
func TestLateAnswerIsNoAnswer(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	if b, err := readAnswer(ctx, strings.NewReader("{}")); err != nil || string(b) != "{}" {
		t.Errorf("an answer in time = %q, %v", b, err)
	}
	cancel()
	if b, err := readAnswer(ctx, http.NoBody); !errors.Is(err, context.Canceled) {
		t.Errorf("an answer after the end of its call = %q, %v, want %v", b, err, context.Canceled)
	}
}

// TestCallLimits: an answer that is too large, no JSON, no fingerprint or
// a redirect is no answer.
func TestCallLimits(t *testing.T) {
	for name, tc := range map[string]struct {
		handler http.HandlerFunc
		want    string
	}{
		"too large": {func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(make([]byte, maxAnswer+1)) }, "is over"},
		"no JSON":   {func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("x")) }, "the answer to GET /api/v1/trust"},
		"no pins": {func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"serverCaFingerprint":"sha256:x"}`))
		}, "no trust root or server CA yet"},
		"a redirect": {func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/elsewhere", http.StatusFound) }, "answered 302"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newSite(t)
			key := s.serve(0, s.ca)
			var paths []string
			front := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				s.set(func() { paths = append(paths, r.URL.Path) })
				tc.handler(w, r)
			})}
			leaf, err := s.ca.Issue(pki.LeafOptions{Server: true, NotBefore: epoch().Add(-time.Hour), NotAfter: epoch().Add(time.Hour)})
			if err != nil {
				t.Fatal(err)
			}
			cert, err := tls.X509KeyPair(append(bytes.Clone(leaf.CertPEM), s.ca.CertPEM...), leaf.KeyPEM)
			if err != nil {
				t.Fatal(err)
			}
			ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13})
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan struct{})
			go func() { defer close(done); _ = front.Serve(ln) }()
			t.Cleanup(func() { _ = front.Close(); <-done })
			s.set(func() { s.listeners[net.JoinHostPort(ip(0), "8090")] = ln.Addr().String() })
			a := &restAPI{p: &program{environment: s.env}, credential: restKey, serverCA: s.serverCA, pods: []replicaPod{{Pod: kube.Pod{Name: "p", IP: ip(0)}, report: volumeReport{APIKey: key}}}}
			if _, err := a.trust(t.Context()); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("trust = %v, want %q", err, tc.want)
			}
			if !slices.Equal(paths, []string{"/api/v1/trust"}) {
				t.Errorf("requests %q, want the one call", paths)
			}
		})
	}
}

// TestCredentialFile: the credential is one token, read anew for each use.
func TestCredentialFile(t *testing.T) {
	s := newSite(t)
	j := &job{o: jobOptions{credential: filepath.Join(s.dir, "credential")}}
	if got, err := j.credential(); err != nil || got != restKey {
		t.Errorf("credential = %q, %v", got, err)
	}
	s.store("")
	if got, err := j.credential(); err != nil || got != "" {
		t.Errorf("an absent credential = %q, %v; want none and no error", got, err)
	}
	for name, text := range map[string]string{"two tokens": "a b", "two lines": "a\nb", "a control character": "a\x01", "too long": strings.Repeat("a", maxCredential+1)} {
		s.store(text)
		if got, err := j.credential(); err == nil || strings.Contains(err.Error(), text) {
			t.Errorf("%s: credential = %q, %v; want an error that does not hold it", name, got, err)
		}
	}
	j.o.credential = s.dir
	if _, err := j.credential(); err == nil {
		t.Error("a directory passed for a credential")
	}
}

// TestProblemError prints what the REST API answered with its code once.
func TestProblemError(t *testing.T) {
	for want, e := range map[string]*problemError{
		"Ruralz Control answered 502":                                 {status: http.StatusBadGateway},
		"Ruralz Control answered 503 RZ-CP-004":                       {status: http.StatusServiceUnavailable, code: join.CodeNoLeader},
		"Ruralz Control answered 503 RZ-CP-004: no leader":            {status: http.StatusServiceUnavailable, code: join.CodeNoLeader, detail: "no leader"},
		"Ruralz Control answered 503: RZ-CP-004: dial the leader":     {status: http.StatusServiceUnavailable, code: join.CodeNoLeader, detail: "RZ-CP-004: dial the leader"},
		"Ruralz Control answered 500: a failure that carries no code": {status: http.StatusInternalServerError, detail: "a failure that carries no code"},
	} {
		if got := e.Error(); got != want {
			t.Errorf("Error() = %q, want %q", got, want)
		}
	}
}
