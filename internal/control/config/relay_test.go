// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/milestone"
)

// relayFile is a relay's configuration file with everything that one may hold.
const relayFile = `relay:
  peers: [control.home.example.com:8092, "192.0.2.7:8092"]
  clusters: [prod-eu, staging-eu]
registries:
  - host: ghcr.io
    credentialsFile: /etc/ruralz/ghcr
    redirectHosts: [pkg-containers.githubusercontent.com]
enrollment:
  serviceAccounts:
    - cluster: prod-eu
      issuer: https://oidc.example
      audience: ruralz
      subjects: [ruralz/ruralzd]
telemetry:
  otlp:
    endpoint: https://otel:4317
`

// TestParseRelay reads the file of a relay, which needs no setting at all: an
// empty file is that of a relay that serves every Cluster of its token.
func TestParseRelay(t *testing.T) {
	c, err := ParseRelay(t.Context(), []byte(relayFile), "relay.yaml", milestone.Preview())
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(c.Relay.Peers, []string{"control.home.example.com:8092", "192.0.2.7:8092"}) || !slices.Equal(c.Relay.Clusters, []string{"prod-eu", "staging-eu"}) ||
		len(c.Registries) != 1 || len(c.Enrollment.ServiceAccounts) != 1 || c.Telemetry.OTLP.Endpoint != "https://otel:4317" || c.Digest == "" {
		t.Errorf("ParseRelay = %+v", c)
	}
	for name, file := range map[string]string{"empty": "", "empty relay": "relay: {}\n", "empty lists": "relay:\n  peers: []\n  clusters: []\n"} {
		c, err := ParseRelay(t.Context(), []byte(file), "relay.yaml", milestone.Preview())
		if err != nil || len(c.Relay.Peers)+len(c.Relay.Clusters) != 0 || c.Digest == "" {
			t.Errorf("%s: ParseRelay = %+v, %v; want a relay without settings", name, c, err)
		}
	}
}

// TestRelayTakesNoOtherSetting: the file of a relay that holds any setting of a
// replica is refused with the setting's name, whatever its value and its letter
// case, and the key-encryption key with the reason too.
func TestRelayTakesNoOtherSetting(t *testing.T) {
	values := map[string]string{
		"git": "{url: https://git.example/shop}", "webhooks": "[]", "pluginTrustPolicy": "{mode: enforce}", "crd": "{controlKinds: true}",
		"sources": "{allowUngated: [dev]}", "enrollment.nodeCap": "5", "enrollment.mintingQuota": "5", "controlStore": "{driver: raft}",
		"api": "{}", "audit": "{retentionDays: 3}", "bootstrap": "{}", "keyEncryptionKeyFile": "/kek", "previousKeyEncryptionKeyFile": "/kek",
		"trust": "{}", "signer": "{driver: local}", "backup": "{}", "metrics": "{}", "ca": "{}",
	}
	// Every setting of Config is either a relay's or refused here, so that a new
	// one is decided on.
	known := slices.Concat(slices.Collect(maps.Keys(values)), RelaySettings())
	for name, typ := range settings(reflect.TypeFor[Config]()) {
		names := []string{name}
		if name == enrollmentSetting {
			names = names[:0]
			for below := range settings(typ) {
				names = append(names, name+"."+below)
			}
		}
		for _, n := range names {
			if !slices.Contains(known, n) {
				t.Errorf("whether a relay takes %s is not decided", n)
			}
		}
	}
	for name, value := range values {
		for _, spelled := range []string{name, strings.ToUpper(name)} {
			file := fmt.Sprintf("%s: %s\n", spelled, value)
			if top, below, ok := strings.Cut(spelled, "."); ok {
				file = fmt.Sprintf("%s:\n  %s: %s\n", top, below, value)
			}
			_, err := ParseRelay(t.Context(), []byte(file), "relay.yaml", milestone.Preview())
			if !errors.Is(err, ErrInvalid) || !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(name)+": ") {
				t.Errorf("%s: ParseRelay = %v, want ErrInvalid naming the setting", spelled, err)
			}
			if strings.HasSuffix(strings.ToLower(name), "keyencryptionkeyfile") && !strings.Contains(err.Error(), "must not lie on the host of a relay") {
				t.Errorf("%s: ParseRelay = %v, want the reason", spelled, err)
			}
		}
	}
}

// TestRelaySettingsRefused names what is wrong with the settings of a relay, and
// with those that it shares with a replica.
func TestRelaySettingsRefused(t *testing.T) {
	many := make([]string, 101)
	for i := range many {
		many[i] = fmt.Sprintf("c%d", i)
	}
	for name, tc := range map[string]struct{ in, want string }{
		"an unknown key":                 {"relay:\n  peer: a:8092\n", `unknown field "peer"`},
		"a peer without a port":          {"relay:\n  peers: [control.example.com]\n", `relay.peers[0] "control.example.com"`},
		"a peer that is a URL":           {"relay:\n  peers: [\"https://control.example.com\"]\n", "relay.peers[0]"},
		"a peer twice":                   {"relay:\n  peers: [a.example:8092, a.example:8092]\n", "relay.peers names a.example:8092 twice"},
		"no Cluster name":                {"relay:\n  clusters: [Prod_EU]\n", `relay.clusters: "Prod_EU" is not a Cluster name`},
		"a Cluster twice":                {"relay:\n  clusters: [a, a]\n", "relay.clusters: the Cluster a is named twice"},
		"101 Clusters":                   {"relay:\n  clusters: [" + strings.Join(many, ", ") + "]\n", "1 to 100 Clusters, not 101"},
		"a registry that is none":        {"registries:\n  - host: https://ghcr.io\n", "registries[0]"},
		"a service account that is none": {"enrollment:\n  serviceAccounts:\n    - cluster: a\n", "enrollment.serviceAccounts[0]"},
		"a cleartext OTLP endpoint":      {"telemetry:\n  otlp:\n    endpoint: http://otel:4317\n", "telemetry.otlp.endpoint"},
		"a relative file":                {"registries:\n  - host: ghcr.io\n    credentialsFile: ghcr\n", `registries[0].credentialsFile "ghcr" is not an absolute path`},
	} {
		if _, err := ParseRelay(t.Context(), []byte(tc.in), "relay.yaml", milestone.Preview()); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: ParseRelay = %v, want ErrInvalid naming %q", name, err, tc.want)
		}
	}
}

// TestReplicaTakesNoRelaySetting: relay in the file of a replica refuses it, in a
// build without relays with the release plan.
func TestReplicaTakesNoRelaySetting(t *testing.T) {
	for _, file := range []string{"relay: {}\n", "relay:\n  clusters: [prod-eu]\n", "RELAY:\n", "relay:\n"} {
		file = "keyEncryptionKeyFile: /k\n" + file
		for want, serving := range map[string]milestone.Serving{
			"relay holds the settings of a regional relay": milestone.Preview(),
			"relay is Planned (M4: Multi-region)":          {Release: 3},
		} {
			if _, err := ParseFor(t.Context(), []byte(file), "c.yaml", serving); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), want) {
				t.Errorf("ParseFor(%q) = %v, want ErrInvalid naming %q", file, err, want)
			}
		}
	}
	if _, err := ParseRelay(t.Context(), nil, "relay.yaml", milestone.Serving{Release: 3}); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "Planned (M4: Multi-region)") {
		t.Errorf("ParseRelay in a build without relays = %v, want the tag", err)
	}
}
