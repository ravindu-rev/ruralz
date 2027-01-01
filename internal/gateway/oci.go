// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/egress"
	"github.com/ravindu-rev/ruralz/internal/gateway/artifact"
	"github.com/ravindu-rev/ruralz/internal/gateway/reload"
	"github.com/ravindu-rev/ruralz/internal/gateway/setting"
	"github.com/ravindu-rev/ruralz/internal/gateway/source"
	"github.com/ravindu-rev/ruralz/internal/signing"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// trustPolicySource is the NodeStatus source of revision_signature_off.
const trustPolicySource = "trust-policy"

// configSource is RURALZ_CONFIG's source: a watched directory
// (source.Watcher), an OCI reference (source.OCI) or the Control Stream
// (session.Session).
type configSource interface {
	reload.Source
	// AdminPort returns the admin.port of the Bundle the Node boots.
	AdminPort(ctx context.Context) (int, bool)
}

// buildSource returns the configuration source of the Node's mode. In
// OCI file mode it reaches the registry RURALZ_CONFIG names with the
// credentials of RURALZ_REGISTRY_AUTH_FILE, verifies under the OCI
// Revision trust policy of RURALZ_TRUST_POLICY_FILE (an empty one, which
// refuses every signed pull, without the file) and raises
// revision_signature_off while that policy's mode is off
// (docs/architecture/08-security-and-identity.md "Signed Revisions and
// Plugin artifacts"). In Control mode it is the Control Stream session,
// which hands its deliveries to the loader it is attached to, not to sink.
func (n *node) buildSource(ctx context.Context, guard *egress.Guard, sink func(source.Load)) (configSource, error) {
	s, clk, rt := n.s, n.clk, n.rt
	if n.control != nil {
		sess, err := n.buildSession()
		if err != nil {
			return nil, err
		}
		n.control.session = sess
		return sess, nil
	}
	if s.Mode != setting.ModeOCI {
		return source.New(source.Config{
			Path: s.Config, Pipeline: n.pipe, Variables: n.vars, Clock: clk, Logger: rt.Logger(componentSource), Sink: sink,
		})
	}
	opts := signing.RegistryOptions{
		Credentials: s.RegistryCredentials, RootCAs: n.p.roots, DialContext: registryDialer(s.OCI.Registry, guard),
		UserAgent: "ruralzd/" + n.version, Clock: clk,
	}
	if guard.EnvProxy() {
		opts.Proxy = http.ProxyFromEnvironment
	}
	repo, err := signing.NewRepository(s.OCI, opts)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", setting.EnvConfig, err)
	}
	policy, env := signing.Policy{Mode: signing.ModeEnforce}, ""
	if s.TrustPolicy != nil {
		policy, env = s.TrustPolicy.Revisions, s.TrustPolicy.Environment
	}
	var v *signing.SigstoreVerifier
	if policy.Mode == signing.ModeOff {
		rt.SetDegraded(catalog.ReasonRevisionSignatureOff, trustPolicySource, true)
		n.log.WarnContext(ctx, "OCI Revision signatures are not verified: the trust policy's revisions mode is off",
			catalog.KeyReason, catalog.ReasonRevisionSignatureOff.String())
	} else if v, err = signing.NewSigstoreVerifier(policy); err != nil {
		return nil, fmt.Errorf("%s: %w", setting.EnvTrustPolicyFile, err)
	}
	return source.NewOCI(source.OCIConfig{
		Reference: s.OCI, Repository: repo, Verifier: v, Environment: env, Marks: n.store, Pipeline: n.pipe,
		MaxContentBytes: n.pipe.Limits().MaxSourceBytes, Sink: sink, Status: rt, Clock: clk, Rand: n.p.rand,
		Logger: rt.Logger(componentSource), Interval: s.OCIPollInterval,
	})
}

// sourceName names RURALZ_CONFIG's source in logs: the directory path, the
// oci:// reference or the ruralz-control:// addresses.
func sourceName(s setting.Settings) string {
	switch s.Mode {
	case setting.ModeOCI:
		return "oci://" + s.OCI.String()
	case setting.ModeControl:
		return "ruralz-control://" + strings.Join(s.ControlAddresses, ",")
	default:
		return s.Config
	}
}

