// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package setting

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/ravindu-rev/ruralz/api/schema"
	"github.com/ravindu-rev/ruralz/internal/egress"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/nodedir"
	"github.com/ravindu-rev/ruralz/internal/secret/vault"
	"github.com/ravindu-rev/ruralz/internal/signing"
)

// env is a fake environment for Load.
type env map[string]string

func (e env) lookup(name string) (string, bool) {
	v, ok := e[name]
	return v, ok
}

// fixture is a temporary layout: a secret root, a data dir beside it and
// valid key files.
type fixture struct {
	base, root, data, key string
}

// macKeyBytes is a 32-byte canary key.
const macKeyBytes = "CANARY-MAC-KEY-0123456789abcdef!"

func newFixture(t *testing.T) fixture {
	t.Helper()
	base := t.TempDir()
	f := fixture{
		base: base,
		root: filepath.Join(base, "etc", "ruralz"),
		data: filepath.Join(base, "var", "lib", "ruralz"),
		key:  filepath.Join(base, "keys", "mac.key"),
	}
	for _, d := range []string{f.root, f.data, filepath.Dir(f.key)} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(t, f.key, macKeyBytes, 0o600)
	return f
}

func writeFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

// base returns a valid environment for the fixture.
func (f fixture) env() env {
	return env{
		EnvConfig:     filepath.Join(f.base, "bundle"),
		EnvDataDir:    f.data,
		EnvSecretRoot: f.root,
	}
}

// with returns a copy of e with the given pairs set.
func (e env) with(kv ...string) env {
	out := env{}
	for k, v := range e {
		out[k] = v
	}
	for i := 0; i+1 < len(kv); i += 2 {
		out[kv[i]] = kv[i+1]
	}
	return out
}

// without returns a copy of e without the given names.
func (e env) without(names ...string) env {
	out := e.with()
	for _, n := range names {
		delete(out, n)
	}
	return out
}

// TestLoadValid covers every setting's valid form.
func TestLoadValid(t *testing.T) {
	f := newFixture(t)
	s, err := Load(t.Context(), nil, f.env().with(
		EnvLogLevel, "debug",
		EnvFetchAllow, " 127.0.0.1/32, ::1 ,env-proxy,10.0.0.0/8,::ffff:10.0.0.1",
		EnvAdminTokenFile, filepath.Join(f.base, "admin", "token"),
		EnvAdminMetricsTokenFile, filepath.Join(f.base, "admin", "metrics.token"),
		EnvAdminTLSDir, filepath.Join(f.base, "admin", "tls")+"/",
		EnvStateStoreMACKeyFile, f.key,
		EnvStateStoreURL, "redis://user:pw@127.0.0.1:6379",
		EnvZone, "eu-west-1a",
		EnvRegion, "eu-west-1",
		EnvBindLoopback, "true",
		EnvTestMessages, "true",
		EnvGeoIPDatabaseFile, filepath.Join(f.base, "geoip", ".", "GeoLite2-Country.mmdb"),
		EnvRevocationFile, filepath.Join(f.base, "revoked")+"//entries.json",
	).lookup)
	if err != nil {
		t.Fatal(err)
	}
	want := Settings{
		Mode:                  ModeFile,
		Config:                filepath.Join(f.base, "bundle"),
		DataDir:               f.data,
		LogLevel:              LogDebug,
		SecretRoot:            f.root,
		FetchAllow:            " 127.0.0.1/32, ::1 ,env-proxy,10.0.0.0/8,::ffff:10.0.0.1",
		AdminTokenFile:        filepath.Join(f.base, "admin", "token"),
		AdminMetricsTokenFile: filepath.Join(f.base, "admin", "metrics.token"),
		AdminTLSDir:           filepath.Join(f.base, "admin", "tls"),
		MACKeyFile:            f.key,
		Zone:                  "eu-west-1a",
		Region:                "eu-west-1",
		BindLoopback:          true,
		TestMessages:          true,
		GeoIPDatabaseFile:     filepath.Join(f.base, "geoip", "GeoLite2-Country.mmdb"),
		RevocationFile:        filepath.Join(f.base, "revoked", "entries.json"),
	}
	key := s.MACKey
	s.MACKey = MACKey{}
	if fmt.Sprintf("%#v", s) != fmt.Sprintf("%#v", want) {
		t.Fatalf("Load =\n%#v\nwant\n%#v", s, want)
	}
	if string(key.Bytes()) != macKeyBytes || key.Len() != 32 || !key.IsSet() {
		t.Fatalf("MAC key not read (len %d)", key.Len())
	}
}

// TestLoadDefaults covers the defaults: only RURALZ_CONFIG set; relative
// paths of RURALZ_CONFIG and RURALZ_DATA_DIR are made absolute.
func TestLoadDefaults(t *testing.T) {
	s, err := Load(t.Context(), nil, env{EnvConfig: "/srv/bundle"}.lookup)
	if err != nil {
		t.Fatal(err)
	}
	if s.Mode != ModeFile || s.Config != "/srv/bundle" || s.DataDir != DefaultDataDir ||
		s.LogLevel != LogInfo || s.SecretRoot != DefaultSecretRoot || s.MACKey.IsSet() ||
		s.FetchAllow != "" || s.Unused != nil || s.AdminTokenFile != "" || s.Zone != "" || s.Region != "" || s.BindLoopback || s.TestMessages ||
		s.GeoIPDatabaseFile != "" || s.RevocationFile != "" {
		t.Fatalf("Load = %+v", s)
	}
	if DefaultDataDir != nodedir.DefaultRoot {
		t.Errorf("DefaultDataDir %q != nodedir.DefaultRoot %q", DefaultDataDir, nodedir.DefaultRoot)
	}
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	s, err = Load(t.Context(), []string{}, env{EnvConfig: "bundle/./x", EnvDataDir: "data", EnvLogLevel: ""}.lookup)
	if err != nil {
		t.Fatal(err)
	}
	if s.Config != filepath.Join(wd, "bundle", "x") || s.DataDir != filepath.Join(wd, "data") || s.LogLevel != LogInfo {
		t.Fatalf("Load = %+v", s)
	}
}

