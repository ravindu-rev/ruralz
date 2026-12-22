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
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

// maxManifestBytes bounds a manifest the registry returns: an image index
// of two platforms is a few hundred bytes, and registries refuse
// manifests above 4 MiB.
const maxManifestBytes = 4 << 20

// registryAccess is how a command reaches and signs in to a registry.
type registryAccess struct {
	// registry overrides the API root of every repository's host (tests).
	registry string
	// user and token sign in to the registry's token service.
	user, token string
}

// manifestTypes are the manifest media types the tags may copy: an image
// index, or the manifest of one image or of any other OCI artifact, such as
// the chart.
func manifestTypes() []string {
	return []string{
		ociIndexType,
		"application/vnd.docker.distribution.manifest.list.v2+json",
		ociManifestType,
		"application/vnd.docker.distribution.manifest.v2+json",
	}
}

// tagImageOptions are the flags of `releasekit tag-image`.
type tagImageOptions struct {
	registryAccess
	// manifest is the release directory's release-manifest.json, which
	// names the release and the verified digest of each image and of the
	// chart.
	manifest string
	// check only checks the immutable X.Y.Z tags.
	check bool
}

// registryArtifact is one artifact of a release in an OCI registry, which
// the build pushed untagged by digest and the publish job tags.
type registryArtifact struct {
	// repository is host/path, such as ghcr.io/ravindu-rev/ruralzd, and
	// digest the artifact's verified manifest or index.
	repository, digest string
	// line reports that the tag X.Y names the artifact of the newest
	// published release of its line; every artifact has the tag X.Y.Z.
	line bool
}

// registryArtifacts lists the artifacts of a release that tag-image tags:
// every image of the manifest, then the chart, which has the tag X.Y.Z
// alone. Another registry artifact is one more entry here.
func (m *manifest) registryArtifacts() []registryArtifact {
	var out []registryArtifact
	for _, img := range m.Images {
		out = append(out, registryArtifact{repository: img.Repository, digest: img.Digest, line: true})
	}
	return append(out, registryArtifact{repository: m.Chart.Repository, digest: m.Chart.Digest})
}

// registry is a minimal OCI distribution client: manifests by tag or
// digest and blob uploads, with the bearer token flow of the registry's
// WWW-Authenticate challenge.
type registry struct {
	base, name  string
	user, token string
	http        *http.Client
	// bearer caches the token of the last scope fetched.
	bearer, scope string
}

// newRegistry returns the client of one repository, after validating its
// reference.
func newRegistry(o registryAccess, repository string, client *http.Client) (*registry, error) {
	m := regexp.MustCompile(`^([a-z0-9.-]+(?::[0-9]+)?)/([a-z0-9]+(?:[._/-][a-z0-9]+)*)$`).FindStringSubmatch(repository)
	if m == nil {
		return nil, fmt.Errorf("repository %q is not host/name", repository)
	}
	base := o.registry
	if base == "" {
		base = "https://" + m[1]
	}
	if u, err := url.Parse(base); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return nil, fmt.Errorf("registry %q is not an http(s) URL", base)
	}
	if o.token == "" {
		return nil, errors.New("no registry token: set GH_TOKEN or GITHUB_TOKEN")
	}
	user := o.user
	if user == "" {
		user = "token"
	}
	if client == nil {
		client = http.DefaultClient
	}
	return &registry{base: strings.TrimRight(base, "/"), name: m[2], user: user, token: o.token, http: client}, nil
}

// errManifestUnknown is a 404 for a manifest.
var errManifestUnknown = errors.New("manifest unknown")

// manifestBlob is a manifest's bytes, media type and digest.
type manifestBlob struct {
	data      []byte
	mediaType string
	digest    string
}

// do sends a request for the manifest ref, a tag or a digest.
func (r *registry) do(ctx context.Context, method, ref, scope string, body []byte, contentType string) (*http.Response, error) {
	header := http.Header{"Accept": {strings.Join(manifestTypes(), ", ")}}
	if contentType != "" {
		header.Set("Content-Type", contentType)
	}
	return r.send(ctx, method, r.base+"/v2/"+r.name+"/manifests/"+ref, scope, body, header)
}

