// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package chart

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/ravindu-rev/ruralz/internal/testkit/apiserver"
	"github.com/ravindu-rev/ruralz/internal/testkit/kubeapi"
)

// accountDir is where a pod finds its service account's token.
const accountDir = "/var/run/secrets/kubernetes.io/serviceaccount"

// rootCAs is the ConfigMap by which a controller of Kubernetes gives each
// namespace the CA of the API server.
const rootCAs = "kube-root-ca.crt"

// cluster is a Kubernetes API that the suite installs the chart in, with the
// kubeconfig of its administrator.
type cluster struct {
	api
	kubeconfig string
	// helm are the arguments that Helm renders with against it.
	helm []string
}

// api is what the suite asks of the API of a cluster: memory is that of
// internal/testkit/kubeapi, which every run has, and official the one of
// Kubernetes itself. What no API server does but a controller or the scheduler,
// each does in its place.
type api interface {
	// These are the methods of kubeapi.Server.
	CA() []byte
	Env() map[string]string
	Changed() <-chan struct{}
	SetData(resource, name string, data map[string]string)
	Data(resource, name string) (map[string]string, bool)
	Delete(resource, name string)
	SetPod(p kubeapi.Pod)
	Definition(name string) (map[string]any, bool)
	Get(ctx context.Context, apiVersion, plural, namespace, name string) (map[string]any, error)

	// define applies definitions, and apply the objects of a namespace, which
	// it creates if need be, or of none, each the JSON of its author, as kubectl
	// apply does.
	define(definitions ...string) error
	apply(namespace string, objects ...string) error
	// conversions returns how many calls of the conversion webhook succeeded,
	// and what is wrong with each other one.
	conversions() (succeeded int, wrong []string)
	// install installs the chart in dir with a values file and more arguments
	// of Helm, and returns the objects of the release, those of its hooks too.
	install(dir, values string, args ...string) manifest
	// upgrade upgrades the installed release, with the arguments of install.
	upgrade(dir, values string, args ...string) manifest
	// uninstall uninstalls the release m, whose hooks' Jobs run runs to their
	// end.
	uninstall(m manifest, run func(j *batchv1.Job) (code int, message string))
	// createPod creates the pod of a template, which has a volume for each
	// claim, and returns it as the API holds it.
	createPod(name string, template corev1.PodTemplateSpec, claims []string) *corev1.Pod
	// token returns a token of a pod's service account.
	token(pod *corev1.Pod, of corev1.ServiceAccountTokenProjection) string
	// addressed returns the Services of the release that have an address of
	// their own.
	addressed() []corev1.Service
}

// clusterOptions are what sets a cluster with pods apart from another one that a
// test runs beside it in the same network namespace.
type clusterOptions struct {
	// site is that of the release.
	site
	// device is what the names of its network devices begin with: that of the
	// bridge, number 0, and those of its pods.
	device string
	// pods is the network of its pods, as the address of the bridge in it, where
	// the API server and the cluster's DNS listen.
	pods netip.Prefix
	// services are the addresses of its Services.
	services netip.Prefix
	// issuer is the issuer of its service accounts' tokens, empty for the name
	// that the API server has inside of the cluster.
	issuer string
	// empty reports that the operator creates the release's namespace, which
	// kubelet.prepare then makes ready.
	empty bool
}

// oneCluster are the options of a test's only cluster.
func oneCluster() clusterOptions {
	return clusterOptions{site: suite(), device: "rzk", pods: netip.MustParsePrefix("10.96.0.1/16"), services: netip.MustParsePrefix("10.97.0.0/16")}
}

// bridge is the name of the bridge that joins the pods.
func (o clusterOptions) bridge() string { return o.device + "0" }

// firstPod is the address of the first pod, each other one having the next. Those
// before it are of hosts outside of the cluster.
func (o clusterOptions) firstPod() netip.Addr {
	addr := o.pods.Addr().As4()
	addr[2], addr[3] = 1, 1
	return netip.AddrFrom4(addr)
}

// variant is a cluster that the suite's tests run on.
type variant struct {
	name string
	// release is that of an official API server, nil for the API in memory.
	release *apiserver.Release
}

// variants returns the API in memory and the official one of each release of
// Kubernetes that apiserver.EnvKubernetes selects.
func variants(t testing.TB) []variant {
	t.Helper()
	out := []variant{{name: "memory"}}
	for _, r := range apiserver.Selected(t) {
		out = append(out, variant{name: "v" + r.Version, release: &r})
	}
	return out
}

