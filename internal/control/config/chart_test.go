// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// chartSchema reads the schema of the Helm chart's values.
func chartSchema(t *testing.T) map[string]any {
	t.Helper()
	b, err := os.ReadFile("../../../deploy/helm/values.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	var root map[string]any
	if err := json.Unmarshal(b, &root); err != nil {
		t.Fatal(err)
	}
	return root
}

// at follows keys from node, resolving each $ref within root.
func at(root, node map[string]any, keys ...string) map[string]any {
	resolve := func(n map[string]any) map[string]any {
		for {
			ref, ok := n["$ref"].(string)
			if !ok {
				return n
			}
			defs, _ := root["$defs"].(map[string]any)
			n, _ = defs[strings.TrimPrefix(ref, "#/$defs/")].(map[string]any)
		}
	}
	node = resolve(node)
	for _, k := range keys {
		next, _ := node[k].(map[string]any)
		node = resolve(next)
	}
	return node
}

// chartConfig returns the schema of the chart's control.config.
func chartConfig(root map[string]any) map[string]any {
	return at(root, root, "properties", "control", "properties", "config")
}

// settings returns the settings of a configuration struct by their name in
// the file, those of an embedded struct among them.
func settings(typ reflect.Type) map[string]reflect.Type {
	out := map[string]reflect.Type{}
	for i := range typ.NumField() {
		f := typ.Field(i)
		if f.Anonymous {
			maps.Copy(out, settings(f.Type))
			continue
		}
		if name, _, _ := strings.Cut(f.Tag.Get("json"), ","); name != "-" {
			out[name] = f.Type
		}
	}
	return out
}

// TestChartSchemaHoldsEverySetting holds the values.schema.json of the Helm
// chart to the process configuration: control.config types every setting
// Parse reads and closes every mapping, so the chart refuses at install
// what ruralz-control would refuse at start, and takes everything else.
func TestChartSchemaHoldsEverySetting(t *testing.T) {
	root := chartSchema(t)
	var compare func(name string, node map[string]any, typ reflect.Type)
	compare = func(name string, node map[string]any, typ reflect.Type) {
		node = at(root, node)
		if typ.Kind() == reflect.Pointer {
			typ = typ.Elem()
		}
		if node == nil {
			t.Errorf("%s: the schema lacks it", name)
			return
		}
		want := ""
		switch {
		case typ == reflect.TypeFor[json.RawMessage]():
			// Its shape is another reader's to check.
			return
		case typ == reflect.TypeFor[Duration](), typ.Kind() == reflect.String:
			want = "string"
		case typ.Kind() == reflect.Bool:
			want = "boolean"
		case typ.Kind() == reflect.Int:
			want = "integer"
		case typ.Kind() == reflect.Slice:
			want = "array"
			items, _ := node["items"].(map[string]any)
			compare(name+"[]", items, typ.Elem())
		case typ.Kind() == reflect.Struct:
			want = "object"
			if node["additionalProperties"] != false {
				t.Errorf("%s: the schema leaves the mapping open to unknown settings", name)
			}
			props, _ := node["properties"].(map[string]any)
			fields := settings(typ)
			for _, key := range slices.Sorted(maps.Keys(fields)) {
				p, _ := props[key].(map[string]any)
				compare(strings.TrimPrefix(name+"."+key, "."), p, fields[key])
			}
			for _, key := range slices.Sorted(maps.Keys(props)) {
				if _, ok := fields[key]; !ok {
					t.Errorf("%s: the schema names it, and Parse refuses it", strings.TrimPrefix(name+"."+key, "."))
				}
			}
		default:
			t.Fatalf("%s: no rule for the type %v", name, typ)
		}
		if node["type"] != want {
			t.Errorf("%s: the schema's type is %v, want %s", name, node["type"], want)
		}
	}
	compare("", chartConfig(root), reflect.TypeFor[Config]())
}

// TestChartSchemaRequiresAbsoluteFiles holds the schema to the rule that a
// file setting is an absolute path, for each setting files returns.
func TestChartSchemaRequiresAbsoluteFiles(t *testing.T) {
	c := &Config{
		Git:        Git{Bundles: make([]GitBundle, 1)},
		Webhooks:   make([]Webhook, 1),
		Registries: make([]Registry, 1),
		Enrollment: Enrollment{ServiceAccounts: make([]ServiceAccount, 1)},
		Backup:     Backup{RecipientFiles: make([]string, 1)},
		CA:         CAs{Node: &CAFiles{}, Server: &CAFiles{}, Peer: &CAFiles{}},
	}
	root := chartSchema(t)
	for _, name := range slices.Sorted(maps.Keys(c.files())) {
		var keys []string
		for part := range strings.SplitSeq(name, ".") {
			key, item := strings.CutSuffix(part, "[0]")
			keys = append(keys, "properties", key)
			if item {
				keys = append(keys, "items")
			}
		}
		if node := at(root, chartConfig(root), keys...); node["pattern"] != "^/" {
			t.Errorf("%s: the schema admits a path that is not absolute: %v", name, node)
		}
	}
}

// TestChartSchemaValues holds the values the schema admits for the settings
// with a closed set of them to what Parse admits.
func TestChartSchemaValues(t *testing.T) {
	root := chartSchema(t)
	tests := []struct {
		setting []string
		file    string
		want    []string
	}{
		{
			setting: []string{"signer", "driver"},
			file:    "signer: {driver: %s}",
			want:    []string{SignerLocal, SignerVaultTransit, SignerAWSKMS, SignerGCPKMS, SignerAzureKeyVault},
		},
		{setting: []string{"controlStore", "driver"}, file: "controlStore: {driver: %s}", want: []string{"raft"}},
	}
	for _, tt := range tests {
		t.Run(strings.Join(tt.setting, "."), func(t *testing.T) {
			var keys []string
			for _, s := range tt.setting {
				keys = append(keys, "properties", s)
			}
			var got []string
			values, _ := at(root, chartConfig(root), keys...)["enum"].([]any)
			for _, v := range values {
				got = append(got, fmt.Sprint(v))
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("the schema admits %v, want %v", got, tt.want)
			}
			for _, v := range got {
				if _, err := Parse(t.Context(), []byte("keyEncryptionKeyFile: /kek\n"+fmt.Sprintf(tt.file, v)+"\n"), "c.yaml"); err != nil {
					t.Errorf("Parse refuses %q, which the schema admits: %v", v, err)
				}
			}
		})
	}
}
