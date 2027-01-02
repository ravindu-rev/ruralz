// Copyright 2027 Revington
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
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"
)

// The services of nuget.org: the one that exchanges the workflow's identity
// for a key and takes packages, and the one that lists and serves them, where
// the C# PDK's name is in lower case.
const (
	nugetAPI   = "https://www.nuget.org/api/v2"
	nugetFiles = "https://api.nuget.org/v3-flatcontainer/ruralz.pdk"
	// nugetAudience is the audience of the identity token nuget.org accepts.
	nugetAudience = "https://www.nuget.org"
	// nugetUser is the environment variable that names the user of nuget.org
	// who made the trusted publishing policy.
	nugetUser = "NUGET_USER"
)

// The wait for a version on nuget.org, which scans and signs a package before
// it lists it: minutes as a rule, and up to an hour.
const (
	nugetPolls    = 120
	nugetPollWait = 30 * time.Second
)

// publishNuGetOptions are the flags of `releasekit publish-nuget`.
type publishNuGetOptions struct {
	// root is the repository root, a checkout of the commit the package was
	// made at.
	root string
	// file is the audited package.
	file string
	// check only checks what nuget.org holds, and publishes nothing.
	check bool
}

// nugetDeps are what publish-nuget reads besides files; tests replace them.
type nugetDeps struct {
	getenv func(string) string
	client *http.Client
	wait   func(ctx context.Context, d time.Duration) error
}

// versions lists the versions of the C# PDK on nuget.org, those that are
// unlisted included, whose numbers stay taken. One that nuget.org still scans
// is not among them.
func (d nugetDeps) versions(ctx context.Context) ([]string, error) {
	data, ok, err := registryGet(ctx, d.client, nugetFiles+"/index.json")
	if err != nil || !ok {
		return nil, err
	}
	var index struct {
		Versions []string `json:"versions"`
	}
	if err := json.Unmarshal(data, &index); err != nil {
		return nil, fmt.Errorf("nuget.org's versions of %s: %w", csharpPDKPackage, err)
	}
	return index.Versions, nil
}

// served reads a version that nuget.org lists.
func (d nugetDeps) served(ctx context.Context, version string) (p nugetPackage, err error) {
	data, ok, err := registryGet(ctx, d.client, nugetFiles+"/"+version+"/"+strings.ToLower(csharpPDKPackage)+"."+version+".nupkg")
	if err != nil {
		return p, err
	}
	if !ok {
		return p, fmt.Errorf("nuget.org lists %s %s but serves no file of it", csharpPDKPackage, version)
	}
	if p, err = readNuGetPackage(data); err != nil {
		return p, fmt.Errorf("the published %s %s: %w", csharpPDKPackage, version, err)
	}
	return p, nil
}

// nugetDifferences names the members in which two packages of one version
// differ, or the archive, whose bytes a lock file pins, when none does.
func nugetDifferences(ours, theirs map[string][]byte) string {
	names := slices.AppendSeq(slices.Collect(maps.Keys(ours)), maps.Keys(theirs))
	slices.Sort(names)
	var out []string
	for _, name := range slices.Compact(names) {
		a, held := ours[name]
		if b, ok := theirs[name]; held != ok || !bytes.Equal(a, b) {
			out = append(out, name)
		}
	}
	if len(out) == 0 {
		return "another archive of the same files"
	}
	return someFiles(out)
}

