// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package render

import (
	"bytes"
	"context"
	"fmt"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/config/convert"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/profile"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// bundleGroup and objectGroup are the groups of the configuration's
// apiVersions, in a Bundle and in the CustomResourceDefinitions, which
// differ in nothing else (docs/architecture/02-configuration-model.md
// "Kubernetes mapping").
const (
	bundleGroup = "ruralz/"
	objectGroup = "ruralz.io/"
)

// ConvertObject rewrites object, one resource as the Kubernetes API server
// holds it, under apiVersion target, such as ruralz.io/v1beta1: what a
// CustomResourceDefinition that serves several versions asks its conversion
// webhook for. The object is converted as Convert converts a document of a
// Bundle, ${VAR} text as authored. Everything the configuration does not
// define, status and the metadata of the API server among it, stays as it
// is. The result is JSON without white space, its members in the order of
// object.
//
// An object that is no JSON object, that has no kind, or whose apiVersion or
// target is not served (RZ-CFG-007), and an error of the converter, return
// diagnostics and no object. A diagnostic names the resource and the field,
// and no position, since no file holds the object; one about an apiVersion
// names it as a Bundle does. The nesting that a Bundle bounds is not an
// error here: a webhook that refuses a stored object keeps the API server
// from reading it.
func ConvertObject(ctx context.Context, object []byte, target string, conv *convert.Registry) ([]byte, diag.List, error) {
	if conv == nil {
		return nil, nil, fmt.Errorf("%w: no converter registry", ErrOptions)
	}
	docs, ds, err := profile.Parse(ctx, object, 0, "", profile.FormatJSON, profile.Options{MaxDepth: jsonval.MaxDepthLimit})
	if err != nil {
		return nil, nil, err
	}
	var out *tree.Node
	if !ds.HasErrors() && len(docs) == 1 {
		doc := docs[0].Root
		if v, ok := doc.Get("apiVersion"); ok && v.Kind == tree.KindString {
			v.Text = inBundle(v.Text)
		}
		if stringMember(doc, "kind") == "" {
			ds = diag.List{{Code: CodeUnserved, Severity: diag.SeverityError, Path: diag.Path{diag.Field("kind")}, Message: "kind is required"}}
		} else {
			out, ds = convertDocument(conv, "", doc, inBundle(target))
		}
	}
	for i := range ds {
		ds[i].Location, ds[i].Related = diag.Location{}, nil
	}
	if ds.HasErrors() || out == nil {
		return nil, ds, nil
	}
	if v, ok := out.Get("apiVersion"); ok {
		v.Text = target
	}
	var buf bytes.Buffer
	if err := profile.EncodeJSON(&buf, out, profile.EncodeOptions{Verbatim: true, Compact: true}); err != nil {
		return nil, nil, fmt.Errorf("render: %w", err)
	}
	return buf.Bytes(), ds, nil
}

// inBundle returns the name apiVersion has in a Bundle: itself, or for one of
// the CustomResourceDefinitions the same version in the Bundle's group.
func inBundle(apiVersion string) string {
	if v, ok := strings.CutPrefix(apiVersion, objectGroup); ok {
		return bundleGroup + v
	}
	return apiVersion
}
