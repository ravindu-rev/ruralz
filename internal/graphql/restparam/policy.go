// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package restparam

import (
	"strings"

	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// written is what Policies write into a request.
type written struct {
	// query and header have the names of the parameters and, in lower case, of the header
	// fields that they set, add to or remove. One is true when nothing is left of what
	// the client gave, whatever the request has.
	query, header map[string]bool
	// body is the first Policy that writes the body, and plugin the first of type plugin,
	// each "" for none.
	body, plugin string
}

// writes returns what policies write into a request.
func writes(policies []*hub.Resource) *written {
	w := &written{query: map[string]bool{}, header: map[string]bool{}}
	for _, r := range policies {
		p, ok := hub.Object[v1alpha1.Policy](r)
		if !ok || p == nil {
			continue
		}
		if p.Spec.Type == v1alpha1.PolicyTypePlugin && w.plugin == "" {
			w.plugin = r.Name
		}
		always := p.Spec.When == ""
		switch c := r.Config.(type) {
		case *v1alpha1.HeadersConfig:
			if c != nil && c.Request != nil {
				w.headers(c.Request, always)
			}
		case *v1alpha1.TransformRequestConfig:
			if c != nil && w.transform(c, always) && w.body == "" {
				w.body = r.Name
			}
		default:
		}
	}
	return w
}

// headers adds what a headers Policy does, which runs always or only for some requests.
func (w *written) headers(c *v1alpha1.HeaderRequestOps, always bool) {
	for i := range c.Set {
		mark(w.header, strings.ToLower(c.Set[i].Name), always)
	}
	for i := range c.Add {
		mark(w.header, strings.ToLower(c.Add[i].Name), false)
	}
	for _, name := range c.Remove {
		mark(w.header, strings.ToLower(name), always)
	}
}

// transform adds what a transform.request Policy does, which runs always or only for some
// requests, and reports whether it writes the body.
func (w *written) transform(c *v1alpha1.TransformRequestConfig, always bool) (body bool) {
	write := func(t v1alpha1.TransformRequestTarget, name string) {
		switch t {
		case v1alpha1.TransformRequestTargetHeader:
			mark(w.header, strings.ToLower(name), always)
		case v1alpha1.TransformRequestTargetQuery:
			mark(w.query, name, always)
		case v1alpha1.TransformRequestTargetBody:
			body = true
		case v1alpha1.TransformRequestTargetPath:
		}
	}
	for i := range c.Set {
		write(c.Set[i].Target, c.Set[i].Name)
	}
	for i := range c.Remove {
		write(c.Remove[i].Target, c.Remove[i].Name)
	}
	return body || c.Body != "" || len(c.ArrayOps) > 0 || len(c.Replace) > 0
}

// mark records that a Policy writes what has a name, always or for some requests.
func mark(names map[string]bool, name string, always bool) {
	names[name] = names[name] || always
}
