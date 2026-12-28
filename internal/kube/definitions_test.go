// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package kube

import (
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/ravindu-rev/ruralz/internal/testkit/kubeapi"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
)

const routesDefinition = "routes.ruralz.io"

// definitionText is a definition of Routes with a member of its spec more.
func definitionText(more string) string {
	return `{"apiVersion":"apiextensions.k8s.io/v1","kind":"CustomResourceDefinition","metadata":{"name":"routes.ruralz.io"},"spec":{"group":"ruralz.io",` +
		`"names":{"kind":"Route","plural":"routes"},"scope":"Namespaced","versions":[{"name":"v1alpha1","served":true,"storage":true},` +
		`{"name":"v1beta1","served":true,"storage":false},{"name":"v1","served":false,"storage":false}]` + more + `}}`
}

// newDefinitions returns an API server with a definition of Routes and the
// client of an account that may read and write it.
func newDefinitions(t *testing.T, more string) (*kubeapi.Server, *Definitions) {
	t.Helper()
	s, err := kubeapi.New(kubeapi.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	if err := s.Define("kubectl", kubeapi.ClientSide, definitionText(more)); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	rule := kubeapi.Rule{Resource: kubeapi.Definitions, Verbs: []string{"get", "patch"}, Names: []string{routesDefinition, "policies.ruralz.io"}}
	if err := s.Account("control", rule).WriteFiles(dir); err != nil {
		t.Fatal(err)
	}
	env := s.Env()
	c, err := NewInCluster(Options{LookupEnv: func(k string) (string, bool) { v, ok := env[k]; return v, ok }, ServiceAccountDir: dir, UserAgent: "ruralz-control"})
	if err != nil {
		t.Fatal(err)
	}
	d, err := c.Definitions()
	if err != nil {
		t.Fatal(err)
	}
	return s, d
}

func TestDefinitionsGet(t *testing.T) {
	ca, err := pki.NewCA(pki.CAOptions{CommonName: "Server CA"})
	if err != nil {
		t.Fatal(err)
	}
	plain := Definition{Name: routesDefinition, Version: "1", Group: "ruralz.io", Kind: "Route", Served: []string{"v1alpha1", "v1beta1"}, Storage: "v1alpha1"}
	with := func(w ConversionWebhook) Definition {
		d := plain
		w.ReviewVersions = []string{"v1", "v1beta1"}
		d.Webhook = &w
		return d
	}
	hook := func(client string) string {
		return `,"conversion":{"strategy":"Webhook","webhook":{"clientConfig":{` + client + `},"conversionReviewVersions":["v1","v1beta1"]}}`
	}
	for name, tc := range map[string]struct {
		more string
		want Definition
	}{
		"no conversion": {"", plain},
		"a service": {
			hook(`"service":{"namespace":"gateways","name":"webhook","path":"/convert","port":8093}`),
			with(ConversionWebhook{Namespace: "gateways", Service: "webhook", Path: "/convert", Port: 8093, CABundle: []byte{}}),
		},
		"a service at the default port": {
			hook(`"service":{"namespace":"gateways","name":"webhook"}`),
			with(ConversionWebhook{Namespace: "gateways", Service: "webhook", Port: 443, CABundle: []byte{}}),
		},
		"a URL": {hook(`"url":"https://h.test/convert"`), with(ConversionWebhook{URL: "https://h.test/convert", CABundle: []byte{}})},
	} {
		t.Run(name, func(t *testing.T) {
			_, d := newDefinitions(t, tc.more)
			if got, err := d.Get(t.Context(), routesDefinition); err != nil || !reflect.DeepEqual(got, tc.want) {
				t.Errorf("Get = %+v (%+v), %v\nwant  %+v (%+v)", got, got.Webhook, err, tc.want, tc.want.Webhook)
			}
		})
	}
	s, d := newDefinitions(t, "")
	want := ConversionWebhook{Namespace: "gateways", Service: "webhook", Path: "/convert", Port: 8093, CABundle: ca.CertPEM, ReviewVersions: []string{"v1"}}
	def, err := d.Get(t.Context(), routesDefinition)
	if err != nil {
		t.Fatal(err)
	}
	named, err := d.Convert(t.Context(), "webhook", def, &want)
	if err != nil || !reflect.DeepEqual(named.Webhook, &want) || named.Version == def.Version {
		t.Fatalf("Convert = %+v (%+v), %v", named, named.Webhook, err)
	}
	if got, err := d.Get(t.Context(), routesDefinition); err != nil || !reflect.DeepEqual(got, named) {
		t.Errorf("Get after Convert = %+v, %v, want %+v", got, err, named)
	}
	// Another field manager owned the default, and no field but
	// spec.conversion changed hands.
	o, _ := s.Definition(routesDefinition)
	var managers []string
	for _, v := range o["metadata"].(map[string]any)["managedFields"].([]any) {
		m := v.(map[string]any)
		managers = append(managers, m["manager"].(string)+" "+m["operation"].(string))
	}
	if !reflect.DeepEqual(managers, []string{"kubectl Update", "webhook Apply"}) {
		t.Errorf("managers = %v", managers)
	}
	none, err := d.Convert(t.Context(), "webhook", named, nil)
	if err != nil || none.Webhook != nil {
		t.Errorf("Convert to none = %+v, %v", none, err)
	}
	// The webhook goes whoever owns it beside the client.
	for name, how := range map[string]kubeapi.How{"an update": kubeapi.Merge, "an apply": kubeapi.Forced} {
		if _, err := d.Convert(t.Context(), "webhook", none, &want); err != nil {
			t.Fatal(err)
		}
		o, _ := s.Definition(routesDefinition)
		again, _ := json.Marshal(o["spec"].(map[string]any)["conversion"])
		if err := s.Define("another", how, definitionText(`,"conversion":`+string(again))); err != nil {
			t.Fatal(err)
		}
		held, err := d.Get(t.Context(), routesDefinition)
		if err != nil {
			t.Fatal(err)
		}
		if none, err = d.Convert(t.Context(), "webhook", held, nil); err != nil || none.Webhook != nil {
			t.Errorf("Convert to none after %s of another manager = %+v, %v", name, none, err)
		}
	}
	if _, err := d.Convert(t.Context(), "webhook", named, nil); !errors.Is(err, ErrChanged) {
		t.Errorf("Convert of an older state = %v, want ErrChanged", err)
	}
	s.Undefine(routesDefinition)
	if _, err := d.Convert(t.Context(), "webhook", none, nil); err == nil {
		t.Error("Convert of a definition that is gone succeeds")
	}
}

func TestDefinitionsFailures(t *testing.T) {
	s, d := newDefinitions(t, "")
	if _, err := d.Get(t.Context(), "policies.ruralz.io"); !errors.Is(err, ErrNoDefinition) || !strings.Contains(err.Error(), "the CustomResourceDefinition policies.ruralz.io") {
		t.Errorf("Get of no definition = %v", err)
	}
	const right = "the service account may not read the CustomResourceDefinition clusters.ruralz.io (it needs get on customresourcedefinitions.apiextensions.k8s.io)"
	if _, err := d.Get(t.Context(), "clusters.ruralz.io"); err == nil || err.Error() != right {
		t.Errorf("Get without the right = %v\nwant %s", err, right)
	}
	if _, err := d.Convert(t.Context(), "webhook", Definition{Name: "clusters.ruralz.io"}, nil); err == nil || !strings.Contains(err.Error(), "it needs patch on customresourcedefinitions.apiextensions.k8s.io") {
		t.Errorf("Convert without the right = %v", err)
	}
	def, err := d.Get(t.Context(), routesDefinition)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Convert(t.Context(), "webhook", def, &ConversionWebhook{Namespace: "a", Service: "b", CABundle: []byte("none"), ReviewVersions: []string{"v1"}}); !errors.Is(err, ErrInvalid) {
		t.Errorf("Convert to a bundle that is none = %v, want ErrInvalid", err)
	}
	s.Fail(1, "get", kubeapi.Definitions, routesDefinition, http.StatusInternalServerError)
	if _, err := d.Get(t.Context(), routesDefinition); err == nil || !strings.Contains(err.Error(), "the API server answered 500") {
		t.Errorf("Get of a failing API server = %v", err)
	}
}

// Reads tells whether an object can be read in the version asked for, which
// takes the webhook of the definition where that version is not the stored
// one.
func TestObjectsReads(t *testing.T) {
	s, err := kubeapi.New(kubeapi.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	if err := s.Define("kubectl", kubeapi.ClientSide, definitionText("")); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := s.Account("control", kubeapi.All()).WriteFiles(dir); err != nil {
		t.Fatal(err)
	}
	env := s.Env()
	c, err := NewInCluster(Options{LookupEnv: func(k string) (string, bool) { v, ok := env[k]; return v, ok }, ServiceAccountDir: dir, UserAgent: "ruralz-control"})
	if err != nil {
		t.Fatal(err)
	}
	o, err := c.Objects()
	if err != nil {
		t.Fatal(err)
	}
	read := func(version string) (bool, error) {
		return o.Reads(t.Context(), Resource{Group: "ruralz.io", Version: version, Kind: "Route", Plural: "routes"}, "shop")
	}
	if found, err := read("v1alpha1"); found || err != nil {
		t.Errorf("Reads of no object = %t, %v", found, err)
	}
	if err := s.Apply("kubectl", "shop", `{"apiVersion":"ruralz.io/v1alpha1","kind":"Route","metadata":{"name":"a"},"spec":{}}`); err != nil {
		t.Fatal(err)
	}
	for _, v := range []string{"v1alpha1", "v1beta1"} {
		if found, err := read(v); !found || err != nil {
			t.Errorf("Reads in %s = %t, %v", v, found, err)
		}
	}
	if _, err := read("v1"); err == nil || !strings.HasSuffix(err.Error(), " the Route objects of namespace shop in ruralz.io/v1") {
		t.Errorf("Reads in a version that is not served = %v", err)
	}
	// Nothing serves the webhook: the stored version is as readable as before.
	d, err := c.Definitions()
	if err != nil {
		t.Fatal(err)
	}
	def, err := d.Get(t.Context(), routesDefinition)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Convert(t.Context(), "webhook", def, &ConversionWebhook{Namespace: "gateways", Service: "webhook", Path: "/convert", Port: 8093, ReviewVersions: []string{"v1"}}); err != nil {
		t.Fatal(err)
	}
	if found, err := read("v1alpha1"); !found || err != nil {
		t.Errorf("Reads in the stored version = %t, %v", found, err)
	}
	const text = "the API server does not read the Route objects of namespace shop in ruralz.io/v1beta1: conversion webhook for ruralz.io/v1alpha1, Kind=Route failed: "
	if found, err := read("v1beta1"); found || err == nil || !strings.HasPrefix(err.Error(), text) {
		t.Errorf("Reads through a webhook that nobody serves = %t, %v", found, err)
	}
	long := apierrors.NewInternalError(errors.New("x"))
	long.ErrStatus.Message = "conversion webhook for " + strings.Repeat("é", maxFailure)
	if got := conversionFailure(long); len(got) > maxFailure || !strings.HasSuffix(got, "éé") {
		t.Errorf("a long text is cut to %d bytes that end in %q", len(got), got[len(got)-4:])
	}
}
