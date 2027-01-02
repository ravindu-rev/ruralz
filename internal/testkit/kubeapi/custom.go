// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package kubeapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Kind is a kind of custom objects, as its CustomResourceDefinition
// declares it, with the status subresource and conditions merged by type.
type Kind struct {
	Group, Version string
	// Kind is the kind and Plural its name in paths and rules.
	Kind, Plural string
	// Cluster makes its objects cluster-scoped; those of other kinds are in
	// a namespace, any one.
	Cluster bool
	// storage is the version its objects are stored in, "" for Version.
	storage string
}

// RuralzKinds returns the kinds deploy/crds declares.
func RuralzKinds() []Kind {
	var out []Kind
	for _, k := range []struct {
		kind, plural string
		cluster      bool
	}{
		{"Gateway", "gateways", false},
		{"Route", "routes", false},
		{"Upstream", "upstreams", false},
		{"Policy", "policies", false},
		{"Plugin", "plugins", false},
		{"Consumer", "consumers", false},
		{"AIProvider", "aiproviders", false},
		{"AIModel", "aimodels", false},
		{"Environment", "environments", true},
		{"Cluster", "clusters", true},
	} {
		out = append(out, Kind{Group: "ruralz.io", Version: "v1alpha1", Kind: k.kind, Plural: k.plural, Cluster: k.cluster})
	}
	return out
}

// apiVersion returns the kind's group and version.
func (k Kind) apiVersion() string { return k.Group + "/" + k.Version }

// definition is the name of the kind's CustomResourceDefinition.
func (k Kind) definition() string { return k.Plural + "." + k.Group }

// in names the collection of the kind's objects in a namespace, "" for the
// cluster: one for all versions.
func (k Kind) in(namespace string) string { return k.definition() + "/" + namespace }

// stored returns the kind in the version its objects are stored in.
func (k Kind) stored() Kind {
	if k.storage != "" {
		k.Version = k.storage
	}
	return k
}

// maxEvents is how many changes of custom objects a watch may start before.
// An older resourceVersion has expired, as on an API server that compacted
// its history.
const maxEvents = 4096

// change is a change of a custom object, as a watch tells it.
type change struct {
	version    uint64
	collection string
	event      string
	// object is the object after it, or before its deletion with the
	// version of the deletion. Nothing changes it any more.
	object map[string]any
}

// custom is what a path names among the custom objects.
type custom struct {
	kind            Kind
	namespace, name string
	// status is the subresource of that name.
	status bool
}

// collection names the objects of c's kind and namespace.
func (c custom) collection() string { return c.kind.in(c.namespace) }

// resource returns what c is in a rule and in a Request.
func (c custom) resource() string {
	if c.status {
		return c.kind.Plural + "/status"
	}
	return c.kind.Plural
}

// custom returns the custom objects, or the one, that path names:
// /apis/GROUP/VERSION/[namespaces/NAMESPACE/]PLURAL[/NAME[/status]]. It
// serves no list over every namespace.
func (s *Server) custom(path string) (custom, bool) {
	rest, ok := strings.CutPrefix(path, "/apis/")
	parts := strings.Split(rest, "/")
	if !ok || len(parts) < 3 {
		return custom{}, false
	}
	apiVersion, parts := parts[0]+"/"+parts[1], parts[2:]
	var c custom
	if parts[0] == "namespaces" && len(parts) > 2 {
		c.namespace, parts = parts[1], parts[2:]
	}
	s.mu.Lock()
	c.kind, ok = s.kinds[apiVersion+"/"+parts[0]]
	s.mu.Unlock()
	if !ok || c.kind.Cluster != (c.namespace == "") {
		return custom{}, false
	}
	switch {
	case len(parts) == 1:
	case len(parts) == 2 && parts[1] != "":
		c.name = parts[1]
	case len(parts) == 3 && parts[1] != "" && parts[2] == "status":
		c.name, c.status = parts[1], true
	default:
		return custom{}, false
	}
	return c, true
}

// decode decodes one JSON object, its numbers as they are written.
func decode(b []byte) (map[string]any, error) {
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	var o map[string]any
	if err := d.Decode(&o); err != nil {
		return nil, err
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("more than one JSON object")
	}
	return o, nil
}

// copied returns a deep copy of a custom object.
func copied(o map[string]any) map[string]any {
	b, _ := json.Marshal(o)
	out, _ := decode(b)
	return out
}

