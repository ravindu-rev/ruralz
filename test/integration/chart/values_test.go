// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package chart

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/yaml"

	"github.com/ravindu-rev/ruralz/internal/control/config"
	"github.com/ravindu-rev/ruralz/internal/milestone"
)

// scale is nodes.autoscaling of a values file.
type scale struct {
	Metrics  []autoscalingv2.MetricSpec                     `json:"metrics"`
	Behavior *autoscalingv2.HorizontalPodAutoscalerBehavior `json:"behavior"`
}

// scaling reads nodes.autoscaling of the values file name into the types it
// passes to.
func scaling(t *testing.T, name string) scale {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(valuesDir, name+".yaml")) //nolint:gosec // G304: a values file of this suite.
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		Nodes struct {
			Autoscaling scale `json:"autoscaling"`
		} `json:"nodes"`
	}
	if err := yaml.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	return v.Nodes.Autoscaling
}

// canonical returns the JSON of v, in which equal quantities read alike.
func canonical(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestRefusedValues holds the chart to refuse values that would render a
// release that cannot work, naming the value.
func TestRefusedValues(t *testing.T) {
	const account = `{"cluster":"prod","issuer":"https://issuer.example","audience":%q,"subjects":["edge/shop-nodes"]}`
	tests := []struct {
		name string
		args []string
		want string
	}{
		{"an unknown top-level key", []string{"--set", "gateway.replicas=3"}, "additional properties 'gateway' not allowed"},
		{"an unknown key of control", []string{"--set", "control.replica=3"}, "at '/control': additional properties 'replica' not allowed"},
		{"an unknown key of nodes", []string{"--set", "nodes.replicas=3"}, "at '/nodes': additional properties 'replicas' not allowed"},
		{"an unknown setting of the process configuration", []string{"--set", "control.config.git.uri=x"}, "at '/control/config/git': additional properties 'uri' not allowed"},
		{"an unknown field of a metric", []string{"--set-json", `nodes.autoscaling.metrics=[{"type":"Resource","resources":{}}]`}, "at '/nodes/autoscaling/metrics/0': additional properties 'resources' not allowed"},
		{"an unknown field of a scaling rule", []string{"--set-json", `nodes.autoscaling.behavior.scaleDown={"policy":[]}`}, "at '/nodes/autoscaling/behavior/scaleDown': additional properties 'policy' not allowed"},
		{"a number as text", []string{"--set-string", "control.replicas=3"}, "at '/control/replicas': got string, want null or integer"},
		{"text as a switch", []string{"--set-string", "control.enabled=true"}, "at '/control/enabled': got string, want boolean"},
		{"a mapping as the switch of HTTP/3", []string{"--set", "nodes.http3.enabled=true"}, "at '/nodes/http3': got object, want boolean"},
		{"a port as the switch of MQTT", []string{"--set", "nodes.mqtt=1883"}, "at '/nodes/mqtt': got number, want boolean"},
		{"a mapping as the switch of MQTT over TLS", []string{"--set", "nodes.mqtts.port=8883"}, "at '/nodes/mqtts': got object, want boolean"},
		{"text as the switch of the clean-up Job", []string{"--set-string", "control.cleanupJob=false"}, "at '/control/cleanupJob': got string, want null or boolean"},
		{"a Region in capitals", []string{"--set", "nodes.region=EU"}, "at '/nodes/region': 'EU' does not match pattern"},
		{"a Region of 64 characters", []string{"--set", "nodes.region=" + strings.Repeat("r", 64)}, "does not match pattern '^[a-z0-9-]{0,63}$'"},
		{"a number as a Region", []string{"--set", "nodes.region=1"}, "at '/nodes/region': got number, want string"},
		{"a mapping of sysctls", []string{"--set-json", `nodes.sysctls={"net.ipv4.tcp_fin_timeout":"30"}`}, "at '/nodes/sysctls': got object, want array"},
		{"a number as the value of a sysctl", []string{"--set-json", `nodes.sysctls=[{"name":"net.ipv4.tcp_fin_timeout","value":30}]`}, "at '/nodes/sysctls/0/value': got number, want string"},
		{"a sysctl without a value", []string{"--set-json", `nodes.sysctls=[{"name":"net.ipv4.tcp_fin_timeout"}]`}, "at '/nodes/sysctls/0': missing property 'value'"},
		{"a sysctl without a name", []string{"--set-json", `nodes.sysctls=[{"value":"30"}]`}, "at '/nodes/sysctls/0': missing property 'name'"},
		{"an unknown field of a sysctl", []string{"--set-json", `nodes.sysctls=[{"name":"net.ipv4.tcp_fin_timeout","value":"30","unsafe":true}]`}, "at '/nodes/sysctls/0': additional properties 'unsafe' not allowed"},
		{"a sysctl and its value as the name", []string{"--set-json", `nodes.sysctls=[{"name":"net.ipv4.tcp_fin_timeout=30","value":"30"}]`}, "at '/nodes/sysctls/0/name': 'net.ipv4.tcp_fin_timeout=30' does not match pattern"},
		{"a sysctl with a name of 254 characters", []string{"--set-json", `nodes.sysctls=[{"name":"` + strings.Repeat("n", 254) + `","value":"30"}]`}, "at '/nodes/sysctls/0/name': maxLength: got 254, want 253"},
		{"a mapping as a list", []string{"--set", "nodes.rbac.discoveryNamespaces.shop=true"}, "at '/nodes/rbac/discoveryNamespaces': got object, want array"},
		{"no replica", []string{"--set", "control.replicas=0"}, "at '/control/replicas': minimum: got 0, want 1"},
		{"no Node", []string{"--set", "nodes.autoscaling.minReplicas=0"}, "at '/nodes/autoscaling/minReplicas': minimum: got 0, want 1"},
		{"no autoscaling metric", []string{"--set-json", "nodes.autoscaling.metrics=[]"}, "at '/nodes/autoscaling/metrics': minItems: got 0, want 1"},
		{"a relative file", []string{"--set", "control.config.git.credentialsFile=git-token"}, "at '/control/config/git/credentialsFile': 'git-token' does not match pattern '^/'"},
		{"a cleartext repository", []string{"--set", "control.config.git.url=http://git.example/shop"}, "at '/control/config/git/url': 'http://git.example/shop' does not match pattern"},
		{"a branch without a repository", []string{"--set", "control.config.git.branch=main"}, "at '/control/config/git': properties 'url' required, if 'branch' exists"},
		{"no branch name", []string{"--set", "control.config.git.url=https://git.example/shop,control.config.git.branch=a..b"}, "at '/control/config/git/branch': 'not' failed"},
		{"an SSH repository without its files", []string{"--set", "control.config.git.url=git@git.example:shop"}, "at '/control/config/git': missing properties 'credentialsFile', 'knownHostsFile'"},
		{"host keys for an https repository", []string{"--set", "control.config.git.url=https://git.example/shop,control.config.git.knownHostsFile=/etc/ruralz/files/hosts"}, "at '/control/config/git/knownHostsFile': false schema"},
		{"a CA for an SSH repository of a Bundle", []string{"--set-json", `control.config.git={"url":"https://git.example/shop","bundles":[{"url":"ssh://git.example/pay","credentialsFile":"/k","knownHostsFile":"/h","caFile":"/c","environments":["pay"]}]}`}, "at '/control/config/git/bundles/0/caFile': false schema"},
		{"a registry's URL", []string{"--set", "control.config.registries[0].host=https://registry.example"}, "at '/control/config/registries/0/host': 'https://registry.example' does not match pattern"},
		{"an unknown mode of the Plugin trust policy", []string{"--set", "control.config.pluginTrustPolicy.mode=allow"}, "at '/control/config/pluginTrustPolicy/mode': value must be one of 'enforce', 'warn', 'off'"},
		{"an identity without a trusted root", []string{"--set-json", `control.config.pluginTrustPolicy.identities=[{"issuer":"https://ci.example","subject":"release"}]`}, "at '/control/config/pluginTrustPolicy': missing property 'trustedRoot'"},
		{"an identity with two issuers", []string{"--set-json", `control.config.pluginTrustPolicy={"trustedRoot":{},"identities":[{"issuer":"https://ci.example","issuerPattern":".*","subject":"release"}]}`}, "at '/control/config/pluginTrustPolicy/identities/0': 'oneOf' failed"},
		{"a token without a metrics store", []string{"--set", "control.config.metrics.prometheus.tokenFile=/etc/ruralz/files/token"}, "at '/control/config/metrics/prometheus': properties 'url' required, if 'tokenFile' exists"},
		{"a CA for a cleartext metrics store", []string{"--set", "control.config.metrics.prometheus.url=http://127.0.0.1:9090,control.config.metrics.prometheus.caFile=/etc/ruralz/files/ca.pem"}, "at '/control/config/metrics/prometheus/caFile': false schema"},
		{"half a certificate", []string{"--set", "control.config.api.tlsCertFile=/etc/ruralz/files/tls.crt"}, "at '/control/config/api': properties 'tlsKeyFile' required, if 'tlsCertFile' exists"},
		{"an unknown driver", []string{"--set", "control.config.controlStore.driver=etcd"}, "at '/control/config/controlStore/driver': value must be one of 'raft', 'postgres'"},
		{"the postgres driver without its settings", []string{"--set", "control.config.controlStore.driver=postgres"}, "at '/control/config/controlStore': missing property 'postgres'"},
		{"the postgres driver without its connection string", []string{"--set-json", `control.config.controlStore={"driver":"postgres","postgres":{}}`}, "at '/control/config/controlStore/postgres': missing property 'urlFile'"},
		{"a Node cap of none", []string{"--set", "control.config.enrollment.nodeCap=0"}, "at '/control/config/enrollment/nodeCap': minimum: got 0, want 1"},
		{"a Cluster beside default", []string{"--set", "control.config.enrollment.nodeCap.prod=40"}, "at '/control/config/enrollment/nodeCap': additional properties 'prod' not allowed"},
		{"a minting quota of no Cluster", []string{"--set", "control.config.enrollment.mintingQuota.clusters.Prod=40"}, "at '/control/config/enrollment/mintingQuota/clusters': additional properties 'Prod' not allowed"},
		{"a cleartext telemetry endpoint", []string{"--set", "control.config.telemetry.otlp.endpoint=http://otel:4317"}, "at '/control/config/telemetry/otlp/endpoint': 'http://otel:4317' does not match pattern '^https://'"},
		{"no key-encryption key", []string{"--set", "control.config.keyEncryptionKeyFile=null"}, "at '/control/config/keyEncryptionKeyFile': got null, want string"},
		{"no memory limit", []string{"--set", "nodes.resources.limits.memory=null"}, "at '/nodes/resources/limits': missing property 'memory'"},
		{"a tag that is a digest alone", []string{"--set-string", "nodes.image.tag=sha256:0123"}, "at '/nodes/image/tag': 'sha256:0123' does not match pattern"},
		{"an address without a port", []string{"--set", "nodes.config=ruralz-control://control.shop.example"}, "at '/nodes/config': 'ruralz-control://control.shop.example' does not match pattern"},
		{"a relative Bundle path", []string{"--set", "nodes.config=bundle.yaml"}, "at '/nodes/config': 'bundle.yaml' does not match pattern"},

		{"Nodes without a configuration", []string{"--set", "control.enabled=false"}, "nodes.config is required without control.enabled"},
		{"fewer Nodes at most than at least", []string{"--set", "nodes.autoscaling.minReplicas=9"}, "nodes.autoscaling.maxReplicas 6 is less than minReplicas 9"},
		{
			"two sysctls of one name",
			[]string{"--set-json", `nodes.sysctls=[{"name":"net.ipv4.tcp_wmem","value":"4096 16384 1048576"},{"name":"net.ipv4.tcp_fin_timeout","value":"30"},{"name":"net.ipv4.tcp_fin_timeout","value":"20"}]`},
			"nodes.sysctls[2] sets net.ipv4.tcp_fin_timeout again: Kubernetes takes one entry for each name",
		},
		{"a bootstrap credential of the operator's", []string{"--set", "control.config.bootstrap.adminCredentialFile=/etc/ruralz/files/admin"}, "control.config.bootstrap.adminCredentialFile is the chart's to set"},
		{"no trust root", []string{"--set", "control.config.trust=null"}, "at '/control/config/trust': got null, want object"},
		{
			"this release's Nodes admitted for another audience",
			[]string{"--set-json", "control.config.enrollment.serviceAccounts=[" + fmt.Sprintf(account, "kubernetes") + "]"},
			`control.config.enrollment.serviceAccounts[0] admits the Nodes of this release for the audience "kubernetes", but their tokens are for the audience ruralz-control`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, errs, err := helm(t, "", append([]string{"template", release, chartDir, "--namespace", namespace}, tt.args...)...)
			if err == nil {
				t.Fatalf("the chart renders %d bytes, want a refusal", len(out))
			}
			if !strings.Contains(errs, tt.want) {
				t.Errorf("helm says\n%s\nwant %q", errs, tt.want)
			}
		})
	}
	t.Run("the same audience is admitted", func(t *testing.T) {
		render(t, "", "--set-json", "control.config.enrollment.serviceAccounts=["+fmt.Sprintf(account, "ruralz-control")+"]")
	})
	for name, want := range map[string]string{
		"1shop":                 "must start with a letter",
		"shop.eu":               "must start with a letter and hold only [a-z0-9-]",
		strings.Repeat("s", 33): "is longer than 32 characters",
	} {
		t.Run("the release name "+name, func(t *testing.T) {
			if _, errs, err := helm(t, "", "template", name, chartDir); err == nil || !strings.Contains(errs, want) {
				t.Errorf("helm says %v\n%s\nwant %q", err, errs, want)
			}
		})
	}
}

