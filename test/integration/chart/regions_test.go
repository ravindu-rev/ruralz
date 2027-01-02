// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration && linux

package chart

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/yaml"

	"github.com/ravindu-rev/ruralz/internal/capin"
	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/pluginhost/pluginhosttest"
	"github.com/ravindu-rev/ruralz/internal/relaycert"
	"github.com/ravindu-rev/ruralz/internal/signing"
	"github.com/ravindu-rev/ruralz/internal/signing/signingtest"
	"github.com/ravindu-rev/ruralz/internal/testkit/binaries"
	"github.com/ravindu-rev/ruralz/internal/testkit/gitserver"
	"github.com/ravindu-rev/ruralz/internal/testkit/kubeapi"
	"github.com/ravindu-rev/ruralz/internal/testkit/ociregistry"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
	"github.com/ravindu-rev/ruralz/internal/testkit/pluginartifact"
	"github.com/ravindu-rev/ruralz/internal/testkit/proc"
)

// Where docs/operations/01-deployment-topologies.md adds a second Region with the
// chart, and another Cluster to its relays, and the names that it has there: the
// release edge in the namespace ruralz of either Region, the address that its relays
// advertise, and the hosts. homeHost is the one of port 8090.
const (
	topologiesDoc = "01-deployment-topologies.md"
	regionSteps   = "#### A second Region with the chart"
	clusterSteps  = "#### Another Cluster for the relays of a Region"

	edge         = "edge"
	edgeSpace    = "ruralz"
	edgeControl  = edge + "-control"
	edgeJob      = edgeControl + "-replacement"
	edgeNodes    = edge + "-nodes"
	relayAddress = edgeControl + "-stream." + edgeSpace + ".svc:8091"
	relaysHost   = "control-relays.shop.example"
	streamHost   = "control-stream.shop.example"
	registryHost = "registry.shop.example"
	forgeHost    = "git.example.com"
	issuerHost   = "oidc.example.com"
)

// The Clusters of the two Regions, and one more that the second Region gets, whose
// Nodes are the release edge-b.
const (
	homeCluster  = "prod-eu-west"
	otherCluster = "prod-us-east"
	addedCluster = "prod-us-east-b"
	addedRelease = "edge-b"
)

// regions are the Kubernetes clusters of two Regions, which run beside each other:
// that of the home Region, whose release runs the replicas of Ruralz Control, and
// that of another one, whose release runs relays and Nodes. Each has an API server,
// a network, a DNS and Services of its own, and no route leads from the pods of
// one to those of the other. What joins the two are the load balancers that
// the operator of the home Region sets up, and hosts that serve both, such as the
// registry of the Plugins.
type regions struct {
	t *testing.T
	// chart is the directory of the chart that the operators install, and doc the
	// document by which they do so.
	chart, doc  string
	home, other *kubelet
	// cli is the ruralz of the people.
	cli string
	// public is the certificate authority that every image trusts, and own the one
	// of the operator, which signs the certificate of homeHost.
	public, own *pki.CA
	// root is the trust root, and recovery the key pair that the backups of the home
	// Region are encrypted to, which has the same form.
	root, recovery trustRoot

	forge *gitserver.Server
	repo  *gitserver.Repo
	// files are those of the home release's Secret, by key.
	files map[string]string
	// image is the Plugin of the Bundle.
	image string
	// upstream is that of the Bundle, in the other Region.
	upstream netip.AddrPort

	// homeValues are the values files of the home release, and replicas its pods.
	homeValues []string
	installed  manifest
	replicas   []*podRun
	// otherValues are those of the release in the other Region, and relays and
	// nodes its pods.
	otherValues   []string
	region        manifest
	relays, nodes []*podRun

	op              *operator
	admin, security *person
	// ops is another admin, who runs ruralz with the API token apiToken from the
	// directory desk: one person has one one-time code for every 30 s.
	ops            *person
	desk, apiToken string
	balancers      map[string]*balancer
	// runs counts those of the replacement Job of each cluster.
	runs map[*kubelet]int
}

