// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package crd

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"maps"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/convert"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/loader"
	"github.com/ravindu-rev/ruralz/internal/config/profile"
	"github.com/ravindu-rev/ruralz/internal/config/render"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
	"github.com/ravindu-rev/ruralz/internal/kube"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Group is the API group of the CustomResourceDefinitions: Kubernetes
// refuses the Bundle's ruralz, a group without a dot
// (docs/architecture/02-configuration-model.md "Kubernetes mapping").
const Group = "ruralz.io"

// kind is a kind a CRD source reads, with its plural in
// deploy/crds/ruralz-crds.yaml.
type kind struct {
	name   v1alpha1.Kind
	plural string
}

// bundleKinds returns the namespaced kinds, which make up a Bundle.
func bundleKinds() []kind {
	return []kind{
		{v1alpha1.KindGateway, "gateways"},
		{v1alpha1.KindUpstream, "upstreams"},
		{v1alpha1.KindPlugin, "plugins"},
		{v1alpha1.KindPolicy, "policies"},
		{v1alpha1.KindConsumer, "consumers"},
		{v1alpha1.KindAIProvider, "aiproviders"},
		{v1alpha1.KindAIModel, "aimodels"},
		{v1alpha1.KindRoute, "routes"},
	}
}

// controlKinds returns the cluster-scoped kinds, which only Ruralz Control
// reads.
func controlKinds() []kind {
	return []kind{{v1alpha1.KindEnvironment, "environments"}, {v1alpha1.KindCluster, "clusters"}}
}

// Resources returns the ten kinds as the API server serves them to a CRD
// source, those of a namespace and those of the cluster. Each one's String is
// the name of its CustomResourceDefinition.
func Resources() (namespaced, cluster []kube.Resource) {
	for _, k := range bundleKinds() {
		namespaced = append(namespaced, k.resource())
	}
	for _, k := range controlKinds() {
		cluster = append(cluster, k.resource())
	}
	return namespaced, cluster
}

// resource returns the kind as the API server serves it, in the version it
// stores: the Bundle's version of the kind in the group of the
// CustomResourceDefinitions. Objects are read in no other version, so that a
// source does not depend on the conversion webhook, which the same replicas
// serve, and every release reads the same through an upgrade and back
// (docs/architecture/04-control-plane-and-gitops.md "CRD sources").
func (k kind) resource() kube.Resource {
	_, version, _ := strings.Cut(v1alpha1.APIVersion, "/")
	return kube.Resource{Group: Group, Version: version, Kind: string(k.name), Plural: k.plural}
}

// entry is an object of a set, translated to the Bundle form: only the
// group changes, and of its metadata the name, labels and annotations stay.
// It is immutable once a set holds it.
type entry struct {
	id diag.ResourceID
	// text is the resource as JSON, every number as the API server holds
	// it, and sum the SHA-256 of its RFC 8785 form: two objects with one
	// sum are one resource.
	text []byte
	sum  [sha256.Size]byte
	// obj is the object without what text holds.
	obj kube.Object
	// after is how many sets were taken before the object came to say what
	// it says: none of those holds it.
	after int
}

// newEntry translates o, an object of kind k.
func newEntry(k v1alpha1.Kind, o kube.Object) *entry {
	meta := map[string]any{"name": o.Name}
	if len(o.Labels) > 0 {
		meta["labels"] = o.Labels
	}
	if len(o.Annotations) > 0 {
		meta["annotations"] = o.Annotations
	}
	res := map[string]any{"apiVersion": v1alpha1.APIVersion, "kind": k, "metadata": meta}
	if o.Spec != nil {
		res["spec"] = json.RawMessage(authored(k, o.Spec))
	}
	text, err := json.Marshal(res)
	if err != nil {
		// A spec that is no JSON: the pipeline says so (RZ-CFG-001).
		text = o.Spec
	}
	e := &entry{id: diag.ResourceID{Kind: string(k), Name: o.Name}, text: text, obj: o}
	e.obj.Labels, e.obj.Annotations, e.obj.Spec = nil, nil, nil
	canon, err := signed.Canonical(json.RawMessage(text))
	if err != nil {
		// Nesting or a number no Revision holds, which the pipeline refuses
		// too; encoding/json's sorted form identifies the object as well.
		canon = text
	}
	e.sum = sha256.Sum256(canon)
	return e
}

