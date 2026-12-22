// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package gateway

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/gateway/admin"
	"github.com/ravindu-rev/ruralz/internal/gateway/handover"
	"github.com/ravindu-rev/ruralz/internal/gateway/setting"
	"github.com/ravindu-rev/ruralz/internal/identity"
	"github.com/ravindu-rev/ruralz/internal/nodedir"
	"github.com/ravindu-rev/ruralz/internal/revocation"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/telemetry"
)

// apiKeyHash is the digest a Consumer and a revocation entry name key by.
func apiKeyHash(key string) string {
	d := sha256.Sum256([]byte(key))
	return "sha256:" + hex.EncodeToString(d[:])
}

// writeRevoked replaces the revocation file at path with content, as an
// operator's tool does.
func writeRevoked(t *testing.T, path, content string) {
	t.Helper()
	writeFile(t, path+".tmp", content)
	if err := os.Rename(path+".tmp", path); err != nil {
		t.Fatal(err)
	}
}

// TestRunEnforcesTheRevocationFile checks file mode's
// RURALZ_REVOCATION_FILE on a running Node: the entries it holds at start
// refuse with RZ-AUTH-004 from the first request, a changed file takes
// effect without another Revision, on a credential the auth.basic success
// cache holds too, an unusable one keeps the last valid list and raises
// revocation_file_stale, and one that no longer names a credential admits
// it again.
func TestRunEnforcesTheRevocationFile(t *testing.T) {
	up := upstreamServer(t)
	f := newFixture(t, up.Listener.Addr().String())
	salt := []byte("0123456789abcdef")
	key, err := pbkdf2.Key(sha256.New, "open sesame", salt, identity.MinIterations, 32)
	if err != nil {
		t.Fatal(err)
	}
	enc := base64.RawURLEncoding
	hash := identity.BasicHashPrefix + enc.EncodeToString(salt) + ":" + enc.EncodeToString(key)
	writeFile(t, f.bundle, "apiVersion: ruralz/v1alpha1\nkind: Gateway\nmetadata:\n  name: edge\nspec:\n  admin:\n    port: "+strconv.Itoa(f.adminPort)+
		"\n  listeners:\n    - name: web\n      protocol: http\n      port: "+strconv.Itoa(f.webPort)+"\n"+
		"---\napiVersion: ruralz/v1alpha1\nkind: Upstream\nmetadata:\n  name: orders\nspec:\n  protocol: http\n  endpoints:\n    - address: \""+f.upstream+"\"\n"+
		"---\napiVersion: ruralz/v1alpha1\nkind: Consumer\nmetadata:\n  name: acme\nspec:\n  credentials:\n    apiKeys:\n      - name: leaked\n        hash: "+apiKeyHash("leaked-key")+
		"\n      - name: good\n        hash: "+apiKeyHash("good-key")+"\n    basic:\n      - username: bob\n        hash: \""+hash+"\"\n"+
		"---\napiVersion: ruralz/v1alpha1\nkind: Policy\nmetadata:\n  name: keys\nspec:\n  type: auth.api-key\n  config: {}\n"+
		"---\napiVersion: ruralz/v1alpha1\nkind: Policy\nmetadata:\n  name: users\nspec:\n  type: auth.basic\n  config: {}\n"+
		"---\napiVersion: ruralz/v1alpha1\nkind: Route\nmetadata:\n  name: keyed\nspec:\n  match:\n    path:\n      prefix: /key\n  upstreams:\n    - name: orders\n  policies:\n    - name: keys\n"+
		"---\napiVersion: ruralz/v1alpha1\nkind: Route\nmetadata:\n  name: named\nspec:\n  match:\n    path:\n      prefix: /user\n  upstreams:\n    - name: orders\n  policies:\n    - name: users\n")
	revoked := filepath.Join(t.TempDir(), "revoked.json")
	leaked := `{"item":{"type":"api-key","hash":"` + apiKeyHash("leaked-key") + `"},"reason":"found in a public repository"}`
	bob := `{"item":{"type":"basic","username":"bob"}}`
	writeRevoked(t, revoked, `{"entries":[`+leaked+`]}`)
	n := startNode(t, f.env(map[string]string{setting.EnvRevocationFile: revoked}))
	adminURL := "http://127.0.0.1:" + strconv.Itoa(f.adminPort)
	web := "http://127.0.0.1:" + strconv.Itoa(f.webPort)

	// ask sends a request with one credential and returns its status and
	// error code.
	ask := func(path string, credential func(*http.Request)) (int, string) {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, web+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		credential(req)
		resp, err := client().Do(req)
		if err != nil {
			return 0, err.Error()
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		var body struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
			Code string `json:"code"`
		}
		_ = json.Unmarshal(b, &body)
		return resp.StatusCode, body.Error.Code + body.Code
	}
	withKey := func(key string) func(*http.Request) {
		return func(r *http.Request) { r.Header.Set("X-API-Key", key) }
	}
	asBob := func(r *http.Request) { r.SetBasicAuth("bob", "open sesame") }
	isRevoked := func(path string, credential func(*http.Request)) bool {
		status, code := ask(path, credential)
		return status == http.StatusUnauthorized && code == "RZ-AUTH-004"
	}
	metric := func(line string) bool {
		_, _, body := get(t.Context(), adminURL+admin.PathMetrics, true)
		return strings.Contains(body, line)
	}
	stale := `ruralz_node_degraded_info{reason="revocation_file_stale"} `

	n.eventually("/readyz ready", func() bool {
		code, _, _ := get(t.Context(), adminURL+admin.PathReadyz, false)
		return code == http.StatusOK
	})
	if status, code := ask("/key", withKey("leaked-key")); status != http.StatusUnauthorized || code != "RZ-AUTH-004" {
		t.Errorf("the revoked key got %d %s from the first request on, want 401 RZ-AUTH-004\n%s", status, code, n.logs.String())
	}
	if status, code := ask("/key", withKey("good-key")); status != http.StatusOK {
		t.Errorf("the Consumer's other key got %d %s, want 200", status, code)
	}
	for range 2 { // The second one is a success-cache hit.
		if status, code := ask("/user", asBob); status != http.StatusOK {
			t.Fatalf("bob got %d %s before any entry, want 200", status, code)
		}
	}

	writeRevoked(t, revoked, `{"entries":[`+leaked+`,`+bob+`]}`)
	n.eventually("bob refused", func() bool { return isRevoked("/user", asBob) })
	writeRevoked(t, revoked, `{"entries":[`+leaked+`,`+bob)
	n.eventually("revocation_file_stale", func() bool { return metric(stale + "1") })
	if !isRevoked("/user", asBob) || !isRevoked("/key", withKey("leaked-key")) {
		t.Error("an unusable file dropped the last valid list")
	}
	writeRevoked(t, revoked, `{"entries":[]}`)
	n.eventually("an empty list", func() bool {
		status, _ := ask("/key", withKey("leaked-key"))
		return status == http.StatusOK
	})
	if status, code := ask("/user", asBob); status != http.StatusOK {
		t.Errorf("bob got %d %s with an empty list, want 200", status, code)
	}
	// The Node stays degraded until the list it read is in force.
	n.eventually("the end of revocation_file_stale", func() bool { return metric(stale + "0") })
	if !metric(`ruralz_config_activations_total{code="",result="activated"} 1`) {
		_, _, body := get(t.Context(), adminURL+admin.PathMetrics, true)
		t.Errorf("the file's changes activated another Revision:%s", linesOf(body, "ruralz_config_activations_total"))
	}
	// The mark's age belongs to the signed feed: a file has no mark.
	if !metric("ruralz_node_revocation_mark_age_seconds 0") {
		t.Error("a file-mode Node reports the age of a mark")
	}
}

