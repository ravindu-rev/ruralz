// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"errors"
	"strings"
	"testing"
)

// TestParseRemote reads the three URL forms with their defaults and refuses
// every other, a URL that holds a credential included.
func TestParseRemote(t *testing.T) {
	for in, want := range map[string]Remote{
		"https://git.example/acme/platform.git":        {Scheme: "https", Host: "git.example", Port: 443, Path: "/acme/platform.git"},
		"https://git.example:8443/platform":            {Scheme: "https", Host: "git.example", Port: 8443, Path: "/platform"},
		"https://[2001:db8::1]/platform":               {Scheme: "https", Host: "2001:db8::1", Port: 443, Path: "/platform"},
		"ssh://git.example/acme/platform.git":          {Scheme: "ssh", User: "git", Host: "git.example", Port: 22, Path: "/acme/platform.git"},
		"ssh://deploy@git.example:2222/platform.git":   {Scheme: "ssh", User: "deploy", Host: "git.example", Port: 2222, Path: "/platform.git"},
		"git@git.example:acme/platform.git":            {Scheme: "ssh", User: "git", Host: "git.example", Port: 22, Path: "acme/platform.git"},
		"git.example:acme/platform.git":                {Scheme: "ssh", User: "git", Host: "git.example", Port: 22, Path: "acme/platform.git"},
		"org-1234@[2001:db8::1]:acme/platform.git":     {Scheme: "ssh", User: "org-1234", Host: "2001:db8::1", Port: 22, Path: "acme/platform.git"},
		"https://git.example/%61cme/with%20space.git/": {Scheme: "https", Host: "git.example", Port: 443, Path: "/acme/with space.git/"},
	} {
		got, err := ParseRemote(in)
		if err != nil || got != want {
			t.Errorf("ParseRemote(%q) = %+v, %v, want %+v", in, got, err, want)
		}
	}
	if got := (Remote{Host: "2001:db8::1", Port: 22}).Address(); got != "[2001:db8::1]:22" {
		t.Errorf("Address = %s", got)
	}
	for in, want := range map[string]string{ //nolint:gosec // G101: made-up URLs.
		"http://git.example/platform.git":            `scheme "http" is not https or ssh`,
		"git://git.example/platform.git":             `scheme "git"`,
		"file:///srv/platform.git":                   `scheme "file"`,
		"/srv/platform.git":                          "not https://HOST/PATH",
		"https://user:s3cret@git.example/x.git":      "names no user or password",
		"https://token@git.example/x.git":            "names no user or password",
		"ssh://git:s3cret@git.example/x.git":         "holds no password",
		"https://git.example":                        "no repository path",
		"https://git.example/":                       "no repository path",
		"git@git.example:":                           "no repository path",
		"git@git.example:-oProxyCommand=x":           "no repository path",
		"https://git.example/../x":                   "no repository path",
		"https://git.example/x?token=1":              "no query or fragment",
		"https://git.example/x#main":                 "no query or fragment",
		"https://git.example:0/x":                    "port",
		"https://git.example:99999/x":                "port",
		"https:///x":                                 "host",
		"https://git example/x":                      "no space",
		"ssh://git.example/x' && id":                 "no space, quote",
		"-l@git.example:x":                           "SSH user",
		"https://git.example/x\nhttps://evil/y":      "no space",
		"":                                           "not https://HOST/PATH",
		"https://git.ex%61mple:44x/platform.git/%zz": "not a URL",
	} {
		if _, err := ParseRemote(in); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("ParseRemote(%q) = %v, want %q", in, err, want)
		}
	}
}