// checkNuGet compares the audited package with what nuget.org holds: due
// reports that its version is not published. A version that nuget.org holds in
// other bytes and one below a published version are findings: a published
// version never changes, every lock file names its digest, and a PDK's version
// only rises. So is a version that is due while nobody is named whose trusted
// publishing policy takes it
// (docs/engineering/04-release-versioning-and-compatibility.md, "Release
// runbook").
func checkNuGet(ctx context.Context, p nugetPackage, d nugetDeps) (due bool, reason string, findings []string, err error) {
	v, ok := parseReleaseTag("v" + p.Version)
	if !ok {
		return false, "", []string{fmt.Sprintf("%s: version %q is not X.Y.Z, the only versions a PDK is published at", csharpPDKPackage, p.Version)}, nil
	}
	versions, err := d.versions(ctx)
	if err != nil {
		return false, "", nil, err
	}
	if slices.Contains(versions, p.Version) {
		theirs, err := d.served(ctx, p.Version)
		switch {
		case err != nil:
			return false, "", nil, err
		case theirs.ContentHash != p.ContentHash:
			return false, "", []string{fmt.Sprintf("nuget.org holds another %s %s (%s): a published version never changes, so raise Version in %s",
				csharpPDKPackage, p.Version, nugetDifferences(p.Files, theirs.Files), csharpPDKProperties)}, nil
		}
		return false, fmt.Sprintf("nuget.org holds this %s %s already", csharpPDKPackage, p.Version), nil, nil
	}
	if higher, found := above(versions, v); found {
		return false, "", []string{fmt.Sprintf("%s: version %s is below the published %s: a PDK's version only rises", csharpPDKProperties, p.Version, higher)}, nil
	}
	if d.getenv(nugetUser) == "" {
		return false, "", []string{fmt.Sprintf("%s %s is due, but %s names no user of nuget.org: an owner makes the release workflow a trusted publisher there (%s)",
			csharpPDKPackage, p.Version, nugetUser, runbook)}, nil
	}
	return true, fmt.Sprintf("%s %s is due: nuget.org does not hold it", csharpPDKPackage, p.Version), nil, nil
}

// send sends a request that holds a secret, which no redirect takes to another
// server.
func (d nugetDeps) send(req *http.Request) (data []byte, status int, err error) {
	req.Header.Set("User-Agent", registryUserAgent)
	client := *d.client
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return registryDo(&client, req)
}

// nugetAnswer is the error for an answer of nuget.org: its status and, in one
// bounded line, what it says.
func nugetAnswer(status int, text string) error {
	const most = 300
	text = strings.Map(func(r rune) rune {
		switch {
		case unicode.IsSpace(r):
			return ' '
		case unicode.IsControl(r):
			return -1
		default:
			return r
		}
	}, strings.ToValidUTF8(text, ""))
	text = strings.Join(strings.Fields(text), " ")
	if len(text) > most {
		text = strings.ToValidUTF8(text[:most], "") + "..."
	}
	if text != "" {
		text = ": " + text
	}
	return fmt.Errorf("nuget.org answered %d %s%s", status, http.StatusText(status), text)
}

// key exchanges the identity of the job for a key that may push the package
// for an hour, which the trusted publishing policy of the user gives this
// workflow.
func (d nugetDeps) key(ctx context.Context, identity, user string) (string, error) {
	body, err := json.Marshal(map[string]string{"username": user, "tokenType": "ApiKey"})
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, nugetAPI+"/token", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+identity)
	data, status, err := d.send(req)
	if err != nil {
		return "", err
	}
	var answer struct {
		APIKey string `json:"apiKey"`
		Error  string `json:"error"`
	}
	_ = json.Unmarshal(data, &answer)
	switch {
	case status != http.StatusOK && answer.Error != "":
		return "", nugetAnswer(status, answer.Error)
	case status != http.StatusOK:
		return "", nugetAnswer(status, string(data))
	case answer.APIKey == "":
		return "", errors.New("nuget.org answered no key")
	}
	return answer.APIKey, nil
}

