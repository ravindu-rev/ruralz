// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package bundle

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/cli/ociclient"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	ht "github.com/ravindu-rev/ruralz/internal/pluginhost/pluginhosttest"
	"github.com/ravindu-rev/ruralz/internal/signing"
	"github.com/ravindu-rev/ruralz/internal/signing/signingtest"
	"github.com/ravindu-rev/ruralz/internal/testkit/ociregistry"
	"github.com/ravindu-rev/ruralz/internal/testkit/pluginartifact"
)

// Tests of ruralz bundle push --oci (docs/reference/01-cli-and-api-
// surface.md "Bundle verbs in detail"; docs/architecture/08-security-and-
// identity.md "Signed Revisions and Plugin artifacts").

// revisionRepo is the repository the push tests publish to.
const revisionRepo = "acme/config"

// ociFixture is a registry, a signing key and the trust policy file that
// trusts it, with the options a command reaches them by.
type ociFixture struct {
	reg   *ociregistry.Server
	clk   *clocktest.Fake
	opts  Options
	key   *signingtest.Key
	keyF  string // its unencrypted PKCS #8 file
	trust string // the trust policy file
	envs  string
}

// newOCIFixture starts a registry with o.
func newOCIFixture(t *testing.T, o ociregistry.Options) *ociFixture {
	t.Helper()
	f := &ociFixture{reg: ociregistry.Start(t, o), clk: clocktest.New(epoch()), key: signingtest.NewKey(t), envs: envFile(t)}
	f.opts = testOptions()
	f.opts.Clock = f.clk
	f.opts.registry = signing.RegistryOptions{RootCAs: f.reg.RootCAs()}
	home := t.TempDir()
	f.opts.env = ociclient.Env{
		LookupEnv: func(string) (string, bool) { return "", false },
		Home:      func() (string, error) { return home, nil },
	}
	f.keyF = writeFile(t, "key.pem", string(f.key.PKCS8PEM(t)))
	f.trust = trustFile(t, f.key, "revisions")
	return f
}

// trustFile writes a trust policy file whose policies members trust key.
func trustFile(t *testing.T, key *signingtest.Key, members ...string) string {
	t.Helper()
	dir, policies := t.TempDir(), ""
	for _, m := range members {
		policies += m + ":\n  keys: [pub.pem]\n"
	}
	writeFiles(t, dir, map[string]string{"pub.pem": string(key.PublicKeyPEM(t)), "trust.yaml": policies})
	return filepath.Join(dir, "trust.yaml")
}

// ref returns the repository with tag.
func (f *ociFixture) ref(tag string) string { return f.reg.Host() + "/" + revisionRepo + ":" + tag }

// push runs ruralz bundle push for env to tag, signed with the fixture's
// key, and returns the digest of the manifest it printed.
func (f *ociFixture) push(t *testing.T, dir, env, tag string) string {
	t.Helper()
	r := execute(t, f.opts, nil, f.args(dir, env, tag)...)
	r.wantCode(t, "push", command.ExitOK)
	prefix := f.ref(tag) + "@"
	if r.stderr != "" || !strings.HasPrefix(r.stdout, prefix+"sha256:") || strings.Count(r.stdout, "\n") != 1 {
		t.Fatalf("push printed %q and %q, want one line %ssha256:<digest>", r.stdout, r.stderr, prefix)
	}
	return strings.TrimSpace(strings.TrimPrefix(r.stdout, prefix))
}

// args returns the arguments of such a push.
func (f *ociFixture) args(dir, env, tag string) []string {
	return []string{
		"bundle", "push", dir, "--env", env, "--environments", f.envs, "--oci", f.ref(tag), "--key", f.keyF, "--trust-policy-file", f.trust,
	}
}

// repository returns the repository as a Node reaches it.
func (f *ociFixture) repository(t *testing.T) *signing.Repository {
	t.Helper()
	repo, err := signing.NewRepository(signing.Reference{Registry: f.reg.Host(), Repository: revisionRepo}, signing.RegistryOptions{RootCAs: f.reg.RootCAs()})
	if err != nil {
		t.Fatal(err)
	}
	return repo
}

