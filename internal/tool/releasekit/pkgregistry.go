// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// What the registries that publish the PDKs, crates.io, npm and nuget.org,
// have in common for a release.

// registryUserAgent names the client, which crates.io asks of every one.
const registryUserAgent = "ruralz-releasekit"

// maxRegistryBytes bounds an answer of a registry: crates.io takes a crate of
// at most 10 MiB, the npm package holds little more than its engine, the
// package of the C# PDK is smaller still, and what each lists of a package
// grows by a line or an object per version.
const maxRegistryBytes = 32 << 20

// The wait for a published version: crates.io and npm list it within seconds
// as a rule, and minutes when they are busy.
const (
	listPolls    = 60
	listPollWait = 10 * time.Second
)

// runbook points a refusal at the steps an owner does by hand.
const runbook = `docs/engineering/04-release-versioning-and-compatibility.md, "Release runbook"`

// waitFor waits for d or until ctx ends.
func waitFor(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// identityToken requests the OIDC identity token of the workflow's job for
// audience, a registry, from GitHub Actions, which serves it to jobs with
// id-token: write.
func identityToken(ctx context.Context, client *http.Client, getenv func(string) string, audience string) (string, error) {
	endpoint, bearer := getenv("ACTIONS_ID_TOKEN_REQUEST_URL"), getenv("ACTIONS_ID_TOKEN_REQUEST_TOKEN")
	if endpoint == "" || bearer == "" {
		return "", errors.New("no workflow identity: publishing needs a GitHub Actions job with id-token: write")
	}
	u, err := url.Parse(endpoint)
	if err != nil {
		return "", fmt.Errorf("ACTIONS_ID_TOKEN_REQUEST_URL: %w", err)
	}
	q := u.Query()
	q.Set("audience", audience)
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	data, status, err := registryDo(client, req)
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

// registryGet reads url; ok is false for an answer that says the registry
// holds nothing there.
func registryGet(ctx context.Context, client *http.Client, url string) (data []byte, ok bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, false, err
	}
	req.Header.Set("User-Agent", registryUserAgent)
	req.Header.Set("Cache-Control", "no-cache")
	data, status, err := registryDo(client, req)
	switch {
	case err != nil:
		return nil, false, err
	case status == http.StatusOK:
		return data, true, nil
	case status == http.StatusNotFound, status == http.StatusGone, status == http.StatusUnavailableForLegalReasons:
		return nil, false, nil
	default:
		return nil, false, fmt.Errorf("GET %s: %d %s", url, status, http.StatusText(status))
	}
}

// registryDo sends a request and reads its bounded answer.
func registryDo(client *http.Client, req *http.Request) (data []byte, status int, err error) {
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err = io.ReadAll(io.LimitReader(resp.Body, maxRegistryBytes+1))
	switch {
	case err != nil:
		return nil, 0, fmt.Errorf("%s %s: %w", req.Method, req.URL.Redacted(), err)
	case len(data) > maxRegistryBytes:
		return nil, 0, fmt.Errorf("%s %s: the answer exceeds %d bytes", req.Method, req.URL.Redacted(), maxRegistryBytes)
	}
	return data, resp.StatusCode, nil
}

// above returns a published version above v, if there is one. A pre-release
// counts as below the version it precedes.
func above(versions []string, v releaseVersion) (string, bool) {
	for _, p := range versions {
		core, _, _ := strings.Cut(p, "+")
		core, _, _ = strings.Cut(core, "-")
		if n, ok := parseReleaseTag("v" + core); ok && compareVersions(n, v) > 0 {
			return p, true
		}
	}
	return "", false
}

// upload is a version of a PDK that was sent to a registry.
type upload struct {
	// registry, name and version say what was sent where.
	registry, name, version string
	// artifact names the file, and digest what the registry lists of it.
	artifact, digest string
	// want is the digest of the audited file, and shown how the output names
	// it.
	want, shown string
	// command sent the version, and failure is why it ended without success.
	command string
	failure error
	// listed returns the digest that the registry lists for the version; ok
	// is false while it lists none.
	listed func(ctx context.Context) (digest string, ok bool, err error)
	// polls is how often the run asks for the version, and pause the time
	// between two; zero is listPolls and listPollWait.
	polls int
	pause time.Duration
}

// await waits until the registry lists the version with the audited digest.
// Another digest is a finding. An upload can succeed though its command then
// fails; when the registry does not list the version after such a failure,
// waiting is no use.
func (u upload) await(ctx context.Context, wait func(context.Context, time.Duration) error, stdout io.Writer) ([]string, error) {
	polls, pause := cmp.Or(u.polls, listPolls), cmp.Or(u.pause, listPollWait)
	var last error
	for i := range polls {
		if i > 0 {
			if err := wait(ctx, pause); err != nil {
				return nil, err
			}
		}
		digest, ok, err := u.listed(ctx)
		if ok && err == nil {
			if digest != u.want {
				return []string{fmt.Sprintf("%s lists %s %s with the %s %s, not the audited %s's %s", u.registry, u.name, u.version, u.digest, digest, u.artifact, u.want)}, nil
			}
			_, err := fmt.Fprintf(stdout, "releasekit: published %s %s, %s\n", u.name, u.version, u.shown)
			return nil, err
		}
		last = err
		if u.failure != nil {
			return nil, fmt.Errorf("%s: %w", u.command, u.failure)
		}
	}
	return nil, errors.Join(fmt.Errorf("%s did not list %s %s in %s; run the job again", u.registry, u.name, u.version, time.Duration(polls)*pause), last)
}
