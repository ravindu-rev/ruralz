// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package signer

import (
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/control/config"
	"github.com/ravindu-rev/ruralz/internal/errcode"
)

// TestOpen: local opens nothing, an unknown driver is refused, and an
// external signer that cannot open is RZ-CP-014.
func TestOpen(t *testing.T) {
	for _, driver := range []string{"", config.SignerLocal} {
		if s, err := Open(t.Context(), config.Signer{Driver: driver}); s != nil || err != nil {
			t.Errorf("Open(%q) = %v, %v; want nothing", driver, s, err)
		}
	}
	if _, err := Open(t.Context(), config.Signer{Driver: "hsm"}); err == nil || !strings.Contains(err.Error(), "azure-key-vault") {
		t.Errorf("Open of an unknown driver = %v", err)
	}
	_, err := Open(t.Context(), config.Signer{Driver: config.SignerVaultTransit, VaultTransit: config.VaultTransit{Address: "https://vault.invalid"}})
	if code, _ := errcode.CodeOf(err); code != codeKeyUnavailable {
		t.Errorf("Open of a misconfigured Vault signer = %v, want RZ-CP-014", err)
	}
}
