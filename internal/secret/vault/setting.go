// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package vault

import (
	"crypto/x509"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// The settings of the client
// (docs/architecture/08-security-and-identity.md "Secrets"): ruralzd reads
// them at start, and ruralz ai calibrate once a reference it resolves names
// the provider vault.
const (
	// EnvAddr is Vault's address: an https URL.
	EnvAddr = "RURALZ_VAULT_ADDR"
	// EnvAllowedPrefixes are the Vault API path prefixes a vault reference
	// may read: comma-separated, segment-aligned, required with
	// RURALZ_VAULT_ADDR.
	EnvAllowedPrefixes = "RURALZ_VAULT_ALLOWED_PREFIXES"
	// EnvCAFile is an optional CA bundle verifying Vault: an absolute path,
	// read with the settings.
	EnvCAFile = "RURALZ_VAULT_CA_FILE"
	// EnvAuth is the authentication method: kubernetes, approle or token.
	EnvAuth = "RURALZ_VAULT_AUTH"
	// EnvAuthPath is the method's mount, by default the method's name.
	EnvAuthPath = "RURALZ_VAULT_AUTH_PATH"
	// EnvRole is the role the kubernetes method logs in to.
	EnvRole = "RURALZ_VAULT_ROLE"
	// EnvRoleIDFile and EnvSecretIDFile hold the approle method's role ID
	// and secret ID: absolute paths.
	EnvRoleIDFile   = "RURALZ_VAULT_ROLE_ID_FILE"
	EnvSecretIDFile = "RURALZ_VAULT_SECRET_ID_FILE" //nolint:gosec // G101: a setting name, not a credential.
	// EnvTokenFile is the token file a Vault Agent sink writes (the token
	// method): an absolute path.
	EnvTokenFile = "RURALZ_VAULT_TOKEN_FILE" //nolint:gosec // G101: a setting name, not a credential.
)

// Setting errors.
var (
	// ErrAddr is a RURALZ_VAULT_ADDR that is not an https URL with a host.
	ErrAddr = errors.New("must be an https URL with a host and no query")
	// ErrAuth is a RURALZ_VAULT_AUTH that names no method.
	ErrAuth = errors.New("must be kubernetes, approle or token")
	// ErrUnset is a RURALZ_VAULT_* setting without RURALZ_VAULT_ADDR.
	ErrUnset = errors.New("is set but " + EnvAddr + " is not")
	// ErrNotTaken is a setting the chosen method does not take.
	ErrNotTaken = errors.New("is not taken by the chosen " + EnvAuth + " method")
	// ErrAuthPath is a mount with an empty, . or .. segment.
	ErrAuthPath = errors.New("must be a mount path without empty, . or .. segments")
	// ErrCA is a CA bundle holding no PEM certificate.
	ErrCA = errors.New("holds no PEM certificate")
	// ErrPrefix is an allowed prefix that is empty, has an empty, . or ..
	// segment, or names one of Vault's own mounts.
	ErrPrefix = errors.New("each prefix must be a Vault path without empty, ., .., auth, sys, identity or cubbyhole segments")
	// ErrRequired reports an unset required setting.
	ErrRequired = errors.New("required setting is not set")
	// ErrNotAbsolute reports a path setting that must be absolute.
	ErrNotAbsolute = errors.New("not an absolute path")
)

// Settings are the RURALZ_VAULT_* settings of a process.
type Settings struct {
	// Addr is RURALZ_VAULT_ADDR.
	Addr string
	// AllowedPrefixes are RURALZ_VAULT_ALLOWED_PREFIXES's entries, trimmed
	// of spaces and slashes.
	AllowedPrefixes []string
	// CAFile is RURALZ_VAULT_CA_FILE and Roots its certificates, read with
	// the settings; nil without the setting: the system roots.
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

// ParseSettings reads the RURALZ_VAULT_* settings through get, which returns
// "" for an unset one: nil without RURALZ_VAULT_ADDR, when every other one
// must be unset too. With it, RURALZ_VAULT_AUTH is required, each method
// requires its own settings and refuses the others', files are absolute
// paths and the CA bundle is read now. fail is told of every setting that
// cannot be used, and the settings then serve no Client.
func ParseSettings(get func(string) string, fail func(setting string, err error)) *Settings {
	names := []string{EnvAllowedPrefixes, EnvCAFile, EnvAuth, EnvAuthPath, EnvRole, EnvRoleIDFile, EnvSecretIDFile, EnvTokenFile}
	addr := get(EnvAddr)
	if addr == "" {
		for _, n := range names {
			if get(n) != "" {
				fail(n, ErrUnset)
			}
		}
		return nil
	}
	absolute := func(setting string) string {
		v := get(setting)
		switch {
		case v == "":
			return ""
		case !filepath.IsAbs(v):
			fail(setting, fmt.Errorf("%w: %q", ErrNotAbsolute, v))
			return ""
		default:
			return filepath.Clean(v)
		}
	}
	v := &Settings{
		Addr:         addr,
		Auth:         get(EnvAuth),
		AuthPath:     strings.Trim(get(EnvAuthPath), "/"),
		Role:         get(EnvRole),
		CAFile:       absolute(EnvCAFile),
		RoleIDFile:   absolute(EnvRoleIDFile),
		SecretIDFile: absolute(EnvSecretIDFile),
		TokenFile:    absolute(EnvTokenFile),
	}
	if u, err := url.Parse(addr); err != nil || u.Scheme != "https" || u.Host == "" || u.RawQuery != "" || u.Fragment != "" {
		fail(EnvAddr, fmt.Errorf("%w: %q", ErrAddr, addr))
	}
	if raw := get(EnvAllowedPrefixes); raw == "" {
		fail(EnvAllowedPrefixes, fmt.Errorf("%w with %s", ErrRequired, EnvAddr))
	} else {
		for _, p := range strings.Split(raw, ",") {
			p = strings.Trim(strings.TrimSpace(p), "/")
			if _, err := CheckPrefix(p); err != nil {
				fail(EnvAllowedPrefixes, fmt.Errorf("%w: %q", ErrPrefix, p))
				continue
			}
			v.AllowedPrefixes = append(v.AllowedPrefixes, p)
		}
	}
	var takes, requires []string
	switch Method(v.Auth) {
	case MethodKubernetes:
		takes, requires = []string{EnvRole}, []string{EnvRole}
	case MethodAppRole:
		takes = []string{EnvRoleIDFile, EnvSecretIDFile}
		requires = takes
	case MethodToken:
		takes, requires = []string{EnvTokenFile}, []string{EnvTokenFile}
	case "":
		fail(EnvAuth, fmt.Errorf("%w with %s", ErrRequired, EnvAddr))
	default:
		fail(EnvAuth, fmt.Errorf("%w: %q", ErrAuth, v.Auth))
	}
	if takes != nil {
		for _, n := range []string{EnvRole, EnvRoleIDFile, EnvSecretIDFile, EnvTokenFile} {
			if get(n) != "" && !slices.Contains(takes, n) {
				fail(n, fmt.Errorf("%w %s", ErrNotTaken, v.Auth))
			}
		}
		for _, n := range requires {
			if get(n) == "" {
				fail(n, fmt.Errorf("%w by %s=%s", ErrRequired, EnvAuth, v.Auth))
			}
		}
	}
	if v.AuthPath == "" {
		v.AuthPath = v.Auth
	} else {
		for _, seg := range strings.Split(v.AuthPath, "/") {
			if seg == "" || seg == "." || seg == ".." {
				fail(EnvAuthPath, fmt.Errorf("%w: %q", ErrAuthPath, get(EnvAuthPath)))
				break
			}
		}
	}
	if v.CAFile != "" {
		pem, err := os.ReadFile(v.CAFile)
		switch {
		case err != nil:
			fail(EnvCAFile, err)
		default:
			pool := x509.NewCertPool()
			if !pool.AppendCertsFromPEM(pem) {
				fail(EnvCAFile, fmt.Errorf("%s %w", v.CAFile, ErrCA))
			}
			v.Roots = pool
		}
	}
	return v
}
