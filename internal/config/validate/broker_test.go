// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package validate

import (
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestBrokerCredentialChecks: the injected checks of auth.upstream-oauth2 and
// auth.upstream-sigv4 run on a kafka Upstream with messaging.credentials of that
// kind, their loc mapping a path under it to the source; on a broker that has no
// such way to sign in, and on any other Upstream, they do not.
func TestBrokerCredentialChecks(t *testing.T) {
	files := readDirs(t, baseDir)
	files["extra.yaml"] = `apiVersion: ruralz/v1beta1
kind: Upstream
metadata: {name: bearer}
spec:
  protocol: kafka
  endpoints: [{address: "kafka.shop.svc:9093"}]
  tls: {}
  messaging:
    credentials:
      oauth2: {grantType: metadata-server}
---
apiVersion: ruralz/v1beta1
kind: Upstream
metadata: {name: bearer-nats}
spec:
  protocol: nats
  endpoints: [{address: "nats.shop.svc:4222"}]
  tls: {}
  messaging:
    credentials:
      oauth2: {grantType: metadata-server}
---
apiVersion: ruralz/v1beta1
kind: Upstream
metadata: {name: bearer-http}
spec:
  protocol: http
  endpoints: [{address: "stock.shop.svc:8080"}]
  messaging:
    credentials:
      oauth2: {grantType: metadata-server}
---
apiVersion: ruralz/v1beta1
kind: Upstream
metadata: {name: msk}
spec:
  protocol: kafka
  endpoints: [{address: "b-1.msk.shop.example:9098"}]
  tls: {}
  messaging:
    credentials:
      sigv4: {region: eu-central-1, source: instance-metadata}
---
apiVersion: ruralz/v1beta1
kind: Upstream
metadata: {name: msk-mqtt}
spec:
  protocol: mqtt
  endpoints: [{address: "mqtt.shop.svc:8883"}]
  tls: {}
  messaging:
    credentials:
      sigv4: {region: eu-central-1, source: instance-metadata}
`
	var mu sync.Mutex
	ran := map[string][]string{}
	fake := func(way, field string) hub.PolicyCheck {
		return func(r *hub.Resource, loc func(diag.Path) diag.Location, add func(diag.Diagnostic)) {
			if r.Kind != v1alpha1.KindUpstream {
				return
			}
			mu.Lock()
			ran[way] = append(ran[way], r.Name)
			mu.Unlock()
			p := specPath(diag.Field("messaging"), diag.Field("credentials"), diag.Field(way), diag.Field(field))
			add(diag.Diagnostic{Code: CodeSchema, Severity: diag.SeverityError, Location: loc(p), Path: p, Message: "finding of " + way})
		}
	}
	v := newValidator(t, func(o *Options) {
		o.Checks = hub.Checks{
			v1alpha1.PolicyTypeAuthUpstreamSigV4:  fake("sigv4", "region"),
			v1alpha1.PolicyTypeAuthUpstreamOAuth2: fake("oauth2", "grantType"),
		}
	})
	b, table := loadFiles(t, files)
	_, ds := stageH(t, v, b, table, 3)
	if got := ran["oauth2"]; !slices.Equal(got, []string{"bearer"}) {
		t.Errorf("the oauth2 check ran on Upstreams %v, want bearer alone", got)
	}
	if got := ran["sigv4"]; !slices.Equal(got, []string{"msk"}) {
		t.Errorf("the sigv4 check ran on Upstreams %v, want msk alone", got)
	}
	text := diagText(t, ds)
	for _, want := range []string{
		"extra.yaml:10:27 error RZ-CFG-005 Upstream/bearer spec.messaging.credentials.oauth2.grantType: finding of oauth2\n",
		"extra.yaml:42:23 error RZ-CFG-005 Upstream/msk spec.messaging.credentials.sigv4.region: finding of sigv4\n",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("findings:\n%s\nwant among them:\n%s", text, want)
		}
	}
	if len(ds) != 5 {
		t.Errorf("%d findings, want one per check and one per Upstream that has no such way:\n%s", len(ds), text)
	}
}

// TestBrokerWithoutTree: an Upstream without a positioned tree is held to the rules
// of its typed view.
func TestBrokerWithoutTree(t *testing.T) {
	up := &v1alpha1.Upstream{Spec: v1alpha1.UpstreamSpec{
		Protocol:  v1alpha1.UpstreamProtocolNATS,
		Endpoints: []v1alpha1.Endpoint{{Address: "10.1.2.3:4222"}},
		Messaging: &v1alpha1.Messaging{Credentials: &v1alpha1.MessagingCredentials{Token: &v1alpha1.SecretValue{}}},
	}}
	rt := &v1alpha1.Route{Spec: v1alpha1.RouteSpec{Upstreams: []v1alpha1.RouteUpstream{{Name: "events"}}}}
	b := hub.NewBundle([]*hub.Resource{
		typedResource(v1alpha1.KindUpstream, "events", up, 1),
		typedResource(v1alpha1.KindRoute, "orders", rt, 2),
	})
	_, ds := stageH(t, newValidator(t, nil), b, nil, 1)
	var got []string
	for _, d := range ds {
		if d.Resource.Name == "events" {
			got = append(got, d.Code+" "+d.Path.String())
		}
	}
	if want := []string{CodeSchema + " spec.messaging", CodeCleartext + " spec.messaging.credentials"}; !slices.Equal(got, want) {
		t.Errorf("findings of the Upstream %q, want %q", got, want)
	}
}
