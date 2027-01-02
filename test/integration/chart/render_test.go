// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

// Package chart is the integration suite of the Helm chart deploy/helm
// (docs/operations/01-deployment-topologies.md "T4: Kubernetes with Helm,
// HPA and CRDs"; docs/engineering/03-testing-and-quality-strategy.md "Helm
// chart suite").
//
// The render cases run the pinned helm, which make integration puts on
// PATH, over the chart with each values file of testdata/values, the files
// make lint lints it with, and decode every object strictly into the types
// of k8s.io/api, so a misspelled field fails. Each rule of the T4 table has
// a test named after it (objects_test.go); values_test.go covers what the
// chart refuses and what its schema admits, lookup_test.go what it reads
// from the cluster, and notes_test.go what an install prints.
//
// A case that needs the API of a cluster runs on internal/testkit/kubeapi, in
// memory, and on each official API server of Kubernetes that
// RURALZ_TEST_KUBERNETES=apiserver selects (cluster_test.go, official_test.go).
// Only those answer what install_test.go, crds_test.go, t4_test.go and the stories of
// two Regions ask: the operations of a release, the CRDs, the whole of T4, and Nodes
// that enroll with the tokens of their service accounts.
//
// The process cases (process_test.go) run the rendered pods on Linux with
// the built ruralz-control, ruralz-control-kube and ruralzd: an install of
// three replicas, the loss of a volume, a restart of every pod, and a Node in
// file mode. kubelet_test.go stands in for the rest of Kubernetes: each
// pod has a network namespace, each container an empty, read-only root
// directory with the volumes, variables and arguments of its spec, so a path,
// a mode or a name the chart gets wrong fails there. They skip without the
// privilege to create the namespaces, which the PR pipeline's integration job
// grants.
//
// The stories of two Regions (second_region_test.go, region_upgrade_test.go) run two
// such clusters beside each other, which regions_test.go joins by load balancers alone.
package chart

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"maps"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer/json"
	"k8s.io/apimachinery/pkg/util/yaml"
)

// The release the suite renders and the chart it renders.
const (
	release   = "shop"
	namespace = "edge"
	chartDir  = "../../../deploy/helm"
	valuesDir = "testdata/values"
)

// podUser is the user and the group of every pod.
const podUser = 65532

// site is where a release of the chart is installed: its name, and the namespace
// of its objects.
type site struct{ release, namespace string }

// suite is the site of the release that the suite renders, and installs where a
// test names no other one.
func suite() site { return site{release: release, namespace: namespace} }

// The components of the chart's labels.
const (
	componentControl     = "control"
	componentBootstrap   = "control-bootstrap"
	componentReplacement = "control-replacement"
	componentCleanup     = "control-cleanup"
	componentNodes       = "nodes"
	componentMonitoring  = "monitoring"
)

// object is a decoded Kubernetes object.
type object interface {
	runtime.Object
	metav1.Object
}

// manifest is one rendered release.
type manifest struct {
	objects []object
	text    string
}

// helmCommand returns a command of the helm of PATH, which make integration
// makes the pinned one, with its own empty configuration and no cluster but the
// one of kubeconfig, skipping t without it.
func helmCommand(ctx context.Context, t testing.TB, kubeconfig string, args ...string) *exec.Cmd {
	t.Helper()
	path, err := exec.LookPath("helm")
	if err != nil {
		t.Skip("helm is not installed (make tools installs the pinned release into bin/)")
	}
	home := t.TempDir()
	cmd := exec.CommandContext(ctx, path, args...) //nolint:gosec // G204: helm from PATH with arguments built by the suite.
	cmd.Env = []string{
		"HOME=" + home, "HELM_CACHE_HOME=" + filepath.Join(home, "cache"), "HELM_CONFIG_HOME=" + filepath.Join(home, "config"),
		"HELM_DATA_HOME=" + filepath.Join(home, "data"), "KUBECONFIG=" + kubeconfig,
	}
	return cmd
}

// helm runs a helmCommand to its end and returns what it wrote.
func helm(t testing.TB, kubeconfig string, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	return output(helmCommand(t.Context(), t, kubeconfig, args...))
}

// output runs a command to its end and returns what it wrote.
func output(cmd *exec.Cmd) (stdout, stderr string, err error) {
	var out, errs bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errs
	err = cmd.Run()
	return out.String(), errs.String(), err
}

// arguments returns those of a Helm command about the release of the suite, as
// site.arguments does.
func arguments(command, dir, name string, more ...string) []string {
	return suite().arguments(command, dir, name, more...)
}

