// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package pluginhost

import (
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/cel"
	"github.com/ravindu-rev/ruralz/internal/expr"
)

// checkSchema is a configSchema with a secret field whose own schema and
// rule apply to its resolved value, and a key field whose handle no
// schema or rule judges.
func checkSchema() map[string]any {
	return map[string]any{
		"type":     "object",
		"required": []any{"token"},
		"properties": map[string]any{
			"token": map[string]any{
				"type": "string", "minLength": json.Number("8"), "x-ruralz-secret": true,
				"x-ruralz-validations": []any{map[string]any{"rule": "self.startsWith('sk_')", "message": "token is no sk_ key"}},
			},
			"signer": map[string]any{
				"type": "string", "x-ruralz-key": map[string]any{"algorithm": "HS256", "operations": []any{"hmac"}},
				"x-ruralz-validations": []any{map[string]any{"rule": "self.size() > 100"}},
			},
		},
	}
}

// TestConfigCheck: on a Node the resolved config meets the whole
// configSchema, a secret field's own schema and the rules reading it
// included, while a key field holds its handle, which neither its schema
// nor a rule judges; a failure names the keyword or the rule, never the
// value.
func TestConfigCheck(t *testing.T) {
	c, err := cel.New()
	if err != nil {
		t.Fatal(err)
	}
	e := NewEngine(Options{})
	cc := e.configCheckOf(checkSchema(), c)
	tests := []struct {
		name string
		doc  map[string]any
		want string
	}{
		{name: "accepted", doc: map[string]any{"token": "sk_live_12345", "signer": json.Number("1")}},
		{name: "the secret's own schema", doc: map[string]any{"token": "sk_1"}, want: "keyword configSchema/properties/token/minLength fails"},
		{name: "a rule reading the secret", doc: map[string]any{"token": "pk_live_12345"}, want: "token is no sk_ key"},
		{name: "required", doc: map[string]any{}, want: "keyword configSchema/required fails"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := cc.check(tt.doc)
			switch {
			case tt.want == "" && err != nil:
				t.Errorf("check = %v, want none", err)
			case tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)):
				t.Errorf("check = %v, want %q", err, tt.want)
			case err != nil && strings.Contains(err.Error(), "pk_live"):
				t.Errorf("check names the secret's value: %v", err)
			}
		})
	}
	if e.configCheckOf(checkSchema(), c) != cc {
		t.Error("an equal configSchema compiled again")
	}
}

// TestConfigCheckRefusals: a configSchema that does not read, does not
// compile, holds a rule that does not compile, or holds rules where the
// Node has no CEL compiler cannot check a config.
func TestConfigCheckRefusals(t *testing.T) {
	c, err := cel.New()
	if err != nil {
		t.Fatal(err)
	}
	rule := func(r string) map[string]any {
		return map[string]any{"x-ruralz-validations": []any{map[string]any{"rule": r}}}
	}
	for name, tt := range map[string]struct {
		schema map[string]any
		noCEL  bool
		want   string
	}{
		"a misplaced marker":           {schema: map[string]any{"allOf": []any{map[string]any{"x-ruralz-secret": true}}}, want: "misplaced keyword"},
		"a pattern RE2 refuses":        {schema: map[string]any{"pattern": "(?=x)"}, want: "configSchema"},
		"a rule that does not compile": {schema: rule("request.path == '/'"), want: "undeclared reference"},
		"rules without a compiler":     {schema: rule("true"), noCEL: true},
	} {
		var comp expr.Compiler = c
		if tt.noCEL {
			comp = nil
		}
		err := compileConfigCheck(tt.schema, comp).check(map[string]any{})
		if err == nil || (tt.noCEL && !errors.Is(err, errNoRules)) || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: check = %v, want %q", name, err, tt.want)
		}
	}
	if err := compileConfigCheck(nil, nil).check(map[string]any{"any": "thing"}); err != nil {
		t.Errorf("no configSchema: check = %v, want none", err)
	}
}

// TestConfigCheckBound: the Engine keeps at most maxConfigChecks compiled
// configSchemas, dropping the oldest first.
func TestConfigCheckBound(t *testing.T) {
	e := NewEngine(Options{})
	first := e.configCheckOf(map[string]any{"minProperties": json.Number("0")}, nil)
	for i := 1; i <= maxConfigChecks; i++ {
		e.configCheckOf(map[string]any{"minProperties": json.Number(strconv.Itoa(i))}, nil)
	}
	if len(e.checks) != maxConfigChecks || len(e.checkOrder) != maxConfigChecks {
		t.Errorf("kept %d (%d ordered), want %d", len(e.checks), len(e.checkOrder), maxConfigChecks)
	}
	if e.configCheckOf(map[string]any{"minProperties": json.Number("0")}, nil) == first {
		t.Error("the oldest configSchema was not dropped")
	}
}
