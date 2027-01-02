// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"os"
	"path"
	"path/filepath"
	"slices"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/config/convert"
	"github.com/ravindu-rev/ruralz/internal/config/profile"
	"github.com/ravindu-rev/ruralz/internal/control/conversion"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/testkit/corpus"
	"github.com/ravindu-rev/ruralz/internal/testkit/kubeapi"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
)

// The API server of a cluster whose definitions serve two versions
// (docs/architecture/02-configuration-model.md "Kubernetes mapping"): it
// stores every object in one of them and reaches the other through the
// conversion webhook of Ruralz Control.

const (
	// storedVersion is the version in which the definitions store objects,
	// and earlierVersion the one they serve beside it.
	storedVersion  = "ruralz.io/v1beta1"
	earlierVersion = "ruralz.io/v1alpha1"
	// The Service that the definitions name for the webhook.
	webhookNamespace, webhookName = "gateways", "ruralz-control-webhook"
)

// webhook is the conversion webhook that every replica of a release which
// serves both versions has.
type webhook struct {
	address string
	// definitions are the ten that name it, each the JSON of its object.
	definitions []string
}

// serveConversion serves the webhook until t ends, at an address of its own,
// with a certificate of leaf's names. It returns that address and the CA of the
// certificate, PEM.
func serveConversion(t testing.TB, leaf pki.LeafOptions) (address string, authority []byte, err error) {
	t.Helper()
	ca, err := pki.NewCA(pki.CAOptions{NotBefore: leaf.NotBefore, NotAfter: leaf.NotAfter})
	if err != nil {
		return "", nil, err
	}
	leaf.Server = true
	issued, err := ca.Issue(leaf)
	if err != nil {
		return "", nil, err
	}
	certificate, err := issued.TLSCertificate()
	if err != nil {
		return "", nil, err
	}
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, err
	}
	h := conversion.NewWebhook(conversion.WebhookOptions{Converters: convert.DefaultFor(milestone.Preview())})
	server, limited := h.Server(ln, func() (*tls.Certificate, error) { return &certificate, nil }, slog.DiscardHandler)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = server.ServeTLS(limited, "", "")
	}()
	t.Cleanup(func() {
		_ = server.Close()
		<-done
	})
	return ln.Addr().String(), ca.CertPEM, nil
}

// conversionBy returns the conversion of a definition whose webhook client
// says how to reach.
func conversionBy(client map[string]any) map[string]any {
	return map[string]any{"strategy": "Webhook", "webhook": map[string]any{"conversionReviewVersions": []string{"v1"}, "clientConfig": client}}
}

// newWebhook serves the webhook until t ends.
func newWebhook(t testing.TB) (*webhook, error) {
	t.Helper()
	// The API server reads the certificate at the time of a run's clock.
	since := cliEpoch().Add(-pki.DefaultBackdate)
	address, authority, err := serveConversion(t, pki.LeafOptions{
		DNSNames: []string{webhookName + "." + webhookNamespace + ".svc"}, NotBefore: since, NotAfter: since.Add(pki.DefaultValidity),
	})
	if err != nil {
		return nil, err
	}
	stanza, err := json.Marshal(conversionBy(map[string]any{
		"service":  map[string]any{"namespace": webhookNamespace, "name": webhookName, "path": conversion.Path, "port": conversion.Port},
		"caBundle": authority,
	}))
	if err != nil {
		return nil, err
	}
	w := &webhook{address: address}
	for _, k := range kubeapi.RuralzKinds() {
		scope := "Namespaced"
		if k.Cluster {
			scope = "Cluster"
		}
		w.definitions = append(w.definitions, fmt.Sprintf(`{"apiVersion":"apiextensions.k8s.io/v1","kind":"CustomResourceDefinition","metadata":{"name":"%s.%s"},`+
			`"spec":{"group":%q,"names":{"kind":%q,"plural":%q},"scope":%q,"versions":[{"name":"v1alpha1","served":true,"storage":false},{"name":"v1beta1","served":true,"storage":true}],"conversion":%s}}`,
			k.Plural, k.Group, k.Group, k.Kind, k.Plural, scope, stanza))
	}
	return w, nil
}

