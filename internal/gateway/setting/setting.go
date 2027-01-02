// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package setting reads and validates the RURALZ_* process settings of
// ruralzd once at start (pack section 2 and
// docs/architecture/04-control-plane-and-gitops.md "Node process
// configuration"). A change needs a handover or a Drain and restart, and no
// setting ever changes a Revision.
//
// Every invalid setting is a usage error: Load reports all of them at once
// as *Error values and ruralzd exits 2 (ExitUsage) naming each setting.
// Settings errors carry no RZ code.
//
// Load checks syntax, RURALZ_ZONE, RURALZ_REGION, RURALZ_BIND_LOOPBACK and
// RURALZ_TEST_MESSAGES included, what the last of them needs beside it, the
// configuration mode and the secret root overlap rule, reads
// the State Store entry MAC key and loads the trust policy file through
// internal/signing.LoadTrustPolicyFile. The owners of the other settings
// read their files later: internal/adminauth the admin token files and TLS
// directory, internal/egress.ParseAllow the fetch allow-list (whose syntax
// Load already checked, so both reject the same values),
// internal/filter/authz/geoip the GeoIP database file and
// internal/revocation the revocation file, which each reads again when the
// file changes, internal/enrollcred the Enrollment token file, which it
// reads again for every Enrollment, and internal/secret/resolver
// RURALZ_STATE_STORE_URL through its env provider, which is why Settings
// never holds that URL.
package setting

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/secret/vault"
	"github.com/ravindu-rev/ruralz/internal/signing"
)

// Process setting names (pack section 2).
//
//nolint:gosec // G101: environment variable names, not credentials.
const (
	// EnvConfig selects the configuration source; required.
	EnvConfig = "RURALZ_CONFIG"
	// EnvDataDir is the data directory.
	EnvDataDir = "RURALZ_DATA_DIR"
	// EnvLogLevel is the process log level.
	EnvLogLevel = "RURALZ_LOG_LEVEL"
	// EnvStateStoreURL is the fallback State Store URL, read by the State
	// Store area through the secret resolver's env provider.
	EnvStateStoreURL = "RURALZ_STATE_STORE_URL"
	// EnvAdminTokenFile is the admin operator token file.
	EnvAdminTokenFile = "RURALZ_ADMIN_TOKEN_FILE"
	// EnvAdminMetricsTokenFile is the admin /metrics token file.
	EnvAdminMetricsTokenFile = "RURALZ_ADMIN_METRICS_TOKEN_FILE"
	// EnvAdminTLSDir is the admin server TLS directory.
	EnvAdminTLSDir = "RURALZ_ADMIN_TLS_DIR"
	// EnvSecretRoot is the root under which file secret references
	// resolve.
	EnvSecretRoot = "RURALZ_SECRET_ROOT"
	// EnvFetchAllow is the egress allow-list for Bundle destinations.
	EnvFetchAllow = "RURALZ_FETCH_ALLOW"
	// EnvStateStoreMACKeyFile is the State Store entry MAC key file.
	EnvStateStoreMACKeyFile = "RURALZ_STATE_STORE_MAC_KEY_FILE"
	// EnvZone is the Node's failure-zone name, which the State client
	// compares with the State Store zone maps.
	EnvZone = "RURALZ_ZONE"
	// EnvRegion is the Region the Node runs in, which the allowedRegions of
	// an AIModel are held against.
	EnvRegion = "RURALZ_REGION"
	// EnvBindLoopback binds every client listener and the admin port to
	// loopback instead of every interface: true or false.
	EnvBindLoopback = "RURALZ_BIND_LOOPBACK"
	// EnvTestMessages has the event sources connect to no broker and take
	// their messages from the admin port: true or false. ruralz test run sets
	// it for the Node that runs its cases.
	EnvTestMessages = "RURALZ_TEST_MESSAGES"
	// EnvGeoIPDatabaseFile is the MaxMind-format database file of
	// authz.geoip: an absolute path.
	EnvGeoIPDatabaseFile = "RURALZ_GEOIP_DATABASE_FILE"
	// EnvRevocationFile is the JSON file of a file-mode Node's revocation
	// entries: an absolute path.
	EnvRevocationFile = "RURALZ_REVOCATION_FILE"
	// EnvTrustPolicyFile is the file holding a file-mode Node's Environment
	// and its OCI Revision and Plugin trust policies: an absolute path.
	EnvTrustPolicyFile = "RURALZ_TRUST_POLICY_FILE"
	// EnvEnrollmentTokenFile is the file holding the credential a
	// Control-mode Node redeems in Enroll: an absolute path.
	EnvEnrollmentTokenFile = "RURALZ_ENROLLMENT_TOKEN_FILE"
	// EnvRegistryAuthFile is the file holding the registry credentials of
	// the Node's OCI pulls: an absolute path.
	EnvRegistryAuthFile = "RURALZ_REGISTRY_AUTH_FILE"
	// EnvOCIPollInterval is the poll interval of an oci:// tag: a duration
	// from 10s to 1h.
	EnvOCIPollInterval = "RURALZ_OCI_POLL_INTERVAL"
)

