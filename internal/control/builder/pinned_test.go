// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package builder

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/pinned"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/control/sourcetree"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor/descriptortest"
)

// pinnedImage is an image the Bundles of the tests pin.
const pinnedImage = "GHCR.example/acme/cart:2.1@sha256:3333333333333333333333333333333333333333333333333333333333333333"

// pinning returns a grpc Upstream whose descriptors pin pins.
func pinning(name, pin string) string {
	return "apiVersion: ruralz/v1alpha1\nkind: Upstream\nmetadata: {name: " + name + "}\nspec:\n  protocol: grpc\n  endpoints: [{address: \"" + name + ":9090\"}]\n  grpc: {descriptors: " + pin + "}\n"
}

// pinOf returns the pin of the file at path that holds content.
func pinOf(path, content string) string {
	return "{file: " + path + ", digest: \"" + controlstore.Sum([]byte(content)).String() + "\"}"
}

// reasons returns the reasons of the conditions Accepted and ResolvedRefs that
// the findings of a build give.
func reasons(t *testing.T, b fleet.Build) string {
	t.Helper()
	conditions, err := fleet.SpecConditions(b.Diagnostics)
	if err != nil || len(conditions) != 2 {
		t.Fatalf("SpecConditions = %+v, %v", conditions, err)
	}
	return conditions[0].Reason + " " + conditions[1].Reason
}

// unresolved is reasons of a build whose content is not what its pins say.
const unresolved = fleet.ConditionAccepted + " " + fleet.ReasonRefNotFound

// record returns the record of a Revision of Environment prod.
func (r *rig) record(t *testing.T, d controlstore.Digest) controlstore.RevisionRecord {
	t.Helper()
	var rec controlstore.RevisionRecord
	r.see(t, func(v controlstore.View) error {
		rec, _ = v.Revision("prod", d)
		return nil
	})
	return rec
}

// TestPinnedFiles records what a Revision pins beside it: one object per
// distinct digest, whichever paths and resources pin it, which its record
// names with its size, while the source files keep only what no object of its
// own holds. A file that only the overlay of another Environment names is in
// neither, so no reader of either sees it, whatever its pin says. A comparison
// of recorded Revisions needs none of them.
func TestPinnedFiles(t *testing.T) {
	r := newRig(t)
	const secret = "TOKEN=canary"
	cart, stock := descriptortest.Named("cart"), descriptortest.Named("stock")
	files := shop(map[string]string{
		"grpc.yaml": strings.Join([]string{
			pinning("cart", pinOf("pb/cart.pb", cart)), pinning("cart-eu", pinOf("pb/cart.pb", cart)),
			pinning("cart-us", pinOf("pb/us/cart.pb", cart)), pinning("stock", pinOf("pb/stock.pb", stock)),
		}, "---\n"),
		"pb/cart.pb": cart, "pb/us/cart.pb": cart, "pb/stock.pb": stock, "pb/unused.pb": "nothing pins it",
		"overlays/staging/grpc.yaml": pinning("cart", pinOf(".env", "a guess")) + "---\n" + pinning("stock", pinOf(".env", secret)), ".env": secret,
	})
	one := r.mustBuild(t, prod(), "c1", files)
	rec := r.record(t, one.Digest)
	want := []controlstore.Digest{controlstore.Sum([]byte(cart)), controlstore.Sum([]byte(stock))}
	slices.SortFunc(want, func(a, b controlstore.Digest) int { return slices.Compare(a[:], b[:]) })
	if !slices.Equal(rec.Pinned, want) {
		t.Errorf("the record names %v, want each distinct file once: %v", rec.Pinned, want)
	}
	sizes := map[string]int64{controlstore.Sum([]byte(cart)).String(): int64(len(cart)), controlstore.Sum([]byte(stock)).String(): int64(len(stock))}
	if got := r.meta(t, one.Digest).PinnedBytes; !maps.Equal(got, sizes) {
		t.Errorf("the record has the sizes %v, want %v", got, sizes)
	}
	for _, data := range []string{cart, stock} {
		o, err := r.store.Content(t.Context(), controlstore.Sum([]byte(data)))
		if err != nil || o.Kind != controlstore.KindPinned || o.Format != pinned.Format || string(o.Data) != data {
			t.Errorf("the pinned file is stored as %+v, %v", o, err)
		}
	}
	source, err := r.store.Content(t.Context(), rec.Source)
	if err != nil {
		t.Fatal(err)
	}
	kept, err := sourcetree.Decode(source.Data)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, f := range kept.Files() {
		names = append(names, f.Path)
	}
	if got := strings.Join(names, " "); got != "grpc.yaml overlays/production/route.yaml overlays/staging/grpc.yaml routes.yaml ruralz.yaml upstreams.yaml" {
		t.Errorf("the source files kept are %s", got)
	}
	if r.store.HasContent(controlstore.Sum([]byte(secret))) {
		t.Error("the content store holds a file that no Revision pins")
	}

	newer := descriptortest.Named("cart, changed")
	files["pb/cart.pb"] = newer
	files["grpc.yaml"] = strings.ReplaceAll(files["grpc.yaml"], pinOf("pb/cart.pb", cart), pinOf("pb/cart.pb", newer))
	two := r.mustBuild(t, prod(), "c2", files)
	if two.Digest == one.Digest || len(r.record(t, two.Digest).Pinned) != 3 {
		t.Errorf("changed content gave Revision %s with the files %v", two.Digest, r.record(t, two.Digest).Pinned)
	}
	b, err := r.Diff(t.Context(), Recorded{"prod", one.Digest}, Recorded{"prod", two.Digest})
	if err != nil || strings.Count(string(b), `"to": "`+controlstore.Sum([]byte(newer)).String()+`"`) != 2 || !strings.Contains(string(b), `"changed": 2`) {
		t.Errorf("Diff = %s, %v, want the pins of cart and cart-eu", b, err)
	}
}

