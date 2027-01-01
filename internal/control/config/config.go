// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package config is Ruralz Control's process configuration
// (docs/architecture/04-control-plane-and-gitops.md "Process
// configuration"): one YAML file, JSON accepted, that RURALZ_CONFIG names,
// read under the restricted YAML profile with camelCase keys. An unknown
// key, a value of another type, a relative file path or an invalid setting
// refuses the file, so a reload keeps the previous one. Secrets appear only
// as file paths. Each setting applies on reload, at restart, on the first
// serve of an empty Control Store, or in the next anchor set; RestartChanges
// reports which changed. A regional relay reads a file of its own, with few of
// the settings: ParseRelay.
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
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/netaddr"
	"github.com/ravindu-rev/ruralz/internal/signing"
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
	// Relay is set in the file of a regional relay alone.
	Relay Relay `json:"relay"`

	// Digest is the SHA-256 of the file's bytes, which each replica
	// exports so a mismatch shows on the Drift screen.
	Digest string `json:"-"`
}

// Git is the git settings: the repository holding control/ and the
// default Bundle, and the Bundles bound to Environments by name.
type Git struct {
	Repository
	Bundles []GitBundle `json:"bundles"`
}

// Repository is one tracked branch of a Git repository and what reaching
// it takes.
type Repository struct {
	URL    string `json:"url"`
	Branch string `json:"branch"`
	// CredentialsFile holds an HTTPS token or an SSH private key.
	CredentialsFile string `json:"credentialsFile"`
	// KnownHostsFile holds the SSH server's host keys, in the OpenSSH
	// known_hosts format.
	KnownHostsFile string `json:"knownHostsFile"`
	// CAFile verifies an HTTPS server in place of the system roots.
	CAFile string `json:"caFile"`
}

// GitBundle binds Environments to a Bundle directory of a repository.
type GitBundle struct {
	Repository
	Directory    string   `json:"directory"`
	Environments []string `json:"environments"`
}

// Webhook is one forge's HMAC secret.
type Webhook struct {
	Source     string `json:"source"`
	SecretFile string `json:"secretFile"`
}

// Registry is one allowlisted registry. RedirectHosts are the hosts that it
// may redirect a download to, such as its blob store.
type Registry struct {
	Host            string   `json:"host"`
	CredentialsFile string   `json:"credentialsFile"`
	RedirectHosts   []string `json:"redirectHosts"`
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

// Enrollment is the enrollment settings: each Cluster's Node cap and
// Enrollment tokens minted per hour, and the service accounts admitted.
type Enrollment struct {
	NodeCap         PerCluster       `json:"nodeCap"`
	MintingQuota    PerCluster       `json:"mintingQuota"`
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

// The controlStore.driver values.
const (
	// DriverRaft keeps the Control Store on the replicas themselves, which
	// agree through Raft.
	DriverRaft = "raft"
	// DriverPostgres keeps the Control Store in a PostgreSQL database,
	// Planned (M4: Multi-region).
	DriverPostgres = "postgres"
)

// ControlStore is the Control Store settings.
type ControlStore struct {
	// Driver names the driver; empty is DriverRaft.
	Driver        string   `json:"driver"`
	Postgres      Postgres `json:"postgres"`
	FinalizeAfter Duration `json:"finalizeAfter"`
}

// Postgres is the postgres driver's settings, Planned (M4: Multi-region).
// They have no effect with another driver.
type Postgres struct {
	// URLFile holds the connection string of the database.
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

// The signer.driver values. The drivers live in internal/control/signer,
// which this package never imports: the CLI reads process configuration
// too, and links no cloud SDK
// (docs/engineering/01-tech-stack-and-libraries.md "Dependency graph").
const (
	SignerLocal         = "local"
	SignerVaultTransit  = "vault-transit"
	SignerAWSKMS        = "aws-kms"
	SignerGCPKMS        = "gcp-kms"
	SignerAzureKeyVault = "azure-key-vault"
)

// Signer is the external signer settings.
type Signer struct {
	// Driver names the signer; empty is SignerLocal.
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

// Parse reads a configuration file named name strictly and validates it. It
// refuses a setting that this build does not serve.
func Parse(ctx context.Context, data []byte, name string) (*Config, error) {
	return ParseFor(ctx, data, name, milestone.Current())
}

// ParseFor is Parse for a build that serves the items of serving.
func ParseFor(ctx context.Context, data []byte, name string, serving milestone.Serving) (*Config, error) {
	return parse(ctx, data, name, func(c *Config, set []string) error {
		if holds(set, relaySetting) {
			if item := controlstore.RelayMilestone(); !serving.Serves(item) {
				return fmt.Errorf("%s is %s", relaySetting, item.Tag())
			}
			return fmt.Errorf("%s holds the settings of a regional relay, and this data directory is that of a replica: ruralz control join with the token of a relay makes one a relay's", relaySetting)
		}
		if err := c.validate(serving); err != nil {
			return err
		}
		if c.KeyEncryptionKeyFile == "" {
			return errors.New("keyEncryptionKeyFile is required")
		}
		return nil
	})
}

// parse reads a configuration file named name strictly and has check judge it by
// its settings and by the names of those that the file sets.
func parse(ctx context.Context, data []byte, name string, check func(c *Config, set []string) error) (*Config, error) {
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
	var set []string
	switch len(docs) {
	case 0:
	case 1:
		var js bytes.Buffer
		if err := profile.EncodeJSON(&js, docs[0].Root, profile.EncodeOptions{Verbatim: true}); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrInvalid, err)
		}
		text := js.Bytes()
		dec := json.NewDecoder(&js)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&c); err != nil {
			return nil, fmt.Errorf("%w: %s: %w", ErrInvalid, name, err)
		}
		if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("%w: %s: data after the mapping", ErrInvalid, name)
		}
		if set, err = settingsOf(text); err != nil {
			return nil, fmt.Errorf("%w: %s: %w", ErrInvalid, name, err)
		}
	default:
		return nil, fmt.Errorf("%w: %s holds %d documents, want one mapping", ErrInvalid, name, len(docs))
	}
	if err := check(&c, set); err != nil {
		return nil, fmt.Errorf("%w: %s: %w", ErrInvalid, name, err)
	}
	sum := sha256.Sum256(data)
	c.Digest = "sha256:" + hex.EncodeToString(sum[:])
	return &c, nil
}

