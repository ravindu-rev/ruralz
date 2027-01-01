// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// fakeNuGetKey is the key of the fake nuget.org, which no output may hold.
const fakeNuGetKey = "oy2nugetkey"

// fakeNuGet answers for nuget.org and for the identity endpoint of GitHub
// Actions, as the transport of an HTTP client, and records what it was asked
// with a secret, in order.
type fakeNuGet struct {
	t *testing.T
	// packages are the packages it serves by version, and listed the versions
	// it lists, nil for a package that it does not know.
	packages map[string][]byte
	listed   []string
	// indexStatus, keyStatus and pushStatus replace the answers of a service
	// that does what it is asked, with the texts key and push.
	indexStatus, keyStatus, pushStatus int
	keyText, pushText                  string
	// afterIndex, when set, runs after the n-th answer about the versions.
	afterIndex func(n int)
	indexReads int
	calls      []string
	// pushed gets the package that was uploaded.
	pushed func(data []byte)
}

// RoundTrip implements http.RoundTripper.
func (f *fakeNuGet) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	rec := httptest.NewRecorder()
	f.serve(rec, req)
	return rec.Result(), nil
}

func (f *fakeNuGet) client() *http.Client { return &http.Client{Transport: f} }

func (f *fakeNuGet) serve(w http.ResponseWriter, req *http.Request) {
	if req.URL.Host != "actions.example.com" && req.Header.Get("User-Agent") != registryUserAgent {
		f.t.Errorf("%s %s names the client %q", req.Method, req.URL, req.Header.Get("User-Agent"))
	}
	switch what := req.Method + " " + req.URL.String(); what {
	case "GET https://api.nuget.org/v3-flatcontainer/ruralz.pdk/index.json":
		f.indexReads++
		switch {
		case f.indexStatus != 0:
			w.WriteHeader(f.indexStatus)
		case f.listed == nil:
			w.WriteHeader(http.StatusNotFound)
		default:
			writeJSON(w, http.StatusOK, map[string]any{"versions": f.listed})
		}
		if f.afterIndex != nil {
			f.afterIndex(f.indexReads)
		}
	case "GET https://actions.example.com/token?api-version=2.0&audience=https%3A%2F%2Fwww.nuget.org":
		f.calls = append(f.calls, "identity")
		if got := req.Header.Get("Authorization"); got != "Bearer "+fakeRequestToken {
			f.t.Errorf("identity request authorized by %q", got)
		}
		writeJSON(w, http.StatusOK, map[string]string{"value": fakeIdentity})
	case "POST https://www.nuget.org/api/v2/token":
		f.calls = append(f.calls, "key")
		var body map[string]string
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil || len(body) != 2 || body["username"] != "release-owner" || body["tokenType"] != "ApiKey" ||
			req.Header.Get("Authorization") != "Bearer "+fakeIdentity || req.Header.Get("Content-Type") != "application/json" {
			f.t.Errorf("key request %q, %v, %q", body, err, req.Header)
		}
		if f.keyStatus != 0 {
			w.Header().Set("Location", "https://example.com/")
			w.WriteHeader(f.keyStatus)
			_, _ = io.WriteString(w, f.keyText)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"tokenType": "ApiKey", "expires": "2026-10-01T13:00:00Z", "apiKey": fakeNuGetKey})
	case "PUT https://www.nuget.org/api/v2/package":
		f.calls = append(f.calls, "push")
		if req.Header.Get("X-NuGet-ApiKey") != fakeNuGetKey || req.Header.Get("X-NuGet-Protocol-Version") != "4.1.0" || req.Header.Get("Authorization") != "" {
			f.t.Errorf("upload with %q", req.Header)
		}
		form, err := req.MultipartReader()
		if err != nil {
			f.t.Errorf("upload: %v", err)
			return
		}
		part, err := form.NextPart()
		if err != nil {
			f.t.Errorf("upload: %v", err)
			return
		}
		data, err := io.ReadAll(part)
		if _, more := form.NextPart(); err != nil || !errors.Is(more, io.EOF) || part.FileName() != "Ruralz.Pdk.1.1.0.nupkg" {
			f.t.Errorf("upload of %q: %v, then %v", part.FileName(), err, more)
		}
		if f.pushStatus != 0 {
			w.Header().Set("Location", "https://example.com/")
			w.WriteHeader(f.pushStatus)
			_, _ = io.WriteString(w, f.pushText)
			return
		}
		f.pushed(data)
		w.WriteHeader(http.StatusCreated)
	default:
		version, ok := strings.CutPrefix(what, "GET https://api.nuget.org/v3-flatcontainer/ruralz.pdk/")
		version, _, _ = strings.Cut(version, "/")
		if data, held := f.packages[version]; ok && held && strings.HasSuffix(what, "/ruralz.pdk."+version+".nupkg") {
			_, _ = w.Write(data)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}
}

