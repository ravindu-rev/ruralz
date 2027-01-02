// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package kube

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

// maxPages is how many pages of custom objects are read and decoded at one
// time, each at most MaxBodyBytes, so that the memory a start takes does not
// grow with the kinds and namespaces followed (target).
const maxPages = 4

// ErrChanged is a write to an object that changed or was deleted since the
// state the write is about.
var ErrChanged = errors.New("the object changed or was deleted since")

// ErrInvalid is a write the API server refuses for what the object or the
// write says, whoever writes it.
var ErrInvalid = errors.New("the API server finds it invalid")

// Resource is a kind of custom objects, as its CustomResourceDefinition
// names it.
type Resource struct {
	Group string
	// Kind is the kind and Plural its name in the API server's paths.
	Kind, Plural string
}

// String returns the resource as RBAC rules name it.
func (r Resource) String() string { return r.Plural + "." + r.Group }

// in names the objects of r in namespace, or in the cluster with "".
func (r Resource) in(namespace string) string {
	if namespace == "" {
		return "the " + r.Kind + " objects"
	}
	return "the " + r.Kind + " objects of namespace " + namespace
}

// Object is one object of a Resource: what its author wrote, what
// identifies its state, who changed it and its conditions. It is
// immutable.
type Object struct {
	Name string
	// Version is its resourceVersion, which every change to it moves.
	Version string
	// Generation counts the changes of its spec.
	Generation  int64
	Labels      map[string]string
	Annotations map[string]string
	// Spec is its spec as JSON, nil when it has none.
	Spec []byte
	// Created is when it was created, and Changes hold the last change each
	// field manager made to anything but its status, both by the API
	// server's clock, in whole seconds.
	Created time.Time
	Changes []Change
	// Conditions are the conditions of its status.
	Conditions []Condition
}

// Change is the last change one field manager made to an object. A field
// manager names itself, as kubectl or a GitOps tool does; the API server
// keeps no user's name.
type Change struct {
	Manager string
	Time    time.Time
}

// ConditionStatus is a condition's status.
type ConditionStatus string

// Condition statuses.
const (
	ConditionTrue    ConditionStatus = "True"
	ConditionFalse   ConditionStatus = "False"
	ConditionUnknown ConditionStatus = "Unknown"
)

// Condition is one condition of an object's status, as Kubernetes defines
// conditions.
type Condition struct {
	Type   string
	Status ConditionStatus
	// Reason is one CamelCase word and Message the text for a person.
	Reason, Message string
	// Generation is the object's generation the condition is about.
	Generation int64
	// Since is when Status last changed.
	Since time.Time
}

// ObjectLimit bounds what a Follow lists: it reads no page past either.
type ObjectLimit struct {
	Objects int
	// Bytes counts names, labels, annotations and specs.
	Bytes int64
}

// passed reports that items reach either bound.
func (l ObjectLimit) passed(items []Object) bool {
	var n int64
	for i := range items {
		n += items[i].size()
	}
	return len(items) >= l.Objects || n >= l.Bytes
}

// size is the text o holds.
func (o *Object) size() int64 {
	n := len(o.Name) + len(o.Spec)
	for k, v := range o.Labels {
		n += len(k) + len(v)
	}
	for k, v := range o.Annotations {
		n += len(k) + len(v)
	}
	return int64(n)
}

// ObjectObserver receives what a Follow learns of a Resource's objects, as
// a SliceObserver does of EndpointSlices.
type ObjectObserver interface {
	// Listed replaces every object known with these; more reports that
	// there are others past the limit.
	Listed(objects []Object, more bool)
	// Changed is an object created or changed since.
	Changed(o Object)
	// Deleted is the name of an object deleted since.
	Deleted(name string)
	// Current reports that nothing changed.
	Current()
	// Failed reports a list or watch that failed: the objects known stay
	// the last good ones, and the Follow tries again.
	Failed(err error)
}

// Objects follows custom objects and writes their conditions, for CRD
// sources (package documentation "Custom objects").
type Objects struct {
	c        *Client
	client   dynamic.Interface
	versions *versions
	pages    chan struct{}
}

// Objects returns the custom objects of a group that the client's service
// account may read. versions are those that the caller reads, such as v1beta1,
// in any order. An Object does not tell which of them it was read in, so they
// are to be alike but for their names.
func (c *Client) Objects(group string, versions ...string) (*Objects, error) {
	client, err := dynamic.NewForConfig(c.cfg)
	if err != nil {
		return nil, fmt.Errorf("kube: %w", err)
	}
	v, err := c.versions(group, versions)
	if err != nil {
		return nil, err
	}
	return &Objects{c: c, client: client, versions: v, pages: make(chan struct{}, maxPages)}, nil
}

// of returns the client of res in a version and a namespace, or of
// cluster-scoped objects with "".
func (o *Objects) of(res Resource, version, namespace string) dynamic.ResourceInterface {
	client := o.client.Resource(schema.GroupVersionResource{Group: res.Group, Version: version, Resource: res.Plural})
	if namespace == "" {
		return client
	}
	return client.Namespace(namespace)
}

