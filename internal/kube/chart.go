// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package kube

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/rest"
)

const (
	// chartUserAgent names the Helm chart's helper to the API server.
	chartUserAgent = "ruralz-control-kube"
	// podPage is how many pods one list request asks for, which keeps each
	// answer within MaxBodyBytes.
	podPage = 50
)

// ErrConflict is a ConfigMap or Secret that changed since it was read, or
// that another writer created first: read it again.
var ErrConflict = errors.New("the object changed since it was read")

// Kind is the kind of a DataObject.
type Kind string

// The kinds the chart's Jobs read and write.
const (
	KindConfigMap Kind = "ConfigMap"
	KindSecret    Kind = "Secret"
)

// DataObject is the data of one ConfigMap or Secret of the client's namespace
// at one version.
type DataObject struct {
	Kind Kind
	Name string
	// Data holds the values by key.
	Data map[string]string

	// config and secret are the object as read, whose other fields a write
	// keeps; both are nil for one that does not exist.
	config *corev1.ConfigMap
	secret *corev1.Secret
}

// Exists reports whether the object existed when it was read or written.
func (o DataObject) Exists() bool { return o.config != nil || o.secret != nil }

// Pod is the state of one pod the chart's Jobs act on.
type Pod struct {
	Name string
	// UID tells the pod from another one of its name.
	UID string
	// IP is its address, empty until it has one.
	IP string
	// Ready is its Ready condition.
	Ready bool
	// Deleting reports a pod being deleted.
	Deleting bool
	// Init holds the state of each init container that has one, by name.
	Init map[string]InitContainer
}

// InitContainer is the state of one init container.
type InitContainer struct {
	// Run is the restart count of the run that is under way or, once a run
	// failed, of the next one.
	Run int
	// Done reports that it ended with exit code 0 and does not run again.
	Done bool
	// Finished is when its latest ended run ended, zero before one did.
	Finished time.Time
	// Message is the termination message of that run.
	Message string
}

// Chart makes the API calls of the Helm chart's helper
// (docs/operations/01-deployment-topologies.md "T4"), in the namespace of
// the pod it runs in: it lists the ruralz-control pods, and reads, creates
// and updates the ConfigMaps and the Secret the chart's Jobs keep, each
// request within RequestTimeout and its answer within MaxBodyBytes. Each
// write names the version it read, so two Jobs never overwrite each
// other's.
type Chart struct {
	namespace string
	labels    map[string]string
	core      corev1client.CoreV1Interface
}

// Chart returns the Helm chart helper's calls; labels are set on each
// object they create.
func (c *Client) Chart(labels map[string]string) (*Chart, error) {
	cfg := rest.CopyConfig(c.cfg)
	cfg.UserAgent = chartUserAgent
	// The helper sends a few small objects, which gain nothing from
	// protobuf.
	cfg.ContentType = runtime.ContentTypeJSON
	core, err := corev1client.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("kube: %w", err)
	}
	return &Chart{namespace: c.namespace, labels: maps.Clone(labels), core: core}, nil
}

// Pods lists the pods that selector, a label selector, matches.
func (c *Chart) Pods(ctx context.Context, selector string) ([]Pod, error) {
	var out []Pod
	opts := metav1.ListOptions{LabelSelector: selector, Limit: podPage}
	for {
		list, err := c.podPage(ctx, opts)
		if err != nil {
			return nil, c.failure("list", "pods", err)
		}
		for i := range list.Items {
			out = append(out, podOf(&list.Items[i]))
		}
		if list.Continue == "" {
			return out, nil
		}
		opts.Continue = list.Continue
	}
}

// podPage requests one page of a list of pods.
func (c *Chart) podPage(ctx context.Context, opts metav1.ListOptions) (*corev1.PodList, error) {
	ctx, cancel := context.WithTimeout(ctx, RequestTimeout)
	defer cancel()
	return c.core.Pods(c.namespace).List(ctx, opts)
}

// podOf returns the state of p.
func podOf(p *corev1.Pod) Pod {
	out := Pod{
		Name: p.Name, UID: string(p.UID), IP: p.Status.PodIP, Deleting: p.DeletionTimestamp != nil,
		Init: make(map[string]InitContainer, len(p.Status.InitContainerStatuses)),
	}
	for _, cond := range p.Status.Conditions {
		if cond.Type == corev1.PodReady {
			out.Ready = cond.Status == corev1.ConditionTrue
		}
	}
	for _, st := range p.Status.InitContainerStatuses {
		ic := InitContainer{Run: int(st.RestartCount)}
		last := st.State.Terminated
		if last == nil {
			last = st.LastTerminationState.Terminated
		}
		if last != nil {
			ic.Finished, ic.Message = last.FinishedAt.Time, last.Message
			ic.Done = st.State.Terminated != nil && last.ExitCode == 0
			if !ic.Done && st.State.Running == nil {
				// The kubelet counts a restart when the next run starts.
				ic.Run++
			}
		}
		out.Init[st.Name] = ic
	}
	return out
}

