// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package chart

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	kubeschema "k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/version"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	appsv1client "k8s.io/client-go/kubernetes/typed/apps/v1"
	batchv1client "k8s.io/client-go/kubernetes/typed/batch/v1"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/rest"

	"github.com/ravindu-rev/ruralz/internal/testkit/apiserver"
	"github.com/ravindu-rev/ruralz/internal/testkit/kubeapi"
)

// limit bounds each wait of the suite, far above what one takes.
const limit = 2 * time.Minute

// unselected is why a test that asks an official API server skips.
const unselected = apiserver.EnvKubernetes + "=apiserver selects the official API servers of Kubernetes, which make kubernetes installs into bin/"

// servers are the official API servers that the tests of this process share, by
// their version, since one takes seconds to start.
var servers struct {
	sync.Mutex
	started map[string]*apiserver.Server
}

// TestMain ends the shared API servers.
func TestMain(m *testing.M) {
	servers.started = map[string]*apiserver.Server{}
	code := m.Run()
	for _, s := range servers.started {
		s.Close()
	}
	os.Exit(code)
}

// official is the API of a cluster of Kubernetes itself. Only the API server
// runs, so the suite does what Helm and the pods of the release wait for: it
// tells what became of the pods and the Jobs, as the kubelet and the controller
// of Jobs do. The release's namespace enforces the Pod Security Standard that
// every pod of the chart meets.
type official struct {
	*apiserver.Server
	t  testing.TB
	at clusterOptions
	// ctx ends after the other cleanups of the test, which use the API.
	ctx        context.Context
	kubeconfig string
	core       corev1client.CoreV1Interface
	apps       appsv1client.AppsV1Interface
	batch      batchv1client.BatchV1Interface
	dynamic    dynamic.Interface
	discovery  discovery.DiscoveryInterface

	watch    sync.Once
	watching sync.WaitGroup

	mu       sync.Mutex
	changed  chan struct{}
	deleting map[string]bool
	// installed reports that the release is there.
	installed bool
}

// startServer starts an official API server.
func startServer(t testing.TB, r apiserver.Release, o apiserver.Options) *apiserver.Server {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), limit)
	defer cancel()
	s, err := r.Start(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// shared returns the API server of a release that the tests share. The release's
// namespace holds nothing of an earlier test, and what t installs goes with it.
func shared(t testing.TB, r apiserver.Release) *official {
	t.Helper()
	servers.Lock()
	s := servers.started[r.Version]
	servers.Unlock()
	if s == nil {
		s = startServer(t, r, apiserver.Options{})
		servers.Lock()
		servers.started[r.Version] = s
		servers.Unlock()
	}
	o := newOfficial(t, s, oneCluster())
	for _, resource := range []string{kubeapi.Secrets, kubeapi.ConfigMaps, kubeapi.Pods} {
		if err := o.resource(resource).DeleteCollection(o.ctx, metav1.DeleteOptions{}, metav1.ListOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		if !o.installed {
			return
		}
		if _, err := o.helm("uninstall", o.at.release, "--namespace", o.at.namespace, "--no-hooks"); err != nil {
			t.Error(err)
		}
	})
	return o
}

// eachOfficial runs f as a subtest for the official API server of each release
// that is selected, side by side, and skips t when none is.
func eachOfficial(t *testing.T, f func(t *testing.T, r apiserver.Release)) {
	t.Helper()
	releases := apiserver.Selected(t)
	if len(releases) == 0 {
		t.Skip(unselected)
	}
	for _, r := range releases {
		t.Run("v"+r.Version, func(t *testing.T) {
			t.Parallel()
			f(t, r)
		})
	}
}

// newOfficial returns the API of s, a cluster with the options at, for one test.
func newOfficial(t testing.TB, s *apiserver.Server, at clusterOptions) *official {
	t.Helper()
	ctx, cancel := context.WithCancel(context.WithoutCancel(t.Context()))
	o := &official{Server: s, t: t, at: at, ctx: ctx, kubeconfig: filepath.Join(t.TempDir(), "kubeconfig"), changed: make(chan struct{}), deleting: map[string]bool{}}
	cert, key := s.Admin()
	cfg := &rest.Config{Host: s.URL(), QPS: -1, WarningHandler: warned{o}, TLSClientConfig: rest.TLSClientConfig{CAData: s.CA(), CertData: cert, KeyData: key}}
	var errs [5]error
	o.core, errs[0] = corev1client.NewForConfig(cfg)
	o.apps, errs[1] = appsv1client.NewForConfig(cfg)
	o.batch, errs[2] = batchv1client.NewForConfig(cfg)
	o.dynamic, errs[3] = dynamic.NewForConfig(cfg)
	o.discovery, errs[4] = discovery.NewDiscoveryClientForConfig(cfg)
	if err := errors.Join(append(errs[:], s.Kubeconfig(o.kubeconfig, at.namespace))...); err != nil {
		cancel()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		o.watching.Wait()
		if t.Failed() {
			t.Log(s.Log())
		}
	})
	if !at.empty {
		o.namespace(at.namespace, secured())
	}
	return o
}