// Follow keeps ob informed of the objects of res in namespace, or of a
// cluster-scoped res with "", until ctx ends. It lists their latest state
// first, never the API server's watch cache, which may be behind what
// another replica saw. backoff returns how long to wait after the n-th
// failure in a row, which is one in every version.
func (o *Objects) Follow(ctx context.Context, res Resource, namespace string, limit ObjectLimit, backoff func(failures int) time.Duration, ob ObjectObserver) {
	r := &reader{o: o, res: res, namespace: namespace}
	col := &collection[Object]{
		id: res.in(namespace), gate: o.pages, begin: r.begin, list: r.list, watch: r.watch,
		decode: func(obj runtime.Object) (Object, bool) {
			u, ok := obj.(*unstructured.Unstructured)
			if !ok {
				return Object{}, false
			}
			return objectOf(u), true
		},
		failure: r.failure, custom: true, enough: limit.passed,
	}
	col.follow(ctx, o.c, Start{}, false, backoff, objectObserver{ob})
}

// WriteConditions sets conditions in the status of obj, an object of res in
// namespace, and returns the object as it is afterwards. It is a server-side
// apply: it takes these conditions over from any other field manager and
// leaves those of other types alone. It is ErrChanged unless the object is
// still the one of obj.Version, so no condition lands on an object it is
// not about. It writes in the version that the objects are stored in, whichever
// one obj was read in: the conditions are the same in each.
func (o *Objects) WriteConditions(ctx context.Context, res Resource, namespace string, obj Object, conditions []Condition) (Object, error) {
	what := res.Kind + " " + obj.Name
	if namespace != "" {
		what += " of namespace " + namespace
	}
	list := make([]any, len(conditions))
	for i := range conditions {
		c := &conditions[i]
		v, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&metav1.Condition{
			Type: c.Type, Status: metav1.ConditionStatus(c.Status), ObservedGeneration: c.Generation,
			LastTransitionTime: metav1.NewTime(c.Since), Reason: c.Reason, Message: c.Message,
		})
		if err != nil {
			return Object{}, fmt.Errorf("the condition %s of %s: %w", c.Type, what, err)
		}
		list[i] = v
	}
	meta := map[string]any{"name": obj.Name, "resourceVersion": obj.Version}
	if namespace != "" {
		meta["namespace"] = namespace
	}
	version := o.versions.writes(res.Plural)
	apply := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": res.Group + "/" + version, "kind": res.Kind, "metadata": meta,
		"status": map[string]any{"conditions": list},
	}}
	rctx, cancel := o.c.withTimeout(ctx)
	defer cancel()
	answer, err := o.of(res, version, namespace).ApplyStatus(rctx, obj.Name, apply, metav1.ApplyOptions{FieldManager: o.c.cfg.UserAgent, Force: true})
	switch {
	case err == nil:
		return objectOf(answer), nil
	case apierrors.IsNotFound(err), apierrors.IsConflict(err):
		return Object{}, ErrChanged
	case apierrors.IsInvalid(err):
		return Object{}, fmt.Errorf("the status of %s: %w", what, ErrInvalid)
	default:
		return Object{}, objectsFailure("write", "the status of "+what, "patch on "+res.Plural+"/status."+res.Group, cause(rctx, err))
	}
}

// objectObserver passes what a follower tells on.
type objectObserver struct{ o ObjectObserver }

func (s objectObserver) listed(items []Object, more bool) { s.o.Listed(items, more) }
func (s objectObserver) changed(item Object)              { s.o.Changed(item) }
func (s objectObserver) deleted(item Object)              { s.o.Deleted(item.Name) }
func (s objectObserver) current()                         { s.o.Current() }
func (s objectObserver) failed(err error)                 { s.o.Failed(err) }

// objectOf keeps of u what an Object holds, its spec as text, so nothing
// of the decoded tree stays.
func objectOf(u *unstructured.Unstructured) Object {
	o := Object{
		Name: u.GetName(), Version: u.GetResourceVersion(), Generation: u.GetGeneration(),
		Labels: u.GetLabels(), Annotations: u.GetAnnotations(), Created: u.GetCreationTimestamp().Time,
	}
	if spec, ok := u.Object["spec"]; ok {
		// The tree holds what encoding/json decodes, so it always encodes.
		o.Spec, _ = json.Marshal(spec)
	}
	for _, f := range u.GetManagedFields() {
		if f.Subresource == "" && f.Time != nil {
			o.Changes = append(o.Changes, Change{Manager: f.Manager, Time: f.Time.Time})
		}
	}
	list, _, _ := unstructured.NestedSlice(u.Object, "status", "conditions")
	for _, v := range list {
		m, ok := v.(map[string]any)
		if !ok {
			continue
		}
		var c metav1.Condition
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(m, &c); err != nil {
			continue
		}
		o.Conditions = append(o.Conditions, Condition{
			Type: c.Type, Status: ConditionStatus(c.Status), Reason: c.Reason, Message: c.Message,
			Generation: c.ObservedGeneration, Since: c.LastTransitionTime.Time,
		})
	}
	return o
}