// equal reports that two JSON values are the same text.
func equal(a, b any) bool {
	x, errX := json.Marshal(a)
	y, errY := json.Marshal(b)
	return errX == nil && errY == nil && bytes.Equal(x, y)
}

// field returns the field of o that is an object, nil for none.
func field(o map[string]any, name string) map[string]any {
	m, _ := o[name].(map[string]any)
	return m
}

// generationOf returns the generation in an object's metadata.
func generationOf(meta map[string]any) int64 {
	n, _ := strconv.ParseInt(fmt.Sprint(meta["generation"]), 10, 64)
	return n
}

// Apply creates or changes custom objects of namespace, or of the cluster,
// as a client that calls itself manager does with "kubectl apply". Each is
// the JSON its author wrote: an object holds what it says and keeps its
// status, and its generation counts the changes of anything but metadata.
// One that changes nothing is no event. An object of a definition with
// several versions is stored in one of them, whichever it is applied in.
func (s *Server) Apply(manager, namespace string, objects ...string) error {
	for _, text := range objects {
		o, err := decode([]byte(text))
		if err != nil {
			return fmt.Errorf("kubeapi: %w", err)
		}
		if err := s.apply(manager, namespace, o); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) apply(manager, namespace string, o map[string]any) error {
	apiVersion, _ := o["apiVersion"].(string)
	name, _ := o["kind"].(string)
	var kind Kind
	s.mu.Lock()
	for _, k := range s.kinds {
		if k.apiVersion() == apiVersion && k.Kind == name {
			kind = k
		}
	}
	s.mu.Unlock()
	meta := field(o, "metadata")
	id, _ := meta["name"].(string)
	if kind.Kind == "" || id == "" {
		return fmt.Errorf("kubeapi: no kind %q of %q is served, or the object has no name", name, apiVersion)
	}
	if kind.Cluster {
		namespace = ""
	}
	_, err := s.rewrite(context.Background(), kind, namespace, id, func(old map[string]any) (string, map[string]any, error) {
		event, next := s.next(manager, kind, namespace, o, old)
		return event, next, nil
	})
	if err != nil {
		return fmt.Errorf("kubeapi: %w", err)
	}
	return nil
}

// rewrite changes the object name of a kind and namespace, or creates it: fn
// gets it in the kind's version, nil for none, and returns it in its new state
// in that version with the event of the change, "" for no change. The object
// goes through the version it is stored in, and is returned in the kind's.
func (s *Server) rewrite(ctx context.Context, kind Kind, namespace, name string, fn func(old map[string]any) (string, map[string]any, error)) (map[string]any, error) {
	for {
		s.mu.Lock()
		was := s.objects[kind.in(namespace)][name]
		s.mu.Unlock()
		var old map[string]any
		if was != nil {
			var err error
			if old, err = s.convert(ctx, kind, was); err != nil {
				return nil, err
			}
		}
		event, next, err := fn(old)
		if err != nil {
			return nil, err
		}
		if event == "" {
			return old, nil
		}
		if old != nil {
			meta := field(next, "metadata")
			if meta["managedFields"], err = s.reconciled(ctx, kind, meta["managedFields"], old, next); err != nil {
				return nil, err
			}
		}
		stored, err := s.convert(ctx, kind.stored(), next)
		if err != nil {
			return nil, err
		}
		s.mu.Lock()
		same := equal(field(was, "metadata")["resourceVersion"], field(s.objects[kind.in(namespace)][name], "metadata")["resourceVersion"])
		if same {
			s.keep(kind.in(namespace), event, stored)
		}
		s.mu.Unlock()
		if same {
			return s.convert(ctx, kind, stored)
		}
	}
}

// next returns the object o of a kind after manager applied it over old, and
// the event of the change, "" for none.
func (s *Server) next(manager string, kind Kind, namespace string, o, old map[string]any) (string, map[string]any) {
	meta := field(o, "metadata")
	id, _ := meta["name"].(string)
	next := copied(o)
	delete(next, "status")
	// What the server keeps of the metadata is its own.
	own := map[string]any{"name": id}
	for _, key := range []string{"labels", "annotations", "finalizers", "ownerReferences"} {
		if v := meta[key]; v != nil {
			own[key] = v
		}
	}
	event, generation := "ADDED", int64(1)
	if namespace != "" {
		own["namespace"] = namespace
	}
	if old == nil {
		s.mu.Lock()
		own["uid"] = kind.Plural + "-uid-" + strconv.FormatUint(s.version+1, 10)
		s.mu.Unlock()
		own["creationTimestamp"] = s.stamp()
	} else {
		event = "MODIFIED"
		was := field(old, "metadata")
		own["uid"], own["creationTimestamp"] = was["uid"], was["creationTimestamp"]
		generation = generationOf(was)
		if old["status"] != nil {
			next["status"] = old["status"]
		}
		same := true
		for _, key := range []string{"labels", "annotations", "finalizers", "ownerReferences"} {
			same = same && equal(own[key], was[key])
		}
		body := func(o map[string]any) map[string]any {
			m := maps.Clone(o)
			delete(m, "metadata")
			return m
		}
		if !equal(body(next), body(old)) {
			generation++
		} else if same {
			return "", nil
		}
		own["managedFields"], own["resourceVersion"] = was["managedFields"], was["resourceVersion"]
	}
	own["generation"] = generation
	own["managedFields"] = managed(own["managedFields"], manager, "", kind.apiVersion(), s.stamp(), nil)
	next["metadata"] = own
	return event, next
}

// stamp is the server's time as an object holds it, in whole seconds.
func (s *Server) stamp() string { return s.now().UTC().Format(time.RFC3339) }

// managed returns the managed fields after a change of the subresource by a
// manager, which owns fields there, in a version at a time.
func managed(before any, manager, subresource, apiVersion, at string, fields map[string]any) []any {
	list, _ := before.([]any)
	out := slices.DeleteFunc(slices.Clone(list), func(v any) bool {
		m, _ := v.(map[string]any)
		of, _ := m["subresource"].(string)
		return m["manager"] == manager && of == subresource
	})
	if fields == nil {
		fields = map[string]any{}
	}
	entry := map[string]any{"manager": manager, "operation": "Apply", "apiVersion": apiVersion, "time": at, "fieldsType": "FieldsV1", "fieldsV1": fields}
	if subresource != "" {
		entry["subresource"] = subresource
	}
	return append(out, entry)
}

// keep stores a custom object in its new state and tells the watches; the
// caller holds mu.
func (s *Server) keep(collection, event string, o map[string]any) {
	s.version++
	meta := field(o, "metadata")
	meta["resourceVersion"] = strconv.FormatUint(s.version, 10)
	name, _ := meta["name"].(string)
	if event == "DELETED" {
		delete(s.objects[collection], name)
	} else {
		if s.objects[collection] == nil {
			s.objects[collection] = map[string]map[string]any{}
		}
		s.objects[collection][name] = o
	}
	s.changes = append(s.changes, change{version: s.version, collection: collection, event: event, object: o})
	if len(s.changes) > maxEvents {
		s.changes = slices.Delete(s.changes, 0, len(s.changes)-maxEvents)
	}
	s.change()
}

// find returns where the kind of a plural keeps its objects in namespace,
// empty for no kind of the server.
func (s *Server) find(plural, namespace string) string {
	for _, k := range s.kinds {
		if k.Plural == plural {
			if k.Cluster {
				namespace = ""
			}
			return k.in(namespace)
		}
	}
	return ""
}

// Custom returns the custom object name of a plural in namespace, or in the
// cluster, as it is stored, and whether it exists.
func (s *Server) Custom(plural, namespace, name string) (map[string]any, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	collection := s.find(plural, namespace)
	o, ok := s.objects[collection][name]
	if !ok {
		return nil, false
	}
	return copied(o), true
}

// Remove deletes the custom object name of a plural, as "kubectl delete"
// does; one that is not there is no error.
func (s *Server) Remove(plural, namespace, name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	collection := s.find(plural, namespace)
	if o, ok := s.objects[collection][name]; ok {
		s.keep(collection, "DELETED", copied(o))
	}
}

// Watches returns how many watches are open.
func (s *Server) Watches() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.watches
}

