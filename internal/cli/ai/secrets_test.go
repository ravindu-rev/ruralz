// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package ai

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockai"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockidp"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// keyFrom returns credentials whose API key is a secretRef of provider and
// name, with key unless it is "".
func keyFrom(provider, name, key string) string {
	if key != "" {
		key = fmt.Sprintf(", key: %q", key)
	}
	return fmt.Sprintf("{apiKey: {secretRef: {provider: %s, name: %q%s}}}", provider, name, key)
}

// writeFiles writes files, name to content, for the owner alone into a new
// directory and returns it.
func writeFiles(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// TestCalibrateKeys reads an API key from the environment, trims the white
// space around it, and says why there is none, for every model of the
// provider and without a call.
func TestCalibrateKeys(t *testing.T) {
	const noKey = "RZ-AUTH-020: credentials.apiKey is empty or holds a character that no key has"
	for _, tc := range []struct{ name, value, cause string }{
		{"with a line end", testKey + "\n", ""},
		{"unset", "", "RZ-CFG-026: secretRef env:RURALZ_SECRET_KEY: environment variable is not set"},
		{"white space", " \n", noKey},
		{"two lines", testKey + "\n" + testKey, noKey},
		{"beyond ASCII", testKey + "é", noKey},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newLab(t)
			s := l.mock(mockai.Config{Dialect: v1alpha1.AIDialectOpenAI})
			l.provider("main", v1alpha1.AIDialectOpenAI, s.URL(), keyFrom("env", "RURALZ_SECRET_KEY", ""), "a", "b")
			if tc.value != "" {
				l.environ = append(l.environ, "RURALZ_SECRET_KEY="+tc.value)
			}
			if tc.cause == "" {
				l.calibrate().want(t, "calibrate", command.ExitOK, ratioDoc("main", "a", "1.5")+"      - model: b\n        ratio: \"1.5\"\n", "")
				return
			}
			l.calibrate().want(t, "calibrate", command.ExitNoResult, "", failed("a", tc.cause)+failed("b", tc.cause))
			if len(s.Calls()) != 0 {
				t.Error("the provider was called without a key")
			}
		})
	}
}

// TestCalibrateSecretFile reads a file below RURALZ_SECRET_ROOT by the rules
// of a Node, where a Node runs: on Windows no path is one of its slash paths,
// so a file reference needs --secret-overrides there.
func TestCalibrateSecretFile(t *testing.T) {
	root := writeFiles(t, map[string]string{"key": testKey + "\n", "keys.json": `{"openai": "` + testKey + `"}`})
	outside := writeFiles(t, map[string]string{"key": testKey})
	slash := func(dir, name string) string { return filepath.ToSlash(filepath.Join(dir, name)) }
	for _, tc := range []struct{ name, file, key, cause string }{
		{"a file", slash(root, "key"), "", ""},
		{"a member of a file", slash(root, "keys.json"), "openai", ""},
		{"a member that is not there", slash(root, "keys.json"), "mistral", "the JSON object has no member named by key"},
		{"no file", slash(root, "none"), "", "file does not exist"},
		{"a file elsewhere", slash(outside, "key"), "", "path is outside RURALZ_SECRET_ROOT"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newLab(t)
			s := l.mock(mockai.Config{Dialect: v1alpha1.AIDialectOpenAI})
			l.provider("main", v1alpha1.AIDialectOpenAI, s.URL(), keyFrom("file", tc.file, tc.key), "a")
			l.environ = append(l.environ, "RURALZ_SECRET_ROOT="+root)
			cause := tc.cause
			if runtime.GOOS == "windows" {
				cause = "file name must be an absolute slash path"
			}
			if cause == "" {
				l.calibrate().want(t, "calibrate", command.ExitOK, ratioDoc("main", "a", "1.5"), "")
				return
			}
			ref := "file:" + tc.file
			if tc.key != "" {
				ref += "#" + tc.key
			}
			r := l.calibrate()
			if want := strings.TrimSuffix(failed("a", "RZ-CFG-026: secretRef "+ref+": "+cause), "\n"); r.code != command.ExitNoResult || r.stdout != "" || !strings.HasPrefix(r.stderr, want) {
				t.Errorf("calibrate = exit %d, stdout %q, stderr\n%s\nwant a line that starts\n%s", r.code, r.stdout, r.stderr, want)
			}
		})
	}
}

