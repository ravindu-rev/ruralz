// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package kubeapi

import (
	"cmp"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
)

// Definitions is the resource of the CustomResourceDefinitions.
const Definitions = "customresourcedefinitions"

const (
	definitionsGroup   = "apiextensions.k8s.io"
	definitionsVersion = definitionsGroup + "/v1"
	definitionKind     = "CustomResourceDefinition"
	// lastApplied is the annotation in which "kubectl apply" keeps what it
	// applied.
	lastApplied = "kubectl.kubernetes.io/last-applied-configuration"
)

// How is a way in which kubectl changes a definition.
type How int

const (
	// ClientSide is "kubectl apply": what the file says is set, what the file
	// applied before said and this one does not is gone, and the rest stays.
	ClientSide How = iota
	// ServerSide is "kubectl apply --server-side", which another manager's
	// field with another value refuses.
	ServerSide
	// Forced is ServerSide with --force-conflicts.
	Forced
	// Replace is "kubectl replace": the definition is what the file says.
	Replace
	// Merge is "kubectl patch --type=merge" of a definition that is there:
	// what the patch says is set, what it says is null is gone, whoever owns
	// it, and the rest stays.
	Merge
)

// definition is what the server reads of a CustomResourceDefinition.
type definition struct {
	Spec struct {
		Group string
		Names struct{ Kind, Plural string }
		Scope string
		// Versions are the versions; one of them is stored.
		Versions []struct {
			Name            string
			Served, Storage bool
		}
		Conversion *conversion
	}
	Status struct{ StoredVersions []string }
}

// conversion is a definition's spec.conversion.
type conversion struct {
	Strategy string
	Webhook  *struct {
		ClientConfig *struct {
			URL     *string
			Service *struct {
				Namespace, Name string
				Path            *string
				Port            *int
			}
			CABundle []byte
		}
		ConversionReviewVersions []string
	}
}

// read decodes a definition as the server holds it.
func read(o map[string]any) (definition, error) {
	var d definition
	b, err := json.Marshal(o)
	if err == nil {
		err = json.Unmarshal(b, &d)
	}
	return d, err
}

// Define creates or changes CustomResourceDefinitions as kubectl does with a
// file, as a client that calls itself manager. Each is the JSON of the file's
// object. The kinds the server serves follow them.
func (s *Server) Define(manager string, how How, definitions ...string) error {
	for _, text := range definitions {
		o, err := decode([]byte(text))
		if err != nil {
			return fmt.Errorf("kubeapi: %w", err)
		}
		s.mu.Lock()
		_, err = s.define(manager, how, o)
		s.mu.Unlock()
		if err != nil {
			return fmt.Errorf("kubeapi: %w", err)
		}
	}
	return nil
}

// InVersions returns a definition, as JSON, as the ruralz-crds.yaml of a release
// that serves these versions and stores the objects in one of them has it: each
// with the schema of the definition's first one. One that the definition calls
// deprecated is so beside another one, and never alone. Only a definition of
// one version says how its objects convert, which is not at all.
func InVersions(definition, stored string, versions ...string) (string, error) {
	o, err := decode([]byte(definition))
	if err != nil {
		return "", fmt.Errorf("kubeapi: %w", err)
	}
	spec := field(o, "spec")
	served, _ := spec["versions"].([]any)
	if len(served) == 0 || !slices.Contains(versions, stored) {
		return "", fmt.Errorf("kubeapi: the definition has %d versions, and is to have %v with objects in %s", len(served), versions, stored)
	}
	first, _ := served[0].(map[string]any)
	had := map[any]map[string]any{}
	for _, v := range served {
		v, _ := v.(map[string]any)
		had[v["name"]] = v
	}
	var list []any
	for _, name := range versions {
		v := copied(first)
		if v == nil {
			v = map[string]any{}
		}
		v["name"], v["served"], v["storage"] = name, true, name == stored
		for _, key := range []string{"deprecated", "deprecationWarning"} {
			delete(v, key)
			if said, ok := had[name][key]; ok && len(versions) > 1 {
				v[key] = said
			}
		}
		list = append(list, v)
	}
	spec["versions"] = list
	delete(spec, "conversion")
	if len(versions) == 1 {
		spec["conversion"] = map[string]any{"strategy": "None"}
	}
	b, err := json.Marshal(o)
	if err != nil {
		return "", fmt.Errorf("kubeapi: %w", err)
	}
	return string(b), nil
}