// arguments returns those of a Helm command about the release of s that reads
// the chart in dir with the values file name, or the chart's own values when name
// is empty, and more of them.
func (s site) arguments(command, dir, name string, more ...string) []string {
	all := []string{command, s.release, dir, "--namespace", s.namespace}
	if name != "" {
		all = append(all, "--values", filepath.Join(valuesDir, name+".yaml"))
	}
	return append(all, more...)
}

// valuesFiles returns the values files of testdata/values by name, without
// their extension.
func valuesFiles(t testing.TB) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(valuesDir, "*.yaml"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no values file: %v", err)
	}
	names := make([]string, 0, len(files))
	for _, f := range files {
		names = append(names, strings.TrimSuffix(filepath.Base(f), ".yaml"))
	}
	return names
}

// relayValues is the values file of a release of relays.
const relayValues = "relay"

// chartOf returns the chart that the values file name is for: the one of the
// repository, or for a release of relays, which that refuses until its release
// serves them, the one of a release that does.
func chartOf(t testing.TB, name string) string {
	t.Helper()
	if name == relayValues {
		return multiRegionChart(t, true)
	}
	return chartDir
}

// render renders the chart with the values file name, or the chart's own
// values when name is empty, and more helm arguments.
func render(t testing.TB, name string, args ...string) manifest {
	t.Helper()
	return renderChart(t, chartOf(t, name), "", name, args...)
}

// renderChart renders the chart in dir as render does, with the cluster of
// kubeconfig unless it is empty.
func renderChart(t testing.TB, dir, kubeconfig, name string, args ...string) manifest {
	t.Helper()
	return suite().render(t, dir, kubeconfig, name, args...)
}

// render is renderChart for the release of s.
func (s site) render(t testing.TB, dir, kubeconfig, name string, args ...string) manifest {
	t.Helper()
	all := s.arguments("template", dir, name, args...)
	if kubeconfig != "" {
		// As an upgrade, which finds objects of the release.
		all = append(all, "--dry-run=server", "--is-upgrade")
	}
	out, errs, err := helm(t, kubeconfig, all...)
	if err != nil {
		t.Fatalf("helm template: %v\n%s", err, errs)
	}
	return manifest{objects: decode(t, out), text: out}
}

// decode decodes every document of a rendered manifest strictly: an unknown,
// misspelled or repeated field fails t.
func decode(t testing.TB, text string) []object {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{
		appsv1.AddToScheme, autoscalingv2.AddToScheme, batchv1.AddToScheme, corev1.AddToScheme, policyv1.AddToScheme, rbacv1.AddToScheme,
	} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	dec := json.NewSerializerWithOptions(json.DefaultMetaFactory, scheme, scheme, json.SerializerOptions{Yaml: true, Strict: true})
	docs := yaml.NewYAMLReader(bufio.NewReader(strings.NewReader(text)))
	var out []object
	for {
		doc, err := docs.Read()
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		if onlyComments(doc) {
			continue
		}
		o, _, err := dec.Decode(doc, nil, nil)
		if err != nil {
			t.Fatalf("a rendered object is not valid: %v\n%s", err, doc)
		}
		obj, ok := o.(object)
		if !ok {
			t.Fatalf("%T is no object", o)
		}
		out = append(out, obj)
	}
}

// onlyComments reports whether a YAML document holds nothing else.
func onlyComments(doc []byte) bool {
	for line := range bytes.Lines(doc) {
		if s := bytes.TrimSpace(line); len(s) > 0 && s[0] != '#' && string(s) != "---" {
			return false
		}
	}
	return true
}

// kind returns the kind of an object.
func kind(o object) string { return o.GetObjectKind().GroupVersionKind().Kind }

// all returns the objects of type T.
func all[T object](m manifest) []T {
	var out []T
	for _, o := range m.objects {
		if v, ok := o.(T); ok {
			out = append(out, v)
		}
	}
	return out
}

// find returns the object of type T named name, and whether m holds it.
func find[T object](m manifest, name string) (T, bool) {
	for _, o := range all[T](m) {
		if o.GetName() == name {
			return o, true
		}
	}
	var none T
	return none, false
}

// get returns the object of type T named name, failing t without it.
func get[T object](t testing.TB, m manifest, name string) T {
	t.Helper()
	o, ok := find[T](m, name)
	if !ok {
		t.Fatalf("the chart renders no %T %s", o, name)
	}
	return o
}