// eachCluster runs f as a subtest on every variant, side by side, in a namespace
// that holds nothing of the release.
func eachCluster(t *testing.T, f func(t *testing.T, c cluster)) {
	t.Helper()
	for _, v := range variants(t) {
		t.Run(v.name, func(t *testing.T) {
			t.Parallel()
			if v.release == nil {
				f(t, newMemory(t, suite(), kubeapi.Options{}))
				return
			}
			f(t, shared(t, *v.release).cluster())
		})
	}
}

// start starts the cluster of a variant with pods, whose Services lead where
// services does.
func (v variant) start(t *testing.T, o clusterOptions, services func(ctx context.Context, namespace, name string, port int) (net.Conn, error)) cluster {
	t.Helper()
	addr := netip.AddrPortFrom(o.pods.Addr(), 6443)
	if v.release != nil {
		s := startServer(t, *v.release, apiserver.Options{Addr: addr, Services: o.services, Issuer: o.issuer})
		t.Cleanup(s.Close)
		return newOfficial(t, s, o).cluster()
	}
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", addr.String())
	if err != nil {
		t.Fatal(err)
	}
	return newMemory(t, o.site, kubeapi.Options{Listener: ln, Services: services})
}

// render renders the chart with access to the cluster.
func (c cluster) render(t *testing.T, name string, args ...string) manifest {
	t.Helper()
	return renderChart(t, chartOf(t, name), c.kubeconfig, name, append(slices.Clone(c.helm), args...)...)
}

// memory is the API of internal/testkit/kubeapi, which holds what the pods of
// the release reach: Secrets, ConfigMaps, pods and custom objects.
type memory struct {
	*kubeapi.Server
	site
	t          testing.TB
	kubeconfig string

	mu       sync.Mutex
	accounts map[string]kubeapi.Account
	created  int
	// installed is what install installed.
	installed manifest
}

