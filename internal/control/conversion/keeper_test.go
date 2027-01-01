// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package conversion

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/control/config"
	"github.com/ravindu-rev/ruralz/internal/control/crd"
	"github.com/ravindu-rev/ruralz/internal/control/deployment"
	"github.com/ravindu-rev/ruralz/internal/kube"
	"github.com/ravindu-rev/ruralz/internal/testkit/kubeapi"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
	"github.com/ravindu-rev/ruralz/internal/testkit/versions"
)

const (
	routesDefinition = "routes.ruralz.io"
	clustersDefined  = "clusters.ruralz.io"
)

// gateways and edge are the webhooks of two deployments of the Helm chart.
func gateways() deployment.Service {
	return deployment.Service{Namespace: "gateways", Name: "ruralz-control-webhook"}
}

func edge() deployment.Service {
	return deployment.Service{Namespace: "edge", Name: "edge-control-webhook"}
}

// file is a ruralz-crds.yaml with these versions, of which one is stored, as
// the JSON of its objects; more are other members of each spec.
func file(more, stored string, versions ...string) []string {
	var list []string
	for _, v := range versions {
		list = append(list, fmt.Sprintf(`{"name":%q,"served":true,"storage":%t}`, v, v == stored))
	}
	namespaced, _ := crd.Resources()
	var out []string
	for _, res := range resources() {
		scope := "Cluster"
		if slices.Contains(namespaced, res) {
			scope = "Namespaced"
		}
		out = append(out, fmt.Sprintf(`{"apiVersion":"apiextensions.k8s.io/v1","kind":"CustomResourceDefinition","metadata":{"name":%q},`+
			`"spec":{"group":%q,"names":{"kind":%q,"plural":%q},"scope":%q,"versions":[%s]%s}}`,
			res.String(), res.Group, res.Kind, res.Plural, scope, strings.Join(list, ","), more))
	}
	return out
}

// oneVersion is the file of a release that serves one version, olderStored that
// of the next, which goes on storing it, and twoVersions the one after that,
// which stores the version that came with it.
func oneVersion() []string  { return file(`,"conversion":{"strategy":"None"}`, "v1alpha1", "v1alpha1") }
func olderStored() []string { return file("", "v1alpha1", "v1alpha1", "v1beta1") }
func twoVersions() []string { return file("", "v1beta1", "v1alpha1", "v1beta1") }

// cluster is a Kubernetes cluster: its API server, and the webhooks behind
// its Services.
type cluster struct {
	*kubeapi.Server
	t     *testing.T
	clock *clocktest.Fake
	ca    *pki.CA

	mu sync.Mutex
	// webhooks are the addresses behind the Services that answer, and cut is
	// whether the API server does not reach them.
	webhooks map[string]string
	cut      bool
	// asked counts the connections of leaders.
	asked int
}

