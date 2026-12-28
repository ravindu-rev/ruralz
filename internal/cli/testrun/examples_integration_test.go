// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration && unix

package testrun

import (
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockai"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// examplesDir is the repository's examples/ directory.
const examplesDir = "../../../examples"

// copied copies the example files below name into dir, each with the values
// replace of the place it runs in, and returns their path there.
func copied(t *testing.T, dir, name string, replace ...string) string {
	t.Helper()
	fsys, r := os.DirFS(examplesDir), strings.NewReplacer(replace...)
	err := fs.WalkDir(fsys, name, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := fs.ReadFile(fsys, p)
		write(t, dir, p, r.Replace(string(b)))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dir, filepath.FromSlash(name))
}

// TestModelComparisonCases checks that the cases beside the example Bundle that
// compares two models pass against it, run as
// docs/architecture/06-ai-llm-gateway.md "Model comparison example Bundle" has an
// operator run them. The two providers are mocks, and the key of the Consumer is
// one of the test.
func TestModelComparisonCases(t *testing.T) {
	builtRuralzd.NeedServed(t, milestone.Item{Milestone: 3, Track: milestone.AI})
	ca, err := pki.NewCA(pki.CAOptions{})
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := ca.Server("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	trusted, err := leaf.ServerTLS(nil)
	if err != nil {
		t.Fatal(err)
	}
	const key = "key-of-the-catalog-team"
	sum := sha256.Sum256([]byte(key))
	dir := t.TempDir()
	replace := []string{"afe06ee20db446f959d8bf6aae00618fa23f9b5500aa7134b8785d570b23b0fd", hex.EncodeToString(sum[:])}
	environ := []string{"SSL_CERT_FILE=" + write(t, dir, "ca.pem", string(ca.CertPEM))}
	var mocks []*mockai.Server
	for _, p := range []struct {
		dialect     v1alpha1.AIDialect
		url, secret string
	}{
		{v1alpha1.AIDialectOpenAI, "https://api.openai.com", "RURALZ_SECRET_OPENAI_KEY"},
		{v1alpha1.AIDialectAnthropic, "https://api.anthropic.com", "RURALZ_SECRET_ANTHROPIC_KEY"},
	} {
		credential := "key-of-" + string(p.dialect)
		mock, err := mockai.Start(t.Context(), mockai.Config{Dialect: p.dialect, TLS: trusted, Credentials: mockai.Credentials{APIKey: credential}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = mock.Close() })
		mocks = append(mocks, mock)
		replace, environ = append(replace, p.url, mock.URL()), append(environ, p.secret+"="+credential)
	}
	bundle, cases := copied(t, dir, "model-comparison-bundle", replace...), copied(t, dir, "tests/model-comparison.yaml")
	write(t, dir, "tests/catalog-team.key", key)
	code, stdout, stderr := runCases(t, environ, bundle, cases)
	if code != command.ExitOK || !strings.Contains(stdout, "3/3 cases passed\n") {
		t.Fatalf("exit %d, want 0 with every case passed\n--- stdout ---\n%s\n--- stderr ---\n%s", code, stdout, stderr)
	}
	for _, m := range mocks {
		if calls := m.Calls(); len(calls) != 1 || calls[0].Problem != "" {
			t.Errorf("a provider has got %+v, want the one question that has its answer", calls)
		}
	}
}