// TestLoadExit2 is the settings table of every exit-2 case.
func TestLoadExit2(t *testing.T) {
	f := newFixture(t)
	good := f.env()
	short := filepath.Join(f.base, "keys", "short.key")
	writeFile(t, short, macKeyBytes[:31], 0o600)
	empty := filepath.Join(f.base, "keys", "empty.key")
	writeFile(t, empty, "", 0o600)
	long := filepath.Join(f.base, "keys", "long.key")
	writeFile(t, long, strings.Repeat("k", MaxMACKeyBytes+1), 0o600)
	maxKey := filepath.Join(f.base, "keys", "max.key")
	writeFile(t, maxKey, strings.Repeat("k", MaxMACKeyBytes), 0o600)
	groupReadable := filepath.Join(f.base, "keys", "group.key")
	writeFile(t, groupReadable, macKeyBytes, 0o640)
	otherReadable := filepath.Join(f.base, "keys", "other.key")
	writeFile(t, otherReadable, macKeyBytes, 0o604)
	groupExec := filepath.Join(f.base, "keys", "gx.key")
	writeFile(t, groupExec, macKeyBytes, 0o610)
	readOnly := filepath.Join(f.base, "keys", "ro.key")
	writeFile(t, readOnly, macKeyBytes, 0o400)
	insideKey := filepath.Join(f.root, "mac.key")
	writeFile(t, insideKey, macKeyBytes, 0o600)
	linkToGroup := filepath.Join(f.base, "keys", "link.key")
	if err := os.Symlink(groupReadable, linkToGroup); err != nil {
		t.Fatal(err)
	}
	registryAuth := filepath.Join(f.base, "config.json")
	writeFile(t, registryAuth, `{"auths": {"registry.example": {"auth": "dXNlcjpwYXNz"}}}`, 0o600)
	insideAuth := filepath.Join(f.root, "config.json")
	writeFile(t, insideAuth, `{"auths": {"registry.example": {"auth": "dXNlcjpwYXNz"}}}`, 0o600)
	trustPolicy := filepath.Join(f.base, "trust.yaml")
	writeFile(t, trustPolicy, "environment: prod\nplugins: {mode: warn}\n", 0o600)
	badTrustPolicy := filepath.Join(f.base, "bad-trust.yaml")
	writeFile(t, badTrustPolicy, "environment: prod\nregistry: example.com\n", 0o600)
	linkToGood := filepath.Join(f.base, "keys", "goodlink.key")
	if err := os.Symlink(f.key, linkToGood); err != nil {
		t.Fatal(err)
	}
	unix := runtime.GOOS != "windows"
	// A FIFO without a writer: a blocking open would hang the start.
	fifo := filepath.Join(f.base, "keys", "fifo.key")
	hasFIFO := unix && mkfifo(t, fifo)
	// A 0600 key owned by another account, which could rewrite it.
	foreign := filepath.Join(f.base, "keys", "foreign.key")
	writeFile(t, foreign, macKeyBytes, 0o600)
	canChown := unix && os.Geteuid() == 0
	if canChown {
		if err := os.Chown(foreign, 65534, 65534); err != nil {
			// A user namespace that does not map uid 65534 (rootless
			// containers, unshare -r) refuses the chown; skip only the
			// foreign-owner case, as nodedir's TestOpenRejectsForeignOwner
			// does.
			t.Logf("chown %s: %v: skipping the foreign-owner case", foreign, err)
			canChown = false
		}
	}
	// A data dir reached through a link into the secret root.
	linkedData := filepath.Join(f.base, "linked-data")
	if err := os.Symlink(filepath.Join(f.root, "data"), linkedData); err != nil {
		t.Fatal(err)
	}
	// The same with an existing target, and a relative dangling chain.
	if err := os.Mkdir(filepath.Join(f.root, "data2"), 0o700); err != nil {
		t.Fatal(err)
	}
	linkedData2 := filepath.Join(f.base, "linked-data2")
	if err := os.Symlink(filepath.Join(f.root, "data2"), linkedData2); err != nil {
		t.Fatal(err)
	}
	chain := filepath.Join(f.base, "chain")
	if err := os.Symlink("linked-data", chain); err != nil {
		t.Fatal(err)
	}
	loop := filepath.Join(f.base, "loop")
	if err := os.Symlink("loop", loop); err != nil {
		t.Fatal(err)
	}
	// A secret root reached through a link that contains the data dir.
	linkedRoot := filepath.Join(f.base, "linked-root")
	if err := os.Symlink(filepath.Dir(f.data), linkedRoot); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name    string
		args    []string
		env     env
		setting string // "" for a usage error or when ok
		want    error  // nil: Load succeeds
		msg     string // substring of the error text
		skip    bool
	}{
		// Any argument.
		{name: "positional argument", args: []string{"serve"}, env: good, want: ErrUsage, msg: `got "serve"`},
		{name: "flag", args: []string{"-h"}, env: good, want: ErrUsage, msg: "no arguments or flags"},
		// RURALZ_CONFIG.
		{name: "config unset", env: good.without(EnvConfig), setting: EnvConfig, want: ErrRequired},
		{name: "config empty", env: good.with(EnvConfig, ""), setting: EnvConfig, want: ErrRequired},
		// RURALZ_CONFIG with oci:// selects OCI file mode and names a tag or
		// a digest (docs/operations/01-deployment-topologies.md "T1 and T2").
		{name: "config oci tag", env: good.with(EnvConfig, "oci://registry.example/bundles/shop:1"), want: nil},
		{name: "config OCI uppercase", env: good.with(EnvConfig, "OCI://registry.example/x:prod"), want: nil},
		{name: "config oci digest", env: good.with(EnvConfig, "oci://registry.example:5000/x@sha256:"+strings.Repeat("ab", 32)), want: nil},
		{name: "config oci without tag or digest", env: good.with(EnvConfig, "oci://registry.example/x"), setting: EnvConfig, want: ErrOCIReference},
		{name: "config oci without repository", env: good.with(EnvConfig, "oci://registry.example"), setting: EnvConfig, want: ErrOCIReference},
		{name: "config oci display-form digest", env: good.with(EnvConfig, "oci://registry.example/x@rev-0123456789ab"), setting: EnvConfig, want: ErrOCIReference},
		// RURALZ_CONFIG with ruralz-control:// selects Control mode and
		// names the address to dial (docs/architecture/04-control-plane-and-gitops.md
		// "Node process configuration").
		{name: "config control", env: good.with(EnvConfig, "ruralz-control://control.example:8091"), want: nil},
		{name: "config control uppercase scheme", env: good.with(EnvConfig, "RURALZ-CONTROL://control.example:8091"), want: nil},
		{name: "config control IPv6", env: good.with(EnvConfig, "ruralz-control://[2001:db8::1]:8091"), want: nil},
		{name: "config control without a port", env: good.with(EnvConfig, "ruralz-control://control.example"), setting: EnvConfig, want: ErrControlAddress, msg: "a host and a port"},
		{name: "config control without a host", env: good.with(EnvConfig, "ruralz-control://:8091"), setting: EnvConfig, want: ErrControlAddress, msg: "its host"},
		{name: "config control empty", env: good.with(EnvConfig, "ruralz-control://"), setting: EnvConfig, want: ErrControlAddress},
		{name: "config control with a path", env: good.with(EnvConfig, "ruralz-control://control.example:8091/prod"), setting: EnvConfig, want: ErrControlAddress, msg: "its port"},
		{name: "config control with a user", env: good.with(EnvConfig, "ruralz-control://user@control.example:8091"), setting: EnvConfig, want: ErrControlAddress, msg: "its host"},
		{name: "config control port 0", env: good.with(EnvConfig, "ruralz-control://control.example:0"), setting: EnvConfig, want: ErrControlAddress, msg: "from 1 to 65535"},
		{name: "config control port above 65535", env: good.with(EnvConfig, "ruralz-control://control.example:65536"), setting: EnvConfig, want: ErrControlAddress, msg: "from 1 to 65535"},
		{name: "config control with a second address", env: good.with(EnvConfig, "ruralz-control://relay.example:8091,control.example:8091"), want: nil},
		{name: "config control with a second port", env: good.with(EnvConfig, "ruralz-control://control.example:8091,control.example:9091"), want: nil},
		{name: "config control with three addresses", env: good.with(EnvConfig, "ruralz-control://a.example:8091,b.example:8091,c.example:8091"), setting: EnvConfig, want: ErrControlAddress, msg: "names 3 addresses, and a Node takes two at most"},
		{name: "config control with one address twice", env: good.with(EnvConfig, "ruralz-control://control.example:8091,CONTROL.example:08091"), setting: EnvConfig, want: ErrControlAddress, msg: "its two addresses are the same"},
		{name: "config control with an empty second address", env: good.with(EnvConfig, "ruralz-control://control.example:8091,"), setting: EnvConfig, want: ErrControlAddress, msg: "its second address: it needs a host and a port"},
		{name: "config control with a scheme at the second address", env: good.with(EnvConfig, "ruralz-control://relay.example:8091,ruralz-control://control.example:8091"), setting: EnvConfig, want: ErrControlAddress, msg: "its second address"},
		{name: "config control with a space before the second address", env: good.with(EnvConfig, "ruralz-control://relay.example:8091, control.example:8091"), setting: EnvConfig, want: ErrControlAddress, msg: "its second address: its host"},
		{name: "config control with a bad first address of two", env: good.with(EnvConfig, "ruralz-control://relay.example,control.example:8091"), setting: EnvConfig, want: ErrControlAddress, msg: "address, or two with a comma between them: it needs a host and a port"},
		{name: "enrollment token relative in Control mode", env: good.with(EnvConfig, "ruralz-control://control.example:8091", EnvEnrollmentTokenFile, "enroll.token"), setting: EnvEnrollmentTokenFile, want: ErrNotAbsolute},
		{name: "enrollment token inside root in Control mode", env: good.with(EnvConfig, "ruralz-control://control.example:8091", EnvEnrollmentTokenFile, filepath.Join(f.root, "enroll")), setting: EnvEnrollmentTokenFile, want: ErrInsideSecretRoot},
		// RURALZ_OCI_POLL_INTERVAL: a duration from 10s to 1h.
		{name: "oci poll interval 10s", env: good.with(EnvConfig, "oci://registry.example/x:prod", EnvOCIPollInterval, "10s"), want: nil},
		{name: "oci poll interval 1h", env: good.with(EnvConfig, "oci://registry.example/x:prod", EnvOCIPollInterval, "1h"), want: nil},
		{name: "oci poll interval 9s", env: good.with(EnvConfig, "oci://registry.example/x:prod", EnvOCIPollInterval, "9s"), setting: EnvOCIPollInterval, want: ErrOCIPollInterval, msg: `"9s"`},
		{name: "oci poll interval over an hour", env: good.with(EnvConfig, "oci://registry.example/x:prod", EnvOCIPollInterval, "61m"), setting: EnvOCIPollInterval, want: ErrOCIPollInterval},
		{name: "oci poll interval without a unit", env: good.with(EnvConfig, "oci://registry.example/x:prod", EnvOCIPollInterval, "60"), setting: EnvOCIPollInterval, want: ErrOCIPollInterval},
		// RURALZ_REGISTRY_AUTH_FILE: an absolute path read at start in OCI
		// file mode.
		{name: "registry auth file", env: good.with(EnvConfig, "oci://registry.example/x:prod", EnvRegistryAuthFile, registryAuth), want: nil},
		{name: "registry auth file relative", env: good.with(EnvConfig, "oci://registry.example/x:prod", EnvRegistryAuthFile, "config.json"), setting: EnvRegistryAuthFile, want: ErrNotAbsolute},
		{name: "registry auth file unreadable", env: good.with(EnvConfig, "oci://registry.example/x:prod", EnvRegistryAuthFile, filepath.Join(f.base, "none", "config.json")), setting: EnvRegistryAuthFile, want: signing.ErrCredentialFile},
		{name: "config https", env: good.with(EnvConfig, "https://example.com/bundle"), setting: EnvConfig, want: ErrSource, msg: `scheme "https"`},
		{name: "config file URL", env: good.with(EnvConfig, "file:///srv/bundle"), setting: EnvConfig, want: ErrSource},
		{name: "config path with ://", env: good.with(EnvConfig, "/srv/a://b"), want: nil},
		{name: "config odd scheme chars", env: good.with(EnvConfig, "1x://b"), want: nil},
		// RURALZ_LOG_LEVEL.
		{name: "log level trace", env: good.with(EnvLogLevel, "trace"), setting: EnvLogLevel, want: ErrLogLevel, msg: `got "trace"`},
		{name: "log level uppercase", env: good.with(EnvLogLevel, "INFO"), setting: EnvLogLevel, want: ErrLogLevel},
		{name: "log level warning", env: good.with(EnvLogLevel, "warning"), setting: EnvLogLevel, want: ErrLogLevel},
		{name: "log level error", env: good.with(EnvLogLevel, "error"), want: nil},
		{name: "log level warn", env: good.with(EnvLogLevel, "warn"), want: nil},
		// A relative secret root.
		{name: "secret root relative", env: good.with(EnvSecretRoot, "etc/ruralz"), setting: EnvSecretRoot, want: ErrNotAbsolute},
		// Admin settings are absolute paths.
		{name: "admin token relative", env: good.with(EnvAdminTokenFile, "token"), setting: EnvAdminTokenFile, want: ErrNotAbsolute},
		{name: "metrics token relative", env: good.with(EnvAdminMetricsTokenFile, "./m"), setting: EnvAdminMetricsTokenFile, want: ErrNotAbsolute},
		{name: "admin TLS dir relative", env: good.with(EnvAdminTLSDir, "tls"), setting: EnvAdminTLSDir, want: ErrNotAbsolute},
		// The secret root never contains a protected path.
		{name: "data dir inside root", env: good.with(EnvDataDir, filepath.Join(f.root, "data")), setting: EnvDataDir, want: ErrInsideSecretRoot, msg: EnvSecretRoot + "=" + f.root},
		{name: "data dir is root", env: good.with(EnvDataDir, f.root), setting: EnvDataDir, want: ErrInsideSecretRoot},
		{name: "relative data dir inside root", env: good.with(EnvDataDir, "x").with(EnvSecretRoot, mustAbs(t, ".")), setting: EnvDataDir, want: ErrInsideSecretRoot},
		{name: "data dir via symlink into root", env: good.with(EnvDataDir, linkedData), setting: EnvDataDir, want: ErrInsideSecretRoot, skip: !unix},
		{name: "data dir via symlink to existing dir in root", env: good.with(EnvDataDir, linkedData2), setting: EnvDataDir, want: ErrInsideSecretRoot, skip: !unix},
		{name: "data dir via relative link chain", env: good.with(EnvDataDir, filepath.Join(chain, "sub")), setting: EnvDataDir, want: ErrInsideSecretRoot, skip: !unix},
		{name: "data dir via link loop", env: good.with(EnvDataDir, loop), want: nil, skip: !unix},
		{name: "root via symlink over data dir", env: good.with(EnvSecretRoot, linkedRoot), setting: EnvDataDir, want: ErrInsideSecretRoot, skip: !unix},
		{name: "default data dir inside root", env: good.without(EnvDataDir).with(EnvSecretRoot, "/var/lib"), setting: EnvDataDir, want: ErrInsideSecretRoot},
		{name: "default root contains data dir", env: good.without(EnvSecretRoot).with(EnvDataDir, "/etc/ruralz/data"), setting: EnvDataDir, want: ErrInsideSecretRoot},
		{name: "prefix sibling is outside", env: good.with(EnvDataDir, f.root+"2"), want: nil},
		{name: "parent of root is outside", env: good.with(EnvDataDir, filepath.Dir(f.root)), want: nil},
		{name: "admin TLS dir inside root", env: good.with(EnvAdminTLSDir, filepath.Join(f.root, "admin-tls")), setting: EnvAdminTLSDir, want: ErrInsideSecretRoot},
		{name: "admin token inside root", env: good.with(EnvAdminTokenFile, filepath.Join(f.root, "admin.token")), setting: EnvAdminTokenFile, want: ErrInsideSecretRoot},
		{name: "metrics token inside root", env: good.with(EnvAdminMetricsTokenFile, filepath.Join(f.root, "sub", "..", "m.token")), setting: EnvAdminMetricsTokenFile, want: ErrInsideSecretRoot},
		{name: "enrollment token inside root", env: good.with(EnvEnrollmentTokenFile, filepath.Join(f.root, "enroll")), setting: EnvEnrollmentTokenFile, want: ErrInsideSecretRoot},
		// The registry credentials are the Node's own secret, so no
		// secretRef may read them, in OCI file mode or not.
		{name: "registry auth file inside root", env: good.with(EnvConfig, "oci://registry.example/x:prod", EnvRegistryAuthFile, insideAuth), setting: EnvRegistryAuthFile, want: ErrInsideSecretRoot},
		{name: "unused registry auth file inside root", env: good.with(EnvRegistryAuthFile, insideAuth), setting: EnvRegistryAuthFile, want: ErrInsideSecretRoot},
		// RURALZ_FETCH_ALLOW.
		{name: "fetch allow host name", env: good.with(EnvFetchAllow, "localhost"), setting: EnvFetchAllow, want: ErrFetchAllow, msg: `entry 1 ("localhost")`},
		{name: "fetch allow bad prefix", env: good.with(EnvFetchAllow, "127.0.0.1/8,10.0.0.0/33"), setting: EnvFetchAllow, want: ErrFetchAllow, msg: "entry 2"},
		{name: "fetch allow zone", env: good.with(EnvFetchAllow, "fe80::1%eth0"), setting: EnvFetchAllow, want: ErrFetchAllow, msg: "zone"},
		{name: "fetch allow zone prefix", env: good.with(EnvFetchAllow, "fe80::1%eth0/64"), setting: EnvFetchAllow, want: ErrFetchAllow, msg: "zone"},
		{name: "fetch allow empty entry", env: good.with(EnvFetchAllow, "127.0.0.1,,::1"), setting: EnvFetchAllow, want: ErrFetchAllow, msg: "empty entry"},
		{name: "fetch allow trailing comma", env: good.with(EnvFetchAllow, "127.0.0.1,"), setting: EnvFetchAllow, want: ErrFetchAllow},
		{name: "fetch allow proxy typo", env: good.with(EnvFetchAllow, "env_proxy"), setting: EnvFetchAllow, want: ErrFetchAllow},
		{name: "fetch allow long entry echo bounded", env: good.with(EnvFetchAllow, strings.Repeat("x", 200)), setting: EnvFetchAllow, want: ErrFetchAllow, msg: `..."`},
		{name: "fetch allow blanks", env: good.with(EnvFetchAllow, "   "), want: nil},
		// The MAC key file.
		{name: "mac key ok", env: good.with(EnvStateStoreMACKeyFile, f.key), want: nil},
		{name: "mac key read-only owner", env: good.with(EnvStateStoreMACKeyFile, readOnly), want: nil},
		{name: "mac key max size", env: good.with(EnvStateStoreMACKeyFile, maxKey), want: nil},
		{name: "mac key via symlink", env: good.with(EnvStateStoreMACKeyFile, linkToGood), want: nil},
		{name: "mac key relative", env: good.with(EnvStateStoreMACKeyFile, "mac.key"), setting: EnvStateStoreMACKeyFile, want: ErrNotAbsolute},
		{name: "mac key missing", env: good.with(EnvStateStoreMACKeyFile, filepath.Join(f.base, "none")), setting: EnvStateStoreMACKeyFile, want: ErrMACKeyFile},
		{name: "mac key directory", env: good.with(EnvStateStoreMACKeyFile, filepath.Dir(f.key)), setting: EnvStateStoreMACKeyFile, want: ErrMACKeyFile, msg: "has mode d"},
		{name: "mac key FIFO does not block", env: good.with(EnvStateStoreMACKeyFile, fifo), setting: EnvStateStoreMACKeyFile, want: ErrMACKeyFile, msg: "has mode p", skip: !hasFIFO},
		{name: "mac key owned by another user", env: good.with(EnvStateStoreMACKeyFile, foreign), setting: EnvStateStoreMACKeyFile, want: ErrMACKeyOwner, msg: "owned by uid 65534", skip: !canChown},
		{name: "mac key group readable", env: good.with(EnvStateStoreMACKeyFile, groupReadable), setting: EnvStateStoreMACKeyFile, want: ErrMACKeyMode, msg: "chmod 0600", skip: !unix},
		{name: "mac key other readable", env: good.with(EnvStateStoreMACKeyFile, otherReadable), setting: EnvStateStoreMACKeyFile, want: ErrMACKeyMode, skip: !unix},
		{name: "mac key group executable", env: good.with(EnvStateStoreMACKeyFile, groupExec), setting: EnvStateStoreMACKeyFile, want: ErrMACKeyMode, skip: !unix},
		{name: "mac key symlink to group readable", env: good.with(EnvStateStoreMACKeyFile, linkToGroup), setting: EnvStateStoreMACKeyFile, want: ErrMACKeyMode, skip: !unix},
		{name: "mac key 31 bytes", env: good.with(EnvStateStoreMACKeyFile, short), setting: EnvStateStoreMACKeyFile, want: ErrMACKeyShort, msg: "holds 31 bytes"},
		{name: "mac key empty", env: good.with(EnvStateStoreMACKeyFile, empty), setting: EnvStateStoreMACKeyFile, want: ErrMACKeyShort},
		{name: "mac key too large", env: good.with(EnvStateStoreMACKeyFile, long), setting: EnvStateStoreMACKeyFile, want: ErrMACKeyLong},
		{name: "mac key inside root", env: good.with(EnvStateStoreMACKeyFile, insideKey), setting: EnvStateStoreMACKeyFile, want: ErrInsideSecretRoot},
		// RURALZ_ZONE: 1 to 63 characters from [a-z0-9-].
		{name: "zone", env: good.with(EnvZone, "eu-west-1a"), want: nil},
		{name: "zone one character", env: good.with(EnvZone, "a"), want: nil},
		{name: "zone digits and hyphens", env: good.with(EnvZone, "-0-"), want: nil},
		{name: "zone 63 characters", env: good.with(EnvZone, strings.Repeat("z", 63)), want: nil},
		{name: "zone empty is unset", env: good.with(EnvZone, ""), want: nil},
		{name: "zone 64 characters", env: good.with(EnvZone, strings.Repeat("z", 64)), setting: EnvZone, want: ErrZone, msg: "1 to 63 characters"},
		{name: "zone uppercase", env: good.with(EnvZone, "EU-west-1a"), setting: EnvZone, want: ErrZone, msg: `got "EU-west-1a"`},
		{name: "zone underscore", env: good.with(EnvZone, "eu_west_1a"), setting: EnvZone, want: ErrZone},
		{name: "zone dot", env: good.with(EnvZone, "eu.west"), setting: EnvZone, want: ErrZone},
		{name: "zone blank", env: good.with(EnvZone, " "), setting: EnvZone, want: ErrZone},
		{name: "zone trailing newline", env: good.with(EnvZone, "lab-a\n"), setting: EnvZone, want: ErrZone},
		{name: "zone non-ASCII", env: good.with(EnvZone, "zoné"), setting: EnvZone, want: ErrZone},
		{name: "zone long echo bounded", env: good.with(EnvZone, strings.Repeat("Z", 200)), setting: EnvZone, want: ErrZone, msg: `..."`},
		// RURALZ_REGION: 1 to 63 characters from [a-z0-9-], as an entry of
		// an AIModel's allowedRegions. The longest one is the bound under which
		// the cost of an expression takes the variable region.
		{name: "region", env: good.with(EnvRegion, "eu-west-1"), want: nil},
		{name: "region one character", env: good.with(EnvRegion, "a"), want: nil},
		{name: "region digits and hyphens", env: good.with(EnvRegion, "-0-"), want: nil},
		{name: "region 63 characters", env: good.with(EnvRegion, strings.Repeat("r", expr.MaxRegionBytes)), want: nil},
		{name: "region empty is unset", env: good.with(EnvRegion, ""), want: nil},
		{name: "region beside a zone", env: good.with(EnvRegion, "eu", EnvZone, "eu-a"), want: nil},
		{name: "region 64 characters", env: good.with(EnvRegion, strings.Repeat("r", expr.MaxRegionBytes+1)), setting: EnvRegion, want: ErrRegion, msg: "region must be 1 to 63 characters"},
		{name: "region uppercase", env: good.with(EnvRegion, "EU"), setting: EnvRegion, want: ErrRegion, msg: `got "EU"`},
		{name: "region underscore", env: good.with(EnvRegion, "eu_west"), setting: EnvRegion, want: ErrRegion},
		{name: "region dot", env: good.with(EnvRegion, "eu.west"), setting: EnvRegion, want: ErrRegion},
		{name: "region list", env: good.with(EnvRegion, "eu,us"), setting: EnvRegion, want: ErrRegion},
		{name: "region blank", env: good.with(EnvRegion, " "), setting: EnvRegion, want: ErrRegion},
		{name: "region trailing newline", env: good.with(EnvRegion, "eu\n"), setting: EnvRegion, want: ErrRegion},
		{name: "region non-ASCII", env: good.with(EnvRegion, "régionale"), setting: EnvRegion, want: ErrRegion},
		{name: "region long echo bounded", env: good.with(EnvRegion, strings.Repeat("R", 200)), setting: EnvRegion, want: ErrRegion, msg: `..."`},
		// RURALZ_BIND_LOOPBACK: true or false; any other value refuses
		// start.
		{name: "bind loopback true", env: good.with(EnvBindLoopback, "true"), want: nil},
		{name: "bind loopback false", env: good.with(EnvBindLoopback, "false"), want: nil},
		{name: "bind loopback empty is unset", env: good.with(EnvBindLoopback, ""), want: nil},
		{name: "bind loopback 1", env: good.with(EnvBindLoopback, "1"), setting: EnvBindLoopback, want: ErrBool, msg: `true or false, got "1"`},
		{name: "bind loopback uppercase", env: good.with(EnvBindLoopback, "TRUE"), setting: EnvBindLoopback, want: ErrBool},
		{name: "bind loopback capitalized", env: good.with(EnvBindLoopback, "False"), setting: EnvBindLoopback, want: ErrBool},
		{name: "bind loopback yes", env: good.with(EnvBindLoopback, "yes"), setting: EnvBindLoopback, want: ErrBool},
		{name: "bind loopback padded", env: good.with(EnvBindLoopback, " true"), setting: EnvBindLoopback, want: ErrBool},
		{name: "bind loopback long echo bounded", env: good.with(EnvBindLoopback, strings.Repeat("t", 200)), setting: EnvBindLoopback, want: ErrBool, msg: `..."`},
		// RURALZ_TEST_MESSAGES: true or false, and true only for a Node that
		// binds loopback and reads a directory.
		{name: "test messages true", env: good.with(EnvTestMessages, "true", EnvBindLoopback, "true"), want: nil},
		{name: "test messages false", env: good.with(EnvTestMessages, "false"), want: nil},
		{name: "test messages false in Control mode", env: good.with(EnvTestMessages, "false", EnvConfig, "ruralz-control://control.example:8091"), want: nil},
		{name: "test messages empty is unset", env: good.with(EnvTestMessages, ""), want: nil},
		{name: "test messages 1", env: good.with(EnvTestMessages, "1", EnvBindLoopback, "true"), setting: EnvTestMessages, want: ErrBool, msg: `true or false, got "1"`},
		{name: "test messages uppercase", env: good.with(EnvTestMessages, "TRUE", EnvBindLoopback, "true"), setting: EnvTestMessages, want: ErrBool},
		{name: "test messages padded", env: good.with(EnvTestMessages, "true ", EnvBindLoopback, "true"), setting: EnvTestMessages, want: ErrBool},
		{name: "test messages on every interface", env: good.with(EnvTestMessages, "true"), setting: EnvTestMessages, want: ErrTestMessagesLoopback, msg: EnvTestMessages + ": true needs RURALZ_BIND_LOOPBACK=true"},
		{name: "test messages with loopback switched off", env: good.with(EnvTestMessages, "true", EnvBindLoopback, "false"), setting: EnvTestMessages, want: ErrTestMessagesLoopback},
		{name: "test messages with an oci source", env: good.with(EnvTestMessages, "true", EnvBindLoopback, "true", EnvConfig, "oci://registry.example/acme/config:prod"), setting: EnvTestMessages, want: ErrTestMessagesSource, msg: EnvTestMessages + ": true needs a rendered Bundle directory in RURALZ_CONFIG"},
		{name: "test messages in Control mode", env: good.with(EnvTestMessages, "true", EnvBindLoopback, "true", EnvConfig, "ruralz-control://control.example:8091"), setting: EnvTestMessages, want: ErrTestMessagesSource},
		{name: "test messages with neither", env: good.with(EnvTestMessages, "true", EnvConfig, "ruralz-control://control.example:8091"), setting: EnvTestMessages, want: ErrTestMessagesSource, msg: ErrTestMessagesLoopback.Error()},
		// Settings of another mode only warn.
		{name: "settings of another mode set", env: good.with(EnvTrustPolicyFile, trustPolicy, EnvEnrollmentTokenFile, "/run/enroll", EnvRegistryAuthFile, registryAuth), want: nil},
		// RURALZ_GEOIP_DATABASE_FILE: an absolute path, which need not
		// exist yet and may lie inside the secret root, since the database
		// holds no credential.
		{name: "geoip database absolute", env: good.with(EnvGeoIPDatabaseFile, filepath.Join(f.base, "none", "GeoLite2-Country.mmdb")), want: nil},
		{name: "geoip database inside root", env: good.with(EnvGeoIPDatabaseFile, filepath.Join(f.root, "GeoLite2-Country.mmdb")), want: nil},
		{name: "geoip database empty is unset", env: good.with(EnvGeoIPDatabaseFile, ""), want: nil},
		{name: "geoip database relative", env: good.with(EnvGeoIPDatabaseFile, "GeoLite2-Country.mmdb"), setting: EnvGeoIPDatabaseFile, want: ErrNotAbsolute, msg: `"GeoLite2-Country.mmdb"`},
		{name: "geoip database dot relative", env: good.with(EnvGeoIPDatabaseFile, "./geoip/db.mmdb"), setting: EnvGeoIPDatabaseFile, want: ErrNotAbsolute},
		// RURALZ_REVOCATION_FILE: an absolute path, for a Node in file mode
		// alone; it may lie inside the secret root, since digests and names
		// are no credentials. The Node's start reads it.
		{name: "revocation file absolute", env: good.with(EnvRevocationFile, filepath.Join(f.base, "none", "revoked.json")), want: nil},
		{name: "revocation file inside root", env: good.with(EnvRevocationFile, filepath.Join(f.root, "revoked.json")), want: nil},
		{name: "revocation file empty is unset", env: good.with(EnvRevocationFile, ""), want: nil},
		{name: "revocation file with an oci source", env: good.with(EnvConfig, "oci://registry.example/acme/config:prod", EnvRevocationFile, filepath.Join(f.base, "revoked.json")), want: nil},
		{name: "revocation file relative", env: good.with(EnvRevocationFile, "revoked.json"), setting: EnvRevocationFile, want: ErrNotAbsolute, msg: `"revoked.json"`},
		{name: "revocation file in Control mode", env: good.with(EnvConfig, "ruralz-control://control.example:8091", EnvRevocationFile, filepath.Join(f.base, "revoked.json")), setting: EnvRevocationFile, want: ErrRevocationFileControlMode, msg: EnvRevocationFile + ": " + ErrRevocationFileControlMode.Error()},
		// RURALZ_TRUST_POLICY_FILE: an absolute path read at start; a file
		// that cannot be used, or the setting in Control mode, refuses
		// start (docs/architecture/08-security-and-identity.md "Signed
		// Revisions and Plugin artifacts").
		{name: "trust policy file", env: good.with(EnvTrustPolicyFile, trustPolicy), want: nil},
		{name: "trust policy file empty is unset", env: good.with(EnvTrustPolicyFile, ""), want: nil},
		{name: "trust policy file relative", env: good.with(EnvTrustPolicyFile, "trust.yaml"), setting: EnvTrustPolicyFile, want: ErrNotAbsolute},
		{name: "trust policy file missing", env: good.with(EnvTrustPolicyFile, filepath.Join(f.base, "none", "trust.yaml")), setting: EnvTrustPolicyFile, want: signing.ErrTrustPolicyFile},
		{name: "trust policy file with an unknown key", env: good.with(EnvTrustPolicyFile, badTrustPolicy), setting: EnvTrustPolicyFile, want: signing.ErrTrustPolicyFile, msg: `unknown field "registry"`},
		{name: "trust policy file in Control mode", env: good.with(EnvConfig, "ruralz-control://control.example:8091", EnvTrustPolicyFile, trustPolicy), setting: EnvTrustPolicyFile, want: ErrTrustPolicyControlMode, msg: EnvTrustPolicyFile + ": " + ErrTrustPolicyControlMode.Error()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.skip {
				t.Skip("needs Unix modes, links or FIFOs, or root to chown")
			}
			s, err := loadWithin(t, tc.args, tc.env.lookup)
			if tc.want == nil {
				if err != nil {
					t.Fatalf("Load: %v", err)
				}
				if ExitCode(err) != ExitOK {
					t.Fatal("ExitCode(nil) != 0")
				}
				return
			}
			if !errors.Is(err, tc.want) {
				t.Fatalf("Load err = %v, want %v", err, tc.want)
			}
			if got := ExitCode(err); got != ExitUsage {
				t.Errorf("ExitCode = %d, want 2", got)
			}
			var se *Error
			if !errors.As(err, &se) || se.Setting != tc.setting {
				t.Errorf("error setting = %+v, want %q", se, tc.setting)
			}
			if tc.setting != "" && !strings.HasPrefix(err.Error(), tc.setting+": ") {
				t.Errorf("message %q does not start with the setting name", err)
			}
			if !strings.Contains(err.Error(), tc.msg) {
				t.Errorf("message %q lacks %q", err, tc.msg)
			}
			if strings.Contains(err.Error(), macKeyBytes[:16]) {
				t.Errorf("message quotes the key: %q", err)
			}
			if s.Mode != 0 || s.MACKey.IsSet() {
				t.Errorf("Load returned settings with an error: %+v", s)
			}
		})
	}
}