// send sends a request to the registry, answering a bearer challenge once
// with a token for scope from the realm the challenge names.
func (r *registry) send(ctx context.Context, method, target, scope string, body []byte, header http.Header) (*http.Response, error) {
	for attempt := 0; ; attempt++ {
		var rd io.Reader
		if body != nil {
			rd = bytes.NewReader(body)
		}
		req, err := http.NewRequestWithContext(ctx, method, target, rd)
		if err != nil {
			return nil, err
		}
		maps.Copy(req.Header, header)
		if r.bearer != "" && r.scope == scope {
			req.Header.Set("Authorization", "Bearer "+r.bearer)
		}
		resp, err := r.http.Do(req)
		if err != nil {
			return nil, fmt.Errorf("%s %s: %w", method, target, err)
		}
		if resp.StatusCode != http.StatusUnauthorized || attempt > 0 {
			return resp, nil
		}
		challenge := resp.Header.Get("WWW-Authenticate")
		discard(resp)
		if err := r.authorize(ctx, challenge, scope); err != nil {
			return nil, err
		}
	}
}

// authorize fetches a bearer token for scope from the challenge's realm
// with the registry credentials.
func (r *registry) authorize(ctx context.Context, challenge, scope string) error {
	params, ok := parseChallenge(challenge)
	if !ok || params["realm"] == "" {
		return fmt.Errorf("registry asked for credentials without a bearer realm: %q", challenge)
	}
	realm, err := url.Parse(params["realm"])
	if err != nil || (realm.Scheme != "https" && realm.Scheme != "http") {
		return fmt.Errorf("registry token realm %q is not an http(s) URL", params["realm"])
	}
	q := realm.Query()
	if s := params["service"]; s != "" {
		q.Set("service", s)
	}
	q.Set("scope", scope)
	realm.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, realm.String(), nil)
	if err != nil {
		return err
	}
	req.SetBasicAuth(r.user, r.token)
	resp, err := r.http.Do(req)
	if err != nil {
		return fmt.Errorf("registry token: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxManifestBytes))
	if err != nil {
		return fmt.Errorf("registry token: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("registry token: %d %s", resp.StatusCode, http.StatusText(resp.StatusCode))
	}
	var t struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(data, &t); err != nil {
		return fmt.Errorf("registry token: %w", err)
	}
	r.bearer, r.scope = t.Token, scope
	if r.bearer == "" {
		r.bearer = t.AccessToken
	}
	if r.bearer == "" {
		return errors.New("registry token: the token service returned no token")
	}
	return nil
}

// parseChallenge parses `Bearer k="v",k2="v2"`.
func parseChallenge(h string) (map[string]string, bool) {
	scheme, rest, ok := strings.Cut(strings.TrimSpace(h), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return nil, false
	}
	out := map[string]string{}
	for _, m := range regexp.MustCompile(`([A-Za-z_]+)="([^"]*)"`).FindAllStringSubmatch(rest, -1) {
		out[strings.ToLower(m[1])] = m[2]
	}
	return out, true
}

// pullScope and pushScope are the token scopes of the repository.
func (r *registry) pullScope() string { return "repository:" + r.name + ":pull" }
func (r *registry) pushScope() string { return "repository:" + r.name + ":pull,push" }

// scopeFor is the scope a check, which only reads, or a tagging needs.
func (r *registry) scopeFor(check bool) string {
	if check {
		return r.pullScope()
	}
	return r.pushScope()
}

// get fetches the manifest ref names, a tag or a digest.
func (r *registry) get(ctx context.Context, ref, scope string) (manifestBlob, error) {
	resp, err := r.do(ctx, http.MethodGet, ref, scope, nil, "")
	if err != nil {
		return manifestBlob{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxManifestBytes+1))
	if err != nil {
		return manifestBlob{}, err
	}
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return manifestBlob{}, errManifestUnknown
	case resp.StatusCode != http.StatusOK:
		return manifestBlob{}, fmt.Errorf("GET manifest %s: %d %s", ref, resp.StatusCode, http.StatusText(resp.StatusCode))
	case len(data) > maxManifestBytes:
		return manifestBlob{}, fmt.Errorf("GET manifest %s: larger than %d bytes", ref, maxManifestBytes)
	}
	mt, _, _ := strings.Cut(resp.Header.Get("Content-Type"), ";")
	if mt = strings.TrimSpace(mt); !slices.Contains(manifestTypes(), mt) {
		// A registry that labels no manifest type: the manifest names its
		// own.
		var doc struct {
			MediaType string `json:"mediaType"`
		}
		if json.Unmarshal(data, &doc) == nil {
			mt = doc.MediaType
		}
	}
	return manifestBlob{data: data, mediaType: mt, digest: "sha256:" + sha256Hex(data)}, nil
}

// put stores the manifest byte for byte under ref: a tag, which then names
// the manifest's digest, or that digest, which leaves it untagged.
func (r *registry) put(ctx context.Context, ref string, m manifestBlob) error {
	resp, err := r.do(ctx, http.MethodPut, ref, r.pushScope(), m.data, m.mediaType)
	if err != nil {
		return err
	}
	discard(resp)
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return fmt.Errorf("PUT manifest %s: %d %s", ref, resp.StatusCode, http.StatusText(resp.StatusCode))
	}
	if d := resp.Header.Get("Docker-Content-Digest"); d != "" && d != m.digest {
		return fmt.Errorf("PUT manifest %s: the registry stored %s, not %s", ref, d, m.digest)
	}
	return nil
}

