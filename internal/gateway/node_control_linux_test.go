// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package gateway

import (
	"crypto/ecdsa"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/enrollcred"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/gateway/admin"
	"github.com/ravindu-rev/ruralz/internal/gateway/setting"
	controlv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/nodedir"
	"github.com/ravindu-rev/ruralz/internal/relayref"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/signing"
	"github.com/ravindu-rev/ruralz/internal/signing/signingtest"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockcontrol"
	"github.com/ravindu-rev/ruralz/internal/testkit/ociregistry"
	"github.com/ravindu-rev/ruralz/internal/testkit/pluginartifact"
)

// Real Control-mode Nodes against a scripted Ruralz Control
// (docs/architecture/04-control-plane-and-gitops.md "Control Stream").

// controlRig is a scripted Ruralz Control and the fixture of the Node it
// configures.
type controlRig struct {
	*mockcontrol.Server
	t     *testing.T
	f     fixture
	token string
	// marked is the issue time of the last high-water mark.
	marked time.Time
}

func newControlRig(t *testing.T) *controlRig {
	t.Helper()
	up := upstreamServer(t)
	a := mockcontrol.NewAuthority(t, clocktest.New(epoch()), "prod-eu", "prod")
	return &controlRig{Server: mockcontrol.Serve(t, a), t: t, f: newFixture(t, up.Listener.Addr().String()), token: a.TokenFile(t)}
}

// start starts the rig's Node; extra settings replace its own, "" for an
// unset one, and adjust changes its process.
func (r *controlRig) start(extra map[string]string, adjust ...func(*process)) *testNode {
	r.t.Helper()
	env := r.f.env(map[string]string{setting.EnvConfig: "ruralz-control://" + r.Address, setting.EnvEnrollmentTokenFile: r.token})
	for k, v := range extra {
		if env[k] = v; v == "" {
			delete(env, k)
		}
	}
	return startNode(r.t, env, adjust...)
}

// routing returns the canonical content of a Bundle routing prefix.
func (r *controlRig) routing(prefix string) []byte {
	r.t.Helper()
	r.f.write(r.t, prefix)
	return canonicalOf(r.t, r.f.bundle)
}

// accept waits until n, which just started, opened a stream. Its clock stands
// meanwhile: the Node boots without a delivery once it waited 5 s for one.
func (r *controlRig) accept(n *testNode) *mockcontrol.Stream {
	r.t.Helper()
	return r.stream(n.still)
}

// redialed moves n's clock until it opened another stream: a Node waits before
// it dials again.
func (r *controlRig) redialed(n *testNode) *mockcontrol.Stream {
	r.t.Helper()
	return r.stream(n.eventually)
}

// stream returns the stream that a Node opened, once wait has seen it.
func (r *controlRig) stream(wait func(what string, cond func() bool)) *mockcontrol.Stream {
	r.t.Helper()
	var st *mockcontrol.Stream
	wait("the Node to open a stream", func() bool { st = r.Poll(); return st != nil })
	return st
}

// deliver sends content as a Snapshot of the next assignment, promoted when
// lkg is set, and waits for its Ack.
func (r *controlRig) deliver(st *mockcontrol.Stream, content []byte, rolloutID string, lkg bool) {
	r.t.Helper()
	d := revision.Sum(content)
	var p *signed.Envelope
	if lkg {
		env := r.Promote(r.t, d)
		p = &env
	}
	nonce := st.Snapshot(r.t, content, r.Deliver(r.t, d, rolloutID, p))
	if ack := st.Ack(r.t); string(ack.GetNonce()) != string(nonce) || ack.GetDigest() != d.String() {
		r.t.Fatalf("the Node acknowledged %v, want %s", ack, d.Short())
	}
}

// get requests path of the Node's listener.
func (r *controlRig) get(path string) (int, string) {
	code, _, body := get(r.t.Context(), "http://127.0.0.1:"+strconv.Itoa(r.f.webPort)+path, false)
	return code, body
}

// admin requests path of the Node's admin port, with the operator token.
func (r *controlRig) admin(path string) (int, string) {
	code, _, body := get(r.t.Context(), "http://127.0.0.1:"+strconv.Itoa(r.f.adminPort)+path, true)
	return code, body
}

// ready reports whether /readyz answers 200.
func (r *controlRig) ready() bool {
	code, _ := r.admin(admin.PathReadyz)
	return code == http.StatusOK
}

// serves reports whether the Node serves path from the Upstream.
func (r *controlRig) serves(path string) bool {
	code, body := r.get(path)
	return code == http.StatusOK && body == "orders:"+path
}

// lastKnownGood is fixture.lastKnownGood of the rig's Node.
func (r *controlRig) lastKnownGood() string { return r.f.lastKnownGood(r.t.Context()) }