// loadDeadline bounds a Load in tests, so a blocking open fails the test
// instead of hanging it.
const loadDeadline = 30 * time.Second

// loadWithin runs Load and fails the test when it does not return within
// loadDeadline (a FIFO opened without O_NONBLOCK waits for a writer).
func loadWithin(t *testing.T, args []string, lookup func(string) (string, bool)) (Settings, error) {
	t.Helper()
	type result struct {
		s   Settings
		err error
	}
	done := make(chan result, 1)
	go func() {
		s, err := Load(t.Context(), args, lookup)
		done <- result{s, err}
	}()
	timer := time.NewTimer(loadDeadline)
	defer timer.Stop()
	select {
	case r := <-done:
		return r.s, r.err
	case <-timer.C:
		t.Fatalf("Load still blocked after %v", loadDeadline)
		return Settings{}, nil
	}
}

// TestMACKeyFinalNewline covers the key bytes: one final "\n" or "\r\n" is
// not part of the key, so a key file written by a shell tool and the same
// key without a newline give the same HMAC on every Node; nothing else is
// trimmed, and the 32-byte minimum counts the key without that newline.
func TestMACKeyFinalNewline(t *testing.T) {
	f := newFixture(t)
	cases := []struct {
		name    string
		content string
		key     string // "" when Load fails
		want    error
		msg     string
	}{
		{name: "no newline", content: macKeyBytes, key: macKeyBytes},
		{name: "LF", content: macKeyBytes + "\n", key: macKeyBytes},
		{name: "CRLF", content: macKeyBytes + "\r\n", key: macKeyBytes},
		{name: "only one LF removed", content: macKeyBytes + "\n\n", key: macKeyBytes + "\n"},
		{name: "CR alone kept", content: macKeyBytes + "\r", key: macKeyBytes + "\r"},
		{name: "spaces kept", content: macKeyBytes + " \n", key: macKeyBytes + " "},
		{name: "leading newline kept", content: "\n" + macKeyBytes[:31], key: "\n" + macKeyBytes[:31]},
		{name: "hex key from openssl rand -hex 32", content: strings.Repeat("ab", 32) + "\n", key: strings.Repeat("ab", 32)},
		{name: "31 bytes and LF", content: macKeyBytes[:31] + "\n", want: ErrMACKeyShort, msg: "holds 31 bytes besides its final newline"},
		{name: "30 bytes and two LF", content: macKeyBytes[:30] + "\n\n", want: ErrMACKeyShort, msg: "holds 31 bytes"},
		{name: "only a newline", content: "\n", want: ErrMACKeyShort, msg: "holds 0 bytes"},
		{name: "max size counts the newline", content: strings.Repeat("k", MaxMACKeyBytes) + "\n", want: ErrMACKeyLong},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(f.base, "keys", fmt.Sprintf("nl%d.key", i))
			writeFile(t, path, tc.content, 0o600)
			s, err := Load(t.Context(), nil, f.env().with(EnvStateStoreMACKeyFile, path).lookup)
			if tc.want != nil {
				if !errors.Is(err, tc.want) || !strings.Contains(fmt.Sprint(err), tc.msg) {
					t.Fatalf("Load err = %v, want %v with %q", err, tc.want, tc.msg)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := string(s.MACKey.Bytes()); got != tc.key {
				t.Fatalf("key = %q, want %q", got, tc.key)
			}
		})
	}
}