// newCluster returns a cluster with the definitions of a file and a Route
// "cart" of the namespace shop.
func newCluster(t *testing.T, definitions []string) *cluster {
	t.Helper()
	c := &cluster{t: t, clock: clocktest.New(start()), ca: newCA(t), webhooks: map[string]string{}}
	s, err := kubeapi.New(kubeapi.Options{Now: c.clock.Now, Services: func(ctx context.Context, namespace, name string, port int) (net.Conn, error) {
		c.mu.Lock()
		cut := c.cut
		c.mu.Unlock()
		if cut {
			return nil, errors.New("connection timed out")
		}
		return c.connect(ctx, fmt.Sprintf("%s:%d", deployment.Service{Namespace: namespace, Name: name}.Host(), port))
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	c.Server = s
	c.define("kubectl", kubeapi.ClientSide, definitions...)
	if err := s.Apply("kubectl", "shop", `{"apiVersion":"ruralz.io/v1alpha1","kind":"Route","metadata":{"name":"cart"},"spec":{"hostnames":["cart.test"]}}`); err != nil {
		t.Fatal(err)
	}
	return c
}

func (c *cluster) define(manager string, how kubeapi.How, definitions ...string) {
	c.t.Helper()
	if err := c.Define(manager, how, definitions...); err != nil {
		c.t.Fatal(err)
	}
}

// connect connects to an address of the cluster's network.
func (c *cluster) connect(ctx context.Context, address string) (net.Conn, error) {
	c.mu.Lock()
	to, ok := c.webhooks[address]
	c.mu.Unlock()
	if !ok {
		return nil, errors.New("connection refused")
	}
	return (&net.Dialer{}).DialContext(ctx, "tcp", to)
}

// cutOff has the API server not reach any webhook, or reach them again.
func (c *cluster) cutOff(cut bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cut = cut
}

// serve puts a webhook of this release behind s, with a certificate of ca, in
// place of the one that was there.
func (c *cluster) serve(s deployment.Service, ca *pki.CA) {
	c.t.Helper()
	cert := leafOf(c.t, ca, s.Host())
	addr := serveWebhook(c.t, NewWebhook(WebhookOptions{Converters: versions.All()}), func() (*tls.Certificate, error) { return cert, nil })
	c.put(s, addr)
}

// stop leaves nothing behind s.
func (c *cluster) stop(s deployment.Service) { c.put(s, "") }

func (c *cluster) put(s deployment.Service, addr string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	key := fmt.Sprintf("%s:%d", s.Host(), Port)
	if c.webhooks[key] = addr; addr == "" {
		delete(c.webhooks, key)
	}
}

// cart checks that the Route is as readable in the version it is not stored in
// as text says, "" for one that is read. Nothing keeps it from being read in
// the version it is stored in.
func (c *cluster) cart(want string) {
	c.t.Helper()
	stored, _ := c.Custom("routes", "shop", "cart")
	for _, v := range []string{alpha, beta} {
		o, err := c.Get(c.t.Context(), v, "routes", "shop", "cart")
		switch {
		case v == stored["apiVersion"] || want == "":
			if err != nil || o["apiVersion"] != v {
				c.t.Errorf("the Route in %s = %v, %v", v, o["apiVersion"], err)
			}
		case err == nil || !strings.Contains(err.Error(), want):
			c.t.Errorf("the Route in %s = %v, want an error with %q", v, err, want)
		}
	}
}

// versions returns the resourceVersion of each definition, which every write
// moves.
func (c *cluster) versions() map[string]string {
	out := map[string]string{}
	for _, res := range resources() {
		if o, ok := c.Definition(res.String()); ok {
			out[res.String()], _ = o["metadata"].(map[string]any)["resourceVersion"].(string)
		}
	}
	return out
}

// conversion returns the spec.conversion of a definition as text.
func (c *cluster) conversion(name string) string {
	o, _ := c.Definition(name)
	spec, _ := o["spec"].(map[string]any)
	b, err := json.Marshal(spec["conversion"])
	if err != nil {
		c.t.Fatal(err)
	}
	return string(b)
}

// stanza is the spec.conversion that names s, whose certificate verifies
// against cas.
func stanza(s deployment.Service, cas ...*pki.CA) string {
	var bundle []byte
	for _, ca := range cas {
		bundle = append(bundle, ca.CertPEM...)
	}
	return fmt.Sprintf(`{"strategy":"Webhook","webhook":{"clientConfig":{"caBundle":%q,"service":{"name":%q,"namespace":%q,"path":"/convert","port":8093}},"conversionReviewVersions":["v1"]}}`,
		base64.StdEncoding.EncodeToString(bundle), s.Name, s.Namespace)
}

const none = `{"strategy":"None"}`

// rights are those that the Helm chart grants for the definitions, and to
// read the objects.
func rights() []kubeapi.Rule {
	names := make([]string, 0, 10)
	for _, res := range resources() {
		names = append(names, res.String())
	}
	return []kubeapi.Rule{{Resource: kubeapi.Definitions, Verbs: []string{"get", "patch"}, Names: names}, {Resource: "*", Verbs: []string{"list"}}}
}

// connector returns the API of the cluster for a deployment with these rights.
func (c *cluster) connector(account string, rules ...kubeapi.Rule) func() (API, error) {
	c.t.Helper()
	dir := c.t.TempDir()
	if err := c.Account(account, rules...).WriteFiles(dir); err != nil {
		c.t.Fatal(err)
	}
	env := c.Env()
	return func() (API, error) {
		client, err := kube.NewInCluster(kube.Options{LookupEnv: func(k string) (string, bool) { v, ok := env[k]; return v, ok }, ServiceAccountDir: dir, UserAgent: "ruralz-control", Clock: c.clock, QPS: -1})
		if err != nil {
			return nil, err
		}
		d, err := client.Definitions()
		if err != nil {
			return nil, err
		}
		o, err := client.Objects(crd.Group, "v1alpha1", "v1beta1")
		return struct {
			*kube.Definitions
			*kube.Objects
		}{d, o}, err
	}
}

// leader is the leader of a deployment, whose looks a test makes.
type leader struct {
	*cluster
	k    *Keeper
	term *term
	log  *bytes.Buffer
	// What the Control Store and process configuration say.
	bound []string
	kinds bool
	serve []string
	cas   []*pki.CA
	err   error
	// next is when the leader looks again.
	next time.Duration
}

// lead returns the leader of the deployment with the webhook s, which reads
// the objects of the namespace shop and the cluster-scoped kinds.
func (c *cluster) lead(s deployment.Service, connect func() (API, error)) *leader {
	c.t.Helper()
	l := &leader{cluster: c, log: new(bytes.Buffer), bound: []string{"shop"}, kinds: true, serve: []string{"ruralz/v1alpha1", "ruralz/v1beta1"}, cas: []*pki.CA{c.ca}}
	if connect == nil {
		connect = c.connector(s.Namespace, rights()...)
	}
	l.k = NewKeeper(KeeperOptions{
		Settings: func() config.CRD {
			out := config.CRD{ControlKinds: l.kinds}
			for _, ns := range l.bound {
				out.Bindings = append(out.Bindings, config.CRDBinding{Namespace: ns, Environment: "prod"})
			}
			return out
		},
		Versions: func() ([]string, error) { return l.serve, l.err },
		CAs: func() ([]byte, error) {
			var out []byte
			for _, ca := range l.cas {
				out = append(out, ca.CertPEM...)
			}
			return out, nil
		},
		Service: s, Connect: connect, Converters: versions.All(), Clock: c.clock, Logger: slog.New(slog.NewTextHandler(l.log, nil)),
		Dial: func(ctx context.Context, _, address string) (net.Conn, error) {
			c.mu.Lock()
			c.asked++
			c.mu.Unlock()
			return c.connect(ctx, address)
		},
	})
	l.term = newTerm(l.k)
	return l
}

// look has the leader look at the definitions after d, and checks how they
// stand: want is a status of all of them, or the names beside others such as
// "named, missing routes.ruralz.io".
func (l *leader) look(d time.Duration, want string) {
	l.t.Helper()
	l.clock.Advance(d)
	w, err := l.k.wishes()
	if err != nil {
		l.t.Fatal(err)
	}
	l.next = l.term.look(l.t.Context(), w, l.clock.Now())
	names := map[Status][]string{}
	for _, s := range l.k.States() {
		names[s.Status] = append(names[s.Status], s.Name)
	}
	var most Status
	for status := range names {
		if len(names[status]) > len(names[most]) {
			most = status
		}
	}
	got := string(most)
	delete(names, most)
	for _, status := range slices.Sorted(maps.Keys(names)) {
		got += ", " + string(status) + " " + strings.Join(names[status], " ")
	}
	if got != want {
		l.t.Errorf("the definitions are %s, want %s: %+v", got, want, l.k.States())
	}
}

// state returns the Routes' definition as the last look saw it.
func (l *leader) state() State {
	l.t.Helper()
	all := l.k.States()
	i := slices.IndexFunc(all, func(s State) bool { return s.Name == routesDefinition })
	if i < 0 {
		l.t.Fatalf("no state of %s: %+v", routesDefinition, all)
	}
	return all[i]
}

// says checks the message of the Routes' definition.
func (l *leader) says(want string) {
	l.t.Helper()
	if got := l.state().Message; got != want && (want == "" || !strings.HasPrefix(got, want)) {
		l.t.Errorf("message = %q\nwant      %q", got, want)
	}
}

// names checks the spec.conversion of every definition.
func (c *cluster) names(want string) {
	c.t.Helper()
	for _, res := range resources() {
		if got := c.conversion(res.String()); got != want {
			c.t.Errorf("spec.conversion of %s = %s\nwant %s", res, got, want)
		}
	}
}

// The leader has the ten definitions name the webhook of its deployment, with
// the certificates it verifies against, under a field manager of its own, and
// writes nothing once they do.
func TestKeeperNamesTheWebhook(t *testing.T) {
	c := newCluster(t, twoVersions())
	c.serve(gateways(), c.ca)
	c.cart("")
	l := c.lead(gateways(), nil)
	l.look(0, "named")
	c.names(stanza(gateways(), c.ca))
	c.cart("")
	want := State{Name: routesDefinition, Versions: []string{"v1alpha1", "v1beta1"}, Storage: "v1beta1", Webhook: "gateways/ruralz-control-webhook", Status: Named}
	if got := l.state(); fmt.Sprint(got) != fmt.Sprint(want) || l.next != LookInterval {
		t.Errorf("state = %+v with the next look in %s, want %+v in %s", got, l.next, want, LookInterval)
	}
	o, _ := c.Definition(routesDefinition)
	if got := fmt.Sprint(o["metadata"].(map[string]any)["managedFields"]); !strings.Contains(got, kube.ConversionManager) {
		t.Errorf("no field manager %s: %s", kube.ConversionManager, got)
	}
	before := c.versions()
	for range 3 {
		l.look(LookInterval, "named")
	}
	if got := c.versions(); !maps.Equal(got, before) {
		t.Errorf("the leader wrote definitions that are right: %v, then %v", before, got)
	}
	// Both versions stay readable and writable.
	if err := c.Apply("argocd", "shop", `{"apiVersion":"ruralz.io/v1beta1","kind":"Route","metadata":{"name":"cart"},"spec":{"hostnames":["b.test"]}}`); err != nil {
		t.Error(err)
	}
	c.cart("")
	if calls := c.Conversions(); len(calls) == 0 || calls[len(calls)-1].Service != gateways().Name || calls[len(calls)-1].Err != "" {
		t.Errorf("the API server's calls = %+v", calls)
	}
}

// Definitions of one version need no conversion: the leader leaves them
// alone, asks nobody and has nothing to say.
func TestKeeperLeavesOneVersionAlone(t *testing.T) {
	c := newCluster(t, oneVersion())
	c.serve(gateways(), c.ca)
	before := c.versions()
	l := c.lead(gateways(), nil)
	l.look(0, "single")
	l.says("")
	if got := c.versions(); !maps.Equal(got, before) || c.asked != 0 || l.log.Len() != 0 || l.next != LookInterval {
		t.Errorf("versions %v, then %v; asked %d; logged %q; next look in %s", before, got, c.asked, l.log, l.next)
	}
}

// Before the upgrade is finalized the Control Store's version does not serve
// the version that the definitions have already: the leader names no webhook,
// says what to do, and names it once the upgrade is finalized. A version that
// the build does not know is not for it at all.
func TestKeeperWaitsForFinalize(t *testing.T) {
	c := newCluster(t, twoVersions())
	c.serve(gateways(), c.ca)
	before := c.versions()
	l := c.lead(gateways(), nil)
	l.serve = []string{"ruralz/v1alpha1"}
	l.look(0, "early")
	l.says("it has the version v1beta1, which Ruralz Control serves once the upgrade to this release is finalized (ruralz control finalize)")
	c.cart("")
	if got := c.versions(); !maps.Equal(got, before) || c.asked != 0 {
		t.Errorf("the leader wrote or asked before finalize: %v, then %v, %d questions", before, got, c.asked)
	}
	l.serve = []string{"ruralz/v1beta1", "ruralz/v1alpha1"}
	l.look(0, "named")
	c.names(stanza(gateways(), c.ca))

	c = newCluster(t, file("", "v1beta1", "v1alpha1", "v1beta1", "v1"))
	c.serve(gateways(), c.ca)
	l = c.lead(gateways(), nil)
	l.look(0, "early")
	l.says("it has the version v1, which this release of Ruralz Control does not serve")
	c.names(none)
}

// A file of one version that is applied over one of two changes nothing: the
// API server refuses its "None" beside a webhook. The file replaces the
// definitions only when the operator says so, which is how an upgrade is taken
// back; the file of the release has the webhook named again.
func TestKeeperAfterAnOlderFile(t *testing.T) {
	c := newCluster(t, olderStored())
	c.serve(gateways(), c.ca)
	l := c.lead(gateways(), nil)
	l.look(0, "named")
	for _, how := range []kubeapi.How{kubeapi.ClientSide, kubeapi.ServerSide, kubeapi.Forced} {
		if err := c.Define("kubectl", how, oneVersion()...); err == nil {
			t.Error("an older file is applied over the webhook")
		}
	}
	l.look(LookInterval, "named")
	c.names(stanza(gateways(), c.ca))
	c.cart("")
	c.define("kubectl", kubeapi.Replace, oneVersion()...)
	l.look(LookInterval, "single")
	c.names(none)
	c.define("kubectl", kubeapi.Replace, olderStored()...)
	c.cart("")
	l.look(LookInterval, "named")
	c.names(stanza(gateways(), c.ca))
	c.cart("")
}

// The file of the next release, and that of this one again, changes the
// version that is stored and leaves the webhook alone. The leader shows it, and
// has nothing to write.
func TestKeeperOfAnotherStoredVersion(t *testing.T) {
	c := newCluster(t, olderStored())
	c.serve(gateways(), c.ca)
	l := c.lead(gateways(), nil)
	l.look(0, "named")
	for _, tc := range []struct {
		file []string
		want string
	}{{twoVersions(), "v1beta1"}, {olderStored(), "v1alpha1"}, {twoVersions(), "v1beta1"}} {
		c.define("kubectl", kubeapi.ClientSide, tc.file...)
		c.names(stanza(gateways(), c.ca))
		c.cart("")
		before := c.versions()
		l.look(LookInterval, "named")
		if got := l.state().Storage; got != tc.want {
			t.Errorf("the leader shows the stored version %s, want %s", got, tc.want)
		}
		if got := c.versions(); !maps.Equal(got, before) {
			t.Errorf("the leader wrote definitions that are right: %v, then %v", before, got)
		}
		if err := c.Apply("kubectl", "shop", `{"apiVersion":"ruralz.io/v1alpha1","kind":"Route","metadata":{"name":"stored-in-`+tc.want+`"},"spec":{}}`); err != nil {
			t.Error(err)
		}
	}
	c.cart("")
}

// Of two deployments in one cluster one is named, whoever came first, and
// the other leaves it alone: its objects are converted as well. When the
// webhook that is named fails for long, because its deployment is gone, the
// other deployment takes its place, and stays there when the first one is
// back. The leader waits longer each time that it has to replace the same
// one.
func TestKeeperOfTwoDeployments(t *testing.T) {
	c := newCluster(t, twoVersions())
	other := newCA(t)
	c.serve(gateways(), c.ca)
	c.serve(edge(), other)
	a, b := c.lead(gateways(), nil), c.lead(edge(), nil)
	b.cas = []*pki.CA{other}
	a.look(0, "named")
	b.look(0, "other")
	b.says("")
	c.names(stanza(gateways(), c.ca))
	if got := b.state().Webhook; got != "gateways/ruralz-control-webhook" {
		t.Errorf("the other deployment sees the webhook %s", got)
	}

	c.stop(gateways())
	c.cart("connection refused")
	b.look(LookInterval, "failing")
	b.says("ruralz-control-webhook.gateways.svc:8093: connection refused")
	if b.next != RetryInterval {
		t.Errorf("next look in %s, want %s", b.next, RetryInterval)
	}
	b.look(MaxSilence-time.Second, "failing")
	c.names(stanza(gateways(), c.ca))
	b.look(time.Second, "named")
	c.names(stanza(edge(), other))
	c.cart("")

	c.serve(gateways(), c.ca)
	a.look(LookInterval, "other")
	b.look(0, "named")
	c.names(stanza(edge(), other))

	// Somebody has the first one named again, and it fails again.
	c.define("somebody", kubeapi.Forced, file(`,"conversion":`+stanza(gateways(), c.ca), "v1beta1", "v1alpha1", "v1beta1")...)
	b.look(LookInterval, "other")
	c.stop(gateways())
	b.look(LookInterval, "failing")
	b.look(2*MaxSilence-time.Second, "failing")
	c.names(stanza(gateways(), c.ca))
	b.look(time.Second, "named")
	c.names(stanza(edge(), other))
	if got := b.term.replaced[routesDefinition]; got != 2 {
		t.Errorf("replaced %d times, want 2", got)
	}
	b.term.replaced[routesDefinition] = 1000
	c.define("somebody", kubeapi.Forced, file(`,"conversion":`+stanza(gateways(), c.ca), "v1beta1", "v1alpha1", "v1beta1")...)
	b.look(LookInterval, "failing")
	b.look(MaxSilence<<MaxDoublings, "named")
}

// A webhook that is gone keeps the API server from reading objects in all but
// the version each is stored in. Where the leader has none to name in its place,
// it takes that one out, and waits longer each time that it is back.
func TestKeeperTakesOutAWebhookThatIsGone(t *testing.T) {
	c := newCluster(t, twoVersions())
	c.serve(gateways(), c.ca)
	a := c.lead(gateways(), nil)
	a.look(0, "named")
	c.stop(gateways())
	for name, tc := range map[string]struct {
		service deployment.Service
		back    time.Duration
		says    string
	}{
		"no Service":            {deployment.Service{}, 0, "this deployment has no webhook that the API server can call: "},
		"one that is not there": {edge(), 0, "the webhook of this deployment is named once it answers: edge-control-webhook.edge.svc:8093: connection refused"},
		"one that is held back": {edge(), HoldBack, "the API server does not read objects through the webhook of this deployment, which is named again after "},
	} {
		t.Run(name, func(t *testing.T) {
			// What the cluster finds wrong is a failure of this case.
			defer func(whole *testing.T) { c.t = whole }(c.t)
			c.t = t
			b := c.lead(tc.service, c.connector("control", rights()...))
			b.term.back = c.clock.Now().Add(tc.back)
			for round := range 2 {
				b.look(0, "failing")
				b.look(MaxSilence<<round-time.Second, "failing")
				b.says("ruralz-control-webhook.gateways.svc:8093: connection refused")
				c.names(stanza(gateways(), c.ca))
				c.cart("connection refused")
				b.look(time.Second, "unnamed")
				b.says(tc.says)
				c.names(none)
				c.cart("")
				// The other deployment is back for a while.
				c.serve(gateways(), c.ca)
				a.look(LookInterval, "named")
				b.look(0, "other")
				c.stop(gateways())
			}
		})
	}
	// Its own webhook, with the certificates of a CA that is replaced, is no
	// better than one of another deployment.
	a.cas = []*pki.CA{newCA(t)}
	a.look(0, "failing")
	a.look(MaxSilence, "unnamed")
	a.says("the webhook of this deployment is named once it answers: ")
	c.names(none)
	c.serve(edge(), c.ca)
	c.lead(edge(), nil).look(RetryInterval, "named")
	c.names(stanza(edge(), c.ca))
}

// The API server cannot convert between versions that differ in more than their
// apiVersion, so a webhook that is gone stays named until another one answers.
func TestKeeperOfVersionsThatDiffer(t *testing.T) {
	for name, s := range map[string]deployment.Service{"its own": gateways(), "another one's": edge()} {
		t.Run(name, func(t *testing.T) {
			c := newCluster(t, file("", "v1alpha1", "v1alpha1", "v2"))
			c.define("kubectl", kubeapi.ClientSide, file(`,"conversion":`+stanza(gateways(), c.ca), "v1alpha1", "v1alpha1", "v2")...)
			l := c.lead(s, nil)
			l.serve = []string{"ruralz/v1alpha1", "ruralz/v2"}
			l.k.o.Converters = withMoved(t)
			for range 3 {
				l.look(MaxSilence, "failing")
			}
			c.names(stanza(gateways(), c.ca))
		})
	}
}

// What keeps the leader from a definition stands in its state, and the other
// definitions are kept all the same.
func TestKeeperFailures(t *testing.T) {
	foreign := func(group, kind string) string {
		return fmt.Sprintf(`{"apiVersion":"apiextensions.k8s.io/v1","kind":"CustomResourceDefinition","metadata":{"name":%q},`+
			`"spec":{"group":%q,"names":{"kind":%q,"plural":"routes"},"scope":"Namespaced","versions":[{"name":"v1alpha1","served":true,"storage":true},{"name":"v1beta1","served":true,"storage":false}]}}`,
			"routes."+group, group, kind)
	}
	webhook := func(client string) string {
		return `{"strategy":"Webhook","webhook":{"clientConfig":{` + client + `},"conversionReviewVersions":["v1"]}}`
	}
	routes := func(conversion string) string {
		all := file(`,"conversion":`+conversion, "v1beta1", "v1alpha1", "v1beta1")
		return all[slices.IndexFunc(all, func(s string) bool { return strings.Contains(s, `"kind":"Route"`) })]
	}
	const notOurs = "it names a webhook that is not of Ruralz Control"
	for name, tc := range map[string]struct {
		change func(*cluster)
		rules  []kubeapi.Rule
		want   string
		says   string
		next   time.Duration
	}{
		"a missing definition": {
			change: func(c *cluster) { c.Undefine(routesDefinition) },
			want:   "named, missing routes.ruralz.io", says: "it is not installed", next: LookInterval,
		},
		"a definition of another kind": {
			change: func(c *cluster) {
				c.Undefine(routesDefinition)
				c.define("kubectl", kubeapi.ClientSide, foreign("ruralz.io", "Path"))
			},
			want: "named, foreign routes.ruralz.io", says: "it defines the kind Path of the group ruralz.io, which is not of Ruralz", next: LookInterval,
		},
		"a webhook at a URL": {
			change: func(c *cluster) {
				c.define("kubectl", kubeapi.Forced, routes(webhook(`"url":"https://hooks.test/convert"`)))
			},
			want: "named, foreign routes.ruralz.io", says: notOurs, next: LookInterval,
		},
		"a webhook of another program": {
			change: func(c *cluster) {
				c.define("kubectl", kubeapi.Forced, routes(webhook(`"service":{"namespace":"gateways","name":"hooks","path":"/convert","port":8093}`)))
			},
			want: "named, foreign routes.ruralz.io", says: notOurs, next: LookInterval,
		},
		"a webhook at another port": {
			change: func(c *cluster) {
				c.define("kubectl", kubeapi.Forced, routes(webhook(`"service":{"namespace":"mesh","name":"mesh-control-webhook","path":"/convert"}`)))
			},
			want: "named, foreign routes.ruralz.io", says: notOurs, next: LookInterval,
		},
		"no right to read a definition": {
			rules: []kubeapi.Rule{{Resource: kubeapi.Definitions, Verbs: []string{"get", "patch"}, Names: []string{clustersDefined}}},
			want:  "unread, named clusters.ruralz.io",
			says:  "the service account may not read the CustomResourceDefinition routes.ruralz.io (it needs get on customresourcedefinitions.apiextensions.k8s.io)", next: LookInterval,
		},
		"no right to write one": {
			rules: []kubeapi.Rule{{Resource: kubeapi.Definitions, Verbs: []string{"get"}}},
			want:  "unnamed",
			says:  "its spec.conversion is not written: the service account may not write the CustomResourceDefinition routes.ruralz.io (it needs patch on customresourcedefinitions.apiextensions.k8s.io)", next: RetryInterval,
		},
		"an API server that fails": {
			change: func(c *cluster) {
				c.Fail(1, "get", kubeapi.Definitions, routesDefinition, http.StatusInternalServerError)
			},
			want: "named, unread routes.ruralz.io", says: "the API server answered 500 Internal Server Error for the CustomResourceDefinition routes.ruralz.io", next: LookInterval,
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := newCluster(t, twoVersions())
			c.serve(gateways(), c.ca)
			if tc.change != nil {
				tc.change(c)
			}
			before := c.conversion(routesDefinition)
			if tc.rules == nil {
				tc.rules = rights()
			}
			l := c.lead(gateways(), c.connector("control", tc.rules...))
			l.look(0, tc.want)
			l.says(tc.says)
			if got := c.conversion(routesDefinition); got != before || l.next != tc.next {
				t.Errorf("spec.conversion = %s, then %s; next look in %s, want %s", before, got, l.next, tc.next)
			}
		})
	}
}

// A definition that changes between the leader's reading and its writing is
// not written: the leader reads it again soon.
func TestKeeperOfADefinitionThatChanges(t *testing.T) {
	c := newCluster(t, twoVersions())
	c.serve(gateways(), c.ca)
	l := c.lead(gateways(), nil)
	once := true
	c.Before(func(r kubeapi.Request) {
		if r.Verb == "patch" && r.Name == routesDefinition && once {
			once = false
			if err := c.Define("kubectl", kubeapi.ServerSide, strings.Replace(twoVersions()[7], `"metadata":{`, `"metadata":{"labels":{"a":"b"},`, 1)); err != nil {
				t.Error(err)
			}
		}
	})
	l.look(0, "named, unnamed routes.ruralz.io")
	l.says("its spec.conversion is not written: ")
	if l.next != RetryInterval {
		t.Errorf("next look in %s, want %s", l.next, RetryInterval)
	}
	l.look(RetryInterval, "named")
	c.names(stanza(gateways(), c.ca))
}

// While a server CA is replaced, the definitions hold the old and the new
// certificate, so that they verify a replica with either: objects are read at
// every step.
func TestKeeperFollowsTheServerCA(t *testing.T) {
	c := newCluster(t, twoVersions())
	next := newCA(t)
	c.serve(gateways(), c.ca)
	l := c.lead(gateways(), nil)
	l.look(0, "named")
	l.cas = []*pki.CA{c.ca, next}
	l.look(0, "named")
	c.names(stanza(gateways(), c.ca, next))
	c.cart("")
	c.serve(gateways(), next)
	c.cart("")
	l.look(LookInterval, "named")
	l.cas = []*pki.CA{next}
	l.look(0, "named")
	c.names(stanza(gateways(), next))
	c.cart("")

	// A certificate that no replica shows yet is not what a definition says.
	c.serve(gateways(), c.ca)
	l = c.lead(gateways(), nil)
	l.look(0, "named")
	l.cas = []*pki.CA{next}
	l.look(0, "failing")
	l.says("the webhook of this deployment is named once it answers: ruralz-control-webhook.gateways.svc:8093: tls: failed to verify certificate")
	c.names(stanza(gateways(), c.ca))
	c.cart("")
	if l.next != RetryInterval {
		t.Errorf("next look in %s, want %s", l.next, RetryInterval)
	}
	c.serve(gateways(), next)
	l.look(RetryInterval, "named")
	c.names(stanza(gateways(), next))
}

// A new leader finds the definitions as the one before left them and writes
// nothing; it finishes what the other did not get to.
func TestKeeperAfterALeaderChange(t *testing.T) {
	c := newCluster(t, twoVersions())
	c.serve(gateways(), c.ca)
	c.lead(gateways(), nil).look(0, "named")
	before := c.versions()
	c.lead(gateways(), nil).look(time.Second, "named")
	if got := c.versions(); !maps.Equal(got, before) {
		t.Errorf("a new leader wrote definitions that are right: %v, then %v", before, got)
	}
	c.define("kubectl", kubeapi.Replace, twoVersions()[7])
	c.lead(gateways(), nil).look(time.Second, "named")
	c.names(stanza(gateways(), c.ca))
	after := c.versions()
	for name, v := range before {
		if (after[name] == v) != (name != routesDefinition) {
			t.Errorf("%s went from %s to %s", name, v, after[name])
		}
	}
}

// The API server reaches a webhook only behind a Service: a deployment whose
// replicas have other addresses names none, needs no server CA for it, and says
// why.
func TestKeeperWithoutAService(t *testing.T) {
	c := newCluster(t, twoVersions())
	before := c.versions()
	l := c.lead(deployment.Service{}, c.connector("control", rights()...))
	l.cas = nil
	l.look(0, "unnamed")
	l.says("this deployment has no webhook that the API server can call: its replicas do not have the addresses that the Helm chart gives them")
	if got := c.versions(); !maps.Equal(got, before) || c.asked != 0 || l.next != LookInterval {
		t.Errorf("versions %v, then %v; %d questions; next look in %s", before, got, c.asked, l.next)
	}
	c.cart("")
}

// The webhook is named once it answers, never before, and no longer once it
// has failed for MaxSilence: the versions differ in their apiVersion alone,
// so that the API server converts without it.
func TestKeeperOfASilentWebhook(t *testing.T) {
	c := newCluster(t, twoVersions())
	l := c.lead(gateways(), nil)
	l.look(0, "unnamed")
	l.says("the webhook of this deployment is named once it answers: ruralz-control-webhook.gateways.svc:8093: connection refused")
	c.names(none)
	if l.next != RetryInterval {
		t.Errorf("next look in %s, want %s", l.next, RetryInterval)
	}
	c.serve(gateways(), c.ca)
	l.look(RetryInterval, "named")

	c.stop(gateways())
	l.look(LookInterval, "failing")
	l.says("ruralz-control-webhook.gateways.svc:8093: connection refused")
	// It answers in between: the time starts again.
	c.serve(gateways(), c.ca)
	l.look(MaxSilence, "named")
	c.stop(gateways())
	l.look(LookInterval, "failing")
	l.look(MaxSilence-time.Second, "failing")
	c.names(stanza(gateways(), c.ca))
	c.cart("connection refused")
	l.look(time.Second, "unnamed")
	l.says("the webhook of this deployment is named once it answers: ruralz-control-webhook.gateways.svc:8093: connection refused")
	c.names(none)
	c.cart("")
	l.look(RetryInterval, "unnamed")
	c.serve(gateways(), c.ca)
	l.look(RetryInterval, "named")
	c.cart("")
}

// The leader reaches its webhook and the API server does not, as with a
// firewall between the control plane and the pods: once objects could not be
// read for MaxUnread, the leader takes the webhook out, and tries it again
// after an hour, then two, up to a day.
func TestKeeperWhenTheAPIServerIsCutOff(t *testing.T) {
	c := newCluster(t, twoVersions())
	c.serve(gateways(), c.ca)
	c.cutOff(true)
	l := c.lead(gateways(), nil)
	const why = "the API server does not read objects through the webhook of this deployment, which answers the leader: the API server does not read the Route objects of namespace shop in ruralz.io/v1alpha1: conversion webhook for ruralz.io/v1beta1, Kind=Route failed: "
	hold := HoldBack
	for i := range MaxDoublings {
		l.look(0, "failing")
		l.says(why)
		c.names(stanza(gateways(), c.ca))
		if l.next != RetryInterval {
			t.Errorf("next look in %s, want %s", l.next, RetryInterval)
		}
		l.look(MaxUnread-time.Second, "failing")
		l.look(time.Second, "unnamed")
		l.says(why)
		until := c.clock.Now().Add(hold)
		if got := l.state().Message; !strings.HasSuffix(got, "; it is named again after "+until.UTC().Format(time.RFC3339)) {
			t.Errorf("round %d: message = %s, want the time %s", i, got, until)
		}
		c.names(none)
		c.cart("")
		l.look(hold-time.Second, "unnamed")
		l.says("the API server does not read objects through the webhook of this deployment, which is named again after " + until.UTC().Format(time.RFC3339))
		c.names(none)
		c.clock.Advance(time.Second)
		hold = min(2*hold, MaxHoldBack)
	}
	if hold != MaxHoldBack {
		t.Errorf("the leader holds back for %s after %d rounds, want %s", hold, MaxDoublings, MaxHoldBack)
	}
	// One that is read through starts over.
	c.cutOff(false)
	l.look(0, "named")
	c.cutOff(true)
	l.look(LookInterval, "failing")
	l.look(MaxUnread, "unnamed")
	c.cutOff(false)
	l.look(HoldBack, "named")
	c.cart("")
	// A failure that passes counts for nothing.
	c.cutOff(true)
	l.look(LookInterval, "failing")
	c.cutOff(false)
	l.look(RetryInterval, "named")
	c.cutOff(true)
	l.look(MaxUnread, "failing")
	c.names(stanza(gateways(), c.ca))
}

// An object is stored in the version of the definition, or in the one before
// where nobody wrote it since. Either way the leader learns that the API server
// does not reach the webhook, and once that is named no longer the object is
// read in both.
func TestKeeperWhereverAnObjectIsStored(t *testing.T) {
	for name, tc := range map[string]struct {
		written, now []string
		// needs is the version that takes the webhook.
		needs string
	}{
		"in the version of the definition": {twoVersions(), twoVersions(), alpha},
		"in the one before":                {olderStored(), twoVersions(), beta},
		"in the one after":                 {twoVersions(), olderStored(), alpha},
	} {
		t.Run(name, func(t *testing.T) {
			c := newCluster(t, tc.written)
			c.define("kubectl", kubeapi.ClientSide, tc.now...)
			c.serve(gateways(), c.ca)
			l := c.lead(gateways(), nil)
			l.look(0, "named")
			c.cart("")
			c.cutOff(true)
			c.cart("connection timed out")
			l.look(LookInterval, "failing")
			l.says("the API server does not read objects through the webhook of this deployment, which answers the leader: the API server does not read the Route objects of namespace shop in " + tc.needs + ": conversion webhook for ")
			l.look(MaxUnread, "unnamed")
			c.names(none)
			c.cart("")
		})
	}
}

// What keeps the leader from reading an object in any version is no fault of
// the webhook: an API server that fails, or a right that it lacks.
func TestKeeperReadsThatSayNothing(t *testing.T) {
	c := newCluster(t, twoVersions())
	c.serve(gateways(), c.ca)
	l := c.lead(gateways(), nil)
	l.kinds = false
	for name, status := range map[string]int{"a failure": http.StatusInternalServerError, "a cache that does not fill": http.StatusTooManyRequests, "no right": http.StatusForbidden} {
		for range 3 {
			c.Fail(2, "list", "routes", "", status)
			l.look(MaxUnread, "named")
		}
		if !l.term.unread.IsZero() {
			t.Errorf("%s in every version counts against the webhook", name)
		}
	}
	c.Fail(1, "list", "routes", "", http.StatusForbidden)
	l.look(MaxUnread, "named")
	if !l.term.unread.IsZero() {
		t.Error("an answer that has nothing to do with the version counts against the webhook")
	}
	c.names(stanza(gateways(), c.ca))
}

// Without an object the API server reads nothing through the webhook, which
// says nothing against it, and an object the leader finds is one that it
// reads.
func TestKeeperReadsAnyObject(t *testing.T) {
	c := newCluster(t, twoVersions())
	c.serve(gateways(), c.ca)
	c.Remove("routes", "shop", "cart")
	c.cutOff(true)
	l := c.lead(gateways(), nil)
	l.bound = []string{"a", "b", "c", "d", "shop"}
	for range 4 {
		l.look(LookInterval, "named")
	}
	if err := c.Apply("kubectl", "", `{"apiVersion":"ruralz.io/v1beta1","kind":"Cluster","metadata":{"name":"west"},"spec":{}}`); err != nil {
		t.Fatal(err)
	}
	// 42 places at 16 a look.
	found := false
	for range 3 {
		l.clock.Advance(LookInterval)
		w, err := l.k.wishes()
		if err != nil {
			t.Fatal(err)
		}
		l.term.look(t.Context(), w, l.clock.Now())
		found = found || l.state().Status == Failing
	}
	if !found {
		t.Error("three looks do not come to an object of the last kind")
	}
	// The leader without the right to list a kind says nothing of it.
	l = c.lead(gateways(), c.connector("control", rights()[0]))
	l.look(LookInterval, "named")
}

// What somebody changes in a definition that names the webhook of this
// deployment is put right.
func TestKeeperCorrectsItsWebhook(t *testing.T) {
	own := stanza(gateways(), newCA(t))
	for name, conversion := range map[string]string{
		"no webhook":       none,
		"other certs":      own,
		"another path":     strings.Replace(own, "/convert", "/", 1),
		"another port":     strings.Replace(own, "8093", "443", 1),
		"another contract": strings.Replace(own, `["v1"]`, `["v1","v1beta1"]`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			c := newCluster(t, twoVersions())
			c.serve(gateways(), c.ca)
			l := c.lead(gateways(), nil)
			l.look(0, "named")
			how := kubeapi.Forced
			if conversion == none {
				how = kubeapi.Replace
			}
			c.define("somebody", how, file(`,"conversion":`+conversion, "v1beta1", "v1alpha1", "v1beta1")...)
			c.names(conversion)
			l.look(LookInterval, "named")
			c.names(stanza(gateways(), c.ca))
			c.cart("")
		})
	}
}

// A deployment that reads no objects of the cluster does not look at the
// definitions; one that reads the cluster-scoped kinds alone does.
func TestKeeperWithoutABinding(t *testing.T) {
	c := newCluster(t, twoVersions())
	c.serve(gateways(), c.ca)
	l := c.lead(gateways(), nil)
	l.bound, l.kinds = nil, false
	l.err = errors.New("not asked for")
	if w, err := l.k.wishes(); err != nil || !w.none() {
		t.Errorf("wishes = %+v, %v", w, err)
	}
	l.err, l.kinds = nil, true
	l.look(0, "named")
}

// The leader records what a definition comes to be, once, and never for each
// look.
func TestKeeperLogs(t *testing.T) {
	c := newCluster(t, twoVersions())
	c.serve(gateways(), c.ca)
	l := c.lead(gateways(), nil)
	c.Undefine(clustersDefined)
	l.look(0, "named, missing clusters.ruralz.io")
	l.look(LookInterval, "named, missing clusters.ruralz.io")
	c.stop(gateways())
	l.look(LookInterval, "failing, missing clusters.ruralz.io")
	l.look(LookInterval, "failing, missing clusters.ruralz.io")
	const others = "aimodels.ruralz.io, routes.ruralz.io, environments.ruralz.io"
	want := []string{
		`level=WARN msg="conversion of the kubernetes definitions" reason=missing resource_name=clusters.ruralz.io error="it is not installed"`,
		`level=INFO msg="conversion of the kubernetes definitions" reason=named resource_name="gateways.ruralz.io, upstreams.ruralz.io, plugins.ruralz.io, policies.ruralz.io, consumers.ruralz.io, aiproviders.ruralz.io, ` + others + `"`,
		`level=WARN msg="conversion of the kubernetes definitions" reason=failing resource_name="gateways.ruralz.io, upstreams.ruralz.io, plugins.ruralz.io, policies.ruralz.io, consumers.ruralz.io, aiproviders.ruralz.io, ` + others + `" error="ruralz-control-webhook.gateways.svc:8093: connection refused"`,
	}
	var got []string
	for line := range strings.Lines(l.log.String()) {
		_, line, _ = strings.Cut(strings.TrimSpace(line), " ")
		got = append(got, line)
	}
	if !slices.Equal(got, want) {
		t.Errorf("log:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// signal is what tells of changes of the Control Store.
type signal struct {
	mu sync.Mutex
	ch chan struct{}
}

func (s *signal) changed() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ch == nil {
		s.ch = make(chan struct{})
	}
	return s.ch
}

func (s *signal) fire() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ch != nil {
		close(s.ch)
		s.ch = nil
	}
}

// A leader looks once it leads, when the settings, the versions or the CA set
// change, and every minute; it asks again soon for what it could not learn,
// and leaves no state behind.
func TestLead(t *testing.T) {
	c := newCluster(t, twoVersions())
	c.serve(gateways(), c.ca)
	l := c.lead(gateways(), nil)
	l.bound, l.kinds = nil, false
	changes := new(signal)
	var mu sync.Mutex
	set := func(fn func()) {
		mu.Lock()
		fn()
		mu.Unlock()
		changes.fire()
	}
	var refused error
	o := l.k.o
	settings, versions, connect := o.Settings, o.Versions, o.Connect
	o.Changed = changes.changed
	o.Settings = func() config.CRD { mu.Lock(); defer mu.Unlock(); return settings() }
	o.Versions = func() ([]string, error) { mu.Lock(); defer mu.Unlock(); return versions() }
	o.Connect = func() (API, error) {
		mu.Lock()
		defer mu.Unlock()
		if refused != nil {
			return nil, refused
		}
		return connect()
	}
	k := NewKeeper(o)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); k.Lead(ctx) }()
	due := func(d time.Duration) {
		t.Helper()
		if err := c.clock.BlockUntilDue(t.Context(), c.clock.Now().Add(d)); err != nil {
			t.Fatal(err)
		}
	}
	reads := func() (n int) {
		for _, r := range c.Requests() {
			if r.Resource == kubeapi.Definitions && r.Verb == "get" {
				n++
			}
		}
		return n
	}
	step := func(d time.Duration, fn func(), next time.Duration, looks int, status Status) {
		t.Helper()
		before := reads()
		c.clock.Advance(d)
		if fn != nil {
			set(fn)
		}
		due(next)
		var got Status
		if s := k.States(); len(s) > 0 {
			got = s[0].Status
		}
		if n := reads() - before; n != 10*looks || got != status {
			t.Errorf("%d definitions read, want %d; the first one is %q, want %q", n, 10*looks, got, status)
		}
	}
	due(LookInterval)
	if reads() != 0 || k.States() != nil {
		t.Errorf("a deployment without a binding reads %d definitions: %v", reads(), k.States())
	}
	step(time.Second, func() { l.err = errors.New("the control store is closed") }, LookInterval, 0, "")
	step(time.Second, func() { l.bound = []string{"shop"} }, RetryInterval, 0, "")
	step(RetryInterval, nil, RetryInterval, 0, "")
	step(time.Second, func() { l.err, refused = nil, errors.New("no cluster") }, LookInterval, 0, "")
	step(time.Second, func() {}, LookInterval-time.Second, 0, "")
	// Nobody tells the leader that the cluster answers again, so it does before the look.
	mu.Lock()
	refused = nil
	mu.Unlock()
	step(LookInterval-time.Second, nil, LookInterval, 1, Named)
	step(time.Second, func() {}, LookInterval-time.Second, 0, Named)
	step(time.Second, func() { l.serve = l.serve[:1] }, LookInterval, 1, Early)
	step(LookInterval, nil, LookInterval, 1, Early)
	step(time.Second, func() { l.kinds = true }, LookInterval, 1, Early)
	step(time.Second, func() { l.bound, l.kinds = nil, false }, LookInterval, 0, "")
	step(time.Second, func() { l.bound = []string{"shop"} }, LookInterval, 1, Early)
	cancel()
	<-done
	if k.States() != nil {
		t.Errorf("a replica that led has states: %v", k.States())
	}
	for _, line := range []string{"the control store is closed", "no cluster"} {
		if n := strings.Count(l.log.String(), line); n != 1 {
			t.Errorf("%q is logged %d times, want once:\n%s", line, n, l.log)
		}
	}
}