// TestGitDefaults fills in the branch and the directory, and lists each
// tracked repository branch once.
func TestGitDefaults(t *testing.T) {
	c, err := Parse(t.Context(), []byte(`keyEncryptionKeyFile: /k
git:
  url: https://git.example/platform.git
  bundles:
    - url: https://git.example/platform.git
      directory: teams/payments
      environments: [payments]
    - url: https://git.example/platform.git
      branch: next
      environments: [next]
`), "c.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if c.Git.Branch != "main" || c.Git.Bundles[0].Branch != "main" || c.Git.Bundles[0].Directory != "teams/payments" || c.Git.Bundles[1].Directory != "bundle" {
		t.Errorf("Parse = %+v", c.Git)
	}
	if got := c.Repositories(); len(got) != 2 || got[0] != c.Git.Repository || got[1].Branch != "next" {
		t.Errorf("Repositories = %+v", got)
	}
	if got := (&Config{}).Repositories(); got != nil {
		t.Errorf("Repositories without git.url = %+v", got)
	}
}

// TestBundleOf finds the Bundle of an Environment: its own git.bundles[]
// entry's, the default one, or none.
func TestBundleOf(t *testing.T) {
	c, err := Parse(t.Context(), []byte(`keyEncryptionKeyFile: /k
git:
  url: https://git.example/platform.git
  bundles:
    - url: https://git.example/payments.git
      branch: release
      directory: gateway
      environments: [payments, payments-dev]
    - url: https://git.example/platform.git
      directory: .
      environments: [root]
crd:
  bindings:
    - namespace: edge
      environment: cluster
`), "c.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for environment, want := range map[string]struct {
		url, branch, directory string
		ok                     bool
	}{
		"payments":     {"https://git.example/payments.git", "release", "gateway", true},
		"payments-dev": {"https://git.example/payments.git", "release", "gateway", true},
		"root":         {"https://git.example/platform.git", "main", ".", true},
		"prod":         {"https://git.example/platform.git", "main", "bundle", true},
		"cluster":      {},
	} {
		r, directory, ok := c.BundleOf(environment)
		if r.URL != want.url || r.Branch != want.branch || directory != want.directory || ok != want.ok {
			t.Errorf("BundleOf(%s) = %+v, %q, %t, want %+v", environment, r, directory, ok, want)
		}
	}
	if r, directory, ok := (&Config{}).BundleOf("prod"); ok || r != (Repository{}) || directory != "" {
		t.Errorf("BundleOf without git.url = %+v, %q, %t", r, directory, ok)
	}
}