func mustAbs(t *testing.T, p string) string {
	t.Helper()
	a, err := filepath.Abs(p)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// TestLoadReportsEverySetting: all invalid settings are reported at once,
// each as its own *Error naming its setting.
func TestLoadReportsEverySetting(t *testing.T) {
	f := newFixture(t)
	_, err := Load(t.Context(), nil, env{
		EnvLogLevel:             "loud",
		EnvSecretRoot:           f.root,
		EnvDataDir:              filepath.Join(f.root, "d"),
		EnvFetchAllow:           "nope",
		EnvStateStoreMACKeyFile: "rel",
		EnvAdminTLSDir:          "tls",
		EnvZone:                 "Zone A",
		EnvRegion:               "Region A",
		EnvBindLoopback:         "on",
		EnvTestMessages:         "off",
	}.lookup)
	var got []string
	for _, e := range err.(interface{ Unwrap() []error }).Unwrap() {
		var se *Error
		if !errors.As(e, &se) {
			t.Fatalf("%v is not an *Error", e)
		}
		got = append(got, se.Setting)
	}
	want := []string{EnvConfig, EnvLogLevel, EnvFetchAllow, EnvZone, EnvRegion, EnvBindLoopback, EnvTestMessages, EnvAdminTLSDir, EnvStateStoreMACKeyFile, EnvDataDir}
	if !slices.Equal(got, want) {
		t.Fatalf("settings reported %v, want %v", got, want)
	}
}

// TestUnusedSettings covers the settings a directory source does not use:
// a set one is reported for a warn log, by name only. A directory source
// uses the trust policy file, whose plugins member governs policy
// artifacts.
func TestUnusedSettings(t *testing.T) {
	trust := filepath.Join(t.TempDir(), "trust.json")
	writeFile(t, trust, `{"environment": "prod"}`, 0o600)
	s, err := Load(t.Context(), nil, env{
		EnvConfig:              "/srv/b",
		EnvTrustPolicyFile:     trust,
		EnvEnrollmentTokenFile: "enroll.token",
		EnvRegistryAuthFile:    "",
	}.lookup)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{EnvEnrollmentTokenFile}; !slices.Equal(s.Unused, want) {
		t.Fatalf("Unused = %v, want %v", s.Unused, want)
	}
	if s.TrustPolicy == nil || s.TrustPolicy.Environment != "prod" {
		t.Errorf("TrustPolicy = %+v, want the file's Environment prod", s.TrustPolicy)
	}
	if s.EnrollmentTokenFile != mustAbs(t, "enroll.token") {
		t.Errorf("EnrollmentTokenFile = %q", s.EnrollmentTokenFile)
	}
}

// TestOCIMode covers OCI file mode: the oci:// reference, the poll
// interval and the registry credentials it uses. A directory source uses
// the trust policy file and the credentials too, for policy artifacts,
// and reports the poll interval unused.
func TestOCIMode(t *testing.T) {
	dir := t.TempDir()
	trust := filepath.Join(dir, "trust.json")
	writeFile(t, trust, `{"environment": "prod"}`, 0o600)
	creds := filepath.Join(dir, "config.json")
	writeFile(t, creds, `{"auths": {"registry.example": {"auth": "dXNlcjpwYXNz"}}}`, 0o600)
	e := env{
		EnvConfig:           "oci://registry.example/acme/config:prod",
		EnvTrustPolicyFile:  trust,
		EnvRegistryAuthFile: creds,
		EnvOCIPollInterval:  "30s",
	}
	s, err := Load(t.Context(), nil, e.lookup)
	if err != nil {
		t.Fatal(err)
	}
	if s.Mode != ModeOCI || s.Config != "" || s.OCI.String() != "registry.example/acme/config:prod" || s.OCIPollInterval != 30*time.Second {
		t.Fatalf("Settings = mode %v, config %q, OCI %q, interval %v", s.Mode, s.Config, s.OCI.String(), s.OCIPollInterval)
	}
	if s.RegistryCredentials == nil || s.RegistryAuthFile != creds || s.TrustPolicy == nil || s.TrustPolicy.Environment != "prod" {
		t.Fatalf("Settings = credentials %v (%q), trust policy %+v", s.RegistryCredentials != nil, s.RegistryAuthFile, s.TrustPolicy)
	}
	if len(s.Unused) != 0 {
		t.Errorf("Unused = %v in OCI file mode, want none", s.Unused)
	}
	e[EnvConfig] = "/srv/bundle"
	s, err = Load(t.Context(), nil, e.lookup)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{EnvOCIPollInterval}; s.Mode != ModeFile || !slices.Equal(s.Unused, want) {
		t.Fatalf("mode %v, Unused = %v, want %v", s.Mode, s.Unused, want)
	}
	if s.RegistryCredentials == nil {
		t.Error("a directory source did not read the registry credentials, which policy artifacts use")
	}
}

// TestControlMode covers Control mode: the address to dial, or both in their
// order, and the Enrollment token file, the registry credentials neither read
// nor used, and the file-mode settings reported unused.
func TestControlMode(t *testing.T) {
	dir := t.TempDir()
	token := filepath.Join(dir, "enroll-token")
	e := env{
		EnvConfig:              "ruralz-control://control.shop.example:08091",
		EnvEnrollmentTokenFile: token,
		EnvRegistryAuthFile:    filepath.Join(dir, "missing.json"),
		EnvOCIPollInterval:     "30s",
	}
	s, err := Load(t.Context(), nil, e.lookup)
	if err != nil {
		t.Fatal(err)
	}
	if s.Mode != ModeControl || s.Config != "" || !slices.Equal(s.ControlAddresses, []string{"control.shop.example:8091"}) || s.EnrollmentTokenFile != token {
		t.Fatalf("Settings = mode %v, config %q, addresses %q, token file %q", s.Mode, s.Config, s.ControlAddresses, s.EnrollmentTokenFile)
	}
	if s.RegistryCredentials != nil {
		t.Error("a Control-mode Node read registry credentials; it pulls through Ruralz Control")
	}
	if want := []string{EnvRegistryAuthFile, EnvOCIPollInterval}; !slices.Equal(s.Unused, want) {
		t.Errorf("Unused = %v, want %v", s.Unused, want)
	}
	if !slices.Contains(s.Protected(), ProtectedPath{EnvEnrollmentTokenFile, token}) {
		t.Errorf("Protected() = %v lacks the token file", s.Protected())
	}
	delete(e, EnvEnrollmentTokenFile)
	if s, err = Load(t.Context(), nil, e.lookup); err != nil || s.EnrollmentTokenFile != "" {
		t.Errorf("Load without a token file = %q, %v; identity/ may hold a valid identity", s.EnrollmentTokenFile, err)
	}
	e[EnvConfig] = "ruralz-control://relay.shop.example:8091,[2001:db8::1]:08091"
	if s, err = Load(t.Context(), nil, e.lookup); err != nil || !slices.Equal(s.ControlAddresses, []string{"relay.shop.example:8091", "[2001:db8::1]:8091"}) {
		t.Errorf("Load of two addresses = %q, %v", s.ControlAddresses, err)
	}
}

// TestProtected covers the protected path list handed to the secret
// resolver.
func TestProtected(t *testing.T) {
	s := Settings{
		DataDir: "/d", AdminTLSDir: "/t", AdminTokenFile: "/a", AdminMetricsTokenFile: "/m", MACKeyFile: "/k",
		EnrollmentTokenFile: "/e", RegistryAuthFile: "/r",
	}
	got := s.Protected()
	want := []ProtectedPath{
		{EnvDataDir, "/d"},
		{EnvAdminTLSDir, "/t"},
		{EnvAdminTokenFile, "/a"},
		{EnvAdminMetricsTokenFile, "/m"},
		{EnvStateStoreMACKeyFile, "/k"},
		{EnvEnrollmentTokenFile, "/e"},
		{EnvRegistryAuthFile, "/r"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("Protected = %v", got)
	}
	if got := (&Settings{DataDir: "/d"}).Protected(); !slices.Equal(got, want[:1]) {
		t.Fatalf("Protected = %v", got)
	}
}

// TestMACKeyRedacted: the key never appears in fmt, JSON or slog output
// of the key or of Settings (the redaction marker "[REDACTED]").
func TestMACKeyRedacted(t *testing.T) {
	f := newFixture(t)
	s, err := Load(t.Context(), nil, f.env().with(EnvStateStoreMACKeyFile, f.key).lookup)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%X", "%d"} {
		fmt.Fprintf(&out, verb+"\n", s.MACKey)
		fmt.Fprintf(&out, verb+"\n", s)
		fmt.Fprintf(&out, verb+"\n", &s)
	}
	fmt.Fprintln(&out, s.MACKey.String(), s.MACKey.GoString())
	j, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	out.Write(j)
	text, err := s.MACKey.MarshalText()
	if err != nil {
		t.Fatal(err)
	}
	out.Write(text)
	logger := slog.New(slog.NewJSONHandler(&out, nil))
	logger.Info("settings", slog.Any("key", s.MACKey), slog.Any("settings", s))
	for _, form := range []string{macKeyBytes, fmt.Sprintf("%x", macKeyBytes), "CANARY"} {
		if strings.Contains(out.String(), form) {
			t.Fatalf("key leaked as %q in:\n%s", form, out.String())
		}
	}
	if !strings.Contains(out.String(), `"MACKey":"[REDACTED]"`) {
		t.Errorf("JSON lacks the redaction marker: %s", j)
	}
	// Bytes returns a copy.
	b := s.MACKey.Bytes()
	b[0] = 'X'
	if s.MACKey.Bytes()[0] != 'C' {
		t.Error("Bytes exposes the internal buffer")
	}
	if (MACKey{}).Bytes() != nil || (MACKey{}).IsSet() {
		t.Error("zero MACKey is set")
	}
}

// TestExitCode covers the exit codes: 0 on success, 1 for a runtime error
// and 2 for a setting or usage error.
func TestExitCode(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want int
	}{
		{nil, 0},
		{errors.New("runtime"), 1},
		{&Error{Setting: EnvConfig, Err: ErrRequired}, 2},
		{fmt.Errorf("wrapped: %w", &Error{Err: ErrUsage}), 2},
		{errors.Join(errors.New("x"), &Error{Err: ErrUsage}), 2},
	} {
		if got := ExitCode(tc.err); got != tc.want {
			t.Errorf("ExitCode(%v) = %d, want %d", tc.err, got, tc.want)
		}
	}
	if (&Error{Err: ErrUsage}).Error() != ErrUsage.Error() {
		t.Error("usage error text")
	}
	if !strings.HasPrefix(Usage, "usage: ruralzd\n") || !strings.Contains(Usage, EnvStateStoreMACKeyFile) || !strings.Contains(Usage, EnvZone) ||
		!strings.Contains(Usage, EnvBindLoopback) || !strings.Contains(Usage, EnvTestMessages) || !strings.Contains(Usage, EnvGeoIPDatabaseFile) || !strings.Contains(Usage, EnvRevocationFile) {
		t.Error("Usage text")
	}
}

