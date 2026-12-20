// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package signer opens the external signer that process configuration's
// signer.driver names to hold Ruralz Control's online key
// (docs/architecture/04-control-plane-and-gitops.md "Revision signing and
// verification"): vault-transit, aws-kms, gcp-kms or azure-key-vault, each
// in a package of its own that alone links its SDK. local, the default,
// keeps the key in the Control Store and opens nothing here.
package signer

import (
	"context"
	"fmt"

	"github.com/ravindu-rev/ruralz/internal/control/signer/awskms"
	"github.com/ravindu-rev/ruralz/internal/control/signer/azurekeyvault"
	"github.com/ravindu-rev/ruralz/internal/control/signer/gcpkms"
	"github.com/ravindu-rev/ruralz/internal/control/signer/vaulttransit"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/signed"
)

// The signer.driver values.
const (
	DriverLocal         = "local"
	DriverVaultTransit  = "vault-transit"
	DriverAWSKMS        = "aws-kms"
	DriverGCPKMS        = "gcp-kms"
	DriverAzureKeyVault = "azure-key-vault"
)

// codeKeyUnavailable is RZ-CP-014: the signer cannot be used.
const codeKeyUnavailable = "RZ-CP-014"

// Config holds the signer settings of process configuration.
type Config struct {
	// Driver is signer.driver; empty is local.
	Driver string
	// The per-driver settings: signer.vaultTransit, signer.awsKms,
	// signer.gcpKms and signer.azureKeyVault.
	VaultTransit  vaulttransit.Config
	AWSKMS        awskms.Config
	GCPKMS        gcpkms.Config
	AzureKeyVault azurekeyvault.Config
}

// Open returns the external signer Driver names, after it read its key
// and checked it is an ECDSA P-256 key, or nil for local. An external
// signer that cannot be opened is RZ-CP-014.
func Open(ctx context.Context, c Config) (signed.Signer, error) {
	var (
		s   signed.Signer
		err error
	)
	switch c.Driver {
	case "", DriverLocal:
		return nil, nil
	case DriverVaultTransit:
		s, err = vaulttransit.Open(ctx, c.VaultTransit, nil)
	case DriverAWSKMS:
		s, err = awskms.Open(ctx, c.AWSKMS, awskms.Deps{})
	case DriverGCPKMS:
		s, err = gcpkms.Open(ctx, c.GCPKMS, gcpkms.Deps{})
	case DriverAzureKeyVault:
		s, err = azurekeyvault.Open(ctx, c.AzureKeyVault, azurekeyvault.Deps{})
	default:
		return nil, fmt.Errorf("signer.driver %q is not %s, %s, %s, %s or %s", c.Driver,
			DriverLocal, DriverVaultTransit, DriverAWSKMS, DriverGCPKMS, DriverAzureKeyVault)
	}
	if err != nil {
		return nil, errcode.Wrap(codeKeyUnavailable, err)
	}
	return s, nil
}