// hold makes nuget.org list and serve a package as version 1.1.0: signed, as
// it signs every one.
func (f *fakeNuGet) hold(members map[string]string) {
	f.listed = append(f.listed, "1.1.0")
	f.packages["1.1.0"] = signedNuGet(members)
}

// signedNuGet is the package of members with the signature that nuget.org adds
// at the end.
func signedNuGet(members map[string]string) []byte {
	var ms []member
	stored, err := readZip(nugetBytes(members))
	if err != nil {
		return nil
	}
	for _, m := range stored {
		ms = append(ms, m.member)
	}
	return writeNuGet(append(ms, member{Path: nugetSignature, Data: []byte("signature")}))
}

// nugetFixture is a package of the C# PDK at version 1.1.0 in a repository
// checkout, with the fake that publishes it.
type nugetFixture struct {
	t       *testing.T
	fake    *fakeNuGet
	members map[string]string
	opts    publishNuGetOptions
	deps    nugetDeps
	env     map[string]string
	waits   []time.Duration
	stdout  bytes.Buffer
}

func newNuGetFixture(t *testing.T) *nugetFixture {
	t.Helper()
	fx := &nugetFixture{t: t, members: map[string]string{
		"Ruralz.Pdk.nuspec": strings.Replace(pdkNuspec, "$version$", "1.1.0", 1), "LICENSE": pdkLicenseText, "lib/net10.0/Ruralz.Pdk.dll": "MZ library",
	}}
	root := t.TempDir()
	pdkRepo{&repo{t: t, dir: root}}.csharpPDK("1.1.0", false)
	fx.opts = publishNuGetOptions{root: root, file: filepath.Join(t.TempDir(), "Ruralz.Pdk.1.1.0.nupkg")}
	fx.pack()
	fx.fake = &fakeNuGet{t: t, packages: map[string][]byte{}, listed: []string{"0.9.0", "1.0.0"}}
	fx.fake.pushed = func([]byte) { fx.fake.hold(fx.members) }
	fx.env = map[string]string{ //nolint:gosec // G101: made-up values.
		"ACTIONS_ID_TOKEN_REQUEST_URL":   "https://actions.example.com/token?api-version=2.0",
		"ACTIONS_ID_TOKEN_REQUEST_TOKEN": fakeRequestToken,
		"NUGET_USER":                     "release-owner",
	}
	fx.deps = nugetDeps{
		getenv: func(k string) string { return fx.env[k] },
		client: fx.fake.client(),
		wait: func(ctx context.Context, d time.Duration) error {
			fx.waits = append(fx.waits, d)
			return ctx.Err()
		},
	}
	return fx
}

// pack writes the package of the fixture's members.
func (fx *nugetFixture) pack() {
	fx.t.Helper()
	writeFile(fx.t, fx.opts.file, string(nugetBytes(fx.members)))
}

// with returns the fixture's members with changes.
func (fx *nugetFixture) with(change func(members map[string]string)) map[string]string {
	members := map[string]string{}
	for name, text := range fx.members {
		members[name] = text
	}
	change(members)
	return members
}

// run publishes, or checks, the fixture's package, and checks that the output
// holds no secret.
func (fx *nugetFixture) run(ctx context.Context) ([]string, error) {
	fx.t.Helper()
	findings, err := runPublishNuGet(ctx, fx.opts, fx.deps, &fx.stdout)
	said := fx.stdout.String() + strings.Join(findings, "\n")
	if err != nil {
		said += err.Error()
	}
	for _, secret := range []string{fakeRequestToken, fakeIdentity, fakeNuGetKey} {
		if strings.Contains(said, secret) {
			fx.t.Errorf("the output holds the secret %q:\n%s", secret, said)
		}
	}
	return findings, err
}

