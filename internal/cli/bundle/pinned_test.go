// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package bundle

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/cli/restclient/resttest"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/loader"
	"github.com/ravindu-rev/ruralz/internal/config/pinned"
	"github.com/ravindu-rev/ruralz/internal/config/pipeline"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/control/sourcetree"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor/descriptortest"
	"github.com/ravindu-rev/ruralz/internal/signing"
	"github.com/ravindu-rev/ruralz/internal/signing/signingtest"
	"github.com/ravindu-rev/ruralz/internal/testkit/ociregistry"
	"github.com/ravindu-rev/ruralz/internal/testkit/pluginartifact"
)

// Tests of content pinned by digest in the bundle commands
// (docs/architecture/02-configuration-model.md "Content pinned by digest").

// The contents of the pinned files of the test Bundles. A descriptor set is
// binary, so a push sends it in base64, and a trusted document is named by
// its SHA-256.
var cartPB = descriptortest.Named("cart")

const trustedJSON = `{"96b7aa2709236287ebc62615f62cc1c8bc6f7a5c76efe325d2c935a604f35f2a":"{ shop }"}`

// pinOf returns the pin of the file at path that holds content.
func pinOf(path, content string) string {
	return `{file: "` + path + `", digest: "` + revision.Sum([]byte(content)).String() + `"}`
}

// grpcDoc returns the grpc Upstream name, whose descriptors pin pins on line
// 9.
func grpcDoc(name, pin string) string {
	return `apiVersion: ruralz/v1alpha1
kind: Upstream
metadata:
  name: ` + name + `
spec:
  protocol: grpc
  endpoints: [{address: "` + name + `.internal:9090"}]
  grpc:
    descriptors: ` + pin + "\n"
}

// trustedDoc returns the validation.graphql Policy name, whose trusted
// documents pin pins.
func trustedDoc(name, pin string) string {
	return policyDoc(name, "validation.graphql", "  config:\n    trustedDocuments: "+pin+"\n")
}

// repin returns the document of an overlay that sets the pin of the grpc
// Upstream cart.
func repin(pin string) string {
	return "apiVersion: ruralz/v1alpha1\nkind: Upstream\nmetadata: {name: cart}\nspec: {grpc: {descriptors: " + pin + "}}\n"
}

// pinningBundle is simpleBundle with an Upstream and a Policy that pin a file
// each, the JSON one ignored by discovery.
func pinningBundle() map[string]string {
	files := simpleBundle()
	files["pins.yaml"] = docs(grpcDoc("cart", pinOf("pb/cart.pb", cartPB)), trustedDoc("trusted", pinOf("graphql/docs.json", trustedJSON)))
	files[loader.IgnoreFile] = "graphql/\n"
	files["pb/cart.pb"], files["graphql/docs.json"] = cartPB, trustedJSON
	return files
}

// TestPinnedFilesOfSources covers where a command finds the files that its
// source pins: under the root of a directory and beside a one-file Bundle,
// whose render writes none; standard input has none. What is not there or
// changed fails the Bundle at the pin's field, for every command that runs it.
func TestPinnedFilesOfSources(t *testing.T) {
	dir := writeBundle(t, pinningBundle())
	envs := envFile(t)
	rendered := run(t, "bundle", "render", dir, "--env", "prod", "--environments", envs)
	rendered.want(t, "render", command.ExitOK, rendered.stdout, "")
	alone := writeFile(t, "all.yaml", rendered.stdout)
	beside := writeFile(t, "all.yaml", rendered.stdout)
	writeFiles(t, filepath.Dir(beside), map[string]string{"pb/cart.pb": cartPB, "graphql/docs.json": trustedJSON})
	missing, changed := pinningBundle(), pinningBundle()
	delete(missing, "pb/cart.pb")
	changed["pb/cart.pb"] = "another cart"
	const cartAt = " Upstream/cart spec.grpc.descriptors: "
	for _, tc := range []struct {
		name, arg, stdin string
		want             []string
	}{
		{name: "a directory", arg: dir},
		{name: "a one-file Bundle with its files beside it", arg: beside},
		{name: "a one-file Bundle alone", arg: alone, want: []string{
			" error RZ-CFG-063 Policy/trusted spec.config.trustedDocuments: file \"graphql/docs.json\" is not beside all.yaml",
			" error RZ-CFG-063" + cartAt + "file \"pb/cart.pb\" is not beside all.yaml",
		}},
		{name: "standard input", arg: "-", stdin: rendered.stdout, want: []string{
			" error RZ-CFG-063 Policy/trusted spec.config.trustedDocuments: file \"graphql/docs.json\" cannot be read: the Bundle came from standard input (pin the content as an image instead)",
			" error RZ-CFG-063" + cartAt + "file \"pb/cart.pb\" cannot be read: the Bundle came from standard input (pin the content as an image instead)",
		}},
		{name: "a file that is not there", arg: writeBundle(t, missing), want: []string{
			"pins.yaml:9:18 error RZ-CFG-063" + cartAt + "file \"pb/cart.pb\" is not in the Bundle",
		}},
		{name: "a file that changed", arg: writeBundle(t, changed), want: []string{
			"pins.yaml:9:18 error RZ-CFG-027" + cartAt + "file \"pb/cart.pb\" has the digest " + revision.Sum([]byte("another cart")).String() + ", not " + revision.Sum([]byte(cartPB)).String(),
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, args := range [][]string{{"validate", tc.arg}, {"build", "--offline", tc.arg}, {"render", tc.arg}, {"diff", tc.arg, dir}} {
				r := execute(t, withStdin(testOptions(), tc.stdin), nil, append([]string{"bundle"}, args...)...)
				got := r.stderr
				if args[0] == "validate" {
					got = r.stdout
				}
				if ok := r.code == command.ExitOK || (args[0] == "diff" && r.code == command.ExitNegative); ok != (tc.want == nil) {
					t.Errorf("%s = exit %d, %q", args[0], r.code, got)
				}
				if n := strings.Count(got, " error "); n != len(tc.want) {
					t.Errorf("%s printed %d errors, want %d:\n%s", args[0], n, len(tc.want), got)
				}
				if missing := containsAll(got, tc.want...); len(missing) > 0 {
					t.Errorf("%s printed\n%s\nwhich lacks %q", args[0], got, missing)
				}
			}
		})
	}
}

