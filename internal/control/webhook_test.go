// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/conversion"
	"github.com/ravindu-rev/ruralz/internal/control/crd"
	"github.com/ravindu-rev/ruralz/internal/control/join"
	"github.com/ravindu-rev/ruralz/internal/control/pki"
	"github.com/ravindu-rev/ruralz/internal/control/replicadir"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/raft"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/kube"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/testkit/kubeapi"
)

const (
	// webhookHost is the name by which the API server calls the webhook of the
	// deployment ruralz in the namespace gateways.
	webhookHost = "ruralz-control-webhook.gateways.svc"
	alpha       = "ruralz.io/v1alpha1"
	beta        = "ruralz.io/v1beta1"
)

// release is a deployment of the Helm chart in the cluster of a test: its
// replicas have the addresses of the chart, which lead to their loopback
// ports, and the Service of its webhook leads to those that are ready.
type release struct {
	*kubernetes
	// serving is what the replicas that start next serve.
	serving milestone.Serving

	mu sync.Mutex
	// pods are the replicas in the order they were made, and ports the
	// addresses at which a replica bound its ports when it last started.
	pods  []*node
	ports map[*node]map[int]string
	// cut is whether the API server does not reach the webhook, as behind a
	// firewall, while the replicas do.
	cut bool
}

// definitions is a ruralz-crds.yaml that stores the objects in the first of
// these versions and serves all of them, as the JSON of its objects: that of
// this release names v1beta1 first, and that of the release before v1alpha1.
func definitions(versions ...string) []string {
	var list []string
	for _, v := range slices.Sorted(slices.Values(versions)) {
		list = append(list, fmt.Sprintf(`{"name":%q,"served":true,"storage":%t}`, v, v == versions[0]))
	}
	more := ""
	if len(versions) == 1 {
		more = `,"conversion":{"strategy":"None"}`
	}
	namespaced, cluster := crd.Resources()
	var out []string
	for scope, kinds := range map[string][]kube.Resource{"Namespaced": namespaced, "Cluster": cluster} {
		for _, k := range kinds {
			out = append(out, fmt.Sprintf(`{"apiVersion":"apiextensions.k8s.io/v1","kind":"CustomResourceDefinition","metadata":{"name":%q},`+
				`"spec":{"group":%q,"names":{"kind":%q,"plural":%q},"scope":%q,"versions":[%s]%s}}`,
				k.String(), k.Group, k.Kind, k.Plural, scope, strings.Join(list, ","), more))
		}
	}
	slices.Sort(out)
	return out
}

// definitionNames are the names of the ten definitions.
func definitionNames() []string {
	namespaced, cluster := crd.Resources()
	var out []string
	for _, k := range append(namespaced, cluster...) {
		out = append(out, k.String())
	}
	slices.Sort(out)
	return out
}

// oneVersion and twoVersions are what a release that serves ruralz/v1alpha1
// alone does, and one that serves ruralz/v1beta1 beside it, and the postgres
// driver.
func oneVersion() milestone.Serving { return milestone.Serving{Release: 2} }

func twoVersions() milestone.Serving {
	return milestone.Serving{Release: 3, Exited: []milestone.Track{milestone.MultiRegion}}
}

// install has the replicas made from now on be those of a deployment of the
// Helm chart whose build serves two apiVersions, in a cluster with the
// definitions of a file with these versions.
func (h *harness) install(versions ...string) *release {
	h.t.Helper()
	r := &release{serving: twoVersions(), ports: map[*node]map[int]string{}}
	r.kubernetes = h.in(kubeapi.Options{Services: func(ctx context.Context, namespace, name string, port int) (net.Conn, error) {
		address := fmt.Sprintf("%s.%s.svc:%d", name, namespace, port)
		r.mu.Lock()
		cut := r.cut
		r.mu.Unlock()
		if cut {
			return nil, fmt.Errorf("dial tcp %s: connect: connection timed out", address)
		}
		return r.dial(ctx, "tcp", address)
	}}, kubeapi.Rule{Resource: kubeapi.Definitions, Verbs: []string{"get", "patch"}, Names: definitionNames()})
	h.chart = r
	r.define(versions...)
	return r
}

// define applies the definitions of a file with these versions.
func (r *release) define(versions ...string) {
	r.h.t.Helper()
	if err := r.Define("kubectl", kubeapi.ClientSide, definitions(versions...)...); err != nil {
		r.h.t.Fatal(err)
	}
}

