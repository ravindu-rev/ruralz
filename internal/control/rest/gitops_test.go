// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rest

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/builder"
	"github.com/ravindu-rev/ruralz/internal/control/config"
	"github.com/ravindu-rev/ruralz/internal/control/conversion"
	"github.com/ravindu-rev/ruralz/internal/control/definition"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/control/gitops"
	"github.com/ravindu-rev/ruralz/internal/control/keys"
	"github.com/ravindu-rev/ruralz/internal/control/sourcetree"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/controlstoretest"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor/descriptortest"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/telemetry/aggregate"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/testkit/gitserver"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// The files of the tests' repository: two Environments, of which prod
// requires approval, and their Bundle.
const (
	devDoc      = "apiVersion: ruralz/v1alpha1\nkind: Environment\nmetadata: {name: dev}\nspec: {variables: {ORDERS_ADDR: \"orders.dev:80\"}}\n"
	prodDoc     = "apiVersion: ruralz/v1alpha1\nkind: Environment\nmetadata: {name: prod}\nspec: {variables: {ORDERS_ADDR: \"orders.prod:80\"}, promotion: {from: dev, requireApproval: true}}\n"
	gatewayDoc  = "apiVersion: ruralz/v1alpha1\nkind: Gateway\nmetadata: {name: shop}\nspec: {listeners: [{name: web, protocol: http, port: 8080}]}\n"
	upstreamDoc = "apiVersion: ruralz/v1alpha1\nkind: Upstream\nmetadata: {name: orders}\nspec: {protocol: http, endpoints: [{address: \"${ORDERS_ADDR}\"}]}\n"
	routeDoc    = "apiVersion: ruralz/v1alpha1\nkind: Route\nmetadata: {name: orders}\nspec: {match: {path: {prefix: /orders}}, upstreams: [{name: orders}]}\n"
)

// shopBundle returns the Bundle's files by path, changed by files, of which
// an empty one is left out.
func shopBundle(files map[string]string) map[string]string {
	out := map[string]string{"ruralz.yaml": gatewayDoc, "upstreams.yaml": upstreamDoc, "routes.yaml": routeDoc}
	maps.Copy(out, files)
	maps.DeleteFunc(out, func(_, text string) bool { return text == "" })
	return out
}

// leaderStore is the Control Store of a replica that leads by itself.
type leaderStore struct {
	Store
	mem *controlstoretest.Store
}

func (s leaderStore) View(fn func(controlstore.View)) error { return s.mem.View(fn) }
func (s leaderStore) LeaderInfo() int64                     { return 1 }

func (s leaderStore) Propose(ctx context.Context, p controlstore.Proposal) (controlstore.Result, error) {
	return s.mem.Propose(ctx, p)
}

func (s leaderStore) Content(ctx context.Context, d controlstore.Digest) (controlstore.Object, error) {
	return s.mem.Content(ctx, d)
}

// gitRig is a Server with the sources of Revisions over an in-memory Control
// Store and a Git server.
type gitRig struct {
	*Server
	clk     *clocktest.Fake
	store   *controlstoretest.Store
	users   *access.Directory
	remote  *gitserver.Server
	origin  *gitserver.Repo
	secret  string
	builder *builder.Builder

	mu      sync.Mutex
	ungated []string
}

