// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"errors"
	"strings"
	"testing"
)

// TestKubernetesSettings checks the settings that bind namespaces and admit
// service accounts, naming the entry at fault.
func TestKubernetesSettings(t *testing.T) {
	const account = `
enrollment:
  serviceAccounts:
    - cluster: prod-eu
      issuer: https://oidc.example/id/1/
      audience: ruralz
      subjects: [edge/ruralzd, edge/ruralzd.blue]
      caFile: /etc/ruralz/oidc-ca.pem
`
	edit := func(old, with string) string { return strings.Replace(account, old, with, 1) }
	second := func(entry string) string { return account + strings.TrimPrefix(entry, "\n") }
	for name, tc := range map[string]struct{ in, want string }{
		"bindings": {in: `
crd:
  controlKinds: true
  bindings:
    - {namespace: shop, environment: staging}
    - {namespace: shop, environment: prod}
`},
		"a binding without a namespace": {in: `
crd:
  bindings:
    - {environment: prod}
`, want: `crd.bindings[0].namespace ""`},
		"a binding without an Environment": {in: `
crd:
  bindings:
    - {namespace: shop, environment: prod}
    - {namespace: shop}
`, want: `crd.bindings[1].environment ""`},
		"an Environment of two namespaces": {in: `
crd:
  bindings:
    - {namespace: shop, environment: prod}
    - {namespace: shop-prod, environment: prod}
`, want: "crd.bindings[1]: the Environment prod is bound to two namespaces"},
		"a service account": {in: account},
		"a service account of two issuers": {in: second(`
    - cluster: prod-eu
      issuer: https://oidc.example/id/2
      audience: ruralz
      subjects: [edge/ruralzd]
`)},
		"a service account of two audiences": {in: second(`
    - cluster: prod-us
      issuer: https://oidc.example/id/1/
      audience: ruralz-us
      subjects: [edge/ruralzd]
`)},
		"a service account of two Clusters": {in: second(`
    - cluster: prod-us
      issuer: https://oidc.example/id/1/
      audience: ruralz
      subjects: [edge/other, edge/ruralzd]
`), want: "enrollment.serviceAccounts[1]: edge/ruralzd is also admitted into the Cluster prod-eu"},
		"no Cluster":                   {in: edit("prod-eu", `""`), want: "enrollment.serviceAccounts[0].cluster"},
		"an issuer without TLS":        {in: edit("https://", "http://"), want: "enrollment.serviceAccounts[0].issuer"},
		"an issuer that is no URL":     {in: edit("https://oidc.example/id/1/", "kubernetes/serviceaccount"), want: "not an https URL"},
		"an issuer with a query":       {in: edit("id/1/", "id/1/?a=b"), want: "not an https URL"},
		"an issuer with a user":        {in: edit("oidc.example", "user@oidc.example"), want: "not an https URL"},
		"no audience":                  {in: edit("audience: ruralz", `audience: ""`), want: "enrollment.serviceAccounts[0].audience"},
		"an audience with spaces":      {in: edit("audience: ruralz", `audience: " ruralz"`), want: "surrounding spaces"},
		"no subject":                   {in: edit("[edge/ruralzd, edge/ruralzd.blue]", "[]"), want: "enrollment.serviceAccounts[0].subjects is empty"},
		"a subject without namespace":  {in: edit("edge/ruralzd.blue", "ruralzd"), want: `enrollment.serviceAccounts[0].subjects[1] "ruralzd": not NAMESPACE/NAME`},
		"a subject of the sub claim":   {in: edit("edge/ruralzd.blue", "system:serviceaccount:edge:ruralzd"), want: "not NAMESPACE/NAME"},
		"a subject with a pattern":     {in: edit("edge/ruralzd.blue", `"edge/*"`), want: "the name"},
		"a subject of any namespace":   {in: edit("edge/ruralzd.blue", `"*/ruralzd"`), want: "the namespace"},
		"a relative path of a CA file": {in: edit("/etc/ruralz/oidc-ca.pem", "oidc-ca.pem"), want: "enrollment.serviceAccounts[0].caFile"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Parse(t.Context(), []byte("keyEncryptionKeyFile: /k\n"+tc.in), "c.yaml")
			if tc.want == "" {
				if err != nil {
					t.Errorf("Parse = %v", err)
				}
				return
			}
			if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Parse = %v, want ErrInvalid naming %q", err, tc.want)
			}
		})
	}
}