// cutOff has the API server not reach the webhook, or reach it again.
func (r *release) cutOff(cut bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cut = cut
}

// host makes n the next Pod of the StatefulSet.
func (r *release) host(n *node) {
	r.mu.Lock()
	defer r.mu.Unlock()
	n.address = fmt.Sprintf("ruralz-control-%d.ruralz-control-peers.gateways.svc:8092", len(r.pods))
	r.pods = append(r.pods, n)
}

// options changes those of a replica to a Pod's.
func (r *release) options(n *node, o *Options) {
	serving, listen, tune := r.serving, o.Listen, o.Raft
	r.mu.Lock()
	r.ports[n] = map[int]string{}
	r.mu.Unlock()
	o.Serving, o.Dial = &serving, r.dial
	o.Listen = func(ctx context.Context, port int, loopback bool) (net.Listener, error) {
		ln, err := listen(ctx, port, loopback)
		if err == nil {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.ports[n][port] = ln.Addr().String()
		}
		return ln, err
	}
	o.Raft = func(c *raft.Config) {
		tune(c)
		c.Dial = r.dial
	}
}

// port returns the address at which a replica bound a port, "" for none.
func (r *release) port(n *node, port int) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.ports[n][port]
}

// dial connects to an address of the cluster's network.
func (r *release) dial(ctx context.Context, network, address string) (net.Conn, error) {
	r.mu.Lock()
	pods := slices.Clone(r.pods)
	r.mu.Unlock()
	d := &net.Dialer{}
	for _, n := range pods {
		if n.address == address {
			return d.DialContext(ctx, network, "127.0.0.1:"+n.peerPort)
		}
	}
	if address != webhookHost+":8093" {
		return nil, fmt.Errorf("lookup %s: no such host", address)
	}
	for _, n := range pods {
		if to := r.port(n, PortWebhook); to != "" && r.ready(ctx, n) {
			return d.DialContext(ctx, network, to)
		}
	}
	return nil, fmt.Errorf("dial tcp %s: connect: connection refused", address)
}

// ready asks a replica as the kubelet does whether its Pod is ready.
func (r *release) ready(ctx context.Context, n *node) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+r.port(n, PortAdmin)+"/readyz", nil)
	if err != nil {
		return false
	}
	resp, err := (&http.Client{Transport: &http.Transport{DisableKeepAlives: true}}).Do(req)
	if err != nil {
		return false
	}
	_ = resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// serverRoots returns the server CA of n's deployment.
func (n *node) serverRoots(t *testing.T) *x509.CertPool {
	t.Helper()
	ca, err := n.r.ca.CA(pki.KindServer)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(ca)
	return pool
}

// convert has a replica convert a Route as the API server asks for it, which
// verifies its certificate against roots, and returns that certificate.
func (r *release) convert(ctx context.Context, n *node, roots *x509.CertPool) (*x509.Certificate, error) {
	c := &http.Client{Transport: &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, r.port(n, PortWebhook))
		},
		TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS13, Time: r.h.clk.Now},
	}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+webhookHost+":8093"+conversion.Path+"?timeout=30s", strings.NewReader(
		`{"apiVersion":"apiextensions.k8s.io/v1","kind":"ConversionReview","request":{"uid":"7f1c","desiredAPIVersion":"ruralz.io/v1beta1",`+
			`"objects":[{"apiVersion":"ruralz.io/v1alpha1","kind":"Route","metadata":{"name":"cart"},"spec":{"timeout":"3s"}}]}}`))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	text, err := io.ReadAll(resp.Body)
	const want = `{"apiVersion":"apiextensions.k8s.io/v1","kind":"ConversionReview","response":{"uid":"7f1c",` +
		`"convertedObjects":[{"apiVersion":"ruralz.io/v1beta1","kind":"Route","metadata":{"name":"cart"},"spec":{"timeout":"3s"}}],"result":{"status":"Success"}}}`
	if err != nil || resp.StatusCode != http.StatusOK || string(text) != want {
		return nil, fmt.Errorf("the webhook answered %d %s, %w", resp.StatusCode, text, err)
	}
	return resp.TLS.PeerCertificates[0], nil
}