// Undefine deletes a CustomResourceDefinition and its objects.
func (s *Server) Undefine(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, ok := s.objects[Definitions][name]
	if !ok {
		return
	}
	delete(s.objects[Definitions], name)
	d, _ := read(o)
	maps.DeleteFunc(s.objects, func(collection string, _ map[string]map[string]any) bool {
		return strings.HasPrefix(collection, d.Spec.Names.Plural+"."+d.Spec.Group+"/")
	})
	s.redefined(name)
}

// define runs a change of a definition; the caller holds mu.
func (s *Server) define(manager string, how How, o map[string]any) (map[string]any, error) {
	meta := field(o, "metadata")
	name, _ := meta["name"].(string)
	if o["apiVersion"] != definitionsVersion || o["kind"] != definitionKind || name == "" {
		return nil, fail(http.StatusBadRequest, "the object is no %s of %s with a name", definitionKind, definitionsVersion)
	}
	old, exists := s.objects[Definitions][name]
	if v, _ := meta["resourceVersion"].(string); v != "" && (!exists || v != field(old, "metadata")["resourceVersion"]) {
		return nil, fail(http.StatusConflict, "Operation cannot be fulfilled on %s.%s %q: the object has been modified; please apply your changes to the latest version and try again", Definitions, definitionsGroup, name)
	}
	if (how == Replace || how == Merge) && !exists {
		return nil, fail(http.StatusNotFound, "%s.%s %q not found", Definitions, definitionsGroup, name)
	}
	next, managers := map[string]any{}, []any(nil)
	if exists {
		next = copied(old)
		managers, _ = field(next, "metadata")["managedFields"].([]any)
		delete(field(next, "metadata"), "managedFields")
	}
	config := copied(o)
	delete(config, "status")
	delete(field(config, "metadata"), "resourceVersion")
	switch how {
	case ClientSide:
		b, _ := json.Marshal(config)
		var last map[string]any
		if text, ok := field(field(next, "metadata"), "annotations")[lastApplied].(string); ok {
			last, _ = decode([]byte(text))
		}
		next = merged(next, last, config)
		m := field(next, "metadata")
		if field(m, "annotations") == nil {
			m["annotations"] = map[string]any{}
		}
		field(m, "annotations")[lastApplied] = string(b)
	case Replace:
		m := field(config, "metadata")
		for _, key := range []string{"uid", "creationTimestamp", "generation", "resourceVersion"} {
			m[key] = field(next, "metadata")[key]
		}
		if status := next["status"]; status != nil {
			config["status"] = status
		}
		next = config
	case Merge:
		next = patched(next, config)
	default:
		var err error
		if next, managers, err = applied(next, managers, manager, name, config, how == Forced); err != nil {
			return nil, err
		}
	}
	spec := field(next, "spec")
	if spec == nil {
		spec = map[string]any{}
		next["spec"] = spec
	}
	if spec["conversion"] == nil {
		spec["conversion"] = map[string]any{"strategy": "None"}
	}
	if err := checkDefinition(name, next); err != nil {
		return nil, err
	}
	return s.keepDefinition(manager, how, name, old, next, managers), nil
}

