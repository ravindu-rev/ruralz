// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration && linux

package chart

import (
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"

	"github.com/ravindu-rev/ruralz/internal/capin"
	"github.com/ravindu-rev/ruralz/internal/control/join"
	"github.com/ravindu-rev/ruralz/internal/control/replicadir"
	"github.com/ravindu-rev/ruralz/internal/testkit/binaries"
	"github.com/ravindu-rev/ruralz/internal/testkit/kubeapi"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
)

const (
	// homeHost is the name by which the values file relay.yaml reaches Ruralz
	// Control of the home Region.
	homeHost = "control.shop.example"
	// homeToken is the API token that it takes.
	homeToken = "rzapi1.regional.a-test-credential"
)

// homeRegion stands in for Ruralz Control of the home Region as the replacement
// Job of a release of relays calls it: it serves the REST API with the relays
// that it has on record.
type homeRegion struct {
	t *testing.T
	// authority is the certificate authority of its REST API, PEM.
	authority string
	// pins are the fingerprints that it reports.
	pins map[string]string

	mu     sync.Mutex
	relays []member
	// calls are the requests so far, and minted the join tokens.
	calls, minted []string
}

// newHomeRegion starts the home Region without a relay, at the address that the
// cluster's DNS then has for homeHost.
func newHomeRegion(t *testing.T, k *kubelet) *homeRegion {
	t.Helper()
	ca, err := pki.NewCA(pki.CAOptions{})
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := ca.Server(homeHost)
	if err != nil {
		t.Fatal(err)
	}
	conf, err := leaf.ServerTLS(nil)
	if err != nil {
		t.Fatal(err)
	}
	h := &homeRegion{t: t, authority: string(ca.CertPEM), pins: map[string]string{
		"trustRootFingerprint": capin.Fingerprint([]byte("the trust root")), "serverCaFingerprint": capin.Fingerprint([]byte("the server CA")),
	}}
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", net.JoinHostPort(bridgeAddr, "8090"))
	if err != nil {
		t.Fatal(err)
	}
	api := &http.Server{Handler: h, ReadHeaderTimeout: limit}
	k.busy.Go(func() { _ = api.Serve(tls.NewListener(ln, conf)) })
	t.Cleanup(func() { _ = api.Close() })
	k.host(homeHost)
	return h
}

// joins puts a relay on record that reported last at the time last.
func (h *homeRegion) joins(id string, last time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.relays = append(h.relays, member{ServerID: id, Address: relaysAddress, Membership: "relay", LastReport: &last})
}

// called returns the calls of the REST API since the last time, and the IDs of
// the relays on record.
func (h *homeRegion) called() (calls, relays []string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	calls, h.calls = h.calls, nil
	for _, r := range h.relays {
		relays = append(relays, r.ServerID)
	}
	return calls, relays
}

// mint returns the next join token for relays of clusters, as a leader makes it.
func (h *homeRegion) mint(clusters []string) string {
	b, err := json.Marshal(map[string]any{
		"id": fmt.Sprintf("t%d", len(h.minted)+1), "secret": make([]byte, 32), "peer": "home-control-0.home-control-peers.home.svc:8092",
		"peerCa": capin.Fingerprint([]byte("the peer CA")), "expires": time.Now().Add(join.TokenLifetime), "role": "relay", "clusters": clusters,
	})
	if err != nil {
		h.t.Error(err)
	}
	h.minted = append(h.minted, join.TokenPrefix+base64.RawURLEncoding.EncodeToString(b))
	return h.minted[len(h.minted)-1]
}

