// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package pipeline

import (
	"errors"
	"fmt"
	"slices"

	"github.com/ravindu-rev/ruralz/internal/config/convert"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
	"github.com/ravindu-rev/ruralz/internal/config/validate"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// withToolSchemas returns b with schemas, the input schemas stage H built, each
// in the place of the inputSchemaFrom of its ai.mcp tool, so that the canonical
// form holds what a Node serves and the digest covers it
// (docs/architecture/06-ai-llm-gateway.md "MCP Server"). schemas are in the
// order of validate.Result.ToolSchemas. Canonical content holds no
// inputSchemaFrom, so b comes back as it is when such content enters again. An
// error is a fault of the release.
func (p *Pipeline) withToolSchemas(b *hub.Bundle, schemas []validate.ToolSchema, files *tree.FileTable) (*hub.Bundle, error) {
	var out []*hub.Resource
	for len(schemas) > 0 {
		policy := schemas[0].Policy
		n := slices.IndexFunc(schemas, func(s validate.ToolSchema) bool { return s.Policy != policy })
		if n < 0 {
			n = len(schemas)
		}
		r, err := p.withSchemas(b, policy, schemas[:n], files)
		if err != nil {
			return nil, fmt.Errorf("pipeline: the input schemas of Policy %q: %w", policy, err)
		}
		out, schemas = append(out, r), schemas[n:]
	}
	if len(out) == 0 {
		return b, nil
	}
	return b.With(out...), nil
}

// withSchemas returns the ai.mcp Policy of b with schemas in its tools, each at
// the position of the inputSchemaFrom it takes the place of.
func (p *Pipeline) withSchemas(b *hub.Bundle, policy string, schemas []validate.ToolSchema, files *tree.FileTable) (*hub.Resource, error) {
	r, ok := b.Get(hub.ID{Kind: v1alpha1.KindPolicy, Name: policy})
	if !ok {
		return nil, errors.New("the Bundle holds no such Policy")
	}
	root := r.Tree.Clone()
	tools, ok := root.At(diag.Path{diag.Field("spec"), diag.Field("config"), diag.Field("tools")})
	if !ok {
		return nil, errors.New("the Policy has no tools")
	}
	// Both lists are in document order.
	for _, tool := range tools.Items {
		name, _ := tool.Get("name")
		from, ok := tool.Get("inputSchemaFrom")
		if !ok || len(schemas) == 0 || name == nil || name.Text != schemas[0].Tool {
			continue
		}
		schema := schemas[0].Schema
		schema.Pos = from.Pos
		tool.Delete("inputSchemaFrom")
		tool.Set("inputSchema", from.Pos, schema)
		schemas = schemas[1:]
	}
	if len(schemas) > 0 {
		return nil, fmt.Errorf("no tool %q has inputSchemaFrom", schemas[0].Tool)
	}
	// Stage G puts the members in their order and decodes the Policy again; its
	// findings are those of the first time.
	out, ds := p.defaults.Resource(&tree.Resource{ID: r.ID, APIVersion: convert.HubAPIVersion, Root: root, Start: root.Pos}, files)
	if out == nil {
		return nil, fmt.Errorf("stage G refuses them: %v", ds)
	}
	out.Source = r.Source
	return out, nil
}