// paths returns the paths of files.
func paths(files []sourcetree.File) (out []string) {
	for _, f := range files {
		out = append(out, f.Path)
	}
	return out
}

// contents returns the content of files by path.
func contents(files []sourcetree.File) map[string]string {
	out := map[string]string{}
	for _, f := range files {
		out[f.Path] = string(f.Data)
	}
	return out
}

// TestPushControlPinnedFiles sends every file that the Bundle pins, whichever
// overlay pins it, so that the files are the same for each Environment they
// are pushed to; a file at a path that a variable is part of goes with the
// Environment that sets it, and one that only another overlay pins may be
// missing. lastPush renders what was sent as Ruralz Control does.
func TestPushControlPinnedFiles(t *testing.T) {
	prodPB, stagingPB := descriptortest.Named("prod"), descriptortest.Named("staging")
	files := pinningBundle()
	files["overlays/prod/cart.yaml"] = repin(pinOf("pb/prod.pb", prodPB))
	files["overlays/staging/cart.yaml"] = repin(pinOf("pb/staging.pb", stagingPB))
	files["overlays/qa/cart.yaml"] = repin(pinOf("pb/qa.pb", "never written"))
	files["pb/prod.pb"], files["pb/staging.pb"] = prodPB, stagingPB
	files["pb/unpinned.pb"] = "left out"
	envs := writeFile(t, "environments.yaml", docs(environmentDoc("prod", "\n  overlay: prod"), environmentDoc("staging", "\n  overlay: staging")))
	push := func(t *testing.T, arg, env, envs, warned string) sent {
		t.Helper()
		c := control(t, map[string]http.HandlerFunc{"POST /api/v1/revisions": pushed("")})
		r := run(t, append([]string{"bundle", "push", arg, "--env", env, "--environments", envs}, c.Args()...)...)
		r.want(t, "push for "+env, command.ExitOK, r.stdout, warned)
		got := lastPush(t, c, envs)
		if want := build(t, arg, envs, env).Digest.String(); got.Digest != want {
			t.Errorf("the push for %s names %s, want %s", env, got.Digest, want)
		}
		return got
	}
	dir := writeBundle(t, files)
	const missing = "overlays/qa/cart.yaml:4:28 warning RZ-CFG-063 Upstream/cart spec.grpc.descriptors: file \"pb/qa.pb\" is not in the Bundle\n"
	prod, staging := push(t, dir, "prod", envs, missing), push(t, dir, "staging", envs, missing)
	want := []string{
		".ruralzignore", "graphql/docs.json", "overlays/prod/cart.yaml", "overlays/qa/cart.yaml", "overlays/staging/cart.yaml",
		"pb/cart.pb", "pb/prod.pb", "pb/staging.pb", "pins.yaml", "routes/orders.yaml", "ruralz.yaml", "upstreams.yaml",
	}
	if got := paths(prod.Files); !slices.Equal(got, want) {
		t.Errorf("sent %q, want %q", got, want)
	}
	if !maps.Equal(contents(prod.Files), contents(staging.Files)) {
		t.Errorf("the files sent for prod and staging differ: %q and %q", paths(prod.Files), paths(staging.Files))
	}
	for path, data := range contents(prod.Files) {
		if data != files[path] {
			t.Errorf("sent %s as %q, want %q", path, data, files[path])
		}
	}

	t.Run("a path that a variable is part of", func(t *testing.T) {
		files := simpleBundle()
		files["pins.yaml"] = grpcDoc("cart", pinOf("pb/${TIMEOUT}.pb", cartPB))
		files["pb/3s.pb"], files["pb/4s.pb"] = cartPB, cartPB
		dir, envs := writeBundle(t, files), envFile(t)
		for env, file := range map[string]string{"prod": "pb/4s.pb", "staging": "pb/3s.pb"} {
			if got, want := paths(push(t, dir, env, envs, "").Files), []string{file, "pins.yaml", "routes/orders.yaml", "ruralz.yaml", "upstreams.yaml"}; !slices.Equal(got, want) {
				t.Errorf("sent %q for %s, want %q", got, env, want)
			}
		}
	})
}

// repinDocs returns the document of an overlay that sets the trusted documents
// of the Policy name.
func repinDocs(name, pin string) string {
	return "apiVersion: ruralz/v1alpha1\nkind: Policy\nmetadata: {name: " + name + "}\nspec: {config: {trustedDocuments: " + pin + "}}\n"
}

