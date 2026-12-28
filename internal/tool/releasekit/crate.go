// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// The crates.io services: the API that exchanges the workflow's identity
// for a token, the sparse index and the crate files.
const (
	cratesIOAPI       = "https://crates.io/api/v1"
	cratesIOIndex     = "https://index.crates.io"
	cratesIODownloads = "https://static.crates.io/crates"
	// cratesIOAudience is the audience of the identity token crates.io
	// accepts.
	cratesIOAudience = "crates.io"
)

// revokeTimeout bounds the revocation of a crates.io token.
const revokeTimeout = 30 * time.Second

// cargoRunner runs cargo in a directory with extra environment variables
// and returns its output; tests replace it.
type cargoRunner func(ctx context.Context, dir string, env []string, args ...string) ([]byte, error)

// runCargoCommand is the cargoRunner that executes cargo, the toolchain
// that sdk/rust/rust-toolchain.toml pins. Cargo never sees the workflow's
// identity, only the short-lived token of the one call that publishes.
func runCargoCommand(ctx context.Context, dir string, env []string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "cargo", args...) //nolint:gosec // Fixed subcommands and flags; the only variable is a temporary directory of this process.
	cmd.Dir = dir
	cmd.Env = slices.DeleteFunc(os.Environ(), func(kv string) bool { return strings.HasPrefix(kv, "ACTIONS_ID_TOKEN_REQUEST_") })
	cmd.Env = append(cmd.Env, env...)
	return cmd.CombinedOutput()
}

// publishCrateOptions are the flags of `releasekit publish-crate`.
type publishCrateOptions struct {
	// root is the repository root, a clean checkout of the commit the
	// crate was packaged at.
	root string
	// crate is the audited .crate file.
	crate string
	// check only checks what crates.io holds, and publishes nothing.
	check bool
}

// crateDeps are what publish-crate reads and runs besides files; tests
// replace them.
type crateDeps struct {
	getenv func(string) string
	client *http.Client
	cargo  cargoRunner
	wait   func(ctx context.Context, d time.Duration) error
}

// crateVersion is one version of a crate, a line of its file in the sparse
// index.
type crateVersion struct {
	Version  string `json:"vers"`
	Checksum string `json:"cksum"`
}

// indexPath is a crate's file in the sparse index, for a name of four or
// more characters: its first two, the next two, the name.
func indexPath(name string) string { return name[:2] + "/" + name[2:4] + "/" + name }

// published lists the Rust PDK's versions on crates.io, yanked ones
// included, whose numbers stay taken.
func (d crateDeps) published(ctx context.Context) ([]crateVersion, error) {
	data, ok, err := registryGet(ctx, d.client, cratesIOIndex+"/"+indexPath(rustPDKCrate))
	if err != nil || !ok {
		return nil, err
	}
	var out []crateVersion
	for _, line := range strings.Split(string(data), "\n") {
		if line = strings.TrimSpace(line); line == "" {
			continue
		}
		var v crateVersion
		if err := json.Unmarshal([]byte(line), &v); err != nil {
			return nil, fmt.Errorf("the crates.io index of %s: %w", rustPDKCrate, err)
		}
		out = append(out, v)
	}
	return out, nil
}

// crateVersions lists the versions alone.
func crateVersions(versions []crateVersion) []string {
	out := make([]string, 0, len(versions))
	for _, v := range versions {
		out = append(out, v.Version)
	}
	return out
}

// listed returns the checksum crates.io lists for a version; ok is false
// when it lists no such version.
func listed(versions []crateVersion, version string) (checksum string, ok bool) {
	for _, v := range versions {
		if n, _, _ := strings.Cut(v.Version, "+"); n == version {
			return v.Checksum, true
		}
	}
	return "", false
}