func newGitRig(t *testing.T) *gitRig {
	t.Helper()
	clk := clocktest.New(time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC))
	r := &gitRig{clk: clk, store: controlstoretest.New(clk), remote: gitserver.Start(t, gitserver.Options{}), secret: "It's a Secret to Everybody"}
	r.origin = r.remote.Create("shop")
	kek, err := keys.NewKEK(bytes.Repeat([]byte{7}, keys.KEKSize))
	if err != nil {
		t.Fatal(err)
	}
	sealer, err := keys.New(keys.Options{Store: r.store, KEK: kek, Clock: clk})
	if err != nil {
		t.Fatal(err)
	}
	r.users = access.New(access.Options{Store: r.store, Sealer: sealer, Clock: clk, Iterations: 1000})
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if r.builder, err = builder.New(builder.Options{
		Store: r.store, Clock: clk, Workers: 1, PluginArtifacts: noRegistry{}, PinnedImages: sameLayer{},
		Signer: func() (signed.Signer, error) { return signed.KeySigner{Key: key}, nil },
		Failed: func(string, string) {},
	}); err != nil {
		t.Fatal(err)
	}
	secretFile := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secretFile, []byte(r.secret), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		Git:      config.Git{Repository: config.Repository{URL: r.remote.URL("shop"), Branch: "main", CAFile: r.remote.CAFile(t)}},
		Webhooks: []config.Webhook{{Source: r.remote.URL("shop"), SecretFile: secretFile}},
	}
	source, err := gitops.New(gitops.Options{
		Dir: t.TempDir(), Store: r.store, Builder: r.builder, Clock: clk, Actor: audit.Actor{Kind: audit.ActorReplica, Name: "r1"},
		Definitions: definition.New(definition.Options{Store: r.store, Clock: clk, Active: func(k fleet.SourceKind) bool { return k == fleet.SourceGit }}),
		Config:      func() *config.Config { return cfg }, SigningKeys: r.users.SigningKeys,
		Trust: func() string { return "" }, Fetched: func(bool) {}, Kept: func([]string) {},
	})
	if err != nil {
		t.Fatal(err)
	}
	meter, err := aggregate.New(aggregate.Options{Clock: clk, Families: catalog.ControlFamilies()})
	if err != nil {
		t.Fatal(err)
	}
	if r.Server, err = New(Options{
		Store: leaderStore{mem: r.store}, Access: r.users, Meter: meter, Clock: clk,
		GitOps: &GitOps{Source: source, Builder: r.builder, AllowUngated: func(e string) bool {
			r.mu.Lock()
			defer r.mu.Unlock()
			return slices.Contains(r.ungated, e)
		}},
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Close)
	return r
}

// noRegistry fails the online check of every Plugin.
type noRegistry struct{}

func (noRegistry) Fetch(context.Context, string) ([]byte, error) {
	return nil, errors.New("the registry does not answer")
}

// sameLayer answers the content of every pinned image with one layer.
type sameLayer struct{}

func (sameLayer) Fetch(context.Context, string, int64) ([]byte, error) {
	return []byte(descriptortest.Named("stock")), nil
}

// lead starts the Git source's leader term, which ends with the test.
func (r *gitRig) lead(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.o.GitOps.Source.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
}

// commit writes the files of the Bundle and control/ to the tracked branch.
func (r *gitRig) commit(t *testing.T, message string, bundle map[string]string) string {
	t.Helper()
	files := map[string]string{"control/environments.yaml": devDoc + "---\n" + prodDoc}
	for name, text := range bundle {
		files["bundle/"+name] = text
	}
	return r.origin.Commit(t, "main", gitserver.Commit{Files: gitserver.Text(files), Message: message})
}

// await waits until cond holds for the committed state, in real time at
// most as long as only a test that fails takes.
func (r *gitRig) await(t *testing.T, what string, cond func(controlstore.View) bool) {
	t.Helper()
	late := time.After(30 * time.Second)
	for {
		changed, ok := r.store.Changed(), false
		if err := r.store.View(func(v controlstore.View) { ok = cond(v) }); err != nil {
			t.Fatal(err)
		}
		if ok {
			return
		}
		select {
		case <-changed:
		case <-late:
			t.Fatalf("waited too long for %s; the audit log is\n%s", what, strings.Join(r.audits(t), "\n"))
		}
	}
}

// built waits for the build of a commit for Environment prod.
func (r *gitRig) built(t *testing.T, commit string) fleet.Build {
	t.Helper()
	const environment = "prod"
	var out fleet.Build
	r.await(t, "a build of "+environment+" at "+commit, func(v controlstore.View) bool {
		builds, err := fleet.Builds(v, environment)
		if err != nil || len(builds) == 0 || builds[0].Source.Ref != commit {
			return false
		}
		out = builds[0]
		return true
	})
	return out
}

