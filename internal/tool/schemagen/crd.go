// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/config/convert"
	"github.com/ravindu-rev/ruralz/internal/config/profile"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
	"github.com/ravindu-rev/ruralz/internal/milestone"
)

const (
	// crdFile holds the CustomResourceDefinitions of the ten kinds, and
	// checksFile the checks of the rendered view they do not hold. The
	// second is Markdown, so kubectl applying the directory passes it over.
	crdFile    = "ruralz-crds.yaml"
	checksFile = "control-only-checks.md"

	// bundleGroup and crdGroup are the two spellings of the API group: a
	// CustomResourceDefinition group needs a dot
	// (docs/architecture/02-configuration-model.md, "Kubernetes mapping").
	bundleGroup = "ruralz"
	crdGroup    = "ruralz.io"
	crdCategory = "ruralz"
)

// crdKind is what a CustomResourceDefinition says of a kind beside its
// schema.
type crdKind struct {
	plural, short string
	// cluster is set for a kind that belongs to the control plane and not
	// to one namespace's Bundle.
	cluster bool
	// columns are the printer columns before the conditions.
	columns []crdColumn
}

// crdColumn is one additionalPrinterColumns entry.
type crdColumn struct {
	name, kind, path string
}

// crdKinds returns the names, scope and printer columns of every kind
// (docs/adr/0016-kubernetes-helm-and-crds.md): short names are "rz" plus
// the lower-case kind, except rzgw and rzenv.
func crdKinds() map[string]crdKind {
	return map[string]crdKind{
		"Gateway":    {plural: "gateways", short: "rzgw"},
		"Upstream":   {plural: "upstreams", short: "rzupstream", columns: []crdColumn{{"Protocol", "string", ".spec.protocol"}}},
		"Plugin":     {plural: "plugins", short: "rzplugin", columns: []crdColumn{{"Image", "string", ".spec.image"}}},
		"Policy":     {plural: "policies", short: "rzpolicy", columns: []crdColumn{{"Type", "string", ".spec.type"}}},
		"Consumer":   {plural: "consumers", short: "rzconsumer", columns: []crdColumn{{"Tier", "string", ".spec.tier"}}},
		"AIProvider": {plural: "aiproviders", short: "rzaiprovider", columns: []crdColumn{{"Dialect", "string", ".spec.dialect"}}},
		"AIModel":    {plural: "aimodels", short: "rzaimodel", columns: []crdColumn{{"Strategy", "string", ".spec.strategy"}}},
		"Route":      {plural: "routes", short: "rzroute"},
		"Environment": {plural: "environments", short: "rzenv", cluster: true, columns: []crdColumn{
			{"From", "string", ".spec.promotion.from"}, {"Approval", "boolean", ".spec.promotion.requireApproval"},
		}},
		"Cluster": {plural: "clusters", short: "rzcluster", cluster: true, columns: []crdColumn{
			{"Environment", "string", ".spec.environment"}, {"Strategy", "string", ".spec.rollout.strategy"},
		}},
	}
}

// conditionColumns close the printer columns of every kind.
func conditionColumns() []crdColumn {
	return []crdColumn{
		{"Accepted", "string", `.status.conditions[?(@.type=="Accepted")].status`},
		{"Programmed", "string", `.status.conditions[?(@.type=="Programmed")].status`},
		{"Age", "date", ".metadata.creationTimestamp"},
	}
}

// definedVersion is one apiVersion the definitions serve.
type definedVersion struct {
	// view is its rendered view.
	view []byte
	// storage is set for the one version the API server stores objects in.
	storage bool
	// hub is set for the hub's version, whose schema levels a Revision has
	// (docs/architecture/02-configuration-model.md "Version skew").
	hub bool
	// notice announces the version's removal; nil while it is not
	// deprecated.
	notice *convert.Notice
}

// definedVersions returns the apiVersions that release serves, oldest first,
// each from the source package beside src, the directory of the hub's
// version. So the definitions serve what a Bundle may name
// (internal/config/convert), and a milestone that exits adds a version to
// both.
//
// Objects are stored in one of them, the newest that may be (version.storable).
func definedVersions(src string, release milestone.Serving) ([]definedVersion, error) {
	served := slices.DeleteFunc(versions(), func(v version) bool { return !release.Serves(convert.Planned(v.apiVersion)) })
	stored := storageVersion(served)
	var out []definedVersion
	for _, v := range served {
		in, err := readInput(filepath.Join(src, "..", v.name))
		if err != nil {
			return nil, err
		}
		view, err := generate(in, rendered)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", v.apiVersion, err)
		}
		d := definedVersion{view: view, storage: v.apiVersion == stored, hub: v.hub}
		if n, ok := convert.Deprecated(v.apiVersion); ok {
			d.notice = &n
		}
		out = append(out, d)
	}
	return out, nil
}

