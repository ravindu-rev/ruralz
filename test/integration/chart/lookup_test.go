// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package chart

import (
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"

	"github.com/ravindu-rev/ruralz/internal/gateway/setting"
	"github.com/ravindu-rev/ruralz/internal/testkit/kubeapi"
)

// cluster is a Kubernetes API that Helm reads while it renders, as it does
// at install and upgrade.
type cluster struct {
	*kubeapi.Server
	kubeconfig string
}

// newCluster starts the API of the release's namespace.
func newCluster(t *testing.T) cluster {
	t.Helper()
	return newClusterOf(t, kubeapi.Options{})
}

// newClusterOf starts the API as newCluster does, with these options.
func newClusterOf(t *testing.T, o kubeapi.Options) cluster {
	t.Helper()
	o.Namespace = namespace
	s, err := kubeapi.New(o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	c := cluster{Server: s, kubeconfig: filepath.Join(t.TempDir(), "kubeconfig")}
	if err := s.Account("operator", kubeapi.All()).Kubeconfig(c.kubeconfig); err != nil {
		t.Fatal(err)
	}
	return c
}

// render renders the chart with access to the cluster.
func (c cluster) render(t *testing.T, name string, args ...string) manifest {
	t.Helper()
	return renderChart(t, chartDir, c.kubeconfig, name, args...)
}

// TestUpgradeKeepsTheBootstrapCredential holds the chart to generate the
// credential once: the first serve stored its hash, so another one in the
// Secret would lock the operator out before the first administrators exist.
func TestUpgradeKeepsTheBootstrapCredential(t *testing.T) {
	c := newCluster(t)
	name := release + "-control-bootstrap"
	installed := string(get[*corev1.Secret](t, c.render(t, ""), name).Data["credential"])
	c.SetData(kubeapi.Secrets, name, map[string]string{"credential": installed})
	for range 2 {
		if got := string(get[*corev1.Secret](t, c.render(t, ""), name).Data["credential"]); got != installed {
			t.Fatal("an upgrade replaces the bootstrap credential")
		}
	}
	// A Secret that lost its key gets a new one.
	c.SetData(kubeapi.Secrets, name, nil)
	if got := string(get[*corev1.Secret](t, c.render(t, ""), name).Data["credential"]); got == installed || !strings.HasPrefix(got, "rzboot1.") {
		t.Error("an empty Secret keeps no credential, and gets none")
	}
}

// TestAdminFiles holds the admin settings of both workloads to the keys
// their Secret holds: a process refuses to start on a setting whose file
// does not exist, and the probes speak TLS where the port does.
func TestAdminFiles(t *testing.T) {
	names := []string{"RURALZ_ADMIN_TOKEN_FILE", "RURALZ_ADMIN_METRICS_TOKEN_FILE", "RURALZ_ADMIN_TLS_DIR"}
	tests := []struct {
		name   string
		keys   []string
		want   map[string]string
		scheme corev1.URIScheme
	}{
		{name: "no Secret", want: map[string]string{}, scheme: corev1.URISchemeHTTP},
		{name: "the operator's token", keys: []string{"token"}, want: map[string]string{names[0]: "token"}, scheme: corev1.URISchemeHTTP},
		{name: "the scraper's token", keys: []string{"metrics-token"}, want: map[string]string{names[1]: "metrics-token"}, scheme: corev1.URISchemeHTTP},
		{name: "a certificate without its key", keys: []string{"tls.crt"}, want: map[string]string{}, scheme: corev1.URISchemeHTTP},
		{name: "a certificate", keys: []string{"tls.crt", "tls.key"}, want: map[string]string{names[2]: "."}, scheme: corev1.URISchemeHTTPS},
		{name: "everything", keys: []string{"token", "metrics-token", "tls.crt", "tls.key", "ca.crt"}, want: map[string]string{names[0]: "token", names[1]: "metrics-token", names[2]: "."}, scheme: corev1.URISchemeHTTPS},
	}
	workloads := []struct{ set, container, dir string }{
		{release + "-control", "ruralz-control", "/etc/ruralz/admin"}, {release + "-nodes", "ruralzd", "/etc/ruralzd/admin"},
	}
	c := newCluster(t)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, w := range workloads {
				c.Delete(kubeapi.Secrets, w.set+"-admin")
				if tt.keys != nil {
					data := map[string]string{}
					for _, k := range tt.keys {
						data[k] = "x"
					}
					c.SetData(kubeapi.Secrets, w.set+"-admin", data)
				}
			}
			m := c.render(t, "")
			for _, w := range workloads {
				spec := get[*appsv1.StatefulSet](t, m, w.set).Spec.Template.Spec
				got := map[string]string{}
				for k, v := range env(container(t, spec, w.container)) {
					if strings.HasPrefix(k, "RURALZ_ADMIN_") {
						got[k] = v
					}
				}
				want := map[string]string{}
				for k, v := range tt.want {
					want[k] = filepath.Join(w.dir, v)
				}
				equal(t, w.container+": settings", got, want)
				for name, probe := range map[string]*corev1.Probe{
					"startup": container(t, spec, w.container).StartupProbe, "liveness": container(t, spec, w.container).LivenessProbe, "readiness": container(t, spec, w.container).ReadinessProbe,
				} {
					equal(t, w.container+": "+name+" scheme", probe.HTTPGet.Scheme, tt.scheme)
				}
			}
		})
	}
}

