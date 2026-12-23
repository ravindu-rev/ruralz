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
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// The secrets of the fakes, which no output may hold.
const (
	fakeRequestToken    = "request-token"
	fakeIdentity        = "identity.jwt.signature"
	fakePublishingToken = "crates-token"
)

// fakeCratesIO answers for crates.io's index, crate files and token
// endpoint and for the identity endpoint of GitHub Actions, as the
// transport of an HTTP client, and records what it was asked, in order.
type fakeCratesIO struct {
	t *testing.T
	// index holds the published versions, one JSON line each; nil is a
	// crate crates.io does not know.
	index []string
	// files are the published crate files by version.
	files map[string][]byte
	// indexStatus, exchangeStatus and revokeStatus replace the 200 answers.
	indexStatus, exchangeStatus, revokeStatus int
	// afterIndex, when set, runs after the n-th answer of the index.
	afterIndex func(n int)
	indexReads int
	calls      []string
}

// RoundTrip implements http.RoundTripper.
func (f *fakeCratesIO) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	rec := httptest.NewRecorder()
	f.serve(rec, req)
	return rec.Result(), nil
}

func (f *fakeCratesIO) client() *http.Client { return &http.Client{Transport: f} }

func (f *fakeCratesIO) serve(w http.ResponseWriter, req *http.Request) {
	status := func(override int) bool {
		if override != 0 {
			w.WriteHeader(override)
			return true
		}
		return false
	}
	if req.URL.Host != "actions.example.com" && req.Header.Get("User-Agent") != cratesIOUserAgent {
		f.t.Errorf("%s %s names the client %q", req.Method, req.URL, req.Header.Get("User-Agent"))
	}
	switch what := req.Method + " " + req.URL.Host + req.URL.Path; what {
	case "GET index.crates.io/ru/ra/ruralz-pdk":
		f.indexReads++
		if status(f.indexStatus) {
			return
		}
		if f.index == nil {
			w.WriteHeader(http.StatusNotFound)
		} else {
			_, _ = io.WriteString(w, strings.Join(f.index, "\n")+"\n")
		}
		if f.afterIndex != nil {
			f.afterIndex(f.indexReads)
		}
	case "GET actions.example.com/token":
		f.calls = append(f.calls, "identity")
		if q := req.URL.Query(); q.Get("api-version") != "2.0" || q.Get("audience") != "crates.io" || req.Header.Get("Authorization") != "Bearer "+fakeRequestToken {
			f.t.Errorf("identity request %s with %q", req.URL, req.Header.Get("Authorization"))
		}
		writeJSON(w, http.StatusOK, map[string]string{"value": fakeIdentity})
	case "PUT crates.io/api/v1/trusted_publishing/tokens":
		f.calls = append(f.calls, "exchange")
		var body struct{ JWT string }
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil || body.JWT != fakeIdentity || req.Header.Get("Authorization") != "" {
			f.t.Errorf("exchange request %+v, %v, authorization %q", body, err, req.Header.Get("Authorization"))
		}
		if f.exchangeStatus != 0 {
			w.WriteHeader(f.exchangeStatus)
			_, _ = io.WriteString(w, `{"errors":[{"detail":"No Trusted Publishing config found"}]}`)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"token": fakePublishingToken})
	case "DELETE crates.io/api/v1/trusted_publishing/tokens":
		f.calls = append(f.calls, "revoke")
		if got := req.Header.Get("Authorization"); got != "Bearer "+fakePublishingToken {
			f.t.Errorf("revoke request authorized by %q", got)
		}
		if !status(f.revokeStatus) {
			w.WriteHeader(http.StatusNoContent)
		}
	default:
		version, ok := strings.CutPrefix(what, "GET static.crates.io/crates/ruralz-pdk/")
		version, end := strings.CutSuffix(version, "/download")
		if data, held := f.files[version]; ok && end && held {
			_, _ = w.Write(data)
			return
		}
		w.WriteHeader(http.StatusForbidden)
	}
}

// line is a version's line of the index.
func line(version, checksum string) string {
	return fmt.Sprintf(`{"name":"ruralz-pdk","vers":%q,"deps":[],"cksum":%q,"features":{},"yanked":false}`, version, checksum)
}

