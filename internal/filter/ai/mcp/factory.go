// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"math"
	"slices"
	"strings"
	"sync"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/ai/mcp/check"
	"github.com/ravindu-rev/ruralz/internal/filter/validation/jsonschema"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// CodeConfig is RZ-CFG-005: a config the Factory cannot use.
const CodeConfig = check.CodeConfig

// Defaults of the limits that a Filter is built without
// (docs/architecture/02-configuration-model.md "Limits").
const (
	defaultBodyBytes   = 10 << 20
	defaultHeaderBytes = 64 << 10
)

// listLifetime is for how long a client may keep the answers to server/discover
// and tools/list, in milliseconds (target): a list that a Revision changed is
// gone within a minute.
const listLifetime = "60000"

// Factory builds ai.mcp Filters (filter.Factory).
type Factory struct{}

var _ filter.Factory = Factory{}

// Build compiles the tools of the Policy against the Routes of its Bundle. A
// config that Check refuses, or a tool whose Route cannot serve it, is an error
// carrying RZ-CFG-005. The Filter is new for every Revision, which it names in
// serverInfo and whose Routes its tools call; from env.Previous it takes the
// compiled schemas of the documents that did not change.
func (Factory) Build(ctx context.Context, env filter.BuildEnv) (filter.Filter, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cfg, ok := env.Config.(*v1alpha1.AIMCPConfig)
	if !ok || cfg == nil {
		return nil, errcode.Errorf(CodeConfig, "ai.mcp: config is %T, want *v1alpha1.AIMCPConfig", env.Config)
	}
	if env.Bundle == nil {
		return nil, errors.New("ai.mcp: no Bundle to find the Routes of the tools in")
	}
	prev, _ := env.Previous.(*Filter)
	f := &Filter{
		origins: map[string]struct{}{}, anyOrigin: slices.Contains(cfg.AllowOrigins, check.AnyOrigin),
		tools: make(map[string]*tool, len(cfg.Tools)), schemas: map[[32]byte]*jsonschema.Schema{},
		limits: env.Limits, longestTarget: int(min(cmp.Or(max(env.Limits.MaxRequestHeaderBytes, 0), defaultHeaderBytes), math.MaxInt32)),
		arguments: decoders(env.Limits.MaxRequestBodyBytes), results: decoders(env.Limits.MaxResponseBodyBytes),
		clock: env.Clock, metrics: metricsOf(env, len(cfg.Tools)), methods: catalog.MCPMethods(),
	}
	if f.clock == nil {
		f.clock = clock.Real()
	}
	for _, o := range cfg.AllowOrigins {
		f.origins[o] = struct{}{}
	}
	schemas, err := f.compile(ctx, env, cfg, prev)
	if err != nil {
		return nil, err
	}
	targets := map[string]struct{}{}
	for i := range cfg.Tools {
		t := &cfg.Tools[i]
		if t.InputSchema == nil {
			// The Revision holds the schema that inputSchemaFrom stands for.
			return nil, errcode.Errorf(CodeConfig, "ai.mcp: config.tools[name=%s] has no inputSchema", t.Name)
		}
		compiled, err := newTool(t, env.Bundle, schemas.of(t.InputSchema), schemas.of(t.OutputSchema))
		if err != nil {
			return nil, errcode.Errorf(CodeConfig, "ai.mcp: config.tools[name=%s]: %w", t.Name, err)
		}
		compiled.metrics = f.metrics.Tools[i]
		f.tools[t.Name] = compiled
		targets[t.Route] = struct{}{}
		f.longestName = max(f.longestName, len(t.Name))
	}
	f.targets = slices.Sorted(maps.Keys(targets))
	f.readers = &sync.Pool{New: func() any { return new(reader) }}
	if err := f.texts(cfg, env.Revision); err != nil {
		return nil, errcode.Errorf(CodeConfig, "ai.mcp: %w", err)
	}
	return f, nil
}

// metricsOf returns the handles of a Policy with tools, which record nothing in a
// build without metrics.
func metricsOf(env filter.BuildEnv, tools int) emit.AIMCPMetrics {
	m := emit.NoopPolicyAI().MCP
	if env.Metrics != nil {
		m = env.Metrics.AI.MCP
	}
	if len(m.Tools) != tools {
		m.Tools = emit.NoopAIMCPTools(tools)
	}
	return m
}