// TestNodeFiles holds the settings of a Node's files to the keys of
// <release>-nodes-files and to the mode that reads them.
func TestNodeFiles(t *testing.T) {
	files := map[string]string{
		"trust-policy.yaml": "RURALZ_TRUST_POLICY_FILE", "registry-auth.json": "RURALZ_REGISTRY_AUTH_FILE", "state-store-mac-key": "RURALZ_STATE_STORE_MAC_KEY_FILE",
	}
	c := newCluster(t)
	got := func(t *testing.T, name string) map[string]string {
		t.Helper()
		vars := env(container(t, get[*appsv1.StatefulSet](t, c.render(t, name), release+"-nodes").Spec.Template.Spec, "ruralzd"))
		maps.DeleteFunc(vars, func(k, _ string) bool { return !strings.HasSuffix(k, "_FILE") })
		return vars
	}
	t.Run("one key", func(t *testing.T) {
		for key, name := range files {
			c.SetData(kubeapi.Secrets, release+"-nodes-files", map[string]string{key: "x"})
			equal(t, key, got(t, "file-oci"), map[string]string{name: "/etc/ruralzd/files/" + key})
		}
	})
	all := map[string]string{"bundle.yaml": "x"}
	want := map[string]string{}
	for key, name := range files {
		all[key], want[name] = "x", "/etc/ruralzd/files/"+key
	}
	c.SetData(kubeapi.Secrets, release+"-nodes-files", all)
	t.Run("a Bundle path", func(t *testing.T) { equal(t, "settings", got(t, "file-path"), want) })
	t.Run("Control mode takes the MAC key alone", func(t *testing.T) {
		// It refuses to start with a trust policy of its own: that one
		// arrives in the anchor set.
		equal(t, "settings", got(t, "nodes-only"), map[string]string{ //nolint:gosec // G101: file paths, not credentials.
			"RURALZ_STATE_STORE_MAC_KEY_FILE": want["RURALZ_STATE_STORE_MAC_KEY_FILE"], "RURALZ_ENROLLMENT_TOKEN_FILE": "/etc/ruralzd/enrollment/token",
		})
	})
}