// verifier returns the verifier of a Node that trusts key.
func verifier(t *testing.T, key *signingtest.Key) *signing.SigstoreVerifier {
	t.Helper()
	pk, err := signing.ParsePublicKey(key.PublicKeyPEM(t))
	if err != nil {
		t.Fatal(err)
	}
	v, err := signing.NewSigstoreVerifier(signing.Policy{Keys: []*signing.PublicKey{pk}})
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// pull pulls manifest as a Node of env does.
func (f *ociFixture) pull(t *testing.T, manifest, env string) *signing.PulledRevision {
	t.Helper()
	d, err := revision.Parse(manifest)
	if err != nil {
		t.Fatal(err)
	}
	p, err := signing.PullRevision(t.Context(), f.repository(t), signing.Descriptor{Digest: d}, signing.PullOptions{Verifier: verifier(t, f.key), Environment: env})
	if err != nil {
		t.Fatalf("a Node of %s refuses the push: %v", env, err)
	}
	return p
}

// uploads counts the registry's requests that write.
func (f *ociFixture) uploads() int {
	n := 0
	for _, r := range f.reg.Requests() {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			n++
		}
	}
	return n
}

// TestPushPublishesARevisionNodesAccept: the Revision of the Environment,
// signed for it at sequence 1, under the tag.
func TestPushPublishesARevisionNodesAccept(t *testing.T) {
	f := newOCIFixture(t, ociregistry.Options{})
	dir := writeBundle(t, simpleBundle())
	want := build(t, dir, f.envs, "prod")
	manifest := f.push(t, dir, "prod", "prod")
	p := f.pull(t, manifest, "prod")
	if p.Revision != want.Digest || string(p.Content) != string(want.Content) {
		t.Errorf("the registry holds Revision %s, want %s", p.Revision, want.Digest)
	}
	if p.Binding.Sequence != 1 || p.Binding.Environment != "prod" {
		t.Errorf("Binding = %+v, want prod at sequence 1", p.Binding)
	}
	d, err := f.repository(t).Resolve(t.Context(), "prod")
	if err != nil || d.Digest.String() != manifest {
		t.Errorf("the tag names %s (%v), want %s", d.Digest, err, manifest)
	}
	raw, ok := f.reg.Manifest(revisionRepo, manifest)
	var m struct {
		ArtifactType string
		Annotations  map[string]string
	}
	if err := json.Unmarshal(raw, &m); err != nil || !ok || m.ArtifactType != signing.ArtifactTypeRevision ||
		m.Annotations["org.opencontainers.image.created"] != epoch().Format(time.RFC3339) {
		t.Errorf("manifest = %s (%v)", raw, err)
	}
	staging, err := revision.Parse(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := signing.PullRevision(t.Context(), f.repository(t), signing.Descriptor{Digest: staging},
		signing.PullOptions{Verifier: verifier(t, f.key), Environment: "staging"}); err == nil {
		t.Error("a Node of staging accepts a Revision pushed for prod")
	}
}

// TestPushSequence: each push signs one more than the Environment's
// highest sequence, a rollback included, which publishes the older
// Revision again under a new manifest; each Environment counts alone.
func TestPushSequence(t *testing.T) {
	f := newOCIFixture(t, ociregistry.Options{})
	older, newer := writeBundle(t, simpleBundle()), writeBundle(t, fourSeconds())
	var manifests []string
	for i, tc := range []struct {
		dir, env string
		sequence uint64
	}{
		{older, "staging", 1}, {older, "prod", 1}, {newer, "staging", 2}, {older, "staging", 3}, {newer, "prod", 2},
	} {
		manifest := f.push(t, tc.dir, tc.env, tc.env)
		if slices.Contains(manifests, manifest) {
			t.Errorf("push %d published a manifest again, want a new one", i+1)
		}
		manifests = append(manifests, manifest)
		if p := f.pull(t, manifest, tc.env); p.Binding.Sequence != tc.sequence || p.Revision != build(t, tc.dir, f.envs, tc.env).Digest {
			t.Errorf("push %d for %s signed Revision %s at sequence %d, want %d", i+1, tc.env, p.Revision, p.Binding.Sequence, tc.sequence)
		}
		f.clk.Advance(time.Second)
	}
}

// TestPushJSON: --output json names the Revision, the manifest and the
// signature.
func TestPushJSON(t *testing.T) {
	f := newOCIFixture(t, ociregistry.Options{})
	dir := writeBundle(t, simpleBundle())
	f.push(t, dir, "prod", "prod")
	f.clk.Advance(time.Second)
	rev := build(t, dir, f.envs, "prod").Digest
	r := execute(t, f.opts, nil, append(f.args(dir, "prod", "prod"), "--output", "json")...)
	r.wantCode(t, "push --output json", command.ExitOK)
	var got struct {
		Digest, Revision, Environment, Reference, Manifest, Signature, Signer string
		Sequence                                                              uint64
		Diagnostics                                                           []any
	}
	if err := json.Unmarshal([]byte(r.stdout), &got); err != nil {
		t.Fatalf("stdout is not a JSON object: %v\n%s", err, r.stdout)
	}
	refs := f.reg.Referrers(revisionRepo, got.Manifest)
	if got.Digest != rev.String() || got.Revision != rev.Short() || got.Environment != "prod" || got.Reference != f.ref("prod")+"@"+got.Manifest ||
		got.Sequence != 2 || got.Signer != "key "+f.key.ID(t) || got.Diagnostics == nil || len(refs) != 1 || refs[0].Digest != got.Signature {
		t.Errorf("push --output json = %s with referrers %+v", r.stdout, refs)
	}
}

// TestPushTagsLast: the tag names the manifest only once its signature is
// in the registry, so a Node polling the tag never finds it unsigned.
func TestPushTagsLast(t *testing.T) {
	f := newOCIFixture(t, ociregistry.Options{})
	f.push(t, writeBundle(t, simpleBundle()), "prod", "prod")
	var puts []string
	for _, r := range f.reg.Requests() {
		if r.Method == http.MethodPut && strings.Contains(r.Path, "/manifests/") {
			puts = append(puts, r.Path[strings.LastIndex(r.Path, "/")+1:])
		}
	}
	if len(puts) != 3 || !strings.HasPrefix(puts[0], "sha256:") || !strings.HasPrefix(puts[1], "sha256:") || puts[2] != "prod" {
		t.Errorf("manifests were put as %q, want the Revision and its signature by digest, then the tag", puts)
	}

	t.Run("a signature that cannot be uploaded leaves the tag alone", func(t *testing.T) {
		f := newOCIFixture(t, ociregistry.Options{})
		dir := writeBundle(t, simpleBundle())
		first := f.push(t, dir, "prod", "prod")
		f.clk.Advance(time.Second)
		manifests := 0
		f.reg.Intercept(func(w http.ResponseWriter, r *http.Request) bool {
			if r.Method != http.MethodPut || !strings.Contains(r.URL.Path, "/manifests/") {
				return false
			}
			manifests++
			if manifests < 2 {
				return false
			}
			w.WriteHeader(http.StatusServiceUnavailable)
			return true
		})
		r := execute(t, f.opts, nil, f.args(dir, "prod", "prod")...)
		if r.code != command.ExitNoResult || r.stdout != "" || !strings.Contains(r.stderr, "without its signature and no tag names it") {
			t.Errorf("push = exit %d, %q, %q", r.code, r.stdout, r.stderr)
		}
		f.reg.Intercept(nil)
		if d, err := f.repository(t).Resolve(t.Context(), "prod"); err != nil || d.Digest.String() != first {
			t.Errorf("the tag names %s (%v), want the earlier push %s", d.Digest, err, first)
		}
	})
}

// TestPushUploadsNothing: a Bundle that does not validate, a signature the
// revisions policy does not verify and a registry whose tags cannot be
// read publish nothing.
func TestPushUploadsNothing(t *testing.T) {
	f := newOCIFixture(t, ociregistry.Options{})
	dir := writeBundle(t, simpleBundle())
	t.Run("an invalid Bundle", func(t *testing.T) {
		bad := writeBundle(t, typoBundle())
		execute(t, f.opts, nil, f.args(bad, "prod", "prod")...).want(t, "push", command.ExitNegative, "", typoLine+"\n")
		r := execute(t, f.opts, nil, append(f.args(bad, "prod", "prod"), "--output", "json")...)
		r.wantCode(t, "push --output json", command.ExitNegative)
		var got map[string]json.RawMessage
		if err := json.Unmarshal([]byte(r.stdout), &got); err != nil || len(got) != 2 || string(got["environment"]) != `"prod"` ||
			!strings.Contains(string(got["diagnostics"]), `"code": "RZ-CFG-009"`) {
			t.Errorf("stdout = %s (%v), want the Environment and the diagnostics alone", r.stdout, err)
		}
	})
	t.Run("a signature the policy does not verify", func(t *testing.T) {
		other := trustFile(t, signingtest.NewKey(t), "revisions")
		args := f.args(dir, "prod", "prod")
		args[len(args)-1] = other
		r := execute(t, f.opts, nil, args...)
		if r.code != command.ExitNegative || r.stdout != "" ||
			!strings.HasPrefix(r.stderr, "ruralz bundle push: the signature does not verify under the trust policy, so nothing was uploaded: ") ||
			!strings.HasSuffix(r.stderr, "(the revisions policy of "+other+")\n") {
			t.Errorf("push = exit %d, %q, %q", r.code, r.stdout, r.stderr)
		}
	})
	t.Run("a registry that cannot answer", func(t *testing.T) {
		f.reg.Intercept(func(w http.ResponseWriter, r *http.Request) bool {
			if !strings.HasSuffix(r.URL.Path, "/tags/list") {
				return false
			}
			w.WriteHeader(http.StatusServiceUnavailable)
			return true
		})
		defer f.reg.Intercept(nil)
		r := execute(t, f.opts, nil, f.args(dir, "prod", "prod")...)
		if r.code != command.ExitNoResult || !strings.Contains(r.stderr, "the sequence of the next Revision of Environment prod: ") {
			t.Errorf("push = exit %d, %q", r.code, r.stderr)
		}
	})
	if n := f.uploads(); n != 0 {
		t.Errorf("the registry got %d writes, want none", n)
	}
}

// TestPushRunsTheOnlineStage: a push checks the Plugins of the Bundle as a
// Node activates them, under the plugins policy of its trust policy file,
// before it signs or uploads anything; --offline publishes without that.
func TestPushRunsTheOnlineStage(t *testing.T) {
	f := newOCIFixture(t, ociregistry.Options{})
	f.opts.pipelineFunc, f.trust = NewPipeline, trustFile(t, f.key, "revisions", "plugins")
	const plugins = "acme/plugins"
	repo, err := signing.NewRepository(signing.Reference{Registry: f.reg.Host(), Repository: plugins}, signing.RegistryOptions{RootCAs: f.reg.RootCAs()})
	if err != nil {
		t.Fatal(err)
	}
	// bundle returns a Bundle whose Plugin is a guest signed by key; result
	// tells one guest from the other.
	bundle := func(key *signingtest.Key, result int32, hostFunctions ...string) string {
		guest := ht.NewGuest(hostFunctions...)
		guest.Phase("rz_on_request_headers", nil, ht.I32Const(result))
		d := pluginartifact.Push(t.Context(), t, repo, guest.Encode(), pluginartifact.Options{Sign: key})
		files := simpleBundle()
		files["plugins.yaml"] = regexp.MustCompile(`image: .*`).ReplaceAllString(pluginDoc, "image: "+f.reg.Host()+"/"+plugins+"@"+d.Digest.String())
		return writeBundle(t, files)
	}
	sound, stranger, excess := bundle(f.key, 0), bundle(signingtest.NewKey(t), 1), bundle(f.key, 0, "request_header_set")
	before := f.uploads()

	for _, tc := range []struct{ name, dir, code string }{
		{"a Plugin nobody trusted signed", stranger, "RZ-CFG-033"},
		{"a Plugin that asks for more than its Capabilities", excess, "RZ-CFG-050"},
	} {
		r := execute(t, f.opts, nil, f.args(tc.dir, "prod", "prod")...)
		if r.code != command.ExitNegative || r.stdout != "" || !strings.Contains(r.stderr, " error "+tc.code+" Plugin/geo ") {
			t.Errorf("%s: push = exit %d, %q, %q, want 1 for %s", tc.name, r.code, r.stdout, r.stderr, tc.code)
		}
		r = execute(t, f.opts, nil, append(f.args(tc.dir, "prod", "prod"), "--output", "json")...)
		if r.code != command.ExitNegative || !strings.Contains(r.stdout, `"code": "`+tc.code+`"`) || strings.Contains(r.stdout, `"digest"`) {
			t.Errorf("%s: push --output json = exit %d, %s", tc.name, r.code, r.stdout)
		}
	}
	if n := f.uploads() - before; n != 0 {
		t.Errorf("the refused pushes made %d writes, want none", n)
	}

	f.push(t, sound, "prod", "prod")
	f.clk.Advance(time.Second)
	r := execute(t, f.opts, nil, append(f.args(excess, "prod", "prod"), "--offline")...)
	r.wantCode(t, "push --offline", command.ExitOK)
	if r.stderr != "" {
		t.Errorf("push --offline printed %q", r.stderr)
	}
}

// TestPushCredentials: a push reads its registry credential from
// --registry-auth-file and is refused without one.
func TestPushCredentials(t *testing.T) {
	f := newOCIFixture(t, ociregistry.Options{Auth: ociregistry.AuthBasic, Users: map[string]string{"ci": "s3cret"}})
	dir := writeBundle(t, simpleBundle())
	r := execute(t, f.opts, nil, f.args(dir, "prod", "prod")...)
	if r.code != command.ExitNoResult || !strings.Contains(r.stderr, "none are configured for "+f.reg.Host()) {
		t.Errorf("push without a credential = exit %d, %q", r.code, r.stderr)
	}
	auth := writeFile(t, "auth.json", `{"auths":{"`+f.reg.Host()+`":{"username":"ci","password":"s3cret"}}}`)
	execute(t, f.opts, nil, append(f.args(dir, "prod", "prod"), "--registry-auth-file", auth)...).wantCode(t, "push with a credential", command.ExitOK)
}

// TestPushStandardInput: DIR may be a one-file Bundle on standard input.
func TestPushStandardInput(t *testing.T) {
	f := newOCIFixture(t, ociregistry.Options{})
	dir := writeBundle(t, simpleBundle())
	rendered := run(t, "bundle", "render", dir, "--env", "prod", "--environments", f.envs).stdout
	r := execute(t, withStdin(f.opts, rendered), nil, f.args("-", "prod", "prod")...)
	r.wantCode(t, "push -", command.ExitOK)
	manifest := strings.TrimSpace(r.stdout[strings.LastIndex(r.stdout, "@")+1:])
	if p, want := f.pull(t, manifest, "prod"), build(t, dir, f.envs, "prod").Digest; p.Revision != want {
		t.Errorf("the push of the rendered Bundle holds Revision %s, want %s", p.Revision, want)
	}
}

// TestPushUsage: the forms a push refuses before it reads the Bundle or
// calls a registry.
func TestPushUsage(t *testing.T) {
	f := newOCIFixture(t, ociregistry.Options{})
	dir := writeBundle(t, simpleBundle())
	digest := "@sha256:" + strings.Repeat("a", 64)
	oci := func(more ...string) []string {
		return append([]string{dir, "--env", "prod", "--environments", f.envs, "--oci"}, more...)
	}
	for _, tc := range []struct {
		name  string
		args  []string
		usage bool
		want  string
	}{
		{"without --env", []string{dir, "--oci", f.ref("prod")}, true, "--env is required: a push renders one Environment"},
		{"--env without --environments", []string{dir, "--env", "prod", "--oci", f.ref("prod")}, true, "--env needs --environments"},
		{"neither --control nor --oci", []string{dir, "--env", "prod", "--environments", f.envs}, true, "one of --control, which sends the Bundle to Ruralz Control, and --oci is required"},
		{"--control beside --oci and a file", oci(f.ref("prod"), "--control", "https://control.example:8090"), true, "--control serves --env without --environments"},
		{"--key without --oci", []string{dir, "--env", "prod", "--environments", f.envs, "--key", f.keyF}, true, "--key serves --oci"},
		{"--offline without --oci", []string{dir, "--env", "prod", "--environments", f.envs, "--offline"}, true, "--offline serves --oci"},
		{"--trust-policy-file without --oci", []string{dir, "--env", "prod", "--environments", f.envs, "--trust-policy-file", f.trust}, true, "--trust-policy-file serves --oci"},
		{"an empty REFERENCE", oci(""), true, "REFERENCE: "},
		{"a REFERENCE without a tag", oci(f.reg.Host() + "/" + revisionRepo), true, "REFERENCE: signing: not an OCI artifact reference: "},
		{"a REFERENCE with a digest", oci(f.ref("prod") + digest), true, "a repository and a tag, without a digest"},
		{"--signing-config beside --key", oci(f.ref("prod"), "--key", f.keyF, "--signing-config", "x.json"), true, "--signing-config configures keyless signing"},
		{"no trust policy", oci(f.ref("prod"), "--key", f.keyF), false, "no trust policy can verify the signature: name a revisions policy with --trust-policy-file or RURALZ_TRUST_POLICY_FILE"},
		{
			"a trust policy of plugins alone", oci(f.ref("prod"), "--key", f.keyF, "--trust-policy-file", trustFile(t, f.key, "plugins")), false,
			"name a revisions policy",
		},
		{"a key file that is not there", oci(f.ref("prod"), "--key", filepath.Join(dir, "none.pem"), "--trust-policy-file", f.trust), false, "none.pem"},
		{"keyless without a token", oci(f.ref("prod"), "--trust-policy-file", f.trust), false, "no OIDC token for keyless signing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := execute(t, f.opts, nil, append([]string{"bundle", "push"}, tc.args...)...)
			if r.code != command.ExitNoResult || r.stdout != "" || !strings.Contains(r.stderr, tc.want) ||
				strings.Contains(r.stderr, "Run 'ruralz bundle push --help' for usage.") != tc.usage {
				t.Errorf("push = exit %d, %q, %q; want 2 naming %q, usage %v", r.code, r.stdout, r.stderr, tc.want, tc.usage)
			}
		})
	}
	if n := f.uploads(); n != 0 {
		t.Errorf("the registry got %d writes, want none", n)
	}
}