// conversions returns the names of the definitions by their spec.conversion,
// as JSON.
func (r *release) conversions() map[string][]string {
	r.h.t.Helper()
	out := map[string][]string{}
	for _, name := range definitionNames() {
		o, _ := r.Definition(name)
		spec, _ := o["spec"].(map[string]any)
		b, err := json.Marshal(spec["conversion"])
		if err != nil {
			r.h.t.Fatal(err)
		}
		out[string(b)] = append(out[string(b)], name)
	}
	return out
}

// names waits until every definition names the webhook, with the server CA of
// n's deployment.
func (r *release) names(n *node) {
	r.h.t.Helper()
	ca, err := n.r.ca.CA(pki.KindServer)
	if err != nil {
		r.h.t.Fatal(err)
	}
	bundle := base64.StdEncoding.EncodeToString(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.Raw}))
	r.say(`{"strategy":"Webhook","webhook":{"clientConfig":{"caBundle":"` + bundle + `","service":{"name":"ruralz-control-webhook","namespace":"gateways",` +
		`"path":"/convert","port":8093}},"conversionReviewVersions":["v1"]}}`)
}

// say waits until every definition has the spec.conversion want.
func (r *release) say(want string) {
	r.h.t.Helper()
	r.h.soon("every definition to say "+want, func() bool { return len(r.conversions()[want]) == len(definitionNames()) })
}

// changes returns the resourceVersion of each definition, which every write
// moves.
func (r *release) changes() string {
	var out []string
	for _, name := range definitionNames() {
		o, _ := r.Definition(name)
		meta, _ := o["metadata"].(map[string]any)
		out = append(out, fmt.Sprint(meta["resourceVersion"]))
	}
	return strings.Join(out, " ")
}

// readable checks that the Route orders of the shop is read in each version as
// it is stored, with its spec and status, once none of them changes meanwhile.
func (r *release) readable(when string) {
	r.h.t.Helper()
	var stored map[string]any
	read := map[string]map[string]any{alpha: nil, beta: nil}
	waitFor(r.h.t, "the Route to stay as it is while it is read", func() bool {
		stored, _ = r.Custom("routes", "shop", "orders")
		for v := range read {
			o, err := r.Get(r.h.t.Context(), v, "routes", "shop", "orders")
			if err != nil {
				r.h.t.Fatalf("%s: the Route in %s: %v", when, v, err)
			}
			read[v] = o
		}
		after, _ := r.Custom("routes", "shop", "orders")
		return reflect.DeepEqual(after, stored)
	})
	for v, o := range read {
		if o["apiVersion"] != v {
			r.h.t.Errorf("%s: the Route in %s has the apiVersion %v", when, v, o["apiVersion"])
		}
		o["apiVersion"] = stored["apiVersion"]
		if !reflect.DeepEqual(o, stored) {
			r.h.t.Errorf("%s: the Route in %s is %v, and is stored as %v", when, v, o, stored)
		}
	}
}

// routeReader is a client that follows the Routes of the shop in one version: the
// spec of the Route orders as it last came.
type routeReader struct {
	objects *kube.Objects

	mu   sync.Mutex
	spec string
}

func (f *routeReader) see(objects ...kube.Object) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, o := range objects {
		if o.Name == "orders" {
			f.spec = string(o.Spec)
		}
	}
}

func (f *routeReader) read() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.spec
}

func (f *routeReader) Listed(objects []kube.Object, _ bool) { f.see(objects...) }
func (f *routeReader) Changed(o kube.Object)                { f.see(o) }
func (*routeReader) Deleted(string)                         {}
func (*routeReader) Current()                               {}
func (*routeReader) Failed(error)                           {}

// reader makes a client that is to follow the Routes of the shop in a version.
// A test makes it before any replica needs the cluster: client-go logs to one
// logger of the process, which a new client must not change while others work.
func (r *release) reader(version string) *routeReader {
	t := r.h.t
	t.Helper()
	dir, env := t.TempDir(), r.Env()
	if err := r.Account("reader", kubeapi.Rule{Resource: "routes", Verbs: []string{"list", "watch"}}).WriteFiles(dir); err != nil {
		t.Fatal(err)
	}
	c, err := kube.NewInCluster(kube.Options{LookupEnv: func(k string) (string, bool) { v, ok := env[k]; return v, ok }, ServiceAccountDir: dir, UserAgent: "reader", Clock: r.h.clk})
	if err != nil {
		t.Fatal(err)
	}
	objects, err := c.Objects(crd.Group, version)
	if err != nil {
		t.Fatal(err)
	}
	return &routeReader{objects: objects}
}