// TestPushControlSendsOnlyPinnedContent covers the files below the root that
// a document names and that nothing of the push checked: whoever writes the
// overlay of another Environment may name any of them, so a file is sent only
// when it hashes to a pin that names it, and the push warns at each pin that
// its file does not meet. No output says what such a file hashes to: with
// that digest in the pin, the next push would send it. The secrets of the
// test all hold the word canary.
func TestPushControlSendsOnlyPinnedContent(t *testing.T) {
	prodPB, sharedPB := descriptortest.Named("prod"), descriptortest.Named("shared")
	const lfs = "version https://git-lfs.github.com/spec/v1\noid sha256:0\nsize 1\n"
	secrets := map[string]string{".env": "TOKEN=canary\n", ".git/config": "[remote \"origin\"]\n\turl = https://canary@git.example\n", "tls/key.pem": "canary"}
	digest := func(content string) string { return revision.Sum([]byte(content)).String() }
	const at = " Upstream/cart spec.grpc.descriptors: file "
	const hint = " (ruralz bundle validate with an Environment that uses this pin reports it in full)\n"
	withPin := func(pin string) map[string]string {
		files := simpleBundle()
		files["pins.yaml"] = grpcDoc("cart", pin)
		return files
	}
	for _, tc := range []struct {
		name  string
		files map[string]string
		// envs are the environments file's documents, empty for envFile's.
		envs string
		// want are the pinned files sent for prod, and warned what the push
		// prints on standard error.
		want   []string
		warned string
	}{
		{
			name: "an overlay of another Environment that pins unrelated files",
			files: map[string]string{
				"overlays/staging/cart.yaml": repin(pinOf(".env", "a guess")),
				"overlays/staging/docs.yaml": repinDocs("trusted", pinOf(".git/config", "a guess")),
				"overlays/qa/cart.yaml":      repin(`{file: tls/key.pem, digest: "sha256:` + strings.Repeat("0", 64) + `"}`),
			},
			want: []string{"graphql/docs.json", "pb/cart.pb"},
			warned: "overlays/qa/cart.yaml:4:28 warning RZ-CFG-027" + at + "\"tls/key.pem\" does not hash to its pin, so it is not sent" + hint +
				"overlays/staging/cart.yaml:4:28 warning RZ-CFG-027" + at + "\".env\" does not hash to its pin, so it is not sent" + hint +
				"overlays/staging/docs.yaml:4:35 warning RZ-CFG-027 Policy/trusted spec.config.trustedDocuments: file \".git/config\" does not hash to its pin, so it is not sent" + hint,
		},
		{
			name:   "a Git LFS pointer",
			files:  map[string]string{"overlays/staging/cart.yaml": repin(pinOf("pb/large.pb", "\x0a large")), "pb/large.pb": lfs},
			want:   []string{"graphql/docs.json", "pb/cart.pb"},
			warned: "overlays/staging/cart.yaml:4:28 warning RZ-CFG-027" + at + "\"pb/large.pb\" is a Git LFS pointer, not the content of its pin, so it is not sent (fetch the content with git lfs pull, or commit the file without LFS)\n",
		},
		{
			name: "one path pinned right and wrong",
			files: map[string]string{
				"overlays/qa/cart.yaml": repin(pinOf("pb/shared.pb", sharedPB)), "overlays/staging/cart.yaml": repin(pinOf("pb/shared.pb", "a guess")), "pb/shared.pb": sharedPB,
			},
			want:   []string{"graphql/docs.json", "pb/cart.pb", "pb/shared.pb"},
			warned: "overlays/staging/cart.yaml:4:28 warning RZ-CFG-027" + at + "\"pb/shared.pb\" does not hash to its pin" + hint,
		},
		{
			name: "a base pin that the overlay replaces",
			files: map[string]string{
				"pins.yaml": grpcDoc("cart", pinOf(".env", "a guess")), "graphql/docs.json": "", "overlays/prod/cart.yaml": repin(pinOf("pb/prod.pb", prodPB)), "pb/prod.pb": prodPB,
			},
			want:   []string{"pb/prod.pb"},
			warned: "pins.yaml:9:18 warning RZ-CFG-027" + at + "\".env\" does not hash to its pin, so it is not sent" + hint,
		},
		{
			// Only the render of the push knows what they name: what it
			// verified is sent, and what no render of it read is not.
			name: "a path and a digest that variables are part of",
			files: func() map[string]string {
				files := withPin(`{file: "pb/${TIER}.pb", digest: "${CART_DIGEST}"}`)
				files["more.yaml"] = grpcDoc("stock", `{file: pb/cart.pb, digest: "${STOCK_DIGEST}"}`)
				files["overlays/staging/cart.yaml"] = repin(`{file: "${SECRET:-.env}", digest: "` + digest("a guess") + `"}`)
				files["overlays/qa/cart.yaml"] = repin(`{file: .env, digest: "${ANY}"}`)
				files["overlays/uat/cart.yaml"] = repin(pinOf("pb/prod.pb", "a guess"))
				files["pb/prod.pb"] = prodPB
				return files
			}(),
			envs: environmentDoc("prod", "\n  variables:\n    TIER: prod\n    CART_DIGEST: \""+digest(prodPB)+"\"\n    STOCK_DIGEST: \""+digest(cartPB)+"\""),
			want: []string{"pb/cart.pb", "pb/prod.pb"},
			// The file is sent all the same: the render verified it.
			warned: "overlays/uat/cart.yaml:4:28 warning RZ-CFG-027" + at + "\"pb/prod.pb\" does not hash to its pin" + hint,
		},
		{
			name:   "a pin of a file of the Bundle itself",
			files:  map[string]string{"overlays/staging/cart.yaml": repin(pinOf("pins.yaml", "a guess"))},
			want:   []string{"graphql/docs.json", "pb/cart.pb"},
			warned: "overlays/staging/cart.yaml:4:28 warning RZ-CFG-027" + at + "\"pins.yaml\" does not hash to its pin" + hint,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := pinningBundle()
			maps.Copy(files, secrets)
			maps.Copy(files, tc.files)
			envs := envFile(t)
			if tc.envs != "" {
				envs = writeFile(t, "environments.yaml", tc.envs)
			}
			dir := writeBundle(t, files)
			for _, output := range []string{"text", "json"} {
				c := control(t, map[string]http.HandlerFunc{"POST /api/v1/revisions": pushed("")})
				r := run(t, append([]string{"bundle", "push", dir, "--env", "prod", "--environments", envs, "--output", output}, c.Args()...)...)
				r.want(t, tc.name, command.ExitOK, r.stdout, tc.warned)
				got := lastPush(t, c, envs)
				own := func(path string) bool { return path == loader.IgnoreFile || strings.HasSuffix(path, ".yaml") }
				if sent := slices.DeleteFunc(paths(got.Files), own); !slices.Equal(sent, tc.want) {
					t.Errorf("sent the pinned files %q, want %q", sent, tc.want)
				}
				held := contents(got.Files)
				for path, data := range held {
					if data != files[path] || strings.Contains(data, "canary") {
						t.Errorf("sent %s as %q", path, data)
					}
				}
				for path, data := range files {
					if _, ok := held[path]; !ok && strings.Contains(r.stdout+r.stderr, revision.Sum([]byte(data)).Hex()) {
						t.Errorf("--output %s gives away what %s hashes to:\n%s%s", output, path, r.stdout, r.stderr)
					}
				}
				if n := strings.Count(tc.warned, "\n"); output == "json" && strings.Count(r.stdout, `"RZ-CFG-027"`) != n {
					t.Errorf("the JSON output lacks one of %d warnings:\n%s", n, r.stdout)
				}
			}
		})
	}
}

