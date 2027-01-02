// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package kube

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
)

// definitions are the CustomResourceDefinitions as the API server serves
// them, and definitionKind is their kind.
const (
	definitionsGroup   = "apiextensions.k8s.io"
	definitionsVersion = "v1"
	definitionsPlural  = "customresourcedefinitions"
	definitionKind     = "CustomResourceDefinition"
)

// ConversionManager is the field manager of every spec.conversion that Ruralz
// Control and the Helm chart write.
const ConversionManager = "ruralz-control-webhook"

// ErrNoDefinition is a CustomResourceDefinition that is not installed.
var ErrNoDefinition = errors.New("it is not installed")

// Definition is what a CustomResourceDefinition says of its kind, of its
// versions and of what converts between them.
type Definition struct {
	Name string
	// Version is its resourceVersion.
	Version string
	// Group and Kind are the group and the kind it defines.
	Group, Kind string
	// Served are the versions that it serves, such as v1alpha1, and Storage is
	// the one its objects are stored in.
	Served  []string
	Storage string
	// Webhook converts the objects; without one the API server only changes
	// their apiVersion.
	Webhook *ConversionWebhook
}

// ConversionWebhook is what the API server asks for objects in another
// version: a Service's port and path, or a URL.
type ConversionWebhook struct {
	URL                      string
	Namespace, Service, Path string
	Port                     int
	// CABundle are the certificates that the webhook's is verified against,
	// in PEM.
	CABundle []byte
	// ReviewVersions are the versions of ConversionReview it takes.
	ReviewVersions []string
}

// LeadsTo reports whether w is a webhook of the Service name in namespace,
// whatever else a definition says of it.
func (w *ConversionWebhook) LeadsTo(namespace, name string) bool {
	return w != nil && w.URL == "" && w.Namespace == namespace && w.Service == name
}

// definitionObject is the part of a CustomResourceDefinition that a
// Definition is made of.
type definitionObject struct {
	Metadata struct {
		Name            string `json:"name"`
		ResourceVersion string `json:"resourceVersion"`
	} `json:"metadata"`
	Spec struct {
		Group string `json:"group"`
		Names struct {
			Kind string `json:"kind"`
		} `json:"names"`
		Versions []struct {
			Name    string `json:"name"`
			Served  bool   `json:"served"`
			Storage bool   `json:"storage"`
		} `json:"versions"`
		Conversion struct {
			Strategy string `json:"strategy"`
			Webhook  *struct {
				ClientConfig struct {
					URL     string `json:"url"`
					Service *struct {
						Namespace string `json:"namespace"`
						Name      string `json:"name"`
						Path      string `json:"path"`
						// Port is 443 for the API server when it is left out.
						Port *int64 `json:"port"`
					} `json:"service"`
					CABundle string `json:"caBundle"`
				} `json:"clientConfig"`
				ConversionReviewVersions []string `json:"conversionReviewVersions"`
			} `json:"webhook"`
		} `json:"conversion"`
	} `json:"spec"`
}

// Definitions reads CustomResourceDefinitions and writes what converts their
// objects (package documentation "Definitions").
type Definitions struct {
	c      *Client
	client dynamic.ResourceInterface
}

// Definitions returns the CustomResourceDefinitions the client's service
// account may read.
func (c *Client) Definitions() (*Definitions, error) {
	client, err := dynamic.NewForConfig(c.cfg)
	if err != nil {
		return nil, fmt.Errorf("kube: %w", err)
	}
	return &Definitions{c: c, client: client.Resource(schema.GroupVersionResource{Group: definitionsGroup, Version: definitionsVersion, Resource: definitionsPlural})}, nil
}

// Get returns the definition name, such as routes.ruralz.io.
func (d *Definitions) Get(ctx context.Context, name string) (Definition, error) {
	rctx, cancel := d.c.withTimeout(ctx)
	defer cancel()
	u, err := d.client.Get(rctx, name, metav1.GetOptions{})
	if err != nil {
		return Definition{}, d.failure("read", name, "get", cause(rctx, err))
	}
	return definitionOf(u)
}

// Convert has webhook, which is that of a Service, convert the objects of def,
// or none with nil, and returns the definition as it is afterwards. It writes
// spec.conversion alone, as the field manager manager and whoever owned it
// before. It is ErrChanged unless the definition is still the one of
// def.Version.
func (d *Definitions) Convert(ctx context.Context, manager string, def Definition, webhook *ConversionWebhook) (Definition, error) {
	rctx, cancel := d.c.withTimeout(ctx)
	defer cancel()
	u, err := d.convert(rctx, manager, def, webhook)
	if apierrors.IsNotFound(err) || apierrors.IsConflict(err) {
		return Definition{}, ErrChanged
	}
	if err != nil {
		return Definition{}, d.failure("write", def.Name, "patch", cause(rctx, err))
	}
	return definitionOf(u)
}