// Defaults.
const (
	// DefaultDataDir is the data directory when RURALZ_DATA_DIR is unset;
	// it equals nodedir.DefaultRoot.
	DefaultDataDir = "/var/lib/ruralz"
	// DefaultSecretRoot is the secret root when RURALZ_SECRET_ROOT is
	// unset.
	DefaultSecretRoot = "/etc/ruralz" //nolint:gosec // G101: a directory path, not a credential.
	// DefaultLogLevel is the log level when RURALZ_LOG_LEVEL is unset.
	DefaultLogLevel = LogInfo
)

// Process exit codes of ruralzd.
const (
	// ExitOK follows a completed Drain.
	ExitOK = 0
	// ExitRuntime is a fatal runtime error or a refused or timed-out
	// handover.
	ExitRuntime = 1
	// ExitUsage is a usage or settings error.
	ExitUsage = 2
)

// Usage is the text ruralzd writes to stderr with a usage error.
const Usage = `usage: ruralzd

ruralzd takes no arguments or flags. It reads these environment settings
once at start:

  RURALZ_CONFIG                    rendered Bundle directory, or
                                   oci://REGISTRY/REPOSITORY:TAG or
                                   oci://REGISTRY/REPOSITORY@sha256:DIGEST
                                   for a signed OCI Revision, or
                                   ruralz-control://HOST:8091 for Control
                                   mode (required); a second HOST:8091 after a
                                   comma, dialed while the first does not serve
                                   the Node, is Planned (M4: Multi-region)
  RURALZ_DATA_DIR                  data directory (default /var/lib/ruralz)
  RURALZ_LOG_LEVEL                 debug, info, warn or error (default info)
  RURALZ_SECRET_ROOT               root of file secrets (default /etc/ruralz)
  RURALZ_VAULT_ADDR                https URL of the Vault that the secretRef
                                   provider vault reads (default none)
  RURALZ_VAULT_ALLOWED_PREFIXES    API path prefixes that a vault reference may
                                   read, comma-separated; required with
                                   RURALZ_VAULT_ADDR, as is the next one
  RURALZ_VAULT_AUTH                how the Node signs in to Vault: kubernetes,
                                   approle or token
  RURALZ_VAULT_AUTH_PATH           mount of that method (default its name)
  RURALZ_VAULT_ROLE                role that kubernetes signs in to
  RURALZ_VAULT_ROLE_ID_FILE        role ID of approle, an absolute path
  RURALZ_VAULT_SECRET_ID_FILE      secret ID of approle, an absolute path
  RURALZ_VAULT_TOKEN_FILE          token that an agent writes, for the method
                                   token, an absolute path
  RURALZ_VAULT_CA_FILE             CA certificates that verify Vault, an
                                   absolute path (default the system roots)
  RURALZ_FETCH_ALLOW               addresses and CIDRs Bundle fetches may reach
  RURALZ_STATE_STORE_URL           State Store URL when the Gateway names none
  RURALZ_STATE_STORE_MAC_KEY_FILE  State Store entry MAC key: owned by you or
                                   root, owner-only (0600 or 0400; 0440 when
                                   root owns it and you read it through its
                                   group), 32 bytes or more; one final
                                   newline is not part of the key
  RURALZ_ZONE                      failure zone of this Node, compared with
                                   the State Store zone maps: 1 to 63
                                   characters from [a-z0-9-] (default none)
  RURALZ_REGION                    Region of this Node, 1 to 63 characters from
                                   [a-z0-9-]: it serves an AIModel with
                                   allowedRegions only when they name it
                                   (default none, which serves no such model)
  RURALZ_BIND_LOOPBACK             true binds every listener and the admin
                                   port to 127.0.0.1 and ::1 only, false to
                                   every interface (default false)
  RURALZ_TEST_MESSAGES             true has the event sources connect to no
                                   broker and take the messages that ruralz
                                   test run sends to the admin port; only with
                                   RURALZ_BIND_LOOPBACK=true and a Bundle
                                   directory in RURALZ_CONFIG (default false);
                                   Planned (M4: Event ingress)
  RURALZ_ADMIN_TOKEN_FILE          admin operator token
  RURALZ_ADMIN_METRICS_TOKEN_FILE  admin /metrics token
  RURALZ_ADMIN_TLS_DIR             admin TLS directory (tls.crt, tls.key, ca.crt)
  RURALZ_GEOIP_DATABASE_FILE       MaxMind-format database of authz.geoip,
                                   an absolute path, read again when it
                                   changes (default none)
  RURALZ_REVOCATION_FILE           revoked credentials of a Node in file mode,
                                   a JSON file at an absolute path, read at
                                   start and again when it changes (default
                                   none)
  RURALZ_TRUST_POLICY_FILE         the Node's Environment and its OCI Revision
                                   and Plugin trust policies, an absolute
                                   path read at start (default an empty
                                   policy, which refuses every signed pull);
                                   refused in Control mode
  RURALZ_REGISTRY_AUTH_FILE        registry credentials of OCI pulls, in the
                                   container credential file format, an
                                   absolute path (default anonymous)
  RURALZ_OCI_POLL_INTERVAL         poll interval of an oci:// tag, a duration
                                   from 10s to 1h (default 60s)
  RURALZ_ENROLLMENT_TOKEN_FILE     Enrollment token of a Control-mode Node, an
                                   absolute path outside RURALZ_SECRET_ROOT,
                                   read until the data directory holds a valid
                                   identity and when Ruralz Control refuses it
`

