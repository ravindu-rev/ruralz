// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/netaddr"
)

// checkPrometheus checks metrics.prometheus, the store external Rollout
// gates query (docs/architecture/04-control-plane-and-gitops.md "Process
// configuration"). Its answers let a Revision reach more Nodes, so it is
// asked over https, verified by caFile or the system roots; http reaches
// only a loopback address, such as a proxy beside the replica that signs
// the queries of a managed store.
func (c *Config) checkPrometheus() error {
	p := c.Metrics.Prometheus
	if p.URL == "" {
		if p.CAFile != "" || p.TokenFile != "" {
			return errors.New("metrics.prometheus.caFile and metrics.prometheus.tokenFile need metrics.prometheus.url")
		}
		return nil
	}
	u, err := url.Parse(p.URL)
	switch {
	// Neither message repeats a URL that may hold a password.
	case err != nil:
		return errors.New("metrics.prometheus.url is not a URL")
	case u.User != nil:
		return errors.New("metrics.prometheus.url holds a user: metrics.prometheus.tokenFile holds the store's credential")
	case u.Hostname() == "" || strings.ContainsAny(p.URL, "?#"):
		return fmt.Errorf("metrics.prometheus.url %q is not a URL with a host and without query and fragment", p.URL)
	}
	if port := u.Port(); port != "" {
		if _, err := netaddr.ParsePort(port); err != nil {
			return fmt.Errorf("metrics.prometheus.url %q: %w", p.URL, err)
		}
	}
	switch {
	case u.Scheme == "https":
	case u.Scheme != "http" || !loopback(u.Hostname()):
		return fmt.Errorf("metrics.prometheus.url %q is neither an https URL nor an http one of a loopback address", p.URL)
	case p.CAFile != "":
		return errors.New("metrics.prometheus.caFile needs an https metrics.prometheus.url")
	}
	return nil
}

// loopback reports a host that names this one without DNS: localhost, an
// address in 127.0.0.0/8 or ::1.
func loopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	a, err := netip.ParseAddr(host)
	return err == nil && a.IsLoopback() && !a.Is4In6()
}
