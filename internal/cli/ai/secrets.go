// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package ai

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/cli/launch"
	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/secret"
	"github.com/ravindu-rev/ruralz/internal/secret/resolver"
	"github.com/ravindu-rev/ruralz/internal/secret/vault"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Why no secretRef of a provider resolves, whose client a Node has.
var (
	errNoKubernetes = errors.New("ruralz has no Kubernetes client: name a local file for it in --secret-overrides")
	errNoVault      = errors.New("RURALZ_VAULT_ADDR is unset: set the RURALZ_VAULT_* settings of a Node, or name a local file for it in --secret-overrides")
)

// source is where the value of one secretRef of an account comes from.
type source struct {
	use secret.Use
	// file is the local file that --secret-overrides names for it, empty
	// without an entry.
	file string
	// missing says that a file reference has no entry, where with
	// --secret-overrides every one needs one; empty for any other.
	missing string
}

// secrets reads the values of the credentials of accounts: from the files of
// --secret-overrides, else as a Node resolves a secretRef
// (docs/architecture/08-security-and-identity.md "Secrets"). It follows no
// rotation, as one run ends before a value of it does.
type secrets struct {
	// resolver is nil when no account needs it.
	resolver *resolver.Resolver
}

// newSecrets finds the sources of every account among uses, the secretRefs of
// the Bundle, and warns of the entries of overrides, nil without
// --secret-overrides, that none of them names. It reads no value: only those
// of the providers that are measured ever are, and none that signs for
// credentials.sigv4. Settings under which a Node would not start fail the
// command where an account needs them.
func newSecrets(sio command.IO, clk clock.Clock, accounts []*account, uses []hub.SecretUse, overrides *launch.Overrides) (*secrets, error) {
	byName := map[string]*account{}
	for _, a := range accounts {
		byName[a.name] = a
	}
	resolves, asksVault := false, false
	for _, u := range uses {
		s := source{use: secret.Use{Ref: secret.RefOf(u.Ref), Resource: u.Resource, Path: u.Path, Loc: u.Loc, Kind: u.Kind}}
		if overrides != nil {
			name := string(u.Ref.Provider)
			if file, ok := overrides.File(name, u.Ref.Name); ok {
				s.file = file
			} else if u.Ref.Provider == v1alpha1.SecretProviderFile {
				s.missing = overrides.Missing(name, u.Ref.Name)
			}
		}
		a := byName[u.Resource.Name]
		if u.Resource.Kind != string(v1alpha1.KindAIProvider) || a == nil || a.signs() {
			continue
		}
		a.secrets = append(a.secrets, s)
		if s.file == "" && s.missing == "" {
			resolves = true
			asksVault = asksVault || u.Ref.Provider == v1alpha1.SecretProviderVault
		}
	}
	if overrides != nil {
		for _, w := range overrides.Unused() {
			_, _ = fmt.Fprintln(sio.Stderr, command.Printable(w))
		}
	}
	if !resolves {
		return &secrets{}, nil
	}
	r, err := newResolver(sio, clk, overrides != nil, asksVault)
	if err != nil {
		return nil, command.NoResult(err)
	}
	return &secrets{resolver: r}, nil
}

// signs reports whether the requests of the account are signed, with
// credentials.sigv4, so that its secrets are not sent but sign.
func (a *account) signs() bool { return a.spec.Credentials != nil && a.spec.Credentials.SigV4 != nil }

// newResolver returns the resolver of the secretRefs that no local file
// stands in for, under the settings that a Node would find in the
// environment of the command, its RURALZ_VAULT_* ones when asksVault. With
// overrides a ruralzd that the CLI launches has a private secret root, and
// so no file reference resolves.
func newResolver(sio command.IO, clk clock.Clock, overridden, asksVault bool) (*resolver.Resolver, error) {
	get := func(setting string) string {
		v, _ := sio.LookupEnv(setting)
		return v
	}
	cfg := resolver.Config{
		Root: native(resolver.DefaultRoot), LookupEnv: sio.LookupEnv, Clock: clk,
		KubernetesUnavailable: errNoKubernetes, VaultUnavailable: errNoVault,
	}
	if !overridden {
		cfg.Root = cmp.Or(get(resolver.SettingSecretRoot), cfg.Root)
		cfg.Protected = protected(get)
	}
	if asksVault {
		if c, err := vaultClient(get, clk); err != nil {
			cfg.VaultUnavailable = err
		} else {
			cfg.Vault = c
		}
	}
	return resolver.NewResolver(cfg)
}

