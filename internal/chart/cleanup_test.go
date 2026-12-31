// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package chart

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/kube"
	"github.com/ravindu-rev/ruralz/internal/testkit/kubeapi"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
)

// Services of webhooks, as NAMESPACE/NAME: that of the release that is gone,
// and that of another release in its namespace.
const (
	goneWebhook  = "edge/r1-control-webhook"
	otherWebhook = "edge/r2-control-webhook"
)

// noWebhook is the spec.conversion that names no webhook.
const noWebhook = `{"strategy":"None"}`

// leftovers is a cluster that the release was uninstalled from: the
// CustomResourceDefinitions stay, and nobody serves its webhook.
type leftovers struct {
	t   *testing.T
	clk *clocktest.Fake
	api *kubeapi.Server
	env environment
	ca  *pki.CA
}

// newLeftovers returns such a cluster without a definition, and the clean-up
// Job's pod with the rights that the chart grants it.
func newLeftovers(t *testing.T) *leftovers {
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
	l := &leftovers{t: t, clk: clocktest.New(epoch()), api: api, ca: ca}
	account := filepath.Join(t.TempDir(), "account")
	names := []string{"consumers.ruralz.io", "environments.ruralz.io", "gateways.ruralz.io", "plugins.ruralz.io", "policies.ruralz.io", "routes.ruralz.io", "upstreams.ruralz.io"}
	if err := api.Account("cleanup", kubeapi.Rule{Resource: kubeapi.Definitions, Verbs: []string{"get", "patch"}, Names: names}).WriteFiles(account); err != nil {
		t.Fatal(err)
	}
	vars := api.Env()
	l.env = environment{
		getenv: func(string) string { return "" }, clock: l.clk,
		kube: kube.Options{ServiceAccountDir: account, QPS: -1, LookupEnv: func(n string) (string, bool) { v, ok := vars[n]; return v, ok }},
	}
	return l
}

// by returns the spec.conversion that names the webhook of a Service.
func (l *leftovers) by(service, path string, port int) string {
	namespace, name, _ := strings.Cut(service, "/")
	return fmt.Sprintf(`{"strategy":"Webhook","webhook":{"clientConfig":{"caBundle":%q,"service":{"namespace":%q,"name":%q,"path":%q,"port":%d}},"conversionReviewVersions":["v1"]}}`,
		base64.StdEncoding.EncodeToString(l.ca.CertPEM), namespace, name, path, port)
}

// define has the definition of plural.ruralz.io serve two versions, of which
// the first one is stored, with this spec.conversion.
func (l *leftovers) define(plural, conversion string) error {
	return l.api.Define("ruralz-control-webhook", kubeapi.ClientSide, fmt.Sprintf(`{"apiVersion":"apiextensions.k8s.io/v1","kind":"CustomResourceDefinition",`+
		`"metadata":{"name":"%[1]s.ruralz.io"},"spec":{"group":"ruralz.io","names":{"kind":%[1]q,"plural":%[1]q},"scope":"Namespaced",`+
		`"versions":[{"name":"v1alpha1","served":true,"storage":true},{"name":"v1beta1","served":true,"storage":false}],"conversion":%[2]s}}`, plural, conversion))
}

// defined installs definitions, by plural name, with their spec.conversion.
func (l *leftovers) defined(conversions map[string]string) {
	l.t.Helper()
	for plural, conversion := range conversions {
		if err := l.define(plural, conversion); err != nil {
			l.t.Fatal(err)
		}
	}
}

// converts returns what converts the objects of a definition: the Service or
// the URL of its webhook, or "" without one.
func (l *leftovers) converts(plural string) string {
	l.t.Helper()
	o, ok := l.api.Definition(plural + ".ruralz.io")
	if !ok {
		l.t.Fatalf("the definition of the %s is gone", plural)
	}
	b, err := json.Marshal(o)
	if err != nil {
		l.t.Fatal(err)
	}
	var def struct {
		Spec struct {
			Conversion struct {
				Webhook struct {
					ClientConfig struct {
						URL     string
						Service struct{ Namespace, Name string }
					}
				}
			}
		}
	}
	if err := json.Unmarshal(b, &def); err != nil {
		l.t.Fatal(err)
	}
	c := def.Spec.Conversion.Webhook.ClientConfig
	if c.Service.Name != "" {
		return c.Service.Namespace + "/" + c.Service.Name
	}
	return c.URL
}