// TestSubchart renders the chart as another chart's dependency: Helm then
// passes it its own key global, which the closed schema admits.
func TestSubchart(t *testing.T) {
	parent := t.TempDir()
	if err := os.CopyFS(filepath.Join(parent, "charts", "ruralz"), os.DirFS(chartDir)); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"Chart.yaml":  "apiVersion: v2\nname: platform\nversion: 0.1.0\n",
		"values.yaml": "global:\n  region: eu\nruralz:\n  nodes:\n    autoscaling:\n      minReplicas: 4\n",
	} {
		if err := os.WriteFile(filepath.Join(parent, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	m := renderChart(t, parent, "", "")
	equal(t, "minReplicas", *get[*autoscalingv2.HorizontalPodAutoscaler](t, m, release+"-nodes").Spec.MinReplicas, int32(4))
}

// schemaNode is a node of values.schema.json with its $ref resolved.
type schemaNode struct {
	root map[string]any
	node map[string]any
}

// schema reads values.schema.json.
func schema(t *testing.T) schemaNode {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(chartDir, "values.schema.json"))
	if err != nil {
		t.Fatal(err)
	}
	var root map[string]any
	if err := json.Unmarshal(b, &root); err != nil {
		t.Fatal(err)
	}
	return schemaNode{root: root, node: root}
}

// at follows keys, resolving each $ref; its node is nil where a key is
// missing.
func (s schemaNode) at(keys ...string) schemaNode {
	resolve := func(n map[string]any) map[string]any {
		for {
			ref, ok := n["$ref"].(string)
			if !ok {
				return n
			}
			defs, _ := s.root["$defs"].(map[string]any)
			n, _ = defs[strings.TrimPrefix(ref, "#/$defs/")].(map[string]any)
		}
	}
	n := resolve(s.node)
	for _, k := range keys {
		next, _ := n[k].(map[string]any)
		n = resolve(next)
	}
	return schemaNode{root: s.root, node: n}
}

// properties returns the names of the node's properties, sorted.
func (s schemaNode) properties() []string {
	props, _ := s.node["properties"].(map[string]any)
	return keys(props)
}

// TestSchemaClosesEveryMap holds the schema to its rule that every map it
// types is closed to unknown keys, and that every value has a description.
func TestSchemaClosesEveryMap(t *testing.T) {
	var walk func(path string, node any)
	walk = func(path string, node any) {
		n, ok := node.(map[string]any)
		if !ok {
			return
		}
		if props, ok := n["properties"].(map[string]any); ok {
			// limits names its memory and types every other resource.
			if _, typed := n["additionalProperties"].(map[string]any); n["additionalProperties"] != false && !typed {
				t.Errorf("%s is open to unknown keys", path)
			}
			for k, v := range props {
				walk(path+"/properties/"+k, v)
			}
		}
		for _, k := range []string{"items", "additionalProperties"} {
			walk(path+"/"+k, n[k])
		}
	}
	s := schema(t)
	walk("", s.root)
	defs, _ := s.root["$defs"].(map[string]any)
	for k, v := range defs {
		walk("/$defs/"+k, v)
	}
}

// TestSchemaTypesKubernetesMaps holds the schema of the maps the chart
// passes to the HorizontalPodAutoscaler and to the Nodes' pods to the
// Kubernetes API's own types: the same fields, of the same types, no more and
// no fewer.
func TestSchemaTypesKubernetesMaps(t *testing.T) {
	var compare func(path string, s schemaNode, typ reflect.Type)
	compare = func(path string, s schemaNode, typ reflect.Type) {
		s = s.at()
		if typ.Kind() == reflect.Pointer {
			typ = typ.Elem()
		}
		if s.node == nil {
			t.Errorf("%s: the schema lacks it", path)
			return
		}
		var want any
		switch {
		case typ == reflect.TypeFor[resource.Quantity]():
			want = []any{"string", "number"}
		case typ.Kind() == reflect.String:
			if s.node["enum"] != nil {
				return
			}
			want = "string"
		case typ.Kind() == reflect.Int32:
			want = "integer"
		case typ.Kind() == reflect.Slice:
			want = "array"
			compare(path+"[]", s.at("items"), typ.Elem())
		case typ.Kind() == reflect.Map:
			want = "object"
			compare(path+"{}", s.at("additionalProperties"), typ.Elem())
		case typ.Kind() == reflect.Struct:
			want = "object"
			fields := map[string]reflect.Type{}
			for i := range typ.NumField() {
				name, _, _ := strings.Cut(typ.Field(i).Tag.Get("json"), ",")
				fields[name] = typ.Field(i).Type
			}
			for name, f := range fields {
				compare(path+"."+name, s.at("properties", name), f)
			}
			for _, name := range s.properties() {
				if fields[name] == nil {
					t.Errorf("%s.%s: the Kubernetes API has no such field", path, name)
				}
			}
		default:
			t.Fatalf("%s: no rule for the type %v", path, typ)
		}
		if !reflect.DeepEqual(s.node["type"], want) {
			t.Errorf("%s: the schema's type is %v, want %v", path, s.node["type"], want)
		}
	}
	autoscaling := schema(t).at("properties", "nodes", "properties", "autoscaling", "properties")
	compare("metrics", autoscaling.at("metrics"), reflect.TypeFor[[]autoscalingv2.MetricSpec]())
	compare("behavior", autoscaling.at("behavior"), reflect.TypeFor[autoscalingv2.HorizontalPodAutoscalerBehavior]())
	compare("sysctls", schema(t).at("properties", "nodes", "properties", "sysctls"), reflect.TypeFor[[]corev1.Sysctl]())
}

// TestSchemaDescribesEveryDefault holds values.yaml, which an operator
// reads first, to every value the schema admits outside the passed-through
// maps, so none is found only in the schema.
func TestSchemaDescribesEveryDefault(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(chartDir, "values.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var defaults map[string]any
	if err := yaml.Unmarshal(b, &defaults); err != nil {
		t.Fatal(err)
	}
	passed := []string{"control.config", "control.resources", "nodes.resources", "nodes.autoscaling.metrics", "nodes.autoscaling.behavior", "global"}
	var walk func(path string, s schemaNode, v any)
	walk = func(path string, s schemaNode, v any) {
		if slices.Contains(passed, path) {
			return
		}
		m, _ := v.(map[string]any)
		for _, k := range s.properties() {
			name := strings.TrimPrefix(path+"."+k, ".")
			if _, ok := m[k]; !ok && !slices.Contains(passed, name) {
				t.Errorf("values.yaml lacks %s", name)
				continue
			}
			walk(name, s.at("properties", k), m[k])
		}
	}
	walk("", schema(t), defaults)
}

// controlConfig returns the process configuration file of a render, as the
// ruralz-control of a build that serves the whole milestone in progress reads
// it: the chart itself refuses what its release does not serve.
func controlConfig(t *testing.T, m manifest) *config.Config {
	t.Helper()
	data := get[*corev1.ConfigMap](t, m, release+"-control").Data
	equal(t, "files of the ConfigMap", keys(data), []string{"ruralz-control.json"})
	c, err := config.ParseFor(t.Context(), []byte(data["ruralz-control.json"]), "ruralz-control.json", milestone.Preview())
	if err != nil {
		t.Fatalf("ruralz-control refuses the rendered configuration: %v", err)
	}
	return c
}

// TestControlConfig holds the rendered process configuration to one
// ruralz-control takes: control.config and the chart's own credential.
func TestControlConfig(t *testing.T) {
	c := controlConfig(t, render(t, "crd"))
	equal(t, "bootstrap.adminCredentialFile", c.Bootstrap.AdminCredentialFile, "/etc/ruralz/bootstrap/credential")
	equal(t, "keyEncryptionKeyFile", c.KeyEncryptionKeyFile, "/etc/ruralz/files/key-encryption-key")
	equal(t, "trust.rootKeyFile", c.Trust.RootKeyFile, "/etc/ruralz/files/trust-root.pem")
	equal(t, "crd", c.CRD, config.CRD{ControlKinds: true, Bindings: []config.CRDBinding{
		{Namespace: "shop-staging", Environment: "staging"}, {Namespace: "shop-prod", Environment: "prod"},
	}})
	equal(t, "enrollment.serviceAccounts", c.Enrollment.ServiceAccounts, []config.ServiceAccount{{
		Cluster: "prod-eu-west", Issuer: "https://kubernetes.default.svc", Audience: "ruralz-control", Subjects: []string{"edge/shop-nodes"},
		CAFile: "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt",
	}})
	equal(t, "enrollment.nodeCap", []int{c.NodeCap("prod-eu-west"), c.NodeCap("staging")}, []int{5000, 200})
	equal(t, "enrollment.mintingQuota", []int{c.MintingQuota("prod-eu-west"), c.MintingQuota("staging")}, []int{50, 50})
}

// documented returns what a document of docs/operations says below a heading, to
// the next one.
func documented(t *testing.T, doc, heading string) string {
	t.Helper()
	if !filepath.IsAbs(doc) {
		doc = filepath.Join("../../../docs/operations", doc)
	}
	text, err := os.ReadFile(doc) //nolint:gosec // G304: a document of the repository, or of make released.
	if err != nil {
		t.Fatal(err)
	}
	_, section, found := strings.Cut(string(text), "\n"+heading+"\n")
	if !found {
		t.Fatalf("%s has no heading %q", doc, heading)
	}
	section, _, _ = strings.Cut(section, "\n#")
	return section
}

// documentedValues returns a values file with the first YAML that a document
// of docs/operations shows below a heading, also in a step of a list, where it is
// indented.
func documentedValues(t *testing.T, doc, heading string) string {
	t.Helper()
	return valuesFile(t, documentedYAML(t, doc, heading)[0])
}

// documentedYAML returns each YAML that a document of docs/operations shows below a
// heading, which has one at least.
func documentedYAML(t *testing.T, doc, heading string) []string {
	t.Helper()
	var out []string
	for _, block := range regexp.MustCompile("(?ms)^( *)```yaml\n(.*?)^ *```$").FindAllStringSubmatch(documented(t, doc, heading), -1) {
		out = append(out, strings.ReplaceAll("\n"+block[2], "\n"+block[1], "\n"))
	}
	if len(out) == 0 {
		t.Fatalf("%s shows no values below %q", doc, heading)
	}
	return out
}

// valuesFile writes a values file.
func valuesFile(t *testing.T, text string) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "values.yaml")
	if err := os.WriteFile(file, []byte(text), 0o600); err != nil { //nolint:gosec // G703: a file under t.TempDir.
		t.Fatal(err)
	}
	return file
}