// TestUsageNamesEachSetting: each setting that Load asks for, and the one that the env provider
// reads, starts a line of the usage text, by which ruralz test run tells a ruralzd that knows
// RURALZ_TEST_MESSAGES from one that would ignore it.
func TestUsageNamesEachSetting(t *testing.T) {
	asked := map[string]bool{EnvStateStoreURL: true}
	_, _ = Load(t.Context(), nil, func(name string) (string, bool) {
		asked[name] = true
		return "", false
	})
	for _, name := range []string{EnvConfig, EnvTestMessages, EnvOCIPollInterval, EnvEnrollmentTokenFile, vault.EnvAddr, vault.EnvTokenFile} {
		if !asked[name] {
			t.Fatalf("Load does not ask for %s, so this test misses settings", name)
		}
	}
	named := map[string]bool{}
	for line := range strings.Lines(Usage) {
		if f := strings.Fields(line); len(f) > 0 && strings.HasPrefix(line, "  "+f[0]+" ") {
			named[f[0]] = true
		}
	}
	for name := range asked {
		if !named[name] {
			t.Errorf("no line of the usage text starts with %s", name)
		}
	}
}

// TestModeAndLevelStrings covers the enum helpers.
func TestModeAndLevelStrings(t *testing.T) {
	for m, want := range map[Mode]string{ModeFile: "file", ModeOCI: "oci", ModeControl: "control", 0: "Mode(0)"} {
		if got := m.String(); got != want {
			t.Errorf("%d.String() = %q, want %q", m, got, want)
		}
	}
	for l, want := range map[LogLevel]slog.Level{LogDebug: slog.LevelDebug, LogInfo: slog.LevelInfo, LogWarn: slog.LevelWarn, LogError: slog.LevelError, "": slog.LevelInfo} {
		if got := l.Slog(); got != want {
			t.Errorf("%q.Slog() = %v, want %v", l, got, want)
		}
	}
}