// TestPushControlWarningsInJSON: --output json holds the warnings of the push
// itself before those of Ruralz Control, whether it records the push or finds
// the Bundle invalid.
func TestPushControlWarningsInJSON(t *testing.T) {
	files := pinningBundle()
	files["overlays/staging/cart.yaml"] = repin(pinOf(".env", "a guess"))
	files[".env"] = "TOKEN=<a & b>"
	dir, envs := writeBundle(t, files), envFile(t)
	for _, tc := range []struct {
		name    string
		answer  http.HandlerFunc
		code    int
		codes   []string
		printed string
	}{
		{"recorded", pushed(findings(t, diag.SeverityWarning)), command.ExitOK, []string{"RZ-CFG-027", "RZ-CFG-051"}, "warning RZ-CFG-051"},
		{"recorded without a finding", pushed(""), command.ExitOK, []string{"RZ-CFG-027"}, ""},
		{"recorded with an answer that is no list", pushed(`{"no":"list"}`), command.ExitOK, []string{"RZ-CFG-027"}, "warning: the diagnostics of the answer: "},
		{
			"invalid", resttest.ProblemWith(http.StatusUnprocessableEntity, "RZ-CFG-051", "the Bundle does not validate", `"diagnostics":`+findings(t, diag.SeverityError)),
			command.ExitNegative,
			[]string{"RZ-CFG-027", "RZ-CFG-051"},
			"error RZ-CFG-051",
		},
	} {
		c := control(t, map[string]http.HandlerFunc{"POST /api/v1/revisions": tc.answer})
		r := run(t, append([]string{"bundle", "push", dir, "--env", "prod", "--environments", envs, "--output", "json"}, c.Args()...)...)
		r.wantCode(t, tc.name, tc.code)
		var out struct{ Diagnostics diag.List }
		if err := json.Unmarshal([]byte(r.stdout), &out); err != nil {
			t.Fatalf("%s: %v\n%s", tc.name, err, r.stdout)
		}
		var codes []string
		for _, d := range out.Diagnostics {
			codes = append(codes, d.Code)
		}
		if !slices.Equal(codes, tc.codes) || out.Diagnostics[0].Severity != diag.SeverityWarning || out.Diagnostics[0].File != "overlays/staging/cart.yaml" {
			t.Errorf("%s: the diagnostics\n%s\nwant %q", tc.name, r.stdout, tc.codes)
		}
		first, rest, _ := strings.Cut(r.stderr, "\n")
		if !strings.HasPrefix(first, "overlays/staging/cart.yaml:4:28 warning RZ-CFG-027 ") || !strings.Contains(rest, tc.printed) {
			t.Errorf("%s: standard error %q", tc.name, r.stderr)
		}
	}
}

// TestPushControlOneFilePins sends a one-file Bundle with the files beside it
// that it pins: as a directory in which none of them is configuration,
// whatever its name says.
func TestPushControlOneFilePins(t *testing.T) {
	plain := writeFile(t, "environments.yaml", environmentDoc("prod", " {}"))
	bundle := docs(gatewayDoc, grpcDoc("cart", pinOf("pb/cart.pb", cartPB)), trustedDoc("one", pinOf("graphql/docs.json", trustedJSON)),
		trustedDoc("two", pinOf("overlays/prod/docs.yaml", trustedJSON)))
	beside := map[string]string{"pb/cart.pb": cartPB, "graphql/docs.json": trustedJSON, "overlays/prod/docs.yaml": trustedJSON, "pb/unpinned.pb": "left out"}

	arg := writeFile(t, "all.yaml", bundle)
	writeFiles(t, filepath.Dir(arg), beside)
	c := control(t, map[string]http.HandlerFunc{"POST /api/v1/revisions": pushed("")})
	args := func(arg string) []string {
		return append([]string{"bundle", "push", arg, "--env", "prod", "--environments", plain}, c.Args()...)
	}
	run(t, args(arg)...).wantCode(t, "push", command.ExitOK)
	got := lastPush(t, c, plain)
	want := map[string]string{
		"ruralz.yaml": bundle, ".ruralzignore": "/*\n!/ruralz.yaml\n",
		"pb/cart.pb": cartPB, "graphql/docs.json": trustedJSON, "overlays/prod/docs.yaml": trustedJSON,
	}
	if !maps.Equal(contents(got.Files), want) {
		t.Errorf("sent %q, want %q", contents(got.Files), want)
	}

	for _, name := range []string{"ruralz.yaml", ".ruralzignore", "ruralz.yaml/cart.pb"} {
		arg := writeFile(t, "all.yaml", docs(gatewayDoc, grpcDoc("cart", pinOf(name, cartPB))))
		writeFiles(t, filepath.Dir(arg), map[string]string{name: cartPB})
		c = control(t, nil)
		r := run(t, args(arg)...)
		if r.code != command.ExitNoResult || r.stderr != "ruralz bundle push: cannot send "+arg+": a one-file Bundle is sent as the ruralz.yaml of a directory, beside a .ruralzignore: it cannot pin \""+name+"\"\n" {
			t.Errorf("a pin of %s: push = exit %d, %q", name, r.code, r.stderr)
		}
		if lines := c.Lines(); slices.Contains(lines, "POST /api/v1/revisions") {
			t.Errorf("a pin of %s was sent", name)
		}
	}
}