// TestPinnedFindings fails a build whose pinned files are not what the
// Bundle says, at the pin's field, for every kind of source: nothing is
// recorded but the build, and since no later read of the same files gives
// another answer it is not tried again. The resource is accepted, and its
// reference is one that does not resolve.
func TestPinnedFindings(t *testing.T) {
	cart := descriptortest.Named("cart")
	crd := fleet.Source{Kind: fleet.SourceCRD, Name: "shop/edge", Ref: "sha256:bb", Time: testTime()}
	for _, tt := range []struct {
		name    string
		file    string
		source  fleet.Source
		code    string
		message string
	}{
		{"changed after its pin was written", cart + " and more", commit("c1"), hub.CodePinnedDigest, `file \"pb/cart.pb\" has the digest ` + controlstore.Sum([]byte(cart+" and more")).String()},
		{"missing", "", commit("c1"), hub.CodePinnedContent, `file \"pb/cart.pb\" is not in the Bundle`},
		{"of custom resources", cart, crd, hub.CodePinnedContent, `file \"pb/cart.pb\" cannot be read: a Bundle of Kubernetes custom resources has no files of its own`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := newRig(t)
			files := shop(map[string]string{"grpc.yaml": pinning("cart", pinOf("pb/cart.pb", cart)), "pb/cart.pb": tt.file})
			b, err := r.Build(t.Context(), prod(), Change{Files: tree(t, files), Source: tt.source})
			if err != nil || b.Succeeded() || b.Code != tt.code || b.Retry {
				t.Fatalf("Build = %+v, %v, want %s without a retry", b, err, tt.code)
			}
			if got := reasons(t, b); got != unresolved {
				t.Errorf("the conditions have the reasons %s, want %s", got, unresolved)
			}
			for _, want := range []string{tt.message, `"file":"grpc.yaml","line":7,"column":23`, `"path":["spec","grpc","descriptors"]`} {
				if !strings.Contains(string(b.Diagnostics), want) {
					t.Errorf("the diagnostics %s lack %s", b.Diagnostics, want)
				}
			}
			if r.store.HasContent(controlstore.Sum([]byte(cart))) {
				t.Error("a failed build stored a pinned file")
			}
		})
	}
}

// imagesFake answers the fetches of pinned images.
type imagesFake struct {
	data    string
	err     error
	fetched []string
}

func (f *imagesFake) Fetch(_ context.Context, image string, _ int64) ([]byte, error) {
	f.fetched = append(f.fetched, image)
	return []byte(f.data), f.err
}

