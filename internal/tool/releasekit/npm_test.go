// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// fakeNPM answers for the npm registry, as the transport of an HTTP client.
type fakeNPM struct {
	t *testing.T
	// versions holds the integrity of each version npm lists, and files the
	// package it serves of some.
	versions map[string]string
	files    map[string][]byte
	// unpublished are the versions npm listed once.
	unpublished []string
	// unknown is a package npm does not know.
	unknown bool
	// status replaces the 200 answer of the document.
	status int
	// afterRead, when set, runs after the n-th answer of the document.
	afterRead func(n int)
	reads     int
}

// RoundTrip implements http.RoundTripper.
func (f *fakeNPM) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	rec := httptest.NewRecorder()
	f.serve(rec, req)
	return rec.Result(), nil
}

func (f *fakeNPM) client() *http.Client { return &http.Client{Transport: f} }

func (f *fakeNPM) serve(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodGet || req.URL.Host != "registry.npmjs.org" || req.Header.Get("User-Agent") != registryUserAgent || req.Header.Get("Authorization") != "" {
		f.t.Errorf("%s %s of %q", req.Method, req.URL, req.Header.Get("User-Agent"))
	}
	if version, ok := strings.CutPrefix(req.URL.EscapedPath(), "/@ruralz/pdk/-/"); ok {
		if data, held := f.files[version]; held {
			_, _ = w.Write(data)
			return
		}
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if got := req.URL.EscapedPath(); got != "/@ruralz%2fpdk" {
		f.t.Errorf("GET %s", got)
	}
	f.reads++
	switch {
	case f.status != 0:
		w.WriteHeader(f.status)
	case f.unknown:
		w.WriteHeader(http.StatusNotFound)
	default:
		type dist struct {
			Integrity string `json:"integrity"`
			Tarball   string `json:"tarball"`
		}
		versions, times := map[string]map[string]dist{}, map[string]any{"created": "2026-10-01T12:00:00.000Z", "modified": "2026-10-01T12:00:00.000Z"}
		for v, digest := range f.versions {
			versions[v] = map[string]dist{"dist": {Integrity: digest, Tarball: npmRegistry + "@ruralz/pdk/-/" + v}}
			times[v] = "2026-10-01T12:00:00.000Z"
		}
		for _, v := range f.unpublished {
			times[v] = "2026-10-01T12:00:00.000Z"
		}
		writeJSON(w, http.StatusOK, map[string]any{"name": typeScriptPDKPackage, "versions": versions, "time": times})
	}
	if f.afterRead != nil {
		f.afterRead(f.reads)
	}
}

// npmFixture is a package of the TypeScript PDK at version 1.1.0, with the
// fakes that publish it.
type npmFixture struct {
	t    *testing.T
	fake *fakeNPM
	// members are the package's files below package/; data is the package.
	members map[string]string
	data    []byte
	opts    publishNPMOptions
	deps    npmDeps
	// integrity is what npm says in a dry run that it would send, and
	// publish what npm publish does.
	integrity string
	publish   func() (stdout, stderr string, err error)
	// calls are the runs of npm, in order.
	calls  []string
	waits  []time.Duration
	stdout bytes.Buffer
}

func newNPMFixture(t *testing.T) *npmFixture {
	t.Helper()
	fx := &npmFixture{t: t, members: map[string]string{
		"package.json": `{"name": "@ruralz/pdk", "version": "1.1.0"}`, "dist/index.js": "export {};\n", "LICENSE": pdkLicenseText,
	}}
	fx.fake = &fakeNPM{t: t, versions: map[string]string{"0.0.0": "sha512-00", "1.0.0": "sha512-10"}, files: map[string][]byte{}}
	fx.opts.file = filepath.Join(t.TempDir(), "ruralz-pdk-1.1.0.tgz")
	fx.pack()
	fx.publish = func() (string, string, error) {
		fx.fake.versions["1.1.0"] = integrity(fx.data)
		return "+ @ruralz/pdk@1.1.0\n", "npm notice Publishing with provenance\n", nil
	}
	env := map[string]string{ //nolint:gosec // G101: made-up values.
		"ACTIONS_ID_TOKEN_REQUEST_URL":   "https://actions.example.com/token?api-version=2.0",
		"ACTIONS_ID_TOKEN_REQUEST_TOKEN": fakeRequestToken,
	}
	fx.deps = npmDeps{
		getenv: func(k string) string { return env[k] },
		client: fx.fake.client(),
		npm:    fx.npm,
		wait: func(ctx context.Context, d time.Duration) error {
			fx.waits = append(fx.waits, d)
			return ctx.Err()
		},
	}
	return fx
}

// pack writes the package of the fixture's members.
func (fx *npmFixture) pack() {
	fx.t.Helper()
	fx.data = crateBytes(fx.t, npmRoot, fx.members)
	fx.integrity = integrity(fx.data)
	writeFile(fx.t, fx.opts.file, string(fx.data))
}

// npm stands in for npm: it takes only the two runs that publishing needs, on
// the audited bytes and in a directory that holds nothing else, and only the
// one that publishes sees the job's identity.
func (fx *npmFixture) npm(_ context.Context, dir string, identity bool, args ...string) (stdout, stderr []byte, err error) {
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 || !bytes.Equal(readBack(fx.t, filepath.Join(dir, "package.tgz")), fx.data) {
		fx.t.Errorf("npm runs beside %v, %v; want the audited package alone", entries, err)
	}
	publish := []string{"publish", "./package.tgz", "--registry=https://registry.npmjs.org/", "--access=public", "--provenance", "--ignore-scripts"}
	switch {
	case slices.Equal(args, append(slices.Clone(publish), "--dry-run", "--json")) && !identity:
		fx.calls = append(fx.calls, "dry run")
		return fmt.Appendf(nil, `{"@ruralz/pdk": {"id": "@ruralz/pdk@1.1.0", "integrity": %q}}`, fx.integrity), []byte("npm warn not logged in\n"), nil
	case slices.Equal(args, append(slices.Clone(publish), "--loglevel=verbose")) && identity:
		fx.calls = append(fx.calls, "publish")
		out, errs, err := fx.publish()
		return []byte(out), []byte(errs), err
	}
	fx.t.Errorf("npm %q with identity %t", args, identity)
	return nil, nil, errors.New("unexpected npm command")
}

// run publishes, or checks, the fixture's package.
func (fx *npmFixture) run(ctx context.Context) ([]string, error) {
	fx.t.Helper()
	return runPublishNPM(ctx, fx.opts, fx.deps, &fx.stdout)
}

// published adds version 1.1.0 to npm with the given members changed.
func (fx *npmFixture) published(change func(members map[string]string)) {
	members := map[string]string{}
	for name, text := range fx.members {
		members[name] = text
	}
	change(members)
	data := crateBytes(fx.t, npmRoot, members)
	fx.fake.files["1.1.0"], fx.fake.versions["1.1.0"] = data, integrity(data)
}

// TestPublishNPM: a due version is published once, in order: a dry run proves
// that npm would send the audited bytes, npm publishes them with the job's
// identity, and the run ends when npm lists the audited integrity.
func TestPublishNPM(t *testing.T) {
	fx := newNPMFixture(t)
	fx.publish = func() (string, string, error) {
		// npm lists the version on the third read after the upload.
		reads := fx.fake.reads
		fx.fake.afterRead = func(n int) {
			if n == reads+2 {
				fx.fake.versions["1.1.0"] = integrity(fx.data)
			}
		}
		return "+ @ruralz/pdk@1.1.0\n", "npm notice Publishing with provenance\n", nil
	}
	findings, err := fx.run(t.Context())
	if err != nil || len(findings) > 0 {
		t.Fatalf("findings %q, %v", findings, err)
	}
	if want := []string{"dry run", "publish"}; !slices.Equal(fx.calls, want) {
		t.Errorf("calls %q, want %q", fx.calls, want)
	}
	if want := []time.Duration{listPollWait, listPollWait}; !slices.Equal(fx.waits, want) {
		t.Errorf("waits %v, want %v", fx.waits, want)
	}
	want := "releasekit: @ruralz/pdk 1.1.0 is due: npm does not hold it\nnpm notice Publishing with provenance\n+ @ruralz/pdk@1.1.0\n" +
		"releasekit: published @ruralz/pdk 1.1.0, " + integrity(fx.data) + "\n"
	if got := fx.stdout.String(); got != want {
		t.Errorf("output %q, want %q", got, want)
	}

	// Run again: the version is published, so npm does not run.
	fx.calls = nil
	fx.stdout.Reset()
	if findings, err := fx.run(t.Context()); err != nil || len(findings) > 0 || len(fx.calls) != 0 || fx.stdout.String() != "releasekit: npm holds this @ruralz/pdk 1.1.0 already\n" {
		t.Errorf("a rerun: findings %q, %v, calls %q, output %q", findings, err, fx.calls, fx.stdout.String())
	}
}

// TestPublishPrivateNPM: a private package is never published, and npm is not
// even asked about it.
func TestPublishPrivateNPM(t *testing.T) {
	for _, check := range []bool{true, false} {
		fx := newNPMFixture(t)
		fx.members["package.json"] = `{"name": "@ruralz/pdk", "version": "1.1.0", "private": true}`
		fx.pack()
		fx.fake.unknown = true
		fx.opts.check = check
		findings, err := fx.run(t.Context())
		if err != nil || len(findings) != 0 || fx.fake.reads != 0 || len(fx.calls) != 0 || fx.stdout.String() != "releasekit: @ruralz/pdk 1.1.0 is private, so no release publishes it\n" {
			t.Errorf("check %t: findings %q, %v, %d reads, calls %q, output %q", check, findings, err, fx.fake.reads, fx.calls, fx.stdout.String())
		}
	}
}

// TestCheckNPM: what npm holds decides whether a version is due: the same
// content is published already; other content, a number that was unpublished,
// a version below one npm holds or held and a package npm does not know stop
// the run before the release tags anything. A check never runs npm.
func TestCheckNPM(t *testing.T) {
	for name, c := range map[string]struct {
		change  func(fx *npmFixture)
		want    string
		refused bool
	}{
		"due":       {func(*npmFixture) {}, "@ruralz/pdk 1.1.0 is due: npm does not hold it", false},
		"published": {func(fx *npmFixture) { fx.published(func(map[string]string) {}) }, "npm holds this @ruralz/pdk 1.1.0 already", false},
		"published in another archive": {func(fx *npmFixture) {
			fx.published(func(map[string]string) {})
			var again bytes.Buffer
			if err := writeTarGz(&again, []member{
				{Path: "package/LICENSE", Mode: modeExec, Data: []byte(pdkLicenseText)},
				{Path: "package/dist/index.js", Mode: modeFile, Data: []byte(fx.members["dist/index.js"])},
				{Path: "package/package.json", Mode: modeFile, Data: []byte(fx.members["package.json"])},
			}, time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)); err != nil {
				fx.t.Fatal(err)
			}
			fx.fake.files["1.1.0"], fx.fake.versions["1.1.0"] = again.Bytes(), integrity(again.Bytes())
		}, "npm holds @ruralz/pdk 1.1.0 already, with the same content", false},
		"published with another formatter": {func(fx *npmFixture) {
			fx.published(func(m map[string]string) {
				m["package.json"] = `{"name": "@ruralz/pdk", "version": "1.1.0", "devDependencies": {"prettier": "3.10.3"}}`
			})
			fx.members["package.json"] = `{"name": "@ruralz/pdk", "version": "1.1.0", "devDependencies": {"prettier": "3.11.0"}}`
			fx.pack()
		}, "npm holds @ruralz/pdk 1.1.0 already, with the same content", false},
		"published by another compiler": {func(fx *npmFixture) {
			fx.published(func(m map[string]string) {
				m["package.json"] = `{"name": "@ruralz/pdk", "version": "1.1.0", "devDependencies": {"typescript": "6.0.3"}}`
			})
			fx.members["package.json"] = `{"name": "@ruralz/pdk", "version": "1.1.0", "devDependencies": {"typescript": "6.1.0"}}`
			fx.pack()
		}, "npm holds another @ruralz/pdk 1.1.0 (package.json): ", true},
		"published with other content": {func(fx *npmFixture) {
			fx.published(func(m map[string]string) {
				m["dist/index.js"], m["dist/old.js"] = "other\n", "old\n"
				delete(m, "LICENSE")
			})
		}, "npm holds another @ruralz/pdk 1.1.0 (LICENSE, dist/index.js, dist/old.js): a published version never changes, so raise version in sdk/typescript/package.json", true},
		"unpublished since": {func(fx *npmFixture) { fx.fake.unpublished = []string{"1.1.0"} }, "npm held @ruralz/pdk 1.1.0 until it was unpublished, and takes no version twice: raise version in sdk/typescript/package.json", true},
		"below a published version": {
			func(fx *npmFixture) { fx.fake.versions["1.2.0"] = "sha512-12" },
			"sdk/typescript/package.json: version 1.1.0 is below the published 1.2.0: a PDK's version only rises", true,
		},
		"below an unpublished version": {
			func(fx *npmFixture) { fx.fake.unpublished = []string{"1.1.1"} },
			"sdk/typescript/package.json: version 1.1.0 is below the published 1.1.1", true,
		},
		"below a published pre-release": {func(fx *npmFixture) { fx.fake.versions["2.0.0-beta.1"] = "sha512-20" }, "sdk/typescript/package.json: version 1.1.0 is below the published 2.0.0-beta.1", true},
		"above its own pre-release":     {func(fx *npmFixture) { fx.fake.versions["1.1.0-rc.1"] = "sha512-11" }, "@ruralz/pdk 1.1.0 is due", false},
		"after the placeholder alone":   {func(fx *npmFixture) { delete(fx.fake.versions, "1.0.0") }, "@ruralz/pdk 1.1.0 is due", false},
		"unknown to npm":                {func(fx *npmFixture) { fx.fake.unknown = true }, "npm holds no @ruralz/pdk: an owner creates the package by hand and makes the release workflow its trusted publisher (docs/engineering/04-release-versioning-and-compatibility.md, \"Release runbook\")", true},
		"unpublished as a whole":        {func(fx *npmFixture) { fx.fake.versions = nil }, "npm holds no @ruralz/pdk: ", true},
		"no X.Y.Z": {func(fx *npmFixture) {
			fx.members["package.json"] = `{"name": "@ruralz/pdk", "version": "1.1.0-rc.1"}`
			fx.pack()
		}, `@ruralz/pdk: version "1.1.0-rc.1" is not X.Y.Z`, true},
	} {
		t.Run(name, func(t *testing.T) {
			fx := newNPMFixture(t)
			c.change(fx)
			fx.opts.check = true
			findings, err := fx.run(t.Context())
			if err != nil || c.refused != (len(findings) == 1) {
				t.Fatalf("findings %q, %v", findings, err)
			}
			if got := strings.TrimPrefix(fx.stdout.String(), "releasekit: ") + strings.Join(findings, "\n"); !strings.HasPrefix(got, c.want) {
				t.Errorf("%q, want %q", got, c.want)
			}
			if len(fx.calls) != 0 {
				t.Errorf("a check ran npm: %q", fx.calls)
			}
		})
	}
}