// TestPublishNuGet: a due version is published once, in order: the job's
// identity becomes a key of the policy's user, the audited bytes are uploaded
// with it, and the run ends when nuget.org serves them, with its signature.
func TestPublishNuGet(t *testing.T) {
	fx := newNuGetFixture(t)
	fx.fake.pushed = func(data []byte) {
		if !bytes.Equal(data, readBack(t, fx.opts.file)) {
			t.Error("other bytes than the audited ones were uploaded")
		}
		// nuget.org lists the version once it is scanned, on the third read.
		reads := fx.fake.indexReads
		fx.fake.afterIndex = func(n int) {
			if n == reads+2 {
				fx.fake.hold(fx.members)
			}
		}
	}
	findings, err := fx.run(t.Context())
	if err != nil || len(findings) > 0 {
		t.Fatalf("findings %q, %v", findings, err)
	}
	if want := []string{"identity", "key", "push"}; !slices.Equal(fx.fake.calls, want) {
		t.Errorf("calls %q, want %q", fx.fake.calls, want)
	}
	if want := []time.Duration{nugetPollWait, nugetPollWait}; !slices.Equal(fx.waits, want) {
		t.Errorf("waits %v, want %v", fx.waits, want)
	}
	want := "releasekit: Ruralz.Pdk 1.1.0 is due: nuget.org does not hold it\nreleasekit: published Ruralz.Pdk 1.1.0, sha512 " + hashOf(t, fx.opts.file) + "\n"
	if got := fx.stdout.String(); got != want {
		t.Errorf("output %q, want %q", got, want)
	}

	// Run again: the version is published, so nothing asks for a key.
	fx.fake.calls = nil
	fx.stdout.Reset()
	if findings, err := fx.run(t.Context()); err != nil || len(findings) > 0 || len(fx.fake.calls) != 0 || fx.stdout.String() != "releasekit: nuget.org holds this Ruralz.Pdk 1.1.0 already\n" {
		t.Errorf("a rerun: findings %q, %v, calls %q, output %q", findings, err, fx.fake.calls, fx.stdout.String())
	}
}

// TestPublishPrivateNuGet: a private package is never published, and nuget.org
// is not even asked about it.
func TestPublishPrivateNuGet(t *testing.T) {
	for _, check := range []bool{true, false} {
		fx := newNuGetFixture(t)
		pdkRepo{&repo{t: t, dir: fx.opts.root}}.csharpPDK("1.1.0", true)
		fx.env["NUGET_USER"] = ""
		fx.opts.check = check
		findings, err := fx.run(t.Context())
		if err != nil || len(findings) != 0 || fx.fake.indexReads != 0 || len(fx.fake.calls) != 0 || fx.stdout.String() != "releasekit: Ruralz.Pdk 1.1.0 is private, so no release publishes it\n" {
			t.Errorf("check %t: findings %q, %v, %d reads, calls %q, output %q", check, findings, err, fx.fake.indexReads, fx.fake.calls, fx.stdout.String())
		}
	}
}

