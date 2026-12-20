// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package pluginhost

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter/validation/jsonschema"
	"github.com/ravindu-rev/ruralz/internal/pluginhost/configschema"
)

// maxConfigChecks bounds the compiled configSchemas an Engine keeps: a
// Node's Plugins change only with Revisions, so the oldest is dropped
// first when a new one passes the bound.
const maxConfigChecks = 256

// configCheck is a Plugin configSchema compiled for the check of a
// resolved config before rz_configure
// (docs/architecture/02-configuration-model.md "Plugin"): the JSON Schema
// with only the key fields waived, since a secret field now holds the
// value its own schema describes while a key field holds its handle, and
// the x-ruralz-validations rules, a key field's value unknown to them.
type configCheck struct {
	layout *configschema.Layout
	keys   []configschema.Field
	schema *jsonschema.Schema
	rules  []expr.Rule
	// err is why the configSchema cannot check a config: it does not
	// read, compile, or a rule does not compile.
	err error
}

// errNoRules is a configSchema with rules checked without a CEL compiler.
var errNoRules = errors.New("the Node has no CEL compiler for its x-ruralz-validations")

// configCheckOf returns the check of schema, compiling it once per
// distinct configSchema (by its canonical bytes) with c, which compiles
// the rules.
func (e *Engine) configCheckOf(schema map[string]any, c expr.Compiler) *configCheck {
	raw, err := json.Marshal(schema)
	if err != nil {
		return &configCheck{err: fmt.Errorf("configSchema: %w", err)}
	}
	key := sha256.Sum256(raw)
	e.checksMu.Lock()
	if cc, ok := e.checks[key]; ok {
		e.checksMu.Unlock()
		return cc
	}
	e.checksMu.Unlock()
	cc := compileConfigCheck(schema, c)
	e.checksMu.Lock()
	defer e.checksMu.Unlock()
	if have, ok := e.checks[key]; ok {
		return have
	}
	if len(e.checkOrder) >= maxConfigChecks {
		delete(e.checks, e.checkOrder[0])
		e.checkOrder = e.checkOrder[1:]
	}
	e.checks[key] = cc
	e.checkOrder = append(e.checkOrder, key)
	return cc
}

// compileConfigCheck compiles schema: its layout, its JSON Schema with
// the key fields waived, and its rules.
func compileConfigCheck(schema map[string]any, c expr.Compiler) *configCheck {
	layout, err := configschema.Read(schema)
	if err != nil {
		return &configCheck{err: fmt.Errorf("configSchema: %w", err)}
	}
	cc := &configCheck{layout: layout}
	for _, f := range layout.Fields {
		if f.Key {
			cc.keys = append(cc.keys, f)
		}
	}
	if schema != nil {
		raw, err := json.Marshal(configschema.Waive(schema, cc.keys))
		if err != nil {
			return &configCheck{err: fmt.Errorf("configSchema: %w", err)}
		}
		if cc.schema, err = jsonschema.CompileSchema(raw); err != nil {
			return &configCheck{err: fmt.Errorf("configSchema: %w", err)}
		}
	}
	if len(layout.Rules) > 0 && c == nil {
		return &configCheck{err: errNoRules}
	}
	for _, r := range layout.Rules {
		prg, issues := c.CompileRule(r.Rule)
		if prg == nil {
			msg := "does not compile"
			if len(issues) > 0 {
				msg = issues[0].Message
			}
			return &configCheck{err: fmt.Errorf("configSchema%s: %s", r.Pointer, msg)}
		}
		cc.rules = append(cc.rules, prg)
	}
	return cc
}

// check checks doc, the rz_configure input before encoding: secrets
// resolved, keys as their handles. The error names the failing keyword or
// rule, never a value, as doc holds resolved secrets.
func (cc *configCheck) check(doc any) error {
	if cc.err != nil {
		return cc.err
	}
	if cc.schema != nil {
		if kw, ok := cc.schema.Validate(doc); !ok {
			return fmt.Errorf("config does not satisfy configSchema: keyword configSchema%s fails", kw)
		}
	}
	if len(cc.rules) == 0 {
		return nil
	}
	m, _ := doc.(map[string]any)
	vs := cc.layout.Decide(cc.rules, configschema.Mask(m, cc.keys))
	if len(vs) == 0 {
		return nil
	}
	v := vs[0]
	at := ""
	for _, s := range v.At {
		at += "." + s
	}
	msg := v.Rule.Message
	if msg == "" {
		msg = "rule " + strconv.Quote(v.Rule.Rule) + " does not hold"
	}
	return fmt.Errorf("config%s fails configSchema rule configSchema%s: %s", at, v.Rule.Pointer, msg)
}