// TestCheckNPMErrors: a document or package that cannot be read, or that does
// not match its integrity, is an error, never a decision.
func TestCheckNPMErrors(t *testing.T) {
	for name, c := range map[string]struct {
		change func(fx *npmFixture)
		want   string
	}{
		"registry down": {func(fx *npmFixture) { fx.fake.status = http.StatusServiceUnavailable }, "GET https://registry.npmjs.org/@ruralz%2fpdk: 503 Service Unavailable"},
		"no file":       {func(fx *npmFixture) { fx.fake.versions["1.1.0"] = "sha512-11" }, "npm lists @ruralz/pdk 1.1.0 but serves no file of it"},
		"other integrity": {func(fx *npmFixture) {
			fx.published(func(map[string]string) {})
			fx.fake.versions["1.1.0"] = "sha512-11"
		}, "the @ruralz/pdk 1.1.0 npm serves does not match its integrity sha512-11"},
		"no archive": {func(fx *npmFixture) {
			fx.fake.files["1.1.0"], fx.fake.versions["1.1.0"] = []byte("x"), integrity([]byte("x"))
		}, "the published @ruralz/pdk 1.1.0: "},
		"no package":      {func(fx *npmFixture) { writeFile(fx.t, fx.opts.file, "x") }, "ruralz-pdk-1.1.0.tgz: "},
		"another package": {func(fx *npmFixture) { fx.members["package.json"] = `{"name": "pdk"}`; fx.pack() }, `names the package "pdk", not @ruralz/pdk`},
		"no such file":    {func(fx *npmFixture) { fx.opts.file = filepath.Join(fx.t.TempDir(), "absent") }, "absent"},
	} {
		t.Run(name, func(t *testing.T) {
			fx := newNPMFixture(t)
			c.change(fx)
			fx.opts.check = true
			if findings, err := fx.run(t.Context()); err == nil || len(findings) != 0 || !strings.Contains(err.Error(), c.want) {
				t.Errorf("findings %q, err %v; want an error with %q", findings, err, c.want)
			}
		})
	}
	fx := newNPMFixture(t)
	fx.deps.client = &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("{"))}, nil
	})}
	if _, err := fx.run(t.Context()); err == nil || !strings.Contains(err.Error(), "npm's document of @ruralz/pdk: ") {
		t.Errorf("no JSON: err %v", err)
	}
}

