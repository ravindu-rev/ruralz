// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package config is Ruralz Control's process configuration
// (docs/architecture/04-control-plane-and-gitops.md "Process
// configuration"): one YAML file, JSON accepted, that RURALZ_CONFIG names,
// read under the restricted YAML profile with camelCase keys. An unknown
// key, a value of another type, a relative file path or an invalid setting
// refuses the file, so a reload keeps the previous one. Secrets appear only
// as file paths. Each setting applies on reload, at restart, on the first
// serve of an empty Control Store, or in the next anchor set; Diff reports
// which changed.
package config

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/profile"
	"github.com/ravindu-rev/ruralz/internal/control/signer"
	"github.com/ravindu-rev/ruralz/internal/control/signer/awskms"
	"github.com/ravindu-rev/ruralz/internal/control/signer/azurekeyvault"
	"github.com/ravindu-rev/ruralz/internal/control/signer/gcpkms"
	"github.com/ravindu-rev/ruralz/internal/control/signer/vaulttransit"
	"github.com/ravindu-rev/ruralz/internal/netaddr"
)

// MaxFileBytes bounds the configuration file.
const MaxFileBytes = 1 << 20

// DefaultAuditRetentionDays is audit.retentionDays when unset: 365
// (target).
const DefaultAuditRetentionDays = 365

// Config is one valid configuration file.
type Config struct {
	Git               Git             `json:"git"`
	Webhooks          []Webhook       `json:"webhooks"`
	Registries        []Registry      `json:"registries"`
	PluginTrustPolicy json.RawMessage `json:"pluginTrustPolicy"`
	CRD               CRD             `json:"crd"`
	Sources           Sources         `json:"sources"`
	Enrollment        Enrollment      `json:"enrollment"`
	ControlStore      ControlStore    `json:"controlStore"`
	API               API             `json:"api"`
	Telemetry         Telemetry       `json:"telemetry"`
	Audit             Audit           `json:"audit"`
	Bootstrap         Bootstrap       `json:"bootstrap"`
	// KeyEncryptionKeyFile and PreviousKeyEncryptionKeyFile hold the
	// key-encryption key and the one it replaces.
	KeyEncryptionKeyFile         string  `json:"keyEncryptionKeyFile"`
	PreviousKeyEncryptionKeyFile string  `json:"previousKeyEncryptionKeyFile"`
	Trust                        Trust   `json:"trust"`
	Signer                       Signer  `json:"signer"`
	Backup                       Backup  `json:"backup"`
	Metrics                      Metrics `json:"metrics"`
	CA                           CAs     `json:"ca"`

	// Digest is the SHA-256 of the file's bytes, which each replica
	// exports so a mismatch shows on the Drift screen.
	Digest string `json:"-"`
}

// Git is the git settings.
type Git struct {
	URL             string      `json:"url"`
	Branch          string      `json:"branch"`
	CredentialsFile string      `json:"credentialsFile"`
	Bundles         []GitBundle `json:"bundles"`
}

// GitBundle binds Environments to a Bundle directory of a repository.
type GitBundle struct {
	URL             string   `json:"url"`
	Branch          string   `json:"branch"`
	Directory       string   `json:"directory"`
	CredentialsFile string   `json:"credentialsFile"`
	Environments    []string `json:"environments"`
}

// Webhook is one forge's HMAC secret.
type Webhook struct {
	Source     string `json:"source"`
	SecretFile string `json:"secretFile"`
}

// Registry is one allowlisted registry.
type Registry struct {
	Host            string `json:"host"`
	CredentialsFile string `json:"credentialsFile"`
}

// CRD is the CRD source.
type CRD struct {
	Bindings     []CRDBinding `json:"bindings"`
	ControlKinds bool         `json:"controlKinds"`
}

// CRDBinding binds a namespace to an Environment.
type CRDBinding struct {
	Namespace   string `json:"namespace"`
	Environment string `json:"environment"`
}

// Sources is the sources settings.
type Sources struct {
	AllowUngated []string `json:"allowUngated"`
}

// Enrollment is the enrollment settings. NodeCap and MintingQuota stay
// raw until OQ-control-plane-and-gitops-23 fixes their form.
type Enrollment struct {
	NodeCap         json.RawMessage  `json:"nodeCap"`
	MintingQuota    json.RawMessage  `json:"mintingQuota"`
	ServiceAccounts []ServiceAccount `json:"serviceAccounts"`
}