// follow follows the Routes until the test ends.
func (f *routeReader) follow(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Go(func() {
		res := kube.Resource{Group: crd.Group, Kind: "Route", Plural: "routes"}
		f.objects.Follow(ctx, res, "shop", kube.ObjectLimit{Objects: 10, Bytes: 1 << 20}, func(int) time.Duration { return time.Second }, f)
	})
	t.Cleanup(func() {
		cancel()
		wg.Wait()
	})
}

// standing is what GET /api/v1/sources says of a definition.
type standing struct {
	Name, Storage, Webhook, Status, Message string
	Versions                                []string
}

// standings asks a replica how the definitions stand.
func (b *bootstrapped) standings(t *testing.T, n *node) []standing {
	t.Helper()
	rep := n.client(t).call(http.MethodGet, "/api/v1/sources", nil, bearer(b.adminToken))
	if rep.status != http.StatusOK {
		t.Fatalf("the sources = %d %s", rep.status, rep.body)
	}
	checkSchema(t, "Sources", rep.body)
	var out struct{ CustomResourceDefinitions []standing }
	rep.json(t, &out)
	return out.CustomResourceDefinitions
}

// stand waits until the sources show all ten definitions with a status, and
// returns them.
func (b *bootstrapped) stand(t *testing.T, n *node, want conversion.Status) []standing {
	t.Helper()
	var out []standing
	n.h.soon("the sources to show ten definitions as "+string(want), func() bool {
		out = b.standings(t, n)
		return len(out) == 10 && !slices.ContainsFunc(out, func(s standing) bool { return s.Status != string(want) })
	})
	return out
}

// TestConversionWebhook: in a cluster whose definitions serve two versions, the
// leader has them name the webhook of its deployment. An object is then read,
// changed and followed in either, its status with it, whichever one it is
// stored in, and an Environment builds the same Revision whichever version a
// client applied an object in.
func TestConversionWebhook(t *testing.T) {
	t.Run("stored in v1beta1", func(t *testing.T) { convertsObjectsStoredIn(t, "v1beta1", "v1alpha1") })
	t.Run("stored in v1alpha1", func(t *testing.T) { convertsObjectsStoredIn(t, "v1alpha1", "v1beta1") })
}

// convertsObjectsStoredIn is TestConversionWebhook for definitions that store
// the objects in one version and serve the other one beside it.
func convertsObjectsStoredIn(t *testing.T, stored, other string) {
	h := newHarness(t)
	k := h.install(stored, other)
	readers := []*routeReader{k.reader("v1alpha1"), k.reader("v1beta1")}
	k.opened()
	n := h.trustedServe(crdSettings)
	b := h.bootstrap(t, n)
	k.names(n)
	h.soon("the first Revision", func() bool { return lastBuild(n, "staging").Succeeded() })
	first := lastBuild(n, "staging")
	k.tells("routes", "shop", "orders", "Accepted", "True Accepted")
	k.readable("as it was applied first")

	for _, f := range readers {
		f.follow(t)
	}
	seen := func(want string) {
		t.Helper()
		h.reads("the timeouts that the clients see", want+" "+want, func() string {
			var out []string
			for _, f := range readers {
				var spec struct{ Timeout string }
				if err := json.Unmarshal([]byte(f.read()), &spec); err != nil {
					return err.Error()
				}
				out = append(out, spec.Timeout)
			}
			return strings.Join(out, " ")
		})
	}
	seen("3s")
	k.applyIn("ruralz.io/"+other, "argocd", "shop", strings.Replace(routeObject, `"timeout":"3s"`, `"timeout":"5s"`, 1))
	seen("5s")
	if o, _ := k.Custom("routes", "shop", "orders"); o["apiVersion"] != "ruralz.io/"+stored {
		t.Errorf("a Route applied in %s is stored in %v, want %s", other, o["apiVersion"], stored)
	}
	h.soon("the Revision of the change", func() bool { return lastBuild(n, "staging").ID != first.ID })
	second := lastBuild(n, "staging")
	if !second.Succeeded() || second.Digest == first.Digest {
		t.Errorf("the change gave %+v, want another Revision than %s", second, first.Digest)
	}
	k.tells("routes", "shop", "orders", "Accepted", "True Accepted")
	k.readable("changed in " + other)

	// The same object in the other version, and then as it was at first.
	k.applyIn("ruralz.io/"+stored, "argocd", "shop", strings.Replace(routeObject, `"timeout":"3s"`, `"timeout":"5s"`, 1))
	k.applyIn("ruralz.io/"+other, "argocd", "shop", routeObject)
	seen("3s")
	h.soon("the first Revision again", func() bool { return lastBuild(n, "staging").Digest == first.Digest })
	for _, b := range n.buildsOf("staging") {
		if b.Digest != first.Digest && b.Digest != second.Digest {
			t.Errorf("a build gave %s, want %s or %s alone", b.Digest, first.Digest, second.Digest)
		}
	}

	for _, s := range b.stand(t, n, conversion.Named) {
		if s.Webhook != "gateways/ruralz-control-webhook" || s.Storage != stored || !slices.Equal(s.Versions, []string{"v1alpha1", "v1beta1"}) || s.Message != "" {
			t.Errorf("the sources show %+v, want one that names the webhook", s)
		}
	}
	for _, c := range k.Conversions() {
		if c.Err != "" || c.Service != "ruralz-control-webhook" || c.Namespace != "gateways" {
			t.Errorf("the API server called %+v", c)
		}
	}
	// A request that takes longer than the clock gives it is tried again, and
	// its definition told of in a later record.
	var named []string
	for line := range strings.Lines(n.out.String()) {
		var rec struct {
			Component, Level, Reason string
			Names                    string `json:"resource_name"`
		}
		if json.Unmarshal([]byte(line), &rec) == nil && rec.Component == componentConversion && rec.Level == "INFO" && rec.Reason == string(conversion.Named) {
			named = append(named, strings.Split(rec.Names, ", ")...)
		}
	}
	slices.Sort(named)
	if got := slices.Compact(named); !slices.Equal(got, definitionNames()) {
		t.Errorf("the log says that %v name the webhook, want every definition", got)
	}
}