// cluster starts an API server whose definitions name the webhook. Its caller
// closes it.
func (w *webhook) cluster(clk *clocktest.Fake) (*kubeapi.Server, error) {
	api, err := kubeapi.New(kubeapi.Options{Now: clk.Now, Services: func(ctx context.Context, namespace, name string, port int) (net.Conn, error) {
		if namespace != webhookNamespace || name != webhookName || port != conversion.Port {
			return nil, fmt.Errorf("lookup %s.%s.svc: no such host", name, namespace)
		}
		return (&net.Dialer{}).DialContext(ctx, "tcp", w.address)
	}})
	if err != nil {
		return nil, err
	}
	if err := api.Define("kubectl", kubeapi.ClientSide, w.definitions...); err != nil {
		api.Close()
		return nil, err
	}
	return api, nil
}

// converted reports what is wrong with the conversions of a cluster's objects
// so far: one that failed, or none at all.
func converted(api *kubeapi.Server) error {
	calls := api.Conversions()
	for _, c := range calls {
		if c.Err != "" {
			return fmt.Errorf("%s does not convert from %s to %s: %s", c.Object, c.From, c.To, c.Err)
		}
	}
	if len(calls) == 0 {
		return errors.New("no object went through the conversion webhook")
	}
	return nil
}

// TestGoldenObjects applies every resource of the golden Bundles and of the
// examples, with the Environments and Clusters beside them, to clusters whose
// definitions serve two versions, all in one version and then all in the
// other, and reads each object in both
// (docs/engineering/03-testing-and-quality-strategy.md "Golden tests"): it is
// what its author wrote, whichever version it was written and is read in, and
// each of the ten kinds is among them.
//
// A namespace holds the resources of a Bundle here whether or not Ruralz
// Control could build the Bundle from them. The documents of an overlay are
// patches, which are no objects.
func TestGoldenObjects(t *testing.T) {
	hook, err := newWebhook(t)
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range goldenResources(t, mustSuite(t)) {
		t.Run(g.name, func(t *testing.T) {
			for _, written := range []string{storedVersion, earlierVersion} {
				checkObjects(t, hook, g.docs, written)
			}
		})
	}
}

// goldenGroup is what one entry of the golden corpus, or the examples of one
// control/ directory together, put into a cluster.
type goldenGroup struct {
	name string
	// docs are the resources by their namespace, one for each Bundle, and in no
	// namespace the Environments and Clusters.
	docs map[string][]profile.Document
}

// goldenResources returns the resources of the golden Bundles and of the
// examples, and checks that each of the ten kinds is among them.
func goldenResources(t *testing.T, s *suite) []goldenGroup {
	t.Helper()
	group := func(name string, bundles map[string]string, control ...string) goldenGroup {
		g := goldenGroup{name: name, docs: map[string][]profile.Document{}}
		for bundle, dir := range bundles {
			g.docs[bundle] = resourcesOf(t, s, dir)
		}
		for _, file := range control {
			g.docs[""] = append(g.docs[""], fileDocuments(t, file)...)
		}
		return g
	}
	var out []goldenGroup
	for _, e := range s.golden() {
		dir, envFile := entryDir(s, e)
		bundles := map[string]string{}
		for _, b := range e.Bundles {
			bundles[b.Name] = filepath.Join(dir, b.Name)
		}
		if envFile == "" {
			out = append(out, group(goldenName(e), bundles))
		} else {
			out = append(out, group(goldenName(e), bundles, envFile))
		}
	}
	for _, control := range exampleControls(t, s) {
		examples := map[string]string{}
		for _, x := range exampleBundles(t, s) {
			if exampleControl(x) == control {
				examples[exampleEntry(x)] = s.path(examplesDir + "/" + x)
			}
		}
		dir := s.path(examplesDir + "/" + control)
		out = append(out, group(path.Join(examplesDir, path.Dir(control)), examples, filepath.Join(dir, environmentsName), filepath.Join(dir, "clusters.yaml")))
	}

	kinds := map[string]bool{}
	for _, g := range out {
		for _, ds := range g.docs {
			for _, d := range ds {
				kinds[string(resourceOf(d).ID.Kind)] = true
			}
		}
	}
	for _, k := range kubeapi.RuralzKinds() {
		if !kinds[k.Kind] {
			t.Errorf("no golden entry and no example holds a resource of the kind %s", k.Kind)
		}
	}
	return out
}

