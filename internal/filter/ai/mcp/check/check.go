// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package check is the offline check of the ai.mcp Policy type
// (docs/architecture/06-ai-llm-gateway.md "MCP Server";
// docs/architecture/02-configuration-model.md "Registered from feature
// documents"): the rules of its config that the schema cannot state, which
// stage H runs in every binary through
// internal/filter/builtin/checks.Table(), and which Problem gives the
// Filter's Factory. A tool's inputSchema and outputSchema compile as a Node
// compiles them (internal/filter/validation/jsonschema) and have a root of
// type object, the x-mcp-header annotations of an inputSchema are ones a
// client takes (internal/ai/mcpschema), and an allowOrigins entry is an
// origin that a browser can send. What a tool takes from its Route, its
// method and the body schema that inputSchemaFrom names included, is a rule
// of stage H itself (RZ-CFG-060, RZ-CFG-005).
package check

import (
	"encoding/json"
	"errors"

	"github.com/ravindu-rev/ruralz/internal/ai/mcpschema"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter/cors"
	"github.com/ravindu-rev/ruralz/internal/filter/validation/jsonschema"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// CodeConfig is RZ-CFG-005, the code of every rule: a config the Filter
// cannot use.
const CodeConfig = "RZ-CFG-005"

// AnyOrigin is the allowOrigins entry that allows every origin.
const AnyOrigin = "*"

// finding is one rule a config breaks, at a path under spec.config.
type finding struct {
	path          diag.Path
	message, hint string
}

// Compile compiles one schema document of a tool, as
// jsonschema.CompileSchema does; its error is a *jsonschema.CompileError.
type Compile func(raw json.RawMessage) error

// compile is the Compile of a check that keeps no schema.
func compile(raw json.RawMessage) error {
	_, err := jsonschema.CompileSchema(raw)
	return err
}

// findings returns the rules cfg breaks, in config order: an allowOrigins
// entry that is neither AnyOrigin nor a serialized origin, then per tool
// what its schemas break.
func findings(cfg *v1alpha1.AIMCPConfig, c Compile) []finding {
	var out []finding
	for _, o := range cfg.AllowOrigins {
		if o != AnyOrigin && !cors.SerializedOrigin(o) {
			out = append(out, finding{
				diag.Path{diag.Field("allowOrigins"), diag.Item(o)},
				`neither "*" nor a serialized origin such as https://shop.example, so no request has it`, "",
			})
		}
	}
	for i := range cfg.Tools {
		t := &cfg.Tools[i]
		tool := diag.Path{diag.Field("tools"), diag.Keyed("name", t.Name)}
		// The schema makes one of inputSchema and inputSchemaFrom present.
		if t.InputSchemaFrom == "" {
			at := tool.Append(diag.Field("inputSchema"))
			out = append(out, schemaFindings(at, t.InputSchema, c)...)
			_, faults := mcpschema.Params(t.InputSchema)
			for _, f := range faults {
				out = append(out, finding{
					at.Append(diag.PointerPath(t.InputSchema, f.Pointer)...), mcpschema.Annotation + " is an annotation MCP forbids: " + f.Reason,
					"a client drops a tool with such an annotation",
				})
			}
		}
		if t.OutputSchema != nil {
			out = append(out, schemaFindings(tool.Append(diag.Field("outputSchema")), t.OutputSchema, c)...)
		}
	}
	return out
}

// schemaFindings returns what the schema doc of a tool breaks: every rule
// that keeps a Node from compiling it, or a root that is not type: object.
func schemaFindings(at diag.Path, doc map[string]any, c Compile) []finding {
	raw, err := json.Marshal(doc)
	if err != nil {
		return []finding{{at, "the schema is not JSON", ""}}
	}
	if err := c(raw); err != nil {
		var ce *jsonschema.CompileError
		if !errors.As(err, &ce) || len(ce.Issues) == 0 {
			return []finding{{at, "the schema does not compile", ""}}
		}
		out := make([]finding, len(ce.Issues))
		for i, is := range ce.Issues {
			out[i] = finding{at.Append(diag.PointerPath(doc, is.Pointer)...), is.Message, ""}
		}
		return out
	}
	if !mcpschema.IsObject(doc) {
		return []finding{{at.Append(diag.Field("type")), "the root of a tool's schema is not type: object, which MCP requires", "write type: object at the root"}}
	}
	return nil
}

// Problem returns the first rule cfg breaks as the RZ-CFG-005 that the
// Filter's Factory refuses it with; nil for a config Check accepts. The
// Factory passes the Compile whose schemas it keeps, so that each document
// compiles once; nil compiles and keeps none.
func Problem(cfg *v1alpha1.AIMCPConfig, c Compile) error {
	if c == nil {
		c = compile
	}
	fs := findings(cfg, c)
	if len(fs) == 0 {
		return nil
	}
	return errcode.Wrap(CodeConfig, errors.New("config."+fs[0].path.String()+": "+fs[0].message))
}

var _ hub.PolicyCheck = Check

// Check is the offline check of an ai.mcp Policy (a hub.PolicyCheck run at
// stage H by every binary): each rule findings lists is one RZ-CFG-005
// error at its path under spec.config. It reads no file or network. A
// resource whose Config is not a decoded AIMCPConfig yields nothing.
func Check(r *hub.Resource, loc func(diag.Path) diag.Location, add func(diag.Diagnostic)) {
	if r == nil || add == nil {
		return
	}
	cfg, ok := r.Config.(*v1alpha1.AIMCPConfig)
	if !ok || cfg == nil {
		return
	}
	for _, f := range findings(cfg, compile) {
		p := append(diag.Path{diag.Field("spec"), diag.Field("config")}, f.path...)
		var l diag.Location
		if loc != nil {
			l = loc(p)
		}
		add(diag.Diagnostic{
			Code: CodeConfig, Severity: diag.SeverityError, Location: l,
			Resource: r.ResourceID(), Path: p, Message: f.message, Hint: f.hint,
		})
	}
}