// Errors of Load, each wrapped in an *Error naming the setting.
var (
	// ErrUsage reports a command-line argument; ruralzd takes none.
	ErrUsage = errors.New("ruralzd accepts no arguments or flags")
	// ErrRequired reports an unset required setting, the Vault client's
	// included.
	ErrRequired = vault.ErrRequired
	// ErrControlAddress reports a ruralz-control:// RURALZ_CONFIG that
	// names no HOST:PORT, or more than two, or one twice.
	ErrControlAddress = errors.New("not a ruralz-control://HOST:PORT address, or two with a comma between them")
	// ErrNoIdentity reports a Control-mode Node that can neither use an
	// identity nor get one: identity/ holds none that is valid and
	// RURALZ_ENROLLMENT_TOKEN_FILE is unset.
	ErrNoIdentity = errors.New("required while the data directory holds no valid identity")
	// ErrTrustPolicyControlMode reports RURALZ_TRUST_POLICY_FILE set for a
	// Control-mode Node, whose trust policies arrive in root-signed anchor
	// sets.
	ErrTrustPolicyControlMode = errors.New("a Control-mode Node takes its trust policies from anchor sets, never from a trust policy file")
	// ErrRevocationFileControlMode reports RURALZ_REVOCATION_FILE set for a
	// Control-mode Node, whose revocations arrive in its Cluster's signed
	// feed.
	ErrRevocationFileControlMode = errors.New("a Control-mode Node takes its revocations from the signed feed of its Cluster, never from a revocation file")
	// ErrSource reports a RURALZ_CONFIG URL with an unknown scheme.
	ErrSource = errors.New("not a directory path or a known configuration source")
	// ErrOCIReference reports an oci:// RURALZ_CONFIG that names no
	// REGISTRY/REPOSITORY:TAG or REGISTRY/REPOSITORY@sha256:<64 hex>.
	ErrOCIReference = errors.New("not an OCI reference")
	// ErrOCIPollInterval reports a RURALZ_OCI_POLL_INTERVAL that is not a
	// duration from 10s to 1h.
	ErrOCIPollInterval = errors.New("OCI poll interval must be a duration from 10s to 1h")
	// ErrLogLevel reports a log level other than debug, info, warn or
	// error.
	ErrLogLevel = errors.New("log level must be debug, info, warn or error")
	// ErrNotAbsolute reports a path setting that must be absolute, the Vault
	// client's included.
	ErrNotAbsolute = vault.ErrNotAbsolute
	// ErrInsideSecretRoot reports a protected path that is
	// RURALZ_SECRET_ROOT or lies inside it.
	ErrInsideSecretRoot = errors.New("must lie outside " + EnvSecretRoot)
	// ErrFetchAllow reports an unparsable RURALZ_FETCH_ALLOW entry.
	ErrFetchAllow = errors.New("invalid allow-list entry")
	// ErrZone reports a RURALZ_ZONE outside its form.
	ErrZone = errors.New("zone must be 1 to 63 characters from [a-z0-9-]")
	// ErrRegion reports a RURALZ_REGION outside its form.
	ErrRegion = errors.New("region must be 1 to 63 characters from [a-z0-9-]")
	// ErrBool reports a RURALZ_BIND_LOOPBACK or a RURALZ_TEST_MESSAGES other
	// than true or false.
	ErrBool = errors.New("must be true or false")
	// ErrTestMessagesLoopback and ErrTestMessagesSource report
	// RURALZ_TEST_MESSAGES=true on a Node that other hosts reach, and on one
	// that takes its Revisions from somewhere else than a directory: the
	// setting is for the Node of a test run alone.
	ErrTestMessagesLoopback = errors.New("true needs " + EnvBindLoopback + "=true")
	ErrTestMessagesSource   = errors.New("true needs a rendered Bundle directory in " + EnvConfig)
	// ErrMACKeyFile reports a MAC key file that is not a readable regular
	// file.
	ErrMACKeyFile = errors.New("MAC key file is not a readable regular file")
	// ErrMACKeyOwner reports a MAC key file owned by a user other than
	// the effective user or root.
	ErrMACKeyOwner = errors.New("MAC key file must be owned by the effective user or root")
	// ErrMACKeyMode reports a MAC key file readable or writable by group
	// or others, other than a file of root's that its group may read.
	ErrMACKeyMode = errors.New("MAC key file must be accessible by its owner only")
	// ErrMACKeyShort reports a MAC key below MinMACKeyBytes, not counting
	// one final newline.
	ErrMACKeyShort = errors.New("MAC key is shorter than 32 bytes")
	// ErrMACKeyLong reports a MAC key above MaxMACKeyBytes.
	ErrMACKeyLong = errors.New("MAC key file is larger than 64 KiB")
)

