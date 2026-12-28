// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package schema

import (
	"bytes"
	"encoding/json"
	"io/fs"
	pathpkg "path"
	"strings"
	"testing"
)

func TestViews(t *testing.T) {
	views := map[string][]byte{
		"ruralz/v1alpha1/authoring.schema.json": AuthoringV1alpha1(),
		"ruralz/v1alpha1/rendered.schema.json":  RenderedV1alpha1(),
		"ruralz/v1beta1/authoring.schema.json":  AuthoringV1beta1(),
		"ruralz/v1beta1/rendered.schema.json":   RenderedV1beta1(),
	}
	for path, data := range views {
		var doc struct {
			Schema     string         `json:"$schema"`
			Defs       map[string]any `json:"$defs"`
			Properties struct {
				APIVersion struct {
					Const string `json:"const"`
				} `json:"apiVersion"`
			} `json:"properties"`
		}
		if err := json.Unmarshal(data, &doc); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		if doc.Schema != "https://json-schema.org/draft/2020-12/schema" {
			t.Errorf("%s: $schema = %q", path, doc.Schema)
		}
		if doc.Properties.APIVersion.Const != pathpkg.Dir(path) {
			t.Errorf("%s: apiVersion is %q, want the version of its directory", path, doc.Properties.APIVersion.Const)
		}
		for _, kind := range []string{"Gateway", "Route", "Upstream", "Policy", "Plugin", "Consumer", "AIProvider", "AIModel", "Environment", "Cluster"} {
			if _, ok := doc.Defs[kind]; !ok {
				t.Errorf("%s: no definition for %s", path, kind)
			}
		}
		fromFS, err := fs.ReadFile(FS(), path)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(fromFS, data) {
			t.Errorf("%s: FS and accessor differ", path)
		}
	}
}

// TestFSHoldsNothingElse checks that every embedded file has an accessor.
func TestFSHoldsNothingElse(t *testing.T) {
	var files int
	if err := fs.WalkDir(FS(), ".", func(_ string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			files++
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if files != 4 {
		t.Errorf("%d schema files, want the two views of the two versions", files)
	}
}

func TestAccessorsReturnCopies(t *testing.T) {
	for name, view := range map[string]func() []byte{
		"AuthoringV1alpha1": AuthoringV1alpha1, "RenderedV1alpha1": RenderedV1alpha1,
		"AuthoringV1beta1": AuthoringV1beta1, "RenderedV1beta1": RenderedV1beta1,
	} {
		view()[0] = 'x'
		if view()[0] == 'x' {
			t.Errorf("%s exposes the embedded bytes", name)
		}
	}
}

// TestM1Definitions checks the embedded views carry the definitions M1
// adds (the Response Cache connection; the zone map entry of both State
// Store connections; the inline JSON Schema of validation.json-schema; the
// client TLS blocks of Upstreams and of the OTLP collector) and that only
// the authoring view defines the ${VAR} alternative.
func TestM1Definitions(t *testing.T) {
	for path, data := range map[string][]byte{
		"v1alpha1 authoring": AuthoringV1alpha1(), "v1alpha1 rendered": RenderedV1alpha1(),
		"v1beta1 authoring": AuthoringV1beta1(), "v1beta1 rendered": RenderedV1beta1(),
	} {
		var doc struct {
			Defs map[string]json.RawMessage `json:"$defs"`
		}
		if err := json.Unmarshal(data, &doc); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		for _, name := range []string{"StateStoreCache", "StateStoreZone", "JSONSchemaDocument", "UpstreamTLS", "OTLPTLS"} {
			if _, ok := doc.Defs[name]; !ok {
				t.Errorf("%s: no definition %s", path, name)
			}
		}
		if _, ok := doc.Defs["Substitution"]; ok != strings.HasSuffix(path, "authoring") {
			t.Errorf("%s: Substitution defined = %v", path, ok)
		}
	}
}
