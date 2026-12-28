// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package relayref

import (
	"errors"
	"testing"
)

func TestRepositoryAndSplit(t *testing.T) {
	for _, tc := range []struct {
		name, registry, repository string
		want                       string
		back                       string
	}{
		{"host", "ghcr.io", "acme/geo", "ghcr.io/acme/geo", "ghcr.io"},
		{"host in capitals", "GHCR.io", "acme/geo", "ghcr.io/acme/geo", "ghcr.io"},
		{"port", "registry.example.com:5000", "team/geo", "registry.example.com_5000/team/geo", "registry.example.com:5000"},
		{"single label", "localhost:5000", "geo", "localhost_5000/geo", "localhost:5000"},
		{"IPv4", "192.0.2.1:5000", "geo", "192.0.2.1_5000/geo", "192.0.2.1:5000"},
		{"IPv6 with a port", "[2001:db8::1]:5000", "geo", "ipv6__2001-0db8-0000-0000-0000-0000-0000-0001_5000/geo", "[2001:db8::1]:5000"},
		{"IPv6", "[::1]", "a/b/c", "ipv6__0000-0000-0000-0000-0000-0000-0000-0001/a/b/c", "[::1]"},
		{"hyphens", "a--b.example-registry.dev", "x__y/z-1", "a--b.example-registry.dev/x__y/z-1", "a--b.example-registry.dev"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Repository(tc.registry, tc.repository)
			if err != nil || got != tc.want {
				t.Fatalf("Repository(%q, %q) = %q, %v, want %q", tc.registry, tc.repository, got, err, tc.want)
			}
			registry, repository, err := Split(got)
			if err != nil || registry != tc.back || repository != tc.repository {
				t.Errorf("Split(%q) = %q, %q, %v, want %q, %q", got, registry, repository, err, tc.back, tc.repository)
			}
		})
	}
}

func TestRepositoryRefusesWhatIsNoRegistry(t *testing.T) {
	for _, registry := range []string{
		"", ":5000", "host:", "host:0", "host:65536", "host:05", "host:http", "[::1", "[::1]5000", "[::1]:", "[192.0.2.1]:5000",
		"[fe80::1%eth0]", "::1", "a_b", "-a", "a-", "a..b", "a/b", "user@host",
	} {
		if got, err := Repository(registry, "geo"); !errors.Is(err, ErrName) {
			t.Errorf("Repository(%q) = %q, %v, want ErrName", registry, got, err)
		}
	}
	for _, repository := range []string{"", "/geo"} {
		if got, err := Repository("ghcr.io", repository); !errors.Is(err, ErrName) {
			t.Errorf("Repository(ghcr.io, %q) = %q, %v, want ErrName", repository, got, err)
		}
	}
}

func TestSplitAcceptsOnlyWhatRepositoryWrites(t *testing.T) {
	for _, name := range []string{
		"", Pinned, "geo", "/geo", "ghcr.io/", "ghcr.io//geo", "GHCR.io/geo", "host_/geo", "host_05/geo", "host_5000_1/geo", "_5000/geo",
		"ipv6__1/geo", "ipv6__0000-0000-0000-0000-0000-0000-0000-001/geo", "ipv6__0000-0000-0000-0000-0000-0000-0000-000G/geo",
		"ipv6__0000-0000-0000-0000-0000-0000-0000-000A/geo",
		"ipv6__0000-0000-0000-0000-0000-0000-0000-0001_0/geo",
		"a..b/geo", "host:5000/geo",
	} {
		if registry, repository, err := Split(name); !errors.Is(err, ErrName) {
			t.Errorf("Split(%q) = %q, %q, %v, want ErrName", name, registry, repository, err)
		}
	}
}
