// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/milestone"
)

// valid is a configuration file using every section.
const valid = `git:
  url: https://git.example/platform.git
  branch: main
  credentialsFile: /etc/ruralz/git-token
  caFile: /etc/ruralz/git-ca.crt
  bundles:
    - url: git@git.example:payments.git
      branch: main
      directory: bundle
      credentialsFile: /etc/ruralz/payments-key
      knownHostsFile: /etc/ruralz/known_hosts
      environments: [payments-prod]
webhooks:
  - source: https://git.example/platform.git
    secretFile: /etc/ruralz/webhook
registries:
  - host: ghcr.io
    credentialsFile: /etc/ruralz/ghcr
    redirectHosts: [pkg-containers.githubusercontent.com]
pluginTrustPolicy:
  mode: enforce
crd:
  bindings:
    - namespace: checkout
      environment: checkout-prod
sources:
  allowUngated: [dev]
enrollment:
  nodeCap: 500
  serviceAccounts:
    - cluster: prod-eu
      issuer: https://oidc.example
      audience: ruralz
      subjects: [ruralz/ruralzd]
controlStore:
  finalizeAfter: 48h
api:
  tlsCertFile: /etc/ruralz/api.crt
  tlsKeyFile: /etc/ruralz/api.key
telemetry:
  otlp:
    endpoint: https://otel:4317
audit:
  retentionDays: 30
bootstrap:
  restoreHold: true
keyEncryptionKeyFile: /etc/ruralz/kek
trust:
  rootKeyFile: /etc/ruralz/root.pub
signer:
  driver: aws-kms
  awsKms:
    keyId: alias/ruralz
    region: eu-west-1
backup:
  recipientFiles: [/etc/ruralz/backup.pub]
metrics:
  prometheus:
    url: https://prometheus:9090
ca:
  peer:
    certFile: /etc/ruralz/peer-ca.crt
    keyFile: /etc/ruralz/peer-ca.key
`

// TestParse reads every section and digests the bytes.
func TestParse(t *testing.T) {
	c, err := Parse(t.Context(), []byte(valid), "ruralz-control.yaml")
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(valid))
	if c.Digest != "sha256:"+hex.EncodeToString(sum[:]) {
		t.Errorf("Digest = %s", c.Digest)
	}
	if time.Duration(c.ControlStore.FinalizeAfter) != 48*time.Hour || c.AuditRetentionDays() != 30 || !c.Bootstrap.RestoreHold ||
		c.Signer.Driver != "aws-kms" || c.Signer.AWSKMS.Region != "eu-west-1" || c.CA.Peer == nil || c.CA.Node != nil ||
		len(c.Git.Bundles) != 1 || c.Git.Bundles[0].Environments[0] != "payments-prod" || c.NodeCap("prod-eu") != 500 {
		t.Errorf("Parse = %+v", c)
	}
	if c, err := Parse(t.Context(), []byte(`{"keyEncryptionKeyFile":"/k"}`), "c.json"); err != nil || c.AuditRetentionDays() != DefaultAuditRetentionDays {
		t.Errorf("a JSON file = %v", err)
	}
}

// TestParseRefuses every invalid file, naming the cause.
func TestParseRefuses(t *testing.T) {
	for name, tc := range map[string]struct{ in, want string }{
		"an unknown key":                 {in: "keyEncryptionKeyFile: /k\nunknownSetting: 1\n", want: `unknown field "unknownSetting"`},
		"a value of another type":        {in: "keyEncryptionKeyFile: /k\naudit:\n  retentionDays: soon\n", want: "retentionDays"},
		"a relative path":                {in: "keyEncryptionKeyFile: kek\n", want: `keyEncryptionKeyFile "kek" is not an absolute path`},
		"no key-encryption key":          {in: "audit:\n  retentionDays: 3\n", want: "keyEncryptionKeyFile is required"},
		"an unknown driver":              {in: "keyEncryptionKeyFile: /k\ncontrolStore:\n  driver: mysql\n", want: `controlStore.driver "mysql" is not raft or postgres`},
		"a negative soak":                {in: "keyEncryptionKeyFile: /k\ncontrolStore:\n  finalizeAfter: -1h\n", want: "negative"},
		"half the API TLS pair":          {in: "keyEncryptionKeyFile: /k\napi:\n  tlsCertFile: /c\n", want: "go together"},
		"no retention":                   {in: "keyEncryptionKeyFile: /k\naudit:\n  retentionDays: 0\n", want: "positive"},
		"the same KEK twice":             {in: "keyEncryptionKeyFile: /k\npreviousKeyEncryptionKeyFile: /k\n", want: "names keyEncryptionKeyFile"},
		"an unknown signer":              {in: "keyEncryptionKeyFile: /k\nsigner:\n  driver: hsm\n", want: "signer.driver"},
		"a CA without its key":           {in: "keyEncryptionKeyFile: /k\nca:\n  node:\n    certFile: /c\n", want: "ca.node needs"},
		"a trust policy not a mapping":   {in: "keyEncryptionKeyFile: /k\npluginTrustPolicy: [1]\n", want: "not a mapping"},
		"a trust policy that is invalid": {in: "keyEncryptionKeyFile: /k\npluginTrustPolicy:\n  mode: audit\n", want: `pluginTrustPolicy.mode "audit"`},
		"a trust policy no Node can use": {in: "keyEncryptionKeyFile: /k\npluginTrustPolicy:\n  keys: [plugins.pem]\n", want: "pluginTrustPolicy.keys[0]"},
		"a cleartext OTLP endpoint":      {in: "keyEncryptionKeyFile: /k\ntelemetry:\n  otlp:\n    endpoint: http://otel:4317\n", want: "telemetry.otlp.endpoint"},
		"a cleartext audit sink":         {in: "keyEncryptionKeyFile: /k\naudit:\n  otlp:\n    endpoint: grpc://sink:4317\n", want: "audit.otlp.endpoint"},
		"a bad OTLP endpoint":            {in: "keyEncryptionKeyFile: /k\ntelemetry:\n  otlp:\n    endpoint: otel:4317\n", want: "telemetry.otlp.endpoint"},
		"two documents":                  {in: "keyEncryptionKeyFile: /k\n---\nkeyEncryptionKeyFile: /j\n", want: "2 documents"},
		"a duration in another notation": {in: "keyEncryptionKeyFile: /k\ncontrolStore:\n  finalizeAfter: 1 day\n", want: `duration "1 day"`},
	} {
		_, err := Parse(t.Context(), []byte(tc.in), "c.yaml")
		if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: Parse = %v, want ErrInvalid naming %q", name, err, tc.want)
		}
	}
}

