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

	"github.com/ravindu-rev/ruralz/internal/control/config"
	"github.com/ravindu-rev/ruralz/internal/control/signer/awskms"
	"github.com/ravindu-rev/ruralz/internal/control/signer/azurekeyvault"
	"github.com/ravindu-rev/ruralz/internal/control/signer/gcpkms"
	"github.com/ravindu-rev/ruralz/internal/control/signer/vaulttransit"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/signed"
)

// codeKeyUnavailable is RZ-CP-014: the signer cannot be used.
const codeKeyUnavailable = "RZ-CP-014"

// Open returns the external signer c.Driver names, after it read its key
// and checked it is an ECDSA P-256 key, or nil for local. An external
// signer that cannot be opened is RZ-CP-014.
func Open(ctx context.Context, c config.Signer) (signed.Signer, error) {
	var (
		s   signed.Signer
		err error
	)
	switch c.Driver {
	case "", config.SignerLocal:
		return nil, nil
	case config.SignerVaultTransit:
		s, err = vaulttransit.Open(ctx, vaulttransit.Config(c.VaultTransit), nil)
	case config.SignerAWSKMS:
		s, err = awskms.Open(ctx, awskms.Config(c.AWSKMS), awskms.Deps{})
	case config.SignerGCPKMS:
		s, err = gcpkms.Open(ctx, gcpkms.Config(c.GCPKMS), gcpkms.Deps{})
	case config.SignerAzureKeyVault:
		s, err = azurekeyvault.Open(ctx, azurekeyvault.Config(c.AzureKeyVault), azurekeyvault.Deps{})
	default:
		return nil, fmt.Errorf("signer.driver %q is not %s, %s, %s, %s or %s", c.Driver,
			config.SignerLocal, config.SignerVaultTransit, config.SignerAWSKMS, config.SignerGCPKMS, config.SignerAzureKeyVault)
	}
	if err != nil {
		return nil, errcode.Wrap(codeKeyUnavailable, err)
	}
	return s, nil
}
