// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package setting

import (
	"crypto/x509"
	"errors"
	"fmt"
	"net/url"
	"os"
	"slices"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/secret/vault"
)

// The Node's Vault client settings, for the secretRef provider vault
// (docs/architecture/08-security-and-identity.md "Secrets").
const (
	// EnvVaultAddr is Vault's address: an https URL.
	EnvVaultAddr = "RURALZ_VAULT_ADDR"
	// EnvVaultAllowedPrefixes are the Vault API path prefixes a vault
	// reference may read: comma-separated, segment-aligned, required with
	// RURALZ_VAULT_ADDR.
	EnvVaultAllowedPrefixes = "RURALZ_VAULT_ALLOWED_PREFIXES"
	// EnvVaultCAFile is an optional CA bundle verifying Vault: an absolute
	// path, read at start.
	EnvVaultCAFile = "RURALZ_VAULT_CA_FILE"
	// EnvVaultAuth is the authentication method: kubernetes, approle or
	// token.
	EnvVaultAuth = "RURALZ_VAULT_AUTH"
	// EnvVaultAuthPath is the method's mount, by default the method's
	// name.
	EnvVaultAuthPath = "RURALZ_VAULT_AUTH_PATH"
	// EnvVaultRole is the role the kubernetes method logs in to.
	EnvVaultRole = "RURALZ_VAULT_ROLE"
	// EnvVaultRoleIDFile and EnvVaultSecretIDFile hold the approle
	// method's role ID and secret ID: absolute paths.
	EnvVaultRoleIDFile   = "RURALZ_VAULT_ROLE_ID_FILE"
	EnvVaultSecretIDFile = "RURALZ_VAULT_SECRET_ID_FILE" //nolint:gosec // G101: a setting name, not a credential.
	// EnvVaultTokenFile is the token file a Vault Agent sink writes (the
	// token method): an absolute path.
	EnvVaultTokenFile = "RURALZ_VAULT_TOKEN_FILE" //nolint:gosec // G101: a setting name, not a credential.
)

// Vault authentication methods (RURALZ_VAULT_AUTH).
const (
	VaultAuthKubernetes = "kubernetes"
	VaultAuthAppRole    = "approle"
	VaultAuthToken      = "token"
)

// Vault setting errors.
var (
	// ErrVaultAddr is a RURALZ_VAULT_ADDR that is not an https URL with a
	// host.
	ErrVaultAddr = errors.New("must be an https URL with a host and no query")
	// ErrVaultAuth is a RURALZ_VAULT_AUTH that names no method.
	ErrVaultAuth = errors.New("must be kubernetes, approle or token")
	// ErrVaultUnset is a RURALZ_VAULT_* setting without RURALZ_VAULT_ADDR.
	ErrVaultUnset = errors.New("is set but " + EnvVaultAddr + " is not")
	// ErrVaultNotTaken is a setting the chosen method does not take.
	ErrVaultNotTaken = errors.New("is not taken by the chosen " + EnvVaultAuth + " method")
	// ErrVaultAuthPath is a mount with an empty, . or .. segment.
	ErrVaultAuthPath = errors.New("must be a mount path without empty, . or .. segments")
	// ErrVaultCA is a CA bundle holding no PEM certificate.
	ErrVaultCA = errors.New("holds no PEM certificate")
	// ErrVaultPrefix is an allowed prefix that is empty, has an empty, .
	// or .. segment, or names one of Vault's own mounts.
	ErrVaultPrefix = errors.New("each prefix must be a Vault path without empty, ., .., auth, sys, identity or cubbyhole segments")
)

// VaultSettings are the Node's Vault client settings.
type VaultSettings struct {
	// Addr is RURALZ_VAULT_ADDR.
	Addr string
	// AllowedPrefixes are RURALZ_VAULT_ALLOWED_PREFIXES's entries, trimmed
	// of spaces and slashes.
	AllowedPrefixes []string
	// CAFile is RURALZ_VAULT_CA_FILE and Roots its certificates, read at
	// start; nil without the setting: the system roots.
	CAFile string
	Roots  *x509.CertPool
	// Auth is RURALZ_VAULT_AUTH and AuthPath RURALZ_VAULT_AUTH_PATH or the
	// method's name.
	Auth, AuthPath string
	// Role is RURALZ_VAULT_ROLE (kubernetes).
	Role string
	// RoleIDFile and SecretIDFile are RURALZ_VAULT_ROLE_ID_FILE and
	// RURALZ_VAULT_SECRET_ID_FILE (approle).
	RoleIDFile, SecretIDFile string
	// TokenFile is RURALZ_VAULT_TOKEN_FILE (token).
	TokenFile string
}