// TestPostgresDriver takes controlStore.driver postgres only in a build that
// serves the track that delivers it, and only with the file that names the
// database.
func TestPostgresDriver(t *testing.T) {
	const file = "keyEncryptionKeyFile: /k\ncontrolStore:\n  driver: postgres\n"
	const urlFile = "  postgres:\n    urlFile: /etc/ruralz/database\n"
	exited := milestone.Serving{Release: 3, Exited: []milestone.Track{milestone.MultiRegion}}
	other := milestone.Serving{Release: 3, Exited: []milestone.Track{milestone.EventPublishing, milestone.TrafficPlugins, milestone.EventIngress}}
	for name, tc := range map[string]struct {
		in      string
		serving milestone.Serving
		// want is what the refusal names; empty when the file is taken.
		want string
	}{
		"before the track exits":   {in: file + urlFile, serving: milestone.Serving{Release: 3}, want: "controlStore.driver postgres is Planned (M4: Multi-region)"},
		"after other tracks exit":  {in: file + urlFile, serving: other, want: "Planned (M4: Multi-region)"},
		"once the track exits":     {in: file + urlFile, serving: exited},
		"in a preview build":       {in: file + urlFile, serving: milestone.Preview()},
		"once the milestone exits": {in: file + urlFile, serving: milestone.Serving{Release: 4}},
		"without the file":         {in: file, serving: exited, want: "needs controlStore.postgres.urlFile"},
		"with a relative file":     {in: file + "  postgres:\n    urlFile: database\n", serving: exited, want: `controlStore.postgres.urlFile "database" is not an absolute path`},
		"a negative soak":          {in: file + urlFile + "  finalizeAfter: -1h\n", serving: exited, want: "finalizeAfter is negative"},
	} {
		c, err := ParseFor(t.Context(), []byte(tc.in), "c.yaml", tc.serving)
		switch {
		case tc.want == "" && err != nil:
			t.Errorf("%s: ParseFor = %v, want the configuration", name, err)
		case tc.want == "" && (c.ControlStore.Driver != DriverPostgres || c.ControlStore.Postgres.URLFile != "/etc/ruralz/database"):
			t.Errorf("%s: ParseFor = %+v, want the driver and its file", name, c.ControlStore)
		case tc.want != "" && (!errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), tc.want)):
			t.Errorf("%s: ParseFor = %v, want ErrInvalid naming %q", name, err, tc.want)
		}
	}
	// Parse reads for the build that runs.
	_, err := Parse(t.Context(), []byte(file+urlFile), "c.yaml")
	if served := milestone.Current().Serves(milestone.Item{Milestone: 4, Track: milestone.MultiRegion}); (err == nil) != served {
		t.Errorf("Parse = %v in a build that serves the driver: %t", err, served)
	}
}

// TestRestartChanges names only the restart-only settings that differ.
func TestRestartChanges(t *testing.T) {
	a, err := Parse(t.Context(), []byte(valid), "a.yaml")
	if err != nil {
		t.Fatal(err)
	}
	edited := strings.Replace(strings.Replace(valid, "retentionDays: 30", "retentionDays: 60", 1), "region: eu-west-1", "region: us-east-1", 1)
	b, err := Parse(t.Context(), []byte(edited), "b.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if got := a.RestartChanges(b); !slices.Equal(got, []string{"signer"}) {
		t.Errorf("RestartChanges = %v, want [signer]", got)
	}
}