// native returns the absolute path that p, a default of the settings of a
// Node, is on this operating system: Windows adds the drive.
func native(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return p
}

// protected returns the settings whose files and directories hold a Node's
// own secrets, which its secret root must not contain
// (docs/architecture/08-security-and-identity.md "Secrets", rule 5).
func protected(get func(string) string) []resolver.Protected {
	out := []resolver.Protected{{
		Setting: resolver.SettingDataDir,
		Path:    cmp.Or(get(resolver.SettingDataDir), native("/var/lib/ruralz")),
	}}
	for _, name := range []string{
		resolver.SettingAdminTLSDir, resolver.SettingAdminTokenFile, resolver.SettingAdminMetricsTokenFile,
		resolver.SettingMACKeyFile, resolver.SettingEnrollmentTokenFile, "RURALZ_REGISTRY_AUTH_FILE",
		vault.EnvCAFile, vault.EnvRoleIDFile, vault.EnvSecretIDFile, vault.EnvTokenFile,
	} {
		out = append(out, resolver.Protected{Setting: name, Path: get(name)})
	}
	return out
}

// vaultClient returns the client of the Vault that the RURALZ_VAULT_*
// settings name.
func vaultClient(get func(string) string, clk clock.Clock) (*vault.Client, error) {
	var unusable []string
	s := vault.ParseSettings(get, func(setting string, err error) {
		unusable = append(unusable, setting+": "+err.Error())
	})
	switch {
	case len(unusable) > 0:
		return nil, errors.New(strings.Join(unusable, "; "))
	case s == nil:
		return nil, errNoVault
	}
	return vault.New(vault.Config{
		Addr: s.Addr, AllowedPrefixes: s.AllowedPrefixes, Roots: s.Roots,
		Method: vault.Method(s.Auth), AuthPath: s.AuthPath, Role: s.Role,
		RoleIDFile: s.RoleIDFile, SecretIDFile: s.SecretIDFile, TokenFile: s.TokenFile,
		Clock: clk,
	})
}

// table returns the values of sources, those of one account. An error names
// the reference and why it has no value, never one.
func (s *secrets) table(ctx context.Context, sources []source) (secret.Store, error) {
	t := table{local: map[secret.Ref]secret.Value{}}
	var uses []secret.Use
	for _, src := range sources {
		switch {
		case src.missing != "":
			return nil, errcode.Errorf(resolver.CodeUnresolvable, "%s", src.missing)
		case src.file != "":
			v, err := resolver.FromFile(src.file, src.use)
			if err != nil {
				return nil, errcode.Errorf(resolver.CodeUnresolvable, "secretRef %s: %s, which --secret-overrides names for it: %w",
					src.use.Ref, src.file, err)
			}
			t.local[src.use.Ref] = v
		default:
			uses = append(uses, src.use)
		}
	}
	if len(uses) > 0 {
		resolved, ds := s.resolver.Resolve(ctx, uses)
		if resolved == nil {
			return nil, unresolved(ds)
		}
		t.resolved = resolved
	}
	return t, nil
}

// unresolved returns the findings ds of a Resolve that failed as one error.
func unresolved(ds diag.List) error {
	reasons := make([]string, 0, len(ds))
	for _, d := range ds {
		reason := d.Message
		if d.Hint != "" {
			reason += " (" + d.Hint + ")"
		}
		reasons = append(reasons, reason)
	}
	return errcode.Errorf(resolver.CodeUnresolvable, "%s", strings.Join(reasons, "; "))
}

// table holds the values of the credentials of one account.
type table struct {
	// local are those of the files of --secret-overrides, and resolved the
	// others, nil without any.
	local    map[secret.Ref]secret.Value
	resolved secret.Store
}

// Get implements secret.Store.
func (t table) Get(r secret.Ref) (secret.Value, bool) {
	if v, ok := t.local[r]; ok {
		return v, true
	}
	if t.resolved == nil {
		return secret.Value{}, false
	}
	return t.resolved.Get(r)
}

// Watch implements secret.Store. A value never changes within a run, so fn is
// not called.
func (table) Watch(secret.Ref, func(secret.Value) error) (stop func()) { return func() {} }