// storageVersion returns the apiVersion of served, oldest first, that objects
// are stored in: a version that a release adds is stored no earlier than in the
// next minor. "" for none.
func storageVersion(served []version) string {
	for _, v := range slices.Backward(served) {
		if v.storable {
			return v.apiVersion
		}
	}
	return ""
}

// definedView is what the definitions read of a rendered view.
type definedView struct {
	// version is the version part of the view's apiVersion.
	version string
	kinds   []string
	defs    map[string]any
}

// readView decodes the rendered view of a version.
func readView(view []byte) (definedView, error) {
	var root struct {
		Properties struct {
			APIVersion struct {
				Const string `json:"const"`
			} `json:"apiVersion"`
			Kind struct {
				Enum []string `json:"enum"`
			} `json:"kind"`
		} `json:"properties"`
		Defs map[string]any `json:"$defs"`
	}
	dec := json.NewDecoder(bytes.NewReader(view))
	dec.UseNumber()
	if err := dec.Decode(&root); err != nil {
		return definedView{}, err
	}
	group, version, ok := strings.Cut(root.Properties.APIVersion.Const, "/")
	if !ok || group != bundleGroup {
		return definedView{}, fmt.Errorf("the view's apiVersion %q is not %s/<version>", root.Properties.APIVersion.Const, bundleGroup)
	}
	return definedView{version: version, kinds: root.Properties.Kind.Enum, defs: root.Defs}, nil
}

// crds writes the CustomResourceDefinitions of the kinds of the rendered
// views, one YAML document per kind in the views' order with one entry per
// version, and the list of the checks only Ruralz Control runs.
func crds(served []definedVersion) (manifests, list []byte, err error) {
	views := make([]definedView, 0, len(served))
	storage := 0
	for _, s := range served {
		v, err := readView(s.view)
		if err != nil {
			return nil, nil, err
		}
		for _, other := range views {
			if other.version == v.version {
				return nil, nil, fmt.Errorf("two views of %s/%s", bundleGroup, v.version)
			}
			if !slices.Equal(other.kinds, v.kinds) {
				return nil, nil, fmt.Errorf("%[1]s/%[2]s has the kinds %[3]v and %[1]s/%[4]s has %[5]v", bundleGroup, other.version, other.kinds, v.version, v.kinds)
			}
		}
		if s.storage {
			storage++
		}
		views = append(views, v)
	}
	if storage != 1 {
		return nil, nil, fmt.Errorf("%d of %d versions are the storage version, want 1", storage, len(served))
	}
	kinds := crdKinds()
	found := &checks{}
	var docs []*tree.Node
	for _, kind := range views[0].kinds {
		k, ok := kinds[kind]
		if !ok {
			return nil, nil, fmt.Errorf("the kind %s has no CustomResourceDefinition names", kind)
		}
		delete(kinds, kind)
		entries := make([]any, len(views))
		for i, v := range views {
			// The API server bounds the cost of the rules per version, so each
			// starts from none.
			l := &lowering{defs: v.defs, checks: found}
			if served[i].hub { //nolint:gosec // G602: views has one of each of served.
				l.levels = bundleGroup + "/" + v.version
			}
			schema, err := l.resource(kind, v.version)
			if err != nil {
				return nil, nil, fmt.Errorf("%s/%s: %w", bundleGroup, v.version, err)
			}
			if entries[i], err = crdVersion(kind, k, v.version, served[i], schema); err != nil { //nolint:gosec // G602: views has one of each of served.
				return nil, nil, err
			}
		}
		doc, err := yamlNode(crd(kind, k, entries))
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %w", kind, err)
		}
		docs = append(docs, doc)
	}
	if len(kinds) > 0 {
		return nil, nil, fmt.Errorf("the rendered view has no kind %s", strings.Join(sortedKeys(kinds), ", "))
	}
	var out bytes.Buffer
	out.WriteString(crdHeader)
	if len(views) > 1 {
		out.WriteString(conversionNote)
	}
	out.WriteString("---\n")
	if err := profile.EncodeWith(&out, docs, profile.EncodeOptions{Verbatim: true, YAML11: true}); err != nil {
		return nil, nil, err
	}
	return out.Bytes(), found.markdown(), nil
}

const crdHeader = `# Copyright 2026 Revington
# SPDX-License-Identifier: Apache-2.0
#
# Code generated by schemagen from the rendered view of the configuration
# schema. DO NOT EDIT. Regenerate with "go generate ./pkg/config/v1alpha1".
`

// conversionNote says, in a file of several versions, who names the
// conversion webhook.
const conversionNote = `#
# spec.conversion is left out, which keeps what a definition in the cluster
# says: the leader of Ruralz Control names its conversion webhook there.
`