// ServiceAccount admits projected service account tokens into a Cluster.
type ServiceAccount struct {
	Cluster  string   `json:"cluster"`
	Issuer   string   `json:"issuer"`
	Audience string   `json:"audience"`
	Subjects []string `json:"subjects"`
	CAFile   string   `json:"caFile"`
}

// ControlStore is the Control Store settings.
type ControlStore struct {
	Driver        string   `json:"driver"`
	Postgres      Postgres `json:"postgres"`
	FinalizeAfter Duration `json:"finalizeAfter"`
}

// Postgres is the postgres driver's settings, Planned (M4).
type Postgres struct {
	URLFile string `json:"urlFile"`
}

// API is the 8090 settings.
type API struct {
	TLSCertFile string `json:"tlsCertFile"`
	TLSKeyFile  string `json:"tlsKeyFile"`
}

// Telemetry is the telemetry settings.
type Telemetry struct {
	OTLP OTLP `json:"otlp"`
}

// OTLP is an OTLP endpoint and the CA file its TLS chains to.
type OTLP struct {
	Endpoint string `json:"endpoint"`
	CAFile   string `json:"caFile"`
}

// Audit is the audit settings.
type Audit struct {
	RetentionDays *int `json:"retentionDays"`
	OTLP          OTLP `json:"otlp"`
}

// Bootstrap is the settings of the first serve.
type Bootstrap struct {
	AdminCredentialFile string `json:"adminCredentialFile"`
	RestoreHold         bool   `json:"restoreHold"`
}

// Trust is the trust root setting.
type Trust struct {
	RootKeyFile string `json:"rootKeyFile"`
}

// Signer is the external signer settings.
type Signer struct {
	Driver        string        `json:"driver"`
	VaultTransit  VaultTransit  `json:"vaultTransit"`
	AWSKMS        AWSKMS        `json:"awsKms"`
	GCPKMS        GCPKMS        `json:"gcpKms"`
	AzureKeyVault AzureKeyVault `json:"azureKeyVault"`
}

// VaultTransit is signer.vaultTransit.
type VaultTransit struct {
	Address   string `json:"address"`
	KeyName   string `json:"keyName"`
	TokenFile string `json:"tokenFile"`
	Mount     string `json:"mount"`
	Namespace string `json:"namespace"`
	CAFile    string `json:"caFile"`
}

// AWSKMS is signer.awsKms.
type AWSKMS struct {
	KeyID  string `json:"keyId"`
	Region string `json:"region"`
}

// GCPKMS is signer.gcpKms.
type GCPKMS struct {
	KeyVersion      string `json:"keyVersion"`
	CredentialsFile string `json:"credentialsFile"`
}

// AzureKeyVault is signer.azureKeyVault.
type AzureKeyVault struct {
	VaultURL   string `json:"vaultUrl"`
	KeyName    string `json:"keyName"`
	KeyVersion string `json:"keyVersion"`
}

// Backup is the backup settings.
type Backup struct {
	RecipientFiles []string `json:"recipientFiles"`
}

// Metrics is the external metrics store of Rollout gates.
type Metrics struct {
	Prometheus Prometheus `json:"prometheus"`
}

// Prometheus is metrics.prometheus.
type Prometheus struct {
	URL       string `json:"url"`
	CAFile    string `json:"caFile"`
	TokenFile string `json:"tokenFile"`
}

// CAs are the supplied CAs of the first serve; absent ones are generated.
type CAs struct {
	Node   *CAFiles `json:"node"`
	Server *CAFiles `json:"server"`
	Peer   *CAFiles `json:"peer"`
}

// CAFiles is a supplied CA: its certificate and private key, PEM.
type CAFiles struct {
	CertFile string `json:"certFile"`
	KeyFile  string `json:"keyFile"`
}

// Duration is a duration setting in Go's syntax, such as 24h.
type Duration time.Duration

// UnmarshalJSON reads a duration string.
func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("a duration is a string such as 24h: %w", err)
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("duration %q: %w", s, err)
	}
	*d = Duration(v)
	return nil
}

// ErrInvalid wraps every refusal of a configuration file.
var ErrInvalid = errors.New("invalid process configuration")

