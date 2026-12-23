// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration && linux

package topologies_test

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/testkit/gitserver"
)

// forge is the Git forge that holds the repositories of a scenario.
type forge struct {
	*gitserver.Server
	r *rig
	// hooks are the secrets that sign the webhooks of each repository.
	hooks map[string]string
}

// newForge starts a forge at the harness's address addr, whose repositories
// need a token.
func newForge(t *testing.T, r *rig, addr string) *forge {
	t.Helper()
	return &forge{
		Server: gitserver.Start(t, gitserver.Options{User: "ruralz", Token: r.Canary(), Address: addr}),
		r:      r, hooks: map[string]string{},
	}
}

// binding is an entry of git.bundles[]: the Environment whose Bundle lies in
// a directory of another repository of the forge, on a branch of its own.
type binding struct{ environment, repository, branch, directory string }

// settings is the process configuration of a deployment whose repository is
// name, with the webhooks that tell it of a commit there or in a repository
// of bindings.
func (f *forge) settings(t *testing.T, name string, bindings ...binding) string {
	t.Helper()
	access := func(name, indent string) string {
		return fmt.Sprintf("%[1]surl: %[2]s\n%[1]scredentialsFile: %[3]s\n%[1]scaFile: %[4]s\n", indent, f.URL(name), f.CredentialsFile(t), f.CAFile(t))
	}
	webhook := func(name string) string {
		return fmt.Sprintf("  - source: %s\n    secretFile: %s\n", f.URL(name), f.webhookSecret(t, name, "webhook-secret"))
	}
	git, webhooks := "git:\n"+access(name, "  "), "webhooks:\n"+webhook(name)
	for i, b := range bindings {
		if i == 0 {
			git += "  bundles:\n"
		}
		git += fmt.Sprintf("    - environments: [%s]\n      branch: %s\n      directory: %s\n%s", b.environment, b.branch, b.directory, access(b.repository, "      "))
		webhooks += webhook(b.repository)
	}
	return git + webhooks
}

// webhookSecret gives the webhook of the repository name a new secret, and
// returns the file that hands it to a deployment.
func (f *forge) webhookSecret(t *testing.T, name, file string) string {
	t.Helper()
	f.hooks[name] = f.r.Canary()
	return f.r.file(t, "forge/"+name+"-"+file, []byte(f.hooks[name]))
}

// repository is a repository of the forge, whose commits a deployment
// follows.
type repository struct {
	*gitserver.Repo
	f *forge
	d *deployment
	// name is its name, and branch the one the deployment tracks.
	name, branch string
}

// repository creates the repository name, whose commits d follows on branch.
func (f *forge) repository(d *deployment, name, branch string) *repository {
	return &repository{Repo: f.Create(name), f: f, d: d, name: name, branch: branch}
}

// commit commits files as author pushes it, unsigned unless they have a key,
// and returns its ID.
func (g *repository) commit(t *testing.T, author *author, message string, files map[string]string) string {
	t.Helper()
	c := gitserver.Commit{Files: gitserver.Text(files), Message: message, Time: g.f.r.Now()}
	if author != nil {
		c.Author = author.name
		if author.key != nil {
			c.Sign = author.key.Sign
		}
	}
	return g.Commit(t, g.branch, c)
}

// author is who commits, with the key that signs their commits.
type author struct {
	name string // NAME <EMAIL>
	key  *gitserver.SigningKey
}

// push commits files as somebody without an account, and the forge tells
// the deployment.
func (g *repository) push(t *testing.T, message string, files map[string]string) string {
	t.Helper()
	return g.pushAs(t, nil, message, files)
}

// pushAs commits files as author, and the forge tells the deployment with
// the repository's webhook.
func (g *repository) pushAs(t *testing.T, by *author, message string, files map[string]string) string {
	t.Helper()
	id := g.commit(t, by, message, files)
	g.d.do(t, g.hook(), nil)
	return id
}

// hook is what the forge tells the deployment after a push, signed with the
// secret of the repository's webhook.
func (g *repository) hook() call {
	body := []byte(`{"ref":"refs/heads/` + g.branch + `"}`)
	mac := hmac.New(sha256.New, []byte(g.f.hooks[g.name]))
	mac.Write(body)
	return call{
		method: http.MethodPost, path: "/api/v1/hooks/git", in: body, want: http.StatusAccepted,
		header: http.Header{"X-Hub-Signature-256": {"sha256=" + hex.EncodeToString(mac.Sum(nil))}},
	}
}

// environment is a document of control/environments.yaml, with a spec in
// flow style.
func environment(name, spec string) string {
	return "---\napiVersion: ruralz/v1alpha1\nkind: Environment\nmetadata: {name: " + name + "}\nspec: " + spec + "\n"
}

// cluster is a document of control/clusters.yaml, with a Rollout plan in
// flow style.
func cluster(name, env, rollout string) string {
	return `---
apiVersion: ruralz/v1alpha1
kind: Cluster
metadata: {name: ` + name + `}
spec:
  environment: ` + env + `
  region: eu-west-1
  rollout: ` + rollout + "\n"
}

// The Rollout plans of the Clusters: at once, or a canary first, whose gate
// asks for a minute.
const (
	atOnce     = "{strategy: all-at-once, autoRollback: true}"
	withCanary = "{strategy: canary, canary: {percent: 10, bake: 1m}, autoRollback: true}"
)