// job returns the bootstrap Job, whose name holds a hash.
func job(t testing.TB, m manifest) *batchv1.Job {
	t.Helper()
	jobs := slices.DeleteFunc(all[*batchv1.Job](m), func(j *batchv1.Job) bool { return component(j) != componentBootstrap })
	if len(jobs) != 1 {
		t.Fatalf("the chart renders %d bootstrap Jobs, want one", len(jobs))
	}
	return jobs[0]
}

// component returns the component that an object is labeled with.
func component(o object) string { return o.GetLabels()["app.kubernetes.io/component"] }

// pod is a pod template and the object that holds it.
type pod struct {
	owner    string
	template corev1.PodTemplateSpec
	// claims are the volumes that a StatefulSet claims for the pod.
	claims []string
	// hook reports that the pod runs in a hook of Helm.
	hook bool
}

// pods returns every pod template of m.
func pods(m manifest) []pod {
	var out []pod
	for _, o := range all[*appsv1.StatefulSet](m) {
		p := pod{owner: "StatefulSet " + o.Name, template: o.Spec.Template}
		for _, c := range o.Spec.VolumeClaimTemplates {
			p.claims = append(p.claims, c.Name)
		}
		out = append(out, p)
	}
	for _, o := range all[*batchv1.Job](m) {
		out = append(out, pod{owner: "Job " + o.Name, template: o.Spec.Template, hook: o.Annotations["helm.sh/hook"] != ""})
	}
	for _, o := range all[*batchv1.CronJob](m) {
		out = append(out, pod{owner: "CronJob " + o.Name, template: o.Spec.JobTemplate.Spec.Template})
	}
	return out
}

// containers returns the containers of a pod, init containers first.
func containers(p corev1.PodSpec) []corev1.Container {
	return slices.Concat(p.InitContainers, p.Containers)
}

// container returns the container named name, failing t without it.
func container(t testing.TB, p corev1.PodSpec, name string) corev1.Container {
	t.Helper()
	for _, c := range containers(p) {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("the pod has no container %s", name)
	return corev1.Container{}
}

// env returns a container's variables with a value by name.
func env(c corev1.Container) map[string]string {
	out := map[string]string{}
	for _, e := range c.Env {
		if e.ValueFrom == nil {
			out[e.Name] = e.Value
		}
	}
	return out
}

// volume returns the volume a container mounts at path, failing t without
// it.
func volume(t testing.TB, p corev1.PodSpec, c corev1.Container, path string) corev1.Volume {
	t.Helper()
	for _, m := range c.VolumeMounts {
		if m.MountPath != path {
			continue
		}
		for _, v := range p.Volumes {
			if v.Name == m.Name {
				return v
			}
		}
	}
	t.Fatalf("container %s mounts no volume at %s", c.Name, path)
	return corev1.Volume{}
}

// secretOf returns the Secret a volume holds, "" when it holds none.
func secretOf(v corev1.Volume) string {
	if v.Secret == nil {
		return ""
	}
	return v.Secret.SecretName
}

// configMapOf returns the ConfigMap a volume holds, "" when it holds none.
func configMapOf(v corev1.Volume) string {
	if v.ConfigMap == nil {
		return ""
	}
	return v.ConfigMap.Name
}

// selector is the pod selector of a component of the release.
func selector(component string) map[string]string {
	return map[string]string{
		"app.kubernetes.io/name": "ruralz", "app.kubernetes.io/instance": release, "app.kubernetes.io/component": component,
	}
}

// matches reports whether a selector selects pods with labels.
func matches(selector, labels map[string]string) bool {
	for k, v := range selector {
		if labels[k] != v {
			return false
		}
	}
	return len(selector) > 0
}

// eachValues runs f over the render of every values file, over that of the
// chart with the conversion webhook for a release that reads objects, which
// has the clean-up Job, and over that of a release whose Control Store is in
// PostgreSQL.
func eachValues(t *testing.T, f func(t *testing.T, name string, m manifest)) {
	t.Helper()
	for _, name := range valuesFiles(t) {
		t.Run(name, func(t *testing.T) { f(t, name, render(t, name)) })
	}
	t.Run("crd, with the conversion webhook", func(t *testing.T) { f(t, "crd", renderChart(t, webhookChart(t, true), "", "crd")) })
	t.Run("defaults, with the postgres driver", func(t *testing.T) { f(t, "defaults", renderPostgres(t, "defaults")) })
}

// keys returns the sorted keys of a map.
func keys[V any](m map[string]V) []string { return slices.Sorted(maps.Keys(m)) }

// equal fails t when got is not want.
func equal(t testing.TB, what string, got, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s = %v, want %v", what, got, want)
	}
}