// metric reports whether /metrics holds the line.
func (r *controlRig) metric(line string) bool {
	_, body := r.admin(admin.PathMetrics)
	for l := range strings.SplitSeq(body, "\n") {
		if l == line {
			return true
		}
	}
	return false
}

// degraded returns the /metrics line of a degraded reason that is raised.
func degraded(reason string) string { return `ruralz_node_degraded_info{reason="` + reason + `"} 1` }

// countFile reports whether node-count.json holds a count of n.
func (r *controlRig) countFile(n int) bool {
	b, err := os.ReadFile(filepath.Join(r.f.data, filepath.FromSlash(nodedir.NodeCountFile)))
	return err == nil && strings.Contains(string(b), `"count":`+strconv.Itoa(n))
}

// nodeID returns the node.id identity.json names.
func (r *controlRig) nodeID() string {
	r.t.Helper()
	b, err := os.ReadFile(filepath.Join(r.f.data, filepath.FromSlash(nodedir.IdentityFile)))
	if err != nil {
		r.t.Fatal(err)
	}
	var v struct {
		NodeID string `json:"nodeId"`
	}
	if err := json.Unmarshal(b, &v); err != nil || v.NodeID == "" {
		r.t.Fatalf("identity.json names no node.id: %v", err)
	}
	return v.NodeID
}

// TestRunControlMode runs a Control-mode Node through its life: it enrolls
// with the token file, boots the Snapshot Ruralz Control delivers, reports
// it, takes a Delta, keeps serving through an outage, restarts from its
// Last-Known-Good while Ruralz Control is still away, and catches up with a
// Delta once it is back. The restarted Node keeps its identity: the spent
// token is not offered again.
func TestRunControlMode(t *testing.T) {
	r := newControlRig(t)
	first, second := r.routing("/"), r.routing("/v2")
	n := r.start(nil)
	st := r.accept(n)
	if h := st.Hello; h.GetActiveDigest() != "" || h.GetLkgDigest() != "" || h.GetSchemaLevels()["ruralz/v1alpha1"] == 0 || h.GetBinaryVersion() == "" {
		t.Errorf("the first Hello is %v", h)
	}
	if id := r.nodeID(); id != st.Peer.NodeID || len(r.Enrollments()) != 1 {
		t.Errorf("the Node dialed as %s, identity.json names %s, after %d Enrollments", st.Peer.NodeID, id, len(r.Enrollments()))
	}

	r.deliver(st, first, "rollout-1", true)
	n.eventually("/readyz ready on the Snapshot", r.ready)
	if !r.serves("/c") {
		t.Fatal("the Node does not serve the Snapshot")
	}
	n.boundFrom(portFromSource)
	n.eventually("Last-Known-Good written", func() bool { return r.lastKnownGood() == revision.Sum(first).String() })
	if !r.metric("ruralz_node_detached_seconds 0") || r.metric(degraded("detached")) {
		t.Error("an attached Node reports itself detached")
	}

	// A Heartbeat reports the Revision and its Rollout's requests, and its
	// reply publishes the Node count.
	var hb *controlv1.Heartbeat
	n.eventually("a Heartbeat after the request", func() bool {
		hb = st.Latest()
		return hb.GetRolloutCounters()["rollout-1"].GetRequests() > 0
	})
	if !hb.GetReady() || hb.GetDraining() || hb.GetActiveDigest() != revision.Sum(first).String() || hb.GetLkgDigest() != revision.Sum(first).String() {
		t.Errorf("Heartbeat %v", hb)
	}
	st.Reply(t, nil, 3, 0)
	n.eventually("the Node count persisted", func() bool { return r.countFile(3) })

	// A Delta that no promotion follows: Last-Known-Good stays the first.
	next := r.Deliver(t, revision.Sum(second), "rollout-2", nil)
	st.Delta(t, mockcontrol.NewDelta(t, first, second, next))
	if ack := st.Ack(t); ack.GetDigest() != revision.Sum(second).String() {
		t.Fatalf("the Delta's Ack is %v", ack)
	}
	if !r.serves("/v2/c") || r.serves("/c") {
		t.Fatal("the Node does not serve the Delta's Revision alone")
	}

	// Ruralz Control goes away: the Node serves on, ready and detached.
	r.Down()
	st.Gone(t)
	n.eventually("the reason detached", func() bool { return r.metric(degraded("detached")) })
	if !r.ready() || !r.serves("/v2/c") {
		t.Error("a detached Node stopped serving")
	}
	if code := n.stop(); code != ExitOK {
		t.Fatalf("Run() = %d, want %d\n%s", code, ExitOK, n.logs.String())
	}

	// The restarted Node finds nobody, waits its 5 s and boots
	// Last-Known-Good, which is the promoted Revision, not the last one.
	n = r.start(nil)
	n.eventually("/readyz ready on Last-Known-Good", r.ready)
	if !r.serves("/c") {
		t.Fatal("the restarted Node does not serve Last-Known-Good")
	}
	for _, line := range []string{degraded("detached"), degraded("lkg_boot")} {
		if !r.metric(line) {
			t.Errorf("/metrics holds no line %s", line)
		}
	}

	// Ruralz Control is back: Hello says what the Node has, and the same
	// assignment as before brings the second Revision again.
	r.Up()
	st = r.redialed(n)
	if h := st.Hello; h.GetActiveDigest() != revision.Sum(first).String() || h.GetLkgDigest() != revision.Sum(first).String() || h.GetAssignmentSeq() != 2 || st.Peer.NodeID != r.nodeID() {
		t.Errorf("the restarted Node's Hello is %v", h)
	}
	if got := len(r.Enrollments()); got != 1 {
		t.Errorf("%d Enrollments after the restart, want the first alone", got)
	}
	st.Delta(t, mockcontrol.NewDelta(t, first, second, next))
	if ack := st.Ack(t); ack.GetDigest() != revision.Sum(second).String() {
		t.Fatalf("the Ack after the outage is %v", ack)
	}
	n.eventually("neither detached nor lkg_boot", func() bool { return !r.metric(degraded("detached")) && !r.metric(degraded("lkg_boot")) })
	if !r.serves("/v2/c") {
		t.Error("the Node does not serve the Revision delivered after the outage")
	}

	// A stop signal's last message says that the Node drains.
	n.cancel()
	var last *controlv1.Heartbeat
	n.eventually("a draining Heartbeat", func() bool { last = st.Latest(); return last.GetDraining() })
	if last.GetReady() {
		t.Error("the draining Node calls itself ready")
	}
	if code := n.stop(); code != ExitOK {
		t.Fatalf("Run() = %d, want %d\n%s", code, ExitOK, n.logs.String())
	}
}