// TestPushControlPinnedInvalid sends nothing when a pinned file of the
// Environment is missing, changed or has no place it could lie in, and exits
// 1.
func TestPushControlPinnedInvalid(t *testing.T) {
	missing, changed, twice := pinningBundle(), pinningBundle(), pinningBundle()
	delete(missing, "pb/cart.pb")
	changed["pb/cart.pb"] = "another cart"
	twice["more.yaml"] = grpcDoc("copy", pinOf("pb/cart.pb", "a guess"))
	oneFile := docs(gatewayDoc, grpcDoc("cart", pinOf("pb/cart.pb", cartPB)))
	beside := writeFile(t, "all.yaml", oneFile)
	writeFiles(t, filepath.Dir(beside), map[string]string{"pb/cart.pb": "canary"})
	envs := envFile(t)
	for _, tc := range []struct{ name, arg, want string }{
		{"missing", writeBundle(t, missing), "pins.yaml:9:18 error RZ-CFG-063 Upstream/cart spec.grpc.descriptors: file \"pb/cart.pb\" is not in the Bundle"},
		{"changed", writeBundle(t, changed), "pins.yaml:9:18 error RZ-CFG-027 Upstream/cart spec.grpc.descriptors: file \"pb/cart.pb\" has the digest "},
		{"one path pinned right and wrong", writeBundle(t, twice), "more.yaml:9:18 error RZ-CFG-027 Upstream/copy spec.grpc.descriptors: file \"pb/cart.pb\" has the digest "},
		{"changed beside a one-file Bundle", beside, "all.yaml:19:18 error RZ-CFG-027 Upstream/cart spec.grpc.descriptors: file \"pb/cart.pb\" has the digest "},
		{"beside no one-file Bundle", writeFile(t, "all.yaml", oneFile), "all.yaml:19:18 error RZ-CFG-063 Upstream/cart spec.grpc.descriptors: file \"pb/cart.pb\" is not beside all.yaml"},
		{"standard input", "-", "-:19:18 error RZ-CFG-063 Upstream/cart spec.grpc.descriptors: file \"pb/cart.pb\" cannot be read: the Bundle came from standard input"},
	} {
		c := control(t, nil)
		r := execute(t, withStdin(testOptions(), oneFile), nil, append([]string{"bundle", "push", tc.arg, "--env", "prod", "--environments", envs}, c.Args()...)...)
		if r.code != command.ExitNegative || !strings.HasPrefix(r.stderr, tc.want) || strings.Count(r.stderr, "\n") != 1 {
			t.Errorf("%s: push = exit %d, %q, want 1 and %q", tc.name, r.code, r.stderr, tc.want)
		}
		if lines := c.Lines(); len(lines) != 0 {
			t.Errorf("%s: requests %q, want none", tc.name, lines)
		}
	}
}

// TestPushControlPinnedLimit covers the source limit of a push, which holds
// the files that any overlay pins: Ruralz Control receives them all. The file
// that passes it is a finding at a pin that names it. One that meets no pin
// is not sent and takes nothing of the limit.
func TestPushControlPinnedLimit(t *testing.T) {
	big := descriptortest.Named(strings.Repeat("x", 3000))
	envs := envFile(t)
	overlays := simpleBundle()
	overlays["overlays/qa/cart.yaml"] = grpcDoc("cart", pinOf("pb/a.pb", big))
	overlays["overlays/uat/cart.yaml"] = grpcDoc("cart", pinOf("pb/b.pb", big))
	overlays["pb/a.pb"], overlays["pb/b.pb"] = big, big
	variable := maps.Clone(overlays)
	delete(variable, "overlays/uat/cart.yaml")
	variable["pins.yaml"] = grpcDoc("late", pinOf("pb/${TIMEOUT}.pb", big))
	variable["pb/4s.pb"] = big
	for _, tc := range []struct {
		name, want string
		files      map[string]string
	}{
		{"two overlays", "overlays/uat/cart.yaml:9:18 error RZ-CFG-001 Upstream/cart spec.grpc.descriptors: file \"pb/b.pb\" takes the source text past the limit of 6000 bytes: a push sends the files that every overlay pins\n", overlays},
		{"a variable", "pins.yaml:9:18 error RZ-CFG-001 Upstream/late spec.grpc.descriptors: file \"pb/4s.pb\" takes the source text past the limit of 6000 bytes\n", variable},
	} {
		dir := writeBundle(t, tc.files)
		o := testOptions()
		o.pipelineFunc = func(Options) (*pipeline.Pipeline, error) {
			return newPipelineWithLimits(loader.Limits{MaxSourceBytes: 6000})
		}
		c := control(t, nil)
		r := execute(t, o, nil, append([]string{"bundle", "push", dir, "--env", "prod", "--environments", envs}, c.Args()...)...)
		r.want(t, tc.name, command.ExitNegative, "", tc.want)
		// Without the other overlays' files, the Environment's own fit.
		execute(t, o, nil, "bundle", "build", "--offline", dir, "--env", "prod", "--environments", envs).wantCode(t, tc.name+": build", command.ExitOK)
	}

	unmet := maps.Clone(overlays)
	unmet["overlays/qa/cart.yaml"] = grpcDoc("cart", pinOf("pb/a.pb", "a guess"))
	o := testOptions()
	o.pipelineFunc = func(Options) (*pipeline.Pipeline, error) {
		return newPipelineWithLimits(loader.Limits{MaxSourceBytes: 6000})
	}
	c := control(t, map[string]http.HandlerFunc{"POST /api/v1/revisions": pushed("")})
	execute(t, o, nil, append([]string{"bundle", "push", writeBundle(t, unmet), "--env", "prod", "--environments", envs}, c.Args()...)...).wantCode(t, "a file that meets no pin", command.ExitOK)
	if got := paths(lastPush(t, c, envs).Files); slices.Contains(got, "pb/a.pb") || !slices.Contains(got, "pb/b.pb") {
		t.Errorf("sent %q, want pb/b.pb without pb/a.pb", got)
	}
}

