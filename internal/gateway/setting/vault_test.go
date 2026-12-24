// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package setting

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// caPEM returns a self-signed CA certificate in PEM.
func caPEM(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), IsCA: true, BasicConstraintsValid: true,
		NotBefore: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), NotAfter: time.Date(2036, 1, 1, 0, 0, 0, 0, time.UTC),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

// TestLoadVault covers each method's valid settings: its own settings,
// the mount defaulting to the method's name, and the CA bundle read.
func TestLoadVault(t *testing.T) {
	f := newFixture(t)
	dir := filepath.Join(f.base, "vault")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	ca := filepath.Join(dir, "ca.pem")
	writeFile(t, ca, caPEM(t), 0o600)
	roleID, secretID, tokenFile := filepath.Join(dir, "role-id"), filepath.Join(dir, "secret-id"), filepath.Join(dir, "token")
	for _, tc := range []struct {
		name string
		env  env
		want VaultSettings
	}{
		{
			"kubernetes", f.env().with(EnvVaultAddr, "https://vault.example:8200", EnvVaultAllowedPrefixes, " /secret/data/edge/ , database/creds", EnvVaultAuth, "kubernetes", EnvVaultRole, "ruralzd", EnvVaultCAFile, ca),
			VaultSettings{Addr: "https://vault.example:8200", AllowedPrefixes: []string{"secret/data/edge", "database/creds"}, Auth: "kubernetes", AuthPath: "kubernetes", Role: "ruralzd", CAFile: ca},
		},
		{
			"approle at a mount", f.env().with(EnvVaultAddr, "https://vault.example", EnvVaultAllowedPrefixes, "kv", EnvVaultAuth, "approle", EnvVaultAuthPath, "/edge/approle/", EnvVaultRoleIDFile, roleID, EnvVaultSecretIDFile, secretID),
			VaultSettings{Addr: "https://vault.example", AllowedPrefixes: []string{"kv"}, Auth: "approle", AuthPath: "edge/approle", RoleIDFile: roleID, SecretIDFile: secretID},
		},
		{
			"token", f.env().with(EnvVaultAddr, "https://vault.example", EnvVaultAllowedPrefixes, "ns1/kv", EnvVaultAuth, "token", EnvVaultTokenFile, tokenFile),
			VaultSettings{Addr: "https://vault.example", AllowedPrefixes: []string{"ns1/kv"}, Auth: "token", AuthPath: "token", TokenFile: tokenFile},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := loadWithin(t, nil, tc.env.lookup)
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			v := s.Vault
			if v == nil {
				t.Fatal("no Vault settings")
			}
			if (v.Roots != nil) != (tc.want.CAFile != "") {
				t.Errorf("Roots set %v, want %v", v.Roots != nil, tc.want.CAFile != "")
			}
			v.Roots = nil
			if !slices.Equal(v.AllowedPrefixes, tc.want.AllowedPrefixes) {
				t.Errorf("AllowedPrefixes = %q, want %q", v.AllowedPrefixes, tc.want.AllowedPrefixes)
			}
			got, want := *v, tc.want
			got.AllowedPrefixes, want.AllowedPrefixes = nil, nil
			if fmt.Sprintf("%+v", got) != fmt.Sprintf("%+v", want) {
				t.Errorf("Vault = %+v, want %+v", got, want)
			}
		})
	}
	s, err := loadWithin(t, nil, f.env().lookup)
	if err != nil || s.Vault != nil {
		t.Errorf("without RURALZ_VAULT_ADDR: %+v, %v; want no Vault settings", s.Vault, err)
	}
}