// newMemory starts the API in memory of the namespace of a release.
func newMemory(t testing.TB, at site, o kubeapi.Options) cluster {
	t.Helper()
	o.Namespace = at.namespace
	s, err := kubeapi.New(o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	m := &memory{Server: s, site: at, t: t, kubeconfig: filepath.Join(t.TempDir(), "kubeconfig"), accounts: map[string]kubeapi.Account{}}
	if err := s.Account("operator", kubeapi.All()).Kubeconfig(m.kubeconfig); err != nil {
		t.Fatal(err)
	}
	return cluster{api: m, kubeconfig: m.kubeconfig, helm: m.lenient()}
}

// lenient has Helm check no object with the schemas of the API, which this one
// does not have.
func (m *memory) lenient() []string { return []string{"--disable-openapi-validation"} }

func (m *memory) define(definitions ...string) error {
	return m.Define("kubectl", kubeapi.ClientSide, definitions...)
}

func (m *memory) apply(namespace string, objects ...string) error {
	return m.Apply("kubectl", namespace, objects...)
}

func (m *memory) conversions() (succeeded int, wrong []string) {
	for _, c := range m.Conversions() {
		if c.Err != "" || c.Service != m.release+"-control-webhook" || c.Namespace != m.namespace {
			wrong = append(wrong, fmt.Sprintf("%+v", c))
			continue
		}
		succeeded++
	}
	return succeeded, wrong
}

// upgrade installs the release as it is now, and deletes the Secrets and the
// ConfigMaps that it does not have any more.
func (m *memory) upgrade(dir, values string, args ...string) manifest {
	m.t.Helper()
	before := m.installed
	out := m.install(dir, values, args...)
	for _, o := range all[*corev1.Secret](before) {
		if _, has := find[*corev1.Secret](out, o.Name); !has {
			m.Delete(kubeapi.Secrets, o.Name)
		}
	}
	for _, o := range all[*corev1.ConfigMap](before) {
		if _, has := find[*corev1.ConfigMap](out, o.Name); !has {
			m.Delete(kubeapi.ConfigMaps, o.Name)
		}
	}
	return out
}

// install creates the Secrets and the ConfigMaps of the rendered release, and
// its service accounts with what the Roles and ClusterRoles bound to them grant.
func (m *memory) install(dir, values string, args ...string) manifest {
	m.t.Helper()
	out := m.render(m.t, dir, m.kubeconfig, values, append(m.lenient(), args...)...)
	for _, o := range all[*corev1.Secret](out) {
		data := map[string]string{}
		for key, v := range o.Data {
			data[key] = string(v)
		}
		m.SetData(kubeapi.Secrets, o.Name, data)
	}
	for _, o := range all[*corev1.ConfigMap](out) {
		m.SetData(kubeapi.ConfigMaps, o.Name, o.Data)
	}
	for _, account := range all[*corev1.ServiceAccount](out) {
		var granted []rbacv1.PolicyRule
		bound := func(subjects []rbacv1.Subject) bool {
			return slices.ContainsFunc(subjects, func(s rbacv1.Subject) bool { return s.Name == account.Name && s.Namespace == m.namespace })
		}
		for _, b := range all[*rbacv1.RoleBinding](out) {
			if bound(b.Subjects) {
				granted = append(granted, get[*rbacv1.Role](m.t, out, b.RoleRef.Name).Rules...)
			}
		}
		for _, b := range all[*rbacv1.ClusterRoleBinding](out) {
			if bound(b.Subjects) {
				granted = append(granted, get[*rbacv1.ClusterRole](m.t, out, b.RoleRef.Name).Rules...)
			}
		}
		var rules []kubeapi.Rule
		for _, r := range granted {
			for _, resource := range r.Resources {
				rules = append(rules, kubeapi.Rule{Resource: resource, Verbs: r.Verbs, Names: r.ResourceNames})
			}
		}
		m.mu.Lock()
		m.accounts[account.Name] = m.Account(account.Name, rules...)
		m.mu.Unlock()
	}
	m.installed = out
	return out
}

func (m *memory) uninstall(release manifest, run func(j *batchv1.Job) (code int, message string)) {
	m.t.Helper()
	for _, j := range all[*batchv1.Job](release) {
		if j.Annotations["helm.sh/hook"] != "post-delete" {
			continue
		}
		if code, message := run(j); code != 0 {
			m.t.Fatalf("the Job %s ended with %d: %s", j.Name, code, message)
		}
	}
}

// createPod gives the pod what the API server adds to one whose service account
// may use the API: a volume with a token, the CA of the server and the
// namespace.
func (m *memory) createPod(name string, template corev1.PodTemplateSpec, claims []string) *corev1.Pod {
	m.mu.Lock()
	m.created++
	uid := types.UID(fmt.Sprintf("00000000-0000-4000-8000-%012d", m.created))
	m.mu.Unlock()
	pod := podOf(m.namespace, name, template, claims)
	pod.UID = uid
	if auto := pod.Spec.AutomountServiceAccountToken; auto != nil && !*auto {
		return pod
	}
	const volume = "kube-api-access"
	pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{Name: volume, VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{Sources: []corev1.VolumeProjection{
		{ServiceAccountToken: &corev1.ServiceAccountTokenProjection{Path: "token"}},
		{ConfigMap: &corev1.ConfigMapProjection{LocalObjectReference: corev1.LocalObjectReference{Name: rootCAs}}},
		{DownwardAPI: &corev1.DownwardAPIProjection{Items: []corev1.DownwardAPIVolumeFile{{Path: "namespace", FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.namespace"}}}}},
	}}}})
	for _, list := range [][]corev1.Container{pod.Spec.InitContainers, pod.Spec.Containers} {
		for i := range list {
			list[i].VolumeMounts = append(list[i].VolumeMounts, corev1.VolumeMount{Name: volume, MountPath: accountDir, ReadOnly: true})
		}
	}
	return pod
}

// podOf returns the pod of a template with a volume for each claim, as the
// controller of a StatefulSet makes it in its namespace, on a Kubernetes node.
func podOf(namespace, name string, template corev1.PodTemplateSpec, claims []string) *corev1.Pod {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: template.Labels, Annotations: template.Annotations}, Spec: *template.Spec.DeepCopy()}
	pod.Spec.NodeName = "node-1"
	for _, c := range claims {
		pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{Name: c, VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: c + "-" + name},
		}})
	}
	return pod
}

func (m *memory) token(pod *corev1.Pod, of corev1.ServiceAccountTokenProjection) string {
	if of.Audience != "" {
		m.t.Errorf("pod %s: the API in memory issues no token for the audience %s", pod.Name, of.Audience)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.accounts[pod.Spec.ServiceAccountName].Token
}

// addressed: its Services have the addresses of their pods alone.
func (m *memory) addressed() []corev1.Service { return nil }
