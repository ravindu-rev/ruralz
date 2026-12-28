// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package render

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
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
// webhook for.
//
// Between two apiVersions with the same fields (convert.Registry.Alike) the
// result is the text of object with another apiVersion and nothing else:
// unknown fields, numbers no Bundle may hold, the annotation another
// release's converter left, and all the metadata and status of the API server
// stay to the byte, and it takes no memory but the result's. Any other pair
// converts as Convert converts a document of a Bundle, ${VAR} text as
// authored: everything the configuration does not define stays as it is, and
// the result is JSON without white space, its members in the order of object.
//
// An object that is no JSON object, that has no kind, or whose apiVersion or
// target is not served (RZ-CFG-007), and an error of the converter, return
// diagnostics and no object. A diagnostic names the resource and the field,
// and no position, since no file holds the object; one about an apiVersion
// names it as a Bundle does. The nesting and the numbers that a Bundle bounds
// are no error here: a webhook that refuses a stored object keeps the API
// server from reading it.
func ConvertObject(ctx context.Context, object []byte, target string, conv *convert.Registry) ([]byte, diag.List, error) {
	if conv == nil {
		return nil, nil, fmt.Errorf("%w: no converter registry", ErrOptions)
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if out, ok := renamed(object, target, conv); ok {
		return out, nil, nil
	}
	docs, ds, err := profile.Parse(ctx, object, 0, "", profile.FormatJSON, profile.Options{
		MaxBytes: len(object) + 1, MaxDepth: jsonval.MaxDepthLimit, ExactNumbers: true,
	})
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

// renamed returns object with target as its apiVersion when nothing else
// tells the two versions apart. It is false for a pair that a converter
// rewrites and for an object that is not a resource, which the caller reports.
func renamed(object []byte, target string, conv *convert.Registry) ([]byte, bool) {
	s := jsonval.NewScanner(object, jsonval.ScanOptions{MaxDepth: jsonval.MaxDepthLimit, AllowDuplicateNames: true})
	if t, err := s.Next(); err != nil || t.Kind != jsonval.KindObjectStart {
		return nil, false
	}
	var version jsonval.Token
	versions, kinds := 0, 0
	for {
		t, err := s.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, false
		}
		if s.Depth() != 1 || t.Kind != jsonval.KindName {
			continue
		}
		name := s.Text(t)
		if name != "apiVersion" && name != "kind" {
			continue
		}
		if t, err = s.Next(); err != nil || t.Kind != jsonval.KindString {
			return nil, false
		}
		if name == "kind" {
			if s.Text(t) == "" {
				return nil, false
			}
			kinds++
			continue
		}
		version, versions = t, versions+1
	}
	if versions != 1 || kinds != 1 || !conv.Alike(inBundle(s.Text(version)), inBundle(target)) {
		return nil, false
	}
	out := make([]byte, 0, len(object)+len(target)+2)
	out, err := jsonval.AppendString(append(out, object[:version.Offset]...), target)
	if err != nil {
		return nil, false
	}
	return append(out, object[version.End:]...), true
}

// inBundle returns the name apiVersion has in a Bundle: itself, or for one of
// the CustomResourceDefinitions the same version in the Bundle's group.
func inBundle(apiVersion string) string {
	if v, ok := strings.CutPrefix(apiVersion, objectGroup); ok {
		return bundleGroup + v
	}
	return apiVersion
}