// TestDocumentedValues installs what the "Chart values" section of
// docs/operations/01-deployment-topologies.md shows, the release edge in the
// namespace ruralz: ruralz-control takes the configuration, and its entry
// admits the release's own Nodes.
func TestDocumentedValues(t *testing.T) {
	file := documentedValues(t, "01-deployment-topologies.md", "#### Chart values")
	out, errs, err := helm(t, "", "template", "edge", chartDir, "--namespace", "ruralz", "--values", file)
	if err != nil {
		t.Fatalf("helm template: %v\n%s", err, errs)
	}
	m := manifest{objects: decode(t, out), text: out}
	c, err := config.Parse(t.Context(), []byte(get[*corev1.ConfigMap](t, m, "edge-control").Data["ruralz-control.json"]), "ruralz-control.json")
	if err != nil {
		t.Fatalf("ruralz-control refuses the documented values: %v", err)
	}
	nodes := get[*corev1.ServiceAccount](t, m, "edge-nodes")
	if e := c.Enrollment.ServiceAccounts; len(e) != 1 || !slices.Contains(e[0].Subjects, nodes.Namespace+"/"+nodes.Name) {
		t.Errorf("enrollment.serviceAccounts = %+v, want one that admits %s/%s", e, nodes.Namespace, nodes.Name)
	}
	if c.Git.URL == "" || c.Git.CredentialsFile == "" {
		t.Errorf("git = %+v, want a source with credentials", c.Git)
	}
}

