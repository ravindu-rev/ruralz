// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration && linux

package chart

import (
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"

	"github.com/ravindu-rev/ruralz/internal/testkit/binaries"
	"github.com/ravindu-rev/ruralz/internal/testkit/kubeapi"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
)

// TestT4 runs the whole of T4 on Kubernetes' own API server, with the built
// binaries (docs/operations/01-deployment-topologies.md "T4: Kubernetes with
// Helm, HPA and CRDs"). The operator applies the definitions and installs the
// chart with a namespace that is the Bundle of an Environment. The Nodes start
// with the release and ask to enroll until the first administrators accepted the
// trust root's anchor set and their Cluster is defined. They enroll with the
// tokens of their service account, which Ruralz Control checks with the keys of
// the API server, and proxy what the objects say, over HTTPS with the
// certificate of a Secret and to the endpoints of a Service, both of which the
// chart's rights let them read. A change of an object reaches every Node, one
// that is wrong reaches none and says so in its conditions. The objects are in
// the newest version of ruralz.io, whichever one the API server stores.
func TestT4(t *testing.T) {
	inNetworks(t, variants(t)[1:], binaries.BuildOptions{
		Commands: []string{binaries.Ruralzd, binaries.RuralzControl, binaries.RuralzControlKube, binaries.Ruralz},
	}, t4)
}