// TestLoadOSEnvironment covers the nil lookup (os.LookupEnv).
func TestLoadOSEnvironment(t *testing.T) {
	for _, name := range []string{
		EnvConfig, EnvDataDir, EnvLogLevel, EnvSecretRoot, EnvFetchAllow,
		EnvAdminTokenFile, EnvAdminMetricsTokenFile, EnvAdminTLSDir, EnvStateStoreMACKeyFile, EnvZone,
		EnvRegion, EnvBindLoopback, EnvTestMessages, EnvTrustPolicyFile, EnvEnrollmentTokenFile, EnvRegistryAuthFile, EnvRevocationFile,
	} {
		t.Setenv(name, "")
	}
	t.Setenv(EnvConfig, "/srv/os-bundle")
	t.Setenv(EnvZone, "lab-a")
	t.Setenv(EnvRegion, "lab")
	t.Setenv(EnvBindLoopback, "true")
	s, err := Load(t.Context(), nil, nil)
	if err != nil || s.Config != "/srv/os-bundle" || s.Zone != "lab-a" || s.Region != "lab" || !s.BindLoopback {
		t.Fatalf("Load = %+v, %v", s, err)
	}
}

// TestRegion covers what a Node takes for its Region: RURALZ_REGION as it is
// written, and none when the setting is unset or empty, so a Node whose
// operator named no Region serves no AIModel with allowedRegions.
func TestRegion(t *testing.T) {
	for _, c := range []struct {
		name string
		env  env
		want string
	}{
		{"set", env{EnvRegion: "eu-central-1"}, "eu-central-1"},
		{"empty", env{EnvRegion: ""}, ""},
		{"unset", env{}, ""},
		{"unset beside a zone", env{EnvZone: "eu-central-1a"}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, err := Load(t.Context(), nil, c.env.with(EnvConfig, "/srv/bundle").lookup)
			if err != nil || s.Region != c.want {
				t.Errorf("Load = %v, %v, want the Region %q", s.Region, err, c.want)
			}
		})
	}
}

