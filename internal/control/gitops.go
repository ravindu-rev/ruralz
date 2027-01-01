// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"net/http"
	"path/filepath"
	"slices"

	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/builder"
	"github.com/ravindu-rev/ruralz/internal/control/config"
	"github.com/ravindu-rev/ruralz/internal/control/definition"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/control/gitops"
	"github.com/ravindu-rev/ruralz/internal/control/registry"
	"github.com/ravindu-rev/ruralz/internal/control/rest"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// componentGitOps is the process-log component of the Git source and the
// Revision builder.
const componentGitOps = "gitops"

// gitDir holds the fetched repositories in the data directory: a cache
// that any leader fetches anew.
const gitDir = "git"

// sources is what the sources of Revisions, Git, CRDs and pushes, share:
// the client of the registries[] allowlist, which the online check and the
// Plugin pull relay fetch through, the Revision builder, the applier of
// Environments and Clusters, and the Git source. A regional relay has the client
// alone.
type sources struct {
	registries  *registry.Client
	builder     *builder.Builder
	definitions *definition.Applier
	git         *gitops.Controller
}

// gitService builds r.sources and returns the Git source's service, which
// runs on the leader (docs/architecture/04-control-plane-and-gitops.md
// "GitOps model"). r.live, when the Control Stream has set it before,
// keeps the Revisions Nodes run from being pruned.
func (r *replica) gitService() (service, error) {
	log := r.rt.Logger(componentGitOps)
	meter := r.rt.Meter()
	failures, err := meter.Named(catalog.ControlBuildFailuresTotal, catalog.Counter)
	if err != nil {
		return service{}, err
	}
	fetches := map[bool]emit.Counter{}
	for ok, result := range map[bool]string{true: "success", false: "failure"} {
		if fetches[ok], err = meter.Counter(catalog.ControlGitFetchesTotal, result); err != nil {
			return service{}, err
		}
	}
	s := sources{registries: r.registryClient(r.pluginTrustPolicy)}
	if s.builder, err = builder.New(builder.Options{
		Store: r.store, Signer: r.keys.Signer, PolicyArtifacts: s.registries.Policies(), PluginArtifacts: s.registries.Plugins(),
		PinnedImages: s.registries.Pinned(),
		Signatures: func(artifact string) (fleet.ArtifactSignature, bool) {
			found, ok := s.registries.Signatures(artifact)
			return fleet.ArtifactSignature{Artifact: artifact, Signers: found.Signers, Unverified: found.Unverified}, ok
		},
		Live: r.live, Clock: r.clk, Logger: log, Serving: r.o.Serving, Releases: r.o.Releases,
		Failed: func(environment, code string) { failures.Add(1, environment, code) },
	}); err != nil {
		return service{}, err
	}
	s.definitions = definition.New(definition.Options{Store: r.store, Active: r.definesBy, Clock: r.clk, Logger: log})
	if s.git, err = gitops.New(gitops.Options{
		Dir: filepath.Join(r.dir.Root, gitDir), Store: r.store, Builder: s.builder, Definitions: s.definitions,
		Config: r.cfg.Load, SigningKeys: r.access.SigningKeys, Trust: r.trustName,
		Actor:   audit.Actor{Kind: audit.ActorReplica, Name: r.id},
		Fetched: func(ok bool) { fetches[ok].Add(0, 1) },
		Kept: func(environments []string) {
			failures.Keep(func(values []string) bool { return slices.Contains(environments, values[0]) })
		},
		Proxy: http.ProxyFromEnvironment, Clock: r.clk, Logger: log,
	}); err != nil {
		return service{}, err
	}
	r.sources = s
	return service{name: "gitops", lead: s.git.Run}, nil
}

// registryClient returns the client of the registries of registries[], which checks
// signatures under trustPolicy.
func (r *replica) registryClient(trustPolicy func() ([]byte, error)) *registry.Client {
	return registry.New(registry.Options{
		Registries:  func() []config.Registry { return r.cfg.Load().Registries },
		TrustPolicy: trustPolicy, RootCAs: r.o.RegistryCAs, Proxy: http.ProxyFromEnvironment, Clock: r.clk,
	})
}

// definesBy reports whether the process configuration runs a source of
// Environment and Cluster definitions: control/ of the git.url repository,
// or the CRDs.
func (r *replica) definesBy(kind fleet.SourceKind) bool {
	c := r.cfg.Load()
	switch kind {
	case fleet.SourceGit:
		return c.Git.URL != ""
	case fleet.SourceCRD:
		return c.CRD.ControlKinds
	default:
		return false
	}
}

// pluginTrustPolicy returns the Plugin trust policy in force: that of the
// accepted anchor set, under which Nodes verify too, and before a set is
// accepted the process configuration's, which the next one carries.
func (r *replica) pluginTrustPolicy() ([]byte, error) {
	set, ok, err := r.keys.AcceptedAnchorSet()
	if err != nil {
		return nil, err
	}
	if ok {
		return set.PluginTrustPolicy, nil
	}
	return r.cfg.Load().PluginTrustPolicy, nil
}

// trustName names the Plugin trust policy in force by its digest: builds
// whose online check failed under another one are made again.
func (r *replica) trustName() string {
	policy, err := r.pluginTrustPolicy()
	if err != nil {
		r.log.Warn("the Plugin trust policy cannot be read", slog.String(catalog.KeyError, err.Error()))
		return ""
	}
	sum := sha256.Sum256(policy)
	return hex.EncodeToString(sum[:])
}

// gitOps is the REST API's access to the sources.
func (r *replica) gitOps() *rest.GitOps {
	o := &rest.GitOps{
		Source: r.sources.git, Builder: r.sources.builder,
		AllowUngated: func(environment string) bool { return slices.Contains(r.cfg.Load().Sources.AllowUngated, environment) },
	}
	if r.definitions != nil {
		o.CustomResources = r.definitions.States
	}
	return o
}