// validate checks the settings: every file path absolute, as on the
// Linux hosts ruralz-control ships for, and the settings Ruralz Control
// already uses well formed and served.
func (c *Config) validate(serving milestone.Serving) error {
	for name, p := range c.files() {
		if p != "" && !filepath.IsAbs(p) && !path.IsAbs(p) {
			return fmt.Errorf("%s %q is not an absolute path", name, p)
		}
	}
	if err := c.ControlStore.validate(serving); err != nil {
		return err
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
	if c.PreviousKeyEncryptionKeyFile != "" && c.PreviousKeyEncryptionKeyFile == c.KeyEncryptionKeyFile {
		return errors.New("previousKeyEncryptionKeyFile names keyEncryptionKeyFile")
	}
	if err := c.checkPrometheus(); err != nil {
		return err
	}
	if len(c.PluginTrustPolicy) > 0 && !bytes.HasPrefix(bytes.TrimSpace(c.PluginTrustPolicy), []byte("{")) {
		return errors.New("pluginTrustPolicy is not a mapping")
	}
	if _, err := signing.ParsePluginTrustPolicy(c.PluginTrustPolicy); err != nil {
		return err
	}
	if err := c.sources(); err != nil {
		return err
	}
	for name, ca := range map[string]*CAFiles{"ca.node": c.CA.Node, "ca.server": c.CA.Server, "ca.peer": c.CA.Peer} {
		if ca != nil && (ca.CertFile == "" || ca.KeyFile == "") {
			return fmt.Errorf("%s needs certFile and keyFile", name)
		}
	}
	if err := c.checkKubernetes(); err != nil {
		return err
	}
	switch c.Signer.Driver {
	case "", SignerLocal, SignerVaultTransit, SignerAWSKMS, SignerGCPKMS, SignerAzureKeyVault:
	default:
		return fmt.Errorf("signer.driver %q is not %s, %s, %s, %s or %s", c.Signer.Driver,
			SignerLocal, SignerVaultTransit, SignerAWSKMS, SignerGCPKMS, SignerAzureKeyVault)
	}
	return nil
}

// validate checks the Control Store settings: a driver that the build
// serves, with what it needs.
func (s *ControlStore) validate(serving milestone.Serving) error {
	switch s.Driver {
	case "", DriverRaft:
	case DriverPostgres:
		if item := (milestone.Item{Milestone: 4, Track: milestone.MultiRegion}); !serving.Serves(item) {
			return fmt.Errorf("controlStore.driver %s is %s", DriverPostgres, item.Tag())
		}
		if s.Postgres.URLFile == "" {
			return fmt.Errorf("controlStore.driver %s needs controlStore.postgres.urlFile, the file that holds the connection string of the database", DriverPostgres)
		}
	default:
		return fmt.Errorf("controlStore.driver %q is not %s or %s", s.Driver, DriverRaft, DriverPostgres)
	}
	if s.FinalizeAfter < 0 {
		return errors.New("controlStore.finalizeAfter is negative")
	}
	return nil
}

// files returns every file path setting by name.
func (c *Config) files() map[string]string {
	f := map[string]string{
		"git.credentialsFile": c.Git.CredentialsFile, "git.knownHostsFile": c.Git.KnownHostsFile, "git.caFile": c.Git.CAFile,
		"controlStore.postgres.urlFile": c.ControlStore.Postgres.URLFile,
		"api.tlsCertFile":               c.API.TLSCertFile, "api.tlsKeyFile": c.API.TLSKeyFile,
		"telemetry.otlp.caFile": c.Telemetry.OTLP.CAFile, "audit.otlp.caFile": c.Audit.OTLP.CAFile,
		"bootstrap.adminCredentialFile": c.Bootstrap.AdminCredentialFile,
		"keyEncryptionKeyFile":          c.KeyEncryptionKeyFile, "previousKeyEncryptionKeyFile": c.PreviousKeyEncryptionKeyFile,
		"trust.rootKeyFile": c.Trust.RootKeyFile, "signer.vaultTransit.tokenFile": c.Signer.VaultTransit.TokenFile,
		"signer.vaultTransit.caFile": c.Signer.VaultTransit.CAFile, "signer.gcpKms.credentialsFile": c.Signer.GCPKMS.CredentialsFile,
		"metrics.prometheus.caFile": c.Metrics.Prometheus.CAFile, "metrics.prometheus.tokenFile": c.Metrics.Prometheus.TokenFile,
	}
	for i, b := range c.Git.Bundles {
		f[fmt.Sprintf("git.bundles[%d].credentialsFile", i)] = b.CredentialsFile
		f[fmt.Sprintf("git.bundles[%d].knownHostsFile", i)] = b.KnownHostsFile
		f[fmt.Sprintf("git.bundles[%d].caFile", i)] = b.CAFile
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