// FuzzLoadFetchAllow keeps Load's RURALZ_FETCH_ALLOW check aligned with
// egress.ParseAllow, which parses the value later: both accept exactly
// the same values, so a value Load passes never fails the guard and Load
// refuses every value the guard would. Every refusal is an *Error naming
// the setting and wrapping ErrFetchAllow.
func FuzzLoadFetchAllow(f *testing.F) {
	for _, s := range []string{
		"", " ", " , ", ",", "127.0.0.1", "127.0.0.1/32,::1", " 127.0.0.1/32, ::1 ,env-proxy,10.0.0.0/8",
		"env-proxy", " env-proxy ", "env_proxy", "ENV-PROXY", "env-proxy,env-proxy",
		"localhost", "10.0.0.0/33", "1.2.3.4/0", "1.2.3.4/32/1", "::1/129", "0.0.0.0/0", "::/0",
		"fe80::1%eth0", "fe80::1%eth0/64", "1.2.3.4%x", "%", "fe80::1%", "[::1]", "::ffff:10.0.0.1",
		"::ffff:10.0.0.0/104", "::ffff:1.2.3.4/96", "127.1", "0x7f.0.0.1", "01.2.3.4", "1.2.3.4.5",
		"127.0.0.1,,::1", "127.0.0.1,", "\t127.0.0.1\n", "\u00a0127.0.0.1", "\u2028::1", "1.2.3.4/+8",
		"1.2.3.4/08", " / ", "/", "::ffff:1.2.3.4%eth0",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, v string) {
		l := loader{}
		l.fetchAllow(v)
		_, perr := egress.ParseAllow(v)
		if (len(l.errs) == 0) != (perr == nil) {
			t.Fatalf("RURALZ_FETCH_ALLOW=%q: Load errors %v, egress.ParseAllow error %v", v, l.errs, perr)
		}
		for _, err := range l.errs {
			var se *Error
			if !errors.As(err, &se) || se.Setting != EnvFetchAllow || !errors.Is(err, ErrFetchAllow) {
				t.Fatalf("error %v does not name %s with ErrFetchAllow", err, EnvFetchAllow)
			}
		}
	})
}