// Parse reads a configuration file named name strictly and validates it.
func Parse(ctx context.Context, data []byte, name string) (*Config, error) {
	if len(data) > MaxFileBytes {
		return nil, fmt.Errorf("%w: %s is over %d bytes", ErrInvalid, name, MaxFileBytes)
	}
	format := profile.FormatYAML
	if strings.EqualFold(filepath.Ext(name), ".json") {
		format = profile.FormatJSON
	}
	docs, ds, err := profile.Parse(ctx, data, 0, name, format, profile.Options{})
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if len(ds) > 0 {
		var b bytes.Buffer
		_ = diag.WriteText(&b, ds)
		return nil, fmt.Errorf("%w: %s", ErrInvalid, strings.TrimSpace(b.String()))
	}
	var c Config
	switch len(docs) {
	case 0:
	case 1:
		var js bytes.Buffer
		if err := profile.EncodeJSON(&js, docs[0].Root, profile.EncodeOptions{Verbatim: true}); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrInvalid, err)
		}
		dec := json.NewDecoder(&js)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&c); err != nil {
			return nil, fmt.Errorf("%w: %s: %w", ErrInvalid, name, err)
		}
		if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("%w: %s: data after the mapping", ErrInvalid, name)
		}
	default:
		return nil, fmt.Errorf("%w: %s holds %d documents, want one mapping", ErrInvalid, name, len(docs))
	}
	if err := c.validate(); err != nil {
		return nil, fmt.Errorf("%w: %s: %w", ErrInvalid, name, err)
	}
	sum := sha256.Sum256(data)
	c.Digest = "sha256:" + hex.EncodeToString(sum[:])
	return &c, nil
}

// validate checks the settings: every file path absolute, as on the
// Linux hosts ruralz-control ships for, and the settings Ruralz Control
// already uses well formed.
func (c *Config) validate() error {
	for name, p := range c.files() {
		if p != "" && !filepath.IsAbs(p) && !path.IsAbs(p) {
			return fmt.Errorf("%s %q is not an absolute path", name, p)
		}
	}
	switch c.ControlStore.Driver {
	case "", "raft":
	case "postgres":
		return errors.New("controlStore.driver postgres is Planned (M4)")
	default:
		return fmt.Errorf("controlStore.driver %q is not raft", c.ControlStore.Driver)
	}
	if c.ControlStore.FinalizeAfter < 0 {
		return errors.New("controlStore.finalizeAfter is negative")
	}
	// Ruralz Control exports telemetry and audit entries over TLS
	// (TB-12, TB-14).
	for name, ep := range map[string]string{"telemetry.otlp.endpoint": c.Telemetry.OTLP.Endpoint, "audit.otlp.endpoint": c.Audit.OTLP.Endpoint} {
		if ep == "" {
			continue
		}
		u, err := netaddr.ParseOTLPEndpoint(ep)
		if err != nil {
			return fmt.Errorf("%s %q: %w", name, ep, err)
		}
		if u.Scheme != "https" {
			return fmt.Errorf("%s %q is not an https endpoint", name, ep)
		}
	}
	if (c.API.TLSCertFile == "") != (c.API.TLSKeyFile == "") {
		return errors.New("api.tlsCertFile and api.tlsKeyFile go together")
	}
	if r := c.Audit.RetentionDays; r != nil && *r < 1 {
		return fmt.Errorf("audit.retentionDays %d is not a positive number of days", *r)
	}
	if c.KeyEncryptionKeyFile == "" {
		return errors.New("keyEncryptionKeyFile is required")
	}
	if c.PreviousKeyEncryptionKeyFile != "" && c.PreviousKeyEncryptionKeyFile == c.KeyEncryptionKeyFile {
		return errors.New("previousKeyEncryptionKeyFile names keyEncryptionKeyFile")
	}
	if len(c.PluginTrustPolicy) > 0 && !bytes.HasPrefix(bytes.TrimSpace(c.PluginTrustPolicy), []byte("{")) {
		return errors.New("pluginTrustPolicy is not a mapping")
	}
	for name, ca := range map[string]*CAFiles{"ca.node": c.CA.Node, "ca.server": c.CA.Server, "ca.peer": c.CA.Peer} {
		if ca != nil && (ca.CertFile == "" || ca.KeyFile == "") {
			return fmt.Errorf("%s needs certFile and keyFile", name)
		}
	}
	switch c.Signer.Driver {
	case "", signer.DriverLocal, signer.DriverVaultTransit, signer.DriverAWSKMS, signer.DriverGCPKMS, signer.DriverAzureKeyVault:
	default:
		return fmt.Errorf("signer.driver %q is not local, vault-transit, aws-kms, gcp-kms or azure-key-vault", c.Signer.Driver)
	}
	return nil
}

