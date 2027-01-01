// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package relayref maps an artifact's registry and repository to the
// repository Ruralz Control's Plugin pull relay serves it under
// (docs/architecture/04-control-plane-and-gitops.md "Plugin pull relay"),
// so Nodes, which ask for it, and the relay, which answers, share one
// mapping: the registry as the first path component, then the repository.
//
// A registry is a host with an optional port, whose colon no OCI
// repository name may hold, so the port follows an underscore, which no
// host holds: registry.example.com:5000/team/geo is served as
// registry.example.com_5000/team/geo. An IPv6 literal is written as its
// eight groups joined by hyphens after "ipv6__".
//
// The files that Revisions pin by digest come from no registry: the relay
// serves them under the repository Pinned.
package relayref

import (
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
)

// ErrName reports a registry, or a relay repository, the mapping does not
// cover.
var ErrName = errors.New("relayref: not a registry and repository")

// Base is the path the relay serves its API under, the OCI distribution API's
// own. A GET of it alone says whether Ruralz Control would keep a stream of the
// Node that asks.
const Base = "/v2/"

// Pinned is the relay repository of the files that Revisions pin by digest
// (docs/architecture/02-configuration-model.md "Content pinned by digest"),
// each a blob of its digest: one component, which Repository writes for no
// artifact.
const Pinned = "pinned"

// prefixIPv6 starts the component of an IPv6 registry: a double underscore
// appears in no other component the mapping writes.
const prefixIPv6 = "ipv6__"

// Repository returns the repository the relay serves repository of
// registry under. registry is a host with an optional port, matched
// without regard to case, as DNS does.
func Repository(registry, repository string) (string, error) {
	if repository == "" || strings.HasPrefix(repository, "/") {
		return "", fmt.Errorf("%w: repository %q", ErrName, repository)
	}
	host, port, err := split(strings.ToLower(registry))
	if err != nil {
		return "", err
	}
	component := host
	if a, err := netip.ParseAddr(host); err == nil && a.Is6() {
		b := a.As16()
		groups := make([]string, 0, len(b)/2)
		for i := 0; i < len(b); i += 2 {
			groups = append(groups, hex.EncodeToString(b[i:i+2]))
		}
		component = prefixIPv6 + strings.Join(groups, "-")
	}
	if port != "" {
		component += "_" + port
	}
	return component + "/" + repository, nil
}

// Split returns the registry and the repository the relay repository name
// stands for: the inverse of Repository.
func Split(name string) (registry, repository string, err error) {
	component, repository, ok := strings.Cut(name, "/")
	if !ok || component == "" || repository == "" {
		return "", "", fmt.Errorf("%w: %q", ErrName, name)
	}
	rest, v6 := strings.CutPrefix(component, prefixIPv6)
	host, port, hasPort := strings.Cut(rest, "_")
	if v6 {
		if host, err = groups(host); err != nil {
			return "", "", err
		}
	}
	registry = host
	switch {
	case hasPort:
		registry = net.JoinHostPort(host, port)
	case v6:
		registry = "[" + host + "]"
	}
	// Only a name Repository writes is accepted, so every artifact has one
	// path.
	if back, err := Repository(registry, repository); err != nil || back != name {
		return "", "", fmt.Errorf("%w: %q", ErrName, name)
	}
	return registry, repository, nil
}

// groups reads the eight hyphen-joined groups of an IPv6 component.
func groups(s string) (string, error) {
	parts := strings.Split(s, "-")
	if len(parts) != 8 {
		return "", fmt.Errorf("%w: IPv6 host %q", ErrName, s)
	}
	var b [16]byte
	for i, p := range parts {
		g, err := hex.DecodeString(p)
		if err != nil || len(g) != 2 {
			return "", fmt.Errorf("%w: IPv6 host %q", ErrName, s)
		}
		copy(b[2*i:], g)
	}
	return netip.AddrFrom16(b).String(), nil
}

// split separates a lower-case registry's host and port.
func split(registry string) (host, port string, err error) {
	host = registry
	if strings.HasPrefix(registry, "[") {
		end := strings.IndexByte(registry, ']')
		if end < 0 {
			return "", "", fmt.Errorf("%w: registry %q", ErrName, registry)
		}
		host, port = registry[1:end], registry[end+1:]
		if a, err := netip.ParseAddr(host); err != nil || !a.Is6() || a.Zone() != "" {
			return "", "", fmt.Errorf("%w: registry %q", ErrName, registry)
		}
		if port != "" {
			if port[0] != ':' {
				return "", "", fmt.Errorf("%w: registry %q", ErrName, registry)
			}
			port = port[1:]
			if port == "" {
				return "", "", fmt.Errorf("%w: registry %q", ErrName, registry)
			}
		}
	} else if h, p, ok := strings.Cut(registry, ":"); ok {
		host, port = h, p
		if port == "" {
			return "", "", fmt.Errorf("%w: registry %q", ErrName, registry)
		}
	}
	if port != "" {
		if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 || strconv.Itoa(n) != port {
			return "", "", fmt.Errorf("%w: port of registry %q", ErrName, registry)
		}
	}
	if !strings.Contains(host, ":") {
		for _, label := range strings.Split(host, ".") {
			if !dnsLabel(label) {
				return "", "", fmt.Errorf("%w: registry %q", ErrName, registry)
			}
		}
	}
	return host, port, nil
}

// dnsLabel reports whether l is a lower-case DNS label: 1 to 63 letters,
// digits and inner hyphens.
func dnsLabel(l string) bool {
	if l == "" || len(l) > 63 || l[0] == '-' || l[len(l)-1] == '-' {
		return false
	}
	for i := 0; i < len(l); i++ {
		c := l[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
			return false
		}
	}
	return true
}