// Get reads the object of kind named name; one that does not exist is no
// error, and Exists reports it.
func (c *Chart) Get(ctx context.Context, kind Kind, name string) (DataObject, error) {
	ctx, cancel := context.WithTimeout(ctx, RequestTimeout)
	defer cancel()
	o := DataObject{Kind: kind, Name: name, Data: map[string]string{}}
	var err error
	if kind == KindSecret {
		var s *corev1.Secret
		if s, err = c.core.Secrets(c.namespace).Get(ctx, name, metav1.GetOptions{}); err == nil {
			return secretObject(s), nil
		}
	} else {
		var m *corev1.ConfigMap
		if m, err = c.core.ConfigMaps(c.namespace).Get(ctx, name, metav1.GetOptions{}); err == nil {
			return configObject(m), nil
		}
	}
	if apierrors.IsNotFound(err) {
		return o, nil
	}
	return DataObject{}, c.failure("get", string(kind)+" "+c.namespace+"/"+name, err)
}

// Put writes o with its Data and returns it as stored: it creates one
// that did not exist when o was read, else updates that version, keeping
// the object's other fields. It fails with ErrConflict when the object
// changed since.
func (c *Chart) Put(ctx context.Context, o DataObject) (DataObject, error) {
	ctx, cancel := context.WithTimeout(ctx, RequestTimeout)
	defer cancel()
	verb := "update"
	if !o.Exists() {
		verb = "create"
	}
	stored, err := c.put(ctx, o)
	switch {
	case err == nil:
		return stored, nil
	case apierrors.IsConflict(err), apierrors.IsAlreadyExists(err), apierrors.IsNotFound(err):
		// An update of an object deleted since it was read is a conflict
		// too: read again, it does not exist, and the write creates it.
		return DataObject{}, fmt.Errorf("%s %s/%s: %w", o.Kind, c.namespace, o.Name, ErrConflict)
	default:
		return DataObject{}, c.failure(verb, string(o.Kind)+" "+c.namespace+"/"+o.Name, err)
	}
}

// put sends the write of o.
func (c *Chart) put(ctx context.Context, o DataObject) (DataObject, error) {
	meta := metav1.ObjectMeta{Name: o.Name, Namespace: c.namespace, Labels: maps.Clone(c.labels)}
	if o.Kind == KindSecret {
		data := make(map[string][]byte, len(o.Data))
		for k, v := range o.Data {
			data[k] = []byte(v)
		}
		if o.secret == nil {
			s, err := c.core.Secrets(c.namespace).Create(ctx, &corev1.Secret{ObjectMeta: meta, Type: corev1.SecretTypeOpaque, Data: data}, metav1.CreateOptions{})
			if err != nil {
				return DataObject{}, err
			}
			return secretObject(s), nil
		}
		next := o.secret.DeepCopy()
		next.Data = data
		s, err := c.core.Secrets(c.namespace).Update(ctx, next, metav1.UpdateOptions{})
		if err != nil {
			return DataObject{}, err
		}
		return secretObject(s), nil
	}
	if o.config == nil {
		m, err := c.core.ConfigMaps(c.namespace).Create(ctx, &corev1.ConfigMap{ObjectMeta: meta, Data: o.Data}, metav1.CreateOptions{})
		if err != nil {
			return DataObject{}, err
		}
		return configObject(m), nil
	}
	next := o.config.DeepCopy()
	next.Data = o.Data
	m, err := c.core.ConfigMaps(c.namespace).Update(ctx, next, metav1.UpdateOptions{})
	if err != nil {
		return DataObject{}, err
	}
	return configObject(m), nil
}

// secretObject returns the DataObject of s.
func secretObject(s *corev1.Secret) DataObject {
	data := make(map[string]string, len(s.Data))
	for k, v := range s.Data {
		data[k] = string(v)
	}
	return DataObject{Kind: KindSecret, Name: s.Name, Data: data, secret: s}
}

// configObject returns the DataObject of m.
func configObject(m *corev1.ConfigMap) DataObject {
	data := maps.Clone(m.Data)
	if data == nil {
		data = map[string]string{}
	}
	return DataObject{Kind: KindConfigMap, Name: m.Name, Data: data, config: m}
}

// failure names the call and a fixed reason for err: the API status, never
// the response, or the transport's error.
func (c *Chart) failure(verb, what string, err error) error {
	var st apierrors.APIStatus
	switch {
	case apierrors.IsForbidden(err):
		return fmt.Errorf("the service account may not %s kubernetes %s", verb, what)
	case apierrors.IsUnauthorized(err):
		return fmt.Errorf("the API server refused the service account's token (%s kubernetes %s)", verb, what)
	case errors.As(err, &st) && st.Status().Code != 0:
		code := int(st.Status().Code)
		return fmt.Errorf("the API server answered %d %s (%s kubernetes %s)", code, http.StatusText(code), verb, what)
	case errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("%s kubernetes %s: the request timed out", verb, what)
	default:
		return fmt.Errorf("%s kubernetes %s: %w", verb, what, err)
	}
}