// newRegions starts the two clusters on a variant, both without a release, with the
// forge and the registry of the home deployment, and the issuer of the service
// accounts of the other one's.
func newRegions(t *testing.T, v variant, bins binaries.Set) *regions {
	t.Helper()
	bins.NeedServed(t, multiRegion())
	r := &regions{
		t: t, chart: multiRegionChart(t, true), doc: topologiesDoc, cli: bins.Ruralz, root: newTrustRoot(t), recovery: newTrustRoot(t),
		desk: t.TempDir(), balancers: map[string]*balancer{}, runs: map[*kubelet]int{},
	}
	authority := func() *pki.CA {
		ca, err := pki.NewCA(pki.CAOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return ca
	}
	r.public, r.own = authority(), authority()
	images := map[string][]string{
		binaries.RuralzControl: {bins.RuralzControl, bins.RuralzControlKube, bins.Ruralz}, binaries.Ruralzd: {bins.Ruralzd},
	}
	at := site{release: edge, namespace: edgeSpace}
	start := func(o clusterOptions) *kubelet {
		k := newKubeletOf(t, v, o, images)
		k.authorities = filepath.Join(k.dir, filepath.Base(authoritiesFile))
		if err := r.public.WriteFile(k.authorities); err != nil {
			t.Fatal(err)
		}
		k.own(k.authorities, 0o644)
		return k
	}
	r.home = start(clusterOptions{
		site: at, device: "rzh", pods: netip.MustParsePrefix("10.96.0.1/16"), services: netip.MustParsePrefix("10.97.0.0/16"),
		issuer: "https://" + issuerHost + "/clusters/eu-west",
	})
	r.other = start(clusterOptions{
		site: at, device: "rzo", pods: netip.MustParsePrefix("10.98.0.1/16"), services: netip.MustParsePrefix("10.99.0.0/16"),
		issuer: "https://" + issuerHost + "/clusters/us-east", empty: true,
	})
	r.upstream = r.other.upstream()

	r.forge = gitserver.Start(t, gitserver.Options{User: "ruralz", Token: rand16(t)})
	r.repo = r.forge.Create("shop/gateway.git")
	r.serve(forgeHost, http.HandlerFunc(r.forge.Answer), r.home)
	r.serve(issuerHost, http.HandlerFunc(r.issuer), r.other)
	credentials, err := os.ReadFile(r.forge.CredentialsFile(t))
	if err != nil {
		t.Fatal(err)
	}
	r.files = map[string]string{
		"key-encryption-key": randomKey(t), "trust-root.pem": r.root.public, "git-token": string(credentials), "webhook-secret": rand16(t),
		"backup.pem": r.recovery.public,
	}
	r.registry()
	return r
}

// rand16 returns a random secret, such as a password.
func rand16(t *testing.T) string {
	t.Helper()
	return hex.EncodeToString([]byte(randomKey(t))[:16])
}

// serve has h answer the HTTPS requests to host from the pods of clusters, with a
// certificate that every image trusts.
func (r *regions) serve(host string, h http.Handler, clusters ...*kubelet) {
	r.t.Helper()
	leaf, err := r.public.Server(host)
	if err != nil {
		r.t.Fatal(err)
	}
	conf, err := leaf.ServerTLS(nil)
	if err != nil {
		r.t.Fatal(err)
	}
	for _, k := range clusters {
		ln, err := (&net.ListenConfig{}).Listen(r.t.Context(), "tcp", netip.AddrPortFrom(k.host(host), 443).String())
		if err != nil {
			r.t.Fatal(err)
		}
		s := &http.Server{Handler: h, TLSConfig: conf.Clone(), ReadHeaderTimeout: limit}
		k.busy.Go(func() { _ = s.ServeTLS(ln, "", "") })
		r.t.Cleanup(func() { _ = s.Close() })
	}
}

// issuer publishes the discovery document and the keys of the service accounts of
// the other Region at their issuer, as a cluster does whose issuer others read.
func (r *regions) issuer(w http.ResponseWriter, req *http.Request) {
	const keys, document = "/openid/v1/jwks", "/.well-known/openid-configuration"
	issuer := r.other.at.issuer
	path, ok := strings.CutPrefix("https://"+issuerHost+req.URL.Path, issuer)
	if !ok || path != keys && path != document {
		http.NotFound(w, req)
		return
	}
	b, err := r.other.api.(*official).Server.Get(req.Context(), path)
	if err == nil && path == document {
		var doc map[string]any
		if err = json.Unmarshal(b, &doc); err == nil {
			doc["jwks_uri"] = issuer + keys
			b, err = json.Marshal(doc)
		}
	}
	if err != nil {
		r.t.Errorf("the issuer of the other Region: %v", err)
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(b) //nolint:gosec // G705: no browser reads it.
}

// The Plugin of the Bundle: where it lies in the registry, and what it answers,
// with status 403.
const (
	pluginRepository = "acme/block"
	blockedBody      = "blocked by a Plugin"
)

// registry starts the registry, which the pods of both Regions reach with the
// credentials that it puts into r.files, and publishes the Plugin of the Bundle,
// whose publisher the home deployment trusts.
func (r *regions) registry() {
	r.t.Helper()
	password, publisher := rand16(r.t), signingtest.NewKey(r.t)
	s := ociregistry.Start(r.t, ociregistry.Options{Auth: ociregistry.AuthBasic, Users: map[string]string{"ruralz": password}})
	r.serve(registryHost, s, r.home, r.other)
	// auth is the container credential file for the registry at host.
	auth := func(host string) string {
		b, err := json.Marshal(map[string]any{"auths": map[string]any{host: map[string]string{"auth": base64.StdEncoding.EncodeToString([]byte("ruralz:" + password))}}})
		if err != nil {
			r.t.Fatal(err)
		}
		return string(b)
	}
	guest := pluginhosttest.NewGuest("response_send")
	guest.Phase("rz_on_request_headers", nil,
		pluginhosttest.Check(guest.Call("response_send", pluginhosttest.I32Const(403), guest.Str(blockedBody)), 0), pluginhosttest.I32Const(1))
	file := filepath.Join(r.t.TempDir(), "auth.json")
	if err := os.WriteFile(file, []byte(auth(s.Host())), 0o600); err != nil {
		r.t.Fatal(err)
	}
	creds, err := signing.ReadCredentialFile(file)
	if err != nil {
		r.t.Fatal(err)
	}
	repo, err := signing.NewRepository(signing.Reference{Registry: s.Host(), Repository: pluginRepository}, signing.RegistryOptions{RootCAs: s.RootCAs(), Credentials: creds})
	if err != nil {
		r.t.Fatal(err)
	}
	pushed := pluginartifact.Push(r.t.Context(), r.t, repo, guest.Encode(), pluginartifact.Options{Sign: publisher})
	r.image = fmt.Sprintf("%s/%s:1.0.0@%s", registryHost, pluginRepository, pushed.Digest)
	r.files["registry-auth.json"], r.files["publisher.pem"] = auth(registryHost), string(publisher.PublicKeyPEM(r.t))
}

// balancer is a load balancer before a Service of the home release.
type balancer struct {
	mu sync.Mutex
	// from are the pods that connected.
	from map[string]bool
}

// connected returns the names of the pods that connected to b since the last call.
func (b *balancer) connected() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := keys(b.from)
	clear(b.from)
	return out
}

// balance sets up a load balancer before a port of a Service of the home release,
// by the name host, for the pods of the other Region alone. It passes TCP through,
// and with a certificate it ends TLS, as an Ingress does, which speaks TLS with the
// replicas too.
func (r *regions) balance(host, service string, port uint16, certificate *pki.Leaf) {
	r.t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(r.t.Context(), "tcp", netip.AddrPortFrom(r.other.host(host), port).String())
	if err != nil {
		r.t.Fatal(err)
	}
	var ends, behind *tls.Config
	if certificate != nil {
		if ends, err = certificate.ServerTLS(nil); err != nil {
			r.t.Fatal(err)
		}
		pins, _ := r.home.Data(kubeapi.ConfigMaps, edge+"-enrollment-pins")
		behind = capin.Client(func() []string { return []string{pins["serverCaSha256"]} }, time.Now)
	}
	b := &balancer{from: map[string]bool{}}
	r.balancers[service] = b
	r.other.open = append(r.other.open, ln)
	r.other.busy.Go(func() {
		for {
			client, err := ln.Accept()
			if err != nil {
				return
			}
			name := r.other.named(client.RemoteAddr().(*net.TCPAddr).AddrPort().Addr())
			b.mu.Lock()
			b.from[name] = true
			b.mu.Unlock()
			go func() {
				defer func() { _ = client.Close() }()
				ctx, cancel := context.WithTimeout(context.Background(), limit)
				defer cancel()
				replica, err := r.home.reach(ctx, r.home.at.namespace, service, int(port))
				if err != nil {
					return
				}
				defer func() { _ = replica.Close() }()
				if ends != nil {
					client, replica = tls.Server(client, ends), tls.Client(replica, behind)
				}
				joined(client, replica)
			}()
		}
	})
}

// joined copies between two connections, each way until it ends.
func joined(a, b net.Conn) {
	var both sync.WaitGroup
	for _, way := range [][2]net.Conn{{a, b}, {b, a}} {
		both.Go(func() {
			_, _ = io.Copy(way[0], way[1])
			if c, ok := way[0].(interface{ CloseWrite() error }); ok {
				_ = c.CloseWrite()
			}
		})
	}
	both.Wait()
}

// named returns the name of the pod at addr, or the address without one.
func (k *kubelet) named(addr netip.Addr) string {
	k.mu.Lock()
	defer k.mu.Unlock()
	for name, p := range k.pods {
		if p.addr == addr.Unmap() {
			return name
		}
	}
	return addr.String()
}

// address returns the address of a Service of the release.
func (k *kubelet) address(service string) netip.Addr {
	k.t.Helper()
	services := k.addressed()
	i := slices.IndexFunc(services, func(s corev1.Service) bool { return s.Name == service })
	if i < 0 {
		k.t.Fatalf("the release has no Service %s with an address", service)
	}
	return netip.MustParseAddr(services[i].Spec.ClusterIP)
}

// values writes a values file.
func values(t *testing.T, v map[string]any) string {
	t.Helper()
	b, err := json.Marshal(v)
	file := filepath.Join(t.TempDir(), "values.json")
	if err := errors.Join(err, os.WriteFile(file, b, 0o600)); err != nil { //nolint:gosec // G703: a file under t.TempDir.
		t.Fatal(err)
	}
	return file
}

// controlValues is a values file with entries of control.config.
func controlValues(t *testing.T, config map[string]any) string {
	t.Helper()
	return values(t, map[string]any{"control": map[string]any{"config": config}})
}

// withFiles returns the arguments of Helm that name values files.
func withFiles(files ...string) []string {
	var out []string
	for _, f := range files {
		out = append(out, "--values", f)
	}
	return out
}

// admitted returns the entries of enrollment.serviceAccounts of a values file.
func admitted(t *testing.T, file string) []any {
	t.Helper()
	b, err := os.ReadFile(file) //nolint:gosec // G304: a values file of the test.
	var v struct {
		Control struct {
			Config struct {
				Enrollment struct {
					ServiceAccounts []any `json:"serviceAccounts"`
				} `json:"enrollment"`
			} `json:"config"`
		} `json:"control"`
	}
	if err := errors.Join(err, yaml.Unmarshal(b, &v)); err != nil {
		t.Fatal(err)
	}
	return v.Control.Config.Enrollment.ServiceAccounts
}

// admitting are the settings with these entries of enrollment.serviceAccounts.
func admitting(entries ...any) map[string]any {
	return map[string]any{"enrollment": map[string]any{"serviceAccounts": entries}}
}

// installHome installs the home release with the values that the documents show for
// one and what a deployment with Plugins, a webhook of its forge and backups has beside
// them, and brings it up with its first administrators and the trust root's anchor set.
// With more values files the last one wins.
func (r *regions) installHome(more ...string) {
	r.t.Helper()
	const files = "/etc/ruralz/files/"
	r.homeValues = append([]string{documentedValues(r.t, r.doc, "#### Chart values"), controlValues(r.t, map[string]any{
		"webhooks":          []any{map[string]any{"source": "https://" + forgeHost + "/shop/gateway.git", "secretFile": files + "webhook-secret"}},
		"registries":        []any{map[string]any{"host": registryHost, "credentialsFile": files + "registry-auth.json"}},
		"pluginTrustPolicy": map[string]any{"keys": []string{r.files["publisher.pem"]}},
		"backup":            map[string]any{"recipientFiles": []string{files + "backup.pem"}},
	})}, more...)
	r.home.SetData(kubeapi.Secrets, edgeControl+"-files", r.files)
	r.installed = r.home.install(r.chart, "", withFiles(r.homeValues...)...)
	r.replicas = r.home.replicas(get[*appsv1.StatefulSet](r.t, r.installed, edgeControl))
	bootstrap := job(r.t, r.installed)
	if code, message := r.home.start(bootstrap.Name+"-1", "", bootstrap.Spec.Template, nil).wait(); code != 0 {
		r.t.Fatalf("the bootstrap Job ended with %d: %s", code, message)
	}
	ready(r.t, "every replica of the home Region is ready", r.replicas)

	pins, _ := r.home.Data(kubeapi.ConfigMaps, edge+"-enrollment-pins")
	trust := capin.Client(func() []string { return []string{pins["serverCaSha256"]} }, time.Now)
	if _, own := r.files["api.crt"]; own {
		var err error
		if trust, err = pki.ClientTLS(r.own, nil); err != nil {
			r.t.Fatal(err)
		}
		trust.ServerName = homeHost
	}
	service := r.home.address(edgeControl + "-api")
	r.op = operatorOver(r.t, trust, func() netip.Addr { return service })
	secret, _ := r.home.Data(kubeapi.Secrets, edgeControl+"-bootstrap")
	r.admin, r.security = r.op.administrators(secret["credential"])
	r.admin.signIn()
	r.security.signIn()
	r.op.anchor(r.security, r.root, r.cli)
}

// ownCertificate gives port 8090 of the home release a certificate of the operator,
// which names homeHost, and returns the values file that it takes.
func (r *regions) ownCertificate() string {
	r.t.Helper()
	leaf, err := r.own.Server(homeHost)
	if err != nil {
		r.t.Fatal(err)
	}
	r.files["api.crt"], r.files["api.key"] = string(leaf.ChainPEM), string(leaf.KeyPEM)
	return controlValues(r.t, map[string]any{"api": map[string]any{"tlsCertFile": "/etc/ruralz/files/api.crt", "tlsKeyFile": "/etc/ruralz/files/api.key"}})
}

// upgradeHome upgrades the home release with more values files, which stay, and
// fails the test when that replaces a pod.
func (r *regions) upgradeHome(more ...string) {
	r.t.Helper()
	r.homeValues = append(r.homeValues, more...)
	before := get[*appsv1.StatefulSet](r.t, r.installed, edgeControl).Spec.Template
	r.installed = r.home.upgrade(r.chart, "", withFiles(r.homeValues...)...)
	equal(r.t, "the pods of the home release after an upgrade", canonical(r.t, get[*appsv1.StatefulSet](r.t, r.installed, edgeControl).Spec.Template), canonical(r.t, before))
}

// addRegion adds the other Region by the steps of the document, with the values that
// they give: whoever operates the deployment does no more than they say. With a
// certificate an Ingress that shows it stands before 8090 of the home Region, and
// without one a load balancer that passes TCP through to the certificate of the
// replicas. With more values files the last one wins.
func (r *regions) addRegion(t *testing.T, ingress *pki.Leaf, more ...string) {
	t.Helper()
	steps, file := documented(t, r.doc, regionSteps), documentedValues(r.t, r.doc, regionSteps)
	// Step 1: open the home Region.
	r.balance(relaysHost, edgeControl+"-relays", 8092, nil)
	r.balance(streamHost, edgeControl+"-stream", 8091, nil)
	r.balance(homeHost, edgeControl+"-api", 8090, ingress)
	// Step 2: define the Cluster and admit its Nodes.
	r.commit("1", homeCluster, otherCluster)
	r.upgradeHome(controlValues(r.t, admitting(slices.Concat(admitted(t, r.homeValues[0]), admitted(t, file))...)))
	// Step 3: create the Secrets.
	dir := t.TempDir()
	var names []string
	for name, body := range map[string]string{
		"api-token": r.op.standingToken(r.admin) + "\n", "api-ca.pem": string(r.own.CertPEM), "registry-auth.json": r.files["registry-auth.json"],
	} {
		file := filepath.Join(dir, name)
		if err := os.WriteFile(file, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		names = append(names, "="+name, "="+file)
	}
	typed := commandsOf(steps, "kubectl ")
	if len(typed) != 3 {
		t.Fatalf("the steps have the commands %q, want three", typed)
	}
	for i, c := range typed {
		if _, err := r.other.api.(*official).typed(strings.NewReplacer(names...).Replace(c)); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			r.other.prepare()
		}
	}
	// Step 4: install.
	r.otherValues = append([]string{file}, more...)
	r.region = r.other.install(r.chart, "", withFiles(r.otherValues...)...)
	r.relays = r.other.replicas(get[*appsv1.StatefulSet](t, r.region, edgeControl))
	set := get[*appsv1.StatefulSet](t, r.region, edgeNodes)
	r.nodes = []*podRun{r.other.replica(set, 0), r.other.replica(set, 1)}
	waiting(t, r.relays...)
	for _, p := range r.nodes {
		if p.started() {
			t.Errorf("%s started before it had the fingerprints of the deployment", p.name)
		}
	}
	// Step 5: the Job does the rest.
	r.replaceRelays(t)
	ready(t, "the relays are ready", r.relays)
	ready(t, "the Nodes are ready", r.nodes)
}

// upgradeRegion upgrades the release in the other Region with values files, and
// returns its objects that this changed.
func (r *regions) upgradeRegion(t *testing.T, files ...string) []string {
	t.Helper()
	r.otherValues = files
	before := r.region
	r.region = r.other.upgrade(r.chart, "", withFiles(files...)...)
	return changed(t, before, r.region)
}

// changed returns the objects that differ between two versions of a release, those
// of one alone too.
func changed(t *testing.T, before, after manifest) []string {
	t.Helper()
	of := func(m manifest) map[string]string {
		out := map[string]string{}
		for _, o := range m.objects {
			out[identity(kind(o), o.GetNamespace(), o.GetName())] = canonical(t, o)
		}
		return out
	}
	old, now := of(before), of(after)
	names := slices.Concat(keys(old), keys(now))
	slices.Sort(names)
	return slices.DeleteFunc(slices.Compact(names), func(name string) bool { return old[name] == now[name] })
}

// commit commits the Bundle whose responses name version, and the Clusters, of
// which each has its Region. The forge tells Ruralz Control, and commit waits until
// that has the Clusters.
func (r *regions) commit(version string, clusters ...string) {
	r.t.Helper()
	var defined strings.Builder
	for _, name := range clusters {
		region := strings.TrimSuffix(strings.TrimPrefix(name, "prod-"), "-b") + "-1"
		fmt.Fprintf(&defined, "---\napiVersion: ruralz/v1beta1\nkind: Cluster\nmetadata: {name: %s}\nspec: {environment: prod, region: %s, rollout: {strategy: all-at-once, autoRollback: true}}\n", name, region)
	}
	r.repo.Commit(r.t, "main", gitserver.Commit{Message: "Release " + version, Time: time.Now(), Files: gitserver.Text(map[string]string{
		"bundle/ruralz.yaml":        strings.NewReplacer("UPSTREAM", r.upstream.String(), "VERSION", version, "IMAGE", r.image).Replace(regionsBundle),
		"control/environments.yaml": "apiVersion: ruralz/v1beta1\nkind: Environment\nmetadata: {name: prod}\nspec: {}\n",
		"control/clusters.yaml":     defined.String(),
	})})
	body := json.RawMessage(`{"ref":"refs/heads/main"}`)
	mac := hmac.New(sha256.New, []byte(r.files["webhook-secret"]))
	mac.Write(body)
	r.op.post("/api/v1/hooks/git", map[string]string{"X-Hub-Signature-256": "sha256=" + hex.EncodeToString(mac.Sum(nil))}, body, http.StatusAccepted, nil)
	eventually(r.t, "Ruralz Control has the Clusters of the commit", func() bool {
		var list struct {
			Clusters []struct {
				Name string `json:"name"`
			} `json:"clusters"`
		}
		r.get("/api/v1/clusters", &list)
		var names []string
		for _, c := range list.Clusters {
			names = append(names, c.Name)
		}
		return slices.Equal(names, slices.Sorted(slices.Values(clusters)))
	})
}

// regionsBundle is the Bundle: every request goes to the Upstream, but those that
// the Plugin blocks. The Plugin has more time than the default, which a busy machine can
// use up before the call gets a processor.
const regionsBundle = `apiVersion: ruralz/v1beta1
kind: Gateway
metadata: {name: edge}
spec:
  listeners: [{name: web, protocol: http, port: 8080}]
---
apiVersion: ruralz/v1beta1
kind: Upstream
metadata: {name: shop}
spec:
  protocol: http
  endpoints: [{address: "UPSTREAM"}]
---
apiVersion: ruralz/v1beta1
kind: Policy
metadata: {name: release}
spec:
  type: headers
  config: {response: {set: [{name: x-release, value: "VERSION"}]}}
---
apiVersion: ruralz/v1beta1
kind: Plugin
metadata: {name: block}
spec:
  image: IMAGE
  abi: ruralz.plugin.v1
  phases: [onRequestHeaders]
  capabilities: [response.send]
  limits: {timeout: 1s}
---
apiVersion: ruralz/v1beta1
kind: Policy
metadata: {name: block}
spec:
  type: plugin
  plugin: block
  filterClass: authz
  failureMode: closed
  config: {}
---
apiVersion: ruralz/v1beta1
kind: Route
metadata: {name: shop}
spec:
  match: {path: {prefix: /}}
  policies: [{name: release}]
  upstreams: [{name: shop}]
---
apiVersion: ruralz/v1beta1
kind: Route
metadata: {name: blocked}
spec:
  match: {path: {prefix: /blocked}}
  policies: [{name: block}]
  upstreams: [{name: shop}]
`

// answer asks the Node of a pod for a page that the Upstream has, and for one that
// the Plugin blocks, and returns the version of the Bundle that answers.
func answer(t *testing.T, p *podRun) (string, error) {
	t.Helper()
	base := "http://" + net.JoinHostPort(p.addr.String(), "8080")
	status, header, body, err := ask(t, &tls.Config{MinVersion: tls.VersionTLS13}, base+"/orders")
	if err == nil && (status != http.StatusOK || body != "hello from /orders") {
		err = fmt.Errorf("%s answers /orders with %d %q", p.name, status, body)
	}
	if err != nil {
		return "", err
	}
	status, _, body, err = ask(t, &tls.Config{MinVersion: tls.VersionTLS13}, base+"/blocked")
	if err == nil && (status != http.StatusForbidden || body != blockedBody) {
		err = fmt.Errorf("%s answers /blocked with %d %q", p.name, status, body)
	}
	return header.Get("X-Release"), err
}

// serves waits until every pod of nodes answers with a version of the Bundle.
func (r *regions) serves(version string, nodes ...*podRun) {
	r.t.Helper()
	eventually(r.t, "the Nodes serve version "+version, func() bool {
		return !slices.ContainsFunc(nodes, func(p *podRun) bool {
			got, err := answer(r.t, p)
			if err != nil {
				r.t.Fatal(err)
			}
			return got != version
		})
	})
}

// visitor asks Nodes for pages, a few a second, one after another.
type visitor struct {
	stop, done chan struct{}
	asked      int
	failed     []error
}

// visit starts a visitor of nodes.
func visit(t *testing.T, nodes ...*podRun) *visitor {
	t.Helper()
	v := &visitor{stop: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(v.done)
		tick := time.NewTicker(50 * time.Millisecond)
		defer tick.Stop()
		for {
			for _, p := range nodes {
				select {
				case <-tick.C:
				case <-v.stop:
					return
				case <-t.Context().Done():
					return
				}
				v.asked++
				if _, err := answer(t, p); err != nil {
					v.failed = append(v.failed, err)
				}
			}
		}
	}()
	return v
}

// leaves ends the visitor, and fails t unless every request had its answer.
func (v *visitor) leaves(t *testing.T) {
	t.Helper()
	close(v.stop)
	<-v.done
	if v.asked == 0 || len(v.failed) > 0 {
		t.Errorf("%d of %d visits of the Nodes failed: %v", len(v.failed), v.asked, errors.Join(v.failed[:min(3, len(v.failed))]...))
	}
}

// replaces runs the replacement Job of k's release once, as its CronJob does every
// minute, and returns how its pod ended.
func (r *regions) replaces(k *kubelet, m manifest) (int, string) {
	r.t.Helper()
	r.runs[k]++
	spec := get[*batchv1.CronJob](r.t, m, edgeJob).Spec.JobTemplate.Spec.Template
	return k.start(fmt.Sprintf("%s-%d", edgeJob, r.runs[k]), "", spec, nil).wait()
}

// replaceRelays runs the replacement Job of the release of relays, which succeeds.
func (r *regions) replaceRelays(t *testing.T) {
	t.Helper()
	if code, message := r.replaces(r.other, r.region); code != 0 {
		t.Fatalf("run %d of the replacement Job of the relays = %d: %s", r.runs[r.other], code, message)
	}
}

// deskDir is the directory of whoever runs ruralz, as that sees it.
const deskDir = "/home/ops"

// ruralz has an admin of the home Region run ruralz with args against Ruralz Control,
// by the name of its REST API, and returns what it prints.
func (r *regions) ruralz(args ...string) string {
	r.t.Helper()
	if r.ops == nil {
		r.ops = r.op.invite(r.admin.stepUp(), "ops", access.RoleAdmin)
		r.ops.signIn()
		var issued struct {
			Token string `json:"token"`
		}
		r.op.post("/api/v1/access/tokens", r.ops.stepUp(), map[string]any{"user": r.ops.name}, http.StatusCreated, &issued)
		r.apiToken = issued.Token
	}
	for name, body := range map[string]string{
		"hosts": r.op.addr().String() + " " + homeHost + "\n", "token": r.apiToken + "\n", "ca.pem": string(r.own.CertPEM),
	} {
		if err := os.WriteFile(filepath.Join(r.desk, name), []byte(body), 0o600); err != nil {
			r.t.Fatal(err)
		}
	}
	args = append(slices.Clone(args), "--control", "https://"+homeHost+":8090", "--token-file", deskDir+"/token", "--ca-file", deskDir+"/ca.pem")
	p, err := proc.Start(r.t.Context(), proc.Spec{
		Name: "ruralz", Path: binDir + "/ruralz", Args: args, Env: []string{"HOME=" + deskDir},
		Container: &proc.Container{Root: r.t.TempDir(), Mounts: []proc.Mount{
			{Source: r.cli, Target: binDir + "/ruralz", ReadOnly: true},
			{Source: r.desk, Target: deskDir},
			{Source: filepath.Join(r.desk, "hosts"), Target: "/etc/hosts", ReadOnly: true},
		}},
	})
	if err != nil {
		r.t.Fatal(err)
	}
	code, err := p.Wait(r.t.Context())
	out, errs := p.Output()
	if err != nil || code != 0 {
		r.t.Fatalf("ruralz %s = %d, %v: %s%s", strings.Join(args, " "), code, err, out, errs)
	}
	return string(out)
}

// nodeView is a Node of GET /api/v1/nodes.
type nodeView struct {
	NodeID    string `json:"nodeId"`
	Cluster   string `json:"cluster"`
	State     string `json:"state"`
	Admission string `json:"admission"`
	Status    *struct {
		Replica      string    `json:"replica"`
		Connected    bool      `json:"connected"`
		ConnectedAt  time.Time `json:"connectedAt"`
		Ready        bool      `json:"ready"`
		ActiveDigest string    `json:"activeDigest"`
	} `json:"status"`
}

// get reads the REST API with the session of the admin.
func (r *regions) get(path string, out any) {
	r.t.Helper()
	if _, err := r.op.do(http.MethodGet, path, r.admin.session, nil, http.StatusOK, out); err != nil {
		r.t.Fatal(err)
	}
}

// streams returns the Nodes of a Cluster that have a Control Stream, by their ID:
// the server that each has it with, and since when.
func (r *regions) streams(cluster string) map[string]string {
	r.t.Helper()
	var list struct {
		Nodes []nodeView `json:"nodes"`
	}
	r.get("/api/v1/nodes?cluster="+url.QueryEscape(cluster), &list)
	out := map[string]string{}
	for _, n := range list.Nodes {
		if n.Cluster != cluster {
			r.t.Errorf("the list of the Nodes of %s has one of %s", cluster, n.Cluster)
		}
		if n.Status != nil && n.Status.Connected {
			out[n.NodeID] = n.Status.Replica + " since " + n.Status.ConnectedAt.Format(time.RFC3339Nano)
		}
	}
	return out
}

// entry is an entry of the audit log.
type entry struct {
	Actor struct {
		Name string `json:"name"`
	} `json:"actor"`
	Action string `json:"action"`
	Target string `json:"target"`
	Source string `json:"source"`
	Result string `json:"result"`
}

// audited returns the entries of an action in the audit log, the newest first.
func (r *regions) audited(action string) []entry {
	r.t.Helper()
	var list struct {
		Entries []struct {
			Entry entry `json:"entry"`
		} `json:"entries"`
	}
	r.get("/api/v1/audit?limit=100&action="+url.QueryEscape(action), &list)
	out := make([]entry, 0, len(list.Entries))
	for _, e := range list.Entries {
		out = append(out, e.Entry)
	}
	return out
}

// targets returns what the entries of an action in the audit log name, of those that
// begin with prefix.
func (r *regions) targets(action, prefix string) []string {
	r.t.Helper()
	var out []string
	for _, e := range r.audited(action) {
		if strings.HasPrefix(e.Target, prefix) {
			out = append(out, e.Target)
		}
	}
	slices.Sort(out)
	return out
}

// tokens returns the join tokens that the home Region made for relays, as its audit
// log names them.
func (r *regions) tokens() []string {
	r.t.Helper()
	return slices.DeleteFunc(r.targets(audit.ActionJoinTokenIssued, ""), func(target string) bool { return !strings.Contains(target, " of a relay for ") })
}

// members returns the replicas and the relays that the home Region has on record.
func (r *regions) members() []member {
	r.t.Helper()
	var list struct {
		Replicas []member `json:"replicas"`
	}
	r.get("/api/v1/replicas", &list)
	return list.Replicas
}

// onRecord returns the relays of members, by the server ID.
func (r *regions) onRecord() map[string]member {
	r.t.Helper()
	out := map[string]member{}
	for _, m := range r.members() {
		if m.Membership == "relay" {
			out[m.ServerID] = m
		}
	}
	return out
}

// voters returns the server IDs of the voters.
func (r *regions) voters() []string {
	r.t.Helper()
	var out []string
	for _, m := range r.members() {
		if m.Membership == "voter" {
			out = append(out, m.ServerID)
		}
	}
	return out
}

// clustersOf returns the Clusters that a relay serves, which the certificate of its
// 8091 names.
func clustersOf(t *testing.T, relay *podRun) []string {
	t.Helper()
	d := &tls.Dialer{Config: &tls.Config{InsecureSkipVerify: true, NextProtos: []string{"h2"}}} //nolint:gosec // G402: the test only reads the certificate.
	conn, err := d.DialContext(t.Context(), "tcp", net.JoinHostPort(relay.addr.String(), "8091"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	named, _ := relaycert.Of(conn.(*tls.Conn).ConnectionState().PeerCertificates[0])
	return named.Clusters
}

// pin gives the Nodes of a release of their own the fingerprints that the Job of the
// relays wrote, with the command of that release's notes.
func (r *regions) pin(t *testing.T, s site) {
	t.Helper()
	o := r.other.api.(*official)
	text, err := o.helm("get", "notes", s.release, "--namespace", s.namespace)
	if err != nil {
		t.Fatal(err)
	}
	commands := commandsOf(section(text, "ENROLLMENT"), "kubectl ")
	if len(commands) != 1 {
		t.Fatalf("the notes of %s have the commands %q below ENROLLMENT, want one", s.release, commands)
	}
	pins, _ := r.other.Data(kubeapi.ConfigMaps, edge+"-enrollment-pins")
	var given []string
	for name, fingerprint := range pins {
		given = append(given, name+"=sha256:HEX", name+"="+fingerprint)
	}
	if _, err := o.typed(strings.NewReplacer(given...).Replace(commands[0])); err != nil {
		t.Fatal(err)
	}
}

// written returns the server IDs of the relays that the replacement Job of the
// other Region wrote down, by their pods.
func (r *regions) written() map[string]string {
	r.t.Helper()
	data, _ := r.other.Data(kubeapi.ConfigMaps, edgeControl+"-relay-ids")
	out := map[string]string{}
	for name, body := range data {
		var rec struct {
			ServerID string `json:"serverId"`
		}
		if err := json.Unmarshal([]byte(body), &rec); err != nil {
			r.t.Errorf("the Job wrote down for %s %s: %v", name, body, err)
		}
		out[name] = rec.ServerID
	}
	return out
}

// reaches checks whether a pod reaches addr, a host and a port: a host outside of
// the cluster by its name in the cluster's DNS. Without a route there is none to it,
// and one that is reached and does not let the pod in refuses the connection.
func reaches(t *testing.T, p *podRun, addr string, want error) {
	t.Helper()
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := netip.ParseAddr(host); err != nil {
		addrs, _ := p.k.addresses(host)
		if len(addrs) == 0 {
			t.Errorf("the DNS of %s does not know %s", p.name, host)
			return
		}
		host = addrs[0].String()
	}
	err = p.net.Do(func() error {
		conn, err := (&net.Dialer{Timeout: limit}).DialContext(t.Context(), "tcp", net.JoinHostPort(host, port))
		if err == nil {
			_ = conn.Close()
		}
		return err
	})
	if !errors.Is(err, want) {
		t.Errorf("%s dials %s: %v, want %v", p.name, addr, err, want)
	}
}
