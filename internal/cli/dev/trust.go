// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dev

import (
	"context"
	"os"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/cli/launch"
	"github.com/ravindu-rev/ruralz/internal/signing"
)

// writeWarnTrustPolicy writes the trust policy file the child reads, in
// the private directory: only ruralz dev run verifies Plugin and policy
// artifact signatures under warn (docs/reference/01-cli-and-api-surface.md
// "Plugin, AI and development verbs"), so the child gets the CLI's
// RURALZ_TRUST_POLICY_FILE with its plugins policy in mode warn, or, when
// the setting is unset or empty, a file holding only that
// (signing.WarnPlugins). A file that cannot be read or decoded exits 2.
func writeWarnTrustPolicy(ctx context.Context, sio command.IO, ws *launch.Workspace) error {
	path, _ := launch.Lookup(sio.Environ, launch.EnvTrustPolicyFile)
	data, err := signing.WarnPlugins(ctx, path)
	if err != nil {
		return command.NoResultf("%s: %w", launch.EnvTrustPolicyFile, err)
	}
	if err := os.WriteFile(ws.TrustPolicyFile(), data, 0o600); err != nil {
		return command.NoResultf("write the trust policy file: %w", err)
	}
	return nil
}