// TestCalibrateSecretRoot refuses the settings that a Node refuses to start
// with, before any call, but only where a secret of a measured provider
// needs them.
func TestCalibrateSecretRoot(t *testing.T) {
	root := t.TempDir()
	inside := filepath.Join(root, "admin.token")
	for _, tc := range []struct {
		name    string
		environ []string
		want    string
	}{
		{"a relative root", []string{"RURALZ_SECRET_ROOT=secrets"}, `resolver: RURALZ_SECRET_ROOT is not an absolute path: "secrets"`},
		{
			"a root that holds a secret of the Node",
			[]string{"RURALZ_SECRET_ROOT=" + root, "RURALZ_ADMIN_TOKEN_FILE=" + inside},
			"resolver: a protected path is RURALZ_SECRET_ROOT or inside it: ",
		},
		{
			"a root that holds the data of the Node",
			[]string{"RURALZ_SECRET_ROOT=" + root, "RURALZ_DATA_DIR=" + filepath.Join(root, "data")},
			"resolver: a protected path is RURALZ_SECRET_ROOT or inside it: ",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newLab(t)
			s := l.mock(mockai.Config{Dialect: v1alpha1.AIDialectOpenAI})
			l.provider("main", v1alpha1.AIDialectOpenAI, s.URL(), ownKey, "a")
			l.environ = append(l.environ, tc.environ...)
			r := l.calibrate()
			if r.code != command.ExitNoResult || r.stdout != "" || !strings.HasPrefix(r.stderr, "ruralz ai calibrate: "+tc.want) || len(s.Calls()) != 0 {
				t.Errorf("calibrate = exit %d after %d calls, stdout %q, stderr %q", r.code, len(s.Calls()), r.stdout, r.stderr)
			}

			l = newLab(t)
			l.environ = tc.environ
			l.provider("main", v1alpha1.AIDialectOllama, l.mock(mockai.Config{Dialect: v1alpha1.AIDialectOllama}).URL(), "", "a")
			l.calibrate().want(t, "a provider without a secret", command.ExitOK, ratioDoc("main", "a", "1.5"), "")
		})
	}
}