// secured are the labels by which a namespace enforces the Pod Security Standard
// that every pod of the chart meets.
func secured() map[string]string {
	return map[string]string{"pod-security.kubernetes.io/enforce": "restricted", "pod-security.kubernetes.io/warn": "restricted"}
}

// secure gives the release's namespace, which the operator created, the labels of
// secured.
func (o *official) secure() {
	o.t.Helper()
	patch, err := json.Marshal(map[string]any{"metadata": map[string]any{"labels": secured()}})
	if err == nil {
		_, err = o.core.Namespaces().Patch(o.ctx, o.at.namespace, types.MergePatchType, patch, metav1.PatchOptions{})
	}
	if err != nil {
		o.t.Fatal(err)
	}
}

// warned fails a test for each warning that the API server gives it but that of
// a deprecated version of ruralz.io.
type warned struct{ o *official }

// HandleWarningHeader is told of the Warning header of a response, whose code
// 299 is that of a warning about the request. That of a deprecated version
// begins with the version and the kind.
func (w warned) HandleWarningHeader(code int, _, text string) {
	if words := strings.Fields(text); code != 299 || len(words) > 1 && text == w.o.deprecation(words[0], words[1]) {
		return
	}
	w.o.t.Errorf("the API server warns: %s", text)
}

// deprecation returns what the API server says to a request in a version of a
// kind of ruralz.io that its definition calls deprecated, and "" for any other
// one.
func (o *official) deprecation(apiVersion, kind string) string {
	o.t.Helper()
	version, ours := strings.CutPrefix(apiVersion, "ruralz.io/")
	kinds := kubeapi.RuralzKinds()
	at := slices.IndexFunc(kinds, func(k kubeapi.Kind) bool { return k.Kind == kind })
	if !ours || at < 0 {
		return ""
	}
	if d, ok := o.Definition(kinds[at].Plural + ".ruralz.io"); ok {
		for _, v := range versionsOf(o.t, d) {
			if v["name"] == version && v["deprecated"] == true {
				text, _ := v["deprecationWarning"].(string)
				return text
			}
		}
	}
	return ""
}

// kubectl runs the release's kubectl as the administrator, with stdin as its
// standard input, and returns what it prints. Beside that, one that succeeds
// says the warning of each deprecated version of a kind of ruralz.io in which
// stdin has an object, and nothing else.
func (o *official) kubectl(stdin string, args ...string) (string, error) {
	o.t.Helper()
	out, errs, err := o.Kubectl(o.ctx, stdin, args...)
	if err != nil {
		return "", err
	}
	type object struct{ APIVersion, Kind string }
	want := map[string]bool{}
	for docs := yaml.NewYAMLOrJSONDecoder(strings.NewReader(stdin), 4<<10); ; {
		var doc struct {
			object
			Items []object
		}
		if err := docs.Decode(&doc); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			o.t.Fatal(err)
		}
		for _, of := range append(doc.Items, doc.object) {
			if text := o.deprecation(of.APIVersion, of.Kind); text != "" {
				want["Warning: "+text+"\n"] = true
			}
		}
	}
	equal(o.t, "what kubectl "+strings.Join(args, " ")+" says", slices.Sorted(strings.Lines(errs)), slices.Sorted(maps.Keys(want)))
	return out, nil
}