// keywords are the schema keywords of a text.
type keywords struct {
	Pattern   string `json:"pattern"`
	MinLength int    `json:"minLength"`
	MaxLength int    `json:"maxLength"`
}

// accept returns whether the keywords k accept a text.
func (k keywords) accept(t testing.TB) func(v string) bool {
	t.Helper()
	if k.Pattern == "" || k.MaxLength == 0 {
		t.Fatalf("the rendered schema lacks a pattern or a maxLength: %+v", k)
	}
	pattern := regexp.MustCompile(k.Pattern)
	return func(v string) bool {
		n := utf8.RuneCountInString(v)
		return pattern.MatchString(v) && n >= k.MinLength && n <= k.MaxLength
	}
}

// placeKeywords returns the keywords of the embedded rendered schema for the
// zone of a State Store zone map entry and for the name of a Region, an entry
// of an AIModel's allowedRegions.
func placeKeywords(t testing.TB) (zone, region keywords) {
	t.Helper()
	var doc struct {
		Defs map[string]struct {
			keywords
			Properties map[string]keywords `json:"properties"`
		} `json:"$defs"`
	}
	if err := json.Unmarshal(schema.RenderedV1alpha1(), &doc); err != nil {
		t.Fatal(err)
	}
	return doc.Defs["StateStoreZone"].Properties["zone"], doc.Defs["RegionName"].keywords
}

// FuzzPlaceMatchesSchema keeps RURALZ_ZONE in the form of the zones of
// Gateway spec.stateStore.zones and spec.stateStore.cache.zones, and
// RURALZ_REGION in the form of the entries of an AIModel's allowedRegions
// (foundation pack section 2; the configuration model "Gateway" and
// "AIModel"): Load accepts a set value exactly when the schema's pattern,
// minLength and maxLength accept it there, keeps it verbatim, and refuses
// every other value with an *Error naming the setting and its form.
func FuzzPlaceMatchesSchema(f *testing.F) {
	zone, region := placeKeywords(f)
	places := []struct {
		setting string
		form    error
		accept  func(string) bool
		got     func(*Settings) string
	}{
		{EnvZone, ErrZone, zone.accept(f), func(s *Settings) string { return s.Zone }},
		{EnvRegion, ErrRegion, region.accept(f), func(s *Settings) string { return s.Region }},
	}
	for _, s := range []string{
		"a", "eu-west-1a", "-", "0", strings.Repeat("a", 63), strings.Repeat("a", 64), "A", "a_b", "a.b", "a b",
		" a", "a\n", "zoné", "\x00", "lab-a\r",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, v string) {
		if v == "" {
			return // unset
		}
		for _, p := range places {
			s, err := Load(t.Context(), nil, env{EnvConfig: "/srv/bundle", p.setting: v}.lookup)
			if ok := p.accept(v); (err == nil) != ok {
				t.Fatalf("%s=%q: Load error %v, schema accepts %v", p.setting, v, err, ok)
			}
			if err == nil {
				if got := p.got(&s); got != v {
					t.Fatalf("%s=%q: Load keeps %q", p.setting, v, got)
				}
				continue
			}
			var se *Error
			if !errors.As(err, &se) || se.Setting != p.setting || !errors.Is(err, p.form) {
				t.Fatalf("error %v does not name %s with %v", err, p.setting, p.form)
			}
		}
	})
}
