// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration && linux

package topologies_test

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/signing/signingtest"
	"github.com/ravindu-rev/ruralz/internal/testkit/ociregistry"
	"github.com/ravindu-rev/ruralz/internal/testkit/topology"
)

// The Environment of the edge sites, and where the Revisions of a site that
// pulls them lie in a registry.
const (
	edge           = "edge"
	shopRepository = "acme/shop"
	siteTag        = "site"
)

// How long a Node that follows a tag waits before it polls again at most:
// half as long again as its interval, and ten intervals after failed polls.
const (
	pollInterval = time.Minute // the default
	nextPoll     = pollInterval * 3 / 2
	retriedPoll  = pollInterval * 10
)

// TestT6Mirror is an edge site that pulls its Revisions from a mirror
// (docs/operations/01-deployment-topologies.md "T5 and T6: VMs with systemd
// and edge sites"): CI pushes signed Revisions to a registry that the site
// does not reach, and the site's Nodes, in file mode, pull them from its copy
// at the site, two by a tag and one by a digest, each verifying them offline.
func TestT6Mirror(t *testing.T) {
	set, ok := scenario(t, 8*time.Minute)
	if !ok {
		return
	}
	r := newRig(t, set, 0)
	center, err := r.AddNetwork("center")
	if err != nil {
		t.Fatal(err)
	}
	site, err := r.AddNetwork("site")
	if err != nil {
		t.Fatal(err)
	}
	up := r.upstream(t, site, "shop")
	origin, mirror := newRegistry(t, r, center), newRegistry(t, r, site)
	r.StartStateStore("site", topology.StateStoreOptions{})
	ci := newPipeline(t, r, "shop", origin)
	copies := func() { mirror.Mirror(origin.Server, shopRepository) }

	key := r.Canary()
	shop := func(version string) release { return release{upstream: up.Addr(), key: key, version: version} }
	r.file(t, "site/release.pem", ci.key.PublicKeyPEM(t))
	r.file(t, "site/publisher.pem", origin.publisher.PublicKeyPEM(t))
	settings := []string{
		"RURALZ_TRUST_POLICY_FILE=" + r.file(t, "site/trust-policy.yaml", []byte("environment: "+edge+"\nrevisions: {keys: [release.pem]}\nplugins: {keys: [publisher.pem]}\n")),
		"RURALZ_REGISTRY_AUTH_FILE=" + mirror.authFile,
		"GOMEMLIMIT=11981MiB",
	}
	tagged := "oci://" + mirror.Host() + "/" + shopRepository + ":" + siteTag
	digested := func(p pushed) string { return "oci://" + mirror.Host() + "/" + shopRepository + "@" + p.manifest }
	node := func(t *testing.T, name, source string, env ...string) *topology.Node {
		t.Helper()
		h, err := site.AddHost(name)
		if err != nil {
			t.Fatal(err)
		}
		list, err := r.AddNodes(t.Context(), 1, topology.NodeOptions{Source: source, Host: h, StateStore: "site", Env: slices.Concat(settings, env), NoWait: true})
		if err != nil {
			t.Fatal(err)
		}
		return list[0]
	}
	var (
		steady, eager, pinned *topology.Node
		nodes, followers      []*topology.Node
		first, second, third  pushed
	)

	step(t, "a Node waits for the first Revision", func(t *testing.T) {
		steady = node(t, "edge-1", tagged)
		r.until(t, realTime, steady.Name()+" says that it has no Revision", func() error { return unconfigured(t, steady) })
		v := shop("1")
		v.plugin = strings.Replace(origin.plugin(t), origin.Host(), mirror.Host(), 1)
		mirror.Mirror(origin.Server, pluginRepository)
		first = ci.push(t, edge, siteTag, v)
		copies()
		r.skips(t, retriedPoll)
		r.serves(t, realTime, first.revision, steady)
	})

	step(t, "by tag and by digest", func(t *testing.T) {
		eager = node(t, "edge-2", tagged, "RURALZ_OCI_POLL_INTERVAL=10s")
		pinned = node(t, "edge-3", digested(first))
		nodes, followers = []*topology.Node{steady, eager, pinned}, []*topology.Node{steady, eager}
		r.serves(t, realTime, first.revision, nodes...)
		r.answers(t, key, "1", nodes...)
		r.blocks(t, key, nodes...)
		r.lastKnownGood(t, realTime, first.revision, nodes...)
		r.degrades(t, realTime, nil, nodes...)
		// They share the limits that the State Store of the site counts.
		if admitted := r.admits(t, steady, limitedPath, key, sharedLimit/2) + r.admits(t, eager, limitedPath, key, sharedLimit); admitted != sharedLimit+1 {
			t.Errorf("two Nodes admit %d requests at once, want the limit they share, %d and one", admitted, sharedLimit)
		}
		// Whatever they verified, they verified here.
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		if c, err := steady.Host().Dial(ctx, origin.Host()); err == nil {
			_ = c.Close()
			t.Error("the site reaches the registry that CI pushes to")
		}
	})

	step(t, "a push reaches the Nodes that follow the tag", func(t *testing.T) {
		l := startLoad(t, key, nodes...)
		second = ci.push(t, edge, siteTag, shop("2"))
		copies()
		r.skips(t, 15*time.Second)
		r.serves(t, realTime, second.revision, eager)
		r.skips(t, nextPoll)
		r.serves(t, realTime, second.revision, steady)
		r.serves(t, realTime, first.revision, pinned)
		l.stop(t)
		r.answers(t, key, "2", followers...)
		r.answers(t, key, "1", pinned)
		r.lastKnownGood(t, realTime, second.revision, followers...)
	})

	step(t, "the mirror goes away", func(t *testing.T) {
		l := startLoad(t, key, nodes...)
		goes(t, true, mirror.front)
		before := mirror.front.Stats().Accepted
		for range 10 {
			r.skips(t, pollInterval)
			r.serves(t, realTime, second.revision, followers...)
			r.serves(t, realTime, first.revision, pinned)
		}
		if polls := mirror.front.Stats().Accepted - before; polls < 3 {
			t.Errorf("two Nodes polled the mirror %d times while it was away", polls)
		}
		r.degrades(t, realTime, nil, nodes...)
		for _, n := range followers {
			stdout, _ := n.Process().Output()
			if got := strings.Count(string(stdout), "configuration source cannot be read; the active Revision keeps serving"); got != 1 {
				t.Errorf("%s says %d times that it cannot read its source, want once", n.Name(), got)
			}
		}

		// The next Revision waits at the registry. Whichever Node restarts
		// boots its Last-Known-Good.
		third = ci.push(t, edge, siteTag, shop("3"))
		for i, n := range nodes {
			l.over(t, slices.Concat(nodes[:i], nodes[i+1:])...)
			ends(t, func() (int, error) { return n.Stop(t.Context()) })
			if err := n.Start(t.Context()); err != nil {
				t.Fatal(err)
			}
			want, version := second, "2"
			if n == pinned {
				want, version = first, "1"
			}
			r.serves(t, realTime, want.revision, n)
			r.answers(t, key, version, n)
			r.degrades(t, realTime, []string{lkgBoot}, n)
		}
		l.over(t, nodes...)
		l.stop(t)
	})

	step(t, "the mirror comes back", func(t *testing.T) {
		l := startLoad(t, key, nodes...)
		copies()
		goes(t, false, mirror.front)
		r.skips(t, retriedPoll)
		r.serves(t, realTime, third.revision, followers...)
		r.serves(t, realTime, first.revision, pinned)
		r.degrades(t, realTime, nil, nodes...)
		l.stop(t)
		r.answers(t, key, "3", followers...)
		r.answers(t, key, "1", pinned)
	})

	step(t, "what the mirror must not have them run", func(t *testing.T) {
		l := startLoad(t, key, nodes...)
		// Each case has the tag name another manifest at the site.
		for _, c := range []struct {
			name, code string
			tag        func(t *testing.T)
		}{
			{"an older Revision", "RZ-CFG-033", func(*testing.T) { mirror.Tag(shopRepository, siteTag, second.manifest) }},
			{"a Revision of another Environment", "RZ-CFG-033", func(t *testing.T) {
				other := ci.push(t, staging, staging, shop("staging"))
				copies()
				mirror.Tag(shopRepository, siteTag, other.manifest)
			}},
			{"an unsigned Revision", "RZ-CFG-033", func(t *testing.T) { mirror.unsigned(t, third.manifest) }},
			{"a Revision that somebody else signed", "RZ-CFG-033", func(t *testing.T) {
				other := newPipeline(t, r, "other", origin).push(t, edge, "other", shop("other"))
				copies()
				mirror.Tag(shopRepository, siteTag, other.manifest)
			}},
			{"content that is not the signed one", "RZ-CFG-027", func(t *testing.T) {
				signed := ci.push(t, edge, siteTag, shop("4"))
				mirror.Tamper(signed.revision, []byte("{}"))
				copies()
			}},
		} {
			t.Run(c.name, func(t *testing.T) {
				before := map[*topology.Node]float64{}
				for _, n := range nodes {
					before[n] = r.rejected(t, n, c.code)
				}
				c.tag(t)
				r.skips(t, nextPoll)
				for _, n := range followers {
					r.until(t, realTime, n.Name()+" refuses it with "+c.code, func() error {
						if got := r.rejected(t, n, c.code); got != before[n]+1 {
							return fmt.Errorf("it refused %v with that code, before %v", got, before[n])
						}
						return nil
					})
				}
				// It pulls a manifest that it refused once.
				for range 3 {
					r.skips(t, nextPoll)
					r.serves(t, realTime, third.revision, followers...)
				}
				for _, n := range followers {
					if got := r.rejected(t, n, c.code); got != before[n]+1 {
						t.Errorf("%s refused the same manifest %v times", n.Name(), got-before[n])
					}
					r.answers(t, key, "3", n)
				}
				if got := r.rejected(t, pinned, c.code); got != before[pinned] {
					t.Errorf("%s, which holds a digest, refused a Revision", pinned.Name())
				}
			})
		}
		r.degrades(t, realTime, nil, nodes...)

		// A Node that restarts meanwhile has a source, and boots its
		// Last-Known-Good all the same.
		l.over(t, steady, pinned)
		ends(t, func() (int, error) { return eager.Stop(t.Context()) })
		if err := eager.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		r.serves(t, realTime, third.revision, eager)
		r.degrades(t, realTime, []string{lkgBoot}, eager)
		r.answers(t, key, "3", eager)
		l.over(t, nodes...)
		l.stop(t)
	})

	step(t, "a rollback is a push", func(t *testing.T) {
		l := startLoad(t, key, nodes...)
		again := ci.push(t, edge, siteTag, shop("2"))
		if again.revision != second.revision || again.manifest == second.manifest {
			t.Errorf("the same Bundle was pushed as %+v and as %+v, want one Revision in two manifests", second, again)
		}
		copies()
		r.skips(t, nextPoll)
		r.serves(t, realTime, second.revision, followers...)
		r.degrades(t, realTime, nil, nodes...)
		l.stop(t)
		r.answers(t, key, "2", followers...)

		// The Node that holds a digest gets another one and restarts.
		if err := pinned.SetEnv(slices.Concat(settings, []string{"RURALZ_CONFIG=" + digested(again)})); err != nil {
			t.Fatal(err)
		}
		ends(t, func() (int, error) { return pinned.Stop(t.Context()) })
		if err := pinned.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		r.serves(t, realTime, second.revision, pinned)
		r.answers(t, key, "2", pinned)
	})
}