// TestRunControlModePlugin runs a Control-mode Node on a Revision with a
// Plugin whose registry does not exist for it: the artifact comes through
// Ruralz Control's Plugin pull relay with the Node's certificate, under the
// Plugin trust policy of the anchor set. A later anchor set's policy holds
// from the next activation on, for the Plugin the Node already runs too:
// one without the publisher's key, and one the Node cannot use, refuse it
// with RZ-CFG-033 while the active Revision keeps serving, and mode off
// raises plugin_signature_off.
func TestRunControlModePlugin(t *testing.T) {
	const registry, repository = "registry.example.com", "acme/plugins"
	r := newControlRig(t)
	artifacts := ociregistry.Start(t, ociregistry.Options{})
	name, err := relayref.Repository(registry, repository)
	if err != nil {
		t.Fatal(err)
	}
	repo, err := signing.NewRepository(signing.Reference{Registry: artifacts.Host(), Repository: name}, signing.RegistryOptions{RootCAs: artifacts.RootCAs()})
	if err != nil {
		t.Fatal(err)
	}
	signer := signingtest.NewKey(t)
	md := pluginartifact.Push(t.Context(), t, repo, denyGuest(), pluginartifact.Options{Sign: signer})
	relay := r.Relay(artifacts)
	trusting := func(k *signingtest.Key) string {
		b, err := json.Marshal(map[string]any{"keys": []string{string(k.PublicKeyPEM(t))}})
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	r.Publish(t, mockcontrol.PluginPolicy(trusting(signer)))

	writePluginBundle(t, r.f, registry+"/"+repository+":1.0.0@"+md.Digest.String())
	content := string(canonicalOf(t, r.f.bundle))
	n := r.start(nil)
	st := r.accept(n)
	r.deliver(st, []byte(content), "", false)
	n.eventually("/readyz ready on the Plugin", r.ready)
	denied := func() {
		t.Helper()
		if code, body := r.get("/c"); code != http.StatusForbidden || body != "denied" {
			t.Errorf("GET /c = %d %q, want the Plugin's 403 denied", code, body)
		}
	}
	denied()
	for _, p := range relay.Pulls() {
		if p.Node != r.nodeID() || p.Registry != registry || p.Repository != repository {
			t.Errorf("the relay answered %+v", p)
		}
	}
	if len(relay.Pulls()) == 0 {
		t.Error("the Plugin did not come through the relay")
	}

	for i, step := range []struct {
		name, policy string
		// detail is what the Nack says, "" when the Node activates.
		detail string
		off    bool
	}{
		{"another key", trusting(signingtest.NewKey(t)), "guest", false},
		{"mode off", `{"mode":"off"}`, "", true},
		{"a policy the Node cannot use", `{"mode":"sometimes"}`, "sometimes", false},
		{"the publisher's key again", trusting(signer), "", false},
	} {
		r.Publish(t, mockcontrol.PluginPolicy(step.policy))
		st.Trust(t, r.TrustUpdate(t))
		st.Ack(t)
		n.eventually(step.name+": the reason plugin_signature_off", func() bool { return r.metric(degraded("plugin_signature_off")) == step.off })
		// The same Plugin in another Revision.
		next := []byte(strings.ReplaceAll(content, `"orders"`, `"orders`+strconv.Itoa(i)+`"`))
		d := revision.Sum(next)
		st.Snapshot(t, next, r.Deliver(t, d, "", nil))
		if step.detail == "" {
			if ack := st.Ack(t); ack.GetDigest() != d.String() {
				t.Errorf("%s: the Node acknowledged %v, want %s", step.name, ack, d.Short())
			}
		} else if nack := st.Nack(t); nack.GetCode() != "RZ-CFG-033" || nack.GetClass() != controlv1.NackClass_NACK_CLASS_DETERMINISTIC ||
			nack.GetDigest() != d.String() || !strings.Contains(nack.GetDetail(), step.detail) {
			t.Errorf("%s: the Node answered %v, want RZ-CFG-033 naming %q", step.name, nack, step.detail)
		}
		denied()
	}
}

// TestRunControlModeNodeCount: a Control-mode Node without a published Node
// count applies a Rate Limit whole and reports node_count_unknown and
// state_store_memory_fallback; the count of a HeartbeatReply gives the
// limit its per-Node ceiling, min(requests, max(10, 2 × requests / N)), and
// the memory driver of a Cluster of several Nodes its own reason.
func TestRunControlModeNodeCount(t *testing.T) {
	r := newControlRig(t)
	r.f.write(t, "/")
	b, err := os.ReadFile(r.f.bundle)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, r.f.bundle, string(b)+"  policies:\n    - name: few\n---\napiVersion: ruralz/v1beta1\nkind: Policy\nmetadata:\n  name: few\nspec:\n  type: ratelimit\n"+
		"  config:\n    key: request.path\n    limits: [{requests: 30, window: 1h}]\n")
	n := r.start(nil)
	st := r.accept(n)
	r.deliver(st, canonicalOf(t, r.f.bundle), "", false)
	n.eventually("/readyz ready", r.ready)
	// admitted returns how many requests of path pass before the first 429;
	// no time passes on the Node's clock meanwhile.
	admitted := func(path string) int {
		for i := range 40 {
			if code, _ := r.get(path); code == http.StatusTooManyRequests {
				return i
			} else if code != http.StatusOK {
				t.Fatalf("GET %s = %d", path, code)
			}
		}
		return -1
	}
	const unknown, fallback, multiNode = "node_count_unknown", "state_store_memory_fallback", "state_store_memory_multi_node"
	if !r.metric(degraded(unknown)) || !r.metric(degraded(fallback)) || r.metric(degraded(multiNode)) {
		t.Errorf("without a Node count: %s %v, %s %v, %s %v, want the first two raised", unknown, r.metric(degraded(unknown)),
			fallback, r.metric(degraded(fallback)), multiNode, r.metric(degraded(multiNode)))
	}
	if got := admitted("/a"); got != 30 {
		t.Errorf("without a Node count the Node admits %d requests, want the whole limit of 30", got)
	}
	st.Reply(t, nil, 4, 0)
	n.eventually("the reasons of a Cluster of 4 Nodes", func() bool {
		return !r.metric(degraded(unknown)) && !r.metric(degraded(fallback)) && r.metric(degraded(multiNode))
	})
	if got := admitted("/b"); got != 15 {
		t.Errorf("one of 4 Nodes admits %d requests of a limit of 30, want the ceiling of 15", got)
	}
}

