// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package plugin

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/signing"
	"github.com/ravindu-rev/ruralz/internal/testkit/ociregistry"
	"github.com/ravindu-rev/ruralz/internal/testkit/pluginbuild"
)

// TestScaffoldsPassUnchanged: each PDK's ruralz plugin init scaffold
// builds with its real toolchain, passes ruralz plugin test unchanged
// (docs/engineering/03-testing-and-quality-strategy.md "Plugin SDK
// harness"), publishes signed with ruralz plugin push and reads back with
// ruralz plugin inspect. Until the PDKs are published, the scaffold's PDK
// dependency points at this checkout's sdk/: a replace directive for Go, a
// path beside the version for Rust. A missing toolchain skips, unless
// RURALZ_TEST_PDK_TOOLCHAINS is required.
func TestScaffoldsPassUnchanged(t *testing.T) {
	sdk, err := filepath.Abs(filepath.Join("..", "..", "..", "sdk"))
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOWORK", "off")
	for _, tc := range []struct {
		language, tool string
		point          func(t *testing.T, dir string)
	}{
		{language: LanguageGo, tool: "tinygo", point: func(t *testing.T, dir string) {
			appendFile(t, filepath.Join(dir, "go.mod"), "\nreplace github.com/ravindu-rev/ruralz/sdk/go => "+filepath.ToSlash(filepath.Join(sdk, "go"))+"\n")
		}},
		{language: LanguageRust, tool: "cargo", point: func(t *testing.T, dir string) {
			path := filepath.Join(dir, "Cargo.toml")
			b, err := os.ReadFile(path) //nolint:gosec // G304: the scaffold just written.
			if err != nil {
				t.Fatal(err)
			}
			pinned := `ruralz-pdk = { version = "` + RustPDKVersion + `"`
			if !strings.Contains(string(b), pinned) {
				t.Fatalf("Cargo.toml does not pin %s:\n%s", RustPDKVersion, b)
			}
			local := `ruralz-pdk = { path = "` + filepath.ToSlash(filepath.Join(sdk, "rust")) + `", version = "` + RustPDKVersion + `"`
			if err := os.WriteFile(path, []byte(strings.Replace(string(b), pinned, local, 1)), 0o600); err != nil { //nolint:gosec // G703: the scaffold the test just wrote.
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.language, func(t *testing.T) {
			if _, err := exec.LookPath(tc.tool); err != nil {
				pluginbuild.Check(t, pluginbuild.ErrNoToolchain)
			}
			t.Chdir(t.TempDir())
			if r := execute(t, Options{}, nil, "plugin", "init", "hello", "--language", tc.language); r.code != command.ExitOK {
				t.Fatalf("init = %d %q", r.code, r.stderr)
			}
			tc.point(t, "hello")
			if r := execute(t, Options{}, nil, "plugin", "test", "hello"); r.code != command.ExitOK || !strings.HasSuffix(r.stdout, "1/1 cases passed\n") {
				t.Fatalf("the scaffold's test = %d\n%s%s", r.code, r.stdout, r.stderr)
			}
			reg := ociregistry.Start(t, ociregistry.Options{})
			o := Options{Registry: signing.RegistryOptions{RootCAs: reg.RootCAs()}}
			k := newSigningKey(t)
			ref := reg.Host() + "/acme/hello:0.1.0"
			r := execute(t, o, nil, "plugin", "push", ref, "hello", "--key", k.keyFile, "--trust-policy-file", k.trustFile)
			if r.code != command.ExitOK || !strings.HasPrefix(r.stdout, ref+"@sha256:") {
				t.Fatalf("push = %d %q %q", r.code, r.stdout, r.stderr)
			}
			r = execute(t, o, nil, "plugin", "inspect", ref, "--trust-policy-file", k.trustFile)
			if r.code != command.ExitOK || !strings.Contains(r.stdout, "phases        onRequestHeaders\n") || !strings.Contains(r.stdout, "  verified\n") {
				t.Errorf("inspect = %d\n%s%s", r.code, r.stdout, r.stderr)
			}
		})
	}
}

// appendFile appends text to the file at path.
func appendFile(t *testing.T, path, text string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0) //nolint:gosec // G304: the scaffold just written.
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if _, err := f.WriteString(text); err != nil {
		t.Fatal(err)
	}
}