// protected returns the files the Vault settings name, for the secret
// root rule; empty without Vault.
func (v *VaultSettings) protected() []ProtectedPath {
	if v == nil {
		return nil
	}
	return []ProtectedPath{
		{EnvVaultCAFile, v.CAFile},
		{EnvVaultRoleIDFile, v.RoleIDFile},
		{EnvVaultSecretIDFile, v.SecretIDFile},
		{EnvVaultTokenFile, v.TokenFile},
	}
}

// vault parses the RURALZ_VAULT_* settings: nil without RURALZ_VAULT_ADDR,
// when every other one must be unset too. With it, RURALZ_VAULT_AUTH is
// required, each method requires its own settings and refuses the others',
// files are absolute paths and the CA bundle is read now.
func (l *loader) vault(get func(string) string) *VaultSettings {
	names := []string{EnvVaultAllowedPrefixes, EnvVaultCAFile, EnvVaultAuth, EnvVaultAuthPath, EnvVaultRole, EnvVaultRoleIDFile, EnvVaultSecretIDFile, EnvVaultTokenFile}
	addr := get(EnvVaultAddr)
	if addr == "" {
		for _, n := range names {
			if get(n) != "" {
				l.fail(n, ErrVaultUnset)
			}
		}
		return nil
	}
	v := &VaultSettings{
		Addr:         addr,
		Auth:         get(EnvVaultAuth),
		AuthPath:     strings.Trim(get(EnvVaultAuthPath), "/"),
		Role:         get(EnvVaultRole),
		CAFile:       l.absolute(EnvVaultCAFile, get(EnvVaultCAFile)),
		RoleIDFile:   l.absolute(EnvVaultRoleIDFile, get(EnvVaultRoleIDFile)),
		SecretIDFile: l.absolute(EnvVaultSecretIDFile, get(EnvVaultSecretIDFile)),
		TokenFile:    l.absolute(EnvVaultTokenFile, get(EnvVaultTokenFile)),
	}
	if u, err := url.Parse(addr); err != nil || u.Scheme != "https" || u.Host == "" || u.RawQuery != "" || u.Fragment != "" {
		l.fail(EnvVaultAddr, fmt.Errorf("%w: %q", ErrVaultAddr, addr))
	}
	if raw := get(EnvVaultAllowedPrefixes); raw == "" {
		l.fail(EnvVaultAllowedPrefixes, fmt.Errorf("%w with %s", ErrRequired, EnvVaultAddr))
	} else {
		for _, p := range strings.Split(raw, ",") {
			p = strings.Trim(strings.TrimSpace(p), "/")
			if _, err := vault.CheckPrefix(p); err != nil {
				l.fail(EnvVaultAllowedPrefixes, fmt.Errorf("%w: %q", ErrVaultPrefix, p))
				continue
			}
			v.AllowedPrefixes = append(v.AllowedPrefixes, p)
		}
	}
	var takes, requires []string
	switch v.Auth {
	case VaultAuthKubernetes:
		takes, requires = []string{EnvVaultRole}, []string{EnvVaultRole}
	case VaultAuthAppRole:
		takes = []string{EnvVaultRoleIDFile, EnvVaultSecretIDFile}
		requires = takes
	case VaultAuthToken:
		takes, requires = []string{EnvVaultTokenFile}, []string{EnvVaultTokenFile}
	case "":
		l.fail(EnvVaultAuth, fmt.Errorf("%w with %s", ErrRequired, EnvVaultAddr))
	default:
		l.fail(EnvVaultAuth, fmt.Errorf("%w: %q", ErrVaultAuth, v.Auth))
	}
	if takes != nil {
		for _, n := range []string{EnvVaultRole, EnvVaultRoleIDFile, EnvVaultSecretIDFile, EnvVaultTokenFile} {
			if get(n) != "" && !slices.Contains(takes, n) {
				l.fail(n, fmt.Errorf("%w %s", ErrVaultNotTaken, v.Auth))
			}
		}
		for _, n := range requires {
			if get(n) == "" {
				l.fail(n, fmt.Errorf("%w by %s=%s", ErrRequired, EnvVaultAuth, v.Auth))
			}
		}
	}
	if v.AuthPath == "" {
		v.AuthPath = v.Auth
	} else {
		for _, seg := range strings.Split(v.AuthPath, "/") {
			if seg == "" || seg == "." || seg == ".." {
				l.fail(EnvVaultAuthPath, fmt.Errorf("%w: %q", ErrVaultAuthPath, get(EnvVaultAuthPath)))
				break
			}
		}
	}
	if v.CAFile != "" {
		pem, err := os.ReadFile(v.CAFile)
		switch {
		case err != nil:
			l.fail(EnvVaultCAFile, err)
		default:
			pool := x509.NewCertPool()
			if !pool.AppendCertsFromPEM(pem) {
				l.fail(EnvVaultCAFile, fmt.Errorf("%s %w", v.CAFile, ErrVaultCA))
			}
			v.Roots = pool
		}
	}
	return v
}
