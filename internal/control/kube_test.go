// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/satoken"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/enrollcred"
	"github.com/ravindu-rev/ruralz/internal/enrolltoken"
	"github.com/ravindu-rev/ruralz/internal/kube"
)

// clusterIssuer is the issuer of the test cluster's service account tokens.
const clusterIssuer = "https://kubernetes.default.svc.cluster.local"

// cluster is the Kubernetes cluster a test replica runs in: its API server,
// and the service account of the replica's Pod.
type cluster struct {
	t   *testing.T
	srv *httptest.Server
	// pod holds the projected service account.
	pod string
	// key signs the cluster's service account tokens.
	key *ecdsa.PrivateKey

	mu sync.Mutex
	// asked counts the requests by method and path, agents by user agent.
	asked, agents map[string]int
	// watches counts the watches that are open.
	watches int
	// status is the last status written to Route shop/orders.
	status string
}

func newCluster(t *testing.T) *cluster {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	c := &cluster{t: t, pod: t.TempDir(), key: key, asked: map[string]int{}, agents: map[string]int{}}
	c.srv = httptest.NewTLSServer(http.HandlerFunc(c.serve))
	t.Cleanup(c.srv.Close)
	for name, content := range map[string]string{
		"ca.crt":    string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.srv.Certificate().Raw})),
		"namespace": "ruralz\n",
		"token":     c.token("system:serviceaccount:ruralz:ruralz-control", "https://kubernetes.default.svc"),
	} {
		if err := os.WriteFile(filepath.Join(c.pod, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return c
}

// token returns a token of the cluster for a service account, valid for an
// hour from the start.
func (c *cluster) token(subject, audience string) string {
	c.t.Helper()
	at := testStart.Unix()
	account := strings.Split(subject, ":")
	claims, err := json.Marshal(map[string]any{
		"iss": clusterIssuer, "aud": []string{audience}, "sub": subject, "iat": at, "nbf": at, "exp": at + 3600,
		"kubernetes.io": map[string]any{"namespace": account[2], "serviceaccount": map[string]any{"name": account[3], "uid": "1"}},
	})
	if err != nil {
		c.t.Fatal(err)
	}
	input := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"ES256","kid":"k1"}`)) + "." + base64.RawURLEncoding.EncodeToString(claims)
	sum := sha256.Sum256([]byte(input))
	r, s, err := ecdsa.Sign(rand.Reader, c.key, sum[:])
	if err != nil {
		c.t.Fatal(err)
	}
	return input + "." + base64.RawURLEncoding.EncodeToString(append(r.FillBytes(make([]byte, 32)), s.FillBytes(make([]byte, 32))...))
}

// serve is the API server: one Route in namespace shop, whose status takes
// writes, no other object, and the keys of its tokens.
func (c *cluster) serve(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	c.asked[r.Method+" "+r.URL.Path]++
	agent, _, _ := strings.Cut(r.UserAgent(), "/")
	c.agents[agent]++
	c.mu.Unlock()
	own, err := os.ReadFile(filepath.Join(c.pod, "token"))
	if err != nil || r.Header.Get("Authorization") != "Bearer "+string(own) {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	const route = `{"apiVersion":"ruralz.io/v1alpha1","kind":"Route","metadata":{"name":"orders","namespace":"shop","resourceVersion":"%s","generation":1,` +
		`"creationTimestamp":"2027-01-04T09:00:00Z","managedFields":[{"manager":"kubectl","operation":"Update","time":"2027-01-04T09:00:00Z"}]},"spec":{}%s}`
	switch path := r.URL.Path; {
	case path == "/openid/v1/jwks":
		point, err := c.key.PublicKey.Bytes()
		if err != nil {
			c.t.Error(err)
		}
		_, _ = fmt.Fprintf(w, `{"keys":[{"kty":"EC","crv":"P-256","use":"sig","kid":"k1","alg":"ES256","x":%q,"y":%q}]}`,
			base64.RawURLEncoding.EncodeToString(point[1:33]), base64.RawURLEncoding.EncodeToString(point[33:]))
	case r.Method == http.MethodPatch && path == "/apis/ruralz.io/v1alpha1/namespaces/shop/routes/orders/status":
		var apply struct {
			Status json.RawMessage `json:"status"`
		}
		if err := json.NewDecoder(r.Body).Decode(&apply); err != nil {
			c.t.Error(err)
		}
		c.mu.Lock()
		c.status = string(apply.Status)
		c.mu.Unlock()
		_, _ = fmt.Fprintf(w, route, "8", `,"status":`+string(apply.Status))
	case r.URL.Query().Get("watch") != "":
		c.mu.Lock()
		c.watches++
		c.mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_ = http.NewResponseController(w).Flush()
		<-r.Context().Done()
		c.mu.Lock()
		c.watches--
		c.mu.Unlock()
	case strings.HasPrefix(path, "/apis/ruralz.io/v1alpha1/namespaces/shop/"):
		items := ""
		if strings.HasSuffix(path, "/routes") {
			items = fmt.Sprintf(route, "7", "")
		}
		_, _ = io.WriteString(w, `{"apiVersion":"ruralz.io/v1alpha1","kind":"List","metadata":{"resourceVersion":"7"},"items":[`+items+`]}`)
	default:
		c.t.Errorf("unexpected request %s %s", r.Method, r.URL)
		w.WriteHeader(http.StatusNotFound)
	}
}

// host makes n's replica run in a Pod of the cluster.
func (c *cluster) host(n *node) {
	c.t.Helper()
	host, port, err := net.SplitHostPort(c.srv.Listener.Addr().String())
	if err != nil {
		c.t.Fatal(err)
	}
	n.env["KUBERNETES_SERVICE_HOST"], n.env["KUBERNETES_SERVICE_PORT"], n.pod = host, port, c.pod
}

// startFirst starts n on its empty data directory and waits until it leads
// with its certificates, as firstServe does, and so takes proposals.
func (n *node) startFirst() {
	n.h.t.Helper()
	n.env[EnvAdvertise] = n.advertise()
	n.start()
	waitFor(n.h.t, "the replica to lead with its certificates", func() bool { return n.leads() && n.issued() })
}

// count returns how often a method and path were asked for.
func (c *cluster) count(request string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.asked[request]
}

// admits is the enrollment.serviceAccounts[] entry of the test cluster's
// Nodes into a Cluster.
func admits(name string) string {
	return "enrollment:\n  serviceAccounts:\n    - {cluster: " + name + ", issuer: " + strconv.Quote(clusterIssuer) + ", audience: ruralz, subjects: [shop/ruralzd]}\n"
}

// TestServiceAccountsOfTheOwnCluster: in a Pod, the verifier asks the
// replica's own API server for the keys, as the replica, and follows the
// entries process configuration has at each token.
func TestServiceAccountsOfTheOwnCluster(t *testing.T) {
	h := newHarness(t)
	n := h.newNode(admits("prod-eu"))
	c := newCluster(t)
	c.host(n)
	n.startFirst()
	v := n.r.serviceAccounts()
	token := c.token("system:serviceaccount:shop:ruralzd", "ruralz")
	if a, err := v.Verify(t.Context(), token); err != nil || a.Cluster != "prod-eu" || a.ServiceAccount != "shop/ruralzd" {
		t.Errorf("Verify = %+v, %v, want prod-eu for shop/ruralzd", a, err)
	}
	if got := c.count("GET /openid/v1/jwks"); got != 1 {
		t.Errorf("%d requests for the keys, want 1", got)
	}
	c.mu.Lock()
	if len(c.agents) != 1 || c.agents[kubeAgent] == 0 {
		t.Errorf("user agents %v, want %s", c.agents, kubeAgent)
	}
	c.mu.Unlock()

	n.writeConfig(admits("prod-us"))
	waitFor(t, "the reload", func() bool {
		h.clk.Advance(DefaultReloadInterval)
		return v.Cluster(token) == "prod-us"
	})
}

// TestServiceAccountEnrollment: a Node in a Pod enrolls with its projected
// service account token and the fingerprints beside it, which name no
// Cluster, into the Cluster its entry names, and is delivered that Cluster's
// Revision; an entry's service account alone is admitted.
func TestServiceAccountEnrollment(t *testing.T) {
	h := newHarness(t)
	n := h.newNode(admits(shop))
	c := newCluster(t)
	c.host(n)
	n.startFirst()
	b := h.bootstrap(t, n)
	n.defineShop(t)
	epoch := n.openEpoch(t)
	minted, err := enrolltoken.Parse(b.c.mint(bearer(b.adminToken)))
	if err != nil {
		t.Fatal(err)
	}
	pins := enrollcred.Pins{ServerCA: minted.ServerCA, TrustRoot: minted.TrustRoot}
	g := h.enroll(t, n, c.token("system:serviceaccount:shop:ruralzd", "ruralz"), pins)
	g.accept(g.open(n), n.deliver(t, epoch, 1))
	if !n.hasAudit(audit.ActionNodeEnrolled, "") {
		t.Error("the enrollment is not in the audit log")
	}
	stranger := h.newGateway(t, pins.ServerCA)
	if _, err := stranger.enroll(n, c.token("system:serviceaccount:shop:other", "ruralz")); !coded(err, controlstream.CodeToken) {
		t.Errorf("another service account: %v, want %s", err, controlstream.CodeToken)
	}
}

// TestKubeClientOutsideAPod: a replica outside Kubernetes has no client and
// still verifies the tokens of other clusters' issuers; one whose service
// account cannot be read says so, and finds it once it is there.
func TestKubeClientOutsideAPod(t *testing.T) {
	h := newHarness(t)
	n := h.newNode(admits("prod-eu"))
	n.startFirst()
	if _, err := n.r.kubeClient(); !errors.Is(err, kube.ErrNotInCluster) {
		t.Errorf("kubeClient outside a Pod: %v, want %v", err, kube.ErrNotInCluster)
	}
	if own, err := (ownCluster{n.r}).Issuer(); own != "" || err != nil {
		t.Errorf("the issuer of no cluster = %q, %v", own, err)
	}
	v := n.r.serviceAccounts()
	c := newCluster(t)
	if got := v.Cluster(c.token("system:serviceaccount:shop:ruralzd", "ruralz")); got != "prod-eu" {
		t.Errorf("Cluster = %q, want prod-eu", got)
	}
	if _, err := v.Verify(t.Context(), "not a token"); !errors.Is(err, satoken.ErrRefused) {
		t.Errorf("Verify of no token: %v, want %v", err, satoken.ErrRefused)
	}
	n.stop()

	n = h.newNode("")
	c.host(n)
	n.pod = filepath.Join(c.pod, "later")
	n.startFirst()
	if _, err := n.r.kubeClient(); err == nil || errors.Is(err, kube.ErrNotInCluster) {
		t.Errorf("kubeClient without a service account: %v, want the file that is missing", err)
	}
	if _, err := (ownCluster{n.r}).Issuer(); err == nil {
		t.Error("the issuer is known without a service account")
	}
	if _, err := (ownCluster{n.r}).Keys(t.Context()); err == nil { //nolint:bodyclose // there is no response to close.
		t.Error("the keys are read without a service account")
	}
	if err := os.Symlink(c.pod, n.pod); err != nil {
		t.Fatal(err)
	}
	first, err := n.r.kubeClient()
	if err != nil {
		t.Fatalf("kubeClient once the service account is there: %v", err)
	}
	if again, err := n.r.kubeClient(); err != nil || again != first {
		t.Errorf("kubeClient again = %p, %v, want the client made before, %p", again, err, first)
	}
	if own, err := (ownCluster{n.r}).Issuer(); own != clusterIssuer || err != nil {
		t.Errorf("the issuer once the service account is there = %q, %v, want %s", own, err, clusterIssuer)
	}
}