// TestConversionWebhookOfEveryReplica: every replica converts, the leader and
// the other one, with a certificate of the server CA that names the webhook's
// Service alone, which it renews, and counts what it converts in its own
// /metrics. One without a leader converts on, and the next leader finds the
// definitions as they are to be.
func TestConversionWebhookOfEveryReplica(t *testing.T) {
	h := newGroup(t)
	h.settings = crdSettings
	k := h.install("v1beta1", "v1alpha1")
	k.opened()
	first := h.firstServe("")
	second := h.joined(t, first, "")
	k.names(first)
	roots := first.serverRoots(t)
	issued := map[*node]time.Time{}
	counts := regexp.MustCompile(`(?m)^ruralz_control_crd_conversions_total\{result="converted"\} [1-9]`)
	for _, n := range []*node{first, second} {
		waitFor(t, "the certificate of the webhook", func() bool {
			h.walk(controlstore.ReportInterval)
			return n.r.creds.webhook.leaf() != nil
		})
		leaf, err := k.convert(t.Context(), n, roots)
		if err != nil {
			t.Fatalf("%s: %v", n.address, err)
		}
		if !slices.Equal(leaf.DNSNames, []string{webhookHost}) || len(leaf.IPAddresses) != 0 || !slices.Equal(leaf.ExtKeyUsage, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}) || leaf.NotAfter.Sub(pki.IssuedAt(leaf)) != pki.LeafLifetime {
			t.Errorf("%s: the certificate names %v %v for %v, valid %v", n.address, leaf.DNSNames, leaf.IPAddresses, leaf.ExtKeyUsage, leaf.NotAfter.Sub(pki.IssuedAt(leaf)))
		}
		issued[n] = leaf.NotBefore
		if _, metrics := n.admin(t, "/metrics", true); !counts.MatchString(metrics) {
			t.Errorf("%s converted a Route, and its /metrics count no conversion", n.address)
		}
	}

	h.clk.Advance(pki.LeafLifetime * 2 / 3)
	for n, before := range issued {
		waitFor(t, "the renewed certificate", func() bool {
			h.walk(controlstore.ReportInterval)
			return n.r.creds.webhook.leaf().NotBefore.After(before)
		})
		if leaf, err := k.convert(t.Context(), n, roots); err != nil || !leaf.NotBefore.After(before) {
			t.Errorf("%s: after the renewal: %v", n.address, err)
		}
	}

	names := k.changes()
	first.stop()
	if h.server != nil {
		// The last replica leads a deployment in a database, until that goes
		// too.
		waitFor(t, "the second replica to lead", second.leads)
		h.server.Stop()
	}
	waitFor(t, "the second replica to have no leader", func() bool { return !second.leads() })
	if _, err := k.convert(t.Context(), second, roots); err != nil {
		t.Errorf("without a leader: %v", err)
	}
	k.readable("without a leader")
	second.stop()
	if c, err := k.dial(t.Context(), "tcp", webhookHost+":8093"); err == nil {
		_ = c.Close()
		t.Error("a stopped replica takes connections on 8093")
	}
	if h.server != nil {
		h.server.Restart()
	}
	second.start()
	first.start()
	h.soon("a leader that looked", func() bool {
		return first.r.definitions.States() != nil || second.r.definitions.States() != nil
	})
	if got := k.changes(); got != names {
		t.Errorf("the next leader changed the definitions from %s to %s", names, got)
	}
}