// roundTrip is an http.RoundTripper of one function.
type roundTrip func(*http.Request) (*http.Response, error)

// RoundTrip implements http.RoundTripper.
func (f roundTrip) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// TestPublishNPMFailures: whatever fails, the run never publishes other bytes
// than the audited ones, and says what is left to do.
func TestPublishNPMFailures(t *testing.T) {
	all := []string{"dry run", "publish"}
	for name, c := range map[string]struct {
		change func(fx *npmFixture)
		// calls are the runs of npm, err the error's text, or finding the
		// finding's; both empty for a success.
		calls        []string
		err, finding string
		waits        int
	}{
		"no identity": {
			func(fx *npmFixture) { fx.deps.getenv = func(string) string { return "" } }, nil,
			"no workflow identity: publishing needs a GitHub Actions job with id-token: write", "", 0,
		},
		"npm would send other bytes": {
			func(fx *npmFixture) { fx.integrity = "sha512-other" }, all[:1],
			"", `npm would publish another @ruralz/pdk 1.1.0 ("sha512-other") than the audited one, sha512-`, 0,
		},
		"the dry run fails": {func(fx *npmFixture) {
			npm := fx.deps.npm
			fx.deps.npm = func(ctx context.Context, dir string, identity bool, args ...string) ([]byte, []byte, error) {
				_, _, err := npm(ctx, dir, identity, args...)
				return nil, []byte("npm error code EUSAGE\n"), errors.Join(err, errors.New("exit status 1"))
			}
		}, all[:1], "npm publish --dry-run: exit status 1\nnpm error code EUSAGE", "", 0},
		"the dry run says something else": {func(fx *npmFixture) {
			npm := fx.deps.npm
			fx.deps.npm = func(ctx context.Context, dir string, identity bool, args ...string) ([]byte, []byte, error) {
				_, _, err := npm(ctx, dir, identity, args...)
				return []byte("+ @ruralz/pdk@1.1.0"), nil, err
			}
		}, all[:1], "npm publish --dry-run --json: ", "", 0},
		"no trusted publisher": {func(fx *npmFixture) {
			fx.publish = func() (string, string, error) {
				return "", "npm error code ENEEDAUTH\n", errors.New("exit status 1")
			}
		}, all, "npm publish: exit status 1; check the trusted publisher of @ruralz/pdk (docs/engineering/04-release-versioning-and-compatibility.md, \"Release runbook\")", "", 0},
		"npm publish fails after its upload": {func(fx *npmFixture) {
			ok := fx.publish
			fx.publish = func() (string, string, error) { out, errs, _ := ok(); return out, errs, errors.New("exit status 1") }
		}, all, "", "", 0},
		"npm lists other bytes": {func(fx *npmFixture) {
			fx.publish = func() (string, string, error) { fx.fake.versions["1.1.0"] = "sha512-11"; return "", "", nil }
		}, all, "", "npm lists @ruralz/pdk 1.1.0 with the integrity sha512-11, not the audited package's sha512-", 0},
		"npm never lists it": {func(fx *npmFixture) {
			fx.publish = func() (string, string, error) { return "", "", nil }
		}, all, "npm did not list @ruralz/pdk 1.1.0 in 10m0s; run the job again", "", listPolls - 1},
		"npm is down for a while": {func(fx *npmFixture) {
			ok := fx.publish
			fx.publish = func() (string, string, error) { fx.fake.status = http.StatusBadGateway; return ok() }
		}, all, "", "", 1},
	} {
		t.Run(name, func(t *testing.T) {
			fx := newNPMFixture(t)
			wait := fx.deps.wait
			// The first wait ends an outage of npm.
			fx.deps.wait = func(ctx context.Context, d time.Duration) error {
				fx.fake.status = 0
				return wait(ctx, d)
			}
			c.change(fx)
			findings, err := fx.run(t.Context())
			switch {
			case c.err != "" && (err == nil || !strings.Contains(err.Error(), c.err)):
				t.Errorf("err %v, want %q", err, c.err)
			case c.err == "" && err != nil:
				t.Errorf("err %v", err)
			case c.finding != "" && (len(findings) != 1 || !strings.HasPrefix(findings[0], c.finding)):
				t.Errorf("findings %q, want %q", findings, c.finding)
			case c.finding == "" && len(findings) != 0:
				t.Errorf("findings %q", findings)
			}
			if !slices.Equal(fx.calls, c.calls) {
				t.Errorf("calls %q, want %q", fx.calls, c.calls)
			}
			if len(fx.waits) != c.waits {
				t.Errorf("%d waits, want %d", len(fx.waits), c.waits)
			}
			if done := strings.Contains(fx.stdout.String(), "releasekit: published @ruralz/pdk 1.1.0, sha512-"); done != (c.err == "" && c.finding == "") {
				t.Errorf("output %q", fx.stdout.String())
			}
		})
	}
}