// TestOpenFeed checks the list of a Control-mode Node: the Filters ask the
// signed feed, whose Cluster is the Enrollment's, the mark's age is
// exported, and a feed that goes silent for more than 30 s degrades the
// Node; an entry handed to the feed refuses its credential.
func TestOpenFeed(t *testing.T) {
	clk := clocktest.New(epoch())
	dir, err := nodedir.Open(filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	held, err := dir.TryLock()
	if err != nil {
		t.Fatal(err)
	}
	rt, err := telemetry.New(telemetry.Options{Service: telemetry.ServiceGateway, NodeID: "n1", Version: "test", Stdout: io.Discard, Clock: clk})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Shutdown(t.Context()) })
	n := &node{clk: clk, s: setting.Settings{Mode: setting.ModeControl}, rt: rt, dir: dir, lock: handover.NewLock()}
	if !n.lock.Take(held) {
		t.Fatal("the lock was not taken")
	}
	t.Cleanup(func() { _ = n.lock.Release() })
	if r := n.buildRevocations(t.Context()); r != nil {
		t.Fatal(r.err)
	}
	if n.revoker() != identity.Revoker(n.feed) || n.feed.Name() != revocation.FeedName {
		t.Fatalf("the Filters ask %T, want the feed", n.revoker())
	}

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sign := func(content any) signed.Envelope {
		env, err := signed.Sign(t.Context(), signed.KeySigner{Key: key}, content)
		if err != nil {
			t.Fatal(err)
		}
		return env
	}
	at := signed.Time{Time: epoch()}
	entry := sign(signed.RevocationEntry{Cluster: "eu-1", StoreEpoch: at, Sequence: 1, Item: json.RawMessage(`{"type":"basic","username":"bob"}`)})
	mark := sign(signed.HighWaterMark{Cluster: "eu-1", StoreEpoch: at, Sequence: 1, IssueTime: at})
	keys := map[string]*ecdsa.PublicKey{mark.KeyID: &key.PublicKey}
	if err := n.feed.Apply([]signed.Envelope{entry}, mark, keys); err == nil {
		t.Error("a Node of no Cluster took an update")
	}
	n.feed.Bind(t.Context(), "eu-1", keys)
	if err := n.feed.Apply([]signed.Envelope{entry}, mark, keys); err != nil {
		t.Fatal(err)
	}
	if !n.revoker().RevokedBasic("bob") || n.revoker().RevokedBasic("alice") || n.feed.Sequence() != 1 {
		t.Errorf("bob refused %v, alice refused %v, sequence %d; want bob alone at 1",
			n.revoker().RevokedBasic("bob"), n.revoker().RevokedBasic("alice"), n.feed.Sequence())
	}
	scrape := func() string {
		w := httptest.NewRecorder()
		rt.MetricsHandler().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", nil))
		return w.Body.String()
	}
	clk.Advance(30 * time.Second)
	if err := n.feed.Apply(nil, mark, keys); err != nil {
		t.Fatal(err)
	}
	gap := `ruralz_node_degraded_info{reason="revocation_sequence_gap"} `
	if out := scrape(); !strings.Contains(out, "ruralz_node_revocation_mark_age_seconds 30\n") || !strings.Contains(out, gap+"0") {
		t.Errorf("a mark of 30 s: %s", linesOf(out, "revocation"))
	}
	clk.Advance(time.Second)
	if err := n.feed.Apply(nil, mark, keys); err != nil {
		t.Fatal(err)
	}
	if out := scrape(); !strings.Contains(out, "ruralz_node_revocation_mark_age_seconds 31\n") || !strings.Contains(out, gap+"1") {
		t.Errorf("a mark of 31 s: %s", linesOf(out, "revocation"))
	}
}

// linesOf returns the lines of s that hold part.
func linesOf(s, part string) string {
	var out strings.Builder
	for line := range strings.SplitSeq(s, "\n") {
		if strings.Contains(line, part) {
			_, _ = out.WriteString("\n" + line)
		}
	}
	return out.String()
}