// crateDifferences lists the members in which two crates of one version
// differ, besides the ones cargo writes: the lock file, the manifest
// derived from Cargo.toml.orig and the commit it was packaged at.
func crateDifferences(ours, theirs map[string][]byte) []string {
	generated := []string{crateManifest, crateLock, crateVCSInfo}
	var out []string
	for name, data := range ours {
		if other, ok := theirs[name]; !slices.Contains(generated, name) && (!ok || !bytes.Equal(data, other)) {
			out = append(out, name)
		}
	}
	for name := range theirs {
		if _, ok := ours[name]; !slices.Contains(generated, name) && !ok {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

// checkCrate compares the audited crate with what crates.io holds: due
// reports that its version is not published. A version that crates.io holds
// with other content, one below a published version, and a crate that
// crates.io does not know at all are findings: a published version never
// changes, a PDK's version only rises, and trusted publishing serves a
// crate that exists
// (docs/engineering/04-release-versioning-and-compatibility.md, "Release
// runbook").
func checkCrate(ctx context.Context, data []byte, d crateDeps) (due bool, reason string, findings []string, err error) {
	version, files, err := crateFiles(data)
	if err != nil {
		return false, "", nil, err
	}
	v, ok := parseReleaseTag("v" + version)
	if !ok {
		return false, "", []string{fmt.Sprintf("%s: version %q is not X.Y.Z, the only versions a PDK is published at", rustPDKCrate, version)}, nil
	}
	versions, err := d.published(ctx)
	if err != nil {
		return false, "", nil, err
	}
	if len(versions) == 0 {
		return false, "", []string{fmt.Sprintf("crates.io holds no %s: an owner publishes its first version by hand and makes the release workflow its trusted publisher (%s)", rustPDKCrate, runbook)}, nil
	}
	checksum, ok := listed(versions, version)
	if ok && checksum == sha256Hex(data) {
		return false, fmt.Sprintf("crates.io holds this %s %s already", rustPDKCrate, version), nil, nil
	}
	if !ok {
		if higher, found := above(crateVersions(versions), v); found {
			return false, "", []string{fmt.Sprintf("%s: version %s is below the published %s: a PDK's version only rises", rustPDKManifest, version, higher)}, nil
		}
		return true, fmt.Sprintf("%s %s is due: crates.io does not hold it", rustPDKCrate, version), nil, nil
	}
	theirs, ok, err := registryGet(ctx, d.client, fmt.Sprintf("%s/%s/%s/download", cratesIODownloads, rustPDKCrate, version))
	switch {
	case err != nil:
		return false, "", nil, err
	case !ok:
		return false, "", nil, fmt.Errorf("crates.io lists %s %s but serves no file of it", rustPDKCrate, version)
	case sha256Hex(theirs) != checksum:
		return false, "", nil, fmt.Errorf("the %s %s crates.io serves does not match its index checksum %s", rustPDKCrate, version, checksum)
	}
	_, other, err := crateFiles(theirs)
	if err != nil {
		return false, "", nil, fmt.Errorf("the published %s %s: %w", rustPDKCrate, version, err)
	}
	if differing := crateDifferences(files, other); len(differing) > 0 {
		return false, "", []string{fmt.Sprintf("crates.io holds another %s %s (%s): a published version never changes, so raise version in %s", rustPDKCrate, version, someFiles(differing), rustPDKManifest)}, nil
	}
	return false, fmt.Sprintf("crates.io holds %s %s already, with the same content", rustPDKCrate, version), nil, nil
}

// identityToken requests the workflow job's OIDC identity token for
// crates.io from GitHub Actions, which serves it to jobs with id-token:
// write.
func (d crateDeps) identityToken(ctx context.Context) (string, error) {
	endpoint, bearer := d.getenv("ACTIONS_ID_TOKEN_REQUEST_URL"), d.getenv("ACTIONS_ID_TOKEN_REQUEST_TOKEN")
	if endpoint == "" || bearer == "" {
		return "", errors.New("no workflow identity: publishing needs a GitHub Actions job with id-token: write")
	}
	u, err := url.Parse(endpoint)
	if err != nil {
		return "", fmt.Errorf("ACTIONS_ID_TOKEN_REQUEST_URL: %w", err)
	}
	q := u.Query()
	q.Set("audience", cratesIOAudience)
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	data, status, err := registryDo(d.client, req)
	if err != nil {
		return "", err
	}
	var t struct {
		Value string `json:"value"`
	}
	if status != http.StatusOK || json.Unmarshal(data, &t) != nil || t.Value == "" {
		return "", fmt.Errorf("the identity token request answered %d %s without a token", status, http.StatusText(status))
	}
	return t.Value, nil
}

// tokens calls the trusted publishing endpoint of crates.io, which
// exchanges an identity token for a publishing token (PUT) and revokes one
// (DELETE).
func (d crateDeps) tokens(ctx context.Context, method, bearer string, body []byte) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, cratesIOAPI+"/trusted_publishing/tokens", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", registryUserAgent)
	req.Header.Set("Content-Type", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	data, status, err := registryDo(d.client, req)
	if err != nil {
		return nil, err
	}
	if status < 200 || status > 299 {
		var e struct {
			Errors []struct {
				Detail string `json:"detail"`
			} `json:"errors"`
		}
		_ = json.Unmarshal(data, &e)
		details := []string{http.StatusText(status)}
		for _, d := range e.Errors {
			details = append(details, d.Detail)
		}
		return nil, fmt.Errorf("crates.io answered %d %s", status, strings.Join(details, ": "))
	}
	return data, nil
}

// publishingToken exchanges the job's identity for a crates.io token that
// may publish the crates trusting this workflow and expires in half an
// hour.
func (d crateDeps) publishingToken(ctx context.Context) (string, error) {
	jwt, err := d.identityToken(ctx)
	if err != nil {
		return "", err
	}
	body, err := json.Marshal(struct { //nolint:gosec // G117: crates.io takes the token of the workflow in the body.
		JWT string `json:"jwt"`
	}{jwt})
	if err != nil {
		return "", err
	}
	data, err := d.tokens(ctx, http.MethodPut, "", body)
	if err != nil {
		return "", fmt.Errorf("exchanging the workflow identity: %w; check the trusted publisher of %s (%s)", err, rustPDKCrate, runbook)
	}
	var t struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(data, &t); err != nil || t.Token == "" {
		return "", errors.New("exchanging the workflow identity: crates.io answered no token")
	}
	return t.Token, nil
}

// revoke ends the token at once, whatever became of the publication; a
// failure only leaves it to expire.
func (d crateDeps) revoke(ctx context.Context, token string, stdout io.Writer) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), revokeTimeout)
	defer cancel()
	if _, err := d.tokens(ctx, http.MethodDelete, token, nil); err != nil {
		_, _ = fmt.Fprintf(stdout, "releasekit: revoking the crates.io token: %v; it expires by itself\n", err)
	}
}