// crateFixture is a crate of the Rust PDK in a repository checkout, with
// the fakes that publish it.
type crateFixture struct {
	t    *testing.T
	fake *fakeCratesIO
	// members are the crate's files below prefix; data is the crate.
	members map[string]string
	prefix  string
	data    []byte
	opts    publishCrateOptions
	deps    crateDeps
	// packaged is what cargo package writes; publish what cargo publish
	// does.
	packaged []byte
	publish  func(env []string) ([]byte, error)
	waits    []time.Duration
	stdout   bytes.Buffer
}

func newCrateFixture(t *testing.T) *crateFixture {
	t.Helper()
	fx := &crateFixture{t: t, prefix: "ruralz-pdk-1.1.0/", members: map[string]string{
		crateVCSInfo: `{"git":{"sha1":"` + fixtureCommit + `"},"path_in_vcs":"sdk/rust"}`, crateLock: "lock\n", crateManifest: "manifest\n",
		crateManifestOrig: "original\n", "src/lib.rs": "#![no_std]\n",
	}}
	fx.data = crateBytes(t, fx.prefix, fx.members)
	fx.packaged = fx.data
	fx.fake = &fakeCratesIO{t: t, index: []string{line("1.0.0", "00")}, files: map[string][]byte{}}
	root := t.TempDir()
	fx.opts = publishCrateOptions{root: root, crate: filepath.Join(t.TempDir(), "ruralz-pdk-1.1.0.crate")}
	writeFile(t, fx.opts.crate, string(fx.data))
	fx.publish = func([]string) ([]byte, error) {
		fx.fake.index = append(fx.fake.index, line("1.1.0", sha256Hex(fx.data)))
		return []byte("    Uploaded ruralz-pdk v1.1.0 to registry `crates-io`\n"), nil
	}
	env := map[string]string{ //nolint:gosec // G101: made-up values.
		"ACTIONS_ID_TOKEN_REQUEST_URL":   "https://actions.example.com/token?api-version=2.0",
		"ACTIONS_ID_TOKEN_REQUEST_TOKEN": fakeRequestToken,
	}
	fx.deps = crateDeps{
		getenv: func(k string) string { return env[k] },
		client: fx.fake.client(),
		cargo: func(_ context.Context, dir string, env []string, args ...string) ([]byte, error) {
			if dir != filepath.Join(root, "sdk", "rust") || len(args) != 5 || !slices.Equal(args[1:4], []string{"--locked", "--no-verify", "--target-dir"}) {
				t.Errorf("cargo %q in %s", args, dir)
				return nil, errors.New("unexpected cargo command")
			}
			fx.fake.calls = append(fx.fake.calls, "cargo "+args[0])
			if args[0] == "package" {
				if len(env) != 0 {
					t.Errorf("cargo package runs with %q", env)
				}
				writeFile(t, filepath.Join(args[4], "package", "ruralz-pdk-1.1.0.crate"), string(fx.packaged))
				return nil, nil
			}
			if want := []string{"CARGO_REGISTRY_TOKEN=" + fakePublishingToken}; !slices.Equal(env, want) {
				t.Errorf("cargo publish runs with %q, want %q", env, want)
			}
			return fx.publish(env)
		},
		wait: func(ctx context.Context, d time.Duration) error {
			fx.waits = append(fx.waits, d)
			return ctx.Err()
		},
	}
	return fx
}

// run publishes, or checks, the fixture's crate, and checks that the
// output holds no secret.
func (fx *crateFixture) run(ctx context.Context) ([]string, error) {
	fx.t.Helper()
	findings, err := runPublishCrate(ctx, fx.opts, fx.deps, &fx.stdout)
	said := fx.stdout.String() + strings.Join(findings, "\n")
	if err != nil {
		said += err.Error()
	}
	for _, secret := range []string{fakeRequestToken, fakeIdentity, fakePublishingToken} {
		if strings.Contains(said, secret) {
			fx.t.Errorf("the output holds the secret %q:\n%s", secret, said)
		}
	}
	return findings, err
}

// published adds version 1.1.0 to crates.io with the given members changed.
func (fx *crateFixture) published(change func(members map[string]string)) {
	const version = "1.1.0"
	members := map[string]string{}
	for name, text := range fx.members {
		members[name] = text
	}
	change(members)
	data := crateBytes(fx.t, "ruralz-pdk-"+version+"/", members)
	fx.fake.files[version] = data
	fx.fake.index = append(fx.fake.index, line(version, sha256Hex(data)))
}

