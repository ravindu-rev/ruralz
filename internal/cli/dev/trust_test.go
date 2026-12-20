// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dev

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/cli/launch"
)

// TestWarnTrustPolicy: ruralz dev run writes the child's trust policy,
// its plugins policy in mode warn, from the CLI's RURALZ_TRUST_POLICY_FILE
// or from nothing; a file that cannot be read exits 2.
func TestWarnTrustPolicy(t *testing.T) {
	ws, err := launch.NewWorkspace("ruralz-dev-test-", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ws.Remove() })
	io := func(environ ...string) command.IO {
		return command.NewIO(&bytes.Buffer{}, &bytes.Buffer{}, environ, func() time.Time { return time.Time{} }, "")
	}
	if err := writeWarnTrustPolicy(t.Context(), io(), ws); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(ws.TrustPolicyFile())
	if err != nil || !strings.Contains(string(data), `"plugins":{"mode":"warn"`) {
		t.Errorf("trust policy = %s, %v", data, err)
	}
	own := filepath.Join(t.TempDir(), "trust.yaml")
	if err := os.WriteFile(own, []byte("environment: dev\nplugins: {mode: off}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeWarnTrustPolicy(t.Context(), io(launch.EnvTrustPolicyFile+"="+own), ws); err != nil {
		t.Fatal(err)
	}
	data, err = os.ReadFile(ws.TrustPolicyFile())
	if err != nil || !strings.Contains(string(data), `"environment":"dev"`) || !strings.Contains(string(data), `"mode":"warn"`) {
		t.Errorf("trust policy from %s = %s, %v", own, data, err)
	}
	err = writeWarnTrustPolicy(t.Context(), io(launch.EnvTrustPolicyFile+"="+filepath.Join(t.TempDir(), "gone.yaml")), ws)
	var ee *command.ExitError
	if !errors.As(err, &ee) || ee.Code != command.ExitNoResult {
		t.Errorf("a missing trust policy file: %v, want exit 2", err)
	}
}