// keyed returns the canonical content of a Bundle whose Route takes the
// API keys leaked-key and good-key of one Consumer.
func (r *controlRig) keyed() []byte {
	r.t.Helper()
	r.f.write(r.t, "/")
	b, err := os.ReadFile(r.f.bundle)
	if err != nil {
		r.t.Fatal(err)
	}
	writeFile(r.t, r.f.bundle, string(b)+"  policies:\n    - name: keys\n---\napiVersion: ruralz/v1beta1\nkind: Policy\nmetadata:\n  name: keys\nspec:\n  type: auth.api-key\n  config: {}\n"+
		"---\napiVersion: ruralz/v1beta1\nkind: Consumer\nmetadata:\n  name: acme\nspec:\n  credentials:\n    apiKeys:\n      - name: leaked\n        hash: "+apiKeyHash("leaked-key")+
		"\n      - name: good\n        hash: "+apiKeyHash("good-key")+"\n")
	return canonicalOf(r.t, r.f.bundle)
}

// ask requests / with an API key and returns the status and error code.
func (r *controlRig) ask(key string) (status int, code string) {
	r.t.Helper()
	req, err := http.NewRequestWithContext(r.t.Context(), http.MethodGet, "http://127.0.0.1:"+strconv.Itoa(r.f.webPort)+"/", nil)
	if err != nil {
		r.t.Fatal(err)
	}
	req.Header.Set("X-API-Key", key)
	resp, err := client().Do(req)
	if err != nil {
		return 0, err.Error()
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	var body struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(b, &body)
	return resp.StatusCode, body.Code
}

// revoke sends a RevocationUpdate with an entry for item at each sequence
// from first on, and the mark of the last, all signed by key, and returns
// its nonce.
func (r *controlRig) revoke(n *testNode, st *mockcontrol.Stream, key *ecdsa.PrivateKey, first uint64, items ...string) []byte {
	r.t.Helper()
	set, _ := r.AnchorSet()
	// Each mark is newer than the one before, whichever process's clock ran
	// further.
	if now := n.clk.Now(); now.After(r.marked) {
		r.marked = now
	} else {
		r.marked = r.marked.Add(time.Millisecond)
	}
	m := &controlv1.RevocationUpdate{Nonce: mockcontrol.Nonce(r.t)}
	for i, item := range items {
		m.Entries = append(m.Entries, controlstream.Signed(mockcontrol.Sign(r.t, key, signed.RevocationEntry{
			Cluster: r.Cluster, StoreEpoch: set.StoreEpoch, Sequence: first + uint64(i), Item: json.RawMessage(item),
		})))
	}
	m.HighWaterMark = controlstream.Signed(mockcontrol.Sign(r.t, key, signed.HighWaterMark{
		Cluster: r.Cluster, StoreEpoch: set.StoreEpoch, Sequence: first + uint64(len(items)) - 1, IssueTime: signed.Time{Time: r.marked},
	}))
	st.Send(r.t, &controlv1.StreamResponse{Message: &controlv1.StreamResponse_RevocationUpdate{RevocationUpdate: m}})
	return m.GetNonce()
}

// TestRunControlModeRevocations: what Ruralz Control revokes over the
// Control Stream a Node refuses from its Ack on, and still refuses after a
// restart while Ruralz Control is away, with the entries and the anchor set
// its data directory holds. An update that no key of the anchor set signed
// revokes nothing and gets no Ack. After an anchor set replaced the key,
// the Node asks for the entries again with its revocation sequence, and
// refuses the credential meanwhile.
func TestRunControlModeRevocations(t *testing.T) {
	r := newControlRig(t)
	content := r.keyed()
	leaked := `{"type":"api-key","hash":"` + apiKeyHash("leaked-key") + `"}`
	good := `{"type":"api-key","hash":"` + apiKeyHash("good-key") + `"}`
	wantAnswers := func(when string, leakedStatus, goodStatus int) {
		t.Helper()
		if status, code := r.ask("leaked-key"); status != leakedStatus || (status == http.StatusUnauthorized) != (code == "RZ-AUTH-004") {
			t.Errorf("%s: leaked-key got %d %s, want %d", when, status, code, leakedStatus)
		}
		if status, code := r.ask("good-key"); status != goodStatus {
			t.Errorf("%s: good-key got %d %s, want %d", when, status, code, goodStatus)
		}
	}
	wantAck := func(st *mockcontrol.Stream, nonce []byte) {
		t.Helper()
		if ack := st.Ack(t); string(ack.GetNonce()) != string(nonce) || ack.GetSignature() == nil {
			t.Fatalf("the Node acknowledged %v, want the update %x", ack, nonce)
		}
	}

	n := r.start(nil)
	st := r.accept(n)
	r.deliver(st, content, "", true)
	n.eventually("/readyz ready", r.ready)
	wantAnswers("before the update", http.StatusOK, http.StatusOK)
	wantAck(st, r.revoke(n, st, r.Signer(), 1, leaked))
	wantAnswers("after the Ack", http.StatusUnauthorized, http.StatusOK)
	n.eventually("a Heartbeat with revocationSeq 1", func() bool { return st.Latest().GetRevocationSeq() == 1 })

	forged := r.revoke(n, st, mockcontrol.NewKey(t), 2, good)
	waitLog(t, n, "a RevocationUpdate is not acknowledged")
	wantAnswers("after an update of a key the anchor set does not hold", http.StatusUnauthorized, http.StatusOK)
	n.eventually("Last-Known-Good written", func() bool { return r.lastKnownGood() == revision.Sum(content).String() })

	r.Down()
	st.Gone(t)
	if code := n.stop(); code != ExitOK {
		t.Fatalf("Run() = %d, want %d\n%s", code, ExitOK, n.logs.String())
	}
	n = r.start(nil)
	n.eventually("/readyz ready on Last-Known-Good", r.ready)
	wantAnswers("after a restart without Ruralz Control", http.StatusUnauthorized, http.StatusOK)

	r.Up()
	st = r.redialed(n)
	if got := st.Hello.GetRevocationSeq(); got != 1 {
		t.Errorf("Hello.revocationSeq = %d, want 1", got)
	}
	wantAck(st, r.revoke(n, st, r.Signer(), 2, good))
	wantAnswers("after the second entry", http.StatusUnauthorized, http.StatusUnauthorized)

	old := r.Signer()
	r.SignWith(r.AddKey(t))
	r.DropKey(t, old, nil)
	st.Trust(t, r.TrustUpdate(t))
	if ack := st.Ack(t); string(ack.GetNonce()) == string(forged) {
		t.Fatal("the Node acknowledged the forged update")
	}
	n.eventually("a Heartbeat that asks for the entries again", func() bool { return st.Latest().GetRevocationSeq() == 0 })
	wantAnswers("with entries of a key the anchor set dropped", http.StatusUnauthorized, http.StatusUnauthorized)
	wantAck(st, r.revoke(n, st, r.Signer(), 1, leaked, good))
	n.eventually("a Heartbeat with revocationSeq 2", func() bool { return st.Latest().GetRevocationSeq() == 2 })
	wantAnswers("with the entries signed again", http.StatusUnauthorized, http.StatusUnauthorized)
}

// TestRunControlModeServiceAccountToken: a Node whose token file is a
// Kubernetes service account token enrolls with the fingerprints projected
// beside it, into the Cluster that Ruralz Control names, at a regional relay that
// serves this Cluster too.
func TestRunControlModeServiceAccountToken(t *testing.T) {
	const jwt = "eyJhbGciOiJSUzI1NiJ9.e30.c2ln"
	r := newControlRig(t)
	r.AsRelay("prod-us", r.Cluster)
	r.OnEnroll(func(req *controlv1.EnrollRequest) (*controlv1.EnrollResponse, error) {
		if req.GetToken() != jwt {
			return nil, errcode.Errorf(controlstream.CodeToken, "not the service account token")
		}
		return r.Answer(req)
	})
	dir := t.TempDir()
	for name, content := range map[string]string{
		"token": jwt, enrollcred.ServerCAFile: r.ServerCA().Fingerprint(), enrollcred.TrustRootFile: mockcontrol.Fingerprint(t, r.Root(0)),
	} {
		writeFile(t, filepath.Join(dir, name), content)
	}
	n := r.start(map[string]string{setting.EnvEnrollmentTokenFile: filepath.Join(dir, "token")})
	st := r.accept(n)
	if st.Peer.Cluster != r.Cluster {
		t.Errorf("the Node enrolled into %s, want %s", st.Peer.Cluster, r.Cluster)
	}
	r.deliver(st, r.routing("/"), "", false)
	n.eventually("/readyz ready", r.ready)
}

// TestRunControlModeHandsOver upgrades a Control-mode Node in place: the
// new process boots its holder's active Revision, takes the published Node
// count over, and, once it holds the lock, dials with the same identity; it
// spends no token. The holder's stream ends with a draining Heartbeat
// before.
func TestRunControlModeHandsOver(t *testing.T) {
	r := newControlRig(t)
	content := r.routing("/")
	holder := r.start(nil)
	st := r.accept(holder)
	r.deliver(st, content, "rollout-1", true)
	holder.eventually("/readyz ready", r.ready)
	st.Reply(t, nil, 7, 0)
	holder.eventually("the Node count persisted", func() bool { return r.countFile(7) })
	// The count the successor takes over is its holder's, not the file's.
	if err := os.Remove(filepath.Join(r.f.data, filepath.FromSlash(nodedir.NodeCountFile))); err != nil {
		t.Fatal(err)
	}

	succ := r.start(map[string]string{setting.EnvEnrollmentTokenFile: ""})
	handOver(t, holder, succ)
	st.Gone(t)
	var last *controlv1.Heartbeat
	for last == nil || !last.GetDraining() {
		last = st.Heartbeat(t)
	}
	next := r.redialed(succ)
	if h := next.Hello; next.Peer.NodeID != st.Peer.NodeID || h.GetActiveDigest() != revision.Sum(content).String() || h.GetLkgDigest() != revision.Sum(content).String() || h.GetAssignmentSeq() != 1 {
		t.Errorf("the successor dialed as %s with %v", next.Peer.NodeID, h)
	}
	if got := len(r.Enrollments()); got != 1 {
		t.Errorf("%d Enrollments, want the holder's alone", got)
	}
	succ.still("the record of the Node count taken over", func() bool { return strings.Contains(succ.logs.String(), `"nodes":7`) })
	if !r.ready() || !r.serves("/d") {
		t.Error("the successor does not serve")
	}
	second := r.routing("/v2")
	next.Delta(t, mockcontrol.NewDelta(t, content, second, r.Deliver(t, revision.Sum(second), "rollout-2", nil)))
	if ack := next.Ack(t); ack.GetDigest() != revision.Sum(second).String() || !r.serves("/v2/d") {
		t.Errorf("the successor answered a Delta with %v", ack)
	}
	if code := succ.stop(); code != ExitOK {
		t.Errorf("the successor's Run() = %d, want %d", code, ExitOK)
	}
}

// TestRunControlModeSecondAddress: a new Node whose regional relay, the first
// address of RURALZ_CONFIG, is away turns to the second within 7 minutes: it
// enrolls there, takes its Revision there and pulls the Revision's Plugin there.
// The process that takes the Node over in an upgrade goes on at the second
// address at once. When the first serves again, the Node goes back to it, for
// its Plugins too.
func TestRunControlModeSecondAddress(t *testing.T) {
	const registry, repository = "registry.example.com", "acme/plugins"
	r := newControlRig(t)
	home := mockcontrol.Serve(t, r.Authority)
	artifacts := ociregistry.Start(t, ociregistry.Options{})
	name, err := relayref.Repository(registry, repository)
	if err != nil {
		t.Fatal(err)
	}
	repo, err := signing.NewRepository(signing.Reference{Registry: artifacts.Host(), Repository: name}, signing.RegistryOptions{RootCAs: artifacts.RootCAs()})
	if err != nil {
		t.Fatal(err)
	}
	signer := signingtest.NewKey(t)
	policy, err := json.Marshal(map[string]any{"keys": []string{string(signer.PublicKeyPEM(t))}})
	if err != nil {
		t.Fatal(err)
	}
	r.Publish(t, mockcontrol.PluginPolicy(string(policy)))
	// naming returns a Revision whose Plugin is the module guest.
	naming := func(guest []byte) []byte {
		t.Helper()
		d := pluginartifact.Push(t.Context(), t, repo, guest, pluginartifact.Options{Sign: signer})
		writePluginBundle(t, r.f, registry+"/"+repository+"@"+d.Digest.String())
		return canonicalOf(t, r.f.bundle)
	}
	// The second module is the first with a custom section named n.
	first, second := naming(denyGuest()), naming(append(denyGuest(), 0, 3, 1, 'n', 1))
	relay, homeRelay := r.Relay(artifacts), home.Relay(artifacts)
	// at waits until a Node opened a stream at s, which then is quiet: no
	// Heartbeat is due for 5 minutes once the Node has the count of its reply.
	at := func(n *testNode, step time.Duration, s *mockcontrol.Server, count int) *mockcontrol.Stream {
		t.Helper()
		var st *mockcontrol.Stream
		n.poll("the Node to open a stream", step, func() bool { st = s.Poll(); return st != nil })
		st.Reply(t, nil, count, 5*time.Minute)
		n.eventually("the Node count", func() bool { return r.countFile(count) })
		return st
	}
	denied := func(when string) {
		t.Helper()
		if code, body := r.get("/c"); code != http.StatusForbidden || body != "denied" {
			t.Errorf("%s: GET /c = %d %q, want the Plugin's 403 denied", when, code, body)
		}
	}

	r.Down()
	preview := milestone.Preview()
	serving := func(p *process) { p.serving = &preview }
	env := map[string]string{setting.EnvConfig: "ruralz-control://" + r.Address + "," + home.Address}
	n := r.start(env, serving)
	n.poll("the Node to turn", 2*time.Second, func() bool { return strings.Contains(n.logs.String(), "turns to the second address") })
	if took := n.clk.Now().Sub(epoch()); took < 5*time.Minute {
		t.Errorf("the Node turned to the second address after %s, want 5 minutes at least", took)
	}
	st := at(n, 100*time.Millisecond, home, 2)
	r.deliver(st, first, "", false)
	n.eventually("/readyz ready on the Plugin", r.ready)
	denied("at the second address")
	if len(home.Enrollments()) != 1 || len(homeRelay.Pulls()) == 0 || len(relay.Pulls()) != 0 || r.metric(degraded("detached")) {
		t.Errorf("%d Enrollments and %d pulls at the second address, %d pulls at the first, detached: %v", len(home.Enrollments()), len(homeRelay.Pulls()), len(relay.Pulls()), r.metric(degraded("detached")))
	}

	succ := r.start(env, serving)
	handOver(t, n, succ)
	st.Gone(t)
	st = at(succ, 100*time.Millisecond, home, 3)
	if took := succ.clk.Now().Sub(epoch()); took > time.Minute {
		t.Errorf("the successor used the second address after %s, want at once", took)
	}
	r.Up()
	back := at(succ, 2*time.Second, r.Server, 4)
	st.Gone(t)
	pulled := len(homeRelay.Pulls())
	r.deliver(back, second, "", false)
	denied("back at the first address")
	if len(relay.Pulls()) == 0 || len(homeRelay.Pulls()) != pulled || len(home.Enrollments())+len(r.Enrollments()) != 1 {
		t.Errorf("%d pulls at the first address, %d more at the second, %d Enrollments", len(relay.Pulls()), len(homeRelay.Pulls())-pulled, len(home.Enrollments())+len(r.Enrollments()))
	}
}

// TestRunControlModeRelay: a Node enrolls and takes its Revision at a regional
// relay that serves its Cluster. Once the relay serves others alone, the Node does
// not take it, and turns to its second address; it goes back when the relay serves
// its Cluster again.
func TestRunControlModeRelay(t *testing.T) {
	r := newControlRig(t)
	r.AsRelay(r.Cluster)
	home := mockcontrol.Serve(t, r.Authority)
	preview := milestone.Preview()
	n := r.start(map[string]string{setting.EnvConfig: "ruralz-control://" + r.Address + "," + home.Address}, func(p *process) { p.serving = &preview })
	st := r.accept(n)
	r.deliver(st, r.routing("/"), "", false)
	n.eventually("/readyz ready", r.ready)

	r.AsRelay("prod-us")
	st.End(nil)
	var there *mockcontrol.Stream
	n.poll("the Node to turn", 2*time.Second, func() bool { there = home.Poll(); return there != nil })
	if got := r.Poll(); got != nil || len(r.Asked()) != 0 || len(r.Enrollments()) != 1 || there.Peer.NodeID != st.Peer.NodeID {
		t.Errorf("a stream %v, %d questions and %d Enrollments at a relay of other Clusters, and %s at the second address", got, len(r.Asked()), len(r.Enrollments()), there.Peer.NodeID)
	}
	r.AsRelay("prod-us", r.Cluster)
	n.poll("the Node to go back", 2*time.Second, func() bool { st = r.Poll(); return st != nil })
	there.Gone(t)
}

// TestRunControlModeReenrolls: a Node whose identity Ruralz Control refuses
// keeps serving, enrolls again with the token file's new token under a new
// node.id, and takes it in its logs and holder.json; Last-Known-Good stays.
func TestRunControlModeReenrolls(t *testing.T) {
	r := newControlRig(t)
	content := r.routing("/")
	n := r.start(nil)
	st := r.accept(n)
	former := st.Peer.NodeID
	r.deliver(st, content, "", true)
	n.eventually("/readyz ready", r.ready)
	// The Ack means active, not durable: the Node writes lkg/ after it.
	n.eventually("Last-Known-Good written", func() bool { return r.lastKnownGood() == revision.Sum(content).String() })

	mockcontrol.WriteToken(t, r.token, r.Token(t))
	// The Node goes on dialing with the identity it has until it enrolled.
	revoked := errcode.Errorf(controlstream.CodeIdentity, "the certificate is revoked")
	r.RefuseNode(former, revoked)
	st.End(revoked)
	n.eventually("the second Enrollment", func() bool { return len(r.Enrollments()) == 2 })
	st = r.redialed(n)
	if st.Peer.NodeID == former || st.Peer.NodeID != r.nodeID() {
		t.Errorf("the Node dials as %s after %s, identity.json names %s", st.Peer.NodeID, former, r.nodeID())
	}
	if h := st.Hello; h.GetActiveDigest() != revision.Sum(content).String() || h.GetLkgDigest() != revision.Sum(content).String() {
		t.Errorf("the enrolled Node's Hello is %v", h)
	}
	// The Node uses its new identity as soon as that is on disk, and names
	// itself in holder.json and its logs next.
	n.eventually("holder.json under the new node.id", func() bool {
		h, err := nodedir.ReadHolderAt(r.f.data)
		return err == nil && h.NodeID.String() == st.Peer.NodeID
	})
	n.eventually("a log record under the new node.id", func() bool {
		return strings.Contains(n.logs.String(), `"node_id":"`+st.Peer.NodeID+`"`)
	})
	if !r.ready() || !r.serves("/e") {
		t.Error("the Node stopped serving")
	}
}

// TestRunControlModeStopsDuringTheBootWait: a stop signal while the Node
// waits for a Ruralz Control that does not answer ends it with exit 0; it
// binds no admin port on its way out.
func TestRunControlModeStopsDuringTheBootWait(t *testing.T) {
	r := newControlRig(t)
	r.Down()
	n := r.start(nil)
	waitLog(t, n, "ruralzd starting")
	n.cancel()
	waitLog(t, n, "drain started")
	if code := n.stop(); code != ExitOK {
		t.Errorf("Run() = %d, want %d\n%s", code, ExitOK, n.logs.String())
	}
	if len(records(n.logs.String(), "admin port cannot be bound")) != 0 {
		t.Errorf("the stopped Node failed to bind its admin port:\n%s", n.logs.String())
	}
}

// waitLog waits, without moving n's clock, until it logged a record whose
// message is msg.
func waitLog(t *testing.T, n *testNode, msg string) {
	t.Helper()
	deadline := time.Now().Add(realBound)
	for len(records(n.logs.String(), msg)) == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("no record %q within %v\n%s", msg, realBound, n.logs.String())
		}
		time.Sleep(time.Millisecond)
	}
}
