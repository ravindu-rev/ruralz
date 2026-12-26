// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/control/join"
	"github.com/ravindu-rev/ruralz/internal/control/replicadir"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/raft"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/testkit/gitserver"
)

// The files of the tests' repository.
const (
	gitEnvironments = "apiVersion: ruralz/v1alpha1\nkind: Environment\nmetadata: {name: prod}\nspec: {variables: {ORDERS_ADDR: \"orders.prod:80\"}}\n" +
		"---\napiVersion: ruralz/v1alpha1\nkind: Cluster\nmetadata: {name: prod-1}\nspec: {environment: prod}\n"
	gitBundle = "apiVersion: ruralz/v1alpha1\nkind: Gateway\nmetadata: {name: shop}\nspec: {listeners: [{name: web, protocol: http, port: 8080}]}\n" +
		"---\napiVersion: ruralz/v1alpha1\nkind: Upstream\nmetadata: {name: orders}\nspec: {protocol: http, endpoints: [{address: \"${ORDERS_ADDR}\"}]}\n" +
		"---\napiVersion: ruralz/v1alpha1\nkind: Route\nmetadata: {name: orders}\nspec: {timeout: 3s, match: {path: {prefix: /orders}}, upstreams: [{name: orders}]}\n"
)

// built waits for a build of Environment prod at a commit, as the replica's
// committed state shows it, doing meanwhile what each poll asks for.
func (n *node) built(t *testing.T, commit string, each func()) fleet.Build {
	t.Helper()
	const environment = "prod"
	var out fleet.Build
	waitFor(t, "a build of "+environment+" at "+commit, func() bool {
		if each != nil {
			each()
		}
		out = lastBuild(n, environment)
		return out.Source.Ref == commit
	})
	return out
}

// publicKeyFile writes a key's public half as trust.rootKeyFile holds it.
func publicKeyFile(t *testing.T, key *ecdsa.PrivateKey) string {
	t.Helper()
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "root.pub")
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// anchor has the replica accept an anchor set the offline root signed,
// which lists its online key.
func (n *node) anchor(t *testing.T, root *ecdsa.PrivateKey) {
	t.Helper()
	var online []signed.OnlineKey
	waitFor(t, "the online key", func() bool {
		var err error
		if online, _, err = n.r.keys.OnlineKeys(); err != nil {
			t.Fatal(err)
		}
		return len(online) > 0
	})
	ca, ok := n.r.serverCAFingerprint()
	if !ok {
		t.Fatal("the replica has no server CA")
	}
	now := signed.Time{Time: n.h.clk.Now()}
	set, err := signed.Sign(t.Context(), signed.KeySigner{Key: root}, signed.AnchorSet{Version: now, StoreEpoch: now, OnlineKeys: online, ServerCAFingerprint: ca})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := n.r.keys.AcceptAnchorSet(t.Context(), set, nil); err != nil {
		t.Fatal(err)
	}
}