// keepDefinition stores a definition with what the server sets of it; the
// caller holds mu.
func (s *Server) keepDefinition(manager string, how How, name string, old, next map[string]any, managers []any) map[string]any {
	meta := field(next, "metadata")
	was := field(old, "metadata")
	wrote := managed(nil, manager, "", definitionsVersion, s.stamp(), nil)[0].(map[string]any)
	wrote["fieldsV1"] = fieldsOf(config(next))
	if how == ClientSide || how == Replace || how == Merge {
		wrote["operation"] = "Update"
		managers = updated(managers, wrote, old, next)
	} else if i := entryOf(managers, manager); i >= 0 {
		// applied wrote the fields.
		wrote["fieldsV1"] = managers[i].(map[string]any)["fieldsV1"]
		managers[i] = wrote
	}
	body := func(o map[string]any) map[string]any {
		m := maps.Clone(o)
		delete(m, "metadata")
		delete(m, "status")
		return m
	}
	generation := int64(1)
	if old == nil {
		meta["uid"], meta["creationTimestamp"] = "definition-uid-"+name, s.stamp()
	} else if generation = generationOf(was); !equal(body(old), body(next)) {
		generation++
	}
	meta["generation"], meta["managedFields"], meta["resourceVersion"] = generation, managers, was["resourceVersion"]
	d, _ := read(next)
	stored := d.Status.StoredVersions
	for _, v := range d.Spec.Versions {
		if v.Storage && !slices.Contains(stored, v.Name) {
			stored = append(stored, v.Name)
		}
	}
	next["status"] = map[string]any{
		"storedVersions": stored, "acceptedNames": field(field(next, "spec"), "names"),
		"conditions": []any{map[string]any{"type": "Established", "status": "True"}},
	}
	if old != nil {
		// The times of managers alone are no change.
		a, b := maps.Clone(meta), maps.Clone(was)
		delete(a, "managedFields")
		delete(b, "managedFields")
		if equal(a, b) && equal(body(old), body(next)) && equal(old["status"], next["status"]) && equal(untimed(managers), untimed(was["managedFields"])) {
			return copied(old)
		}
	}
	s.version++
	meta["resourceVersion"] = strconv.FormatUint(s.version, 10)
	if s.objects[Definitions] == nil {
		s.objects[Definitions] = map[string]map[string]any{}
	}
	next = copied(next)
	s.objects[Definitions][name] = next
	if !equal(body(old), body(next)) {
		s.redefined(name)
	}
	s.change()
	return copied(next)
}

// redefined has the server serve what the definitions say. As on an API
// server, a change of a definition ends the watches of its objects, and those
// after it start from a list that was made since. The caller holds mu.
func (s *Server) redefined(name string) {
	kinds := maps.Clone(s.static)
	for _, o := range s.objects[Definitions] {
		d, _ := read(o)
		storage := ""
		for _, v := range d.Spec.Versions {
			if v.Storage {
				storage = v.Name
			}
		}
		maps.DeleteFunc(kinds, func(_ string, k Kind) bool { return k.Group == d.Spec.Group && k.Plural == d.Spec.Names.Plural })
		for _, v := range d.Spec.Versions {
			if v.Served {
				k := Kind{Group: d.Spec.Group, Version: v.Name, Kind: d.Spec.Names.Kind, Plural: d.Spec.Names.Plural, Cluster: d.Spec.Scope == "Cluster", storage: storage}
				kinds[k.apiVersion()+"/"+k.Plural] = k
			}
		}
	}
	s.kinds = kinds
	s.epochs[name]++
	s.began[name] = s.version
	maps.DeleteFunc(s.cached, func(key string, _ bool) bool { return strings.HasPrefix(key, name+"/") })
	s.change()
}

// checkDefinition refuses what the API server's validation of a definition
// does, as far as versions and their conversion go.
func checkDefinition(name string, o map[string]any) error {
	var bad []string
	d, err := read(o)
	if err != nil {
		return fail(http.StatusBadRequest, "%v", err)
	}
	seen, storage := map[string]bool{}, []string{}
	for i, v := range d.Spec.Versions {
		if v.Name == "" || seen[v.Name] {
			bad = append(bad, fmt.Sprintf("spec.versions[%d].name: Invalid value: %q: must be unique", i, v.Name))
		}
		if seen[v.Name] = true; v.Storage {
			storage = append(storage, v.Name)
		}
	}
	if len(storage) != 1 {
		bad = append(bad, "spec.versions: Invalid value: must have exactly one version marked as storage version")
	}
	if name != d.Spec.Names.Plural+"."+d.Spec.Group {
		bad = append(bad, fmt.Sprintf("metadata.name: Invalid value: %q: must be spec.names.plural+\".\"+spec.group", name))
	}
	for i, v := range d.Status.StoredVersions {
		if !seen[v] {
			bad = append(bad, fmt.Sprintf("status.storedVersions[%d]: Invalid value: %q: must appear in spec.versions", i, v))
		}
	}
	bad = append(bad, checkConversion(d.Spec.Conversion)...)
	if len(bad) > 0 {
		text := bad[0]
		if len(bad) > 1 {
			text = "[" + strings.Join(bad, ", ") + "]"
		}
		return fail(http.StatusUnprocessableEntity, "%s.%s %q is invalid: %s", definitionKind, definitionsGroup, name, text)
	}
	return nil
}