// TestPublishNPMCommand: the subcommand checks and publishes nothing with
// -check, exits 1 on findings and needs its package.
func TestPublishNPMCommand(t *testing.T) {
	fx := newNPMFixture(t)
	publish := func(args ...string) (int, string, string) {
		var stdout, stderr bytes.Buffer
		code := run(t.Context(), append([]string{"publish-npm"}, args...), &stdout, &stderr, testEnv(nil, fx.fake.client()))
		return code, stdout.String(), stderr.String()
	}
	if code, stdout, stderr := publish("-check", "-package", fx.opts.file); code != 0 || stdout != "releasekit: @ruralz/pdk 1.1.0 is due: npm does not hold it\n" {
		t.Errorf("exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	fx.fake.unknown = true
	if code, _, stderr := publish("-check", "-package", fx.opts.file); code != 1 || !strings.Contains(stderr, "npm holds no @ruralz/pdk") || !strings.Contains(stderr, "releasekit publish-npm: 1 finding(s)") {
		t.Errorf("findings: exit %d, stderr %q", code, stderr)
	}
	if code, _, stderr := publish(); code != 2 || !strings.Contains(stderr, "releasekit publish-npm: -package is required") {
		t.Errorf("without -package: exit %d, stderr %q", code, stderr)
	}
}

// TestNPMEnviron: npm reads no setting and no token of the machine, whatever
// the case of its name, and the job's identity only where it publishes.
func TestNPMEnviron(t *testing.T) {
	machine := []string{
		"PATH=/bin", "npm_config_registry=https://example.com", "NPM_CONFIG_USERCONFIG=/home/x/.npmrc", "NPM_TOKEN=a", "NPM_ID_TOKEN=b", "node_auth_token=c",
		"ACTIONS_ID_TOKEN_REQUEST_URL=https://actions.example.com", "ACTIONS_ID_TOKEN_REQUEST_TOKEN=d", "GITHUB_ACTIONS=true",
	}
	own := []string{
		"NPM_CONFIG_USERCONFIG=" + filepath.Join("dir", "user.npmrc"), "NPM_CONFIG_GLOBALCONFIG=" + filepath.Join("dir", "global.npmrc"),
		"NPM_CONFIG_CACHE=" + filepath.Join("dir", "cache"), "NPM_CONFIG_UPDATE_NOTIFIER=false",
	}
	if got, want := npmEnviron(machine, "dir", false), append([]string{"PATH=/bin", "GITHUB_ACTIONS=true"}, own...); !slices.Equal(got, want) {
		t.Errorf("without the identity %q, want %q", got, want)
	}
	if got, want := npmEnviron(machine, "dir", true), append([]string{"PATH=/bin", machine[6], machine[7], "GITHUB_ACTIONS=true"}, own...); !slices.Equal(got, want) {
		t.Errorf("with the identity %q, want %q", got, want)
	}
}