// TestGitOps runs replicas that follow a Git repository: the leader builds,
// signs and records a Revision of the commit it finds at the start, of one a
// webhook announces and of one a poll finds, counts a build that fails, and
// takes up a changed configuration; the next leader goes on from the
// committed state, and a follower passes it the webhooks it gets.
func TestGitOps(t *testing.T) {
	remote := gitserver.Start(t, gitserver.Options{User: "ci", Token: "t0ken"})
	origin, pay := remote.Create("shop"), remote.Create("pay")
	commit := func(repo *gitserver.Repo, files map[string]string) string {
		return repo.Commit(t, "main", gitserver.Commit{Files: gitserver.Text(files), Message: "Change the shop"})
	}
	timeout := func(s string) map[string]string {
		return map[string]string{"bundle/ruralz.yaml": strings.Replace(gitBundle, "timeout: 3s", "timeout: "+s, 1)}
	}
	first := commit(origin, map[string]string{"control/environments.yaml": gitEnvironments, "bundle/ruralz.yaml": gitBundle})
	const secret = "It's a Secret to Everybody"
	secretFile := filepath.Join(t.TempDir(), "webhook-secret")
	if err := os.WriteFile(secretFile, []byte(secret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	root, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	access := "credentialsFile: " + remote.CredentialsFile(t) + ", caFile: " + remote.CAFile(t)
	settings := "trust: {rootKeyFile: " + publicKeyFile(t, root) + "}\nwebhooks: [{source: \"" + remote.URL("shop") + "\", secretFile: " + secretFile + "}]\n" +
		"git: {url: \"" + remote.URL("shop") + "\", " + access + "}\n"

	h := newHarness(t)
	n1 := h.firstServe(settings)
	b := h.bootstrap(t, n1)
	// The definitions apply before the offline root signs the online key, and
	// Revisions wait for it.
	waitFor(t, "the definitions", func() bool {
		h.walk(time.Second)
		return n1.hasAudit(audit.ActionDefinitionChanged, "")
	})
	if last := lastBuild(n1, "prod"); last.ID != "" {
		t.Errorf("a build without a signing key is recorded: %+v", last)
	}
	n1.anchor(t, root)
	one := n1.built(t, first, func() { h.walk(time.Second) })
	if !one.Succeeded() {
		t.Fatalf("the first commit gave %+v", one)
	}
	_ = n1.r.store.View(func(v controlstore.View) {
		rec, ok := v.Revision("prod", one.Digest)
		meta, err := fleet.MetaOf(rec)
		if !ok || err != nil || meta.Source.Ref != first {
			t.Errorf("the Revision is recorded as %+v, %v", meta, err)
		}
		envelope, ok, err := fleet.SignatureOf(v, "prod", one.Digest)
		if !ok || err != nil {
			t.Fatalf("the Revision's signature: %t, %v", ok, err)
		}
		signer, err := n1.r.keys.Signer()
		if err != nil {
			t.Fatal(err)
		}
		if want, err := signed.KeyID(signer.Public()); err != nil || envelope.KeyID != want {
			t.Errorf("the Revision is signed with key %s, want the online key %s, %v", envelope.KeyID, want, err)
		}
		if clusters, err := fleet.ClustersOf(v, "prod"); err != nil || len(clusters) != 1 || clusters[0].Name != "prod-1" {
			t.Errorf("the Clusters of prod are %+v, %v", clusters, err)
		}
	})
	for _, action := range []string{audit.ActionSourceChanged, audit.ActionDefinitionChanged} {
		if !n1.hasAudit(action, "") {
			t.Errorf("no %s entry is in the audit log", action)
		}
	}
	if !n1.hasAudit(audit.ActionRevisionRecorded, one.Digest.String()) {
		t.Error("the build is not in the audit log")
	}

	// Once a poll has the branch's references, the next one is a minute away.
	var polled atomic.Bool
	remote.Intercept(func(w http.ResponseWriter, r *http.Request) bool {
		remote.Answer(w, r)
		if r.URL.Path == "/shop/info/refs" {
			polled.Store(true)
		}
		return true
	})
	waitFor(t, "a poll of the shop", func() bool {
		if !polled.Load() {
			h.walk(time.Second)
		}
		return polled.Load()
	})
	remote.Intercept(nil)

	// A signed webhook has the branch fetched 2 s after the fetch before it,
	// which may still be under way. So the clock also moves while the test
	// waits for the build, no faster than real time: no poll is due within
	// waitBound.
	soon := func() { h.walk(pollPause) }
	announced := func(n *node) {
		t.Helper()
		mac := hmac.New(sha256.New, []byte(secret))
		_, _ = io.WriteString(mac, `{"ref":"refs/heads/main"}`)
		signature := map[string]string{"X-Hub-Signature-256": "sha256=" + hex.EncodeToString(mac.Sum(nil))}
		if rep := n.client(t).call(http.MethodPost, "/api/v1/hooks/git", map[string]string{"ref": "refs/heads/main"}, signature); rep.status != http.StatusAccepted {
			t.Fatalf("the webhook = %d %s", rep.status, rep.body)
		}
		h.walk(2 * time.Second)
	}
	second := commit(origin, timeout("4s"))
	announced(n1)
	if two := n1.built(t, second, soon); !two.Succeeded() || two.Digest == one.Digest {
		t.Errorf("the announced commit gave %+v", two)
	}

	// Without one, the next poll finds the commit.
	third := commit(origin, timeout("5s"))
	if three := n1.built(t, third, func() { h.walk(10 * time.Second) }); !three.Succeeded() {
		t.Errorf("the polled commit gave %+v", three)
	}
	bad := commit(origin, map[string]string{"bundle/ruralz.yaml": gitBundle + "nonsense: true\n"})
	if b := n1.built(t, bad, func() { h.walk(10 * time.Second) }); b.Succeeded() || b.Code != "RZ-CFG-006" {
		t.Errorf("a broken commit gave %+v", b)
	}
	waitFor(t, "the metrics of the fetches and the failed build", func() bool {
		h.walk(time.Second)
		_, m := n1.admin(t, "/metrics", true)
		return strings.Contains(m, `ruralz_control_build_failures_total{code="RZ-CFG-006",environment="prod"} 1`) &&
			strings.Contains(m, `ruralz_control_git_fetches_total{result="success"}`) && !strings.Contains(m, `ruralz_control_git_fetches_total{result="success"} 0`) &&
			strings.Contains(m, `ruralz_control_git_fetches_total{result="failure"} 0`)
	})

	// A reload binds the Environment to a Bundle in another repository.
	paid := commit(pay, map[string]string{"ruralz.yaml": strings.Replace(gitBundle, "timeout: 3s", "timeout: 6s", 1)})
	settings = strings.TrimSuffix(settings, "}\n") + ", bundles: [{url: \"" + remote.URL("pay") + "\", " + access + ", directory: ., environments: [prod]}]}\n"
	n1.writeConfig(settings)
	n1.sigs <- syscall.SIGHUP
	four := n1.built(t, paid, func() { h.walk(time.Second) })
	if !four.Succeeded() || four.Source.Name != remote.URL("pay") || four.Source.Path != "." {
		t.Errorf("the other repository gave %+v", four)
	}

	// Another replica takes over.
	var tok struct {
		Token string `json:"token"`
	}
	b.c.call(http.MethodPost, "/api/v1/replicas", nil, bearer(b.adminToken)).json(t, &tok)
	n2 := h.newNode(settings)
	if _, err := (join.Client{Clock: h.clk}).JoinDir(t.Context(), replicadir.Dir{Root: n2.dir}, tok.Token, "", n2.advertise()); err != nil {
		t.Fatal(err)
	}
	n2.start()
	waitFor(t, "the second replica to vote and serve 8090", func() bool {
		h.walk(raft.ReportInterval)
		voters := 0
		_ = n1.r.store.View(func(v controlstore.View) {
			for _, m := range v.Members() {
				if m.Voter {
					voters++
				}
			}
		})
		return voters == 2 && n2.issued()
	})
	recorded := countAudit(n1, audit.ActionRevisionRecorded)
	if rep := b.c.call(http.MethodPost, "/api/v1/replicas/"+n1.r.id+"/transfer", nil, bearer(b.adminToken)); rep.status != http.StatusNoContent {
		t.Fatalf("the transfer = %d %s", rep.status, rep.body)
	}
	waitFor(t, "the second replica to lead", n2.leads)
	waitFor(t, "the new leader to fetch both branches", func() bool { return strings.Count(n2.out.String(), `"msg":"commit found"`) >= 2 })
	var sources struct {
		Git []struct {
			URL    string `json:"url"`
			Commit string `json:"commit"`
		} `json:"git"`
	}
	n2.client(t).call(http.MethodGet, "/api/v1/sources", nil, bearer(b.adminToken)).json(t, &sources)
	if len(sources.Git) != 2 || sources.Git[0].Commit != bad || sources.Git[1].Commit != paid {
		t.Errorf("the new leader follows %+v", sources.Git)
	}
	// The webhook of the shop, which control/ is read from, reaches it
	// through the follower.
	commit(origin, map[string]string{"control/environments.yaml": strings.Replace(gitEnvironments, "orders.prod:80", "orders.prod:81", 1)})
	announced(n1)
	var five fleet.Build
	waitFor(t, "a build of the same commit with the changed variables", func() bool {
		soon()
		five = lastBuild(n2, "prod")
		return five.ID != four.ID
	})
	if !five.Succeeded() || five.Source.Ref != paid || five.Inputs == four.Inputs {
		t.Errorf("the changed variables gave %+v", five)
	}
	if n := countAudit(n2, audit.ActionRevisionRecorded) - recorded; n != 1 {
		t.Errorf("the new leader recorded %d Revisions, want that of the changed variables alone", n)
	}
}

// lastBuild returns an Environment's newest build.
func lastBuild(n *node, environment string) fleet.Build {
	var out fleet.Build
	_ = n.r.store.View(func(v controlstore.View) {
		if builds, err := fleet.Builds(v, environment); err == nil && len(builds) > 0 {
			out = builds[0]
		}
	})
	return out
}