// ServeHTTP is the REST API.
func (h *homeRegion) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	defer h.mu.Unlock()
	reply := func(status int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	}
	call := r.Method + " " + r.URL.Path
	h.calls = append(h.calls, call)
	id, one := strings.CutPrefix(r.URL.Path, "/api/v1/replicas/")
	switch {
	case r.Header.Get("Authorization") != "Bearer "+homeToken:
		reply(http.StatusUnauthorized, map[string]any{"status": http.StatusUnauthorized})
	case call == "GET /api/v1/trust":
		reply(http.StatusOK, h.pins)
	case call == "GET /api/v1/replicas":
		now := time.Now()
		voter := member{ServerID: "01K00000000000000000000000", Address: "home-control-0.home-control-peers.home.svc:8092", Membership: "voter", Leader: true, LastReport: &now}
		reply(http.StatusOK, map[string]any{"replicas": append([]member{voter}, h.relays...)})
	case call == "POST /api/v1/replicas":
		var want struct {
			Role     string   `json:"role"`
			Clusters []string `json:"clusters"`
		}
		if err := json.NewDecoder(r.Body).Decode(&want); err != nil || want.Role != "relay" || len(want.Clusters) == 0 {
			h.t.Errorf("the home Region is asked for the join token of %+v: %v", want, err)
		}
		reply(http.StatusCreated, map[string]any{"token": h.mint(want.Clusters), "role": want.Role, "clusters": want.Clusters})
	case one && r.Method == http.MethodDelete:
		h.relays = slices.DeleteFunc(h.relays, func(m member) bool { return m.ServerID == id })
		w.WriteHeader(http.StatusNoContent)
	default:
		reply(http.StatusNotFound, map[string]any{"status": http.StatusNotFound})
	}
}

// waiting waits until each pod found no relay on its volume and waits for a
// token.
func waiting(t *testing.T, pods ...*podRun) {
	t.Helper()
	for _, p := range pods {
		eventually(t, "pod "+p.name+" waits for a join token", func() bool {
			states, _ := p.state()
			return states[1].Running
		})
		equal(t, p.name+" decided to", outcome(t, p), "join")
	}
}

// TestRelayPods installs a release of relays and runs its pods and its
// replacement Job with the real ruralz-control-kube and ruralzd, in a cluster
// that reaches the REST API of the home Region by its name. The pods wait for
// their join tokens and the Nodes for the fingerprints, until the Secret of the
// Job exists; then nobody does anything more. A release that gets another
// Cluster gives the pods that wait tokens that name it, a pod that lost its
// volume gets a token once the relay that it was is removed, and an uninstall
// leaves what the Job wrote.
func TestRelayPods(t *testing.T) {
	inNetworks(t, variants(t), binaries.BuildOptions{Commands: []string{binaries.RuralzControlKube, binaries.Ruralzd}, Preview: true}, relayPods)
}