func checkConversion(c *conversion) (bad []string) {
	const at = "spec.conversion."
	hook := c.Webhook
	if c.Strategy == "None" {
		if hook != nil && hook.ClientConfig != nil {
			bad = append(bad, at+"webhookClientConfig: Forbidden: should not be set when strategy is not set to Webhook")
		}
		if hook != nil && len(hook.ConversionReviewVersions) > 0 {
			bad = append(bad, at+"conversionReviewVersions: Forbidden: should not be set when strategy is not set to Webhook")
		}
		return bad
	}
	if c.Strategy != "Webhook" {
		return []string{fmt.Sprintf(at+"strategy: Unsupported value: %q: supported values: \"None\", \"Webhook\"", c.Strategy)}
	}
	if hook == nil || hook.ClientConfig == nil {
		return []string{at + "webhookClientConfig: Required value: required when strategy is set to Webhook"}
	}
	if (hook.ClientConfig.URL == nil) == (hook.ClientConfig.Service == nil) {
		bad = append(bad, at+"webhookClientConfig: Required value: exactly one of url or service is required")
	}
	if svc := hook.ClientConfig.Service; svc != nil && (svc.Name == "" || svc.Namespace == "" || (svc.Path != nil && !strings.HasPrefix(*svc.Path, "/"))) {
		bad = append(bad, at+"webhookClientConfig.service: Invalid value: a name, a namespace and a path that starts with a '/' are required")
	}
	if text := hook.ClientConfig.CABundle; len(text) > 0 && !bundle(text) {
		bad = append(bad, at+"webhookClientConfig.caBundle: Invalid value: unable to load root certificates")
	}
	switch versions := hook.ConversionReviewVersions; {
	case len(versions) == 0:
		bad = append(bad, at+"conversionReviewVersions: Required value")
	case !slices.Contains(versions, "v1") && !slices.Contains(versions, "v1beta1"):
		bad = append(bad, at+"conversionReviewVersions: Invalid value: must include at least one of v1, v1beta1")
	}
	return bad
}

// bundle reports that text holds certificates in PEM and nothing broken.
func bundle(text []byte) bool {
	n := 0
	for {
		var block *pem.Block
		if block, text = pem.Decode(text); block == nil {
			return n > 0
		}
		if _, err := x509.ParseCertificate(block.Bytes); err != nil {
			return false
		}
		n++
	}
}

// merged returns live after a client-side apply: what next says is set, what
// last said and next does not is gone.
func merged(live, last, next map[string]any) map[string]any {
	out := maps.Clone(live)
	for key := range last {
		if _, ok := next[key]; !ok {
			delete(out, key)
		}
	}
	for key, v := range next {
		of, isMap := v.(map[string]any)
		to, both := out[key].(map[string]any)
		if isMap && both {
			v = merged(to, field(last, key), of)
		}
		out[key] = v
	}
	return out
}

// patched returns live after a JSON merge patch.
func patched(live, patch map[string]any) map[string]any {
	out := maps.Clone(live)
	if out == nil {
		out = map[string]any{}
	}
	for key, v := range patch {
		switch of, isMap := v.(map[string]any); {
		case v == nil:
			delete(out, key)
		case isMap:
			out[key] = patched(field(out, key), of)
		default:
			out[key] = v
		}
	}
	return out
}

