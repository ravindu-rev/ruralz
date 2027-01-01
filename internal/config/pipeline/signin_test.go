// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package pipeline

import (
	"reflect"
	"slices"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// devicesDoc returns gatewayDoc with an mqtt listener more for each name of a Policy, which signs its
// devices in: on lines 14, 19 and so on.
func devicesDoc(authentication ...string) string {
	doc := gatewayDoc
	for i, name := range authentication {
		n := string(rune('1' + i))
		doc += "    - name: devices-" + n + "\n      protocol: mqtt\n      port: 188" + n + "\n      mqtt:\n        authentication: " + name + "\n"
	}
	return doc
}

// keyDoc returns an auth.api-key Policy with the condition when.
func keyDoc(name, when string) string {
	return policyDoc(name, "auth.api-key", "  when: "+when+"\n  config: {header: x-api-key}\n")
}

// TestStageJListenerSignIn covers the Policy that signs the devices of a listener in, its
// mqtt.authentication, which is an attachment like one of spec.policies: the fields of the Policy
// compile at Gateway scope for onRequestHeaders, whether a Route's chain runs it too or not, and a
// finding names each listener.
func TestStageJListenerSignIn(t *testing.T) {
	preview := milestone.Preview()
	p := newPipeline(t, Options{Serving: &preview})
	const undeclared = "error RZ-CFG-014 Policy/key spec.when: CEL Policy.spec.when: undeclared reference to 'response' (Policy.spec.when has request, source, route, consumer, auth, now, region)"
	files := func(gateway string, docs ...string) map[string]string {
		f := map[string]string{"ruralz.yaml": gateway, "u.yaml": upstreamDoc("orders")}
		for i, d := range docs {
			f[string(rune('a'+i))+".yaml"] = d
		}
		return f
	}
	for _, tt := range []struct {
		name  string
		files map[string]string
		want  []string
	}{
		{"only a listener names it", files(devicesDoc("key"), keyDoc("key", "response.status == 200")), []string{"a.yaml:7:9 " + undeclared + " (attached at ruralz.yaml:14:25)"}},
		{
			"two listeners, the Gateway and a Route name it",
			files(devicesDoc("key", "key")+"  policies:\n    - name: key\n", keyDoc("key", "response.status == 200"), routeDoc("r", "orders", "")),
			[]string{"a.yaml:7:9 " + undeclared + " (attached at ruralz.yaml:14:25) (attached at ruralz.yaml:19:25) (attached at ruralz.yaml:21:7)"},
		},
		{
			"a Policy that signs nobody in has that one finding, and its fields are not those of a sign-in",
			files(devicesDoc("key"), policyDoc("key", "headers", "  when: response.status == 200\n  config: {response: {set: [{name: x-a, value: b}]}}\n")),
			[]string{"ruralz.yaml:14:25 error RZ-CFG-020 Gateway/edge spec.listeners[name=devices-1].mqtt.authentication: Policy \"key\" of type headers signs no connection in (name a Policy of type auth.jwt, auth.api-key, auth.basic or auth.mtls) (type set in a.yaml:6:9)"},
		},
		{"a name that no Policy has", files(devicesDoc("kye"), keyDoc("key", "source.ip != \"\"")), []string{"ruralz.yaml:14:25 error RZ-CFG-009 Gateway/edge spec.listeners[name=devices-1].mqtt.authentication: Policy \"kye\" not found (did you mean \"key\"?)"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			wantTexts(t, tt.name, run(t, p, bundle(tt.files), Request{}).Diagnostics, tt.want...)
		})
	}

	res := run(t, p, bundle(files(devicesDoc("key", "key", "other"), keyDoc("key", "source.ip != \"\""), keyDoc("other", "source.ip != \"\""), keyDoc("unused", "source.ip != \"\""))), Request{})
	wantTexts(t, "three listeners", res.Diagnostics)
	var got []string
	for _, u := range res.Validated.CEL {
		if u.Resource.Kind != string(v1alpha1.KindPolicy) {
			continue
		}
		got = append(got, u.Resource.Name)
		if want := (expr.Site{Place: expr.PlacePolicyWhen, Scope: phase.ScopeGateway, PolicyType: v1alpha1.PolicyTypeAuthAPIKey, FirstPhase: phase.OnRequestHeaders}); !reflect.DeepEqual(u.Site, want) {
			t.Errorf("Policy %s runs at %+v, want %+v", u.Resource.Name, u.Site, want)
		}
	}
	if want := []string{"key", "other"}; !slices.Equal(got, want) {
		t.Errorf("the expressions that can run are of %v, want %v", got, want)
	}
}

// TestListenerSignInSecrets checks that the secrets of a Policy that only a listener names are among
// those that a Node resolves, like those of the listener's tls.
func TestListenerSignInSecrets(t *testing.T) {
	preview := milestone.Preview()
	p := newPipeline(t, Options{Serving: &preview})
	gateway := gatewayDoc + `    - name: devices
      protocol: mqtts
      port: 8883
      tls:
        certificates:
          - name: devices
            certificate: {secretRef: {provider: file, name: /etc/ruralz/tls/devices.crt}}
            privateKey: {secretRef: {provider: file, name: /etc/ruralz/tls/devices.key}}
      mqtt: {authentication: fleet}
`
	fleet := policyDoc("fleet", "auth.mtls", "  config:\n    caCertificate: {secretRef: {provider: file, name: /etc/ruralz/mtls/ca.pem}}\n    crl: {secretRef: {provider: file, name: /etc/ruralz/mtls/crl.pem}}\n")
	res := run(t, p, bundle(map[string]string{"ruralz.yaml": gateway, "p.yaml": fleet}), Request{})
	wantTexts(t, "the Bundle", res.Diagnostics)
	names := map[string]bool{}
	for _, s := range res.Validated.Secrets {
		names[s.Ref.Name] = true
	}
	for _, want := range []string{"/etc/ruralz/tls/devices.crt", "/etc/ruralz/tls/devices.key", "/etc/ruralz/mtls/ca.pem", "/etc/ruralz/mtls/crl.pem"} {
		if !names[want] {
			t.Errorf("no secret of the Revision is %s: %v", want, names)
		}
	}
}