// TestConversionWebhookOfAnExistingDeployment: a deployment of a release that
// serves one apiVersion opens no 8093, holds no certificate for it and looks at
// no definition. Its replica gets the certificate at the first start of a
// release that serves two, from its own CA and without an operator, and keeps
// the others.
func TestConversionWebhookOfAnExistingDeployment(t *testing.T) {
	h := newHarness(t)
	k := h.install("v1alpha1")
	k.serving = oneVersion()
	k.opened()
	n := h.trustedServe(crdSettings)
	b := h.bootstrap(t, n)
	h.soon("the first Revision", func() bool { return lastBuild(n, "staging").Succeeded() })
	if to := k.port(n, PortWebhook); to != "" || n.r.webhook != nil {
		t.Errorf("a release of one apiVersion serves 8093 at %q", to)
	}
	if _, err := os.Stat(filepath.Join(n.dir, string(replicadir.Webhook))); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a release of one apiVersion has a credential for 8093: %v", err)
	}
	if got := b.standings(t, n); got != nil {
		t.Errorf("a release of one apiVersion says of the definitions %+v", got)
	}
	for _, r := range k.Requests() {
		if r.Resource == kubeapi.Definitions {
			t.Errorf("a release of one apiVersion asked for a definition: %+v", r)
		}
	}
	serial := n.r.creds.server.leaf().SerialNumber
	n.stop()

	k.serving = twoVersions()
	n.start()
	waitFor(t, "the certificate of the webhook", func() bool { return n.r.creds.webhook.leaf() != nil })
	if _, err := k.convert(t.Context(), n, n.serverRoots(t)); err != nil {
		t.Errorf("after the upgrade: %v", err)
	}
	if n.r.creds.server.leaf().SerialNumber.Cmp(serial) != 0 {
		t.Error("the upgrade replaced the 8091 certificate")
	}
	for _, s := range b.stand(t, n, conversion.Single) {
		if s.Webhook != "" {
			t.Errorf("a definition of one version stands as %+v", s)
		}
	}
	k.define("v1alpha1", "v1beta1")
	k.names(n)
	k.readable("after the definitions of the next release")
}

// earlierLeader has the replicas that start next answer a request for
// certificates as the release before the webhook does, whose request has no
// member for it.
func (h *harness) earlierLeader() {
	h.onStatus(func(answer controlstore.StatusHandler) controlstore.StatusHandler {
		return func(ctx context.Context, from controlstore.PeerIdentity, kind string, payload json.RawMessage) (json.RawMessage, error) {
			var known struct{ Peer, Server, API []byte }
			if kind == statusCertificates {
				if err := decodeStrict(payload, &known); err != nil {
					return nil, errcode.Errorf(join.CodeRefused, "a malformed certificates request: %v", err)
				}
			}
			return answer(ctx, from, kind, payload)
		}
	})
}