// convert applies the webhook on the server, which takes its fields over from
// any other manager. An apply takes nothing out that another manager owns as
// well, so a merge patch does that.
func (d *Definitions) convert(ctx context.Context, manager string, def Definition, webhook *ConversionWebhook) (*unstructured.Unstructured, error) {
	metadata := map[string]any{"resourceVersion": def.Version}
	if webhook == nil {
		patch, err := json.Marshal(map[string]any{"metadata": metadata, "spec": map[string]any{"conversion": map[string]any{"strategy": "None", "webhook": nil}}})
		if err != nil {
			return nil, err
		}
		return d.client.Patch(ctx, def.Name, types.MergePatchType, patch, metav1.PatchOptions{FieldManager: manager})
	}
	versions := make([]any, len(webhook.ReviewVersions))
	for i, v := range webhook.ReviewVersions {
		versions[i] = v
	}
	metadata["name"] = def.Name
	apply := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": definitionsGroup + "/" + definitionsVersion, "kind": definitionKind, "metadata": metadata,
		"spec": map[string]any{"conversion": map[string]any{"strategy": "Webhook", "webhook": map[string]any{
			"clientConfig": map[string]any{
				"service":  map[string]any{"namespace": webhook.Namespace, "name": webhook.Service, "path": webhook.Path, "port": int64(webhook.Port)},
				"caBundle": base64.StdEncoding.EncodeToString(webhook.CABundle),
			},
			"conversionReviewVersions": versions,
		}}},
	}}
	return d.client.Apply(ctx, def.Name, apply, metav1.ApplyOptions{FieldManager: manager, Force: true})
}

// failure says why a definition was not read or written.
func (d *Definitions) failure(verb, name, right string, err error) error {
	what := "the " + definitionKind + " " + name
	switch {
	case apierrors.IsNotFound(err):
		return fmt.Errorf("%s: %w", what, ErrNoDefinition)
	case apierrors.IsInvalid(err):
		return fmt.Errorf("%s: %w", what, ErrInvalid)
	default:
		return describe(verb, what, right+" on "+definitionsPlural+"."+definitionsGroup, err)
	}
}

// definitionOf reads a definition as the API server serves it.
func definitionOf(u *unstructured.Unstructured) (Definition, error) {
	var o definitionObject
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, &o); err != nil {
		return Definition{}, fmt.Errorf("the %s %s: %w", definitionKind, u.GetName(), err)
	}
	def := Definition{Name: o.Metadata.Name, Version: o.Metadata.ResourceVersion, Group: o.Spec.Group, Kind: o.Spec.Names.Kind}
	for _, v := range o.Spec.Versions {
		if v.Served {
			def.Served = append(def.Served, v.Name)
		}
		if v.Storage {
			def.Storage = v.Name
		}
	}
	w := o.Spec.Conversion.Webhook
	if o.Spec.Conversion.Strategy != "Webhook" || w == nil {
		return def, nil
	}
	ca, err := base64.StdEncoding.DecodeString(w.ClientConfig.CABundle)
	if err != nil {
		return Definition{}, fmt.Errorf("the caBundle of the %s %s: %w", definitionKind, def.Name, err)
	}
	def.Webhook = &ConversionWebhook{URL: w.ClientConfig.URL, CABundle: ca, ReviewVersions: w.ConversionReviewVersions}
	if s := w.ClientConfig.Service; s != nil {
		def.Webhook.Namespace, def.Webhook.Service, def.Webhook.Path, def.Webhook.Port = s.Namespace, s.Name, s.Path, 443
		if s.Port != nil {
			def.Webhook.Port = int(*s.Port)
		}
	}
	return def, nil
}

// Reads reports whether the API server has an object of res in namespace, or
// in the cluster with "": it reads one in version, which takes a conversion
// where the object is stored in another one. An error is ErrFailed unless the
// API server refused the request or was not reached.
func (o *Objects) Reads(ctx context.Context, res Resource, version, namespace string) (bool, error) {
	rctx, cancel := o.c.withTimeout(ctx)
	defer cancel()
	l, err := o.of(res, version, namespace).List(rctx, metav1.ListOptions{Limit: 1})
	if err != nil {
		return false, objectsFailure("read", res.in(namespace)+" in "+res.Group+"/"+version, "list on "+res.String(), cause(rctx, err))
	}
	return len(l.Items) > 0, nil
}

// maxFailure bounds what is passed on of the API server's text.
const maxFailure = 1024

// conversionFailure returns the API server's text about a conversion webhook
// that failed, "" for any other error. Only the API server knows why it does
// not reach the webhook, and the text holds nothing of an object but its name.
// A watch puts words of its own before it.
func conversionFailure(err error) string {
	var st apierrors.APIStatus
	if !errors.As(err, &st) {
		return ""
	}
	at := strings.Index(st.Status().Message, "conversion webhook for ")
	if at < 0 {
		return ""
	}
	text := st.Status().Message[at:]
	if len(text) > maxFailure {
		text = strings.ToValidUTF8(text[:maxFailure], "")
	}
	return text
}
