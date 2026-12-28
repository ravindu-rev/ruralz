// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package vault

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
)

// refused is one call of fail.
type refused struct {
	setting string
	err     error
}

// parse runs ParseSettings over env and returns what it reported too.
func parse(env map[string]string) (*Settings, []refused) {
	var bad []refused
	s := ParseSettings(func(name string) string { return env[name] }, func(setting string, err error) {
		bad = append(bad, refused{setting, err})
	})
	return s, bad
}

// TestParseSettings: the settings of each method, whose mount is the
// method's name unless it is set, and none without an address.
func TestParseSettings(t *testing.T) {
	dir := t.TempDir()
	file := func(name string) string { return filepath.Join(dir, name) }
	for _, tc := range []struct {
		name string
		env  map[string]string
		want *Settings
	}{
		{"no setting", nil, nil},
		{
			"kubernetes",
			map[string]string{EnvAddr: "https://vault.example:8200", EnvAllowedPrefixes: " /secret/data/edge/ , database/creds", EnvAuth: "kubernetes", EnvRole: "edge"},
			&Settings{
				Addr: "https://vault.example:8200", AllowedPrefixes: []string{"secret/data/edge", "database/creds"},
				Auth: "kubernetes", AuthPath: "kubernetes", Role: "edge",
			},
		},
		{
			"approle at a mount",
			map[string]string{
				EnvAddr: "https://vault.example", EnvAllowedPrefixes: "kv", EnvAuth: "approle", EnvAuthPath: "/edge/approle/",
				EnvRoleIDFile: file("role"), EnvSecretIDFile: file("secret"),
			},
			&Settings{
				Addr: "https://vault.example", AllowedPrefixes: []string{"kv"}, Auth: "approle", AuthPath: "edge/approle",
				RoleIDFile: file("role"), SecretIDFile: file("secret"),
			},
		},
		{
			"token",
			map[string]string{EnvAddr: "https://vault.example", EnvAllowedPrefixes: "ns1/kv", EnvAuth: "token", EnvTokenFile: file("token")},
			&Settings{Addr: "https://vault.example", AllowedPrefixes: []string{"ns1/kv"}, Auth: "token", AuthPath: "token", TokenFile: file("token")},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, bad := parse(tc.env)
			if len(bad) > 0 || !reflect.DeepEqual(got, tc.want) {
				t.Errorf("ParseSettings = %+v, refusing %v; want %+v", got, bad, tc.want)
			}
		})
	}
}

// TestParseSettingsRoots: the CA bundle is read with the settings.
func TestParseSettingsRoots(t *testing.T) {
	ca, err := pki.NewCA(pki.CAOptions{})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	bundle, text := filepath.Join(dir, "ca.pem"), filepath.Join(dir, "text.pem")
	for path, b := range map[string][]byte{bundle: ca.CertPEM, text: []byte("no certificate")} {
		if err := os.WriteFile(path, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	env := map[string]string{EnvAddr: "https://vault.example", EnvAllowedPrefixes: "kv", EnvAuth: "kubernetes", EnvRole: "edge"}
	env[EnvCAFile] = bundle
	if s, bad := parse(env); len(bad) > 0 || s == nil || !s.Roots.Equal(ca.Pool()) {
		t.Errorf("with a CA bundle: %+v, refusing %v; want the bundle's roots", s, bad)
	}
	for path, want := range map[string]error{text: ErrCA, filepath.Join(dir, "none.pem"): os.ErrNotExist} {
		env[EnvCAFile] = path
		if _, bad := parse(env); len(bad) != 1 || bad[0].setting != EnvCAFile || !errors.Is(bad[0].err, want) {
			t.Errorf("with the CA bundle %s: refusing %v; want %s alone, with %v", path, bad, EnvCAFile, want)
		}
	}
}

// TestParseSettingsRefusals: every setting that cannot be used is reported,
// not only the first, each under its own name.
func TestParseSettingsRefusals(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	for _, tc := range []struct {
		name string
		env  map[string]string
		want []refused
	}{
		{
			"settings without the address",
			map[string]string{EnvAllowedPrefixes: "kv", EnvRole: "edge"},
			[]refused{{EnvAllowedPrefixes, ErrUnset}, {EnvRole, ErrUnset}},
		},
		{
			"the address alone",
			map[string]string{EnvAddr: "https://vault.example"},
			[]refused{{EnvAllowedPrefixes, ErrRequired}, {EnvAuth, ErrRequired}},
		},
		{
			"a method without its setting, with that of another",
			map[string]string{EnvAddr: "http://vault.example", EnvAllowedPrefixes: "kv,sys", EnvAuth: "token", EnvRole: "edge"},
			[]refused{{EnvAddr, ErrAddr}, {EnvAllowedPrefixes, ErrPrefix}, {EnvRole, ErrNotTaken}, {EnvTokenFile, ErrRequired}},
		},
		{
			"an unknown method at no mount",
			map[string]string{EnvAddr: "https://vault.example", EnvAllowedPrefixes: "kv", EnvAuth: "userpass", EnvAuthPath: "a//b"},
			[]refused{{EnvAuth, ErrAuth}, {EnvAuthPath, ErrAuthPath}},
		},
		{
			"a relative path",
			map[string]string{EnvAddr: "https://vault.example", EnvAllowedPrefixes: "kv", EnvAuth: "approle", EnvRoleIDFile: file, EnvSecretIDFile: "secret"},
			[]refused{{EnvSecretIDFile, ErrNotAbsolute}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, bad := parse(tc.env)
			ok := len(bad) == len(tc.want)
			for i := 0; ok && i < len(bad); i++ {
				ok = bad[i].setting == tc.want[i].setting && errors.Is(bad[i].err, tc.want[i].err)
			}
			if !ok {
				t.Errorf("ParseSettings refuses %v, want %v", bad, tc.want)
			}
		})
	}
}