// pipeline is what CI does for a shop: it renders the Bundle of a release
// for an Environment, and pushes the Revision to a registry, signed with its
// key.
type pipeline struct {
	r    *rig
	name string
	to   *registry
	key  *signingtest.Key
	// The files of the key, of a trust policy that trusts it, and of the
	// Environments.
	keyFile, policyFile, environmentsFile string
}

// newPipeline returns the pipeline name, which pushes to a registry and
// signs with a key of its own.
func newPipeline(t *testing.T, r *rig, name string, to *registry) *pipeline {
	t.Helper()
	k, dir := signingtest.NewKey(t), "ci/"+name+"/"
	r.file(t, dir+"release.pem", k.PublicKeyPEM(t))
	return &pipeline{
		r: r, name: name, to: to, key: k,
		keyFile:          r.file(t, dir+"release.key", r.WithCanary(k.PKCS8PEM(t))),
		policyFile:       r.file(t, dir+"trust-policy.yaml", []byte("revisions: {keys: [release.pem]}\n")),
		environmentsFile: r.file(t, dir+"environments.yaml", []byte(environment(edge, "{}")+environment(staging, "{}"))),
	}
}

// pushed is an OCI Revision: the digest of its manifest, and that of the
// Revision.
type pushed struct{ manifest, revision string }