// TestCheckNuGet: what nuget.org holds decides whether a version is due: the
// same bytes are published already; other bytes, a version below a published
// one and a due version that no named user may publish stop the run before the
// release tags anything. A check never asks for a key.
func TestCheckNuGet(t *testing.T) {
	for name, c := range map[string]struct {
		change  func(fx *nugetFixture)
		want    string
		refused bool
	}{
		"due":                  {func(*nugetFixture) {}, "Ruralz.Pdk 1.1.0 is due: nuget.org does not hold it", false},
		"unknown to nuget.org": {func(fx *nugetFixture) { fx.fake.listed = nil }, "Ruralz.Pdk 1.1.0 is due: nuget.org does not hold it", false},
		"published":            {func(fx *nugetFixture) { fx.fake.hold(fx.members) }, "nuget.org holds this Ruralz.Pdk 1.1.0 already", false},
		"published, and nobody is named": {func(fx *nugetFixture) {
			fx.fake.hold(fx.members)
			fx.env["NUGET_USER"] = ""
		}, "nuget.org holds this Ruralz.Pdk 1.1.0 already", false},
		"published with other content": {func(fx *nugetFixture) {
			fx.fake.hold(fx.with(func(m map[string]string) {
				m["lib/net10.0/Ruralz.Pdk.dll"], m["README.md"] = "MZ other", "x"
				delete(m, "LICENSE")
			}))
		}, "nuget.org holds another Ruralz.Pdk 1.1.0 (LICENSE, README.md, lib/net10.0/Ruralz.Pdk.dll): a published version never changes, so raise Version in sdk/dotnet/Directory.Build.props", true},
		"published in another archive": {func(fx *nugetFixture) {
			var ms []member
			for name, text := range fx.members {
				ms = append(ms, member{Path: name, Data: []byte(text)})
			}
			fx.fake.listed, fx.fake.packages["1.1.0"] = []string{"1.1.0"}, zipBytes(fx.t, ms...)
		}, "nuget.org holds another Ruralz.Pdk 1.1.0 (another archive of the same files): ", true},
		"below a published version": {
			func(fx *nugetFixture) { fx.fake.listed = append(fx.fake.listed, "1.2.0") },
			"sdk/dotnet/Directory.Build.props: version 1.1.0 is below the published 1.2.0: a PDK's version only rises", true,
		},
		"below a published pre-release": {func(fx *nugetFixture) { fx.fake.listed = []string{"2.0.0-beta.1"} }, "sdk/dotnet/Directory.Build.props: version 1.1.0 is below the published 2.0.0-beta.1", true},
		"above its own pre-release":     {func(fx *nugetFixture) { fx.fake.listed = []string{"1.1.0-rc.1"} }, "Ruralz.Pdk 1.1.0 is due", false},
		"nobody is named": {
			func(fx *nugetFixture) { fx.env["NUGET_USER"] = "" },
			"Ruralz.Pdk 1.1.0 is due, but NUGET_USER names no user of nuget.org: an owner makes the release workflow a trusted publisher there (docs/engineering/04-release-versioning-and-compatibility.md, \"Release runbook\")", true,
		},
		"no X.Y.Z": {func(fx *nugetFixture) {
			fx.members["Ruralz.Pdk.nuspec"] = strings.Replace(pdkNuspec, "$version$", "1.1.0-rc.1", 1)
			fx.pack()
		}, `Ruralz.Pdk: version "1.1.0-rc.1" is not X.Y.Z`, true},
	} {
		t.Run(name, func(t *testing.T) {
			fx := newNuGetFixture(t)
			c.change(fx)
			fx.opts.check = true
			findings, err := fx.run(t.Context())
			if err != nil || c.refused != (len(findings) == 1) {
				t.Fatalf("findings %q, %v", findings, err)
			}
			if got := strings.TrimPrefix(fx.stdout.String(), "releasekit: ") + strings.Join(findings, "\n"); !strings.HasPrefix(got, c.want) {
				t.Errorf("%q, want %q", got, c.want)
			}
			if len(fx.fake.calls) != 0 {
				t.Errorf("a check called %q", fx.fake.calls)
			}
		})
	}
}