// TestConversionWebhookUnderAnEarlierLeader: while an upgrade restarts one
// replica after the other, a leader of the earlier release refuses the
// certificate it knows nothing of. The upgraded replica gets its others all the
// same, and warns of nothing; it has the last one once a leader knows it.
func TestConversionWebhookUnderAnEarlierLeader(t *testing.T) {
	h := newGroup(t)
	k := h.install("v1alpha1")
	h.binary, k.serving = "0.3.0", oneVersion()
	h.earlierLeader()
	first := h.firstServe("")
	h.binary, k.serving, h.tweak = "0.4.0", twoVersions(), nil
	second := h.joined(t, first, "")
	leader, _ := second.r.store.Leader()
	if string(leader) != first.r.id {
		t.Fatalf("%s leads, want the earlier replica", leader)
	}
	before := second.r.creds.server.leaf().NotBefore
	h.clk.Advance(pki.LeafLifetime * 2 / 3)
	waitFor(t, "the other certificates to be renewed", func() bool {
		h.walk(controlstore.ReportInterval)
		return second.r.creds.server.leaf().NotBefore.After(before) && second.r.creds.api.leaf().NotBefore.After(before) && second.r.creds.peer.leaf().NotBefore.After(before)
	})
	if leaf := second.r.creds.webhook.leaf(); leaf != nil {
		t.Errorf("an earlier leader issued a certificate for %v", leaf.DNSNames)
	}
	if _, err := k.convert(t.Context(), second, first.serverRoots(t)); err == nil {
		t.Error("a replica without the certificate converts")
	}
	if out := second.out.String(); strings.Contains(out, "certificate renewal failed") {
		t.Errorf("the replica tells of what the upgrade will bring:\n%s", out)
	}

	first.stop()
	first.start()
	for _, n := range []*node{first, second} {
		waitFor(t, "the certificate of the webhook", func() bool {
			h.walk(controlstore.ReportInterval)
			return n.r.creds.webhook.leaf() != nil
		})
		if _, err := k.convert(t.Context(), n, n.serverRoots(t)); err != nil {
			t.Errorf("%s after the upgrade: %v", n.address, err)
		}
	}
}

