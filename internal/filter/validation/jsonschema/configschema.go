// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package jsonschema

import (
	"encoding/json"
	"errors"

	"github.com/ravindu-rev/ruralz/internal/config/hub"
)

// ConfigSchemas is the hub.ConfigSchemas of every binary: a Plugin
// configSchema compiles under the rules of CompileSchema, the rules of a
// validation.json-schema schema, as both are JSON Schema a Bundle authors
// for a Node to evaluate (docs/architecture/02-configuration-model.md
// "Plugin").
type ConfigSchemas struct{}

// Compile-time check of the contract.
var _ hub.ConfigSchemas = ConfigSchemas{}

// Compile compiles doc with CompileSchema. A document that does not
// encode as JSON is one issue at the root.
func (ConfigSchemas) Compile(doc map[string]any) (hub.ConfigSchema, []hub.SchemaIssue) {
	raw, err := json.Marshal(doc)
	if err != nil {
		return nil, []hub.SchemaIssue{{Message: "the configSchema is not JSON: " + err.Error()}}
	}
	s, err := CompileSchema(raw)
	if err == nil {
		return s, nil
	}
	var ce *CompileError
	if !errors.As(err, &ce) || len(ce.Issues) == 0 {
		return nil, []hub.SchemaIssue{{Message: err.Error()}}
	}
	out := make([]hub.SchemaIssue, len(ce.Issues))
	for i, is := range ce.Issues {
		out[i] = hub.SchemaIssue{Pointer: is.Pointer, Message: is.Message}
	}
	return nil, out
}