// registryDialer returns the dialer of the Node's registry connections:
// the registry RURALZ_CONFIG names is allowed as process configuration
// whatever its address, while every other connection, such as a redirect
// to a blob store or a token realm, goes through the egress guard and
// RURALZ_FETCH_ALLOW (docs/architecture/08-security-and-identity.md
// "Secrets", rule 6).
func registryDialer(registry string, guard *egress.Guard) func(ctx context.Context, network, address string) (net.Conn, error) {
	named := registry
	if _, _, err := net.SplitHostPort(registry); err != nil {
		named = net.JoinHostPort(strings.Trim(registry, "[]"), "443")
	}
	direct := &net.Dialer{Timeout: egress.DefaultDialTimeout}
	guarded := guard.Dialer(egress.DefaultDialTimeout)
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		if strings.EqualFold(address, named) {
			return direct.DialContext(ctx, network, address)
		}
		return guarded.DialContext(ctx, network, address)
	}
}

// artifactStore builds the store of the Plugin artifacts, of the policy
// artifacts of authz.opa and authz.cedar Policies and of the content that
// Revisions pin (internal/gateway/artifact). In file mode it pulls with
// RURALZ_REGISTRY_AUTH_FILE's credentials, every connection through the
// egress guard and RURALZ_FETCH_ALLOW, since a Bundle names these
// registries, and verifies under the trust policy file's plugins policy,
// which without the file trusts nothing. In Control mode it pulls through
// Ruralz Control's Plugin pull relay with the Node's certificate and
// verifies under the accepted anchor set's Plugin trust policy
// (trustPlugins).
func (n *node) artifactStore(ctx context.Context, guard *egress.Guard) (*artifact.Store, error) {
	s, clk, rt := n.s, n.clk, n.rt
	cfg := artifact.Config{
		DataDir: s.DataDir, Kept: n.keptArtifacts, Logger: rt.Logger(componentCompile),
		Registry: signing.RegistryOptions{UserAgent: "ruralzd/" + n.version, Clock: clk},
	}
	policy := signing.Policy{Mode: signing.ModeEnforce}
	if n.control != nil {
		cfg.Relay = &artifact.Relay{Address: n.control.addresses.Address, Transport: n.control.transport}
	} else {
		if s.TrustPolicy != nil {
			policy = s.TrustPolicy.Plugins
		}
		cfg.Registry.Credentials, cfg.Registry.RootCAs = s.RegistryCredentials, n.p.roots
		cfg.Registry.DialContext = guard.DialFunc(egress.DefaultDialTimeout)
		if guard.EnvProxy() {
			cfg.Registry.Proxy = http.ProxyFromEnvironment
		}
	}
	var err error
	if cfg.Verifier, err = n.pluginVerifier(ctx, policy); err != nil {
		return nil, fmt.Errorf("%s: %w", setting.EnvTrustPolicyFile, err)
	}
	return artifact.New(cfg)
}

// pluginVerifier returns the verifier of a Plugin trust policy, nil for
// one of mode off, which verifies nothing and raises plugin_signature_off.
func (n *node) pluginVerifier(ctx context.Context, policy signing.Policy) (*signing.SigstoreVerifier, error) {
	off := policy.Mode == signing.ModeOff
	n.rt.SetDegraded(catalog.ReasonPluginSignatureOff, trustPolicySource, off)
	if off {
		n.log.WarnContext(ctx, "Plugin and policy artifact signatures are not verified: the trust policy's plugins mode is off",
			catalog.KeyReason, catalog.ReasonPluginSignatureOff.String())
		return nil, nil
	}
	return signing.NewSigstoreVerifier(policy)
}

// keptArtifacts returns the artifacts and the pinned content the cache keeps
// beside the active Revision's: those of the Revisions a restart boots.
func (n *node) keptArtifacts() []string { return n.store.Artifacts() }