// maxWarning is the longest deprecationWarning the API server takes, in
// bytes.
const maxWarning = 256

// crdVersion returns the entry of one version of a kind around its schema.
func crdVersion(kind string, k crdKind, version string, d definedVersion, schema map[string]any) (map[string]any, error) {
	var columns []any
	for _, c := range append(append([]crdColumn{}, k.columns...), conditionColumns()...) {
		columns = append(columns, map[string]any{"name": c.name, "type": c.kind, "jsonPath": c.path})
	}
	entry := map[string]any{
		"name": version, "served": true, "storage": d.storage,
		"subresources":             map[string]any{"status": map[string]any{}},
		"additionalPrinterColumns": columns,
		"schema":                   map[string]any{"openAPIV3Schema": schema},
	}
	if d.notice != nil {
		// The API server gives the text to whoever names the version, as
		// Ruralz gives RZ-CFG-025 to the author of a Bundle.
		text := fmt.Sprintf("%s/%s %s is deprecated and is removed in %s", crdGroup, version, kind, d.notice.Removal)
		if to, ok := strings.CutPrefix(d.notice.Replacement, bundleGroup+"/"); ok {
			text += fmt.Sprintf("; use %s/%s", crdGroup, to)
		}
		if len(text) > maxWarning {
			return nil, fmt.Errorf("%s: the deprecation warning of %s/%s has %d bytes, over the API server's limit of %d", kind, crdGroup, version, len(text), maxWarning)
		}
		entry["deprecated"], entry["deprecationWarning"] = true, text
	}
	return entry, nil
}

// crd returns the CustomResourceDefinition of a kind around the entries of
// its versions.
//
// One version needs no conversion, and the definition says so. With several,
// it leaves spec.conversion out: a file cannot know the Service and the CA
// bundle of a release's conversion webhook, which the leader of Ruralz
// Control writes (docs/architecture/04-control-plane-and-gitops.md
// "Conversion webhook"), and an apply keeps what the file does not name. A
// definition that nobody wrote it to converts by the apiVersion alone, which
// is what the webhook does while the versions hold the same fields.
func crd(kind string, k crdKind, versions []any) map[string]any {
	scope := "Namespaced"
	if k.cluster {
		scope = "Cluster"
	}
	spec := map[string]any{
		"group": crdGroup,
		"names": map[string]any{
			"kind": kind, "listKind": kind + "List", "plural": k.plural, "singular": strings.ToLower(kind),
			"shortNames": []any{k.short}, "categories": []any{crdCategory},
		},
		"scope":    scope,
		"versions": versions,
	}
	if len(versions) == 1 {
		spec["conversion"] = map[string]any{"strategy": "None"}
	}
	return map[string]any{
		"apiVersion": "apiextensions.k8s.io/v1",
		"kind":       "CustomResourceDefinition",
		"metadata":   map[string]any{"name": k.plural + "." + crdGroup},
		"spec":       spec,
	}
}

// resource lowers the envelope of a kind. The API server owns apiVersion,
// kind and metadata, of which a schema may constrain only the name.
func (l *lowering) resource(kind, version string) (map[string]any, error) {
	def, _ := l.defs[kind].(map[string]any)
	props, _ := def["properties"].(map[string]any)
	spec, _ := props["spec"].(map[string]any)
	meta, _ := props["metadata"].(map[string]any)
	if spec == nil || meta == nil {
		return nil, fmt.Errorf("the rendered view has no definition %s with metadata and a spec", kind)
	}
	lowered, err := l.value(spec, kind+".spec", 1)
	if err != nil {
		return nil, err
	}
	if err := applySpec(lowered, kind+".spec"); err != nil {
		return nil, err
	}
	object, err := l.inline(meta)
	if err != nil {
		return nil, fmt.Errorf("%s.metadata: %w", kind, err)
	}
	l.inside = nil
	fields, _ := object["properties"].(map[string]any)
	nameField, _ := fields["name"].(map[string]any)
	if nameField == nil {
		return nil, fmt.Errorf("%s.metadata has no name", kind)
	}
	name, err := l.value(nameField, kind+".metadata.name", 1)
	if err != nil {
		return nil, err
	}
	str := func(description string) map[string]any {
		return map[string]any{"type": "string", "description": description}
	}
	return map[string]any{
		"type":        "object",
		"description": def["description"],
		"required":    []any{"spec"},
		"properties": map[string]any{
			"apiVersion": str("The API version, " + crdGroup + "/" + version + "."),
			"kind":       str("The kind, " + kind + "."),
			"metadata":   map[string]any{"type": "object", "properties": map[string]any{"name": name}},
			"spec":       lowered,
			"status":     statusSchema(),
		},
	}, nil
}