// patched returns the definitions that the Job changed or tried to, in order.
func (l *leftovers) patched() []string {
	var out []string
	for _, r := range l.api.Requests() {
		if r.Verb == "patch" {
			out = append(out, fmt.Sprintf("%s %d", r.Name, r.Status))
		}
	}
	return out
}

// cleanup starts the Job for the definitions of these plural names.
func (l *leftovers) cleanup(plurals ...string) *command {
	names := make([]string, len(plurals))
	for i, p := range plurals {
		names[i] = p + ".ruralz.io"
	}
	return start(l.t, l.env, "cleanup", "--service", goneWebhook, "--definitions", strings.Join(names, ","))
}

// TestCleanup: the webhook of the release that is gone is taken out of every
// definition that names its Service, whatever else is written there, and the
// API server reads the objects in each version again. A definition that names
// another webhook, or none, is not written.
func TestCleanup(t *testing.T) {
	l := newLeftovers(t)
	const url = "https://r1-control-webhook.edge.svc:8093/convert"
	l.defined(map[string]string{
		"routes":    l.by(goneWebhook, "/convert", 8093),
		"policies":  l.by(goneWebhook, "/another", 443),
		"upstreams": l.by(otherWebhook, "/convert", 8093),
		"gateways":  l.by("shop/r1-control-webhook", "/convert", 8093),
		"plugins":   `{"strategy":"Webhook","webhook":{"clientConfig":{"url":"` + url + `"},"conversionReviewVersions":["v1"]}}`,
		"consumers": noWebhook,
	})
	if err := l.api.Apply("kubectl", "shop", `{"apiVersion":"ruralz.io/v1alpha1","kind":"routes","metadata":{"name":"cart"},"spec":{}}`); err != nil {
		t.Fatal(err)
	}
	if _, err := l.api.Get(t.Context(), "ruralz.io/v1beta1", "routes", "shop", "cart"); err == nil {
		t.Fatal("the API server converts without the webhook")
	}

	c := l.cleanup("environments", "gateways", "routes", "upstreams", "policies", "plugins", "consumers")
	c.ends(ExitOK)
	for plural, want := range map[string]string{
		"routes": "", "policies": "", "upstreams": otherWebhook, "gateways": "shop/r1-control-webhook", "plugins": url, "consumers": "",
	} {
		if got := l.converts(plural); got != want {
			t.Errorf("the webhook of the %s is %q, want %q", plural, got, want)
		}
	}
	if got, want := l.patched(), []string{"routes.ruralz.io 200", "policies.ruralz.io 200"}; !slices.Equal(got, want) {
		t.Errorf("the writes are %q, want %q", got, want)
	}
	for _, v := range []string{"ruralz.io/v1alpha1", "ruralz.io/v1beta1"} {
		if o, err := l.api.Get(t.Context(), v, "routes", "shop", "cart"); err != nil || o["apiVersion"] != v {
			t.Errorf("the Route in %s = %v, %v", v, o["apiVersion"], err)
		}
	}
	for _, r := range l.api.Requests() {
		if r.UserAgent != "ruralz-control-kube" {
			t.Errorf("the User-Agent of %s %s is %q", r.Verb, r.Name, r.UserAgent)
		}
	}
	for _, name := range []string{"routes.ruralz.io", "policies.ruralz.io"} {
		if log := c.stdout.String(); !strings.Contains(log, `"msg":"conversion webhook taken out","component":"cleanup","resource_name":"`+name+`"`) {
			t.Errorf("the log does not name %s:\n%s", name, log)
		}
	}
}