// decoders returns a pool of decoders for bodies under a limit of raw bytes.
func decoders(raw int64) *sync.Pool {
	if raw <= 0 {
		raw = defaultBodyBytes
	}
	opts := jsonval.Options{MapObjects: true, MaxCost: min(raw, math.MaxInt64/filter.DecodedLimitFactor) * filter.DecodedLimitFactor}
	return &sync.Pool{New: func() any { return jsonval.NewDecoder(opts) }}
}

// documents maps the JSON text of a schema to the compiled Schema.
type documents map[string]*jsonschema.Schema

// of returns the Schema of doc, nil for none.
func (d documents) of(doc map[string]any) *jsonschema.Schema {
	raw, err := json.Marshal(doc)
	if err != nil {
		return nil
	}
	return d[string(raw)]
}

// compile checks cfg and compiles the schemas of its tools, once per document of
// the snapshot, and keeps them for the next Revision.
func (f *Filter) compile(ctx context.Context, env filter.BuildEnv, cfg *v1alpha1.AIMCPConfig, prev *Filter) (documents, error) {
	held := func(sum [32]byte) *jsonschema.Schema {
		if prev == nil {
			return nil
		}
		return prev.schemas[sum]
	}
	out := documents{}
	// broken is an error that says nothing about a schema, such as that of a
	// compile that was canceled.
	var broken error
	err := check.Problem(cfg, func(raw json.RawMessage) error {
		s, err := jsonschema.Load(ctx, env.Shared, raw, held)
		if err != nil {
			if ce := (*jsonschema.CompileError)(nil); !errors.As(err, &ce) {
				broken = cmp.Or(broken, err)
			}
			return err
		}
		out[string(raw)], f.schemas[s.Sum()] = s, s
		return nil
	})
	if broken != nil {
		return nil, broken
	}
	return out, err
}

// texts builds the parts of the answers that are the same for every request: who
// the server is, and what it offers under each kind of version.
func (f *Filter) texts(cfg *v1alpha1.AIMCPConfig, revision string) error {
	name, err := quote(cfg.ServerName)
	if err != nil {
		return err
	}
	version, err := quote(revision)
	if err != nil {
		return err
	}
	f.info = []byte("{" + string(object([2]string{"name", string(name)}, [2]string{"version", string(version)})) + "}")
	var instructions []byte
	if cfg.Instructions != "" {
		if instructions, err = quote(cfg.Instructions); err != nil {
			return err
		}
	}
	tools := []byte{'['}
	for i := range cfg.Tools {
		if i > 0 {
			tools = append(tools, ',')
		}
		if tools, err = f.appendTool(tools, &cfg.Tools[i]); err != nil {
			return err
		}
	}
	tools = append(tools, ']')
	lifetime, scope := [2]string{"ttlMs", listLifetime}, [2]string{"cacheScope", `"private"`}
	f.discovery = object(
		[2]string{"supportedVersions", `["` + strings.Join(versions(), `","`) + `"]`}, [2]string{"capabilities", `{"tools":{}}`},
		[2]string{"instructions", string(instructions)}, lifetime, scope,
	)
	f.handshake = object(
		[2]string{"capabilities", `{"tools":{"listChanged":false}}`}, [2]string{"serverInfo", string(f.info)},
		[2]string{"instructions", string(instructions)},
	)
	f.list = object([2]string{"tools", string(tools)})
	f.statelessList = object([2]string{"tools", string(tools)}, lifetime, scope)
	return nil
}

// appendTool appends the entry of t in tools/list to dst.
func (f *Filter) appendTool(dst []byte, t *v1alpha1.MCPTool) ([]byte, error) {
	name, err := quote(t.Name)
	if err != nil {
		return nil, err
	}
	description, err := quote(t.Description)
	if err != nil {
		return nil, err
	}
	compiled := f.tools[t.Name]
	members := [][2]string{{"name", string(name)}, {"description", string(description)}, {"inputSchema", string(compiled.input.Raw())}}
	if compiled.output != nil {
		members = append(members, [2]string{"outputSchema", string(compiled.output.Raw())})
	}
	members = append(members, [2]string{"annotations", compiled.annotations()})
	return append(append(append(dst, '{'), object(members...)...), '}'), nil
}
