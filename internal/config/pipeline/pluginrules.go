// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package pipeline

import (
	"context"
	"strconv"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/pluginhost/configschema"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// CodePluginConfig is RZ-CFG-021, the code of a plugin Policy config that
// one of its Plugin's x-ruralz-validations rules refuses.
const CodePluginConfig = "RZ-CFG-021"

// pluginRules is stage J's half for the CEL rules of Plugin configSchemas
// (docs/architecture/02-configuration-model.md "Plugin"). Each rule of
// each Plugin whose configSchema reads compiles once at
// expr.PlaceValidationRule: a rule that does not is RZ-CFG-014 or
// RZ-CFG-015 at the Plugin's configSchema entry. The rules of a Plugin
// whose rules all compiled then run over the config of each plugin Policy
// naming it that stage H's JSON Schema check accepted (accepted), every
// x-ruralz-secret and x-ruralz-key value unknown, since offline such a
// field holds its {secretRef: ...}: a rule that yields false, or fails at
// runtime, on a value without an unknown is RZ-CFG-021 at the value; one
// whose outcome depends on an unknown waits for the Node, which decides it
// with the secrets it resolves.
func (p *Pipeline) pluginRules(ctx context.Context, b *hub.Bundle, files *tree.FileTable, accepted map[string]bool) (diag.List, error) {
	type plugin struct {
		layout   *configschema.Layout
		compiled []expr.Rule
	}
	plugins := map[string]*plugin{}
	var ds diag.List
	for _, r := range b.Resources() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if r.Kind != v1alpha1.KindPlugin {
			continue
		}
		pl, ok := hub.Object[v1alpha1.Plugin](r)
		if !ok || pl == nil {
			continue
		}
		layout, err := configschema.Read(pl.Spec.ConfigSchema)
		if err != nil || len(layout.Rules) == 0 {
			continue
		}
		compiled := make([]expr.Rule, len(layout.Rules))
		ok = true
		for i, rule := range layout.Rules {
			c, issues := p.cel.CompileRule(rule.Rule)
			for _, is := range issues {
				path := diag.Path{diag.Field("spec"), diag.Field("configSchema")}.
					Append(diag.PointerPath(pl.Spec.ConfigSchema, rule.Pointer+"/rule")...)
				ds = append(ds, diag.Diagnostic{
					Code: is.Code, Severity: diag.SeverityError, Location: locatePath(files, r, path), Resource: r.ResourceID(),
					Path: path, Message: "Plugin " + strconv.Quote(pl.Metadata.Name) + " configSchema" + rule.Pointer + ": " + is.Message,
					Hint: is.Hint,
				})
			}
			if c == nil {
				ok = false
			}
			compiled[i] = c
		}
		if ok {
			plugins[pl.Metadata.Name] = &plugin{layout: layout, compiled: compiled}
		}
	}
	if len(plugins) == 0 {
		return ds, nil
	}
	for _, r := range b.Resources() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		pol, ok := hub.Object[v1alpha1.Policy](r)
		if !ok || pol == nil || pol.Spec.Type != v1alpha1.PolicyTypePlugin || !accepted[pol.Metadata.Name] {
			continue
		}
		pl := plugins[pol.Spec.Plugin]
		if pl == nil {
			continue
		}
		cfg := map[string]any{}
		if c, ok := r.Config.(*v1alpha1.PluginConfig); ok && c != nil {
			cfg = map[string]any(*c)
		}
		masked := configschema.Mask(cfg, pl.layout.Fields)
		for _, v := range pl.layout.Decide(pl.compiled, masked) {
			path := diag.Path{diag.Field("spec"), diag.Field("config")}.Append(diag.InstancePath(cfg, v.At)...)
			ds = append(ds, diag.Diagnostic{
				Code: CodePluginConfig, Severity: diag.SeverityError, Location: locatePath(files, r, path), Resource: r.ResourceID(),
				Path: path, Message: ruleMessage(pol.Metadata.Name, pol.Spec.Plugin, v),
				Hint: "change config so that Plugin " + strconv.Quote(pol.Spec.Plugin) + "'s configSchema rule holds",
			})
		}
	}
	return ds, nil
}

// ruleMessage words a rule failure: the rule's own message, else the
// rule, then the runtime failure, if any.
func ruleMessage(policy, plugin string, v configschema.Violation) string {
	msg := "plugin Policy " + strconv.Quote(policy) + " config fails Plugin " + strconv.Quote(plugin) +
		" configSchema rule configSchema" + v.Rule.Pointer + ": "
	if v.Rule.Message != "" {
		msg += v.Rule.Message
	} else {
		msg += "rule " + strconv.Quote(v.Rule.Rule) + " does not hold"
	}
	if v.Err != nil {
		msg += " (" + v.Err.Error() + ")"
	}
	return msg
}