// discard reads the rest of an answer that nothing needs, up to a bound, and
// closes it, so the connection serves the next request.
func discard(resp *http.Response) {
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxManifestBytes))
	_ = resp.Body.Close()
}

// pushBlob uploads a blob that the repository does not hold yet: a POST
// opens the upload, and a PUT of the blob to the location the registry names
// completes it. The location must be the registry's own, since the PUT
// carries its token.
func (r *registry) pushBlob(ctx context.Context, d ociDescriptor, data []byte) error {
	blobs := r.base + "/v2/" + r.name + "/blobs/"
	resp, err := r.send(ctx, http.MethodHead, blobs+d.Digest, r.pushScope(), nil, nil)
	if err != nil {
		return err
	}
	discard(resp)
	switch resp.StatusCode {
	case http.StatusOK:
		return nil
	case http.StatusNotFound:
	default:
		return fmt.Errorf("HEAD blob %s: %d %s", d.Digest, resp.StatusCode, http.StatusText(resp.StatusCode))
	}
	resp, err = r.send(ctx, http.MethodPost, blobs+"uploads/", r.pushScope(), nil, nil)
	if err != nil {
		return err
	}
	discard(resp)
	if resp.StatusCode != http.StatusAccepted {
		return fmt.Errorf("POST upload of blob %s: %d %s", d.Digest, resp.StatusCode, http.StatusText(resp.StatusCode))
	}
	location, err := resp.Location()
	if err != nil {
		return fmt.Errorf("POST upload of blob %s: %w", d.Digest, err)
	}
	if own, err := url.Parse(r.base); err != nil || location.Scheme != own.Scheme || location.Host != own.Host {
		return fmt.Errorf("the registry %s names the upload of blob %s at another host, %s://%s", r.base, d.Digest, location.Scheme, location.Host)
	}
	q := location.Query()
	q.Set("digest", d.Digest)
	location.RawQuery = q.Encode()
	resp, err = r.send(ctx, http.MethodPut, location.String(), r.pushScope(), data, http.Header{"Content-Type": {"application/octet-stream"}})
	if err != nil {
		return err
	}
	discard(resp)
	if resp.StatusCode != http.StatusCreated {
		return fmt.Errorf("PUT blob %s: %d %s", d.Digest, resp.StatusCode, http.StatusText(resp.StatusCode))
	}
	return nil
}

// verifiedArtifact is a registry artifact whose content the registry holds
// under its digest and whose X.Y.Z tag is absent or names that digest.
type verifiedArtifact struct {
	registryArtifact
	client  *registry
	content manifestBlob
}