// config is what a client may own of a definition.
func config(o map[string]any) map[string]any {
	meta := field(o, "metadata")
	return map[string]any{"spec": o["spec"], "metadata": map[string]any{"annotations": meta["annotations"], "labels": meta["labels"]}}
}

// paths returns the leaves of v by their path: every map is walked, and a
// list is one leaf, as all lists of a definition are atomic.
func paths(v any, prefix string, out map[string]any) map[string]any {
	m, ok := v.(map[string]any)
	if !ok || len(m) == 0 {
		if v != nil && prefix != "" {
			out[prefix] = v
		}
		return out
	}
	for key, of := range m {
		paths(of, prefix+"\x00f:"+key, out)
	}
	return out
}

// fieldsOf returns the leaves of v as managed fields name them.
func fieldsOf(v map[string]any) map[string]any {
	out := map[string]any{}
	for path := range paths(v, "", map[string]any{}) {
		own(out, path)
	}
	return out
}

// own adds a path to managed fields.
func own(fields map[string]any, path string) {
	for name := range strings.SplitSeq(strings.TrimPrefix(path, "\x00"), "\x00") {
		next := field(fields, name)
		if next == nil {
			next = map[string]any{}
			fields[name] = next
		}
		fields = next
	}
}

// owned returns the paths of managed fields.
func owned(fields map[string]any) map[string]bool {
	out := map[string]bool{}
	var walk func(m map[string]any, prefix string)
	walk = func(m map[string]any, prefix string) {
		for name, v := range m {
			of, _ := v.(map[string]any)
			if len(of) == 0 {
				out[prefix+"\x00"+name] = true
			}
			walk(of, prefix+"\x00"+name)
		}
	}
	walk(fields, "")
	return out
}

// entryOf returns where the managed fields that a manager applied are.
func entryOf(managers []any, manager string) int {
	return slices.IndexFunc(managers, func(v any) bool {
		m, _ := v.(map[string]any)
		return m["manager"] == manager && m["operation"] == "Apply"
	})
}

// applied runs a server-side apply of config by manager: what it says is set,
// and what the manager applied before and no longer does is gone, unless
// another one owns it too. A field of another manager with another value is a
// conflict, which force settles for the caller.
func applied(live map[string]any, managers []any, manager, name string, config map[string]any, force bool) (map[string]any, []any, error) {
	delete(config, "apiVersion")
	delete(config, "kind")
	delete(field(config, "metadata"), "name")
	if len(field(config, "metadata")) == 0 {
		delete(config, "metadata")
	}
	want, is := paths(config, "", map[string]any{}), paths(live, "", map[string]any{})
	mine, theirs := map[string]bool{}, map[string]bool{}
	var conflicts, out []any
	for _, v := range managers {
		entry := maps.Clone(v.(map[string]any))
		has := owned(field(entry, "fieldsV1"))
		if entry["manager"] == manager && entry["operation"] == "Apply" {
			mine = has
			continue
		}
		left := map[string]any{}
		for _, path := range slices.Sorted(maps.Keys(has)) {
			if v, ours := want[path]; ours && !equal(v, is[path]) {
				conflicts = append(conflicts, fmt.Sprintf("conflict with %q using %s: %s", entry["manager"], definitionsVersion, strings.ReplaceAll(path, "\x00f:", ".")))
				continue
			}
			own(left, path)
			theirs[path] = true
		}
		if entry["fieldsV1"] = left; len(left) > 0 {
			out = append(out, entry)
		}
	}
	if len(conflicts) > 0 && !force {
		plural := "s"
		if len(conflicts) == 1 {
			plural = ""
		}
		return nil, nil, fail(http.StatusConflict, "Apply failed with %d conflict%s: %s", len(conflicts), plural, strings.Trim(fmt.Sprint(conflicts), "[]"))
	}
	next := copied(live)
	if len(live) == 0 {
		next = map[string]any{"apiVersion": definitionsVersion, "kind": definitionKind, "metadata": map[string]any{"name": name}}
	}
	for path := range mine {
		if _, still := want[path]; !still && !theirs[path] {
			next = without(next, strings.Split(strings.TrimPrefix(path, "\x00f:"), "\x00f:"))
		}
	}
	fields := map[string]any{}
	for path, v := range want {
		own(fields, path)
		names := strings.Split(strings.TrimPrefix(path, "\x00f:"), "\x00f:")
		to := next
		for _, name := range names[:len(names)-1] {
			if field(to, name) == nil {
				to[name] = map[string]any{}
			}
			to = field(to, name)
		}
		to[names[len(names)-1]] = v
	}
	return next, append(out, map[string]any{"manager": manager, "operation": "Apply", "fieldsV1": fields}), nil
}