// typed runs a command of kubectl, or several that pipes join, as somebody types
// it into a shell, and returns what it prints.
func (o *official) typed(command string) (string, error) {
	o.t.Helper()
	out := ""
	for part := range strings.SplitSeq(command, " | ") {
		words := regexp.MustCompile(`'[^']*'|\S+`).FindAllString(part, -1)
		for i, w := range words {
			words[i] = strings.Trim(w, "'")
		}
		if words[0] != "kubectl" {
			return "", fmt.Errorf("%s: the suite runs kubectl alone", command)
		}
		var err error
		if out, err = o.kubectl(out, words[1:]...); err != nil {
			return "", fmt.Errorf("%s: %w", command, err)
		}
	}
	return out, nil
}

// cluster returns o as the cluster of a test.
func (o *official) cluster() cluster { return cluster{api: o, kubeconfig: o.kubeconfig} }

// namespace creates a namespace unless it exists.
func (o *official) namespace(name string, labels map[string]string) {
	o.t.Helper()
	_, err := o.core.Namespaces().Create(o.ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}}, metav1.CreateOptions{})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		o.t.Fatal(err)
	}
}

// resource returns the objects of a resource of the core group in the
// release's namespace.
func (o *official) resource(name string) dynamic.ResourceInterface {
	return o.dynamic.Resource(kubeschema.GroupVersionResource{Version: "v1", Resource: name}).Namespace(o.at.namespace)
}

// Changed is that of kubeapi.Server for the Secrets and the ConfigMaps of the
// release's namespace.
func (o *official) Changed() <-chan struct{} {
	o.watch.Do(func() {
		for _, resource := range []string{kubeapi.Secrets, kubeapi.ConfigMaps} {
			o.watching.Go(func() { o.follow(resource) })
		}
	})
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.changed
}

// follow tells of each change of a resource until the test ends. A watch from
// no version on begins with the objects that exist, so none is missed between
// two.
func (o *official) follow(resource string) {
	for o.ctx.Err() == nil {
		w, err := o.resource(resource).Watch(o.ctx, metav1.ListOptions{})
		if err != nil {
			if o.ctx.Err() == nil {
				o.t.Errorf("watch the %s: %v", resource, err)
			}
			return
		}
		for range w.ResultChan() {
			o.mu.Lock()
			close(o.changed)
			o.changed = make(chan struct{})
			o.mu.Unlock()
		}
	}
}

func (o *official) SetData(resource, name string, data map[string]string) {
	o.t.Helper()
	kind, values := "ConfigMap", map[string]any{}
	for k, v := range data {
		values[k] = v
	}
	if resource == kubeapi.Secrets {
		kind = "Secret"
		for k, v := range data {
			values[k] = base64.StdEncoding.EncodeToString([]byte(v))
		}
	}
	object := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": kind, "metadata": map[string]any{"name": name}, "data": values}}
	_, err := o.resource(resource).Update(o.ctx, object, metav1.UpdateOptions{})
	if apierrors.IsNotFound(err) {
		_, err = o.resource(resource).Create(o.ctx, object, metav1.CreateOptions{})
	}
	if err != nil {
		o.t.Errorf("write %s/%s: %v", resource, name, err)
	}
}

func (o *official) Data(resource, name string) (map[string]string, bool) {
	o.t.Helper()
	object, err := o.resource(resource).Get(o.ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, false
	}
	data := map[string]string{}
	if err == nil {
		data, _, err = unstructured.NestedStringMap(object.Object, "data")
	}
	for k, v := range data {
		if resource == kubeapi.Secrets && err == nil {
			var b []byte
			b, err = base64.StdEncoding.DecodeString(v)
			data[k] = string(b)
		}
	}
	if err != nil {
		o.t.Errorf("read %s/%s: %v", resource, name, err)
	}
	return data, err == nil
}

