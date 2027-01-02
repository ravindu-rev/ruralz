// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/netaddr"
)

// Relay is the settings of a regional relay, Planned (M4: Multi-region)
// (docs/architecture/04-control-plane-and-gitops.md "The regional relay"). Both
// apply on reload.
type Relay struct {
	// Peers are the addresses of 8092 that the relay dials, each that of a
	// replica or one that leads to any replica. Empty, the relay dials the peer
	// that its join named and then the replicas that it learns of.
	Peers []string `json:"peers"`
	// Clusters are those that the relay serves of the ones that its record has.
	// Empty, it serves them all.
	Clusters []string `json:"clusters"`
}

// The names of the settings by which the files of a replica and of a relay
// differ.
const (
	relaySetting      = "relay"
	enrollmentSetting = "enrollment"
	kekSetting        = "keyEncryptionKeyFile"
	previousKEK       = "previousKeyEncryptionKeyFile"
)

// RelaySettings returns the names of the settings that the file of a relay may
// hold, all but relay as in that of a replica.
func RelaySettings() []string {
	return []string{relaySetting, "registries", enrollmentSetting + ".serviceAccounts", "telemetry"}
}

// ParseRelay is ParseFor for the file of a regional relay. It refuses every
// setting that a relay has no use for, above all the key-encryption key, which
// opens every key of the deployment and never lies on the host of a relay.
func ParseRelay(ctx context.Context, data []byte, name string, serving milestone.Serving) (*Config, error) {
	return parse(ctx, data, name, func(c *Config, set []string) error {
		if item := controlstore.RelayMilestone(); !serving.Serves(item) {
			return fmt.Errorf("the file of a regional relay, which is %s", item.Tag())
		}
		for _, kek := range []string{kekSetting, previousKEK} {
			if holds(set, kek) {
				return fmt.Errorf("%s: the key-encryption key must not lie on the host of a relay", kek)
			}
		}
		if others := slices.DeleteFunc(set, func(s string) bool { return holds(RelaySettings(), s) }); len(others) > 0 {
			return fmt.Errorf("%s: a relay takes only %s", strings.Join(others, ", "), strings.Join(RelaySettings(), ", "))
		}
		if err := c.Relay.validate(); err != nil {
			return err
		}
		return c.validate(serving)
	})
}

// validate checks the settings of a relay.
func (r *Relay) validate() error {
	seen := map[string]bool{}
	for i, p := range r.Peers {
		if _, err := netaddr.ParseHostPort(p); err != nil {
			return fmt.Errorf("relay.peers[%d] %q: %w", i, p, err)
		}
		if seen[p] {
			return fmt.Errorf("relay.peers names %s twice", p)
		}
		seen[p] = true
	}
	if len(r.Clusters) > 0 {
		if err := controlstore.CheckRelayClusters(r.Clusters); err != nil {
			return fmt.Errorf("relay.clusters: %w", err)
		}
	}
	return nil
}

// settingsOf returns the names of the settings that a file sets, sorted: those of
// its mapping, and of enrollment the ones below it.
func settingsOf(js []byte) ([]string, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(js, &top); err != nil {
		return nil, err
	}
	var out []string
	for name, raw := range top {
		if !strings.EqualFold(name, enrollmentSetting) {
			out = append(out, name)
			continue
		}
		var below map[string]json.RawMessage
		if err := json.Unmarshal(raw, &below); err != nil {
			return nil, err
		}
		for of := range below {
			out = append(out, enrollmentSetting+"."+of)
		}
	}
	slices.Sort(out)
	return out, nil
}

// holds reports whether names has the setting name. Like the decoder that reads
// the file, it goes by no letter case.
func holds(names []string, name string) bool {
	return slices.ContainsFunc(names, func(n string) bool { return strings.EqualFold(n, name) })
}