// publishCrate publishes the audited crate, whose version is due. cargo
// publish packages sdk/rust itself, so the run first proves that cargo
// packages the audited bytes here; then it takes a token, publishes without
// building anything while the token exists, revokes the token and waits
// until crates.io lists the version with the audited checksum. The token
// reaches cargo's environment alone, and never the output.
func publishCrate(ctx context.Context, o publishCrateOptions, data []byte, version string, d crateDeps, stdout io.Writer) ([]string, error) {
	target, err := os.MkdirTemp("", rustPDKCrate+"-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(target) }()
	pdkDir := filepath.Join(o.root, filepath.FromSlash(rustPDKDir))
	cargo := func(env []string, command string) ([]byte, error) {
		return d.cargo(ctx, pdkDir, env, command, "--locked", "--no-verify", "--target-dir", target)
	}
	if out, err := cargo(nil, "package"); err != nil {
		return nil, fmt.Errorf("cargo package: %w\n%s", err, out)
	}
	packaged, err := os.ReadFile(filepath.Join(target, "package", rustPDKCrate+"-"+version+".crate")) //nolint:gosec // The file cargo just wrote into this process's temporary directory.
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(packaged, data) {
		return []string{fmt.Sprintf("cargo packages %s as another crate than the audited %s: publish from a clean checkout of its commit with the toolchain %s/rust-toolchain.toml pins", rustPDKDir, o.crate, rustPDKDir)}, nil
	}

	token, err := d.publishingToken(ctx)
	if err != nil {
		return nil, err
	}
	out, publishErr := cargo([]string{"CARGO_REGISTRY_TOKEN=" + token}, "publish")
	d.revoke(ctx, token, stdout)
	_, _ = fmt.Fprintf(stdout, "%s\n", bytes.TrimSpace(bytes.ReplaceAll(out, []byte(token), []byte("***"))))

	want := sha256Hex(data)
	return upload{
		registry: "crates.io", name: rustPDKCrate, version: version, artifact: "crate", digest: "checksum",
		want: want, shown: "sha256 " + want, command: "cargo publish", failure: publishErr,
		listed: func(ctx context.Context) (string, bool, error) {
			versions, err := d.published(ctx)
			checksum, ok := listed(versions, version)
			return checksum, ok, err
		},
	}.await(ctx, d.wait, stdout)
}

// runPublishCrate publishes the audited crate of the Rust PDK through
// crates.io trusted publishing, unless its version is published already,
// which a run that is run again finds
// (docs/engineering/04-release-versioning-and-compatibility.md, "Release
// pipeline"). With o.check it only checks what crates.io holds, before the
// release tags anything.
func runPublishCrate(ctx context.Context, o publishCrateOptions, d crateDeps, stdout io.Writer) ([]string, error) {
	data, err := os.ReadFile(o.crate)
	if err != nil {
		return nil, err
	}
	version, _, err := crateFiles(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", o.crate, err)
	}
	due, reason, findings, err := checkCrate(ctx, data, d)
	if err != nil || len(findings) > 0 {
		return findings, err
	}
	if _, err := fmt.Fprintf(stdout, "releasekit: %s\n", reason); err != nil || !due || o.check {
		return nil, err
	}
	return publishCrate(ctx, o, data, version, d, stdout)
}