// TestCalibrateOverrides reads the secrets that --secret-overrides names
// from local files, whatever provider their references name, the others as a
// Node does, and warns of an entry that no reference names.
func TestCalibrateOverrides(t *testing.T) {
	dir := writeFiles(t, map[string]string{
		"key": testKey + "\n", "keys.json": `{"a": 1, "openai": "` + testKey + `"}`, "empty": "",
	})
	overrides := func(t *testing.T, entries ...string) string {
		t.Helper()
		file := filepath.Join(dir, "overrides.yaml")
		if err := os.WriteFile(file, []byte(strings.Join(entries, "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return file
	}
	for _, tc := range []struct {
		name, credentials string
		entries           []string
		cause             string
	}{
		{"a file", keyFrom("file", "/etc/ruralz/key", ""), []string{"file:/etc/ruralz/key: key"}, ""},
		{"a member of a file", keyFrom("file", "/etc/ruralz/keys", "openai"), []string{"file:/etc/ruralz/keys: keys.json"}, ""},
		{"a Secret of Kubernetes", keyFrom("kubernetes", "ai-keys", "openai"), []string{"kubernetes:ai-keys: keys.json"}, ""},
		{"a secret of Vault", keyFrom("vault", "secret/data/ai", "openai"), []string{"vault:secret/data/ai: keys.json"}, ""},
		{"a variable", keyFrom("env", "RURALZ_SECRET_KEY", ""), []string{"env:RURALZ_SECRET_KEY: key"}, ""},
		{"a variable without an entry", keyFrom("env", "RURALZ_SECRET_SET", ""), []string{"{}"}, ""},
		{
			"a file without an entry", keyFrom("file", "/etc/ruralz/key", ""),
			[]string{"{}"},
			"RZ-CFG-026: secretRef file:/etc/ruralz/key has no entry in --secret-overrides FILE; with overrides every file reference needs one",
		},
		{
			"a member that is not there", keyFrom("file", "/etc/ruralz/keys", "mistral"),
			[]string{"file:/etc/ruralz/keys: keys.json"},
			"RZ-CFG-026: secretRef file:/etc/ruralz/keys#mistral: DIR" + string(filepath.Separator) + "keys.json, which --secret-overrides names for it: the JSON object has no member named by key",
		},
		{
			"an empty file", keyFrom("file", "/etc/ruralz/key", ""),
			[]string{"file:/etc/ruralz/key: empty"},
			"RZ-AUTH-020: credentials.apiKey is empty or holds a character that no key has",
		},
		{
			"a Secret of Kubernetes without an entry", keyFrom("kubernetes", "ai-keys", "openai"),
			[]string{"{}"},
			"RZ-CFG-026: secretRef kubernetes:ai-keys#openai: ruralz has no Kubernetes client: name a local file for it in --secret-overrides",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newLab(t)
			s := l.mock(mockai.Config{Dialect: v1alpha1.AIDialectOpenAI})
			l.provider("main", v1alpha1.AIDialectOpenAI, s.URL(), tc.credentials, "a")
			l.environ = []string{"RURALZ_SECRET_SET=" + testKey}
			file := overrides(t, tc.entries...)
			r := l.calibrate("--secret-overrides", file)
			if tc.cause == "" {
				r.want(t, "calibrate", command.ExitOK, ratioDoc("main", "a", "1.5"), "")
				return
			}
			r.want(t, "calibrate", command.ExitNoResult, "", failed("a", strings.NewReplacer("FILE", file, "DIR", dir).Replace(tc.cause)))
		})
	}
}

// TestCalibrateOtherSecrets needs no value and no entry for the secrets of
// what it does not measure, takes their entries for used, and warns of one
// that no secretRef names.
func TestCalibrateOtherSecrets(t *testing.T) {
	l := newLab(t)
	s := l.mock(mockai.Config{Dialect: v1alpha1.AIDialectOpenAI})
	l.provider("main", v1alpha1.AIDialectOpenAI, s.URL(), keyFrom("file", "/etc/ruralz/main", ""), "a")
	l.provider("idle", v1alpha1.AIDialectAnthropic, "", keyFrom("file", "/etc/ruralz/idle", ""))
	l.provider("other", v1alpha1.AIDialectMistral, "", keyFrom("file", "/etc/ruralz/other", ""))
	dir := writeFiles(t, map[string]string{"key": testKey})
	file := filepath.Join(dir, "overrides.yaml")
	if err := os.WriteFile(file, []byte("file:/etc/ruralz/main: key\nfile:/etc/ruralz/idle: key\nfile:/etc/ruralz/gone: key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	l.calibrate("--secret-overrides", file).want(t, "calibrate", command.ExitOK, ratioDoc("main", "a", "1.5"),
		"warning: --secret-overrides "+file+": file:/etc/ruralz/gone overrides no secretRef\n")
}

// TestCalibrateOverridesFile exits 2 for a --secret-overrides file that
// cannot be used.
func TestCalibrateOverridesFile(t *testing.T) {
	l := newLab(t)
	missing := filepath.Join(t.TempDir(), "none.yaml")
	if r := l.calibrate("--secret-overrides", missing); r.code != command.ExitNoResult || r.stdout != "" ||
		!strings.HasPrefix(r.stderr, "ruralz ai calibrate: --secret-overrides "+missing+": ") {
		t.Errorf("a file that is not there = exit %d, stdout %q, stderr %q", r.code, r.stdout, r.stderr)
	}
	file := writeFile(t, "overrides.yaml", "key: value\n")
	l.calibrate("--secret-overrides", file).want(t, "a key that is no reference", command.ExitNoResult, "",
		"ruralz ai calibrate: --secret-overrides "+file+": unusable secret overrides: key \"key\" is not a secretRef provider:name pair\n")
}

// TestCalibrateVault reads a key from the Vault of the RURALZ_VAULT_*
// settings of a Node, and says what is wrong with them where a reference
// needs them.
func TestCalibrateVault(t *testing.T) {
	// The client of Vault reads the time of this machine.
	ca, err := pki.NewCA(pki.CAOptions{})
	if err != nil {
		t.Fatal(err)
	}
	vault, err := ca.NewServer(t.Context(), "127.0.0.1", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch call := r.Method + " " + r.URL.Path; {
		case r.Header.Get("X-Vault-Token") != "agent-token":
			w.WriteHeader(http.StatusForbidden)
		case call == "GET /v1/auth/token/lookup-self":
			_, _ = io.WriteString(w, `{"data":{"ttl":3600,"renewable":false}}`)
		case call == "GET /v1/secret/data/ai":
			_, _ = io.WriteString(w, `{"data":{"data":{"openai":"`+testKey+`"},"metadata":{"version":1}}}`)
		default:
			t.Errorf("Vault got %s", call)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(vault.Close)
	dir := writeFiles(t, map[string]string{"token": "agent-token\n"})
	roots, token := filepath.Join(dir, "ca.pem"), filepath.Join(dir, "token")
	if err := ca.WriteFile(roots); err != nil {
		t.Fatal(err)
	}
	settings := []string{
		"RURALZ_VAULT_ADDR=" + vault.URL, "RURALZ_VAULT_CA_FILE=" + roots, "RURALZ_VAULT_ALLOWED_PREFIXES=secret/data/ai",
		"RURALZ_VAULT_AUTH=token", "RURALZ_VAULT_TOKEN_FILE=" + token,
	}
	for _, tc := range []struct {
		name, path, key string
		environ         []string
		cause           string
	}{
		{"a key", "secret/data/ai", "openai", settings, ""},
		{"a key that is not there", "secret/data/ai", "mistral", settings, `the secret holds no such key "mistral"`},
		{
			"a path that is not allowed", "secret/data/other", "openai", settings,
			"vault path secret/data/other: the Vault path lies under no RURALZ_VAULT_ALLOWED_PREFIXES prefix",
		},
		{
			"no settings", "secret/data/ai", "openai", nil,
			"RURALZ_VAULT_ADDR is unset: set the RURALZ_VAULT_* settings of a Node, or name a local file for it in --secret-overrides",
		},
		{"a setting without the address", "secret/data/ai", "openai", settings[1:2], "RURALZ_VAULT_CA_FILE: is set but RURALZ_VAULT_ADDR is not"},
		{
			"settings that lack two", "secret/data/ai", "openai", settings[:2],
			"RURALZ_VAULT_ALLOWED_PREFIXES: required setting is not set with RURALZ_VAULT_ADDR; RURALZ_VAULT_AUTH: required setting is not set with RURALZ_VAULT_ADDR",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newLab(t)
			s := l.mock(mockai.Config{Dialect: v1alpha1.AIDialectOpenAI})
			l.provider("main", v1alpha1.AIDialectOpenAI, s.URL(), keyFrom("vault", tc.path, tc.key), "a")
			l.environ = tc.environ
			r := l.calibrate()
			if tc.cause == "" {
				r.want(t, "calibrate", command.ExitOK, ratioDoc("main", "a", "1.5"), "")
				return
			}
			r.want(t, "calibrate", command.ExitNoResult, "", failed("a", "RZ-CFG-026: secretRef vault:"+tc.path+"#"+tc.key+": "+tc.cause))
		})
	}
}

// identities starts the identity provider that issues the tokens of the
// client gateway for the secret testKey.
func (l *lab) identities() *mockidp.Server {
	l.t.Helper()
	s, err := mockidp.Start(l.t.Context(), mockidp.Config{TLS: l.serverTLS(nil), Clients: map[string]string{"gateway": testKey}, Now: l.clk.Now})
	if err != nil {
		l.t.Fatal(err)
	}
	l.t.Cleanup(func() { _ = s.Close() })
	return s
}

// tokensFrom returns credentials.oauth2 of the client gateway at url, whose
// secret is in RURALZ_SECRET_CLIENT.
func tokensFrom(url string) string {
	return fmt.Sprintf("{oauth2: {tokenUrl: %q, clientId: gateway, clientSecret: {secretRef: {provider: env, name: RURALZ_SECRET_CLIENT}}, timeout: 30s}}", url)
}

// TestCalibrateOAuth2 obtains one access token for all models of a provider
// and sends it to the provider, and the client's secret to the token endpoint
// alone.
func TestCalibrateOAuth2(t *testing.T) {
	l := newLab(t)
	idp := l.identities()
	issued := func(token string) bool {
		for _, r := range idp.TokenRequests() {
			if r.AccessToken == token {
				return true
			}
		}
		return false
	}
	s := l.mock(mockai.Config{Dialect: v1alpha1.AIDialectGemini, Credentials: mockai.Credentials{Token: issued}})
	l.provider("main", v1alpha1.AIDialectGemini, s.URL(), tokensFrom(idp.TokenURL()), "a", "b")
	l.environ = []string{"RURALZ_SECRET_CLIENT=" + testKey}
	r := l.calibrate()
	r.want(t, "calibrate", command.ExitOK, ratioDoc("main", "a", "1.5")+"      - model: b\n        ratio: \"1.5\"\n", "")
	if n := len(idp.TokenRequests()); n != 1 {
		t.Errorf("%d token requests, want 1", n)
	}
	for _, c := range s.Calls() {
		if c.Auth != mockai.AuthToken {
			t.Errorf("a call authenticated by %q, want the token", c.Auth)
		}
	}
}

// TestCalibrateOAuth2Failures reports a token that cannot be obtained once
// per model, after one request for it and no call of the provider.
func TestCalibrateOAuth2Failures(t *testing.T) {
	for _, tc := range []struct {
		name, secret string
		answer       mockidp.Override
		cause        string
	}{
		{"another secret", "another", mockidp.Override{}, "RZ-AUTH-020: token endpoint answered status 401 with error invalid_client"},
		{"a redirect", testKey, mockidp.Override{Status: 307, Body: []byte("{}")}, `RZ-AUTH-020: token request: Post "URL": egress: redirect not followed: status 307`},
		{"a failure", testKey, mockidp.Override{Status: 500, Body: []byte(`{"error":"` + testKey + `"}`)}, "RZ-AUTH-020: token endpoint answered status 500"},
		{"no secret", "", mockidp.Override{}, "RZ-CFG-026: secretRef env:RURALZ_SECRET_CLIENT: environment variable is not set"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newLab(t)
			idp := l.identities()
			idp.SetTokenOverride(tc.answer)
			s := l.mock(mockai.Config{Dialect: v1alpha1.AIDialectGemini, Credentials: mockai.Credentials{Token: func(string) bool { return true }}})
			l.provider("main", v1alpha1.AIDialectGemini, s.URL(), tokensFrom(idp.TokenURL()), "a", "b")
			want := 0
			if tc.secret != "" {
				l.environ, want = []string{"RURALZ_SECRET_CLIENT=" + tc.secret}, 1
			}
			cause := strings.Replace(tc.cause, "URL", idp.TokenURL(), 1)
			l.calibrate().want(t, "calibrate", command.ExitNoResult, "", failed("a", cause)+failed("b", cause))
			if n, m := len(idp.TokenRequests()), len(s.Calls()); n != want || m != 0 {
				t.Errorf("%d token requests and %d calls, want %d and 0", n, m, want)
			}
		})
	}
}

// TestCalibrateOAuth2Expiry counts the next model with a new token when the
// first one expired meanwhile, and reports for that model alone that none
// could be obtained.
func TestCalibrateOAuth2Expiry(t *testing.T) {
	for _, tc := range []struct {
		name   string
		answer mockidp.Override
	}{
		{"a new token", mockidp.Override{}},
		{"no new token", mockidp.Override{Status: 500, Body: []byte("{}")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newLab(t)
			idp, err := mockidp.Start(t.Context(), mockidp.Config{
				TLS: l.serverTLS(nil), Clients: map[string]string{"gateway": testKey}, Now: l.clk.Now, TokenTTL: 10 * time.Second,
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = idp.Close() })
			var expire sync.Once
			s := l.mock(mockai.Config{
				Dialect: v1alpha1.AIDialectGemini,
				Credentials: mockai.Credentials{Token: func(token string) bool {
					issued := idp.TokenRequests()
					return token == issued[len(issued)-1].AccessToken
				}},
				Count: func(string) int64 {
					expire.Do(func() {
						idp.SetTokenOverride(tc.answer)
						l.clk.Advance(11 * time.Second)
					})
					return 6
				},
			})
			l.provider("main", v1alpha1.AIDialectGemini, s.URL(), tokensFrom(idp.TokenURL()), "a", "b")
			l.environ = []string{"RURALZ_SECRET_CLIENT=" + testKey}
			r := l.calibrate()
			if tc.answer.Status == 0 {
				r.want(t, "calibrate", command.ExitOK, ratioDoc("main", "a", "1.5")+"      - model: b\n        ratio: \"1.5\"\n", "")
				return
			}
			before := strings.TrimSuffix(failed("b", "RZ-AUTH-020: "), "\n")
			if r.code != command.ExitNoResult || r.stdout != ratioDoc("main", "a", "1.5") || !strings.HasPrefix(r.stderr, before) ||
				!strings.HasSuffix(r.stderr, "token endpoint answered status 500\n") || strings.Count(r.stderr, "\n") != 1 {
				t.Errorf("calibrate = exit %d, stdout\n%s\nstderr %q", r.code, r.stdout, r.stderr)
			}
		})
	}
}

// signed are credentials that sign with static keys, whose secret nothing
// holds.
const signed = "{sigv4: {region: eu-central-1, source: static, accessKeyId: AKIDEXAMPLE, secretAccessKey: {secretRef: {provider: env, name: RURALZ_SECRET_UNSET}}}}"

// TestCalibrateSigned cannot measure a provider with credentials.sigv4 and
// says what to do instead: an Environment whose overlay gives the provider an
// API key of Amazon Bedrock and a baseUrl.
func TestCalibrateSigned(t *testing.T) {
	l := newLab(t)
	s := l.mock(mockai.Config{Dialect: v1alpha1.AIDialectBedrock})
	l.provider("main", v1alpha1.AIDialectBedrock, "", signed, "amazon.nova-pro")
	l.calibrate().want(t, "sigv4", command.ExitNoResult, "", failed("amazon.nova-pro",
		"ruralz cannot sign for credentials.sigv4: measure it with an Environment whose overlay sets "+
			"credentials.sigv4 to null, credentials.apiKey to an Amazon Bedrock API key and baseUrl to the endpoint"))

	bundle, err := os.ReadFile(filepath.Join(l.bundle(), "ruralz.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	dir := writeBundle(t, map[string]string{
		"ruralz.yaml": string(bundle),
		"overlays/prod/key.yaml": "apiVersion: ruralz/v1alpha1\nkind: AIProvider\nmetadata: {name: main}\nspec:\n  baseUrl: " + s.URL() +
			"\n  credentials:\n    sigv4: null\n    apiKey: {secretRef: {provider: env, name: RURALZ_SECRET_KEY}}\n",
	})
	l.environ = []string{"RURALZ_SECRET_KEY=" + testKey}
	l.run(dir, "--prompts", writeFile(t, "prompts.txt", testPrompt), "--env", "prod", "--environments", writeFile(t, "environments.yaml", environments)).
		want(t, "an API key", command.ExitOK, ratioDoc("main", "amazon.nova-pro", "1.5"), "")
}

// TestCalibratePrivate prints neither the credential nor the text when the
// provider repeats both wherever an answer has room for them.
func TestCalibratePrivate(t *testing.T) {
	for _, status := range []int{200, 302, 400, 401, 500} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			l := newLab(t)
			base := l.serve(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				for _, name := range []string{"Location", "Retry-After", "Www-Authenticate", "Content-Type", "X-Request-Id"} {
					w.Header().Set(name, r.Header.Get("Authorization"))
				}
				w.WriteHeader(status)
				_, _ = fmt.Fprintf(w, `{"error":{"message":%q,"code":%q},"input_tokens":%q}`, body, r.Header.Get("Authorization"), testKey) //nolint:gosec // G705: the answer of a test's server.
			})
			l.provider("main", v1alpha1.AIDialectOpenAI, base, ownKey, "a")
			if r := l.calibrate(); r.code != command.ExitNoResult || r.stdout != "" || strings.Count(r.stderr, "\n") != 1 {
				t.Errorf("calibrate = exit %d, stdout %q, stderr %q", r.code, r.stdout, r.stderr)
			}
		})
	}
}

// TestCalibrateUserInformation leaves user information in a baseUrl, which
// validation warns of, out of the call, whose credential is that of the
// provider.
func TestCalibrateUserInformation(t *testing.T) {
	l := newLab(t)
	s := l.mock(mockai.Config{Dialect: v1alpha1.AIDialectOpenAI})
	l.provider("main", v1alpha1.AIDialectOpenAI, strings.Replace(s.URL(), "https://", "https://user:"+testKey+"@", 1), ownKey, "a")
	r := l.calibrate()
	if r.code != command.ExitOK || r.stdout != ratioDoc("main", "a", "1.5") || !strings.Contains(r.stderr, " warning RZ-CFG-013 AIProvider/main spec.baseUrl: ") {
		t.Errorf("calibrate = exit %d, stdout\n%s\nstderr %q", r.code, r.stdout, r.stderr)
	}
	if calls := s.Calls(); len(calls) != 1 || calls[0].Auth != mockai.AuthKey || calls[0].Problem != "" {
		t.Errorf("calls = %+v", calls)
	}
}