// changingSource is a pinned.Source whose files differ at each read.
type changingSource struct {
	reads int
	err   error
}

// Key returns the path.
func (*changingSource) Key(file string, _ revision.Digest) string { return file }

// Read returns the count of reads, or the source's error.
func (c *changingSource) Read(_ context.Context, _ string, _ revision.Digest, limit int64) ([]byte, error) {
	c.reads++
	if c.err != nil {
		return nil, c.err
	}
	if data := bytes.Repeat([]byte{'x'}, c.reads); int64(len(data)) <= limit {
		return data, nil
	}
	return nil, pinned.ErrLimit
}

// TestHeldFiles covers what makes the files a push sends those it rendered:
// each is read once, a lasting failure included, and one that a limit or a
// canceled run kept from being read is read again, as is one that was
// released. The files share one budget. Of what was read, only what hashes to
// a pin of its path is a file to send, and a file of the Bundle itself is
// none.
func TestHeldFiles(t *testing.T) {
	src := &changingSource{}
	h := newHeldFiles(src, []sourcetree.File{{Path: "own.yaml", Data: []byte("own")}}, 4)
	read := func(ctx context.Context, file string, limit int64) (string, error) {
		data, err := h.Read(ctx, file, revision.Digest{}, limit)
		return string(data), err
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if data, err := read(canceled, "a", 9); err != nil || data != "" {
		t.Errorf("a canceled read held %q, %v", data, err)
	}
	for range 2 {
		if data, err := read(t.Context(), "a", 9); err != nil || data != "xx" {
			t.Errorf("Read(a) = %q, %v, want its first content", data, err)
		}
	}
	if _, err := read(t.Context(), "a", 1); !errors.Is(err, pinned.ErrLimit) {
		t.Errorf("Read(a) past its limit = %v, want ErrLimit", err)
	}
	if data, err := read(t.Context(), "own.yaml", 9); err != nil || data != "own" {
		t.Errorf("Read of the Bundle's own file = %q, %v", data, err)
	}
	if _, err := read(t.Context(), "b", 9); !errors.Is(err, pinned.ErrLimit) {
		t.Errorf("Read(b) = %v, want ErrLimit: 2 bytes are left", err)
	}
	src.err = pinned.Unavailable("is not in the Bundle", "", nil)
	if _, err := read(t.Context(), "c", 9); pinned.Describe("c", err) != "c is not in the Bundle" {
		t.Errorf("Read(c) = %v", err)
	}
	src.err = nil
	if _, err := read(t.Context(), "c", 9); err == nil {
		t.Error("Read(c) found a file that was missing before")
	}
	files := func(want map[string]string) {
		t.Helper()
		if got := contents(h.files()); !maps.Equal(got, want) {
			t.Errorf("files = %q, want %q", got, want)
		}
	}
	files(nil)
	h.pin("a", revision.Sum([]byte("x")))
	h.pin("a", revision.Digest{})
	h.pin("b", revision.Sum([]byte("xx")))
	h.pin("own.yaml", revision.Sum([]byte("own")))
	files(nil)
	h.pin("a", revision.Sum([]byte("xx")))
	files(map[string]string{"a": "xx"})
	if src.reads != 4 {
		t.Errorf("%d reads, want 4: a twice, b and c once", src.reads)
	}
	h.release("a")
	h.release("own.yaml")
	h.release("unread")
	files(nil)
	src.reads = 1
	if data, err := read(t.Context(), "a", 9); err != nil || data != "xx" {
		t.Errorf("Read(a) once released = %q, %v, want it read again within the limit", data, err)
	}
	if data, err := read(t.Context(), "own.yaml", 9); err != nil || data != "own" {
		t.Errorf("Read of the Bundle's own file once released = %q, %v", data, err)
	}
	files(map[string]string{"a": "xx"})
}

// layersOf returns the layers of the OCI Revision manifest names, as
// "media type digest title".
func (f *ociFixture) layersOf(t *testing.T, manifest string) []string {
	t.Helper()
	raw, ok := f.reg.Manifest(revisionRepo, manifest)
	if !ok {
		t.Fatalf("the registry holds no manifest %s", manifest)
	}
	content, files, err := signing.RevisionLayers(raw)
	if err != nil {
		t.Fatal(err)
	}
	out := []string{content.MediaType + " " + content.Digest.String()}
	for _, l := range files {
		out = append(out, l.MediaType+" "+l.Digest.String()+" "+l.Title)
	}
	return out
}

// TestPushPinnedLayers publishes a layer for each distinct pin after the
// canonical content, in order of the digests and titled with the first path;
// a Node pulls them with the Revision, and a diff side reads them there.
func TestPushPinnedLayers(t *testing.T) {
	f := newOCIFixture(t, ociregistry.Options{})
	files, stockPB := pinningBundle(), descriptortest.Named("stock")
	files["more.yaml"] = docs(grpcDoc("same", pinOf("pb/cart.pb", cartPB)), grpcDoc("copy", pinOf("a/copy.pb", cartPB)), grpcDoc("stock", pinOf("pb/stock.pb", stockPB)))
	files["a/copy.pb"], files["pb/stock.pb"] = cartPB, stockPB
	dir := writeBundle(t, files)
	rev := build(t, dir, f.envs, "prod")
	manifest := f.push(t, dir, "prod", "prod")
	want := []string{
		"application/vnd.ruralz.pinned.v1 " + revision.Sum([]byte(cartPB)).String() + " a/copy.pb",
		"application/vnd.ruralz.pinned.v1 " + revision.Sum([]byte(trustedJSON)).String() + " graphql/docs.json",
		"application/vnd.ruralz.pinned.v1 " + revision.Sum([]byte(stockPB)).String() + " pb/stock.pb",
	}
	slices.Sort(want)
	want = append([]string{"application/vnd.ruralz.canonical.v1+json " + rev.Digest.String()}, want...)
	if got := f.layersOf(t, manifest); !slices.Equal(got, want) {
		t.Errorf("layers\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	p := f.pull(t, manifest, "prod")
	held := map[string]string{}
	for _, file := range p.Files {
		held[file.Path] = string(file.Data)
	}
	if p.Revision != rev.Digest || !maps.Equal(held, map[string]string{"a/copy.pb": cartPB, "graphql/docs.json": trustedJSON, "pb/stock.pb": stockPB}) {
		t.Errorf("a Node pulls Revision %s with the files %q", p.Revision, held)
	}

	side := func(manifest string) string { return "oci://" + f.reg.Host() + "/" + revisionRepo + "@" + manifest }
	diff := func(args ...string) result {
		return execute(t, f.opts, nil, append([]string{"bundle", "diff", "--trust-policy-file", f.trust, "--env", "prod", "--environments", f.envs}, args...)...)
	}
	r := diff(side(manifest), dir)
	r.wantCode(t, "diff of the Revision with its Bundle", command.ExitOK)
	if r.stderr != "" {
		t.Errorf("diff printed %q", r.stderr)
	}
	changed, another := maps.Clone(files), descriptortest.Named("another cart")
	changed["pins.yaml"] = docs(grpcDoc("cart", pinOf("pb/cart.pb", another)), trustedDoc("trusted", pinOf("graphql/docs.json", trustedJSON)))
	changed["more.yaml"], changed["pb/cart.pb"] = "", another
	other := f.push(t, writeBundle(t, changed), "prod", "other")
	r = diff(side(manifest), side(other))
	r.wantCode(t, "diff of two Revisions", command.ExitNegative)
	if missing := containsAll(r.stdout, "~ Upstream/cart ", revision.Sum([]byte(another)).String()); len(missing) > 0 {
		t.Errorf("the diff lacks %q:\n%s", missing, r.stdout)
	}
	f.reg.Tamper(revision.Sum([]byte(another)).String(), []byte(descriptortest.Named("another carp")))
	r = diff(side(other), dir)
	if r.code != command.ExitNoResult || !strings.Contains(r.stderr, "from: "+side(other)+" error RZ-CFG-027: ") {
		t.Errorf("diff of a Revision with a layer of other bytes = exit %d, %q", r.code, r.stderr)
	}

	plain := f.push(t, writeBundle(t, simpleBundle()), "prod", "plain")
	if got := f.layersOf(t, plain); len(got) != 1 {
		t.Errorf("a Revision without pins has the layers %q, want its content alone", got)
	}
}

// TestPublishOnlyPinnedContent: what push --oci uploads beside the canonical
// content is what the render for its Environment verified. The files that
// another overlay names stay where they are, whatever digest it gives them,
// and a wrong pin of the Environment itself stops the push before anything is
// uploaded.
func TestPublishOnlyPinnedContent(t *testing.T) {
	f := newOCIFixture(t, ociregistry.Options{})
	const secret = "TOKEN=canary\n"
	stagingPB := descriptortest.Named("staging")
	files := pinningBundle()
	files[".env"], files["pb/staging.pb"] = secret, stagingPB
	files["overlays/staging/cart.yaml"] = repin(pinOf("pb/staging.pb", stagingPB))
	files["overlays/staging/docs.yaml"] = repinDocs("trusted", pinOf(".env", "a guess"))
	dir := writeBundle(t, files)
	for _, output := range []string{"text", "json"} {
		r := execute(t, f.opts, nil, append(f.args(dir, "prod", "prod-"+output), "--output", output)...)
		r.want(t, "a push to a registry", command.ExitOK, r.stdout, "")
		if strings.Contains(r.stdout, revision.Sum([]byte(secret)).Hex()) {
			t.Errorf("--output %s gives away what a file hashes to that is not sent:\n%s", output, r.stdout)
		}
	}
	manifest := f.push(t, dir, "prod", "prod")
	if got, want := f.layersOf(t, manifest), f.layersOf(t, f.push(t, writeBundle(t, pinningBundle()), "prod", "alone")); !slices.Equal(got, want) {
		t.Errorf("layers\n%s\nwant those of the Bundle without the overlay\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	before := len(f.reg.Requests())
	r := execute(t, f.opts, nil, f.args(dir, "staging", "staging")...)
	if r.code != command.ExitNegative || !strings.HasPrefix(r.stderr, "pins.yaml:18:23 error RZ-CFG-027 Policy/trusted spec.config.trustedDocuments: file \".env\" has the digest ") {
		t.Errorf("a push with a wrong pin = exit %d, %q", r.code, r.stderr)
	}
	if n := len(f.reg.Requests()) - before; n != 0 {
		t.Errorf("a push with a wrong pin made %d requests to the registry", n)
	}
	repo := f.repository(t)
	for _, content := range []string{secret, stagingPB} {
		if _, err := repo.FetchBlob(t.Context(), signing.Descriptor{Digest: revision.Sum([]byte(content))}, 1<<20); !errors.Is(err, signing.ErrNotFound) {
			t.Errorf("the registry holds %q: %v, want ErrNotFound", content, err)
		}
	}
}

// TestPinnedImagesOnline covers the online stage of validate, build and push
// --oci: each image the Bundle pins is fetched and verified under the plugins
// policy of the trust policy file, and fails the Bundle at the pin's field;
// without that stage no command asks for one.
func TestPinnedImagesOnline(t *testing.T) {
	f := newOCIFixture(t, ociregistry.Options{})
	f.opts.pipelineFunc, f.trust = NewPipeline, trustFile(t, f.key, "revisions", "plugins")
	repo, err := signing.NewRepository(signing.Reference{Registry: f.reg.Host(), Repository: "acme/descriptors"}, signing.RegistryOptions{RootCAs: f.reg.RootCAs()})
	if err != nil {
		t.Fatal(err)
	}
	image := func(key *signingtest.Key, content string) string {
		return f.reg.Host() + "/acme/descriptors@" + pluginartifact.Push(t.Context(), t, repo, []byte(content), pluginartifact.Options{
			Sign: key, ArtifactType: "application/x-descriptors", ConfigMediaType: signing.MediaTypeEmpty, LayerMediaType: "application/x-protobuf",
		}).Digest.String()
	}
	bundle := func(ref string) string {
		files := simpleBundle()
		files["pins.yaml"] = grpcDoc("cart", `{image: "`+ref+`"}`)
		return writeBundle(t, files)
	}
	const at = "pins.yaml:9:18 error RZ-CFG-063 Upstream/cart spec.grpc.descriptors: image "
	unsigned, gone := image(nil, "unsigned"), f.reg.Host()+"/acme/none@"+revision.Sum(nil).String()
	for _, tc := range []struct{ name, ref, want string }{
		{"signed", image(f.key, cartPB), ""},
		{"unsigned", unsigned, at + unsigned + ": "},
		{"signed by a stranger", image(signingtest.NewKey(t), "stranger"), at},
		{"not in the registry", gone, at + gone + " is unavailable: "},
	} {
		dir := bundle(tc.ref)
		code := command.ExitOK
		if tc.want != "" {
			code = command.ExitNegative
		}
		push := f.args(dir, "prod", "prod")
		online := map[string][]string{
			"validate --online": {"bundle", "validate", "--online", dir, "--trust-policy-file", f.trust},
			"build":             {"bundle", "build", dir, "--trust-policy-file", f.trust},
			"push --oci":        push,
		}
		for name, args := range online {
			r := execute(t, f.opts, nil, args...)
			if r.code != code || !strings.Contains(r.stdout+r.stderr, tc.want) {
				t.Errorf("%s: %s = exit %d, want %d and %q:\n%s%s", tc.name, name, r.code, code, tc.want, r.stdout, r.stderr)
			}
		}
		before := len(f.reg.Requests())
		for name, args := range map[string][]string{
			"validate": {"bundle", "validate", dir}, "build --offline": {"bundle", "build", "--offline", dir}, "render": {"bundle", "render", dir}, "diff": {"bundle", "diff", dir, dir},
		} {
			execute(t, f.opts, nil, args...).wantCode(t, tc.name+": "+name, command.ExitOK)
		}
		if n := len(f.reg.Requests()) - before; n != 0 {
			t.Errorf("%s: commands without the online stage made %d requests to the registry", tc.name, n)
		}
	}
}

// TestConvertPinnedFiles converts a Bundle that pins files: DIR gets its
// configuration files alone, and its Revisions are equal, built with the
// pinned files of the source Bundle.
func TestConvertPinnedFiles(t *testing.T) {
	envs := envFile(t)
	files := pinningBundle()
	prodPB := descriptortest.Named("prod")
	files["overlays/prod/cart.yaml"] = repin(pinOf("pb/prod.pb", prodPB))
	files["pb/prod.pb"] = prodPB
	dir := writeBundle(t, files)
	oneFile := writeFile(t, "all.yaml", docs(gatewayDoc, grpcDoc("cart", pinOf("pb/cart.pb", cartPB))))
	writeFiles(t, filepath.Dir(oneFile), map[string]string{"pb/cart.pb": cartPB})
	for _, tc := range []struct {
		name, arg string
		want      []string
	}{
		{"a directory", dir, []string{"overlays/prod/cart.yaml", "pins.yaml", "routes/orders.yaml", "ruralz.yaml", "upstreams.yaml"}},
		{"a one-file Bundle", oneFile, []string{"all.yaml"}},
	} {
		out := filepath.Join(t.TempDir(), "converted")
		r := run(t, "bundle", "render", tc.arg, "--api-version", "ruralz/v1alpha1", "--output-dir", out, "--environments", envs)
		r.wantCode(t, tc.name, command.ExitOK)
		if n := strings.Count(r.stdout, " equal\n"); n != 2 || r.stderr != "" {
			t.Errorf("%s: the report %q with %q, want two equal Revisions", tc.name, r.stdout, r.stderr)
		}
		var got []string
		if err := fs.WalkDir(os.DirFS(out), ".", func(path string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				got = append(got, path)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: DIR holds %q, want %q", tc.name, got, tc.want)
		}
	}
}

// TestDiffPinnedSides compares the Revision of Ruralz Control and the dump of
// a Node with the Bundle they come from: neither carries the files it pins,
// and a pin compares by its digest.
func TestDiffPinnedSides(t *testing.T) {
	dir, envs := writeBundle(t, pinningBundle()), envFile(t)
	rev := build(t, dir, envs, "prod")
	changed, another := pinningBundle(), descriptortest.Named("another cart")
	changed["pins.yaml"] = docs(grpcDoc("cart", pinOf("pb/cart.pb", another)), trustedDoc("trusted", pinOf("graphql/docs.json", trustedJSON)))
	changed["pb/cart.pb"] = another
	other := writeBundle(t, changed)
	c := control(t, revisions(recorded{rev: rev, environments: []string{"prod"}}))
	dump := writeFile(t, "dump.json", string(dumpOf(t, rev, revision.Digest{})))
	for name, from := range map[string][]string{
		"a Revision": append([]string{rev.Digest.String()}, c.Args()...),
		"a dump":     {dump},
	} {
		args := append([]string{"bundle", "diff", "--to-env", "prod", "--environments", envs}, from...)
		if r := run(t, append(args, dir)...); r.code != command.ExitOK || r.stderr != "" {
			t.Errorf("%s against its Bundle: diff = exit %d, %q%s", name, r.code, r.stderr, r.stdout)
		}
		r := run(t, append(args, other)...)
		if missing := containsAll(r.stdout, "~ Upstream/cart ", revision.Sum([]byte(another)).String()); r.code != command.ExitNegative || len(missing) > 0 {
			t.Errorf("%s against another pin: diff = exit %d, %q, lacks %q:\n%s", name, r.code, r.stderr, missing, r.stdout)
		}
	}
}
