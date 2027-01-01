// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/ravindu-rev/ruralz/internal/milestone"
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

// at follows keys from node, resolving each $ref within root. What stands beside a
// $ref holds as well.
func at(root, node map[string]any, keys ...string) map[string]any {
	resolve := func(n map[string]any) map[string]any {
		for {
			ref, ok := n["$ref"].(string)
			if !ok {
				return n
			}
			defs, _ := root["$defs"].(map[string]any)
			def, _ := defs[strings.TrimPrefix(ref, "#/$defs/")].(map[string]any)
			beside := maps.Clone(n)
			delete(beside, "$ref")
			n = map[string]any{}
			maps.Copy(n, def)
			maps.Copy(n, beside)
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
// chart to the process configuration: control.config types every setting of a
// replica and of a regional relay and closes every mapping, so the chart refuses
// at install what ruralz-control would refuse at start, and takes everything
// else. Which of the two a setting belongs to, the templates check.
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
		case typ == reflect.TypeFor[PerCluster]():
			// It has two forms, which TestChartSchemaPerCluster compares.
			if !reflect.DeepEqual(node["type"], []any{"integer", "object"}) {
				t.Errorf("%s: the schema's type is %v, want a number or a mapping", name, node["type"])
			}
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
		{
			setting: []string{"controlStore", "driver"},
			file:    "controlStore: {driver: %s, postgres: {urlFile: /url}}",
			want:    []string{DriverRaft, DriverPostgres},
		},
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
				// The chart's own checks refuse what its release does not serve yet.
				if _, err := ParseFor(t.Context(), []byte("keyEncryptionKeyFile: /kek\n"+fmt.Sprintf(tt.file, v)+"\n"), "c.yaml", milestone.Preview()); err != nil {
					t.Errorf("ParseFor refuses %q, which the schema admits: %v", v, err)
				}
			}
		})
	}
}

// admits reports whether the text schema node admits v by its pattern, by the one
// it must not match, and by its length.
func admits(t *testing.T, node map[string]any, v string) bool {
	t.Helper()
	length := float64(utf8.RuneCountInString(v))
	if least, ok := node["minLength"].(float64); ok && length < least {
		return false
	}
	if most, ok := node["maxLength"].(float64); ok && length > most {
		return false
	}
	matches := func(n map[string]any) (match, ok bool) {
		pattern, ok := n["pattern"].(string)
		if !ok {
			return false, false
		}
		re, err := regexp.Compile(pattern)
		if err != nil {
			t.Fatal(err)
		}
		return re.MatchString(v), true
	}
	want, positive := matches(node)
	never, _ := node["not"].(map[string]any)
	bad, negative := matches(never)
	if !positive && !negative {
		t.Fatalf("no pattern in %v", node)
	}
	return (want || !positive) && (!bad || !negative)
}