// Error is one invalid setting. Setting is the variable name, or empty
// for a command-line usage error.
type Error struct {
	// Setting names the variable.
	Setting string
	// Err is the cause; it matches one of the package's Err values.
	Err error
}

// Error returns "<setting>: <cause>".
func (e *Error) Error() string {
	if e.Setting == "" {
		return e.Err.Error()
	}
	return e.Setting + ": " + e.Err.Error()
}

// Unwrap returns the cause.
func (e *Error) Unwrap() error { return e.Err }

// ExitCode maps an error of Load (or of the Node's start) to the process
// exit code: ExitOK for nil, ExitUsage when err holds an *Error, else
// ExitRuntime.
func ExitCode(err error) int {
	if err == nil {
		return ExitOK
	}
	var e *Error
	if errors.As(err, &e) {
		return ExitUsage
	}
	return ExitRuntime
}

// Mode is the configuration mode chosen at boot from RURALZ_CONFIG:
// ModeFile and ModeOCI are file mode, ModeControl is Control mode.
type Mode uint8

// Configuration modes.
const (
	// ModeFile watches a rendered Bundle directory.
	ModeFile Mode = iota + 1
	// ModeOCI pulls signed Revisions from an OCI registry (oci://): OCI
	// file mode.
	ModeOCI
	// ModeControl follows the Control Stream (ruralz-control://).
	ModeControl
)

// String returns "file", "oci" or "control".
func (m Mode) String() string {
	switch m {
	case ModeFile:
		return "file"
	case ModeOCI:
		return "oci"
	case ModeControl:
		return "control"
	default:
		return fmt.Sprintf("Mode(%d)", uint8(m))
	}
}

// LogLevel is RURALZ_LOG_LEVEL.
type LogLevel string

// Log levels.
const (
	LogDebug LogLevel = "debug"
	LogInfo  LogLevel = "info"
	LogWarn  LogLevel = "warn"
	LogError LogLevel = "error"
)