// without returns o without the field at path; what that empties is gone too.
func without(o map[string]any, path []string) map[string]any {
	of := field(o, path[0])
	if len(path) > 1 && of != nil {
		of = without(of, path[1:])
	}
	if len(path) == 1 || len(of) == 0 {
		delete(o, path[0])
	} else {
		o[path[0]] = of
	}
	return o
}

// updated returns the managed fields after an update that wrote: the client
// owns what it changed beside what it owned, and nobody what is gone or, but
// for the client, what it changed.
func updated(managers []any, wrote, old, next map[string]any) []any {
	is, was := paths(config(next), "", map[string]any{}), map[string]any{}
	if old != nil {
		was = paths(config(old), "", map[string]any{})
	}
	changed := map[string]bool{}
	for path, v := range is {
		changed[path] = !equal(v, was[path])
	}
	fields := map[string]any{}
	var out []any
	for _, v := range managers {
		entry := maps.Clone(v.(map[string]any))
		ours := entry["manager"] == wrote["manager"] && entry["operation"] == wrote["operation"]
		left := map[string]any{}
		for path := range owned(field(entry, "fieldsV1")) {
			if _, there := is[path]; there && ours {
				own(fields, path)
			} else if there && !changed[path] {
				own(left, path)
			}
		}
		if entry["fieldsV1"] = left; len(left) > 0 {
			out = append(out, entry)
		}
	}
	for path, did := range changed {
		if did {
			own(fields, path)
		}
	}
	wrote["fieldsV1"] = fields
	return append(out, wrote)
}

// untimed returns managed fields without their times, in one order.
func untimed(v any) []any {
	list, _ := v.([]any)
	out := make([]any, len(list))
	for i, v := range list {
		m := maps.Clone(v.(map[string]any))
		delete(m, "time")
		out[i] = m
	}
	slices.SortFunc(out, func(a, b any) int { return cmp.Compare(fmt.Sprint(a), fmt.Sprint(b)) })
	return out
}

// patchDefinition runs a server-side apply or a merge patch of a definition by
// a client of the API; the caller holds mu.
func (s *Server) patchDefinition(r *http.Request, name string, body map[string]any) (int, map[string]any, error) {
	q := r.URL.Query()
	manager := q.Get("fieldManager")
	how := ServerSide
	switch merge := strings.HasPrefix(r.Header.Get("Content-Type"), mergePatch); {
	case merge:
		// The URL names the object, and the patch only what changes.
		if how = Merge; manager == "" {
			manager, _, _ = strings.Cut(r.UserAgent(), "/")
		}
		body["apiVersion"], body["kind"] = definitionsVersion, definitionKind
		if field(body, "metadata") == nil {
			body["metadata"] = map[string]any{}
		}
		if meta := field(body, "metadata"); meta["name"] == nil {
			meta["name"] = name
		}
	case manager == "":
		return 0, nil, fail(http.StatusUnprocessableEntity, "fieldManager: is required for apply patch")
	case q.Get("force") == "true":
		how = Forced
	}
	if got := field(body, "metadata")["name"]; got != name {
		return 0, nil, fail(http.StatusBadRequest, "the name of the object (%v) does not match the name on the URL (%q)", got, name)
	}
	o, err := s.define(manager, how, body)
	return http.StatusOK, o, err
}

// Definition returns a CustomResourceDefinition as the API serves it, and
// whether it exists.
func (s *Server) Definition(name string) (map[string]any, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, ok := s.objects[Definitions][name]
	if !ok {
		return nil, false
	}
	return copied(o), true
}