// TestChartSchemaForms holds the form the schema demands of a text to the
// one Parse does, or ParseRelay for a setting of a regional relay, so the chart
// refuses at install what ruralz-control would refuse at start, and no value it
// takes.
func TestChartSchemaForms(t *testing.T) {
	const account = "enrollment: {serviceAccounts: [{cluster: prod, issuer: %s, audience: %s, subjects: [%s]}]}"
	root := chartSchema(t)
	tests := []struct {
		name string
		// setting is the path of the setting, "[]" for an entry of a list,
		// and file a configuration with %s for its value.
		setting        string
		file           string
		taken, refused []string
	}{
		{
			name: "an https repository", setting: "git.url", file: "git: {url: %s}",
			taken: []string{
				"https://git.example/shop.git", "https://git.example:8443/team/shop.git", "HTTPS://git.example/shop", "https://192.0.2.7/shop",
				"https://[2001:db8::7]:8443/shop", "https://git.example./shop", "https://git_1.example/a%20b", "https://git.example//shop/", "https://git.example/..shop",
			},
			refused: []string{
				"http://git.example/shop", "git://git.example/shop", "file:///srv/shop.git", "/srv/shop.git", "shop", "https://git.example", "https://git.example/",
				"https:///shop", "https://git..example/shop", "https://user@git.example/shop", "https://user:pw@git.example/shop", "https://git.example/shop?ref=main",
				"https://git.example/shop#main", "https://git.example/shop#", "https://git example/shop", "https://git.example/a b", "https://git.example/shop'",
				"https://git.example:0/shop", "https://git.example:65536/shop", "https://git.example/a/../b", "https://git.example/..",
			},
		},
		{
			name: "an SSH repository", setting: "git.url", file: "git: {url: %s, credentialsFile: /key, knownHostsFile: /hosts}",
			taken: []string{
				"ssh://git.example/shop.git", "ssh://git@git.example:2222/shop.git", "git@git.example:team/shop.git", "git.example:shop.git",
				"git@git.example:/srv/shop.git", "git@[2001:db8::7]:shop.git", "git.example:~ada/shop",
			},
			refused: []string{
				"ssh://git:pw@git.example/shop", "ssh://-oProxyCommand=x@git.example/shop", "ssh://git.example", "git@git.example:", "git@git.example:/",
				"git@git.example:-shop", "-x@git.example:shop", "git@git.example:../shop", "git@git.example:a b",
			},
		},
		{
			name: "a Bundle's repository", setting: "git.bundles[].url", file: "git: {url: \"https://git.example/shop\", bundles: [{url: %s, environments: [prod]}]}",
			taken:   []string{"https://git.example/pay.git"},
			refused: []string{"pay", "https://git.example"},
		},
		{
			name: "a branch", setting: "git.branch", file: "git: {url: \"https://git.example/shop\", branch: %s}",
			taken: []string{"main", "release/1.2", "feature-x", "a@b", "a.b", "über"},
			refused: []string{
				"-x", "/x", "x/", "a//b", "x.", "@", "a..b", "a@{b", "a b", "a~b", "a^b", "a:b", "a?b", "a*b", "a[b", `a\b`, ".x", "a/.b", "x.lock", "a.lock/b", "a\tb", "a\u007fb",
			},
		},
		{
			name: "a Bundle's branch", setting: "git.bundles[].branch", file: "git: {url: \"https://git.example/shop\", bundles: [{url: \"https://git.example/pay\", branch: %s, environments: [prod]}]}",
			taken:   []string{"release/1.2"},
			refused: []string{"a..b"},
		},
		{
			name: "a Bundle's directory", setting: "git.bundles[].directory", file: "git: {url: \"https://git.example/shop\", bundles: [{url: \"https://git.example/pay\", directory: %s, environments: [prod]}]}",
			taken:   []string{".", "bundle", "teams/shop/bundle", "a..b", "..a", ".github"},
			refused: []string{"/srv", "..", "../x", "a/../b", "a/..", "./a", "a/", "a//b", "a/.", "a/./b", ".git", "a/.git/b", `a\b`},
		},
		{
			name: "a webhook's source", setting: "webhooks[].source", file: "git: {url: \"https://git.example/shop\"}\nwebhooks: [{source: %s, secretFile: /s}]",
			taken:   []string{"https://git.example/shop"},
			refused: []string{"github"},
		},
		{
			name: "a registry", setting: "registries[].host", file: "registries: [{host: %s}]",
			taken: []string{"registry.example", "registry.example:5000", "registry.example:65535", "localhost:5000", "192.0.2.7", "192.0.2.7:5000", "[2001:db8::7]:5000"},
			refused: []string{
				"", "https://registry.example", "registry.example/team", "registry_1.example", "registry.example:0", "registry.example:05000", "registry.example:65536",
				"-a.example", "registry.example.", "reg istry", "user@registry.example",
			},
		},
		{
			name: "a registry's redirect host", setting: "registries[].redirectHosts[]", file: "registries: [{host: registry.example, redirectHosts: [%s]}]",
			taken:   []string{"blobs.example", "blobs.example:8443", "192.0.2.7", "[2001:db8::7]:443"},
			refused: []string{"", "https://blobs.example", "blobs.example/x", "*.blobs.example", "blobs.example:0"},
		},
		{
			name: "a metrics store", setting: "metrics.prometheus.url", file: "metrics: {prometheus: {url: %s}}",
			taken: []string{
				"https://prometheus.example", "https://prometheus.example:9090/api", "https://[2001:db8::7]:9090", "http://127.0.0.1:9090", "http://localhost:9090/", "http://[::1]:9090",
			},
			refused: []string{
				"http://prometheus.example", "http://192.0.2.7:9090", "https://user:pw@prometheus.example", "https://prometheus.example?x=1", "https://prometheus.example/#a",
				"prometheus.example:9090", "https://", "https://prometheus.example:0", "ftp://prometheus.example",
			},
		},
		{
			name: "an issuer", setting: "enrollment.serviceAccounts[].issuer", file: fmt.Sprintf(account, "%s", "ruralz-control", "shop/nodes"),
			taken:   []string{"https://oidc.example", "https://oidc.example:8443/id/2", "https://kubernetes.default.svc"},
			refused: []string{"http://oidc.example", "https://", "https://user@oidc.example", "https://oidc.example?x", "https://oidc.example#x", "oidc.example"},
		},
		{
			name: "an audience", setting: "enrollment.serviceAccounts[].audience", file: fmt.Sprintf(account, "\"https://oidc.example\"", "%s", "shop/nodes"),
			taken:   []string{"ruralz-control", "Ruralz Control", "x"},
			refused: []string{"", " ", " ruralz-control", "ruralz-control "},
		},
		{
			name: "a subject", setting: "enrollment.serviceAccounts[].subjects[]", file: fmt.Sprintf(account, "\"https://oidc.example\"", "ruralz-control", "%s"),
			taken:   []string{"shop/nodes", "shop/nodes.v2", "s/" + strings.Repeat("n", 64)},
			refused: []string{"nodes", "shop/", "/nodes", "shop/nodes/x", "Shop/nodes", "shop/Nodes", "shop/-nodes", "shop/nodes.", strings.Repeat("s", 64) + "/nodes"},
		},
		{
			name: "a peer of a relay", setting: "relay.peers[]", file: "relay: {peers: [%s]}",
			taken: []string{
				"control-relays.shop.example:8092", "edge-control-0.edge-control-peers.ruralz.svc:8092", "control_1.example.:443", "localhost:1", "192.0.2.7:65535", "[2001:db8::7]:8092",
			},
			refused: []string{
				"", "control.example", "control.example:", ":8092", "control.example:0", "control.example:65536", "control.example:http", "https://control.example:8092",
				"control..example:8092", "control.example:8092/x", "control example:8092", "2001:db8::7:8092", "admin@control.example:8092",
			},
		},
		{
			name: "a Cluster of a relay", setting: "relay.clusters[]", file: "relay: {clusters: [%s]}",
			taken:   []string{"prod-us-east", "a", "1c", strings.Repeat("a", 63)},
			refused: []string{"", "Prod", "prod.eu", "prod_eu", "-prod", "prod-", "prod eu", strings.Repeat("a", 64)},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var keys []string
			for part := range strings.SplitSeq(tt.setting, ".") {
				key, item := strings.CutSuffix(part, "[]")
				keys = append(keys, "properties", key)
				if item {
					keys = append(keys, "items")
				}
			}
			node := at(root, chartConfig(root), keys...)
			parse := func(file string) error {
				_, err := Parse(t.Context(), []byte("keyEncryptionKeyFile: /kek\n"+file+"\n"), "c.yaml")
				return err
			}
			if strings.HasPrefix(tt.setting, relaySetting+".") {
				parse = func(file string) error {
					_, err := ParseRelay(t.Context(), []byte(file+"\n"), "c.yaml", milestone.Preview())
					return err
				}
			}
			for want, values := range map[bool][]string{true: tt.taken, false: tt.refused} {
				for _, v := range values {
					quoted, err := json.Marshal(v)
					if err != nil {
						t.Fatal(err)
					}
					if err := parse(fmt.Sprintf(tt.file, quoted)); (err == nil) != want {
						t.Errorf("ruralz-control takes %q: %v, want %t", v, err, want)
					}
					if got := admits(t, node, v); got != want {
						t.Errorf("the schema admits %q: %t, want %t", v, got, want)
					}
				}
			}
		})
	}
}

