// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package signer

import (
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/control/signer/vaulttransit"
	"github.com/ravindu-rev/ruralz/internal/errcode"
)

// TestOpen: local opens nothing, an unknown driver is refused, and an
// external signer that cannot open is RZ-CP-014.
func TestOpen(t *testing.T) {
	for _, driver := range []string{"", DriverLocal} {
		if s, err := Open(t.Context(), Config{Driver: driver}); s != nil || err != nil {
			t.Errorf("Open(%q) = %v, %v; want nothing", driver, s, err)
		}
	}
	if _, err := Open(t.Context(), Config{Driver: "hsm"}); err == nil || !strings.Contains(err.Error(), "azure-key-vault") {
		t.Errorf("Open of an unknown driver = %v", err)
	}
	_, err := Open(t.Context(), Config{Driver: DriverVaultTransit, VaultTransit: vaulttransit.Config{Address: "https://vault.invalid"}})
	if code, _ := errcode.CodeOf(err); code != codeKeyUnavailable {
		t.Errorf("Open of a misconfigured Vault signer = %v, want RZ-CP-014", err)
	}
}