// Delete removes an object at once, as the kubelet does with a pod whose
// containers ended.
func (o *official) Delete(resource, name string) {
	o.t.Helper()
	if err := o.resource(resource).Delete(o.ctx, name, metav1.DeleteOptions{GracePeriodSeconds: new(int64)}); err != nil && !apierrors.IsNotFound(err) {
		o.t.Errorf("delete %s/%s: %v", resource, name, err)
	}
}

func (o *official) createPod(name string, template corev1.PodTemplateSpec, claims []string) *corev1.Pod {
	o.t.Helper()
	return o.admit(name, template, claims, metav1.CreateOptions{})
}

// admit is createPod with more options, such as those of a dry run.
func (o *official) admit(name string, template corev1.PodTemplateSpec, claims []string, options metav1.CreateOptions) *corev1.Pod {
	o.t.Helper()
	pod, err := o.core.Pods(o.at.namespace).Create(o.ctx, podOf(o.at.namespace, name, template, claims), options)
	if err != nil {
		o.t.Fatalf("pod %s: %v", name, err)
	}
	return pod
}

// SetPod writes the status of a pod that exists. The first that is of a pod
// under deletion is the deletion, which its owner asks for.
func (o *official) SetPod(p kubeapi.Pod) {
	o.t.Helper()
	pods := o.core.Pods(o.at.namespace)
	o.mu.Lock()
	deleted := p.Deleting && !o.deleting[p.UID]
	o.deleting[p.UID] = p.Deleting
	o.mu.Unlock()
	if deleted {
		if err := pods.Delete(o.ctx, p.Name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			o.t.Errorf("delete pod %s: %v", p.Name, err)
		}
	}
	now := metav1.Now()
	ended := func(e *kubeapi.Ended) *corev1.ContainerStateTerminated {
		if e == nil {
			return nil
		}
		return &corev1.ContainerStateTerminated{ExitCode: int32(e.Code), Message: e.Message, StartedAt: metav1.NewTime(e.At), FinishedAt: metav1.NewTime(e.At)} //nolint:gosec // G115: an exit code.
	}
	status := corev1.PodStatus{Phase: corev1.PodRunning, PodIP: p.IP, PodIPs: []corev1.PodIP{{IP: p.IP}}}
	ready := corev1.PodCondition{Type: corev1.PodReady, Status: corev1.ConditionFalse, LastTransitionTime: now}
	if p.Ready {
		ready.Status = corev1.ConditionTrue
	}
	status.Conditions = []corev1.PodCondition{ready}
	for _, c := range p.Init {
		s := corev1.ContainerStatus{
			Name: c.Name, RestartCount: int32(c.Restarts), Ready: c.Ended != nil && c.Ended.Code == 0, //nolint:gosec // G115: a few restarts.
			State: corev1.ContainerState{Terminated: ended(c.Ended)}, LastTerminationState: corev1.ContainerState{Terminated: ended(c.Last)},
		}
		switch {
		case c.Ended != nil:
		case c.Running:
			s.State.Running = &corev1.ContainerStateRunning{StartedAt: now}
		default:
			s.State.Waiting = &corev1.ContainerStateWaiting{Reason: "PodInitializing"}
		}
		status.InitContainerStatuses = append(status.InitContainerStatuses, s)
	}
	patch, err := json.Marshal(map[string]any{"status": status})
	if err == nil {
		_, err = pods.Patch(o.ctx, p.Name, types.MergePatchType, patch, metav1.PatchOptions{}, "status")
	}
	if err != nil && !apierrors.IsNotFound(err) {
		o.t.Errorf("the status of pod %s: %v", p.Name, err)
	}
}

func (o *official) token(pod *corev1.Pod, of corev1.ServiceAccountTokenProjection) string {
	o.t.Helper()
	request := &authenticationv1.TokenRequest{Spec: authenticationv1.TokenRequestSpec{
		ExpirationSeconds: of.ExpirationSeconds, BoundObjectRef: &authenticationv1.BoundObjectReference{Kind: "Pod", APIVersion: "v1", Name: pod.Name, UID: pod.UID},
	}}
	if of.Audience != "" {
		request.Spec.Audiences = []string{of.Audience}
	}
	got, err := o.core.ServiceAccounts(o.at.namespace).CreateToken(o.ctx, pod.Spec.ServiceAccountName, request, metav1.CreateOptions{})
	if err != nil {
		o.t.Fatalf("a token of %s: %v", pod.Spec.ServiceAccountName, err)
	}
	return got.Status.Token
}