// authored returns spec, which the API server holds for an object of kind k,
// as a Bundle says it. A server-side apply leaves null where it empties the
// spec, a map or a list with a key, or leaves such a list out
// (docs/architecture/02-configuration-model.md "Kubernetes mapping"): a field
// that is null is not there, and a spec that is null is {}.
//
// The one field of a kind that the definitions store without a schema keeps
// its nulls: the pipeline refuses them in the config of a Policy, and in the
// configSchema of a Plugin they can mean something. A spec that is no JSON
// stays for the pipeline as well.
func authored(k v1alpha1.Kind, spec []byte) []byte {
	if !bytes.Contains(spec, []byte("null")) || !json.Valid(spec) {
		return spec
	}
	var fields map[string]any
	dec := json.NewDecoder(bytes.NewReader(spec))
	dec.UseNumber()
	if err := dec.Decode(&fields); err != nil {
		return spec
	}
	free := map[v1alpha1.Kind]string{v1alpha1.KindPolicy: "config", v1alpha1.KindPlugin: "configSchema"}[k]
	content, ok := fields[free]
	delete(fields, free)
	dropNull(fields)
	if ok {
		fields[free] = content
	}
	if fields == nil {
		fields = map[string]any{}
	}
	out, err := json.Marshal(fields)
	if err != nil {
		return spec
	}
	return out
}

// dropNull removes every member that is null from v and from what v holds.
func dropNull(v any) {
	switch v := v.(type) {
	case map[string]any:
		maps.DeleteFunc(v, func(_ string, member any) bool { return member == nil })
		for _, member := range v {
			dropNull(member)
		}
	case []any:
		for _, e := range v {
			dropNull(e)
		}
	}
}

// with returns e as the API server holds it now, its content unchanged.
func (e *entry) with(o kube.Object) *entry {
	out := *e
	o.Labels, o.Annotations, o.Spec = nil, nil, nil
	out.obj = o
	return &out
}

// changed is when the object was last changed, as the API server recorded
// it: the newest change of any field manager, its creation without one.
func (e *entry) changed() time.Time {
	t := e.obj.Created
	for _, c := range e.obj.Changes {
		if c.Time.After(t) {
			t = c.Time
		}
	}
	return t
}

// condition returns the object's condition of a type.
func (e *entry) condition(typ string) (kube.Condition, bool) {
	for _, c := range e.obj.Conditions {
		if c.Type == typ {
			return c, true
		}
	}
	return kube.Condition{}, false
}

// path is where the object is in an assembled Bundle: the root file for a
// Gateway, which is declared nowhere else, else a file of its own.
func (e *entry) path() string {
	for _, k := range bundleKinds() {
		if string(k.name) == e.id.Kind && k.name != v1alpha1.KindGateway {
			return k.plural + "/" + e.id.Name + ".json"
		}
	}
	return loader.RootFile
}

// assemble returns a namespace's objects as the files of a Bundle. The
// root file is there without a Gateway too, and holds each one when there
// are more, so the pipeline counts them (RZ-CFG-016).
//
// The objects are read in the version the API server stores, whichever one
// their authors wrote them in, and the API server warns an author of a
// deprecated one. They are assembled in the newest one that conv serves, so
// that no build warns of what no author can change.
func assemble(ctx context.Context, entries []*entry, conv *convert.Registry) (Files, error) {
	files := make(Files, len(entries)+1)
	newest := conv.Newest()
	var root bytes.Buffer
	for _, e := range entries {
		text, p := e.text, e.path()
		if newest != v1alpha1.APIVersion {
			out, _, err := render.ConvertObject(ctx, text, newest, conv)
			if err != nil {
				return nil, err
			}
			// One that does not convert stays: the build says what it is.
			if out != nil {
				text = out
			}
		}
		if p != loader.RootFile {
			files[p] = text
			continue
		}
		text, err := yamlOf(ctx, text)
		if err != nil {
			return nil, err
		}
		if root.Len() > 0 {
			root.WriteString("---\n")
		}
		root.Write(text)
	}
	files[loader.RootFile] = root.Bytes()
	return files, nil
}

// yamlOf returns the JSON text of a resource as a YAML document with its
// ${VAR} expressions as they are: the root file is YAML. The error is
// ctx's.
func yamlOf(ctx context.Context, text []byte) ([]byte, error) {
	docs, _, err := profile.Parse(ctx, text, 0, loader.RootFile, profile.FormatJSON, profile.Options{})
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	if len(docs) != 1 || profile.EncodeWith(&out, []*tree.Node{docs[0].Root}, profile.EncodeOptions{Verbatim: true}) != nil {
		// What the profile refuses in JSON it refuses in the flow style of
		// YAML, with the same code.
		return append(bytes.Clone(text), '\n'), nil //nolint:nilerr // the build of the text reports it.
	}
	return out.Bytes(), nil
}