func relayPods(t *testing.T, v variant, bins binaries.Set) {
	bins.NeedServed(t, multiRegion())
	k := newKubelet(t, v, map[string][]string{binaries.RuralzControl: {bins.RuralzControlKube}, binaries.Ruralzd: {bins.Ruralzd}})
	const set, standing = release + "-control", release + "-control-replacement"
	home, chart := newHomeRegion(t, k), multiRegionChart(t, true)
	m := k.install(chart, relayValues)
	control := get[*appsv1.StatefulSet](t, m, set)
	replace := get[*batchv1.CronJob](t, m, standing).Spec.JobTemplate.Spec.Template
	runs := 0
	run := func() (int, string) {
		t.Helper()
		runs++
		return k.start(fmt.Sprintf("%s-%d", standing, runs), "", replace, nil).wait()
	}
	// asks runs the Job, which makes the calls want of the home Region.
	asks := func(want ...string) {
		t.Helper()
		if code, message := run(); code != 0 {
			t.Fatalf("run %d of the replacement Job = %d: %s", runs, code, message)
		}
		calls, _ := home.called()
		equal(t, fmt.Sprintf("the calls of run %d", runs), calls, append([]string{"GET /api/v1/trust", "GET /api/v1/replicas"}, want...))
	}
	const mints, removes = "POST /api/v1/replicas", "DELETE /api/v1/replicas/"
	// given returns the pods that have a token of their own of the release's
	// Clusters.
	given := func(clusters ...string) []string {
		t.Helper()
		data, _ := k.Data(kubeapi.Secrets, set+"-join")
		var out []string
		for _, name := range keys(data) {
			var rec struct{ Token, PodUID string }
			var token struct {
				Role     string
				Clusters []string
			}
			err := json.Unmarshal([]byte(data[name]), &rec)
			b, notText := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(rec.Token, join.TokenPrefix))
			if err = errors.Join(err, notText, json.Unmarshal(b, &token)); err != nil || token.Role != "relay" {
				t.Errorf("the join Secret holds for %s %s: %v", name, data[name], err)
			}
			k.mu.Lock()
			pod := k.pods[name]
			k.mu.Unlock()
			if slices.Equal(token.Clusters, clusters) && pod != nil && rec.PodUID == string(pod.pod.UID) {
				out = append(out, name)
			}
		}
		return out
	}

	pods := k.replicas(control)
	waiting(t, pods...)
	// The API in memory issues no token for the audience of Ruralz Control.
	var node *podRun
	if v.release != nil {
		node = k.replica(get[*appsv1.StatefulSet](t, m, release+"-nodes"), 0)
	}
	started := func() bool {
		node.mu.Lock()
		defer node.mu.Unlock()
		return node.current != nil
	}

	// Before the operator has made the Secret, each run says what is missing.
	code, message := run()
	for _, want := range []string{pods[0].name, pods[1].name, standing, "key token", "key ca.crt"} {
		if code != 1 || !strings.Contains(message, want) {
			t.Errorf("the replacement Job without its Secret = %d: %s; want 1, naming %q", code, message, want)
		}
	}
	if node != nil && started() {
		t.Error("the Node started before it had the fingerprints")
	}
	if calls, _ := home.called(); len(calls) > 0 {
		t.Errorf("without its Secret the Job calls %q", calls)
	}

	k.SetData(kubeapi.Secrets, standing, map[string]string{"token": homeToken, "ca.crt": home.authority})
	asks(mints, mints)
	names := []string{pods[0].name, pods[1].name}
	equal(t, "pods with a token", given("prod-us-east"), names)
	for _, p := range pods {
		// Nobody of the home Region takes its join.
		eventually(t, "pod "+p.name+" redeems its token", func() bool { return p.said("the join did not succeed; trying again") })
	}
	pins, _ := k.Data(kubeapi.ConfigMaps, release+"-enrollment-pins")
	equal(t, "the fingerprints", pins, map[string]string{"trustRootSha256": home.pins["trustRootFingerprint"], "serverCaSha256": home.pins["serverCaFingerprint"]})
	if node != nil {
		// It dials the home Region once it has had no relay for minutes.
		eventually(t, "the Node has both addresses and dials the relays", func() bool {
			return node.said(`"path":"ruralz-control://`+relaysAddress+","+homeHost+`:8091"`) && node.said(`"address":"`+relaysAddress+`"`)
		})
		node.kill()
	}
	// The pods still join with the tokens that they have.
	asks()

	// The release serves another Cluster: a token that does not name it is of no
	// use to a pod, and the next run says so to the home Region.
	m = k.upgrade(chart, relayValues, "--set", "control.config.relay.clusters={prod-us-east,prod-us-west}")
	replace = get[*batchv1.CronJob](t, m, standing).Spec.JobTemplate.Spec.Template
	for _, p := range pods {
		eventually(t, "pod "+p.name+" says which Cluster its token lacks", func() bool { return p.said("does not name the Cluster prod-us-west of relay.clusters") })
	}
	asks(mints, mints)
	equal(t, "pods with a token of both Clusters", given("prod-us-east", "prod-us-west"), names)

	// The relays of both pods joined and serve, as far as the API tells. Then one
	// loses its volume: the relay that it was is silent and goes, and no other.
	const lost, stays, another = "01K0000000000000000000000A", "01K0000000000000000000000B", "01K0000000000000000000000C"
	now := time.Now()
	for i, id := range []string{lost, stays} {
		pods[i].kill()
		pod := k.createPod(names[i], control.Spec.Template, []string{"data"})
		report := func(name, message string) kubeapi.Container {
			return kubeapi.Container{Name: name, Ended: &kubeapi.Ended{Message: message, At: now}}
		}
		k.SetPod(kubeapi.Pod{
			Name: pod.Name, UID: string(pod.UID), IP: pods[i].addr.String(), Labels: pod.Labels, Ready: true,
			Init: []kubeapi.Container{report("volume", `{"outcome":"join"}`), report("join", `{"serverId":"`+id+`"}`)},
		})
	}
	home.joins(lost, now.Add(-time.Minute))
	home.joins(stays, now.Add(time.Hour))
	home.joins(another, now.Add(-time.Hour))
	asks()
	written := func(want map[string]string) {
		t.Helper()
		record, _ := k.Data(kubeapi.ConfigMaps, set+"-relay-ids")
		equal(t, "the relays that the Job wrote down", record, want)
	}
	written(map[string]string{names[0]: `{"serverId":"` + lost + `"}`, names[1]: `{"serverId":"` + stays + `"}`})
	k.Delete(kubeapi.Pods, names[0])
	pods[0] = k.replica(get[*appsv1.StatefulSet](t, m, set), 0)
	waiting(t, pods[0])
	asks(removes+lost, mints)
	_, relays := home.called()
	equal(t, "the relays on record", relays, []string{stays, another})
	equal(t, "pods with a token of their own", given("prod-us-east", "prod-us-west"), names[:1])
	written(map[string]string{names[1]: `{"serverId":"` + stays + `"}`})

	// What an uninstall leaves, the notes say how to delete.
	pods[0].kill()
	k.Delete(kubeapi.Pods, names[1])
	k.uninstall(m, func(j *batchv1.Job) (int, string) {
		t.Errorf("an uninstall runs the Job %s", j.Name)
		return 0, ""
	})
	for kind, name := range map[string]string{kubeapi.Secrets: set + "-join", kubeapi.ConfigMaps: release + "-enrollment-pins"} {
		if _, ok := k.Data(kind, name); !ok {
			t.Errorf("the uninstall deleted %s/%s", kind, name)
		}
	}
	written(map[string]string{names[1]: `{"serverId":"` + stays + `"}`})
}