// TestPinnedImages fetches a pinned image with the online check, once for
// all that pin it, and names it in the record with its signers as every
// artifact, and with its size. An image nobody can vouch for fails the build
// with RZ-CFG-063, which is audited for each resource that pins it; like any
// failure of the online check that one is tried again, and so is one of another
// digest, RZ-CFG-027: each is a reference that does not resolve. One that
// passes the source limit is RZ-CFG-001 and stays that, so it is not. A preview
// without the online check fetches nothing.
func TestPinnedImages(t *testing.T) {
	images := &imagesFake{data: descriptortest.Named("cart")}
	named := "ghcr.example/acme/cart@" + strings.SplitN(pinnedImage, "@", 2)[1]
	r := newRig(t, func(_ *rig, o *Options) {
		o.PinnedImages = images
		o.Signatures = func(artifact string) (fleet.ArtifactSignature, bool) {
			return fleet.ArtifactSignature{Signers: []string{"key sha256:ab"}}, artifact == named
		}
	})
	pin := `{image: "` + pinnedImage + `"}`
	files := shop(map[string]string{"grpc.yaml": pinning("cart", pin) + "---\n" + pinning("cart-eu", pin)})
	if p, err := r.Preview(t.Context(), prod(), tree(t, files), false); err != nil || !p.Succeeded() || len(images.fetched) != 0 {
		t.Errorf("Preview without the online check = %+v, %v after the fetches %q", p, err, images.fetched)
	}
	b := r.mustBuild(t, prod(), "c1", files)
	if !slices.Equal(images.fetched, []string{pinnedImage}) {
		t.Errorf("the build fetched %q, want the image once", images.fetched)
	}
	meta := r.meta(t, b.Digest)
	if !slices.Equal(meta.Artifacts, []string{named}) || len(meta.Signatures) != 1 || meta.Signatures[0].Artifact != named || len(r.record(t, b.Digest).Pinned) != 0 {
		t.Errorf("the record names the artifacts %v with the signatures %+v", meta.Artifacts, meta.Signatures)
	}
	if want := map[string]int64{strings.Replace(pinnedImage, ":2.1@", "@", 1): int64(len(images.data))}; !maps.Equal(meta.PinnedBytes, want) {
		t.Errorf("the record has the sizes %v, want %v", meta.PinnedBytes, want)
	}
	for name, tt := range map[string]struct {
		err     error
		code    string
		retry   bool
		reasons string
	}{
		"no answer":      {errors.New("dial tcp: connection refused"), hub.CodePinnedContent, true, unresolved},
		"no signature":   {errcode.Wrap(hub.CodePinnedContent, errcode.Errorf(hub.CodePluginSignature, "no Sigstore bundle referrer")), hub.CodePinnedContent, true, unresolved},
		"another digest": {errcode.Errorf(hub.CodePinnedDigest, "the layer does not hash to its digest"), hub.CodePinnedDigest, true, unresolved},
		"past the limit": {errcode.Errorf(hub.CodePinnedLimit, "the layer has more bytes"), hub.CodePinnedLimit, false, fleet.ReasonInvalidSpec + " " + fleet.ReasonNotChecked},
	} {
		images.err = tt.err
		b, err := r.Build(t.Context(), prod(), Change{Files: tree(t, files), Source: commit("of " + name)})
		if err != nil || b.Code != tt.code || b.Retry != tt.retry {
			t.Errorf("%s: Build = %+v, %v, want %s and another try %t", name, b, err, tt.code, tt.retry)
		}
		if got := reasons(t, b); got != tt.reasons {
			t.Errorf("%s: the conditions have the reasons %s, want %s", name, got, tt.reasons)
		}
	}
	failed := slices.DeleteFunc(r.audits(t), func(e string) bool { return !strings.Contains(e, "signature.failed") })
	if of := " of Environment prod at commit of no signature"; len(failed) != 2 || !strings.HasSuffix(failed[0], "|Upstream cart"+of) || !strings.HasSuffix(failed[1], "|Upstream cart-eu"+of) {
		t.Errorf("the audit log has the failed signatures %q, want one of each Upstream", failed)
	}
}

// TestPushPinnedFiles records a pushed Bundle with the files it pins when it
// renders to the digest the push names, and refuses one whose pinned file is
// another.
func TestPushPinnedFiles(t *testing.T) {
	r := newRig(t)
	cart := descriptortest.Named("cart")
	files := shop(map[string]string{"grpc.yaml": pinning("cart", pinOf("pb/cart.pb", cart)), "pb/cart.pb": cart})
	want := r.digest(t, files)
	b, err := r.Push(t.Context(), prod(), pushed(t, files), want)
	if err != nil || b.Digest != want || !slices.Equal(r.record(t, want).Pinned, []controlstore.Digest{controlstore.Sum([]byte(cart))}) {
		t.Errorf("Push = %+v, %v", b, err)
	}
	files["pb/cart.pb"] = "another"
	if _, err := r.Push(t.Context(), prod(), pushed(t, files), want); codeOf(err) != hub.CodePinnedDigest || !strings.Contains(err.Error(), "pb/cart.pb") {
		t.Errorf("Push of another file = %v, want RZ-CFG-027 that names it", err)
	}
}