func (o *official) addressed() []corev1.Service {
	o.t.Helper()
	list, err := o.core.Services(o.at.namespace).List(o.ctx, metav1.ListOptions{})
	if err != nil {
		o.t.Fatal(err)
	}
	var out []corev1.Service
	for _, s := range list.Items {
		if s.Spec.ClusterIP != corev1.ClusterIPNone {
			out = append(out, s)
		}
	}
	return out
}

// listOf returns a list of objects, each JSON, as kubectl reads several from
// its standard input.
func listOf(objects []string) string {
	return `{"apiVersion":"v1","kind":"List","items":[` + strings.Join(objects, ",") + `]}`
}

func (o *official) define(definitions ...string) error {
	if _, err := o.kubectl(listOf(definitions), "apply", "--filename=-"); err != nil {
		return err
	}
	_, err := o.kubectl("", "wait", "--for=condition=Established", "--all", "--timeout="+limit.String(), "customresourcedefinitions")
	return err
}

func (o *official) apply(namespace string, objects ...string) error {
	o.t.Helper()
	if namespace != "" {
		o.namespace(namespace, nil)
	}
	_, err := o.kubectl(listOf(objects), "apply", "--namespace="+namespace, "--filename=-")
	return err
}

func (o *official) Definition(name string) (map[string]any, bool) {
	o.t.Helper()
	definitions := kubeschema.GroupVersionResource{Group: "apiextensions.k8s.io", Version: "v1", Resource: kubeapi.Definitions}
	object, err := o.dynamic.Resource(definitions).Get(o.ctx, name, metav1.GetOptions{})
	if err != nil {
		if !apierrors.IsNotFound(err) {
			o.t.Error(err)
		}
		return nil, false
	}
	return object.Object, true
}

func (o *official) Get(ctx context.Context, apiVersion, plural, namespace, name string) (map[string]any, error) {
	gv, err := kubeschema.ParseGroupVersion(apiVersion)
	if err != nil {
		return nil, err
	}
	object, err := o.dynamic.Resource(gv.WithResource(plural)).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	return object.Object, nil
}

// objects returns the version of every object of the cluster by its identity,
// but of those that the API server writes by itself.
func (o *official) objects() map[string]string {
	o.t.Helper()
	own := []string{"endpoints", "events", "ipaddresses", "leases", "servicecidrs"}
	groups, err := o.discovery.ServerPreferredResources()
	if err != nil {
		o.t.Fatal(err)
	}
	out := map[string]string{}
	for _, g := range groups {
		gv, err := kubeschema.ParseGroupVersion(g.GroupVersion)
		if err != nil {
			o.t.Fatal(err)
		}
		for _, r := range g.APIResources {
			if !slices.Contains(r.Verbs, "list") || !slices.Contains(r.Verbs, "delete") || slices.Contains(own, r.Name) {
				continue
			}
			list, err := o.dynamic.Resource(gv.WithResource(r.Name)).List(o.ctx, metav1.ListOptions{})
			if err != nil {
				o.t.Fatalf("list the %s: %v", r.Name, err)
			}
			for _, item := range list.Items {
				out[identity(r.Kind, item.GetNamespace(), item.GetName())] = item.GetResourceVersion()
			}
		}
	}
	return out
}

// identity names an object of the cluster.
func identity(kind, namespace, name string) string { return kind + " " + namespace + "/" + name }

func (o *official) conversions() (succeeded int, wrong []string) {
	o.t.Helper()
	succeeded, wrong, err := o.Conversions(o.ctx)
	if err != nil {
		o.t.Error(err)
	}
	return succeeded, wrong
}

// install installs the release in a cluster that has the namespaces its
// objects are in, which the operator creates.
func (o *official) install(dir, values string, args ...string) manifest {
	o.t.Helper()
	for _, object := range o.at.render(o.t, dir, "", values, args...).objects {
		if name := object.GetNamespace(); name != "" {
			o.namespace(name, nil)
		}
	}
	return o.run("install", dir, values, args...)
}