// TestLoadVaultRefusals covers every refused Vault setting, each naming
// its setting.
func TestLoadVaultRefusals(t *testing.T) {
	f := newFixture(t)
	dir := filepath.Join(f.base, "vault")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	notPEM := filepath.Join(dir, "not.pem")
	writeFile(t, notPEM, "not a certificate", 0o600)
	tokenFile := filepath.Join(dir, "token")
	kube := f.env().with(EnvVaultAddr, "https://vault.example", EnvVaultAllowedPrefixes, "secret/data", EnvVaultAuth, "kubernetes", EnvVaultRole, "ruralzd")
	for _, tc := range []struct {
		name    string
		env     env
		setting string
		want    error
	}{
		{"setting without the address", f.env().with(EnvVaultRole, "ruralzd"), EnvVaultRole, ErrVaultUnset},
		{"no allowed prefixes", kube.without(EnvVaultAllowedPrefixes), EnvVaultAllowedPrefixes, ErrRequired},
		{"prefix naming a system mount", kube.with(EnvVaultAllowedPrefixes, "secret/data,ns1/auth"), EnvVaultAllowedPrefixes, ErrVaultPrefix},
		{"empty prefix", kube.with(EnvVaultAllowedPrefixes, "secret/data,,kv"), EnvVaultAllowedPrefixes, ErrVaultPrefix},
		{"prefix with a dot segment", kube.with(EnvVaultAllowedPrefixes, "secret/../sys"), EnvVaultAllowedPrefixes, ErrVaultPrefix},
		{"http address", kube.with(EnvVaultAddr, "http://vault.example:8200"), EnvVaultAddr, ErrVaultAddr},
		{"address with a query", kube.with(EnvVaultAddr, "https://vault.example?x=1"), EnvVaultAddr, ErrVaultAddr},
		{"no method", kube.without(EnvVaultAuth), EnvVaultAuth, ErrRequired},
		{"unknown method", kube.with(EnvVaultAuth, "userpass"), EnvVaultAuth, ErrVaultAuth},
		{"kubernetes without a role", kube.without(EnvVaultRole), EnvVaultRole, ErrRequired},
		{"kubernetes with a token file", kube.with(EnvVaultTokenFile, tokenFile), EnvVaultTokenFile, ErrVaultNotTaken},
		{"approle without its secret ID", kube.without(EnvVaultRole).with(EnvVaultAuth, "approle", EnvVaultRoleIDFile, tokenFile), EnvVaultSecretIDFile, ErrRequired},
		{"token without its file", kube.without(EnvVaultRole).with(EnvVaultAuth, "token"), EnvVaultTokenFile, ErrRequired},
		{"relative token file", kube.without(EnvVaultRole).with(EnvVaultAuth, "token", EnvVaultTokenFile, "token"), EnvVaultTokenFile, ErrNotAbsolute},
		{"mount with a dot segment", kube.with(EnvVaultAuthPath, "auth/../k8s"), EnvVaultAuthPath, ErrVaultAuthPath},
		{"CA bundle without certificates", kube.with(EnvVaultCAFile, notPEM), EnvVaultCAFile, ErrVaultCA},
		{"CA bundle missing", kube.with(EnvVaultCAFile, filepath.Join(dir, "none.pem")), EnvVaultCAFile, os.ErrNotExist},
		{"token file inside the secret root", kube.without(EnvVaultRole).with(EnvVaultAuth, "token", EnvVaultTokenFile, filepath.Join(f.root, "vault-token")), EnvVaultTokenFile, ErrInsideSecretRoot},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadWithin(t, nil, tc.env.lookup)
			if !errors.Is(err, tc.want) {
				t.Fatalf("Load err = %v, want %v", err, tc.want)
			}
			var se *Error
			found := false
			for _, e := range unwrapAll(err) {
				if errors.As(e, &se) && se.Setting == tc.setting && errors.Is(se, tc.want) {
					found = true
				}
			}
			if !found || !strings.Contains(err.Error(), tc.setting+": ") {
				t.Errorf("error %q does not name %s", err, tc.setting)
			}
		})
	}
}

// unwrapAll returns the errors a joined error holds, or err alone.
func unwrapAll(err error) []error {
	if j, ok := err.(interface{ Unwrap() []error }); ok {
		return j.Unwrap()
	}
	return []error{err}
}

// TestProtectedVault: the files the Vault settings name are protected.
func TestProtectedVault(t *testing.T) {
	s := Settings{DataDir: "/d", Vault: &VaultSettings{CAFile: "/ca", RoleIDFile: "/r", SecretIDFile: "/s", TokenFile: "/t"}}
	want := []ProtectedPath{
		{EnvDataDir, "/d"},
		{EnvVaultCAFile, "/ca"},
		{EnvVaultRoleIDFile, "/r"},
		{EnvVaultSecretIDFile, "/s"},
		{EnvVaultTokenFile, "/t"},
	}
	if got := s.Protected(); !slices.Equal(got, want) {
		t.Errorf("Protected = %v, want %v", got, want)
	}
}