// define applies the Environments of the tests without a Git source.
func (r *gitRig) define(t *testing.T) {
	t.Helper()
	approve := true
	var ops []controlstore.Op
	for name, spec := range map[string]v1alpha1.EnvironmentSpec{
		"dev":  {Variables: map[string]string{"ORDERS_ADDR": "orders.dev:80"}},
		"prod": {Variables: map[string]string{"ORDERS_ADDR": "orders.prod:80"}, Promotion: &v1alpha1.Promotion{From: "dev", RequireApproval: &approve}},
	} {
		op, err := fleet.Put(fleet.BucketEnvironments, name, fleet.Environment{Name: name, Spec: spec}, controlstore.Cond{})
		if err != nil {
			t.Fatal(err)
		}
		ops = append(ops, op)
	}
	if _, err := r.store.Propose(t.Context(), controlstore.Proposal{Ops: ops}); err != nil {
		t.Fatal(err)
	}
}

func mustTree(t *testing.T, files map[string]string) *sourcetree.Tree {
	t.Helper()
	var all []sourcetree.File
	for name, text := range files {
		all = append(all, sourcetree.File{Path: name, Data: []byte(text)})
	}
	tree, err := sourcetree.New(all)
	if err != nil {
		t.Fatal(err)
	}
	return tree
}

// token returns an API token of a new user with a role in an Environment,
// everywhere with an empty one.
func (r *gitRig) token(t *testing.T, user, role, environment string) string {
	t.Helper()
	g := access.Grant{Role: role, Scope: access.Global()}
	if environment != "" {
		g.Scope = access.Scope{Kind: access.ScopeEnvironment, Name: environment}
	}
	who := access.Who{Actor: audit.Actor{Kind: "user", Name: "root"}, Role: access.RoleAdmin}
	if _, _, err := r.users.CreateUser(t.Context(), user, []access.Grant{g}, who); err != nil {
		t.Fatal(err)
	}
	token, _, err := r.users.CreateToken(t.Context(), access.TokenSpec{User: user}, who)
	if err != nil {
		t.Fatal(err)
	}
	return token
}

// answer is a response with its decoded problem document.
type answer struct {
	status int
	header http.Header
	body   []byte
	problemDoc
}

// send sends a request with a token, "" for none.
func (r *gitRig) send(t *testing.T, method, path, token string, body io.Reader, header map[string]string) answer {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), method, path, body)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	return r.answered(t, req)
}

// answered serves a request and returns its answer.
func (r *gitRig) answered(t *testing.T, req *http.Request) answer {
	t.Helper()
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	a := answer{status: rec.Code, header: rec.Header(), body: rec.Body.Bytes()}
	if rec.Header().Get("Content-Type") == "application/problem+json" {
		if err := json.Unmarshal(a.body, &a.problemDoc); err != nil {
			t.Fatal(err)
		}
	}
	return a
}

// post sends a JSON body.
func (r *gitRig) post(t *testing.T, path, token string, body any) answer {
	t.Helper()
	b, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	return r.send(t, http.MethodPost, path, token, bytes.NewReader(b), nil)
}

// into decodes an answer's body, of the wanted status.
func (a answer) into(t *testing.T, status int, v any) {
	t.Helper()
	if a.status != status {
		t.Fatalf("the answer is %d %s, want %d", a.status, a.body, status)
	}
	if err := json.Unmarshal(a.body, v); err != nil {
		t.Fatal(err)
	}
}