// TestDiffOCIRevision: an OCI side compares the Revision a push
// published, which its signature's Environment names.
func TestDiffOCIRevision(t *testing.T) {
	f := newOCIFixture(t, ociregistry.Options{})
	older, newer := writeBundle(t, simpleBundle()), writeBundle(t, fourSeconds())
	manifest := f.push(t, older, "staging", "staging")
	oci := "oci://" + f.reg.Host() + "/" + revisionRepo + "@" + manifest
	from, to := build(t, older, f.envs, "staging").Digest, build(t, newer, f.envs, "staging").Digest
	trust := []string{"--trust-policy-file", f.trust}

	r := execute(t, f.opts, nil, append([]string{"bundle", "diff", oci, newer, "--to-env", "staging", "--environments", f.envs}, trust...)...)
	r.wantCode(t, "diff OCI and directory", command.ExitNegative)
	if r.stderr != "" || !strings.HasPrefix(r.stdout, "ruralz bundle diff: "+from.Short()+" -> "+to.Short()+" (environment: staging)\n") {
		t.Errorf("diff = %q, %q", r.stdout, r.stderr)
	}
	r = execute(t, f.opts, nil, append([]string{"bundle", "diff", "--output", "json", older, oci, "--from-env", "staging", "--environments", f.envs}, trust...)...)
	r.wantCode(t, "diff directory and OCI", command.ExitOK)
	d := decodeDiff(t, r.stdout)
	if d.Env != "staging" || d.To["digest"] != from.String() || len(d.To) != 2 {
		t.Errorf("diff JSON to = %v in %q, want the revision and digest alone", d.To, d.Env)
	}

	t.Run("under the Environment its signature binds", func(t *testing.T) {
		execute(t, f.opts, nil, append([]string{"bundle", "diff", oci, oci, "--env", "staging"}, trust...)...).
			want(t, "diff --env staging", command.ExitOK, "ruralz bundle diff: "+from.Short()+" -> "+from.Short()+" (environment: staging)\n\n"+
				"0 resources changed: 0 added, 0 removed, 0 modified; 0 Route chains changed; impact: none\n", "")
	})
	t.Run("under another Environment", func(t *testing.T) {
		r := execute(t, f.opts, nil, append([]string{"bundle", "diff", "--output", "json", oci, oci, "--to-env", "prod"}, trust...)...)
		if r.code != command.ExitNoResult || !strings.HasPrefix(r.stderr, "to: "+oci+" error RZ-CFG-033: signing: no valid signature") || strings.Contains(r.stderr, "from: ") ||
			!strings.Contains(r.stdout, `"side": "to"`) {
			t.Errorf("diff = exit %d, %q, %q", r.code, r.stdout, r.stderr)
		}
	})
	t.Run("under a policy that trusts another key", func(t *testing.T) {
		r := execute(t, f.opts, nil, "bundle", "diff", oci, oci, "--trust-policy-file", trustFile(t, signingtest.NewKey(t), "revisions"))
		if r.code != command.ExitNoResult || !strings.HasPrefix(r.stderr, "from: "+oci+" error RZ-CFG-033: signing: no valid signature") {
			t.Errorf("diff = exit %d, %q, %q", r.code, r.stdout, r.stderr)
		}
	})
	t.Run("a Plugin artifact", func(t *testing.T) {
		d, err := f.reg.PutManifest(revisionRepo, "plugin", ociregistry.MediaTypeImageManifest,
			[]byte(`{"schemaVersion":2,"mediaType":"`+ociregistry.MediaTypeImageManifest+`","artifactType":"application/vnd.ruralz.plugin.v1","config":{},"layers":[]}`))
		if err != nil {
			t.Fatal(err)
		}
		plugin := "oci://" + f.reg.Host() + "/" + revisionRepo + "@" + d.Digest
		r := execute(t, f.opts, nil, append([]string{"bundle", "diff", plugin, oci}, trust...)...)
		if r.code != command.ExitNoResult || !strings.HasPrefix(r.stderr, "from: "+plugin+" error RZ-CFG-027: signing: the manifest is not an OCI Revision: ") {
			t.Errorf("diff = exit %d, %q, %q", r.code, r.stdout, r.stderr)
		}
	})
	t.Run("under a policy of mode off", func(t *testing.T) {
		off := writeFile(t, "trust.yaml", "revisions:\n  mode: \"off\"\n")
		r := execute(t, f.opts, nil, "bundle", "diff", oci, oci, "--trust-policy-file", off)
		warning := func(side string) string {
			return side + ": " + oci + ": warning: its signature is not checked: the revisions policy of " + off + " has mode off\n"
		}
		r.want(t, "diff", command.ExitOK, "ruralz bundle diff: "+from.Short()+" -> "+from.Short()+"\n\n"+
			"0 resources changed: 0 added, 0 removed, 0 modified; 0 Route chains changed; impact: none\n", warning("from")+warning("to"))
	})
	t.Run("a registry that does not hold it", func(t *testing.T) {
		gone := "oci://" + f.reg.Host() + "/" + revisionRepo + "@sha256:" + strings.Repeat("a", 64)
		r := execute(t, f.opts, nil, append([]string{"bundle", "diff", gone, oci}, trust...)...)
		if r.code != command.ExitNoResult || r.stdout != "" || !strings.HasPrefix(r.stderr, "ruralz bundle diff: FROM "+gone+": ") {
			t.Errorf("diff = exit %d, %q, %q", r.code, r.stdout, r.stderr)
		}
	})
}