// push releases v for the Environment env under tag.
func (c *pipeline) push(t *testing.T, env, tag string, v release) pushed {
	t.Helper()
	bundle := filepath.Dir(c.r.file(t, "ci/"+c.name+"/bundle/ruralz.yaml", []byte(v.bundle())))
	ref := c.to.Host() + "/" + shopRepository + ":" + tag
	res, err := c.r.Ruralz(t.Context(), topology.Command{Args: []string{
		"bundle", "push", bundle, "--env", env, "--environments", c.environmentsFile, "--oci", ref, "--key", c.keyFile,
		"--trust-policy-file", c.policyFile, "--registry-auth-file", c.to.authFile,
	}})
	if err != nil {
		t.Fatal(err)
	}
	manifest, ok := strings.CutPrefix(strings.TrimSpace(res.Stdout), ref+"@")
	if res.Code != 0 || !ok {
		t.Fatal(res)
	}
	b, _ := c.to.Manifest(shopRepository, manifest)
	var m struct {
		Layers []ociregistry.Descriptor `json:"layers"`
	}
	if err := json.Unmarshal(b, &m); err != nil || len(m.Layers) != 1 {
		t.Fatalf("the registry holds as %s %s: %v", manifest, b, err)
	}
	return pushed{manifest: manifest, revision: m.Layers[0].Digest}
}

// unsigned has the site's tag name a copy of a manifest that nobody signed.
func (g *registry) unsigned(t *testing.T, manifest string) {
	t.Helper()
	b, _ := g.Manifest(shopRepository, manifest)
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	m["annotations"] = map[string]string{"org.opencontainers.image.created": "2026-01-01T00:00:00Z"}
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.PutManifest(shopRepository, siteTag, ociregistry.MediaTypeImageManifest, b); err != nil {
		t.Fatal(err)
	}
}
