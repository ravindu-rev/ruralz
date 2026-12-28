// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// The npm registry, and the TypeScript PDK's document there, which lists its
// versions; a scoped name has its slash escaped.
const (
	npmRegistry = "https://registry.npmjs.org/"
	npmDocument = npmRegistry + "@ruralz%2fpdk"
)

// npmRunner runs npm in a directory and returns what it writes to standard
// output and to standard error. With identity it sees the workflow's
// identity. Tests replace it.
type npmRunner func(ctx context.Context, dir string, identity bool, args ...string) (stdout, stderr []byte, err error)

// npmEnviron is the environment of npm in dir, made of environ: no setting
// and no token of the machine or its user reaches npm, only the identity of
// the workflow's job, and that only when identity says so.
func npmEnviron(environ []string, dir string, identity bool) []string {
	env := slices.DeleteFunc(slices.Clone(environ), func(kv string) bool {
		name, _, _ := strings.Cut(strings.ToUpper(kv), "=")
		switch {
		case strings.HasPrefix(name, "NPM_"), name == "NODE_AUTH_TOKEN":
			return true
		default:
			return !identity && strings.HasPrefix(name, "ACTIONS_ID_TOKEN_REQUEST_")
		}
	})
	return append(env,
		"NPM_CONFIG_USERCONFIG="+filepath.Join(dir, "user.npmrc"),
		"NPM_CONFIG_GLOBALCONFIG="+filepath.Join(dir, "global.npmrc"),
		"NPM_CONFIG_CACHE="+filepath.Join(dir, "cache"),
		"NPM_CONFIG_UPDATE_NOTIFIER=false")
}

// runNPMCommand is the npmRunner that executes npm, the one of the Node.js
// that scripts/install-tools.sh pins.
func runNPMCommand(ctx context.Context, dir string, identity bool, args ...string) (stdout, stderr []byte, err error) {
	var out, errs bytes.Buffer
	cmd := exec.CommandContext(ctx, "npm", args...) //nolint:gosec // Fixed subcommands and flags on a file of this process's temporary directory.
	cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = dir, npmEnviron(os.Environ(), dir, identity), &out, &errs
	err = cmd.Run()
	return out.Bytes(), errs.Bytes(), err
}

// publishNPMOptions are the flags of `releasekit publish-npm`.
type publishNPMOptions struct {
	// file is the audited package.
	file string
	// check only checks what npm holds, and publishes nothing.
	check bool
}

// npmDeps are what publish-npm reads and runs besides files; tests replace
// them.
type npmDeps struct {
	getenv func(string) string
	client *http.Client
	npm    npmRunner
	wait   func(ctx context.Context, d time.Duration) error
}

// integrity is the digest npm lists of a package: its SHA-512, as a
// Subresource Integrity string.
func integrity(data []byte) string {
	sum := sha512.Sum512(data)
	return "sha512-" + base64.StdEncoding.EncodeToString(sum[:])
}

// npmVersions is what the registry's document of a package lists.
type npmVersions struct {
	Versions map[string]struct {
		Dist struct {
			Integrity string `json:"integrity"`
			Tarball   string `json:"tarball"`
		} `json:"dist"`
	} `json:"versions"`
	// Time holds when each version was published. It keeps a version that
	// was unpublished since, whose number the registry never takes again,
	// beside the times "created" and "modified" of the document.
	Time map[string]json.RawMessage `json:"time"`
}