// TestVaultToken mounts the token of the Kubernetes API in a Node that
// shows it to Vault, though the Node calls no Kubernetes API.
func TestVaultToken(t *testing.T) {
	c := newCluster(t)
	for method, want := range map[string]bool{"kubernetes": true, "token": false, "": false} {
		data := map[string]string{"RURALZ_VAULT_ADDR": "https://vault.example"}
		if method != "" {
			data["RURALZ_VAULT_AUTH"] = method
		}
		c.SetData(kubeapi.Secrets, release+"-nodes-env", data)
		spec := get[*appsv1.StatefulSet](t, c.render(t, ""), release+"-nodes").Spec.Template.Spec
		equal(t, "automountServiceAccountToken with RURALZ_VAULT_AUTH="+method, *spec.AutomountServiceAccountToken, want)
	}
}

// TestNodeRegion holds the Region of the Nodes to nodes.region, which ruralzd
// takes as it is, else to the Secret of their environment, which the pod reads
// as a whole: the chart sets no RURALZ_REGION of its own then, not even one of
// the topology label, whose names are the cloud's and not the operator's.
func TestNodeRegion(t *testing.T) {
	c := newCluster(t)
	c.SetData(kubeapi.Secrets, release+"-nodes-env", map[string]string{"RURALZ_REGION": "eu-secret"})
	for _, tc := range []struct {
		name string
		args []string
		want []corev1.EnvVar
	}{
		{"no value", nil, nil},
		{"an empty value", []string{"--set", "nodes.region="}, nil},
		{"a value", []string{"--set", "nodes.region=eu-central-1"}, []corev1.EnvVar{{Name: setting.EnvRegion, Value: "eu-central-1"}}},
		{"a value that YAML reads as a number", []string{"--set-string", "nodes.region=1e3"}, []corev1.EnvVar{{Name: setting.EnvRegion, Value: "1e3"}}},
		{"a value of 63 characters", []string{"--set", "nodes.region=" + strings.Repeat("r", 63)}, []corev1.EnvVar{{Name: setting.EnvRegion, Value: strings.Repeat("r", 63)}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ruralzd := container(t, get[*appsv1.StatefulSet](t, c.render(t, "", tc.args...), release+"-nodes").Spec.Template.Spec, "ruralzd")
			var got []corev1.EnvVar
			for _, e := range ruralzd.Env {
				if e.Name == setting.EnvRegion {
					got = append(got, e)
				}
			}
			equal(t, setting.EnvRegion, got, tc.want)
			equal(t, "the Secret of the environment", ruralzd.EnvFrom[0].SecretRef.Name, release+"-nodes-env")
			if len(got) == 0 {
				return
			}
			env := map[string]string{setting.EnvConfig: "/bundle", setting.EnvRegion: got[0].Value}
			s, err := setting.Load(t.Context(), nil, func(name string) (string, bool) { v, ok := env[name]; return v, ok })
			if err != nil || s.Region != got[0].Value {
				t.Errorf("ruralzd takes the Region %q, %v, want %q", s.Region, err, got[0].Value)
			}
		})
	}
}

// TestOperatorZone leaves RURALZ_ZONE to the Secret of the Nodes' environment
// that holds one, even an empty one: ruralzd refuses to start on a zone label
// outside [a-z0-9-], and a variable of the container's own would win.
func TestOperatorZone(t *testing.T) {
	c := newCluster(t)
	for _, tc := range []struct {
		name string
		env  map[string]string
		want bool
	}{
		{"another variable alone", map[string]string{"RURALZ_LOG_LEVEL": "debug"}, true},
		{"a zone", map[string]string{"RURALZ_ZONE": "dc-1"}, false},
		{"no zone", map[string]string{"RURALZ_ZONE": ""}, false},
	} {
		c.SetData(kubeapi.Secrets, release+"-nodes-env", tc.env)
		spec := get[*appsv1.StatefulSet](t, c.render(t, ""), release+"-nodes").Spec.Template.Spec
		got := slices.ContainsFunc(spec.Containers[0].Env, func(e corev1.EnvVar) bool { return e.Name == "RURALZ_ZONE" })
		equal(t, "a RURALZ_ZONE of the label with "+tc.name, got, tc.want)
	}
}