// TestCheckNuGetErrors: versions or a package that cannot be read are an error,
// never a decision.
func TestCheckNuGetErrors(t *testing.T) {
	for name, c := range map[string]struct {
		change func(fx *nugetFixture)
		want   string
	}{
		"nuget.org is down": {func(fx *nugetFixture) { fx.fake.indexStatus = http.StatusServiceUnavailable }, "GET https://api.nuget.org/v3-flatcontainer/ruralz.pdk/index.json: 503 Service Unavailable"},
		"no file":           {func(fx *nugetFixture) { fx.fake.listed = []string{"1.1.0"} }, "nuget.org lists Ruralz.Pdk 1.1.0 but serves no file of it"},
		"no archive": {func(fx *nugetFixture) {
			fx.fake.listed, fx.fake.packages["1.1.0"] = []string{"1.1.0"}, []byte("x")
		}, "the published Ruralz.Pdk 1.1.0: the package is no zip as NuGet writes one"},
		"no JSON": {func(fx *nugetFixture) {
			fx.deps.client = &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("{"))}, nil
			})}
		}, "nuget.org's versions of Ruralz.Pdk: "},
		"no package":    {func(fx *nugetFixture) { writeFile(fx.t, fx.opts.file, "x") }, "Ruralz.Pdk.1.1.0.nupkg: the package is no zip as NuGet writes one"},
		"no such file":  {func(fx *nugetFixture) { fx.opts.file = filepath.Join(fx.t.TempDir(), "absent") }, "absent"},
		"no repository": {func(fx *nugetFixture) { fx.opts.root = fx.t.TempDir() }, "Directory.Build.props"},
	} {
		t.Run(name, func(t *testing.T) {
			fx := newNuGetFixture(t)
			c.change(fx)
			fx.opts.check = true
			if findings, err := fx.run(t.Context()); err == nil || len(findings) != 0 || !strings.Contains(err.Error(), c.want) {
				t.Errorf("findings %q, err %v; want an error with %q", findings, err, c.want)
			}
		})
	}
}

// TestPublishNuGetFailures: whatever fails, the run says what nuget.org said
// and what is left to do, and no secret goes to another server.
func TestPublishNuGetFailures(t *testing.T) {
	all := []string{"identity", "key", "push"}
	const policy = "; check the trusted publishing policy of Ruralz.Pdk and that NUGET_USER names the user who made it (docs/engineering/04-release-versioning-and-compatibility.md, \"Release runbook\")"
	for name, c := range map[string]struct {
		change func(fx *nugetFixture)
		// calls are the calls made, err the error's text, or finding the
		// finding's; both empty for a success.
		calls        []string
		err, finding string
		waits        int
	}{
		"no identity": {
			func(fx *nugetFixture) { delete(fx.env, "ACTIONS_ID_TOKEN_REQUEST_URL") }, nil,
			"no workflow identity: publishing needs a GitHub Actions job with id-token: write", "", 0,
		},
		"no policy": {func(fx *nugetFixture) {
			fx.fake.keyStatus, fx.fake.keyText = http.StatusUnauthorized, `{"error": "No matching trust policy owned by user 'release-owner' was found."}`
		}, all[:2], "exchanging the workflow identity: nuget.org answered 401 Unauthorized: No matching trust policy owned by user 'release-owner' was found." + policy, "", 0},
		"a page instead of a key": {func(fx *nugetFixture) {
			fx.fake.keyStatus, fx.fake.keyText = http.StatusBadGateway, "<html>\r\n\x1b[31m::error::"+strings.Repeat("x", 400)+"</html>"
		}, all[:2], "exchanging the workflow identity: nuget.org answered 502 Bad Gateway: <html> [31m::error::" + strings.Repeat("x", 280) + "..." + policy, "", 0},
		"no key": {func(fx *nugetFixture) { fx.fake.keyStatus = http.StatusOK }, all[:2], "exchanging the workflow identity: nuget.org answered no key" + policy, "", 0},
		"a redirect of the identity": {
			func(fx *nugetFixture) { fx.fake.keyStatus = http.StatusTemporaryRedirect }, all[:2],
			"exchanging the workflow identity: nuget.org answered 307 Temporary Redirect" + policy, "", 0,
		},
		"a redirect of the key": {
			func(fx *nugetFixture) { fx.fake.pushStatus = http.StatusTemporaryRedirect }, all,
			"the upload of Ruralz.Pdk.1.1.0.nupkg: nuget.org answered 307 Temporary Redirect", "", 0,
		},
		"an upload that is refused": {func(fx *nugetFixture) {
			fx.fake.pushStatus, fx.fake.pushText = http.StatusForbidden, "The specified API key "+fakeNuGetKey+" is invalid."
		}, all, "the upload of Ruralz.Pdk.1.1.0.nupkg: nuget.org answered 403 Forbidden: The specified API key *** is invalid.", "", 0},
		"an upload of an earlier run": {func(fx *nugetFixture) {
			fx.fake.pushStatus, fx.fake.pushText = http.StatusConflict, "A package with id 'Ruralz.Pdk' and version '1.1.0' already exists and cannot be modified."
			reads := 0
			fx.fake.afterIndex = func(int) {
				if reads++; reads == 3 {
					fx.fake.hold(fx.members)
				}
			}
		}, all, "", "", 2},
		"a name that another owner reserved": {func(fx *nugetFixture) {
			fx.fake.pushStatus, fx.fake.pushText = http.StatusConflict, "This package ID has been reserved."
		}, all, "nuget.org did not list Ruralz.Pdk 1.1.0 in 1h0m0s; run the job again\nnuget.org answered 409 Conflict: This package ID has been reserved.", "", nugetPolls - 1},
		"nuget.org serves other bytes": {func(fx *nugetFixture) {
			fx.fake.pushed = func([]byte) { fx.fake.hold(fx.with(func(m map[string]string) { m["LICENSE"] = "MIT\n" })) }
		}, all, "", "nuget.org lists Ruralz.Pdk 1.1.0 with the content hash ", 0},
		"nuget.org never lists it": {
			func(fx *nugetFixture) { fx.fake.pushed = func([]byte) {} }, all,
			"nuget.org did not list Ruralz.Pdk 1.1.0 in 1h0m0s; run the job again", "", nugetPolls - 1,
		},
		"nuget.org is down for a while": {func(fx *nugetFixture) {
			ok := fx.fake.pushed
			fx.fake.pushed = func(data []byte) { fx.fake.indexStatus = http.StatusBadGateway; ok(data) }
		}, all, "", "", 1},
	} {
		t.Run(name, func(t *testing.T) {
			fx := newNuGetFixture(t)
			wait := fx.deps.wait
			// The first wait ends an outage of nuget.org.
			fx.deps.wait = func(ctx context.Context, d time.Duration) error {
				fx.fake.indexStatus = 0
				return wait(ctx, d)
			}
			c.change(fx)
			findings, err := fx.run(t.Context())
			switch {
			case c.err != "" && (err == nil || err.Error() != c.err):
				t.Errorf("err %v, want %q", err, c.err)
			case c.err == "" && err != nil:
				t.Errorf("err %v", err)
			case c.finding != "" && (len(findings) != 1 || !strings.HasPrefix(findings[0], c.finding)):
				t.Errorf("findings %q, want %q", findings, c.finding)
			case c.finding == "" && len(findings) != 0:
				t.Errorf("findings %q", findings)
			}
			if !slices.Equal(fx.fake.calls, c.calls) {
				t.Errorf("calls %q, want %q", fx.fake.calls, c.calls)
			}
			if len(fx.waits) != c.waits {
				t.Errorf("%d waits, want %d", len(fx.waits), c.waits)
			}
			if done := strings.Contains(fx.stdout.String(), "releasekit: published Ruralz.Pdk 1.1.0, sha512 "); done != (c.err == "" && c.finding == "") {
				t.Errorf("output %q", fx.stdout.String())
			}
		})
	}
}