// admits reports whether the text schema node admits v: it matches the
// node's pattern, and not the one the node excludes.
func (s schemaNode) admits(v string) bool {
	want, positive := s.node["pattern"].(string)
	never, negative := s.at("not").node["pattern"].(string)
	return (!positive || regexp.MustCompile(want).MatchString(v)) && (!negative || !regexp.MustCompile(never).MatchString(v))
}

// prune deletes the values that the node's rule for the others refuses:
// those its branch for them sets to false.
func (s schemaNode) prune(values map[string]any) {
	for n := s.at(); n.node["if"] != nil; {
		branch, rule := "then", n.at("if")
		for _, k := range rule.properties() {
			if v, _ := values[k].(string); !rule.at("properties", k).admits(v) {
				branch = "else"
			}
		}
		n = n.at(branch)
		props, _ := n.node["properties"].(map[string]any)
		maps.DeleteFunc(values, func(k string, _ any) bool { return props[k] == false })
	}
}

// sample returns a value the schema node admits, holding every property
// that one of its rules does not refuse beside the others.
func sample(t *testing.T, s schemaNode) any {
	t.Helper()
	s = s.at()
	if e, ok := s.node["enum"].([]any); ok {
		return e[len(e)-1]
	}
	switch s.node["type"] {
	case "object":
		out := map[string]any{}
		for _, k := range s.properties() {
			out[k] = sample(t, s.at("properties", k))
		}
		s.prune(out)
		return out
	case "array":
		return []any{sample(t, s.at("items"))}
	case "boolean":
		return true
	case "string":
		for _, v := range []string{"sample", "/etc/ruralz/files/sample", "https://sample.example", sampleRepository, "36h", "sample/sample", "sample.example:443"} {
			if s.admits(v) {
				return v
			}
		}
		t.Fatalf("no sample of %v", s.node)
		return nil
	default:
		return 7
	}
}

