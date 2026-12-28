// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package setting

import "github.com/ravindu-rev/ruralz/internal/secret/vault"

// The Node's Vault client settings, for the secretRef provider vault
// (docs/architecture/08-security-and-identity.md "Secrets"), which
// internal/secret/vault defines and reads.
const (
	EnvVaultAddr            = vault.EnvAddr
	EnvVaultAllowedPrefixes = vault.EnvAllowedPrefixes
	EnvVaultCAFile          = vault.EnvCAFile
	EnvVaultAuth            = vault.EnvAuth
	EnvVaultAuthPath        = vault.EnvAuthPath
	EnvVaultRole            = vault.EnvRole
	EnvVaultRoleIDFile      = vault.EnvRoleIDFile
	EnvVaultSecretIDFile    = vault.EnvSecretIDFile
	EnvVaultTokenFile       = vault.EnvTokenFile
)

// Vault setting errors, those of internal/secret/vault.
var (
	ErrVaultAddr     = vault.ErrAddr
	ErrVaultAuth     = vault.ErrAuth
	ErrVaultUnset    = vault.ErrUnset
	ErrVaultNotTaken = vault.ErrNotTaken
	ErrVaultAuthPath = vault.ErrAuthPath
	ErrVaultCA       = vault.ErrCA
	ErrVaultPrefix   = vault.ErrPrefix
)

// VaultSettings are the Node's Vault client settings.
type VaultSettings = vault.Settings

// protectedVault returns the files the Vault settings v name, for the
// secret root rule; empty without Vault.
func protectedVault(v *VaultSettings) []ProtectedPath {
	if v == nil {
		return nil
	}
	return []ProtectedPath{
		{EnvVaultCAFile, v.CAFile},
		{EnvVaultRoleIDFile, v.RoleIDFile},
		{EnvVaultSecretIDFile, v.SecretIDFile},
		{EnvVaultTokenFile, v.TokenFile},
	}
}