// answerCustom runs a request for custom objects that is authorized; body is
// that of a write.
func (s *Server) answerCustom(r *http.Request, req Request, c custom, body map[string]any) (int, map[string]any, error) {
	switch req.Verb {
	case "list":
		s.mu.Lock()
		status, out, err := s.list(r, c.collection(), c.kind.apiVersion(), c.kind.Kind)
		s.mu.Unlock()
		if err != nil {
			return 0, nil, err
		}
		items := out["items"].([]any)
		for i, o := range items {
			if items[i], err = s.convert(r.Context(), c.kind, o.(map[string]any)); err != nil {
				return 0, nil, err
			}
		}
		return status, out, nil
	case "watch":
		from, err := strconv.ParseUint(r.URL.Query().Get("resourceVersion"), 10, 64)
		if err != nil {
			return 0, nil, fail(http.StatusBadRequest, "a watch starts from the resourceVersion of a list: %v", err)
		}
		if err := s.cache(r.Context(), c.kind); err != nil {
			return 0, nil, err
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.expired(c.kind, from) {
			return 0, nil, tooOld(from)
		}
		return http.StatusOK, nil, nil
	case "get":
		s.mu.Lock()
		o, ok := s.objects[c.collection()][c.name]
		s.mu.Unlock()
		if !ok {
			return 0, nil, fail(http.StatusNotFound, "%s %q not found", c.resource(), c.name)
		}
		out, err := s.convert(r.Context(), c.kind, o)
		return http.StatusOK, out, err
	default:
		out, err := s.rewrite(r.Context(), c.kind, c.namespace, c.name, func(old map[string]any) (string, map[string]any, error) {
			return s.applyStatus(r, c, body, old)
		})
		return http.StatusOK, out, err
	}
}

// cache has the server read every object of a kind in its version. An API server
// tells the watches in a version from a cache of its own, which a change of the
// definition empties, and opens none before it is full: it asks the client to
// come again, and does not say that an object does not convert, in whichever
// namespace. It also says when to come, for which a client waits by the real
// clock, so this server does not. The caller does not hold mu.
func (s *Server) cache(ctx context.Context, k Kind) error {
	name := k.definition()
	s.mu.Lock()
	epoch, done := s.epochs[name], s.cached[name+"/"+k.Version]
	var objects []map[string]any
	for collection, all := range s.objects {
		if !done && strings.HasPrefix(collection, k.in("")) {
			objects = slices.AppendSeq(objects, maps.Values(all))
		}
	}
	s.mu.Unlock()
	for _, o := range objects {
		if _, err := s.convert(ctx, k, o); err != nil {
			return fail(http.StatusTooManyRequests, "storage is (re)initializing")
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.epochs[name] == epoch {
		s.cached[name+"/"+k.Version] = true
	}
	return nil
}

// expired reports a resourceVersion of a kind whose next change is no longer
// known.
func (s *Server) expired(k Kind, from uint64) bool {
	return from < s.began[k.definition()] || len(s.changes) == maxEvents && from+1 < s.changes[0].version
}

// tooOld is the answer to a watch from an expired resourceVersion.
func tooOld(from uint64) *failure {
	return &failure{status: http.StatusGone, reason: "Expired", text: fmt.Sprintf("too old resource version: %d", from)}
}

// applyStatus runs a server-side apply to an object's status: the
// conditions the manager names become its own and what they say, those it
// named before and no longer does are gone, and those of others stay. It
// returns the object after it and the event, "" for no change.
func (s *Server) applyStatus(r *http.Request, c custom, body, old map[string]any) (string, map[string]any, error) {
	q := r.URL.Query()
	manager := q.Get("fieldManager")
	if manager == "" {
		return "", nil, fail(http.StatusUnprocessableEntity, "fieldManager: is required for apply patch")
	}
	meta := field(body, "metadata")
	if body["apiVersion"] != c.kind.apiVersion() || body["kind"] != c.kind.Kind || meta["name"] != c.name {
		return "", nil, fail(http.StatusBadRequest, "the object names %v %v %v, the path %s %s", body["apiVersion"], body["kind"], meta["name"], c.resource(), c.name)
	}
	if old == nil {
		return "", nil, fail(http.StatusNotFound, "%s.%s %q not found", c.kind.Plural, c.kind.Group, c.name)
	}
	was := field(old, "metadata")
	if v := meta["resourceVersion"]; v != nil && v != was["resourceVersion"] {
		return "", nil, fail(http.StatusConflict, "Operation cannot be fulfilled on %s.%s %q: the object has been modified; please apply your changes to the latest version and try again", c.kind.Plural, c.kind.Group, c.name)
	}
	next := copied(old)
	managers, _ := field(next, "metadata")["managedFields"].([]any)
	mine, _ := field(body, "status")["conditions"].([]any)
	fields := map[string]any{}
	for _, v := range mine {
		condition, _ := v.(map[string]any)
		typ, _ := condition["type"].(string)
		for _, required := range []string{"type", "status", "reason", "lastTransitionTime"} {
			if text, _ := condition[required].(string); text == "" {
				return "", nil, fail(http.StatusUnprocessableEntity, "status.conditions[%q].%s: Required value", typ, required)
			}
		}
		fields[conditionKey(typ)] = map[string]any{".": map[string]any{}}
	}
	// What each manager owned before: with force the applied conditions
	// leave every other manager, without it one of theirs is a conflict.
	owned := map[string]any{}
	for _, v := range managers {
		entry, _ := v.(map[string]any)
		theirs := field(field(field(entry, "fieldsV1"), "f:status"), "f:conditions")
		if entry["subresource"] != "status" || theirs == nil {
			continue
		}
		if entry["manager"] == manager {
			owned = theirs
			continue
		}
		for key := range fields {
			if _, ok := theirs[key]; ok && q.Get("force") != "true" {
				return "", nil, fail(http.StatusConflict, "Apply failed with 1 conflict: conflict with %q: .status.conditions[%s]", entry["manager"], key)
			}
			delete(theirs, key)
		}
	}
	conditions, _ := field(next, "status")["conditions"].([]any)
	var kept []any
	placed := map[string]bool{}
	for _, v := range conditions {
		condition, _ := v.(map[string]any)
		typ, _ := condition["type"].(string)
		key := conditionKey(typ)
		i := slices.IndexFunc(mine, func(v any) bool { m, _ := v.(map[string]any); return m["type"] == typ })
		switch _, ours := owned[key]; {
		case i >= 0:
			kept, placed[key] = append(kept, mine[i]), true
		case !ours:
			kept = append(kept, v)
		}
	}
	for _, v := range mine {
		condition, _ := v.(map[string]any)
		if typ, _ := condition["type"].(string); !placed[conditionKey(typ)] {
			kept = append(kept, v)
		}
	}
	if equal(kept, conditions) && equal(owned, fields) {
		return "", nil, nil
	}
	next["status"] = map[string]any{"conditions": kept}
	field(next, "metadata")["managedFields"] = managed(managers, manager, "status", c.kind.apiVersion(), s.stamp(), map[string]any{"f:status": map[string]any{"f:conditions": fields}})
	return "MODIFIED", next, nil
}

// conditionKey names a condition in managed fields.
func conditionKey(typ string) string { return `k:{"type":` + strconv.Quote(typ) + `}` }

// watch streams the changes of a collection from a resourceVersion on, until
// the client goes, the time it asked for passes, its place expires, an object
// does not convert or the definition of the kind changes.
func (s *Server) watch(w http.ResponseWriter, r *http.Request, c custom) {
	q := r.URL.Query()
	from, _ := strconv.ParseUint(q.Get("resourceVersion"), 10, 64)
	ctx := r.Context()
	if n, err := strconv.Atoi(q.Get("timeoutSeconds")); err == nil && n > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(n)*time.Second)
		defer cancel()
	}
	s.count(1)
	defer s.count(-1)
	flush := http.NewResponseController(w).Flush
	enc := json.NewEncoder(w)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	definition := c.kind.definition()
	s.mu.Lock()
	epoch := s.epochs[definition]
	s.mu.Unlock()
	for {
		s.mu.Lock()
		if s.epochs[definition] != epoch {
			s.mu.Unlock()
			return
		}
		gone, changed := s.expired(c.kind, from), s.changed
		var told []change
		for _, e := range s.changes {
			if e.version > from && e.collection == c.collection() {
				told = append(told, e)
			}
		}
		last := from
		from = max(from, s.version)
		s.mu.Unlock()
		if gone {
			_ = enc.Encode(map[string]any{"type": "ERROR", "object": statusOf(tooOld(last))})
			_ = flush()
			return
		}
		for _, e := range told {
			o, err := s.convert(ctx, c.kind, e.object)
			if err != nil {
				_ = enc.Encode(map[string]any{"type": "ERROR", "object": statusOf(fail(http.StatusInternalServerError, "%v", err))})
				_ = flush()
				return
			}
			if enc.Encode(map[string]any{"type": e.event, "object": o}) != nil {
				return
			}
		}
		if flush() != nil {
			return
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return
		}
	}
}

// count moves the count of open watches.
func (s *Server) count(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.watches += n
}