// checkArtifact reads one artifact by digest and checks its immutable tag,
// absent or naming the digest already. It returns the artifact ready to
// tag, or the problems.
func checkArtifact(ctx context.Context, r *registry, art registryArtifact, immutable, scope string, stdout io.Writer) (verifiedArtifact, []string, error) {
	content, err := r.get(ctx, art.digest, scope)
	if errors.Is(err, errManifestUnknown) {
		return verifiedArtifact{}, []string{fmt.Sprintf("%s@%s is not in the registry", art.repository, art.digest)}, nil
	}
	if err != nil {
		return verifiedArtifact{}, nil, err
	}
	if content.digest != art.digest {
		return verifiedArtifact{}, []string{fmt.Sprintf("%s@%s: the registry returned content of digest %s", art.repository, art.digest, content.digest)}, nil
	}
	cur, err := r.get(ctx, immutable, scope)
	switch {
	case errors.Is(err, errManifestUnknown):
		_, _ = fmt.Fprintf(stdout, "releasekit: %s:%s is absent\n", art.repository, immutable)
	case err != nil:
		return verifiedArtifact{}, nil, err
	case cur.digest == art.digest:
		_, _ = fmt.Fprintf(stdout, "releasekit: %s:%s already names %s\n", art.repository, immutable, art.digest)
	default:
		return verifiedArtifact{}, []string{fmt.Sprintf("%s:%s already names %s; a version's tag is never pushed again", art.repository, immutable, cur.digest)}, nil
	}
	return verifiedArtifact{registryArtifact: art, client: r, content: content}, nil, nil
}

// tag copies the artifact's verified content byte for byte to each tag and
// reads it back.
func (v verifiedArtifact) tag(ctx context.Context, tags []string, scope string, stdout io.Writer) ([]string, error) {
	for _, t := range tags {
		if err := v.client.put(ctx, t, v.content); err != nil {
			return nil, err
		}
		back, err := v.client.get(ctx, t, scope)
		if err != nil {
			return nil, err
		}
		if back.digest != v.digest {
			return []string{fmt.Sprintf("%s:%s names %s after tagging, not %s", v.repository, t, back.digest, v.digest)}, nil
		}
		_, _ = fmt.Fprintf(stdout, "releasekit: tagged %s:%s as %s\n", v.repository, t, v.digest)
	}
	return nil, nil
}

// runTagImage checks and, unless o.check, sets the tags of a published
// release's registry artifacts, its images and its chart
// (docs/engineering/04-release-versioning-and-compatibility.md, "Release
// pipeline"): each immutable X.Y.Z tag must be absent or name the
// artifact's digest already (a re-run of the publish job), so it is never
// pushed again; an image's X.Y moves to the digest only when the release is
// the newest published release of its line. Every artifact is checked before
// the first is tagged, so a refused one leaves none tagged. published lists
// the published releases, which a check does not read.
func runTagImage(ctx context.Context, o tagImageOptions, client *http.Client, published []releaseVersion, stdout io.Writer) ([]string, error) {
	m, err := readManifest(o.manifest)
	if err != nil {
		return nil, err
	}
	v, ok := parseReleaseTag("v" + m.Version)
	if !ok {
		return nil, fmt.Errorf("%s: version %q is not a release X.Y.Z", o.manifest, m.Version)
	}
	// The token signs in only to the registry of the release's own images
	// and chart, whatever repository the manifest names.
	var plan audit
	verifyImagePlan(&plan, m)
	verifyChartPlan(&plan, m)
	if len(plan.findings) > 0 {
		return plan.findings, nil
	}
	var findings []string
	var verified []verifiedArtifact
	for _, art := range m.registryArtifacts() {
		r, err := newRegistry(o.registryAccess, art.repository, client)
		if err != nil {
			return nil, err
		}
		got, problems, err := checkArtifact(ctx, r, art, v.String(), r.scopeFor(o.check), stdout)
		if err != nil {
			return nil, err
		}
		findings = append(findings, problems...)
		verified = append(verified, got)
	}
	if len(findings) > 0 || o.check {
		return findings, nil
	}
	newest := newestOfLine(v, published)
	for _, a := range verified {
		tags := []string{v.String()}
		switch {
		case !a.line:
		case newest:
			tags = append(tags, v.line())
		default:
			_, _ = fmt.Fprintf(stdout, "releasekit: %s:%s stays: a newer release of line %s is published\n", a.repository, v.line(), v.line())
		}
		problems, err := a.tag(ctx, tags, a.client.pushScope(), stdout)
		if err != nil || len(problems) > 0 {
			return problems, err
		}
	}
	return nil, nil
}