// TestPublishCrate: a due version is published once, in order: cargo
// proves the audited bytes before any token exists, the job's identity
// becomes a token of cargo publish alone, which is revoked, and the run
// ends when crates.io lists the audited checksum.
func TestPublishCrate(t *testing.T) {
	fx := newCrateFixture(t)
	reads := 0
	fx.publish = func([]string) ([]byte, error) {
		// The index lists the version on its third read after the upload.
		reads = fx.fake.indexReads
		fx.fake.afterIndex = func(n int) {
			if n == reads+2 {
				fx.fake.index = append(fx.fake.index, line("1.1.0", sha256Hex(fx.data)))
			}
		}
		return []byte("Uploaded with " + fakePublishingToken + "\n"), nil
	}
	findings, err := fx.run(t.Context())
	if err != nil || len(findings) > 0 {
		t.Fatalf("findings %q, %v", findings, err)
	}
	if want := []string{"cargo package", "identity", "exchange", "cargo publish", "revoke"}; !slices.Equal(fx.fake.calls, want) {
		t.Errorf("calls %q, want %q", fx.fake.calls, want)
	}
	if want := []time.Duration{indexPollWait, indexPollWait}; !slices.Equal(fx.waits, want) {
		t.Errorf("waits %v, want %v", fx.waits, want)
	}
	want := "releasekit: ruralz-pdk 1.1.0 is due: crates.io does not hold it\nUploaded with ***\nreleasekit: published ruralz-pdk 1.1.0, sha256 " + sha256Hex(fx.data) + "\n"
	if got := fx.stdout.String(); got != want {
		t.Errorf("output %q, want %q", got, want)
	}

	// Run again: the version is published, so nothing asks for a token.
	fx.fake.calls = nil
	fx.stdout.Reset()
	if findings, err := fx.run(t.Context()); err != nil || len(findings) > 0 || len(fx.fake.calls) != 0 || fx.stdout.String() != "releasekit: crates.io holds this ruralz-pdk 1.1.0 already\n" {
		t.Errorf("a rerun: findings %q, %v, calls %q, output %q", findings, err, fx.fake.calls, fx.stdout.String())
	}
}