// all lists every version ever published.
func (v npmVersions) all() []string {
	var out []string
	for name := range v.Versions {
		out = append(out, name)
	}
	for name := range v.Time {
		if name != "" && name[0] >= '0' && name[0] <= '9' {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// published reads what npm lists of the TypeScript PDK.
func (d npmDeps) published(ctx context.Context) (v npmVersions, err error) {
	data, ok, err := registryGet(ctx, d.client, npmDocument)
	if err != nil || !ok {
		return v, err
	}
	if err := json.Unmarshal(data, &v); err != nil {
		return v, fmt.Errorf("npm's document of %s: %w", typeScriptPDKPackage, err)
	}
	return v, nil
}

// npmDifferences lists the files in which two packages of one version
// differ, the manifests by what each gives its package.
func npmDifferences(ours, theirs map[string][]byte) []string {
	same := func(name string, a, b []byte) bool {
		if name == "package.json" {
			x, errX := packedManifest(a)
			y, errY := packedManifest(b)
			return errX == nil && errY == nil && bytes.Equal(x, y)
		}
		return bytes.Equal(a, b)
	}
	var out []string
	for name, data := range ours {
		if other, ok := theirs[name]; !ok || !same(name, data, other) {
			out = append(out, name)
		}
	}
	for name := range theirs {
		if _, ok := ours[name]; !ok {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

// checkNPM compares the audited package with what npm holds: due reports that
// its version is not published. A version that npm holds with other content or
// held before it was unpublished, one below a published version, and a
// package that npm does not know at all are findings: a published version
// never changes, a PDK's version only rises, and only a package that exists
// has a trusted publisher
// (docs/engineering/04-release-versioning-and-compatibility.md, "Release
// runbook").
func checkNPM(ctx context.Context, data []byte, p npmPackage, d npmDeps) (due bool, reason string, findings []string, err error) {
	version := p.Manifest.Version
	v, ok := parseReleaseTag("v" + version)
	if !ok {
		return false, "", []string{fmt.Sprintf("%s: version %q is not X.Y.Z, the only versions a PDK is published at", typeScriptPDKPackage, version)}, nil
	}
	published, err := d.published(ctx)
	if err != nil {
		return false, "", nil, err
	}
	all := published.all()
	if len(all) == 0 {
		return false, "", []string{fmt.Sprintf("npm holds no %s: an owner creates the package by hand and makes the release workflow its trusted publisher (%s)", typeScriptPDKPackage, runbook)}, nil
	}
	listed, ok := published.Versions[version]
	switch {
	case ok && listed.Dist.Integrity == integrity(data):
		return false, fmt.Sprintf("npm holds this %s %s already", typeScriptPDKPackage, version), nil, nil
	case !ok && slices.Contains(all, version):
		return false, "", []string{fmt.Sprintf("npm held %s %s until it was unpublished, and takes no version twice: raise version in %s", typeScriptPDKPackage, version, typeScriptPDKManifest)}, nil
	case !ok:
		if higher, found := above(all, v); found {
			return false, "", []string{fmt.Sprintf("%s: version %s is below the published %s: a PDK's version only rises", typeScriptPDKManifest, version, higher)}, nil
		}
		return true, fmt.Sprintf("%s %s is due: npm does not hold it", typeScriptPDKPackage, version), nil, nil
	}
	theirs, ok, err := registryGet(ctx, d.client, listed.Dist.Tarball)
	switch {
	case err != nil:
		return false, "", nil, err
	case !ok:
		return false, "", nil, fmt.Errorf("npm lists %s %s but serves no file of it", typeScriptPDKPackage, version)
	case integrity(theirs) != listed.Dist.Integrity:
		return false, "", nil, fmt.Errorf("the %s %s npm serves does not match its integrity %s", typeScriptPDKPackage, version, listed.Dist.Integrity)
	}
	other, err := readNPMPackage(theirs)
	if err != nil {
		return false, "", nil, fmt.Errorf("the published %s %s: %w", typeScriptPDKPackage, version, err)
	}
	if differing := npmDifferences(p.Files, other.Files); len(differing) > 0 {
		return false, "", []string{fmt.Sprintf("npm holds another %s %s (%s): a published version never changes, so raise version in %s", typeScriptPDKPackage, version, someFiles(differing), typeScriptPDKManifest)}, nil
	}
	return false, fmt.Sprintf("npm holds %s %s already, with the same content", typeScriptPDKPackage, version), nil, nil
}

// publishNPM publishes the audited package, whose version is due. A dry run
// without the workflow's identity first proves that npm would send the
// audited bytes; then npm exchanges the identity for a token of this package
// itself (trusted publishing), signs the provenance of the package and sends
// both, and the run waits until npm lists the version with the audited
// integrity. No script runs, no stored token is read, and npm's output holds
// neither the identity nor the token.
func publishNPM(ctx context.Context, data []byte, version string, d npmDeps, stdout io.Writer) ([]string, error) {
	if d.getenv("ACTIONS_ID_TOKEN_REQUEST_URL") == "" || d.getenv("ACTIONS_ID_TOKEN_REQUEST_TOKEN") == "" {
		// npm goes on without an identity, and only then has no login.
		return nil, errors.New("no workflow identity: publishing needs a GitHub Actions job with id-token: write")
	}
	dir, err := os.MkdirTemp("", "ruralz-pdk-npm-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	const name = "package.tgz"
	if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil { //nolint:gosec // G703: a file of its own temporary directory.
		return nil, err
	}
	npm := func(identity bool, flags ...string) (out, errs []byte, err error) {
		return d.npm(ctx, dir, identity, append([]string{"publish", "./" + name, "--registry=" + npmRegistry, "--access=public", "--provenance", "--ignore-scripts"}, flags...)...)
	}
	want := integrity(data)
	out, errs, err := npm(false, "--dry-run", "--json")
	if err != nil {
		return nil, fmt.Errorf("npm publish --dry-run: %w\n%s", err, errs)
	}
	var packages map[string]struct {
		Integrity string `json:"integrity"`
	}
	if err := json.Unmarshal(out, &packages); err != nil {
		return nil, fmt.Errorf("npm publish --dry-run --json: %w", err)
	}
	if got := packages[typeScriptPDKPackage].Integrity; got != want {
		return []string{fmt.Sprintf("npm would publish another %s %s (%q) than the audited one, %s", typeScriptPDKPackage, version, got, want)}, nil
	}

	// npm says why it has no token only when it is verbose.
	out, errs, publishErr := npm(true, "--loglevel=verbose")
	if publishErr != nil {
		publishErr = fmt.Errorf("%w; check the trusted publisher of %s (%s)", publishErr, typeScriptPDKPackage, runbook)
	}
	_, _ = fmt.Fprintf(stdout, "%s\n", bytes.TrimSpace(slices.Concat(errs, out)))
	return upload{
		registry: "npm", name: typeScriptPDKPackage, version: version, artifact: "package", digest: "integrity",
		want: want, shown: want, command: "npm publish", failure: publishErr,
		listed: func(ctx context.Context) (string, bool, error) {
			published, err := d.published(ctx)
			listed, ok := published.Versions[version]
			return listed.Dist.Integrity, ok, err
		},
	}.await(ctx, d.wait, stdout)
}

// runPublishNPM publishes the audited package of the TypeScript PDK through
// npm's trusted publishing, unless its version is published already, which a
// run that is run again finds, or its manifest is private, as while its
// language is Planned
// (docs/engineering/04-release-versioning-and-compatibility.md, "Release
// pipeline"). With o.check it only checks what npm holds, before the release
// tags anything.
func runPublishNPM(ctx context.Context, o publishNPMOptions, d npmDeps, stdout io.Writer) ([]string, error) {
	data, err := os.ReadFile(o.file)
	if err != nil {
		return nil, err
	}
	p, err := readNPMPackage(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", o.file, err)
	}
	if p.Manifest.Private {
		_, err := fmt.Fprintf(stdout, "releasekit: %s %s is private, so no release publishes it\n", typeScriptPDKPackage, p.Manifest.Version)
		return nil, err
	}
	due, reason, findings, err := checkNPM(ctx, data, p, d)
	if err != nil || len(findings) > 0 {
		return findings, err
	}
	if _, err := fmt.Fprintf(stdout, "releasekit: %s\n", reason); err != nil || !due || o.check {
		return nil, err
	}
	return publishNPM(ctx, data, p.Manifest.Version, d, stdout)
}