// TestChangeRolePods changes control.role of a release whose replica serves: the
// pod that is created again finds a replica on its volume, ends each time with
// what the operator can do, and changes nothing there, so that the role set back
// has the replica serve as before.
func TestChangeRolePods(t *testing.T) {
	inNetworks(t, variants(t), binaries.BuildOptions{Commands: []string{binaries.RuralzControl, binaries.RuralzControlKube}}, changeRolePods)
}

func changeRolePods(t *testing.T, v variant, bins binaries.Set) {
	k := newKubelet(t, v, map[string][]string{binaries.RuralzControl: {bins.RuralzControl, bins.RuralzControlKube}})
	const set, one = release + "-control", "control.replicas=1"
	chart := multiRegionChart(t, true)
	k.SetData(kubeapi.Secrets, set+"-files", map[string]string{"key-encryption-key": randomKey(t), "trust-root.pem": newTrustRoot(t).public})
	m := k.install(chart, "defaults", "--set", one)
	pod := k.replica(get[*appsv1.StatefulSet](t, m, set), 0)
	bootstrap := job(t, m)
	if code, message := k.start(bootstrap.Name+"-1", "", bootstrap.Spec.Template, nil).wait(); code != 0 {
		t.Fatalf("the bootstrap Job ended with %d: %s", code, message)
	}
	ready(t, "the replica is ready", []*podRun{pod})
	pod.stop()

	volume, identity := k.claim("data", pod.name), filepath.Join("data", replicadir.ServerIDFile)
	held := contents(t, volume)
	if held[identity] == "" {
		t.Fatalf("the volume holds no replica: %v", keys(held))
	}
	m = k.upgrade(chart, relayValues, "--set", one)
	pod = k.replica(get[*appsv1.StatefulSet](t, m, set), 0)
	var end *kubeapi.Ended
	eventually(t, "the pod was tried again", func() bool {
		states, _ := pod.state()
		end = states[0].Ended
		return states[0].Restarts > 0 && end != nil
	})
	for _, want := range []string{
		"the claim data-" + pod.name + ", belongs to a replica, and control.role is relay", "set control.role back to replica, or give up the replica with everything its volume holds",
		"delete the claim data-" + pod.name + " and then the pod",
	} {
		if end.Code == 0 || !strings.Contains(end.Message, want) {
			t.Errorf("the pod ends with %d: %s; want a failure that says %q", end.Code, end.Message, want)
		}
	}
	pod.kill()
	equal(t, "the volume after the pods of the other role", contents(t, volume), held)

	m = k.upgrade(chart, "defaults", "--set", one)
	pod = k.replica(get[*appsv1.StatefulSet](t, m, set), 0)
	ready(t, "the replica is ready again", []*podRun{pod})
	equal(t, pod.name+" decided to", outcome(t, pod), "serve")
	equal(t, "the server ID of the replica", contents(t, volume)[identity], held[identity])
	pod.stop()
}

// contents returns the files of a directory by their path in it, each as its
// mode and a hash.
func contents(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(name string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		b, err := os.ReadFile(name) //nolint:gosec // G304: a file of the test's own volume.
		if err != nil {
			return err
		}
		path, err := filepath.Rel(dir, name)
		out[path] = fmt.Sprintf("%v %x", info.Mode(), sha256.Sum256(b))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}