// TestCheckCrate: what crates.io holds decides whether a version is due:
// the same content, whatever the commit, lock file and derived manifest,
// is published already; other content, a version below a published one, a
// yanked one included, and a crate crates.io does not know stop the run
// before the release tags anything. A check never asks for a token.
func TestCheckCrate(t *testing.T) {
	for name, c := range map[string]struct {
		change  func(fx *crateFixture)
		want    string
		refused bool
	}{
		"due":       {func(*crateFixture) {}, "ruralz-pdk 1.1.0 is due: crates.io does not hold it", false},
		"published": {func(fx *crateFixture) { fx.published(func(map[string]string) {}) }, "crates.io holds this ruralz-pdk 1.1.0 already", false},
		"published from another commit": {func(fx *crateFixture) {
			fx.published(func(m map[string]string) {
				delete(m, crateVCSInfo)
				m[crateLock], m[crateManifest] = "other\n", "other\n"
			})
		}, "crates.io holds ruralz-pdk 1.1.0 already, with the same content", false},
		"published with other content": {func(fx *crateFixture) {
			fx.published(func(m map[string]string) {
				m["src/lib.rs"], m["src/old.rs"] = "other\n", "old\n"
				delete(m, crateManifestOrig)
			})
		}, "crates.io holds another ruralz-pdk 1.1.0 (Cargo.toml.orig, src/lib.rs, src/old.rs): a published version never changes, so raise version in sdk/rust/Cargo.toml", true},
		"below a published version": {func(fx *crateFixture) {
			fx.fake.index = append(fx.fake.index, strings.Replace(line("1.2.0", "00"), `"yanked":false`, `"yanked":true`, 1))
		}, "sdk/rust/Cargo.toml: version 1.1.0 is below the published 1.2.0: a PDK's version only rises", true},
		"below a published pre-release": {func(fx *crateFixture) { fx.fake.index = append(fx.fake.index, line("2.0.0-beta.1+x", "00")) }, "sdk/rust/Cargo.toml: version 1.1.0 is below the published 2.0.0-beta.1+x", true},
		"above its own pre-release":     {func(fx *crateFixture) { fx.fake.index = append(fx.fake.index, line("1.1.0-rc.1", "00")) }, "ruralz-pdk 1.1.0 is due", false},
		"beside older lines": {func(fx *crateFixture) {
			fx.fake.index = append(fx.fake.index, line("0.9.0", "00"), line("1.0.10", "00"))
		}, "ruralz-pdk 1.1.0 is due", false},
		"unknown to crates.io": {func(fx *crateFixture) { fx.fake.index = nil }, "crates.io holds no ruralz-pdk: an owner publishes its first version by hand and makes the release workflow its trusted publisher (docs/engineering/04-release-versioning-and-compatibility.md, \"Release runbook\")", true},
	} {
		t.Run(name, func(t *testing.T) {
			fx := newCrateFixture(t)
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

// TestCheckCrateErrors: an index or crate file that cannot be read, or
// that does not match its checksum, is an error, never a decision.
func TestCheckCrateErrors(t *testing.T) {
	for name, c := range map[string]struct {
		change func(fx *crateFixture)
		want   string
	}{
		"index down":    {func(fx *crateFixture) { fx.fake.indexStatus = http.StatusServiceUnavailable }, "GET https://index.crates.io/ru/ra/ruralz-pdk: 503 Service Unavailable"},
		"no JSON":       {func(fx *crateFixture) { fx.fake.index = []string{"{"} }, "the crates.io index of ruralz-pdk"},
		"no crate file": {func(fx *crateFixture) { fx.fake.index = append(fx.fake.index, line("1.1.0", "00")) }, "403 Forbidden"},
		"other checksum": {func(fx *crateFixture) {
			fx.published(func(map[string]string) {})
			fx.fake.index[1] = line("1.1.0", "00")
		}, "the ruralz-pdk 1.1.0 crates.io serves does not match its index checksum 00"},
		"no crate": {func(fx *crateFixture) { writeFile(fx.t, fx.opts.crate, "x") }, fmt.Sprintf("%s: ", "ruralz-pdk-1.1.0.crate")},
		"another crate": {func(fx *crateFixture) {
			writeFile(fx.t, fx.opts.crate, string(crateBytes(fx.t, "other-1.1.0/", fx.members)))
		}, "is no file below ruralz-pdk-<version>/"},
		"no file": {func(fx *crateFixture) { fx.opts.crate = filepath.Join(fx.t.TempDir(), "absent") }, "absent"},
	} {
		t.Run(name, func(t *testing.T) {
			fx := newCrateFixture(t)
			c.change(fx)
			fx.opts.check = true
			if findings, err := fx.run(t.Context()); err == nil || len(findings) != 0 || !strings.Contains(err.Error(), c.want) {
				t.Errorf("findings %q, err %v; want an error with %q", findings, err, c.want)
			}
		})
	}
	fx := newCrateFixture(t)
	fx.prefix = "ruralz-pdk-1.1.0-rc.1/"
	writeFile(t, fx.opts.crate, string(crateBytes(t, fx.prefix, fx.members)))
	if findings, err := fx.run(t.Context()); err != nil || len(findings) != 1 || !strings.Contains(findings[0], `version "1.1.0-rc.1" is not X.Y.Z`) {
		t.Errorf("a pre-release: findings %q, %v", findings, err)
	}
}

// TestPublishCrateFailures: whatever fails, the run never publishes other
// bytes than the audited ones, revokes a token it took, and says what is
// left to do.
func TestPublishCrateFailures(t *testing.T) {
	all := []string{"cargo package", "identity", "exchange", "cargo publish", "revoke"}
	for name, c := range map[string]struct {
		change func(fx *crateFixture)
		// calls are the calls made, err the error's text, or finding the
		// finding's; both empty for a success.
		calls        []string
		err, finding string
		waits        int
	}{
		"cargo packages other bytes": {
			func(fx *crateFixture) { fx.packaged = []byte("other") }, all[:1],
			"", "cargo packages sdk/rust as another crate than the audited ", 0,
		},
		"no identity": {
			func(fx *crateFixture) { fx.deps.getenv = func(string) string { return "" } }, all[:1],
			"no workflow identity: publishing needs a GitHub Actions job with id-token: write", "", 0,
		},
		"no trusted publisher": {
			func(fx *crateFixture) { fx.fake.exchangeStatus = http.StatusBadRequest }, all[:3],
			"exchanging the workflow identity: crates.io answered 400 Bad Request: No Trusted Publishing config found; check the trusted publisher of ruralz-pdk (docs/engineering/04-release-versioning-and-compatibility.md, \"Release runbook\")", "", 0,
		},
		"cargo publish fails": {func(fx *crateFixture) {
			fx.publish = func([]string) ([]byte, error) { return []byte("error: 403\n"), errors.New("exit status 101") }
		}, all, "cargo publish: exit status 101", "", 0},
		"cargo publish fails after its upload": {func(fx *crateFixture) {
			ok := fx.publish
			fx.publish = func(env []string) ([]byte, error) { out, _ := ok(env); return out, errors.New("exit status 101") }
		}, all, "", "", 0},
		"revoking fails": {func(fx *crateFixture) { fx.fake.revokeStatus = http.StatusInternalServerError }, all, "", "", 0},
		"crates.io lists other bytes": {func(fx *crateFixture) {
			fx.publish = func([]string) ([]byte, error) {
				fx.fake.index = append(fx.fake.index, line("1.1.0", "00"))
				return nil, nil
			}
		}, all, "", "crates.io lists ruralz-pdk 1.1.0 with the checksum 00, not the audited crate's ", 0},
		"crates.io never lists it": {func(fx *crateFixture) {
			fx.publish = func([]string) ([]byte, error) { return nil, nil }
		}, all, "crates.io did not list ruralz-pdk 1.1.0 in 10m0s; run the job again", "", indexPolls - 1},
		"the index is down for a while": {func(fx *crateFixture) {
			ok := fx.publish
			fx.publish = func(env []string) ([]byte, error) {
				fx.fake.indexStatus = http.StatusBadGateway
				return ok(env)
			}
		}, all, "", "", 1},
	} {
		t.Run(name, func(t *testing.T) {
			fx := newCrateFixture(t)
			wait := fx.deps.wait
			// The first wait ends an outage of the index.
			fx.deps.wait = func(ctx context.Context, d time.Duration) error {
				fx.fake.indexStatus = 0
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
			if !slices.Equal(fx.fake.calls, c.calls) {
				t.Errorf("calls %q, want %q", fx.fake.calls, c.calls)
			}
			if len(fx.waits) != c.waits {
				t.Errorf("%d waits, want %d", len(fx.waits), c.waits)
			}
			if done := strings.Contains(fx.stdout.String(), "releasekit: published ruralz-pdk 1.1.0, sha256 "); done != (c.err == "" && c.finding == "") {
				t.Errorf("output %q", fx.stdout.String())
			}
		})
	}
}

// TestPublishCrateCanceled: a run canceled while cargo publishes still
// revokes the token.
func TestPublishCrateCanceled(t *testing.T) {
	fx := newCrateFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fx.publish = func([]string) ([]byte, error) {
		cancel()
		return nil, context.Canceled
	}
	if _, err := fx.run(ctx); err == nil {
		t.Error("a canceled run succeeds")
	}
	if n := len(fx.fake.calls); n == 0 || fx.fake.calls[n-1] != "revoke" {
		t.Errorf("calls %q: the token was not revoked", fx.fake.calls)
	}
}

// TestPublishCrateCommand: the subcommand checks and publishes nothing
// with -check, exits 1 on findings and needs its crate.
func TestPublishCrateCommand(t *testing.T) {
	fx := newCrateFixture(t)
	publish := func(args ...string) (int, string, string) {
		var stdout, stderr bytes.Buffer
		code := run(t.Context(), append([]string{"publish-crate", "-C", fx.opts.root}, args...), &stdout, &stderr, testEnv(nil, fx.fake.client()))
		return code, stdout.String(), stderr.String()
	}
	if code, stdout, stderr := publish("-check", "-crate", fx.opts.crate); code != 0 || stdout != "releasekit: ruralz-pdk 1.1.0 is due: crates.io does not hold it\n" {
		t.Errorf("exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	fx.fake.index = nil
	if code, _, stderr := publish("-check", "-crate", fx.opts.crate); code != 1 || !strings.Contains(stderr, "crates.io holds no ruralz-pdk") || !strings.Contains(stderr, "releasekit publish-crate: 1 finding(s)") {
		t.Errorf("findings: exit %d, stderr %q", code, stderr)
	}
	if code, _, stderr := publish(); code != 2 || !strings.Contains(stderr, "releasekit publish-crate: -crate is required") {
		t.Errorf("without -crate: exit %d, stderr %q", code, stderr)
	}
}

// TestWaitFor ends with its context, or with its time.
func TestWaitFor(t *testing.T) {
	if err := waitFor(t.Context(), time.Nanosecond); err != nil {
		t.Error(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := waitFor(ctx, time.Hour); !errors.Is(err, context.Canceled) {
		t.Errorf("err %v, want context.Canceled", err)
	}
}