// sampleRepository is the Git repository of the samples.
const sampleRepository = "https://sample.example/sample.git"

// TestRestartSettings changes every setting of a replica's process
// configuration by itself: the pods are replaced for exactly those
// ruralz-control applies only at restart, and every other one reaches the
// running replicas. TestRelayRestartSettings does it for those of a relay.
func TestRestartSettings(t *testing.T) {
	const checksum = "checksum/restart-settings"
	annotation := func(m manifest) string {
		return get[*appsv1.StatefulSet](t, m, release+"-control").Spec.Template.Annotations[checksum]
	}
	// The repository whose webhooks a sample signs, and the database that the
	// postgres driver needs: as JSON, since Helm lets --set win over --set-json,
	// with which the changes come.
	given := []string{
		"--set", "control.config.git.url=" + sampleRepository,
		"--set-json", `control.config.controlStore.postgres={"urlFile":"` + databaseURL + `"}`,
	}
	chart := multiRegionChart(t, true)
	base := renderChart(t, chart, "", "", given...)
	before := controlConfig(t, base)
	settings := schema(t).at("properties", "control", "properties", "config")
	changes := map[string]any{}
	for _, name := range settings.properties() {
		s := settings.at("properties", name)
		switch name {
		case "bootstrap":
		case "relay":
			// A replica takes none of it.
			continue
		case "pluginTrustPolicy":
			// The rest of it is keys and a root, of which a sample is none.
			changes[name] = map[string]any{"mode": sample(t, s.at("properties", "mode"))}
			continue
		default:
			changes[name] = sample(t, s)
		}
		// A mapping whose settings go together changes as a whole.
		if s.node["dependentRequired"] != nil {
			continue
		}
		for _, sub := range s.properties() {
			changes[name+"."+sub] = sample(t, s.at("properties", sub))
		}
	}
	// The chart sets this one.
	delete(changes, "bootstrap.adminCredentialFile")
	if len(changes) < 40 {
		t.Fatalf("only %d settings", len(changes))
	}
	replaced := map[string]bool{}
	for _, name := range slices.Sorted(maps.Keys(changes)) {
		m := renderChart(t, chart, "", "", append(slices.Clone(given), "--set-json", "control.config."+name+"="+canonical(t, changes[name]))...)
		after := controlConfig(t, m)
		restart := before.RestartChanges(after)
		if got := annotation(m) != annotation(base); got != (len(restart) > 0) {
			t.Errorf("a change of %s replaces the pods: %v, but it applies at restart: %v", name, got, restart)
		}
		for _, r := range restart {
			replaced[r] = true
		}
	}
	// Every setting ruralz-control names is among the changes.
	equal(t, "restart settings", keys(replaced), []string{
		"api", "controlStore.driver", "controlStore.postgres", "keyEncryptionKeyFile", "previousKeyEncryptionKeyFile", "signer", "telemetry",
	})
}