// Slog returns the slog level for the telemetry logger factory.
func (l LogLevel) Slog() slog.Level {
	switch l {
	case LogDebug:
		return slog.LevelDebug
	case LogWarn:
		return slog.LevelWarn
	case LogError:
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

// Settings are the validated process settings. Paths are absolute and
// cleaned; an empty optional path is unset.
type Settings struct {
	// Mode is the configuration mode RURALZ_CONFIG selects.
	Mode Mode
	// Config is the rendered Bundle directory (RURALZ_CONFIG, made
	// absolute) in ModeFile. It need not exist yet: the watcher keeps
	// polling.
	Config string
	// ControlAddresses are the HOST:PORTs a ModeControl Node dials, replicas
	// or relays of Ruralz Control: one, or a second for when the first does
	// not serve the Node.
	ControlAddresses []string
	// DataDir is RURALZ_DATA_DIR (made absolute) or DefaultDataDir.
	DataDir string
	// LogLevel is RURALZ_LOG_LEVEL or DefaultLogLevel.
	LogLevel LogLevel
	// SecretRoot is RURALZ_SECRET_ROOT or DefaultSecretRoot.
	SecretRoot string
	// FetchAllow is RURALZ_FETCH_ALLOW verbatim, syntax-checked; pass it
	// to egress.ParseAllow.
	FetchAllow string
	// AdminTokenFile is RURALZ_ADMIN_TOKEN_FILE.
	AdminTokenFile string
	// AdminMetricsTokenFile is RURALZ_ADMIN_METRICS_TOKEN_FILE.
	AdminMetricsTokenFile string
	// AdminTLSDir is RURALZ_ADMIN_TLS_DIR.
	AdminTLSDir string
	// MACKeyFile is RURALZ_STATE_STORE_MAC_KEY_FILE.
	MACKeyFile string
	// MACKey is the content of MACKeyFile without one final newline, read
	// at start; unset without the setting. Its text forms are redacted.
	MACKey MACKey
	// Zone is RURALZ_ZONE, the Node's failure-zone name, empty without the
	// setting. The wiring passes it to the State Store Manager as
	// statestore.Deps.Zone: the State client compares it with the zone of
	// the server each call went to, from Gateway spec.stateStore.zones or
	// spec.stateStore.cache.zones, to label the call's duration same,
	// cross or unknown.
	Zone string
	// Region is RURALZ_REGION, the Region the Node runs in, by the names the
	// operator gives them, empty without the setting. The wiring passes it to
	// the snapshot compiler as compile.Deps.Region, which holds the
	// allowedRegions of each AIModel against it, and to the exchange pool as
	// exchange.Deps.Region, the CEL variable region
	// (docs/architecture/06-ai-llm-gateway.md "Data residency routing").
	Region string
	// BindLoopback is RURALZ_BIND_LOOPBACK=true: every client listener
	// and the admin port bind 127.0.0.1 and, where the host has IPv6, ::1,
	// one socket per address, instead of every interface
	// (docs/architecture/03-data-plane.md "Listeners and protocols").
	BindLoopback bool
	// TestMessages is RURALZ_TEST_MESSAGES=true: the event sources connect to no
	// broker, and POST /test/messages of the admin port gives them their messages
	// (docs/architecture/03-data-plane.md "Admin endpoints"). Only with
	// BindLoopback and in ModeFile.
	TestMessages bool
	// GeoIPDatabaseFile is RURALZ_GEOIP_DATABASE_FILE, the MaxMind-format
	// database of authz.geoip (docs/architecture/08-security-and-identity.md
	// "IP filtering and GeoIP"); the file need not exist yet, since the
	// database polls it, and "" without the setting.
	GeoIPDatabaseFile string
	// RevocationFile is RURALZ_REVOCATION_FILE, the revocation entries of a
	// Node in either file mode (docs/architecture/08-security-and-identity.md
	// "Revocation"), "" without the setting. The Node reads it at start and
	// refuses one it cannot use, since it would accept what the file
	// revokes.
	RevocationFile string
	// OCI is RURALZ_CONFIG's oci:// reference in ModeOCI: a tag polled or
	// a digest pinned.
	OCI signing.Reference
	// OCIPollInterval is RURALZ_OCI_POLL_INTERVAL, zero for the OCI
	// source's default, 60 s (target).
	OCIPollInterval time.Duration
	// RegistryAuthFile is RURALZ_REGISTRY_AUTH_FILE, "" without the
	// setting; RegistryCredentials is the file read at start in either
	// file mode, for OCI Revisions and policy artifacts, nil otherwise:
	// anonymous pulls.
	RegistryAuthFile    string
	RegistryCredentials *signing.Credentials
	// TrustPolicyFile is RURALZ_TRUST_POLICY_FILE, "" without the setting.
	TrustPolicyFile string
	// TrustPolicy is the trust policy file's content, loaded at start
	// (docs/architecture/08-security-and-identity.md "Signed Revisions and
	// Plugin artifacts"); nil without the setting, which is the empty
	// policy: every signed pull is refused.
	TrustPolicy *signing.TrustPolicyFile
	// EnrollmentTokenFile is RURALZ_ENROLLMENT_TOKEN_FILE, "" without the
	// setting. File mode only keeps it for the secret root rule.
	EnrollmentTokenFile string
	// Vault is the Node's Vault client settings, RURALZ_VAULT_*; nil
	// without RURALZ_VAULT_ADDR, and the Node then has no vault provider.
	Vault *VaultSettings
	// Unused names the set settings the configuration mode does not use,
	// which the Node logs at warn.
	Unused []string
}

// ProtectedPath is a process setting whose path the secret root must not
// contain.
type ProtectedPath struct {
	// Setting names the variable.
	Setting string
	// Path is the effective absolute path.
	Path string
}

// Protected returns every set protected path, including the effective
// data directory, in a fixed order: the files and directories that hold
// the Node's own secrets, which a secretRef must never read
// (docs/architecture/08-security-and-identity.md "Secrets", rule 5). The
// secret resolver repeats the check.
func (s *Settings) Protected() []ProtectedPath {
	out := make([]ProtectedPath, 0, 11)
	for _, p := range append([]ProtectedPath{
		{EnvDataDir, s.DataDir},
		{EnvAdminTLSDir, s.AdminTLSDir},
		{EnvAdminTokenFile, s.AdminTokenFile},
		{EnvAdminMetricsTokenFile, s.AdminMetricsTokenFile},
		{EnvStateStoreMACKeyFile, s.MACKeyFile},
		{EnvEnrollmentTokenFile, s.EnrollmentTokenFile},
		{EnvRegistryAuthFile, s.RegistryAuthFile},
	}, protectedVault(s.Vault)...) {
		if p.Path != "" {
			out = append(out, p)
		}
	}
	return out
}

// Arguments refuses every command-line argument (os.Args[1:]), as ruralzd
// takes none, with an *Error that wraps ErrUsage. It reads nothing else, so
// no Node starts with one, whatever its environment says. ruralzd writes
// Usage for it, in which ruralz test run looks for RURALZ_TEST_MESSAGES
// before it relies on that setting (docs/reference/01-cli-and-api-surface.md
// "Local ruralzd launched by the CLI").
func Arguments(args []string) error {
	if len(args) > 0 {
		return &Error{Err: fmt.Errorf("%w (got %q)", ErrUsage, args[0])}
	}
	return nil
}

// Load parses the command-line arguments (os.Args[1:]) and the settings
// read through lookupEnv (nil selects os.LookupEnv), and reads the MAC key
// file, the trust policy file and, in OCI file mode, the registry
// credentials; ctx bounds parsing the trust policy file. An empty variable
// counts as unset. Any argument is a usage error reported alone; otherwise
// every invalid setting is reported, joined, as *Error values.
func Load(ctx context.Context, args []string, lookupEnv func(string) (string, bool)) (Settings, error) {
	if err := Arguments(args); err != nil {
		return Settings{}, err
	}
	if lookupEnv == nil {
		lookupEnv = os.LookupEnv
	}
	get := func(name string) string {
		v, _ := lookupEnv(name)
		return v
	}
	l := loader{}
	s := Settings{
		Mode:       ModeFile,
		DataDir:    DefaultDataDir,
		LogLevel:   DefaultLogLevel,
		SecretRoot: DefaultSecretRoot,
	}
	s.Config, s.OCI, s.ControlAddresses = l.config(get(EnvConfig))
	switch {
	case !s.OCI.Digest.IsZero() || s.OCI.Tag != "":
		s.Mode = ModeOCI
	case len(s.ControlAddresses) > 0:
		s.Mode = ModeControl
	}
	if v := get(EnvDataDir); v != "" {
		s.DataDir = l.makeAbs(EnvDataDir, v)
	}
	if v := get(EnvLogLevel); v != "" {
		s.LogLevel = l.logLevel(v)
	}
	if v := get(EnvSecretRoot); v != "" {
		s.SecretRoot = l.absolute(EnvSecretRoot, v)
	}
	if v := get(EnvFetchAllow); v != "" {
		l.fetchAllow(v)
		s.FetchAllow = v
	}
	if v := get(EnvZone); v != "" {
		s.Zone = l.place(EnvZone, v, ErrZone)
	}
	if v := get(EnvRegion); v != "" {
		s.Region = l.place(EnvRegion, v, ErrRegion)
	}
	if v := get(EnvBindLoopback); v != "" {
		s.BindLoopback = l.boolean(EnvBindLoopback, v)
	}
	if v := get(EnvTestMessages); v != "" {
		s.TestMessages = l.boolean(EnvTestMessages, v)
	}
	if s.TestMessages && !s.BindLoopback {
		l.fail(EnvTestMessages, ErrTestMessagesLoopback)
	}
	if s.TestMessages && s.Mode != ModeFile {
		l.fail(EnvTestMessages, ErrTestMessagesSource)
	}
	s.AdminTokenFile = l.absolute(EnvAdminTokenFile, get(EnvAdminTokenFile))
	s.AdminMetricsTokenFile = l.absolute(EnvAdminMetricsTokenFile, get(EnvAdminMetricsTokenFile))
	s.AdminTLSDir = l.absolute(EnvAdminTLSDir, get(EnvAdminTLSDir))
	s.MACKeyFile = l.absolute(EnvStateStoreMACKeyFile, get(EnvStateStoreMACKeyFile))
	s.GeoIPDatabaseFile = l.absolute(EnvGeoIPDatabaseFile, get(EnvGeoIPDatabaseFile))
	s.RevocationFile = l.revocationFile(get(EnvRevocationFile), get(EnvConfig))
	s.TrustPolicyFile = l.absolute(EnvTrustPolicyFile, get(EnvTrustPolicyFile))
	s.TrustPolicy = l.trustPolicy(ctx, s.TrustPolicyFile, get(EnvConfig))
	s.OCIPollInterval = l.ociPollInterval(get(EnvOCIPollInterval))
	s.RegistryAuthFile = l.absolute(EnvRegistryAuthFile, get(EnvRegistryAuthFile))
	if s.Mode != ModeControl && s.RegistryAuthFile != "" {
		creds, err := signing.ReadCredentialFile(s.RegistryAuthFile)
		if err != nil {
			l.fail(EnvRegistryAuthFile, err)
		}
		s.RegistryCredentials = creds
	}
	// In both file modes the trust policy file's plugins member and the
	// registry credentials serve the policy artifacts of authz.opa and
	// authz.cedar; the poll interval serves OCI file mode alone.
	unused := []string{EnvEnrollmentTokenFile, EnvOCIPollInterval}
	switch s.Mode {
	case ModeFile:
	case ModeOCI:
		unused = []string{EnvEnrollmentTokenFile}
	case ModeControl:
		// A Control-mode Node pulls through Ruralz Control's relay.
		unused = []string{EnvRegistryAuthFile, EnvOCIPollInterval}
	}
	for _, name := range unused {
		if get(name) != "" {
			s.Unused = append(s.Unused, name)
		}
	}
	if v := get(EnvEnrollmentTokenFile); s.Mode == ModeControl {
		s.EnrollmentTokenFile = l.absolute(EnvEnrollmentTokenFile, v)
	} else if v != "" {
		// File mode reads no token file, but still refuses one inside the
		// secret root, where a secretRef could name it.
		s.EnrollmentTokenFile = l.makeAbs(EnvEnrollmentTokenFile, v)
	}
	s.Vault = vault.ParseSettings(get, l.fail)
	if s.SecretRoot != "" {
		for _, p := range s.Protected() {
			if within(p.Path, s.SecretRoot) {
				l.fail(p.Setting, fmt.Errorf("%w: %s=%s is %s=%s or inside it",
					ErrInsideSecretRoot, p.Setting, p.Path, EnvSecretRoot, s.SecretRoot))
			}
		}
	}
	if s.MACKeyFile != "" {
		key, err := readMACKey(s.MACKeyFile)
		if err != nil {
			l.fail(EnvStateStoreMACKeyFile, err)
		}
		s.MACKey = key
	}
	if err := errors.Join(l.errs...); err != nil {
		clear(s.MACKey.b)
		return Settings{}, err
	}
	return s, nil
}

// loader collects the errors of one Load.
type loader struct {
	errs []error
}

func (l *loader) fail(setting string, err error) {
	l.errs = append(l.errs, &Error{Setting: setting, Err: err})
}

// config parses RURALZ_CONFIG: a path selects file mode and returns the
// path; oci:// selects OCI file mode and returns its reference, a tag
// polled or a digest pinned; ruralz-control:// selects Control mode and
// returns the addresses to dial; any other URL is refused. Only the scheme
// is echoed in errors.
func (l *loader) config(v string) (path string, ref signing.Reference, control []string) {
	if v == "" {
		l.fail(EnvConfig, fmt.Errorf("%w; set it to a rendered Bundle directory, an oci:// reference or a ruralz-control:// address", ErrRequired))
		return "", signing.Reference{}, nil
	}
	if scheme, ok := urlScheme(v); ok {
		switch strings.ToLower(scheme) {
		case "oci":
			ref, err := signing.ParseReference(v[len(scheme)+len("://"):])
			if err != nil {
				l.fail(EnvConfig, fmt.Errorf("%w: %w", ErrOCIReference, err))
				return "", signing.Reference{}, nil
			}
			return "", ref, nil
		case schemeControl:
			list, err := controlAddresses(v[len(scheme)+len("://"):])
			if err != nil {
				l.fail(EnvConfig, fmt.Errorf("%w: %w", ErrControlAddress, err))
				return "", signing.Reference{}, nil
			}
			return "", signing.Reference{}, list
		default:
			l.fail(EnvConfig, fmt.Errorf("%w: scheme %q", ErrSource, scheme))
		}
		return "", signing.Reference{}, nil
	}
	return l.makeAbs(EnvConfig, v), signing.Reference{}, nil
}

// schemeControl is the scheme of Control mode.
const schemeControl = "ruralz-control"

// controlAddresses checks what follows ruralz-control://: one HOST:PORT, or
// two that differ, a comma between them.
func controlAddresses(v string) ([]string, error) {
	list := strings.Split(v, ",")
	if len(list) > 2 {
		return nil, fmt.Errorf("it names %d addresses, and a Node takes two at most", len(list))
	}
	for i, one := range list {
		address, err := controlAddress(one)
		switch {
		case err != nil && i > 0:
			return nil, fmt.Errorf("its second address: %w", err)
		case err != nil:
			return nil, err
		}
		list[i] = address
	}
	if len(list) == 2 && strings.EqualFold(list[0], list[1]) {
		return nil, errors.New("its two addresses are the same")
	}
	return list, nil
}

// controlAddress checks the HOST:PORT of a ruralz-control:// address: a
// host name or IP address, an IPv6 one in brackets, and a port from 1 to
// 65535, with no path, query or user.
func controlAddress(v string) (string, error) {
	host, port, err := net.SplitHostPort(v)
	if err != nil {
		return "", errors.New("it needs a host and a port, an IPv6 address in brackets")
	}
	if host == "" || strings.ContainsFunc(host, func(r rune) bool { return r <= ' ' || r > '~' || strings.ContainsRune("/?#@[]\\", r) }) {
		return "", errors.New("its host is not a host name or IP address")
	}
	n, err := strconv.ParseUint(port, 10, 16)
	if err != nil || n == 0 {
		return "", errors.New("its port is not a number from 1 to 65535")
	}
	return net.JoinHostPort(host, strconv.FormatUint(n, 10)), nil
}

// ociPollInterval parses RURALZ_OCI_POLL_INTERVAL: a Go duration from
// 10s to 1h, "" for the default of the OCI source.
func (l *loader) ociPollInterval(v string) time.Duration {
	if v == "" {
		return 0
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < 10*time.Second || d > time.Hour {
		l.fail(EnvOCIPollInterval, fmt.Errorf("%w, got %q", ErrOCIPollInterval, v))
		return 0
	}
	return d
}

// urlScheme returns the scheme of v when v starts with an RFC 3986
// scheme followed by "://".
func urlScheme(v string) (string, bool) {
	scheme, _, ok := strings.Cut(v, "://")
	if !ok || scheme == "" {
		return "", false
	}
	for i := range len(scheme) {
		c := scheme[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z':
		case i > 0 && (c >= '0' && c <= '9' || c == '+' || c == '-' || c == '.'):
		default:
			return "", false
		}
	}
	return scheme, true
}

// logLevel parses RURALZ_LOG_LEVEL; the four names are lowercase.
func (l *loader) logLevel(v string) LogLevel {
	switch lv := LogLevel(v); lv {
	case LogDebug, LogInfo, LogWarn, LogError:
		return lv
	}
	l.fail(EnvLogLevel, fmt.Errorf("%w, got %q", ErrLogLevel, v))
	return ""
}

// trustPolicy loads the trust policy file at path, nil for "". A
// Control-mode Node (config with the ruralz-control:// scheme) takes its
// trust policies from anchor sets and refuses the setting; a file that
// cannot be read or used refuses start.
func (l *loader) trustPolicy(ctx context.Context, path, config string) *signing.TrustPolicyFile {
	if path == "" {
		return nil
	}
	if controlMode(config) {
		l.fail(EnvTrustPolicyFile, ErrTrustPolicyControlMode)
		return nil
	}
	tp, err := signing.LoadTrustPolicyFile(ctx, path)
	if err != nil {
		l.fail(EnvTrustPolicyFile, err)
		return nil
	}
	return tp
}

// controlMode reports whether config, RURALZ_CONFIG, has the
// ruralz-control:// scheme.
func controlMode(config string) bool {
	scheme, ok := urlScheme(config)
	return ok && strings.EqualFold(scheme, schemeControl)
}

// revocationFile checks RURALZ_REVOCATION_FILE, an absolute path, which a
// Control-mode Node refuses: its list is its Cluster's signed feed, and an
// entry the operator believes in force there must not be ignored.
func (l *loader) revocationFile(path, config string) string {
	if path != "" && controlMode(config) {
		l.fail(EnvRevocationFile, ErrRevocationFileControlMode)
		return ""
	}
	return l.absolute(EnvRevocationFile, path)
}

// absolute requires an absolute path and cleans it; "" stays "".
func (l *loader) absolute(setting, v string) string {
	if v == "" {
		return ""
	}
	if !filepath.IsAbs(v) {
		l.fail(setting, fmt.Errorf("%w: %q", ErrNotAbsolute, v))
		return ""
	}
	return filepath.Clean(v)
}

// makeAbs makes a path absolute against the working directory, like
// ruralz node drain does for --data-dir.
func (l *loader) makeAbs(setting, v string) string {
	p, err := filepath.Abs(v)
	if err != nil {
		l.fail(setting, fmt.Errorf("%w: %w", ErrNotAbsolute, err))
		return ""
	}
	return p
}

// fetchAllow checks RURALZ_FETCH_ALLOW with egress.ParseAllow's grammar:
// comma-separated entries, blanks trimmed, each an IP address or CIDR
// prefix without a zone, or env-proxy. A value of only blanks allows
// nothing.
func (l *loader) fetchAllow(v string) {
	if strings.TrimSpace(v) == "" {
		return
	}
	for i, raw := range strings.Split(v, ",") {
		e := strings.TrimSpace(raw)
		if err := checkAllowEntry(e); err != nil {
			l.fail(EnvFetchAllow, fmt.Errorf("%w %d (%q): %w", ErrFetchAllow, i+1, echo(e), err))
		}
	}
}

// maxPlace bounds a RURALZ_ZONE and a RURALZ_REGION value.
const maxPlace = 63

// place checks RURALZ_ZONE and RURALZ_REGION, each 1 to 63 characters from
// [a-z0-9-] (pack section 2): the form of the zone of each State Store zone
// map entry, so the State client can find the Node's zone among them, and
// the form of each entry of an AIModel's allowedRegions, so a Region that
// passes here can be in them. Any other value is form.
func (l *loader) place(setting, v string, form error) string {
	ok := len(v) <= maxPlace
	for i := 0; ok && i < len(v); i++ {
		c := v[i]
		ok = c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-'
	}
	if !ok {
		l.fail(setting, fmt.Errorf("%w, got %q", form, echo(v)))
		return ""
	}
	return v
}

// boolean parses RURALZ_BIND_LOOPBACK and RURALZ_TEST_MESSAGES: true or false
// as pack section 2 spells them; any other value, another case included,
// refuses start.
func (l *loader) boolean(setting, v string) bool {
	switch v {
	case "true":
		return true
	case "false":
		return false
	}
	l.fail(setting, fmt.Errorf("%w, got %q", ErrBool, echo(v)))
	return false
}

// envProxyEntry opts Bundle fetches into the proxy variables.
const envProxyEntry = "env-proxy"

// checkAllowEntry checks one allow-list entry.
func checkAllowEntry(e string) error {
	switch {
	case e == envProxyEntry:
		return nil
	case e == "":
		return errors.New("empty entry")
	case strings.Contains(e, "%"):
		return errors.New("addresses with a zone are not allowed")
	case strings.Contains(e, "/"):
		if _, err := netip.ParsePrefix(e); err != nil {
			return errors.New("not a CIDR prefix")
		}
	default:
		if _, err := netip.ParseAddr(e); err != nil {
			return errors.New("not an IP address, a CIDR prefix or " + envProxyEntry)
		}
	}
	return nil
}

// echo bounds an entry quoted in an error.
func echo(e string) string {
	const maxEcho = 64
	if len(e) > maxEcho {
		return e[:maxEcho] + "..."
	}
	return e
}