// release is one release of the Bundle of a shop: what its Nodes serve.
type release struct {
	// upstream is the address of its Upstream.
	upstream string
	// key is the API key of its Consumer, and second one more, "" for none.
	key, second string
	// version is what the response header X-Release names.
	version string
	// driver is the Gateway's State Store, "" for the process setting.
	driver string
	// plugin is the image of the Plugin of the blocked Route, "" for none.
	plugin string
}

// httpPort is the port of a shop's listener.
const httpPort = 8080

// The paths of a shop's Routes. Each needs a Consumer's API key; limited and
// burst also count against a limit of all Nodes together, of sharedLimit
// requests a day and of as many a minute, and blocked runs the Plugin of a
// release that has one.
const (
	ordersPath  = "/orders"
	limitedPath = "/limited"
	burstPath   = "/burst"
	blockedPath = "/blocked"
)

const sharedLimit = 60

// bundle is the Bundle as its directory in the repository holds it. Its
// timeouts leave a request the time it takes while the clock runs fast.
func (v release) bundle() string {
	store := ""
	if v.driver != "" {
		store = "  stateStore: {driver: " + v.driver + "}\n"
	}
	keys := `{name: primary, hash: "` + keyHash(v.key) + `"}`
	if v.second != "" {
		keys += `, {name: second, hash: "` + keyHash(v.second) + `"}`
	}
	plugin := ""
	if v.plugin != "" {
		plugin = strings.ReplaceAll(blocked, "IMAGE", v.plugin)
	}
	return strings.NewReplacer(
		"STORE\n", store, "UPSTREAM", v.upstream, "KEYS", keys, "VERSION", v.version, "LIMIT", fmt.Sprint(sharedLimit),
	).Replace(`apiVersion: ruralz/v1alpha1
kind: Gateway
metadata: {name: edge}
spec:
  listeners:
    - {name: http, protocol: http, port: 8080}
STORE
---
apiVersion: ruralz/v1alpha1
kind: Upstream
metadata: {name: shop}
spec:
  protocol: http
  endpoints: [{address: "UPSTREAM"}]
  connectTimeout: 5m
  timeout: 5m
  healthCheck: {stallTimeout: 5m}
---
apiVersion: ruralz/v1alpha1
kind: Consumer
metadata: {name: alice}
spec:
  credentials:
    apiKeys: [KEYS]
---
apiVersion: ruralz/v1alpha1
kind: Policy
metadata: {name: api-key}
spec:
  type: auth.api-key
  config: {}
---
apiVersion: ruralz/v1alpha1
kind: Policy
metadata: {name: release}
spec:
  type: headers
  config:
    response:
      set: [{name: x-release, value: "VERSION"}]
---
apiVersion: ruralz/v1alpha1
kind: Policy
metadata: {name: shared-limit}
spec:
  type: ratelimit
  config:
    key: consumer.name
    limits: [{requests: LIMIT, window: 24h}]
---
apiVersion: ruralz/v1alpha1
kind: Policy
metadata: {name: shared-burst}
spec:
  type: ratelimit
  config:
    key: consumer.name
    limits: [{requests: LIMIT, window: 1m}]
---
apiVersion: ruralz/v1alpha1
kind: Route
metadata: {name: orders}
spec:
  match:
    path: {prefix: /orders}
  timeout: 5m
  policies: [{name: api-key}, {name: release}]
  upstreams: [{name: shop}]
---
apiVersion: ruralz/v1alpha1
kind: Route
metadata: {name: limited}
spec:
  match:
    path: {prefix: /limited}
  timeout: 5m
  policies: [{name: api-key}, {name: shared-limit}]
  upstreams: [{name: shop}]
---
apiVersion: ruralz/v1alpha1
kind: Route
metadata: {name: burst}
spec:
  match:
    path: {prefix: /burst}
  timeout: 5m
  policies: [{name: api-key}, {name: shared-burst}]
  upstreams: [{name: shop}]
`) + plugin
}

// keyHash is an API key as a Bundle and a revocation name it.
func keyHash(key string) string {
	sum := sha256.Sum256([]byte(key))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// broken is the Bundle of a release whose first Route names an Upstream
// that is gone, which brokenCode reports.
func (v release) broken() string {
	return strings.Replace(v.bundle(), "upstreams: [{name: shop}]", "upstreams: [{name: gone}]", 1)
}

const brokenCode = "RZ-CFG-009"

// blocked is the Route of a release with a Plugin, which answers in place
// of the Upstream.
const blocked = `---
apiVersion: ruralz/v1alpha1
kind: Plugin
metadata: {name: block}
spec:
  image: IMAGE
  abi: ruralz.plugin.v1
  phases: [onRequestHeaders]
  capabilities: [response.send]
---
apiVersion: ruralz/v1alpha1
kind: Policy
metadata: {name: block}
spec:
  type: plugin
  plugin: block
  filterClass: authz
  failureMode: closed
  config: {}
---
apiVersion: ruralz/v1alpha1
kind: Route
metadata: {name: blocked}
spec:
  match:
    path: {prefix: /blocked}
  policies: [{name: block}]
  upstreams: [{name: shop}]
`