// push uploads the package. conflict is the answer of nuget.org when it holds
// the version already, as it does after a run that ended while the package was
// scanned, or takes no package of this name from the owner of the key.
func (d nugetDeps) push(ctx context.Context, key, name string, data []byte) (conflict, err error) {
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	part, err := form.CreateFormFile("package", name)
	if err != nil {
		return nil, err
	}
	if _, err := part.Write(data); err != nil {
		return nil, err
	}
	if err := form.Close(); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, nugetAPI+"/package", &body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", form.FormDataContentType())
	req.Header.Set("X-NuGet-ApiKey", key)
	req.Header.Set("X-NuGet-Protocol-Version", "4.1.0")
	said, status, err := d.send(req)
	if err != nil {
		return nil, err
	}
	answer := nugetAnswer(status, strings.ReplaceAll(string(said), key, "***"))
	switch status {
	case http.StatusCreated, http.StatusAccepted:
		return nil, nil
	case http.StatusConflict:
		return answer, nil
	default:
		return nil, answer
	}
}

// publishNuGet publishes the audited package, whose version is due: it
// exchanges the job's identity for a key, uploads the package with it and waits
// until nuget.org serves the version with the audited content hash. The key
// ends by itself after an hour, and never reaches the output.
func publishNuGet(ctx context.Context, data []byte, p nugetPackage, d nugetDeps, stdout io.Writer) ([]string, error) {
	identity, err := identityToken(ctx, d.client, d.getenv, nugetAudience)
	if err != nil {
		return nil, err
	}
	key, err := d.key(ctx, identity, d.getenv(nugetUser))
	if err != nil {
		return nil, fmt.Errorf("exchanging the workflow identity: %w; check the trusted publishing policy of %s and that %s names the user who made it (%s)", err, csharpPDKPackage, nugetUser, runbook)
	}
	conflict, err := d.push(ctx, key, p.fileName(), data)
	if err != nil {
		return nil, fmt.Errorf("the upload of %s: %w", p.fileName(), err)
	}
	if conflict != nil {
		if _, err := fmt.Fprintf(stdout, "releasekit: %v; waiting for the upload of an earlier run\n", conflict); err != nil {
			return nil, err
		}
	}
	findings, err := upload{
		registry: "nuget.org", name: csharpPDKPackage, version: p.Version, artifact: "package", digest: "content hash",
		want: p.ContentHash, shown: "sha512 " + p.ContentHash, polls: nugetPolls, pause: nugetPollWait,
		listed: func(ctx context.Context) (string, bool, error) {
			versions, err := d.versions(ctx)
			if err != nil || !slices.Contains(versions, p.Version) {
				return "", false, err
			}
			theirs, err := d.served(ctx, p.Version)
			return theirs.ContentHash, err == nil, err
		},
	}.await(ctx, d.wait, stdout)
	if err != nil {
		return nil, errors.Join(err, conflict)
	}
	return findings, nil
}

// runPublishNuGet publishes the audited package of the C# PDK through
// nuget.org's trusted publishing, unless its version is published already,
// which a run that is run again finds, or the properties of sdk/dotnet keep the
// package from nuget.org, as while its language is Planned
// (docs/engineering/04-release-versioning-and-compatibility.md, "Release
// pipeline"). With o.check it only checks what nuget.org holds, before the
// release tags anything.
func runPublishNuGet(ctx context.Context, o publishNuGetOptions, d nugetDeps, stdout io.Writer) ([]string, error) {
	data, err := os.ReadFile(o.file)
	if err != nil {
		return nil, err
	}
	p, err := readNuGetPackage(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", o.file, err)
	}
	props, err := os.ReadFile(filepath.Join(o.root, filepath.FromSlash(csharpPDKProperties)))
	if err != nil {
		return nil, err
	}
	if csharpPDKPrivate(props) {
		_, err := fmt.Fprintf(stdout, "releasekit: %s %s is private, so no release publishes it\n", csharpPDKPackage, p.Version)
		return nil, err
	}
	due, reason, findings, err := checkNuGet(ctx, p, d)
	if err != nil || len(findings) > 0 {
		return findings, err
	}
	if _, err := fmt.Fprintf(stdout, "releasekit: %s\n", reason); err != nil || !due || o.check {
		return nil, err
	}
	return publishNuGet(ctx, data, p, d, stdout)
}
