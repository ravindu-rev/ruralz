// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/ravindu-rev/ruralz/internal/netaddr"
)

// Defaults of the enrollment limits (targets).
const (
	// DefaultNodeCap is a Cluster's enrollment.nodeCap when unset: the
	// Nodes one Ruralz Control deployment is built for, so the default
	// refuses no Cluster of a supported size.
	DefaultNodeCap = 10_000
	// DefaultMintingQuota is a Cluster's enrollment.mintingQuota when
	// unset, in Enrollment tokens per hour: every Node of a full Cell
	// enrolls again within one.
	DefaultMintingQuota = 1_000
)

// PerCluster is a limit each Cluster has of its own: a number, which every
// Cluster gets, or a mapping of default, the number of every Cluster that
// clusters does not name, and clusters, a number by Cluster name.
type PerCluster struct {
	// Default is zero when unset.
	Default  int
	Clusters map[string]int
}

// UnmarshalJSON reads either form, refusing an unknown key. A setting left
// empty is unset.
func (p *PerCluster) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if bytes.Equal(b, []byte("null")) {
		return nil
	}
	*p = PerCluster{}
	number := func(raw json.RawMessage) (int, error) {
		var n int
		if err := json.Unmarshal(raw, &n); err != nil || n < 1 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			return 0, fmt.Errorf("%s is not a whole number of at least 1", raw)
		}
		return n, nil
	}
	if !bytes.HasPrefix(b, []byte("{")) {
		n, err := number(b)
		if err != nil {
			return fmt.Errorf("a limit per Cluster: %w, nor a mapping of default and clusters", err)
		}
		p.Default = n
		return nil
	}
	var form struct {
		Default  json.RawMessage            `json:"default"`
		Clusters map[string]json.RawMessage `json:"clusters"`
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&form); err != nil {
		return fmt.Errorf("a limit per Cluster: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errors.New("a limit per Cluster: data after the mapping")
	}
	if form.Default != nil {
		n, err := number(form.Default)
		if err != nil {
			return fmt.Errorf("a limit per Cluster: default %w", err)
		}
		p.Default = n
	}
	for name, raw := range form.Clusters {
		// A Cluster has a metadata.name, an RFC 1123 label.
		if err := netaddr.CheckLabel(name); err != nil {
			return fmt.Errorf("a limit per Cluster: %q is not a Cluster name: %w", name, err)
		}
		n, err := number(raw)
		if err != nil {
			return fmt.Errorf("a limit per Cluster: %s %w", name, err)
		}
		if p.Clusters == nil {
			p.Clusters = make(map[string]int, len(form.Clusters))
		}
		p.Clusters[name] = n
	}
	return nil
}

// For returns a Cluster's number: its own, else Default, else def.
func (p PerCluster) For(cluster string, def int) int {
	if n, ok := p.Clusters[cluster]; ok {
		return n
	}
	if p.Default > 0 {
		return p.Default
	}
	return def
}

// NodeCap returns how many Nodes with a valid certificate a Cluster may
// have, enrollment.nodeCap.
func (c *Config) NodeCap(cluster string) int {
	return c.Enrollment.NodeCap.For(cluster, DefaultNodeCap)
}

// MintingQuota returns how many Enrollment tokens may be minted for a
// Cluster within one hour, enrollment.mintingQuota.
func (c *Config) MintingQuota(cluster string) int {
	return c.Enrollment.MintingQuota.For(cluster, DefaultMintingQuota)
}
