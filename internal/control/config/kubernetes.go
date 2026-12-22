// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/netaddr"
)

// checkKubernetes checks the settings that bind Ruralz Control to
// Kubernetes: crd and enrollment.serviceAccounts[].
func (c *Config) checkKubernetes() error {
	if err := c.checkBindings(); err != nil {
		return err
	}
	return c.checkServiceAccounts()
}

// checkBindings checks crd.bindings[]: every entry names a namespace and an
// Environment, and an Environment has one primary source, so it is bound
// once; gitSources refuses one that a Git Bundle names too. One namespace
// may be the source of several Environments, as one Git Bundle may.
func (c *Config) checkBindings() error {
	bound := map[string]bool{}
	for i, b := range c.CRD.Bindings {
		at := fmt.Sprintf("crd.bindings[%d]", i)
		if err := netaddr.CheckLabel(b.Namespace); err != nil {
			return fmt.Errorf("%s.namespace %q: %w", at, b.Namespace, err)
		}
		if err := netaddr.CheckLabel(b.Environment); err != nil {
			return fmt.Errorf("%s.environment %q: %w", at, b.Environment, err)
		}
		if bound[b.Environment] {
			return fmt.Errorf("%s: the Environment %s is bound to two namespaces", at, b.Environment)
		}
		bound[b.Environment] = true
	}
	return nil
}

// checkServiceAccounts checks enrollment.serviceAccounts[]: every entry
// names a Cluster, an OpenID Connect issuer, an audience and the subjects it
// admits, and no token is admitted into two Clusters.
func (c *Config) checkServiceAccounts() error {
	type account struct{ issuer, audience, subject string }
	clusters := map[account]string{}
	for i, s := range c.Enrollment.ServiceAccounts {
		at := fmt.Sprintf("enrollment.serviceAccounts[%d]", i)
		if err := netaddr.CheckLabel(s.Cluster); err != nil {
			return fmt.Errorf("%s.cluster %q: %w", at, s.Cluster, err)
		}
		if err := checkIssuer(s.Issuer); err != nil {
			return fmt.Errorf("%s.issuer %q: %w", at, s.Issuer, err)
		}
		if s.Audience == "" || strings.TrimSpace(s.Audience) != s.Audience {
			return fmt.Errorf("%s.audience %q is empty or has surrounding spaces", at, s.Audience)
		}
		if len(s.Subjects) == 0 {
			return fmt.Errorf("%s.subjects is empty", at)
		}
		for j, sub := range s.Subjects {
			if err := checkSubject(sub); err != nil {
				return fmt.Errorf("%s.subjects[%d] %q: %w", at, j, sub, err)
			}
			a := account{issuer: s.Issuer, audience: s.Audience, subject: sub}
			if other, ok := clusters[a]; ok && other != s.Cluster {
				return fmt.Errorf("%s: %s is also admitted into the Cluster %s with the same issuer and audience", at, sub, other)
			}
			clusters[a] = s.Cluster
		}
	}
	return nil
}

// checkIssuer checks an issuer URL (OpenID Connect Discovery 1.0 section
// 3): https with a host, and no user, query or fragment.
func checkIssuer(issuer string) error {
	u, err := url.Parse(issuer)
	if err != nil {
		return errors.New("not a URL")
	}
	if u.Scheme != "https" || u.Host == "" || u.User != nil || strings.ContainsAny(issuer, "?#") {
		return errors.New("not an https URL without user, query and fragment")
	}
	return nil
}

// checkSubject checks a service account written NAMESPACE/NAME.
func checkSubject(subject string) error {
	namespace, name, ok := strings.Cut(subject, "/")
	if !ok {
		return errors.New("not NAMESPACE/NAME")
	}
	if err := netaddr.CheckLabel(namespace); err != nil {
		return fmt.Errorf("the namespace: %w", err)
	}
	if err := netaddr.CheckObjectName(name); err != nil {
		return fmt.Errorf("the name: %w", err)
	}
	return nil
}