// audits returns the audit log as "actor action result target" lines.
func (r *gitRig) audits(t *testing.T) []string {
	t.Helper()
	var out []string
	if err := r.store.View(func(v controlstore.View) {
		for _, e := range v.AuditEntries() {
			var a audit.Entry
			if err := json.Unmarshal(e.Data, &a); err != nil {
				t.Error(err)
			}
			out = append(out, strings.Join([]string{a.Actor.Kind, a.Actor.Name, a.Role, a.Source, a.Action, a.Result, a.Target}, "|"))
		}
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

// fileList is source files as a request carries them.
func fileList(files map[string]string) []any {
	out := []any{}
	for _, name := range slices.Sorted(maps.Keys(files)) {
		file := map[string]any{"path": name, "text": files[name]}
		if !utf8.ValidString(files[name]) {
			file = map[string]any{"path": name, "base64": base64.StdEncoding.EncodeToString([]byte(files[name]))}
		}
		out = append(out, file)
	}
	return out
}

// TestPushRevision records a pushed Bundle as its pusher's, refuses one
// that renders to another digest with its diagnostics, and keeps to the
// caller's Environments and to approval.
func TestPushRevision(t *testing.T) {
	r := newGitRig(t)
	r.define(t)
	files := shopBundle(nil)
	digest := func(environment string) string {
		t.Helper()
		var env fleet.Environment
		if err := r.store.View(func(v controlstore.View) {
			env, _, _, _ = fleet.Get[fleet.Environment](v, fleet.BucketEnvironments, environment)
		}); err != nil {
			t.Fatal(err)
		}
		out, err := r.builder.Render(t.Context(), env, mustTree(t, files), false)
		if err != nil || !out.Succeeded() {
			t.Fatalf("Render = %+v, %v", out, err)
		}
		return out.Digest().String()
	}
	dev, prod := digest("dev"), digest("prod")
	push := func(environment, digest string) map[string]any {
		return map[string]any{"environment": environment, "digest": digest, "files": fileList(files)}
	}
	ci, everywhere, viewer := r.token(t, "ci", access.RoleEditor, "dev"), r.token(t, "eve", access.RoleEditor, ""), r.token(t, "vic", access.RoleViewer, "")
	encoded, err := mustTree(t, files).Encode()
	if err != nil {
		t.Fatal(err)
	}
	before := len(r.audits(t))
	var got pushedRevision
	r.post(t, "/api/v1/revisions", ci, push("dev", dev)).into(t, http.StatusCreated, &got)
	id := strings.Split(ci, ".")[1]
	if got.Environment != "dev" || got.Digest.String() != dev || got.At.IsZero() || got.Source.Kind != fleet.SourcePush || got.Source.Name != "token "+id+" of ci" ||
		got.Source.Ref != controlstore.Sum(encoded).String() || !slices.Equal(got.Source.Authors, []fleet.Author{{User: "ci", Verified: true}}) {
		t.Errorf("the push of dev answers %+v", got)
	}
	want := "token|" + id + " of ci|editor|192.0.2.1:1234|revision.pushed|success|Environment dev at pushed source tree " + got.Source.Ref
	if a := r.audits(t); len(a) != before+1 || a[before] != want {
		t.Errorf("the push is audited as %q, want %q", a[before:], want)
	}
	// The same files again record nothing and answer the same build.
	var again pushedRevision
	if r.post(t, "/api/v1/revisions", ci, push("dev", dev)).into(t, http.StatusCreated, &again); !again.At.Equal(got.At) || len(r.audits(t)) != before+1 {
		t.Errorf("the same push again answers %+v", again)
	}
	for _, tt := range []struct {
		name, token string
		body        map[string]any
		status      int
		code        string
	}{
		{"another digest", ci, push("dev", prod), http.StatusUnprocessableEntity, "RZ-CFG-027"},
		{"a viewer", viewer, push("dev", dev), http.StatusForbidden, access.CodeDenied},
		{"another Environment's editor", ci, push("prod", prod), http.StatusForbidden, access.CodeDenied},
		{"an Environment the editor may not know of", ci, push("qa", dev), http.StatusForbidden, access.CodeDenied},
		{"an unknown Environment", everywhere, push("qa", dev), http.StatusNotFound, access.CodeInvalid},
		{"an Environment that requires approval", everywhere, push("prod", prod), http.StatusConflict, "RZ-CP-005"},
		{"no Environment", ci, map[string]any{"digest": dev, "files": fileList(files)}, http.StatusBadRequest, access.CodeInvalid},
		{"no digest", ci, map[string]any{"environment": "dev", "files": fileList(files)}, http.StatusBadRequest, access.CodeInvalid},
		{"a short digest", ci, push("dev", dev[:19]), http.StatusBadRequest, access.CodeInvalid},
		{"an unknown member", ci, map[string]any{"environment": "dev", "digest": dev, "files": fileList(files), "force": true}, http.StatusBadRequest, access.CodeInvalid},
		{"a file twice", ci, map[string]any{"environment": "dev", "digest": dev, "files": append(fileList(files), fileList(files)...)}, http.StatusBadRequest, access.CodeInvalid},
		{"a file without content", ci, map[string]any{"environment": "dev", "digest": dev, "files": []any{map[string]any{"path": "a"}}}, http.StatusBadRequest, access.CodeInvalid},
		{"a path outside", ci, map[string]any{"environment": "dev", "digest": dev, "files": []any{map[string]any{"path": "../a", "text": ""}}}, http.StatusBadRequest, access.CodeInvalid},
		{"files that are no list", ci, map[string]any{"environment": "dev", "digest": dev, "files": "x"}, http.StatusBadRequest, access.CodeInvalid},
	} {
		a := r.post(t, "/api/v1/revisions", tt.token, tt.body)
		if a.status != tt.status || a.Code != tt.code || (strings.HasPrefix(tt.code, "RZ-CFG") != (len(a.Diagnostics) > 0)) {
			t.Errorf("%s: %d %s, want %d %s", tt.name, a.status, a.body, tt.status, tt.code)
		}
	}
	r.mu.Lock()
	r.ungated = []string{"prod"}
	r.mu.Unlock()
	r.post(t, "/api/v1/revisions", everywhere, push("prod", prod)).into(t, http.StatusCreated, &got)
	if a := r.audits(t); got.Environment != "prod" || !strings.HasSuffix(a[len(a)-1], ", which sources.allowUngated[] admits") {
		t.Errorf("the admitted push answers %+v and is audited as %q", got, a[len(a)-1])
	}
}

// TestChanges lists and reads the files of an Environment's Bundle, checks
// an edit without recording anything, and submits it as its user's commit.
func TestChanges(t *testing.T) {
	r := newGitRig(t)
	first := r.commit(t, "first", shopBundle(map[string]string{"logo.bin": "\xff\x00"}))
	r.lead(t)
	built := r.built(t, first)
	editor, viewer, other := r.token(t, "eve", access.RoleEditor, "prod"), r.token(t, "vic", access.RoleViewer, "prod"), r.token(t, "dan", access.RoleEditor, "dev")

	var files bundleFiles
	r.send(t, http.MethodGet, "/api/v1/changes/files?environment=prod", viewer, nil, nil).into(t, http.StatusOK, &files)
	want := bundleAt{Environment: "prod", URL: r.remote.URL("shop"), Branch: "main", Directory: "bundle", Tip: first, Commit: first}
	if files.bundleAt != want || files.Truncated || !slices.Equal(files.Files, []bundleFile{
		{"logo.bin", 2}, {"routes.yaml", int64(len(routeDoc))}, {"ruralz.yaml", int64(len(gatewayDoc))}, {"upstreams.yaml", int64(len(upstreamDoc))},
	}) {
		t.Errorf("changes.files answers %+v", files)
	}
	var file fileContent
	r.send(t, http.MethodGet, "/api/v1/changes/file?environment=prod&path=routes.yaml&commit="+first, viewer, nil, nil).into(t, http.StatusOK, &file)
	if file.Commit != first || file.Path != "routes.yaml" || file.Text == nil || *file.Text != routeDoc || file.Base64 != nil {
		t.Errorf("changes.file answers %+v", file)
	}
	file = fileContent{}
	if r.send(t, http.MethodGet, "/api/v1/changes/file?environment=prod&path=logo.bin", viewer, nil, nil).into(t, http.StatusOK, &file); file.Text != nil || string(file.Base64) != "\xff\x00" {
		t.Errorf("changes.file answers a binary file as %+v", file)
	}

	slower := strings.Replace(routeDoc, "spec: {", "spec: {timeout: 7s, ", 1)
	edit := func(more map[string]any) map[string]any {
		out := map[string]any{"environment": "prod", "base": first, "files": []any{map[string]any{"path": "routes.yaml", "text": slower}, map[string]any{"path": "logo.bin", "delete": true}}}
		maps.Copy(out, more)
		return out
	}
	entries := len(r.audits(t))
	var checked checkedChange
	r.post(t, "/api/v1/changes/validate", viewer, edit(nil)).into(t, http.StatusOK, &checked)
	if checked.bundleAt != want || !checked.Valid || checked.Digest.IsZero() || checked.Digest == built.Digest || checked.Code != "" || string(checked.Diagnostics) != "[]" ||
		!strings.Contains(string(checked.Diff), `"to":"7s"`) {
		t.Errorf("changes.validate answers %+v with the diff %s", checked, checked.Diff)
	}
	checked = checkedChange{}
	r.post(t, "/api/v1/changes/validate", viewer, edit(map[string]any{"base": "", "files": []any{map[string]any{"path": "upstreams.yaml", "delete": true}}})).into(t, http.StatusOK, &checked)
	if checked.Valid || checked.Code != "RZ-CFG-009" || !checked.Digest.IsZero() || checked.Diff != nil || !strings.Contains(string(checked.Diagnostics), `"RZ-CFG-009"`) {
		t.Errorf("changes.validate answers a broken edit %+v", checked)
	}
	plugin := "apiVersion: ruralz/v1alpha1\nkind: Plugin\nmetadata: {name: deny}\nspec: {image: \"registry.example/acme/deny@sha256:" + strings.Repeat("1", 64) + "\", abi: ruralz.plugin.v1, phases: [onRequestHeaders]}\n"
	online := edit(map[string]any{"online": true, "files": []any{map[string]any{"path": "plugin.yaml", "text": plugin}}})
	checked = checkedChange{}
	if r.post(t, "/api/v1/changes/validate", editor, online).into(t, http.StatusOK, &checked); checked.Valid || checked.Code != "RZ-CFG-028" || checked.Diff == nil {
		t.Errorf("the online check answers %+v", checked)
	}
	if n := len(r.audits(t)); n != entries {
		t.Errorf("reads and checks wrote %d audit entries", n-entries)
	}

	submit := edit(map[string]any{"message": "Wait for slow orders"})
	for _, tt := range []struct {
		name, method, path, token string
		body                      map[string]any
		status                    int
		code                      string
	}{
		{"a viewer submits", http.MethodPost, "/api/v1/changes", viewer, submit, http.StatusForbidden, access.CodeDenied},
		{"another Environment's editor submits", http.MethodPost, "/api/v1/changes", other, submit, http.StatusForbidden, access.CodeDenied},
		{"a viewer checks online", http.MethodPost, "/api/v1/changes/validate", viewer, online, http.StatusForbidden, access.CodeDenied},
		{"another Environment's editor checks", http.MethodPost, "/api/v1/changes/validate", other, edit(nil), http.StatusForbidden, access.CodeDenied},
		{"another Environment's editor lists", http.MethodGet, "/api/v1/changes/files?environment=prod", other, nil, http.StatusForbidden, access.CodeDenied},
		{"another Environment's editor reads", http.MethodGet, "/api/v1/changes/file?environment=prod&path=routes.yaml", other, nil, http.StatusForbidden, access.CodeDenied},
		{"no Environment", http.MethodGet, "/api/v1/changes/files", viewer, nil, http.StatusBadRequest, access.CodeInvalid},
		{"no such file", http.MethodGet, "/api/v1/changes/file?environment=prod&path=none", viewer, nil, http.StatusNotFound, access.CodeInvalid},
		{"no such commit", http.MethodGet, "/api/v1/changes/files?environment=prod&commit=" + strings.Repeat("0", 40), viewer, nil, http.StatusNotFound, access.CodeInvalid},
		{"no Environment to submit to", http.MethodPost, "/api/v1/changes", editor, map[string]any{"base": first}, http.StatusBadRequest, access.CodeInvalid},
		{"no base", http.MethodPost, "/api/v1/changes", editor, edit(map[string]any{"base": "", "message": "m"}), http.StatusBadRequest, access.CodeInvalid},
		{"no message", http.MethodPost, "/api/v1/changes", editor, edit(nil), http.StatusBadRequest, access.CodeInvalid},
		{"a message to check", http.MethodPost, "/api/v1/changes/validate", viewer, submit, http.StatusBadRequest, access.CodeInvalid},
		{"online to submit", http.MethodPost, "/api/v1/changes", editor, edit(map[string]any{"online": true, "message": "m"}), http.StatusBadRequest, access.CodeInvalid},
		{"a deletion with content", http.MethodPost, "/api/v1/changes/validate", viewer, edit(map[string]any{"files": []any{map[string]any{"path": "a", "delete": true, "text": ""}}}), http.StatusBadRequest, access.CodeInvalid},
	} {
		var a answer
		if tt.method == http.MethodGet {
			a = r.send(t, tt.method, tt.path, tt.token, nil, nil)
		} else {
			a = r.post(t, tt.path, tt.token, tt.body)
		}
		if a.status != tt.status || a.Code != tt.code {
			t.Errorf("%s: %d %s, want %d %s", tt.name, a.status, a.body, tt.status, tt.code)
		}
	}

	var written fleet.WriteBack
	r.post(t, "/api/v1/changes", editor, submit).into(t, http.StatusCreated, &written)
	if written.User != "eve" || written.Environment != "prod" || written.Base != first || written.Commit != r.origin.Tip(written.Branch) || !strings.HasPrefix(written.Branch, "ruralz/prod/") {
		t.Errorf("changes.create answers %+v", written)
	}
	id := strings.Split(editor, ".")[1]
	if a := r.audits(t); !strings.HasPrefix(a[len(a)-1], "token|"+id+" of eve|editor|192.0.2.1:1234|writeback.submitted|success|commit "+written.Commit) {
		t.Errorf("the write-back is audited as %q", a[len(a)-1])
	}
	// A file that changed on the branch since is a conflict.
	second := r.commit(t, "second", map[string]string{"routes.yaml": routeDoc + "# two\n"})
	r.hook(t)
	r.built(t, second)
	if a := r.post(t, "/api/v1/changes", editor, submit); a.status != http.StatusConflict || a.Code != "RZ-CP-012" {
		t.Errorf("a conflicting change answers %d %s", a.status, a.body)
	}
}

// hook sends a signed webhook, which has the repository fetched 2 s after
// the fetch before it.
func (r *gitRig) hook(t *testing.T) {
	t.Helper()
	const body = `{"ref":"refs/heads/main"}`
	mac := hmac.New(sha256.New, []byte(r.secret))
	_, _ = io.WriteString(mac, body)
	header := map[string]string{"X-Hub-Signature-256": "sha256=" + hex.EncodeToString(mac.Sum(nil))}
	if a := r.send(t, http.MethodPost, "/api/v1/hooks/git", "", strings.NewReader(body), header); a.status != http.StatusAccepted || len(a.body) != 0 {
		t.Errorf("the webhook answers %d %s, want 202", a.status, a.body)
	}
	const gap = 2 * time.Second
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if err := r.clk.BlockUntilDue(ctx, r.clk.Now().Add(gap)); err != nil {
		t.Fatalf("the webhook had nothing fetched: %v", err)
	}
	r.clk.Advance(gap)
}

// TestGitHook takes a signed webhook without a credential for a fetch, and
// refuses one that no secret signed.
func TestGitHook(t *testing.T) {
	r := newGitRig(t)
	first := r.commit(t, "first", shopBundle(nil))
	r.lead(t)
	r.built(t, first)
	second := r.commit(t, "second", shopBundle(map[string]string{"routes.yaml": strings.Replace(routeDoc, "/orders", "/v2", 1)}))
	for name, header := range map[string]map[string]string{
		"unsigned":        nil,
		"another secret":  {"X-Hub-Signature-256": "sha256=" + strings.Repeat("0", 64)},
		"a shared secret": {"X-Gitlab-Token": r.secret},
	} {
		if a := r.send(t, http.MethodPost, "/api/v1/hooks/git", "", strings.NewReader("{}"), header); a.status != http.StatusUnauthorized || a.Code != "RZ-CP-018" {
			t.Errorf("%s: %d %s, want 401 RZ-CP-018", name, a.status, a.body)
		}
	}
	r.hook(t)
	r.built(t, second)
	// The limit is per address, whatever port each connection has.
	refused := 0
	for i := range 40 {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/hooks/git", strings.NewReader("{}"))
		req.RemoteAddr = "198.51.100.7:" + strconv.Itoa(5000+i)
		req.Header.Set("X-Hub-Signature-256", "sha256="+strings.Repeat("0", 64))
		rec := httptest.NewRecorder()
		if r.ServeHTTP(rec, req); strings.Contains(rec.Body.String(), "too many webhook requests") {
			refused++
		}
	}
	if refused != 10 {
		t.Errorf("%d of 40 requests from one address passed the rate limit, want 10", refused)
	}
}

// TestListSources shows the tracked branches and the state of the
// definitions to a viewer of everything.
func TestListSources(t *testing.T) {
	r := newGitRig(t)
	viewer, scoped := r.token(t, "vic", access.RoleViewer, ""), r.token(t, "eve", access.RoleEditor, "prod")
	first := r.commit(t, "first", shopBundle(nil))
	var got sourceList
	if r.send(t, http.MethodGet, "/api/v1/sources", viewer, nil, nil).into(t, http.StatusOK, &got); len(got.Git) != 1 || got.Git[0].Commit != "" || got.Definitions == nil {
		t.Errorf("before the first fetch sources.list answers %+v", got)
	}
	r.lead(t)
	r.built(t, first)
	r.send(t, http.MethodGet, "/api/v1/sources", viewer, nil, nil).into(t, http.StatusOK, &got)
	if len(got.Git) != 1 || got.Git[0].URL != r.remote.URL("shop") || got.Git[0].Branch != "main" || !got.Git[0].Control || got.Git[0].Commit != first || got.Git[0].Code != "" ||
		len(got.Git[0].Bundles) != 1 || got.Git[0].Bundles[0].Directory != "bundle" || !slices.Equal(got.Git[0].Bundles[0].Environments, []string{"dev", "prod"}) {
		t.Errorf("sources.list answers %+v", got.Git)
	}
	if len(got.Definitions) != 1 || got.Definitions[0].Kind != fleet.SourceGit || got.Definitions[0].Source.Ref != first || got.Definitions[0].InForce != first || got.Definitions[0].Code != "" {
		t.Errorf("sources.list answers the definitions %+v", got.Definitions)
	}
	if a := r.send(t, http.MethodGet, "/api/v1/sources", scoped, nil, nil); a.status != http.StatusForbidden || a.Code != access.CodeDenied {
		t.Errorf("one Environment's editor: %d %s", a.status, a.body)
	}
}

// TestListCustomResourceDefinitions shows how the leader last saw the
// CustomResourceDefinitions, and nothing of them where none is looked at.
func TestListCustomResourceDefinitions(t *testing.T) {
	r := newGitRig(t)
	viewer := r.token(t, "vic", access.RoleViewer, "")
	list := func() string {
		a := r.send(t, http.MethodGet, "/api/v1/sources", viewer, nil, nil)
		if a.status != http.StatusOK {
			t.Fatalf("sources.list = %d %s", a.status, a.body)
		}
		_, definitions, _ := strings.Cut(string(a.body), `"customResourceDefinitions":`)
		return definitions
	}
	if got := list(); got != "" {
		t.Errorf("without CustomResourceDefinitions sources.list answers %s", got)
	}
	var states []conversion.State
	g, err := r.gitOps()
	if err != nil {
		t.Fatal(err)
	}
	g.CustomResources = func() []conversion.State { return states }
	if got := list(); got != "" {
		t.Errorf("before a look at them sources.list answers %s", got)
	}
	states = []conversion.State{
		{Name: "routes.ruralz.io", Versions: []string{"v1alpha1", "v1beta1"}, Storage: "v1alpha1", Webhook: "gateways/ruralz-control-webhook", Status: conversion.Named},
		{Name: "policies.ruralz.io", Status: conversion.Unread, Message: "no right"},
	}
	const want = `[{"name":"routes.ruralz.io","versions":["v1alpha1","v1beta1"],"storage":"v1alpha1","webhook":"gateways/ruralz-control-webhook","status":"named"},` +
		`{"name":"policies.ruralz.io","versions":[],"status":"unread","message":"no right"}]}`
	if got := strings.TrimSpace(list()); got != want {
		t.Errorf("sources.list answers\n%s\nwant\n%s", got, want)
	}
}

// TestWithoutSources answers a code where no source runs.
func TestWithoutSources(t *testing.T) {
	r := newGitRig(t)
	r.o.GitOps = nil
	editor := r.token(t, "eve", access.RoleEditor, "")
	for _, op := range slices.Concat(revisionsPushResource().operations, changesResource().operations, hooksResource().operations, sourcesResource().operations) {
		if a := r.send(t, op.Method, op.Path, editor, strings.NewReader("{}"), nil); a.status != http.StatusBadGateway || a.Code != "RZ-CP-011" {
			t.Errorf("%s: %d %s", op.Name, a.status, a.body)
		}
	}
}
