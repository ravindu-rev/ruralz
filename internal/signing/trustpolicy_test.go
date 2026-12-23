// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package signing

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/signing/signingtest"
)

// trustFiles returns a readFile over files, keyed by the names a trust
// policy file uses: the public-good trusted root and two keys.
func trustFiles(t *testing.T) map[string][]byte {
	t.Helper()
	return map[string][]byte{
		"root.json":   cosignFixture(t, "trusted_root.json"),
		"plugins.pem": signingtest.NewKey(t).PublicKeyPEM(t),
		"revs.pem":    signingtest.NewKey(t).PublicKeyPEM(t),
		"bad.pem":     []byte("not a key\n"),
		"bad.json":    []byte(`{"mediaType": 7}`),
	}
}

// reader returns a readFile over files.
func reader(files map[string][]byte) func(string) ([]byte, error) {
	return func(name string) ([]byte, error) {
		b, ok := files[name]
		if !ok {
			return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
		}
		return b, nil
	}
}

func TestParseTrustPolicyFile(t *testing.T) {
	const full = `environment: prod
trustedRoot: root.json
revisions:
  keys: [revs.pem]
  identities:
    - issuer: https://token.actions.githubusercontent.com
      subject: https://github.com/acme/config/.github/workflows/push.yml@refs/heads/main
plugins:
  mode: warn
  keys:
    - plugins.pem
  identities:
    - issuerPattern: https://token\.actions\.githubusercontent\.com
      subjectPattern: https://github\.com/acme/.+
`
	const fullJSON = `{"environment": "prod", "trustedRoot": "root.json",
 "revisions": {"keys": ["revs.pem"], "identities": [{"issuer": "https://token.actions.githubusercontent.com", "subject": "https://github.com/acme/config/.github/workflows/push.yml@refs/heads/main"}]},
 "plugins": {"mode": "warn", "keys": ["plugins.pem"], "identities": [{"issuerPattern": "https://token\\.actions\\.githubusercontent\\.com", "subjectPattern": "https://github\\.com/acme/.+"}]}}`
	files := trustFiles(t)
	tests := []struct {
		name string
		file string // the file name, which picks the format
		data string
		want string // "" parses; else a substring of the error
		// check runs on a file that parses.
		check func(t *testing.T, p *TrustPolicyFile)
	}{
		{
			name: "every member", file: "trust.yaml", data: full,
			check: func(t *testing.T, p *TrustPolicyFile) {
				if p.Environment != "prod" {
					t.Errorf("Environment = %q", p.Environment)
				}
				if r := p.Revisions; r.Mode != ModeEnforce || len(r.Identities) != 1 || len(r.Keys) != 1 || r.Root == nil {
					t.Errorf("Revisions = mode %v, %d identities, %d keys, root %v", r.Mode, len(r.Identities), len(r.Keys), r.Root != nil)
				}
				if p := p.Plugins; p.Mode != ModeWarn || len(p.Identities) != 1 || p.Identities[0].SubjectPattern == "" || len(p.Keys) != 1 || p.Root == nil {
					t.Errorf("Plugins = mode %v, %d identities, %d keys, root %v", p.Mode, len(p.Identities), len(p.Keys), p.Root != nil)
				}
			},
		},
		{
			name: "the same as JSON", file: "trust.json", data: fullJSON,
			check: func(t *testing.T, p *TrustPolicyFile) {
				if p.Environment != "prod" || len(p.Revisions.Keys) != 1 || p.Plugins.Mode != ModeWarn {
					t.Errorf("TrustPolicyFile = %+v", p)
				}
			},
		},
		{
			name: "an empty mapping enforces and trusts nothing", file: "trust.yaml", data: "{}\n",
			check: func(t *testing.T, p *TrustPolicyFile) {
				if p.Environment != "" || p.Revisions.Mode != ModeEnforce || !p.Revisions.Empty() || p.Plugins.Mode != ModeEnforce || !p.Plugins.Empty() {
					t.Errorf("TrustPolicyFile = %+v", p)
				}
			},
		},
		{
			name: "off for both", file: "trust.yaml", data: "revisions: {mode: off}\nplugins: {mode: off}\n",
			check: func(t *testing.T, p *TrustPolicyFile) {
				if p.Revisions.Mode != ModeOff || p.Plugins.Mode != ModeOff {
					t.Errorf("modes %v, %v", p.Revisions.Mode, p.Plugins.Mode)
				}
			},
		},
		{
			name: "keys without a trusted root", file: "trust.yaml", data: "revisions: {keys: [revs.pem]}\n",
			check: func(t *testing.T, p *TrustPolicyFile) {
				if len(p.Revisions.Keys) != 1 || p.Revisions.Root != nil {
					t.Errorf("Revisions = %+v", p.Revisions)
				}
			},
		},
		{name: "an unknown key", file: "trust.yaml", data: "environment: prod\nregistry: x\n", want: `unknown field "registry"`},
		{name: "an unknown policy key", file: "trust.yaml", data: "plugins: {mode: warn, trust: all}\n", want: `unknown field "trust"`},
		{name: "a key path that is not a list", file: "trust.yaml", data: "plugins: {keys: plugins.pem}\n", want: "cannot unmarshal"},
		{name: "warn for revisions", file: "trust.yaml", data: "revisions: {mode: warn}\n", want: "revisions.mode warn is a mode of plugins only"},
		{name: "an unknown mode", file: "trust.yaml", data: "plugins: {mode: audit}\n", want: `plugins.mode "audit": want enforce, warn or off`},
		{name: "an unknown revisions mode", file: "trust.yaml", data: "revisions: {mode: audit}\n", want: `revisions.mode "audit": want enforce or off`},
		{
			name: "keyless identities without a trusted root", file: "trust.yaml",
			data: "plugins:\n  identities: [{issuer: https://issuer.example, subject: dev@example.com}]\n",
			want: "keyless identities need trustedRoot",
		},
		{
			name: "an issuer and an issuer pattern", file: "trust.yaml",
			data: "trustedRoot: root.json\nrevisions:\n  identities: [{issuer: https://a.example, issuerPattern: https://.+, subject: s}]\n",
			want: "want exactly one of an issuer and an issuer pattern",
		},
		{
			name: "an identity without a subject", file: "trust.yaml",
			data: "trustedRoot: root.json\nrevisions:\n  identities: [{issuer: https://a.example}]\n",
			want: "want exactly one of a subject and a subject pattern",
		},
		{
			name: "a pattern that does not compile", file: "trust.yaml",
			data: "trustedRoot: root.json\nplugins:\n  identities: [{issuer: https://a.example, subjectPattern: \"(\"}]\n",
			want: "subject pattern",
		},
		{name: "an Environment in upper case", file: "trust.yaml", data: "environment: Prod\n", want: `environment "Prod" is not an Environment name`},
		{name: "an Environment starting with a hyphen", file: "trust.yaml", data: "environment: -prod\n", want: "is not an Environment name"},
		{name: "an Environment of 64 characters", file: "trust.yaml", data: "environment: " + strings.Repeat("a", 64) + "\n", want: "is not an Environment name"},
		{name: "a missing key file", file: "trust.yaml", data: "plugins: {keys: [gone.pem]}\n", want: "plugins.keys[0]: open gone.pem"},
		{name: "a key that does not decode", file: "trust.yaml", data: "plugins: {keys: [bad.pem]}\n", want: "plugins.keys[0] bad.pem: signing: invalid public key"},
		{name: "an empty key path", file: "trust.yaml", data: "revisions: {keys: [\"\"]}\n", want: "revisions.keys[0] is empty"},
		{name: "a trusted root that does not decode", file: "trust.yaml", data: "trustedRoot: bad.json\n", want: "trustedRoot bad.json: signing: invalid Sigstore trusted root"},
		{name: "a missing trusted root", file: "trust.yaml", data: "trustedRoot: gone.json\n", want: "trustedRoot: open gone.json"},
		{name: "two documents", file: "trust.yaml", data: "environment: a\n---\nenvironment: b\n", want: "want one mapping, found 2 documents"},
		{name: "an empty file", file: "trust.yaml", data: "", want: "want one mapping, found 0 documents"},
		{name: "a YAML anchor", file: "trust.yaml", data: "revisions: &r {mode: off}\nplugins: *r\n", want: "RZ-CFG-"},
		{name: "a JSON file that is YAML", file: "trust.json", data: "environment: prod\n", want: "RZ-CFG-"},
		{name: "a list at the top", file: "trust.yaml", data: "- environment: prod\n", want: "RZ-CFG-"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, err := ParseTrustPolicyFile(t.Context(), []byte(tt.data), tt.file, reader(files))
			if tt.want != "" {
				if err == nil {
					t.Fatalf("ParseTrustPolicyFile = %+v, want an error containing %q", p, tt.want)
				}
				if !errors.Is(err, ErrTrustPolicyFile) || !strings.Contains(err.Error(), tt.want) {
					t.Fatalf("ParseTrustPolicyFile = %v, want ErrTrustPolicyFile containing %q", err, tt.want)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseTrustPolicyFile = %v", err)
			}
			tt.check(t, p)
		})
	}
}