// TestFindingsOfObjects checks which findings of ruralz the path of a
// namespace is held to: all but the warning that an apiVersion is deprecated,
// since an object has the one it is read in, which no author chose. The other
// paths build what an author wrote, and are held to every finding.
func TestFindingsOfObjects(t *testing.T) {
	const fixture = corpus.NegativeDir + "/RZ-CFG-025-deprecated-field"
	s := mustSuite(t)
	negatives := s.negatives()
	i := slices.IndexFunc(negatives, func(e *corpus.Entry) bool { return e.Name == fixture })
	if i < 0 {
		t.Fatalf("the corpus does not hold %s", fixture)
	}
	r := fixtureRun(s, negatives[i])
	reported, err := (cliPath{s}).validate(t.Context(), r)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		path outcome
		want []string
	}{
		{"a commit", outcome{recorded: true}, []string{"apiVersion", "spec.timeout"}},
		{"the objects of a namespace", outcome{recorded: true, unplaced: true}, []string{"spec.timeout"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o, err := reported.like(r, tc.path)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, d := range o.list {
				if d.Code != convert.CodeDeprecated {
					t.Errorf("another finding: %v", d)
				}
				got = append(got, d.Path.String())
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("held to the warnings of %v, want %v", got, tc.want)
			}
		})
	}
}

// checkObjects applies the documents of each namespace in the version written
// to a cluster of its own, and checks what it reads in both.
func checkObjects(t *testing.T, hook *webhook, docs map[string][]profile.Document, written string) {
	t.Helper()
	api, err := hook.cluster(clocktest.New(cliEpoch()))
	if err != nil {
		t.Fatal(err)
	}
	defer api.Close()
	object := func(d profile.Document, version string) string {
		text, err := objectOf(d, version)
		if err != nil {
			t.Fatal(err)
		}
		return text
	}
	for namespace, ds := range docs {
		for _, d := range ds {
			if err := api.Apply("kubectl", namespace, object(d, written)); err != nil {
				t.Fatalf("%s: %v", resourceOf(d).ID, err)
			}
		}
	}
	for namespace, ds := range docs {
		for _, d := range ds {
			id := resourceOf(d).ID
			i := slices.IndexFunc(kubeapi.RuralzKinds(), func(k kubeapi.Kind) bool { return k.Kind == string(id.Kind) })
			if i < 0 {
				t.Fatalf("no definition of the kind of %s", id)
			}
			for _, read := range []string{storedVersion, earlierVersion} {
				o, err := api.Get(t.Context(), read, kubeapi.RuralzKinds()[i].Plural, namespace, id.Name)
				if err != nil {
					t.Fatalf("%s written in %s and read in %s: %v", id, written, read, err)
				}
				if got, want := withoutServer(t, o), object(d, read); got != want {
					t.Errorf("%s written in %s and read in %s:\n%s\nwant:\n%s", id, written, read, got, want)
				}
			}
		}
	}
	if err := converted(api); err != nil {
		t.Error(err)
	}
}

// resourcesOf returns the documents of the base files of the Bundle at dir.
func resourcesOf(t *testing.T, s *suite, dir string) []profile.Document {
	t.Helper()
	b, err := s.cli.Parse(t.Context(), loaderSource(dir))
	if err != nil {
		t.Fatal(err)
	}
	var out []profile.Document
	for _, f := range b.Files() {
		if f.Overlay == "" {
			out = append(out, fileDocuments(t, filepath.Join(dir, filepath.FromSlash(f.Path)))...)
		}
	}
	return out
}

// fileDocuments returns the documents of a file of the corpus or an example.
func fileDocuments(t *testing.T, file string) []profile.Document {
	t.Helper()
	data, err := os.ReadFile(file) //nolint:gosec // G304: a file of the repository under test.
	if err != nil {
		t.Fatal(err)
	}
	docs, err := documentsOf(t.Context(), filepath.Base(file), data)
	if err != nil {
		t.Fatalf("%s: %v", file, err)
	}
	return docs
}

// withoutServer returns an object as JSON without what the API server keeps in
// its metadata.
func withoutServer(t *testing.T, o map[string]any) string {
	t.Helper()
	meta, _ := o["metadata"].(map[string]any)
	maps.DeleteFunc(meta, func(key string, _ any) bool {
		return slices.Contains([]string{"namespace", "uid", "resourceVersion", "generation", "creationTimestamp", "managedFields"}, key)
	})
	b, err := json.Marshal(o)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
