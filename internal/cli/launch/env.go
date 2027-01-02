// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package launch

import (
	"strings"
)

// Process settings the launcher sets or removes (docs/_meta/foundation-pack.md
// section 2, "Process settings").
//
//nolint:gosec // G101: environment variable names, not credentials.
const (
	envConfig            = "RURALZ_CONFIG"
	envDataDir           = "RURALZ_DATA_DIR"
	envAdminTokenFile    = "RURALZ_ADMIN_TOKEN_FILE"
	envBindLoopback      = "RURALZ_BIND_LOOPBACK"
	envTestMessages      = "RURALZ_TEST_MESSAGES"
	envSecretRoot        = "RURALZ_SECRET_ROOT"
	envFetchAllow        = "RURALZ_FETCH_ALLOW"
	envAdminTLSDir       = "RURALZ_ADMIN_TLS_DIR"
	envAdminMetricsToken = "RURALZ_ADMIN_METRICS_TOKEN_FILE"
	// EnvTrustPolicyFile is the trust policy file setting, which ruralz dev
	// run points at its warn copy (signing.WarnPlugins).
	EnvTrustPolicyFile = "RURALZ_TRUST_POLICY_FILE"
)

// loopbackFetchAllow is the RURALZ_FETCH_ALLOW the child gets when the
// CLI's environment leaves it unset or empty, so a Bundle reaches local
// mocks.
const loopbackFetchAllow = "127.0.0.0/8,::1"

// FetchAllow returns the RURALZ_FETCH_ALLOW under which a command that calls
// what a Bundle names does so itself, as ruralz ai calibrate does: the one the
// child gets, so the command reaches what the child would.
func FetchAllow(lookupEnv func(string) (string, bool)) string {
	if v, ok := lookupEnv(envFetchAllow); ok && v != "" {
		return v
	}
	return loopbackFetchAllow
}

// Settings are what one child has in its environment beside the paths of its
// Workspace (environment).
type Settings struct {
	// SecretRoot sets RURALZ_SECRET_ROOT to the private secret root of the
	// Workspace, for a launch with secret overrides. Without it the CLI's own
	// applies.
	SecretRoot bool
	// TrustPolicy is the RURALZ_TRUST_POLICY_FILE, "" for the CLI's own.
	TrustPolicy string
	// TestMessages sets RURALZ_TEST_MESSAGES=true, with which the child's event
	// sources connect to no broker and take the messages that Admin.TestMessage
	// gives them; Supervisor.Start starts none that would ignore it. Without it no
	// child has the setting, whatever the CLI's environment says.
	TestMessages bool
}

// environment returns the child's environment
// (docs/reference/01-cli-and-api-surface.md "Local ruralzd launched by the
// CLI", Environment): the CLI's environ, in os.Environ form, with
// RURALZ_CONFIG, RURALZ_DATA_DIR, RURALZ_ADMIN_TOKEN_FILE and
// RURALZ_BIND_LOOPBACK=true set from ws, what s says, RURALZ_FETCH_ALLOW set to
// 127.0.0.0/8,::1 when environ leaves it unset or empty, and
// RURALZ_ADMIN_TLS_DIR and RURALZ_ADMIN_METRICS_TOKEN_FILE removed.
// Everything else passes through, RURALZ_LOG_LEVEL, RURALZ_REGION, without
// which the child serves no AIModel with allowedRegions, RURALZ_SECRET_*,
// RURALZ_STATE_STORE_URL and RURALZ_STATE_STORE_MAC_KEY_FILE included. An entry
// the launcher sets replaces every entry of that name.
func environment(environ []string, ws *Workspace, s Settings) []string {
	set := []string{
		envConfig + "=" + ws.Config(),
		envDataDir + "=" + ws.DataDir(),
		envAdminTokenFile + "=" + ws.TokenFile(),
		envBindLoopback + "=true",
	}
	drop := map[string]bool{
		envConfig: true, envDataDir: true, envAdminTokenFile: true, envBindLoopback: true,
		envTestMessages: true, envAdminTLSDir: true, envAdminMetricsToken: true,
	}
	if s.TestMessages {
		set = append(set, envTestMessages+"=true")
	}
	if s.SecretRoot {
		set = append(set, envSecretRoot+"="+ws.SecretRoot())
		drop[envSecretRoot] = true
	}
	if s.TrustPolicy != "" {
		set = append(set, EnvTrustPolicyFile+"="+s.TrustPolicy)
		drop[EnvTrustPolicyFile] = true
	}
	if v, ok := lookup(environ, envFetchAllow); !ok || v == "" {
		set = append(set, envFetchAllow+"="+loopbackFetchAllow)
		drop[envFetchAllow] = true
	}
	out := make([]string, 0, len(environ)+len(set))
	for _, kv := range environ {
		if drop[name(kv)] {
			continue
		}
		out = append(out, kv)
	}
	return append(out, set...)
}

// name returns the name of an environ entry; a leading '=' belongs to the
// name, as in Windows "=C:" entries.
func name(kv string) string {
	if i := strings.IndexByte(kv[min(1, len(kv)):], '='); i >= 0 {
		return kv[:i+min(1, len(kv))]
	}
	return kv
}

// Lookup returns the value of the first entry named key in environ, an
// os.Environ list, as the process environment reads it.
func Lookup(environ []string, key string) (string, bool) { return lookup(environ, key) }

// lookup returns the value of the first entry named key in environ, as
// the process environment reads it.
func lookup(environ []string, key string) (string, bool) {
	for _, kv := range environ {
		if name(kv) == key && len(kv) > len(key) {
			return kv[len(key)+1:], true
		}
	}
	return "", false
}