// TestConversionWebhookCertificate: the leader names the webhook's Service in
// the certificate of a replica of the Helm chart by the address that the
// membership holds, and issues none to a replica with another address. A
// certificate for another Service is none.
func TestConversionWebhookCertificate(t *testing.T) {
	h := newHarness(t)
	h.install("v1alpha1")
	n := h.firstServe("")
	csr, err := n.r.dir.CSR(replicadir.Webhook)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range []struct{ id, address, want string }{
		{"01JRBPNC0000000000000000AA", "ruralz-control-7.ruralz-control-peers.gateways.svc:8092", webhookHost},
		{"01JRBPNC0000000000000000AB", "edge-control-0.edge-control-peers.edge.svc:8092", "edge-control-webhook.edge.svc"},
		{"01JRBPNC0000000000000000AC", "10.0.0.7:8092", ""},
	} {
		n.propose(nil, controlstore.AddPending{Member: controlstore.PendingMember{ServerID: controlstore.ServerID(m.id), Address: m.address, At: h.clk.Now()}})
		a, err := n.r.issue(m.id, certificatesRequest{Webhook: csr})
		if m.want == "" {
			if code, _ := errcode.CodeOf(err); code != join.CodeRefused || !strings.Contains(err.Error(), m.address+", which is no address of the Helm chart") {
				t.Errorf("a certificate for a replica at %s = %v, want %s", m.address, err, join.CodeRefused)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		leaf, err := x509.ParseCertificate(a.Webhook[0])
		if err != nil || !slices.Equal(leaf.DNSNames, []string{m.want}) || len(a.Webhook) != 2 {
			t.Errorf("the certificate of a replica at %s names %v, %v, want %s", m.address, leaf.DNSNames, err, m.want)
		}
	}

	waitFor(t, "the certificate of the webhook", func() bool { return n.r.creds.webhook.leaf() != nil })
	for host, kept := range map[string]bool{webhookHost: true, "other-control-webhook.gateways.svc": false} {
		c, err := loadCredentials(n.r.dir, n.r.start, host)
		if err != nil {
			t.Fatal(err)
		}
		due, _ := c.due(h.clk.Now())
		if (c.webhook.leaf() != nil) != kept || slices.Contains(due, replicadir.Webhook) == kept {
			t.Errorf("for the Service at %s the certificate is held: %t, and to be renewed: %v", host, c.webhook.leaf() != nil, due)
		}
	}
}

// TestConversionWebhookPort: 8093 is bound as the other ports are, on loopback
// alone with RURALZ_BIND_LOOPBACK=true, and a port that another process holds
// refuses the start. A replica whose address is none of the Helm chart's binds
// none.
func TestConversionWebhookPort(t *testing.T) {
	h := newHarness(t)
	serving := twoVersions()
	type bound struct {
		port     int
		loopback bool
	}
	for _, tc := range []struct {
		name, address string
		want          []bound
	}{
		{"a Pod of the chart", "ruralz-control-0.ruralz-control-peers.gateways.svc:8092", []bound{{8090, true}, {8091, true}, {8092, true}, {9902, true}, {8093, true}}},
		{"a virtual machine", "", []bound{{8090, true}, {8091, true}, {8092, true}, {9902, true}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if h.database != "" {
				tc.want = slices.DeleteFunc(tc.want, func(b bound) bool { return b.port == PortPeer })
			}
			var ports []bound
			h.tweak = func(o *Options) {
				listen := o.Listen
				o.Serving = &serving
				o.Listen = func(ctx context.Context, port int, loopback bool) (net.Listener, error) {
					ports = append(ports, bound{port, loopback})
					if port == PortWebhook {
						return nil, errors.New("address already in use")
					}
					return listen(ctx, port, loopback)
				}
			}
			n := h.newNode("")
			n.address = tc.address
			n.env[EnvAdvertise], n.env[EnvBindLoopback] = n.advertise(), "true"
			r, err := start(t.Context(), n.options(), n.out)
			if err == nil {
				n.r, n.sigs = r, nil
				r.abort(t.Context())
				n.r = nil
			}
			if tc.address != "" && (exitOf(err) != ExitRefused || !strings.Contains(err.Error(), "bind port 8093: address already in use")) || tc.address == "" && err != nil {
				t.Errorf("start = %v", err)
			}
			if !slices.Equal(ports, tc.want) {
				t.Errorf("bound %v, want %v", ports, tc.want)
			}
		})
	}
}

// failingListener ends the first Accept with an error.
type failingListener struct{ net.Listener }

func (failingListener) Accept() (net.Conn, error) { return nil, errors.New("too many open files") }

// TestConversionWebhookThatEnds: a replica whose 8093 stops serving fails, as
// one whose 8090 does, so that something starts it again.
func TestConversionWebhookThatEnds(t *testing.T) {
	h := newHarness(t)
	h.install("v1alpha1")
	h.tweak = func(o *Options) {
		listen := o.Listen
		o.Listen = func(ctx context.Context, port int, loopback bool) (net.Listener, error) {
			ln, err := listen(ctx, port, loopback)
			if port == PortWebhook && err == nil {
				ln = failingListener{ln}
			}
			return ln, err
		}
	}
	n := h.newNode("")
	n.env[EnvAdvertise] = n.advertise()
	n.launch()
	select {
	case code := <-n.exit:
		if code != ExitFailure || !strings.Contains(n.out.String(), "too many open files") {
			t.Errorf("exit = %d, want %d and why", code, ExitFailure)
		}
	case <-time.After(waitBound):
		t.Fatal("the replica serves on without 8093")
	}
	n.r = nil
}

// TestRetiredDeploymentLeavesTheDefinitions: the replicas of a deployment that
// a restored one replaced are not ready, so its Service leads to none of them.
// Its leader takes the webhook out of the definitions, whose objects stay
// readable in both versions, once, and never names it again.
func TestRetiredDeploymentLeavesTheDefinitions(t *testing.T) {
	h := newHarness(t)
	h.settings = crdSettings
	k := h.install("v1beta1", "v1alpha1")
	k.opened()
	n, b, _, record := h.retirable(t)
	k.names(n)
	k.readable("before the record")
	teller := h.enrolled(t, n, b.c.mint(bearer(b.adminToken)))
	_ = teller.present(n, record)
	n.closes(t, "the retired leader")
	k.say(`{"strategy":"None"}`)
	k.readable("once the deployment is retired")
	waitFor(t, "the log to say why the definitions name no webhook", func() bool {
		return strings.Contains(n.out.String(), "this deployment is retired, and names its webhook no longer")
	})
	left := k.changes()
	n.stop()
	n.start()
	n.closes(t, "the retired leader after a restart")
	waitFor(t, "the restarted replica to lead", n.leads)
	for range 3 {
		h.walk(conversion.LookInterval)
		pause()
	}
	if got := k.changes(); got != left {
		t.Errorf("the retired deployment changed the definitions again: %s, then %s", left, got)
	}
}