// TestCleanupTriesAgain: a definition that the API server does not serve or
// change keeps the webhook in no other, and is tried again after a delay.
func TestCleanupTriesAgain(t *testing.T) {
	l := newLeftovers(t)
	named := l.by(goneWebhook, "/convert", 8093)
	l.defined(map[string]string{"routes": named, "policies": named, "upstreams": named})
	l.api.Fail(1, "get", kubeapi.Definitions, "routes.ruralz.io", http.StatusInternalServerError)
	l.api.Fail(1, "patch", kubeapi.Definitions, "policies.ruralz.io", http.StatusTooManyRequests)
	c := l.cleanup("routes", "policies", "upstreams")
	asleep(t, l.clk, retryFirst)
	c.logs("the definitions are not clean yet")
	if got := l.converts("upstreams"); got != "" {
		t.Errorf("the upstreams wait for the others with the webhook %q", got)
	}
	l.clk.Advance(retryFirst)
	c.ends(ExitOK)
	for _, plural := range []string{"routes", "policies"} {
		if got := l.converts(plural); got != "" {
			t.Errorf("the webhook of the %s is still %q", plural, got)
		}
	}
}

// TestCleanupTakenOver: a definition that another release takes over while the
// Job runs keeps that release's webhook.
func TestCleanupTakenOver(t *testing.T) {
	l := newLeftovers(t)
	l.defined(map[string]string{"routes": l.by(goneWebhook, "/convert", 8093)})
	l.api.Before(func(r kubeapi.Request) {
		if r.Verb != "patch" {
			return
		}
		l.api.Before(nil)
		if err := l.define("routes", l.by(otherWebhook, "/convert", 8093)); err != nil {
			t.Error(err)
		}
	})
	c := l.cleanup("routes")
	asleep(t, l.clk, retryFirst)
	c.logs("the CustomResourceDefinition routes.ruralz.io: the object changed or was deleted since")
	l.clk.Advance(retryFirst)
	c.ends(ExitOK)
	if got := l.converts("routes"); got != otherWebhook {
		t.Errorf("the webhook of the Routes is %q, want that of the other release", got)
	}
	if got, want := l.patched(), []string{"routes.ruralz.io 409"}; !slices.Equal(got, want) {
		t.Errorf("the writes are %q, want %q", got, want)
	}
}

// TestCleanupGivesUp: a definition that cannot be changed for cleanupTime
// fails the Job, whose log says which one, why and what is left to do.
func TestCleanupGivesUp(t *testing.T) {
	l := newLeftovers(t)
	l.defined(map[string]string{"routes": l.by(goneWebhook, "/convert", 8093)})
	l.api.Fail(1000, "patch", kubeapi.Definitions, "routes.ruralz.io", http.StatusForbidden)
	c := l.cleanup("routes")
	for delay := retryFirst; l.clk.Now().Before(epoch().Add(cleanupTime)); delay = min(2*delay, retryMax) {
		asleep(t, l.clk, delay)
		l.clk.Advance(delay)
	}
	c.ends(ExitFailure)
	log := c.stdout.String()
	for _, want := range []string{
		"a definition may still name the conversion webhook " + goneWebhook, "kubectl replace of ruralz-crds.yaml",
		"the service account may not write the CustomResourceDefinition routes.ruralz.io (it needs patch on customresourcedefinitions.apiextensions.k8s.io)",
	} {
		if !strings.Contains(log, want) {
			t.Errorf("the log does not hold %q:\n%s", want, log)
		}
	}
	if n := strings.Count(log, "the definitions are not clean yet"); n != 1 {
		t.Errorf("one reason is logged %d times, want once:\n%s", n, log)
	}
}

// TestCleanupStops: a Job deleted while it waits ends with a failure.
func TestCleanupStops(t *testing.T) {
	l := newLeftovers(t)
	l.defined(map[string]string{"routes": l.by(goneWebhook, "/convert", 8093)})
	l.api.Fail(1, "get", kubeapi.Definitions, "", http.StatusInternalServerError)
	c := l.cleanup("routes")
	asleep(t, l.clk, retryFirst)
	c.stop()
	c.ends(ExitFailure)
}