// statusSchema is the status subresource of every kind: the conditions
// Ruralz Control writes, in the shape of the Kubernetes Condition type
// (docs/architecture/02-configuration-model.md, "Status conditions in the
// CRD path").
func statusSchema() map[string]any {
	return map[string]any{
		"type":        "object",
		"description": "What Ruralz Control made of the object. Only Ruralz Control writes it.",
		"properties": map[string]any{
			"conditions": map[string]any{
				"type":        "array",
				"description": "The conditions Accepted, ResolvedRefs and Programmed.",
				"items": map[string]any{
					"type":     "object",
					"required": []any{"lastTransitionTime", "message", "reason", "status", "type"},
					"properties": map[string]any{
						"type": map[string]any{
							"type": "string", "maxLength": json.Number("316"),
							"description": "The condition: Accepted, ResolvedRefs or Programmed.",
						},
						"status": map[string]any{
							"type": "string", "enum": []any{"True", "False", "Unknown"},
							"description": "Whether the condition holds.",
						},
						"reason": map[string]any{
							"type": "string", "minLength": json.Number("1"), "maxLength": json.Number("1024"),
							"pattern":     "^[A-Za-z]([A-Za-z0-9_,:]*[A-Za-z0-9_])?$",
							"description": "Why, as one word a program can match.",
						},
						"message": map[string]any{
							"type": "string", "maxLength": json.Number("32768"),
							"description": "Why, for a reader: the RZ code and text of the first diagnostics, or the state of the Rollout.",
						},
						"observedGeneration": map[string]any{
							"type": "integer", "format": "int64", "minimum": json.Number("0"),
							"description": "The metadata.generation of the object the condition describes.",
						},
						"lastTransitionTime": map[string]any{
							"type": "string", "format": "date-time",
							"description": "When the status last changed.",
						},
					},
				},
				"x-kubernetes-list-type":     "map",
				"x-kubernetes-list-map-keys": []any{"type"},
			},
		},
	}
}

// yamlNode converts a JSON value to the tree the YAML encoder writes, with
// sorted keys.
func yamlNode(v any) (*tree.Node, error) {
	switch v := v.(type) {
	case map[string]any:
		n := &tree.Node{Kind: tree.KindMap}
		for _, k := range sortedKeys(v) {
			child, err := yamlNode(v[k])
			if err != nil {
				return nil, fmt.Errorf("%s: %w", k, err)
			}
			n.Members = append(n.Members, tree.Member{Key: k, Value: child})
		}
		return n, nil
	case []any:
		n := &tree.Node{Kind: tree.KindList}
		for _, e := range v {
			child, err := yamlNode(e)
			if err != nil {
				return nil, err
			}
			n.Items = append(n.Items, child)
		}
		return n, nil
	case string:
		return &tree.Node{Kind: tree.KindString, Text: v}, nil
	case bool:
		return &tree.Node{Kind: tree.KindBool, Bool: v}, nil
	case json.Number:
		if strings.ContainsAny(v.String(), ".eE") {
			return &tree.Node{Kind: tree.KindFloat, Text: v.String()}, nil
		}
		return &tree.Node{Kind: tree.KindInt, Text: v.String()}, nil
	case nil:
		return nil, errors.New("a null has no place in a CustomResourceDefinition")
	default:
		return nil, fmt.Errorf("a %T has no YAML form", v)
	}
}

// markdown writes the control-only list: the checks the generator found in
// the rendered view, those with one reason together, then the ones no
// schema states.
func (c *checks) markdown() []byte {
	var b strings.Builder
	b.WriteString(checksHeader)
	rows := slices.Clone(c.rows)
	slices.SortStableFunc(rows, func(x, y *check) int {
		return cmp.Or(strings.Compare(x.why, y.why), strings.Compare(x.what, y.what))
	})
	for _, r := range rows {
		fmt.Fprintf(&b, "| %s | %s | %s |\n", cell(r.what), cell("`"+strings.Join(r.fields, "`, `")+"`"), cell(r.why))
	}
	b.WriteString("| Every semantic check of the [configuration model](../../docs/architecture/02-configuration-model.md#semantic-validation) | " +
		"Every kind | They read the whole Bundle, or the content of a document or an expression |\n")
	return []byte(b.String())
}

// cell escapes text for one cell of a Markdown table.
func cell(s string) string { return strings.ReplaceAll(s, "|", `\|`) }

const checksHeader = `<!-- Code generated by schemagen from the rendered view of the configuration schema. DO NOT EDIT. -->

# Checks only Ruralz Control runs

The API server stores an object that passes the structural schema and the ` + "`x-kubernetes-validations`" + ` rules of ` + "`" + crdFile + "`" + `. Ruralz Control runs the checks below once it reads the object, and reports a failed one as a [status condition](../../docs/architecture/02-configuration-model.md#status-conditions-in-the-crd-path).

| Check | Fields | Why the API server cannot run it |
|---|---|---|
`