// TestPublishNuGetCommand: the subcommand checks and publishes nothing with
// -check, exits 1 on findings and needs its package.
func TestPublishNuGetCommand(t *testing.T) {
	fx := newNuGetFixture(t)
	publish := func(args ...string) (int, string, string) {
		var stdout, stderr bytes.Buffer
		code := run(t.Context(), append([]string{"publish-nuget", "-C", fx.opts.root}, args...), &stdout, &stderr, testEnv(fx.env, fx.fake.client()))
		return code, stdout.String(), stderr.String()
	}
	if code, stdout, stderr := publish("-check", "-package", fx.opts.file); code != 0 || stdout != "releasekit: Ruralz.Pdk 1.1.0 is due: nuget.org does not hold it\n" {
		t.Errorf("exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	fx.env["NUGET_USER"] = ""
	if code, _, stderr := publish("-check", "-package", fx.opts.file); code != 1 || !strings.Contains(stderr, "NUGET_USER names no user of nuget.org") || !strings.Contains(stderr, "releasekit publish-nuget: 1 finding(s)") {
		t.Errorf("findings: exit %d, stderr %q", code, stderr)
	}
	if code, _, stderr := publish(); code != 2 || !strings.Contains(stderr, "releasekit publish-nuget: -package is required") {
		t.Errorf("without -package: exit %d, stderr %q", code, stderr)
	}
}