// TestLoadTrustPolicyFile covers the file on disk: relative paths resolve
// against its directory, absolute ones as they are, and a file that
// cannot be read is ErrTrustPolicyFile.
func TestLoadTrustPolicyFile(t *testing.T) {
	dir := t.TempDir()
	keys := filepath.Join(dir, "keys")
	if err := os.MkdirAll(keys, 0o700); err != nil {
		t.Fatal(err)
	}
	write := func(name string, b []byte) string {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	root := write("root.json", cosignFixture(t, "trusted_root.json"))
	write(filepath.Join("keys", "plugins.pem"), signingtest.NewKey(t).PublicKeyPEM(t))
	policy := write("trust.yaml", []byte("environment: staging\n"+
		"trustedRoot: '"+root+"'\n"+
		"plugins:\n  keys: [keys/plugins.pem]\n"+
		"  identities: [{issuer: https://token.actions.githubusercontent.com, subject: https://github.com/acme/p/.github/workflows/push.yml@refs/heads/main}]\n"))
	p, err := LoadTrustPolicyFile(t.Context(), policy)
	if err != nil {
		t.Fatalf("LoadTrustPolicyFile = %v", err)
	}
	if p.Environment != "staging" || len(p.Plugins.Keys) != 1 || p.Plugins.Root == nil {
		t.Errorf("TrustPolicyFile = %+v", p)
	}
	if _, err := LoadTrustPolicyFile(t.Context(), filepath.Join(dir, "gone.yaml")); !errors.Is(err, ErrTrustPolicyFile) {
		t.Errorf("a missing file: %v, want ErrTrustPolicyFile", err)
	}
	// A relative key path never resolves against the working directory.
	t.Chdir(keys)
	other := write("other.yaml", []byte("plugins: {keys: [plugins.pem]}\n"))
	if _, err := LoadTrustPolicyFile(t.Context(), other); err == nil {
		t.Error("a key path relative to the working directory loaded, want it resolved against the file's directory")
	}
}

// TestParsePluginTrustPolicy covers the Control-mode Plugin trust policy
// an anchor set carries: the plugins members of the trust policy file with
// the keys as PEM text and the Sigstore trusted root inline, every mode, a
// missing policy that enforces and trusts nothing, and each form a Node
// cannot use.
func TestParsePluginTrustPolicy(t *testing.T) {
	key := signingtest.NewKey(t)
	pem, err := json.Marshal(string(key.PublicKeyPEM(t)))
	if err != nil {
		t.Fatal(err)
	}
	const identity = `{"issuer":"https://token.actions.githubusercontent.com","subjectPattern":"https://github.com/acme/.+"}`
	root := string(cosignFixture(t, "trusted_root.json"))
	for _, tt := range []struct {
		name, data string
		mode       Mode
		ids, keys  int
		root       bool
		want       string // "" parses; else a substring of the error
	}{
		{name: "none", data: ""},
		{name: "an empty object", data: "{}"},
		{name: "every member", data: `{"mode":"enforce","identities":[` + identity + `],"keys":[` + string(pem) + `],"trustedRoot":` + root + `}`, ids: 1, keys: 1, root: true},
		{name: "keys alone", data: `{"keys":[` + string(pem) + `]}`, keys: 1},
		{name: "warn", data: `{"mode":"warn","keys":[` + string(pem) + `]}`, mode: ModeWarn, keys: 1},
		{name: "off", data: ` {"mode":"off"} `, mode: ModeOff},
		{name: "not an object", data: `["enforce"]`, want: "not a JSON object"},
		{name: "null", data: `null`, want: "not a JSON object"},
		{name: "not JSON", data: `{"mode":`, want: "pluginTrustPolicy"},
		{name: "a duplicate member", data: `{"mode":"enforce","mode":"off"}`, want: "duplicate"},
		{name: "a member of a later release", data: `{"mode":"enforce","deny":[]}`, want: `unknown field "deny"`},
		{name: "an unknown mode", data: `{"mode":"audit"}`, want: `pluginTrustPolicy.mode "audit": want enforce, warn or off`},
		{name: "a key as a path", data: `{"keys":["plugins.pem"]}`, want: "pluginTrustPolicy.keys[0]: signing: invalid public key"},
		{name: "an empty key", data: `{"keys":[""]}`, want: "pluginTrustPolicy.keys[0] is empty"},
		{name: "identities without a trusted root", data: `{"identities":[` + identity + `]}`, want: "keyless identities need trustedRoot"},
		{name: "a trusted root as a path", data: `{"trustedRoot":"root.json"}`, want: "trustedRoot: signing: invalid Sigstore trusted root"},
		{name: "a trusted root that does not decode", data: `{"trustedRoot":{"mediaType":"x"}}`, want: "trustedRoot: signing: invalid Sigstore trusted root"},
		{name: "an identity without an issuer", data: `{"identities":[{"subject":"s"}],"trustedRoot":` + root + `}`, want: "want exactly one of an issuer and an issuer pattern"},
		{name: "an identity without a subject", data: `{"identities":[{"issuer":"https://issuer.example"}],"trustedRoot":` + root + `}`, want: "subject"},
		{name: "data after the object", data: `{} {}`, want: "pluginTrustPolicy"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p, err := ParsePluginTrustPolicy([]byte(tt.data))
			if tt.want != "" {
				if !errors.Is(err, ErrPolicy) || !strings.Contains(err.Error(), tt.want) {
					t.Fatalf("ParsePluginTrustPolicy = %+v, %v; want ErrPolicy containing %q", p, err, tt.want)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParsePluginTrustPolicy = %v", err)
			}
			if p.Mode != tt.mode || len(p.Identities) != tt.ids || len(p.Keys) != tt.keys || (p.Root != nil) != tt.root {
				t.Errorf("ParsePluginTrustPolicy = mode %v, %d identities, %d keys, root %v; want %v, %d, %d, %v",
					p.Mode, len(p.Identities), len(p.Keys), p.Root != nil, tt.mode, tt.ids, tt.keys, tt.root)
			}
			if _, err := NewSigstoreVerifier(p); err != nil {
				t.Errorf("NewSigstoreVerifier = %v", err)
			}
		})
	}
}

// TestWarnPlugins covers ruralz dev run's trust policy: without a file,
// only plugins in mode warn; with one, its environment, trustedRoot,
// identities and Revision policy kept, the plugins mode set to warn, and
// every relative path absolute, so the copy loads from another directory;
// a file a Node would refuse to decode is refused.
func TestWarnPlugins(t *testing.T) {
	ctx := t.Context()
	data, err := WarnPlugins(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	p, err := ParseTrustPolicyFile(ctx, data, "trust.json", func(string) ([]byte, error) { return nil, errors.New("none") })
	if err != nil || p.Plugins.Mode != ModeWarn || p.Revisions.Mode != ModeEnforce {
		t.Fatalf("WarnPlugins(\"\") = %s: %+v, %v", data, p, err)
	}
	dir := t.TempDir()
	write := func(name string, b []byte) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, b, 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	write("root.json", cosignFixture(t, "trusted_root.json"))
	write("plugins.pem", signingtest.NewKey(t).PublicKeyPEM(t))
	write("revs.pem", signingtest.NewKey(t).PublicKeyPEM(t))
	src := write("trust.yaml", []byte("environment: staging\ntrustedRoot: root.json\n"+
		"revisions: {mode: enforce, keys: [revs.pem]}\n"+
		"plugins:\n  mode: enforce\n  keys: [plugins.pem]\n"+
		"  identities: [{issuer: https://token.actions.githubusercontent.com, subject: https://github.com/acme/p/.github/workflows/push.yml@refs/heads/main}]\n"))
	data, err = WarnPlugins(ctx, src)
	if err != nil {
		t.Fatal(err)
	}
	elsewhere := filepath.Join(t.TempDir(), "trust-policy.json")
	if err := os.WriteFile(elsewhere, data, 0o600); err != nil {
		t.Fatal(err)
	}
	p, err = LoadTrustPolicyFile(ctx, elsewhere)
	if err != nil {
		t.Fatalf("the copy does not load from another directory: %v\n%s", err, data)
	}
	if p.Environment != "staging" || p.Plugins.Mode != ModeWarn || len(p.Plugins.Keys) != 1 || len(p.Plugins.Identities) != 1 ||
		p.Plugins.Root == nil || p.Revisions.Mode != ModeEnforce || len(p.Revisions.Keys) != 1 {
		t.Errorf("the copy = %+v", p)
	}
	if _, err := WarnPlugins(ctx, write("bad.yaml", []byte("plugins: {mode: enforce, extra: 1}\n"))); !errors.Is(err, ErrTrustPolicyFile) {
		t.Errorf("an unknown key: %v, want ErrTrustPolicyFile", err)
	}
	if _, err := WarnPlugins(ctx, filepath.Join(dir, "gone.yaml")); !errors.Is(err, ErrTrustPolicyFile) {
		t.Errorf("a missing file: %v, want ErrTrustPolicyFile", err)
	}
}