// files returns every file path setting by name.
func (c *Config) files() map[string]string {
	f := map[string]string{
		"git.credentialsFile": c.Git.CredentialsFile, "controlStore.postgres.urlFile": c.ControlStore.Postgres.URLFile,
		"api.tlsCertFile": c.API.TLSCertFile, "api.tlsKeyFile": c.API.TLSKeyFile,
		"telemetry.otlp.caFile": c.Telemetry.OTLP.CAFile, "audit.otlp.caFile": c.Audit.OTLP.CAFile,
		"bootstrap.adminCredentialFile": c.Bootstrap.AdminCredentialFile,
		"keyEncryptionKeyFile":          c.KeyEncryptionKeyFile, "previousKeyEncryptionKeyFile": c.PreviousKeyEncryptionKeyFile,
		"trust.rootKeyFile": c.Trust.RootKeyFile, "signer.vaultTransit.tokenFile": c.Signer.VaultTransit.TokenFile,
		"signer.vaultTransit.caFile": c.Signer.VaultTransit.CAFile, "signer.gcpKms.credentialsFile": c.Signer.GCPKMS.CredentialsFile,
		"metrics.prometheus.caFile": c.Metrics.Prometheus.CAFile, "metrics.prometheus.tokenFile": c.Metrics.Prometheus.TokenFile,
	}
	for i, b := range c.Git.Bundles {
		f[fmt.Sprintf("git.bundles[%d].credentialsFile", i)] = b.CredentialsFile
	}
	for i, w := range c.Webhooks {
		f[fmt.Sprintf("webhooks[%d].secretFile", i)] = w.SecretFile
	}
	for i, r := range c.Registries {
		f[fmt.Sprintf("registries[%d].credentialsFile", i)] = r.CredentialsFile
	}
	for i, s := range c.Enrollment.ServiceAccounts {
		f[fmt.Sprintf("enrollment.serviceAccounts[%d].caFile", i)] = s.CAFile
	}
	for i, r := range c.Backup.RecipientFiles {
		f[fmt.Sprintf("backup.recipientFiles[%d]", i)] = r
	}
	for name, ca := range map[string]*CAFiles{"ca.node": c.CA.Node, "ca.server": c.CA.Server, "ca.peer": c.CA.Peer} {
		if ca != nil {
			f[name+".certFile"], f[name+".keyFile"] = ca.CertFile, ca.KeyFile
		}
	}
	return f
}

// AuditRetentionDays returns audit.retentionDays, or the default.
func (c *Config) AuditRetentionDays() int {
	if c.Audit.RetentionDays == nil {
		return DefaultAuditRetentionDays
	}
	return *c.Audit.RetentionDays
}

// SignerConfig returns the signer settings as the signer package takes
// them.
func (c *Config) SignerConfig() signer.Config {
	s := c.Signer
	return signer.Config{
		Driver: s.Driver,
		VaultTransit: vaulttransit.Config{
			Address: s.VaultTransit.Address, KeyName: s.VaultTransit.KeyName, TokenFile: s.VaultTransit.TokenFile,
			Mount: s.VaultTransit.Mount, Namespace: s.VaultTransit.Namespace, CAFile: s.VaultTransit.CAFile,
		},
		AWSKMS:        awskms.Config{KeyID: s.AWSKMS.KeyID, Region: s.AWSKMS.Region},
		GCPKMS:        gcpkms.Config{KeyVersion: s.GCPKMS.KeyVersion, CredentialsFile: s.GCPKMS.CredentialsFile},
		AzureKeyVault: azurekeyvault.Config{VaultURL: s.AzureKeyVault.VaultURL, KeyName: s.AzureKeyVault.KeyName, KeyVersion: s.AzureKeyVault.KeyVersion},
	}
}

// RestartChanges returns the settings that differ between c and next and
// apply only at restart, so a reload keeps them until then.
func (c *Config) RestartChanges(next *Config) []string {
	var out []string
	same := func(a, b any) bool {
		x, _ := json.Marshal(a)
		y, _ := json.Marshal(b)
		return bytes.Equal(x, y)
	}
	for _, s := range []struct {
		name string
		a, b any
	}{
		{"controlStore.driver", c.ControlStore.Driver, next.ControlStore.Driver},
		{"controlStore.postgres", c.ControlStore.Postgres, next.ControlStore.Postgres},
		{"api", c.API, next.API},
		{"telemetry", c.Telemetry, next.Telemetry},
		{"keyEncryptionKeyFile", c.KeyEncryptionKeyFile, next.KeyEncryptionKeyFile},
		{"previousKeyEncryptionKeyFile", c.PreviousKeyEncryptionKeyFile, next.PreviousKeyEncryptionKeyFile},
		{"signer", c.Signer, next.Signer},
	} {
		if !same(s.a, s.b) {
			out = append(out, s.name)
		}
	}
	return out
}