// TestDiffOCIUsage: the OCI sides refused before any request.
func TestDiffOCIUsage(t *testing.T) {
	f := newOCIFixture(t, ociregistry.Options{})
	dir := writeBundle(t, simpleBundle())
	pinned := "oci://" + f.reg.Host() + "/" + revisionRepo + "@sha256:" + strings.Repeat("a", 64)
	for _, tc := range []struct {
		name  string
		args  []string
		usage bool
		want  string
	}{
		{"a tag", []string{"oci://" + f.ref("prod"), dir, "--trust-policy-file", f.trust}, true, "FROM oci://" + f.ref("prod") + ": an OCI Revision is named by the digest"},
		{"no repository", []string{dir, "OCI://registry.example", "--trust-policy-file", f.trust}, true, "TO OCI://registry.example: "},
		{"no trust policy", []string{pinned, dir}, false, "no trust policy can verify an OCI Revision: name a revisions policy with --trust-policy-file or RURALZ_TRUST_POLICY_FILE"},
		{"--env of the Bundle side without --environments", []string{pinned, dir, "--env", "prod", "--trust-policy-file", f.trust}, true, "--env needs --environments"},
		{"an empty Environment", []string{pinned, pinned, "--from-env", "", "--trust-policy-file", f.trust}, true, "--from-env needs an Environment name"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := execute(t, f.opts, nil, append([]string{"bundle", "diff"}, tc.args...)...)
			if r.code != command.ExitNoResult || r.stdout != "" || !strings.Contains(r.stderr, tc.want) ||
				strings.Contains(r.stderr, "Run 'ruralz bundle diff --help' for usage.") != tc.usage {
				t.Errorf("diff = exit %d, %q, %q; want 2 naming %q, usage %s", r.code, r.stdout, r.stderr, tc.want, strconv.FormatBool(tc.usage))
			}
		})
	}
	if n := len(f.reg.Requests()); n != 0 {
		t.Errorf("the registry got %d requests, want none", n)
	}
}