func t4(t *testing.T, v variant, bins binaries.Set) {
	k := newKubelet(t, v, map[string][]string{binaries.RuralzControl: {bins.RuralzControl, bins.RuralzControlKube}, binaries.Ruralzd: {bins.Ruralzd}})
	// The names are those of testdata/values/crd.yaml.
	const control, nodes, bound, environment, cell = release + "-control", release + "-nodes", "shop-prod", "prod", "prod-eu-west"
	version := newestVersion()
	if err := k.define(definitions(t, servedVersions()...)...); err != nil {
		t.Fatal(err)
	}
	root := newTrustRoot(t)
	k.SetData(kubeapi.Secrets, control+"-files", map[string]string{"key-encryption-key": randomKey(t), "trust-root.pem": root.public})
	ca, err := pki.NewCA(pki.CAOptions{})
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := ca.Server("api.shop.example")
	if err != nil {
		t.Fatal(err)
	}
	k.SetData(kubeapi.Secrets, "edge-tls", map[string]string{"tls.crt": string(leaf.ChainPEM), "tls.key": string(leaf.KeyPEM)})
	m := k.install(chartDir, "crd", "--set-json", `nodes.rbac={"discoveryNamespaces":["`+bound+`"],"secretNames":["edge-tls"]}`)

	replicas := k.replicas(get[*appsv1.StatefulSet](t, m, control))
	set := get[*appsv1.StatefulSet](t, m, nodes)
	fleet := []*podRun{k.replica(set, 0), k.replica(set, 1)}
	bootstrap := job(t, m)
	if code, message := k.start(bootstrap.Name+"-1", "", bootstrap.Spec.Template, nil).wait(); code != 0 {
		t.Fatalf("the bootstrap Job ended with %d: %s", code, message)
	}
	ready(t, "every replica is ready", replicas)
	eventually(t, "every Node asked to enroll", func() bool {
		return !slices.ContainsFunc(fleet, func(p *podRun) bool { return !p.said("Cluster " + cell + " is not defined") })
	})
	pins, _ := k.Data(kubeapi.ConfigMaps, release+"-enrollment-pins")
	secret, _ := k.Data(kubeapi.Secrets, control+"-bootstrap")
	op := newOperator(t, pins["serverCaSha256"], func() netip.Addr { return replicas[0].addr })
	_, security := op.administrators(secret["credential"])
	security.signIn()
	op.anchor(security, root, bins.Ruralz)

	// One object of each kind that the Bundle needs, as an operator writes it.
	object := func(kind, name string, spec map[string]any) string {
		b, err := json.Marshal(map[string]any{"apiVersion": "ruralz.io/" + version, "kind": kind, "metadata": map[string]any{"name": name}, "spec": spec})
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	apply := func(namespace string, objects ...string) {
		t.Helper()
		if err := k.apply(namespace, objects...); err != nil {
			t.Fatal(err)
		}
	}
	greeting := func(text string) string {
		return object("Environment", environment, map[string]any{"variables": map[string]string{"GREETING": text}})
	}
	route := func(upstream, timeout string) string {
		return object("Route", "orders", map[string]any{
			"match": map[string]any{"path": map[string]any{"prefix": "/"}}, "timeout": timeout,
			"policies": []any{map[string]any{"name": "greet"}}, "upstreams": []any{map[string]any{"name": upstream}},
		})
	}
	file := func(key string) map[string]any {
		return map[string]any{"secretRef": map[string]any{"provider": "kubernetes", "name": "edge-tls", "key": key}}
	}
	apply("", greeting("hello"), object("Cluster", cell, map[string]any{
		"environment": environment, "region": "eu-west-1", "rollout": map[string]any{"strategy": "all-at-once", "autoRollback": true},
	}))
	upstream := startUpstream(t)
	// The controller of EndpointSlices writes one for the pods of a Service.
	apply(bound, fmt.Sprintf(`{"apiVersion":"discovery.k8s.io/v1","kind":"EndpointSlice","metadata":{"name":"orders-1","labels":{"kubernetes.io/service-name":"orders"}},
		"addressType":"IPv4","ports":[{"name":"http","port":%d,"protocol":"TCP"}],"endpoints":[{"addresses":[%q],"conditions":{"ready":true}}]}`, upstream.Port(), upstream.Addr()))
	apply(bound,
		object("Gateway", "edge", map[string]any{"listeners": []any{
			map[string]any{"name": "http", "protocol": "http", "port": 8080},
			map[string]any{"name": "https", "protocol": "https", "port": 8443, "tls": map[string]any{
				"certificates": []any{map[string]any{"name": "edge", "certificate": file("tls.crt"), "privateKey": file("tls.key")}},
			}},
		}}),
		object("Upstream", "orders", map[string]any{"protocol": "http", "discovery": map[string]any{"type": "kubernetes", "service": "orders", "namespace": bound, "port": "http"}}),
		object("Policy", "greet", map[string]any{"type": "headers", "config": map[string]any{"response": map[string]any{"set": []any{map[string]any{"name": "x-greeting", "value": "${GREETING}"}}}}}),
		route("orders", "5s"),
	)

	ready(t, "every Node is ready", fleet)

	trust, err := pki.ClientTLS(ca, nil)
	if err != nil {
		t.Fatal(err)
	}
	trust.ServerName = "api.shop.example"
	services := k.addressed()
	at := slices.IndexFunc(services, func(s corev1.Service) bool { return s.Name == nodes })
	if at < 0 {
		t.Fatalf("the Service %s has no address", nodes)
	}
	bases := []string{"http://" + net.JoinHostPort(services[at].Spec.ClusterIP, "8080"), "https://" + net.JoinHostPort(services[at].Spec.ClusterIP, "8443")}
	for _, p := range fleet {
		bases = append(bases, "https://"+net.JoinHostPort(p.addr.String(), "8443"))
	}
	greets := func(what, want string) {
		t.Helper()
		eventually(t, what, func() bool {
			return !slices.ContainsFunc(bases, func(base string) bool {
				got, err := greetingOf(t, trust, base)
				if err != nil {
					t.Errorf("%s: %v", what, err)
				}
				return got != want
			})
		})
	}
	greets("the Nodes proxy what the objects say", "hello")
	bundle := map[string]string{"gateways": "edge", "upstreams": "orders", "policies": "greet", "routes": "orders"}
	conditions := func(plural string) map[string]string {
		t.Helper()
		o, err := k.Get(t.Context(), "ruralz.io/"+version, plural, bound, bundle[plural])
		if err != nil {
			t.Fatal(err)
		}
		return conditionsOf(t, o)
	}
	met := func(generation int) map[string]string {
		out := map[string]string{}
		for _, c := range []string{"Accepted", "ResolvedRefs", "Programmed"} {
			out[c] = fmt.Sprintf("True %s@%d", c, generation)
		}
		return out
	}
	eventually(t, "every object says that the Nodes run it", func() bool {
		return !slices.ContainsFunc(keys(bundle), func(plural string) bool { return !maps.Equal(conditions(plural), met(1)) })
	})

	apply("", greeting("good day"))
	greets("a changed variable of the Environment reaches every Node", "good day")

	// A Route to no Upstream is no part of any Revision: the Nodes go on.
	apply(bound, route("nowhere", "5s"))
	eventually(t, "the Route says that its Upstream is not there", func() bool {
		return conditions("routes")["ResolvedRefs"] == "False RefNotFound@2"
	})
	greets("the Nodes run the last Revision", "good day")
	apply(bound, route("orders", "7s"))
	eventually(t, "the repaired Route reaches the Nodes", func() bool { return maps.Equal(conditions("routes"), met(3)) })
	greets("the Nodes run the repaired Route", "good day")

	// Another client changes an entry of a list that the author of a Route then
	// leaves out. What the server-side apply stores in its place is null, and
	// the Nodes run what the file says.
	kubectl := func(stdin string, args ...string) {
		t.Helper()
		if _, err := k.api.(*official).kubectl(stdin, append(args, "--namespace="+bound)...); err != nil {
			t.Fatal(err)
		}
	}
	moved := func(spec map[string]any) {
		t.Helper()
		spec["match"] = map[string]any{"path": map[string]any{"prefix": "/moved"}}
		kubectl(object("Route", "moved", spec), "apply", "--server-side", "--filename=-")
	}
	moved(map[string]any{"upstreams": []any{map[string]any{"name": "orders", "weight": 1}}})
	kubectl("", "patch", "routes.ruralz.io", "moved", "--type=json", `--patch=[{"op": "replace", "path": "/spec/upstreams/0/weight", "value": 2}]`)
	moved(map[string]any{"redirect": map[string]any{"path": "/new"}})
	left, err := k.Get(t.Context(), "ruralz.io/"+version, "routes", bound, "moved")
	if err != nil {
		t.Fatal(err)
	}
	if v, ok := follow(left, []string{"spec", "upstreams"}); !ok || v != nil {
		t.Errorf("the Upstreams that the author left out are stored as %v (%v), want null", v, ok)
	}
	eventually(t, "the Nodes redirect", func() bool {
		return !slices.ContainsFunc(bases, func(base string) bool {
			status, header, _, err := ask(t, trust, base+"/moved")
			if err != nil {
				t.Error(err)
			}
			return status != http.StatusFound || header.Get("Location") != base+"/new"
		})
	})
}

// ask sends a request over a connection of its own and returns the answer,
// also one that redirects.
func ask(t *testing.T, trust *tls.Config, url string) (status int, header http.Header, body string, err error) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
	if err != nil {
		return 0, nil, "", err
	}
	resp, err := (&http.Client{
		Timeout: 30 * time.Second, Transport: &http.Transport{TLSClientConfig: trust.Clone(), DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}).Do(req)
	if err != nil {
		return 0, nil, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	text, err := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, string(text), err
}

// greetingOf asks the Node at base and returns the greeting of its answer.
func greetingOf(t *testing.T, trust *tls.Config, base string) (string, error) {
	t.Helper()
	status, header, body, err := ask(t, trust, base+"/orders")
	if err != nil {
		return "", err
	}
	if status != http.StatusOK || body != "hello from /orders" {
		return "", fmt.Errorf("%s answers %d %q", base, status, body)
	}
	return header.Get("X-Greeting"), nil
}

// conditionsOf returns the conditions of an object by their type, each as its
// status, its reason and the generation that it is about.
func conditionsOf(t *testing.T, o map[string]any) map[string]string {
	t.Helper()
	b, err := json.Marshal(o["status"])
	var status struct {
		Conditions []struct {
			Type, Status, Reason string
			ObservedGeneration   int
		}
	}
	if err != nil || json.Unmarshal(b, &status) != nil {
		t.Fatalf("the status of an object = %v", o["status"])
	}
	out := map[string]string{}
	for _, c := range status.Conditions {
		out[c.Type] = fmt.Sprintf("%s %s@%d", c.Status, c.Reason, c.ObservedGeneration)
	}
	return out
}