// leaves runs Leave of k until it returns, or ends it while it waits a fifth
// time, and returns how long it waited each time.
func (c *cluster) leaves(k *Keeper) []time.Duration {
	c.t.Helper()
	ctx, cancel := context.WithCancel(c.t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		k.Leave(ctx)
	}()
	var waits []time.Duration
	for {
		look, stop := context.WithCancel(ctx)
		waiting := make(chan time.Duration, 2)
		for _, d := range []time.Duration{RetryInterval, LookInterval} {
			at := c.clock.Now().Add(d)
			go func() {
				if c.clock.BlockUntilDue(look, at) == nil {
					waiting <- d
				}
			}()
		}
		select {
		case <-done:
			stop()
			return waits
		case d := <-waiting:
			stop()
			if waits = append(waits, d); len(waits) == 5 {
				cancel()
				<-done
				return waits
			}
			c.clock.Advance(d)
		}
	}
}

// The leader of a retired deployment takes its webhook out of the definitions
// that name it, whatever else they say of it, and reads no more once none does.
// It leaves alone what is not its own, and tries again what fails.
func TestLeave(t *testing.T) {
	c := newCluster(t, twoVersions())
	c.serve(gateways(), c.ca)
	c.serve(edge(), c.ca)
	l := c.lead(gateways(), nil)
	l.look(0, "named")
	other := c.lead(edge(), nil)
	stored := func(name, conversion string) string {
		all := file(`,"conversion":`+conversion, "v1beta1", "v1alpha1", "v1beta1")
		return all[slices.IndexFunc(all, func(s string) bool { return strings.Contains(s, `"name":"`+name+`"`) })]
	}
	const (
		gatewaysDefinition = "gateways.ruralz.io"
		pluginsDefinition  = "plugins.ruralz.io"
	)
	c.define("kubectl", kubeapi.Forced, stored(gatewaysDefinition, stanza(edge(), c.ca)))
	c.define("kubectl", kubeapi.Forced, stored(pluginsDefinition, stanza(gateways(), newCA(t))))
	c.Undefine(clustersDefined)
	c.stop(gateways())
	c.cart("connection refused")
	c.Fail(1, "patch", kubeapi.Definitions, routesDefinition, http.StatusInternalServerError)
	c.Fail(1, "get", kubeapi.Definitions, "consumers.ruralz.io", http.StatusInternalServerError)
	l.log.Reset()

	if got, want := c.leaves(l.k), []time.Duration{RetryInterval}; !slices.Equal(got, want) {
		t.Errorf("Leave waits %v, want %v", got, want)
	}
	for _, res := range resources() {
		want := none
		switch res.String() {
		case gatewaysDefinition:
			want = stanza(edge(), c.ca)
		case clustersDefined:
			continue
		}
		if got := c.conversion(res.String()); got != want {
			t.Errorf("spec.conversion of %s = %s, want %s", res, got, want)
		}
	}
	c.cart("")
	const others = "upstreams.ruralz.io, plugins.ruralz.io, policies.ruralz.io, aiproviders.ruralz.io, aimodels.ruralz.io, environments.ruralz.io"
	want := []string{
		`level=WARN msg="conversion of the kubernetes definitions" reason=failing resource_name=routes.ruralz.io error="its spec.conversion is not written: the API server answered 500 Internal Server Error for the CustomResourceDefinition routes.ruralz.io"`,
		`level=WARN msg="conversion of the kubernetes definitions" reason=unnamed resource_name="` + others + `" error="this deployment is retired, and names its webhook no longer"`,
		`level=WARN msg="conversion of the kubernetes definitions" reason=unread resource_name=consumers.ruralz.io error="the API server answered 500 Internal Server Error for the CustomResourceDefinition consumers.ruralz.io"`,
		`level=WARN msg="conversion of the kubernetes definitions" reason=unnamed resource_name="consumers.ruralz.io, routes.ruralz.io" error="this deployment is retired, and names its webhook no longer"`,
	}
	var got []string
	for line := range strings.Lines(l.log.String()) {
		_, line, _ = strings.Cut(strings.TrimSpace(line), " ")
		got = append(got, line)
	}
	if !slices.Equal(got, want) {
		t.Errorf("log:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	before := c.versions()
	if waits := c.leaves(l.k); len(waits) != 0 || !maps.Equal(c.versions(), before) {
		t.Errorf("a second Leave waits %v and changes %v to %v", waits, before, c.versions())
	}
	// The deployment in its place names its own.
	other.look(0, "named, missing clusters.ruralz.io")
}

// A retired deployment without a Service or a binding has named nothing and
// reads nothing. One that may not read the definitions asks each minute, and
// says so once.
func TestLeaveOfNothing(t *testing.T) {
	c := newCluster(t, twoVersions())
	unbound := c.lead(gateways(), nil)
	unbound.bound, unbound.kinds = nil, false
	for name, l := range map[string]*leader{"a Service": c.lead(deployment.Service{}, c.connector("control", rights()...)), "a binding": unbound} {
		asked := len(c.Requests())
		if waits := c.leaves(l.k); len(waits) != 0 || len(c.Requests()) != asked {
			t.Errorf("without %s Leave waits %v and sends %d requests", name, waits, len(c.Requests())-asked)
		}
	}
	for name, connect := range map[string]func() (API, error){
		"the rights": c.connector("nobody"),
		"a cluster":  func() (API, error) { return nil, errors.New("no cluster") },
	} {
		l := c.lead(gateways(), connect)
		if got, want := c.leaves(l.k), slices.Repeat([]time.Duration{LookInterval}, 5); !slices.Equal(got, want) {
			t.Errorf("without %s Leave waits %v, want %v", name, got, want)
		}
		if got := strings.Count(l.log.String(), "level=WARN"); got != 1 {
			t.Errorf("without %s Leave tells %d times, want once:\n%s", name, got, l.log)
		}
	}
}

// The API server cannot convert between versions that differ in more than their
// apiVersion: the webhook of a retired deployment then stays named until the
// deployment in its place names its own.
func TestLeaveOfVersionsThatDiffer(t *testing.T) {
	c := newCluster(t, file("", "v1alpha1", "v1alpha1", "v2"))
	c.define("kubectl", kubeapi.ClientSide, file(`,"conversion":`+stanza(gateways(), c.ca), "v1alpha1", "v1alpha1", "v2")...)
	l := c.lead(gateways(), nil)
	o := l.k.o
	o.Converters = withMoved(t)
	if got, want := c.leaves(NewKeeper(o)), slices.Repeat([]time.Duration{LookInterval}, 5); !slices.Equal(got, want) {
		t.Errorf("Leave waits %v, want %v", got, want)
	}
	c.names(stanza(gateways(), c.ca))
	if out := l.log.String(); strings.Count(out, "level=WARN") != 1 || !strings.Contains(out, "this deployment is retired, and the API server cannot convert the objects without a webhook") {
		t.Errorf("log:\n%s", out)
	}
	c.define("edge", kubeapi.ClientSide, file(`,"conversion":`+stanza(edge(), c.ca), "v1alpha1", "v1alpha1", "v2")...)
	if waits := c.leaves(NewKeeper(o)); len(waits) != 0 {
		t.Errorf("once another deployment is named Leave waits %v", waits)
	}
}

// A server CA that is missing is an error, never a definition without
// certificates.
func TestKeeperWithoutAServerCA(t *testing.T) {
	c := newCluster(t, twoVersions())
	l := c.lead(gateways(), nil)
	l.cas = nil
	if _, err := l.k.wishes(); err == nil {
		t.Error("wishes without a server CA succeed")
	}
}