func (o *official) upgrade(dir, values string, args ...string) manifest {
	o.t.Helper()
	return o.run("upgrade", dir, values, args...)
}

// helm runs Helm as the administrator and returns what it prints. Whatever it
// says beside that, such as a warning of the API server, is an error.
func (o *official) helm(args ...string) (string, error) {
	o.t.Helper()
	out, errs, err := output(helmCommand(o.ctx, o.t, o.kubeconfig, args...))
	if err != nil || errs != "" {
		return "", fmt.Errorf("helm %s: %w: %s", strings.Join(args, " "), cmp.Or(err, errors.New("it says")), errs)
	}
	return out, nil
}

// run has Helm install or upgrade the release and returns its objects.
func (o *official) run(command, dir, values string, args ...string) manifest {
	o.t.Helper()
	m := o.beside(o.at.site, command, dir, values, args...)
	o.installed = true
	return m
}

// beside is run for the release of s, which the cluster has beside its own.
func (o *official) beside(s site, command, dir, values string, args ...string) manifest {
	o.t.Helper()
	if _, err := o.helm(s.arguments(command, dir, values, args...)...); err != nil {
		o.t.Fatal(err)
	}
	var text strings.Builder
	for _, part := range []string{"manifest", "hooks"} {
		out, err := o.helm("get", part, s.release, "--namespace", s.namespace)
		if err != nil {
			o.t.Fatal(err)
		}
		text.WriteString(out + "\n")
	}
	return manifest{objects: decode(o.t, text.String()), text: text.String()}
}

func (o *official) uninstall(_ manifest, run func(j *batchv1.Job) (code int, message string)) {
	o.t.Helper()
	cmd := helmCommand(o.ctx, o.t, o.kubeconfig, "uninstall", o.at.release, "--namespace", o.at.namespace)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		o.t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	ran := map[types.UID]bool{}
	for {
		select {
		case err := <-done:
			if err != nil {
				o.t.Fatalf("helm uninstall: %v\n%s", err, out.String())
			}
			o.installed = false
			return
		case <-tick.C:
		}
		jobs, err := o.batch.Jobs(o.at.namespace).List(o.ctx, metav1.ListOptions{})
		if err != nil {
			o.t.Fatal(err)
		}
		for _, j := range jobs.Items {
			if j.Annotations["helm.sh/hook"] != "" && !ran[j.UID] {
				ran[j.UID] = true
				code, message := run(&j)
				o.end(j.Name, code, message)
			}
		}
	}
}

// end writes the status of a Job whose pod ended.
func (o *official) end(name string, code int, message string) {
	o.t.Helper()
	now := metav1.Now()
	status := batchv1.JobStatus{StartTime: &now, Succeeded: 1, CompletionTime: &now}
	conditions := []batchv1.JobConditionType{batchv1.JobSuccessCriteriaMet, batchv1.JobComplete}
	if code != 0 {
		status = batchv1.JobStatus{StartTime: &now, Failed: 1}
		conditions = []batchv1.JobConditionType{batchv1.JobFailureTarget, batchv1.JobFailed}
	}
	// Kubernetes 1.31 is the first whose controller writes the first condition,
	// and whose API server takes it for every Job.
	if version.MustParseSemantic(o.Release().Version).LessThan(version.MustParseSemantic("1.31.0")) {
		conditions = conditions[1:]
	}
	for _, c := range conditions {
		status.Conditions = append(status.Conditions, batchv1.JobCondition{Type: c, Status: corev1.ConditionTrue, LastProbeTime: now, LastTransitionTime: now, Message: message})
	}
	patch, err := json.Marshal(map[string]any{"status": status})
	if err == nil {
		_, err = o.batch.Jobs(o.at.namespace).Patch(o.ctx, name, types.MergePatchType, patch, metav1.PatchOptions{}, "status")
	}
	if err != nil {
		o.t.Errorf("the status of the Job %s: %v", name, err)
	}
}