// TestParseRefusesSources refuses every invalid setting of the Git sources,
// webhooks, registries and ungated sources, naming the setting.
func TestParseRefusesSources(t *testing.T) {
	https := "git:\n  url: https://git.example/platform.git\n"
	bundles := func(entries string) string { return https + "  bundles:\n" + entries }
	for name, tc := range map[string]struct{ in, want string }{
		"bundles without git.url":        {"git:\n  bundles:\n    - url: https://git.example/x.git\n      environments: [a]\n", "need git.url"},
		"a branch without git.url":       {"git:\n  branch: main\n", "need git.url"},
		"a URL holding a token":          {"git:\n  url: https://token@git.example/platform.git\n", "git.url: an https URL names no user"},
		"a cleartext URL":                {"git:\n  url: http://git.example/platform.git\n", "git.url: scheme"},
		"an SSH URL without a key":       {"git:\n  url: git@git.example:platform.git\n  knownHostsFile: /h\n", "git needs credentialsFile"},
		"an SSH URL without host keys":   {"git:\n  url: git@git.example:platform.git\n  credentialsFile: /k\n", "git needs knownHostsFile"},
		"a CA file for an SSH URL":       {"git:\n  url: git@git.example:platform.git\n  credentialsFile: /k\n  knownHostsFile: /h\n  caFile: /c\n", "git.caFile is for an https URL"},
		"host keys for an https URL":     {https + "  knownHostsFile: /h\n", "git.knownHostsFile is for an SSH URL"},
		"a relative known hosts path":    {https + "  knownHostsFile: known_hosts\n", "git.knownHostsFile \"known_hosts\" is not an absolute path"},
		"a relative bundle CA path":      {bundles("    - url: https://git.example/x.git\n      caFile: ca\n      environments: [a]\n"), "git.bundles[0].caFile \"ca\" is not an absolute path"},
		"an invalid branch":              {https + "  branch: feature..x\n", "git.branch \"feature..x\": not a branch name"},
		"a branch that is an option":     {https + "  branch: --upload-pack=x\n", "not a branch name"},
		"a lock file as a branch":        {https + "  branch: a/b.lock\n", "not a branch name"},
		"an entry without a url":         {bundles("    - environments: [a]\n"), "git.bundles[0] needs url"},
		"an entry without Environments":  {bundles("    - url: https://git.example/x.git\n"), "git.bundles[0] needs environments[]"},
		"an entry's invalid Environment": {bundles("    - url: https://git.example/x.git\n      environments: [Prod]\n"), `"Prod" is not an Environment name`},
		"a directory outside":            {bundles("    - url: https://git.example/x.git\n      directory: ../x\n      environments: [a]\n"), "git.bundles[0].directory"},
		"an absolute directory":          {bundles("    - url: https://git.example/x.git\n      directory: /x\n      environments: [a]\n"), "git.bundles[0].directory"},
		"a directory not clean":          {bundles("    - url: https://git.example/x.git\n      directory: a/./b\n      environments: [a]\n"), "git.bundles[0].directory"},
		"an Environment bound twice": {
			bundles("    - url: https://git.example/x.git\n      environments: [a]\n    - url: https://git.example/y.git\n      environments: [a]\n"),
			"git.bundles[1].environments: a is already bound by git.bundles[0]",
		},
		"a branch fetched with other credentials": {
			bundles("    - url: https://git.example/platform.git\n      credentialsFile: /t\n      environments: [a]\n"),
			"git.bundles[0]: branch main of https://git.example/platform.git is tracked already, with another credentialsFile",
		},
		"a bundle's branch fetched with another CA": {
			bundles("    - url: https://git.example/x.git\n      environments: [a]\n    - url: https://git.example/x.git\n      caFile: /c\n      environments: [b]\n"),
			"git.bundles[1]: branch main of https://git.example/x.git is tracked already",
		},
		"an Environment bound to a namespace": {
			bundles("    - url: https://git.example/x.git\n      environments: [a]\n") + "crd:\n  bindings:\n    - namespace: n\n      environment: a\n",
			"a is already bound by crd.bindings[]",
		},
		"a webhook of another repository": {https + "webhooks:\n  - source: https://git.example/other.git\n    secretFile: /s\n", "webhooks[0].source"},
		"a webhook without a secret":      {https + "webhooks:\n  - source: https://git.example/platform.git\n", "webhooks[0] needs secretFile"},
		"a webhook without git.url":       {"webhooks:\n  - source: https://git.example/platform.git\n    secretFile: /s\n", "webhooks[0].source"},
		"a registry with a path":          {"registries:\n  - host: ghcr.io/acme\n", "registries[0].host"},
		"a registry without a host":       {"registries:\n  - credentialsFile: /c\n", "registries[0].host"},
		"a redirect to an address":        {"registries:\n  - host: ghcr.io\n    redirectHosts: [blobs.example, \"https://store.example\"]\n", "registries[0].redirectHosts[1]"},
		"a redirect host listed twice":    {"registries:\n  - host: ghcr.io\n    redirectHosts: [blobs.example, Blobs.example]\n", `registries[0].redirectHosts[1] "Blobs.example" is listed twice`},
		"a registry listed twice":         {"registries:\n  - host: ghcr.io\n  - host: GHCR.io\n", `registries[1].host "GHCR.io" is listed twice`},
		"an ungated source's name":        {"sources:\n  allowUngated: [\"*\"]\n", `sources.allowUngated[0] "*" is not an Environment name`},
	} {
		_, err := Parse(t.Context(), []byte("keyEncryptionKeyFile: /k\n"+tc.in), "c.yaml")
		if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: Parse = %v, want ErrInvalid naming %q", name, err, tc.want)
		}
	}
}