// meets reports whether a value meets a schema node by the rules the forms
// of a limit per Cluster use.
func meets(t *testing.T, root, node map[string]any, v any) bool {
	t.Helper()
	node = at(root, node)
	switch v := v.(type) {
	case float64:
		least, bounded := node["minimum"].(float64)
		return typed(node, "integer") && v == math.Trunc(v) && (!bounded || v >= least)
	case map[string]any:
		props, _ := node["properties"].(map[string]any)
		patterns, _ := node["patternProperties"].(map[string]any)
		for key, value := range v {
			p, ok := props[key].(map[string]any)
			for pattern, of := range patterns {
				if admits(t, map[string]any{"pattern": pattern}, key) {
					p, ok = of.(map[string]any)
				}
			}
			if !ok || !meets(t, root, p, value) {
				return false
			}
		}
		return typed(node, "object") && node["additionalProperties"] == false
	default:
		return false
	}
}

// typed reports whether a schema node takes values of a type.
func typed(node map[string]any, name string) bool {
	if list, ok := node["type"].([]any); ok {
		return slices.Contains(list, any(name))
	}
	return node["type"] == name
}

// TestChartSchemaPerCluster holds both forms of a limit per Cluster in the
// schema to the ones Parse reads.
func TestChartSchemaPerCluster(t *testing.T) {
	root := chartSchema(t)
	taken := []string{
		`40`, `{}`, `{"default":10}`, `{"clusters":{}}`, `{"clusters":{"prod-eu":5000}}`, `{"default":10,"clusters":{"b":200,"1c":1}}`,
		`{"clusters":{"` + strings.Repeat("a", 63) + `":4}}`,
	}
	refused := []string{
		`0`, `-3`, `1.5`, `"many"`, `"40"`, `true`, `[1]`, `{"default":3,"prod-eu":4}`, `{"default":0}`, `{"default":null}`, `{"clusters":{"prod-eu":null}}`,
		`{"clusters":{"prod-eu":0}}`, `{"clusters":{"Prod_EU":4}}`, `{"clusters":{"prod.eu":4}}`, `{"clusters":{"-a":4}}`, `{"clusters":{"":4}}`,
		`{"clusters":{"` + strings.Repeat("a", 64) + `":4}}`, `{"clusters":4}`,
	}
	for _, setting := range []string{"nodeCap", "mintingQuota"} {
		t.Run(setting, func(t *testing.T) {
			node := at(root, chartConfig(root), "properties", "enrollment", "properties", setting)
			for want, values := range map[bool][]string{true: taken, false: refused} {
				for _, text := range values {
					var v any
					if err := json.Unmarshal([]byte(text), &v); err != nil {
						t.Fatal(err)
					}
					if _, err := Parse(t.Context(), []byte("keyEncryptionKeyFile: /kek\nenrollment: {"+setting+": "+text+"}\n"), "c.yaml"); (err == nil) != want {
						t.Errorf("Parse takes %s: %v, want %t", text, err, want)
					}
					if got := meets(t, root, node, v); got != want {
						t.Errorf("the schema admits %s: %t, want %t", text, got, want)
					}
				}
			}
		})
	}
}
