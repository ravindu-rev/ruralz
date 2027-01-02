// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration && linux

package chart

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/testkit/kubeapi"
	"github.com/ravindu-rev/ruralz/internal/testkit/proc"
)

// What both images hold: their binaries in binDir, and the certificate
// authorities that are trusted everywhere in authoritiesFile.
const (
	binDir          = "/usr/local/bin"
	authoritiesFile = "/etc/ssl/certs/ca-certificates.crt"
)

// kubelet stands in for what runs the chart's pods: the controllers that
// create them, the scheduler, the kubelet and the container runtime of a
// Kubernetes node, the cluster's Services and its DNS. It runs the rendered
// pod templates as they are: each pod in a network namespace of its own, each
// container as the image's binary in an empty, read-only root directory with
// the volumes, arguments and variables its spec gives it, init containers first
// and one by one, again when they fail. Secrets and ConfigMaps come from the API
// and are mounted when they appear, with the modes and owners the kubelet gives
// them, and so are the tokens of a pod's service account; the pods' states go
// back to the API. A field of a template it does not know fails the test.
type kubelet struct {
	cluster

	t   *testing.T
	at  clusterOptions
	dir string
	// images are the files of binDir in each image, by the image's name and, where
	// a test runs several releases, by NAME:TAG.
	images map[string][]string
	// commanded are the servers among them that take their time from a test, as those
	// of make released do. They get that of this machine.
	commanded map[string]bool
	// authorities is the file that every container has as authoritiesFile, empty
	// for none.
	authorities string
	// user runs the containers as the pods' user; it is false in a user
	// namespace, which maps only the test's own.
	user bool
	// open are what serves the addresses of the Services, until the test ends.
	open []net.Listener
	// exposed are the Services whose address leads to their pods.
	exposed map[types.UID]bool
	busy    sync.WaitGroup

	mu       sync.Mutex
	pods     map[string]*podRun
	services []*corev1.Service
	// outside are the addresses of the names that hosts outside of the cluster
	// have, such as those of another Region, and last is the newest of them.
	outside map[string]netip.Addr
	last    netip.Addr
	created int
	next    netip.Addr
	// reached counts the connections of the API server to Services.
	reached int
}

// newKubelet starts a cluster without pods on a variant, in the network
// namespace of a test that inNetworks runs.
func newKubelet(t *testing.T, v variant, images map[string][]string) *kubelet {
	t.Helper()
	return newKubeletOf(t, v, oneCluster(), images)
}

// newKubeletOf is newKubelet for a cluster with options of its own, which a test
// starts beside another one.
func newKubeletOf(t *testing.T, v variant, at clusterOptions, images map[string][]string) *kubelet {
	t.Helper()
	if err := proc.AddBridge(at.bridge(), at.pods); err != nil {
		if errors.Is(err, syscall.EOPNOTSUPP) {
			t.Skipf("the kernel has no bridge driver for the pods' network: %v", err)
		}
		t.Fatal(err)
	}
	k := &kubelet{
		t: t, at: at, dir: t.TempDir(), images: images,
		user: os.Getenv(proc.EnvNetNSUser) != "1", next: at.firstPod(), last: at.pods.Addr(),
		pods: map[string]*podRun{}, exposed: map[types.UID]bool{}, outside: map[string]netip.Addr{},
	}
	k.cluster = v.start(t, at, k.reach)
	if !at.empty {
		k.prepare()
	}
	dns, err := (&net.ListenConfig{}).ListenPacket(t.Context(), "udp", netip.AddrPortFrom(at.pods.Addr(), 53).String())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	k.busy.Go(func() { k.answer(dns) })
	k.busy.Go(func() { k.refresh(ctx) })
	t.Cleanup(func() {
		k.mu.Lock()
		pods := slices.Collect(maps.Values(k.pods))
		k.mu.Unlock()
		for _, p := range pods {
			p.kill()
		}
		cancel()
		_ = dns.Close()
		for _, ln := range k.open {
			_ = ln.Close()
		}
		k.busy.Wait()
		if t.Failed() {
			k.dump()
		}
	})
	return k
}

// prepare makes the release's namespace, which exists, ready for its pods: it
// gives it the CA of the API server, as a controller of Kubernetes does, and one
// that the operator created enforces what the suite's own does.
func (k *kubelet) prepare() {
	k.t.Helper()
	if o, ok := k.api.(*official); ok && k.at.empty {
		o.secure()
	}
	k.SetData(kubeapi.ConfigMaps, rootCAs, map[string]string{"ca.crt": string(k.CA())})
}

// dump logs what every container of a failed test wrote last.
func (k *kubelet) dump() {
	logs, _ := filepath.Glob(filepath.Join(k.dir, "logs", "*"))
	for _, name := range logs {
		b, _ := os.ReadFile(name) //nolint:gosec // G304: a log of the test's processes.
		if len(b) > 0 {
			k.t.Logf("%s:\n%s", filepath.Base(name), b[max(0, len(b)-8<<10):])
		}
	}
}

// own gives a file of the cluster's the mode and, as the kubelet does for
// the volumes of a pod with an fsGroup, the pods' group. Where the test's own
// user, who owns the file, runs the containers, it keeps what the mode gives
// an owner.
func (k *kubelet) own(name string, mode os.FileMode) {
	k.t.Helper()
	if !k.user {
		mode &^= 0o077
	} else if err := os.Chown(name, 0, podUser); err != nil { //nolint:gosec // G703: a file of the cluster's own directory.
		k.t.Error(err)
	}
	if err := os.Chmod(name, mode); err != nil { //nolint:gosec // G703: a file of the cluster's own directory.
		k.t.Error(err)
	}
}

// mkdir creates a directory of the cluster's with the mode.
func (k *kubelet) mkdir(name string, mode os.FileMode) string {
	k.t.Helper()
	if err := os.MkdirAll(name, 0o750); err != nil { //nolint:gosec // G703: a directory of the cluster's own.
		k.t.Error(err)
	}
	k.own(name, mode)
	return name
}

// install installs the chart in dir as api.install does, and has the Services
// of the release lead to its pods.
func (k *kubelet) install(dir, values string, args ...string) manifest {
	k.t.Helper()
	m := k.cluster.install(dir, values, args...)
	k.lead(m)
	return m
}

// upgrade upgrades the release as api.upgrade does, and has its Services lead to
// its pods.
func (k *kubelet) upgrade(dir, values string, args ...string) manifest {
	k.t.Helper()
	m := k.cluster.upgrade(dir, values, args...)
	k.lead(m)
	return m
}

// lead has the Services of m lead to its pods.
func (k *kubelet) lead(m manifest) {
	k.t.Helper()
	k.mu.Lock()
	k.services = all[*corev1.Service](m)
	k.mu.Unlock()
	for _, s := range k.addressed() {
		if !k.exposed[s.UID] {
			k.exposed[s.UID] = true
			k.expose(s)
		}
	}
}

// host gives a host outside of the cluster an address of its own that the pods
// reach, where the test listens, and has the cluster's DNS know it by name.
func (k *kubelet) host(name string) netip.Addr {
	k.t.Helper()
	k.mu.Lock()
	k.last = k.last.Next()
	addr := k.last
	k.outside[name] = addr
	k.mu.Unlock()
	if err := proc.AddAddress(k.at.bridge(), netip.PrefixFrom(addr, addr.BitLen())); err != nil {
		k.t.Fatal(err)
	}
	return addr
}

// expose has the address of a Service lead to its pods, as kube-proxy does: an
// API server calls the Service of a webhook by its address.
func (k *kubelet) expose(s corev1.Service) {
	k.t.Helper()
	addr, err := netip.ParseAddr(s.Spec.ClusterIP)
	if err == nil {
		err = proc.AddAddress(k.at.bridge(), netip.PrefixFrom(addr, addr.BitLen()))
	}
	if err != nil {
		k.t.Fatalf("the address of the Service %s: %v", s.Name, err)
	}
	for _, p := range s.Spec.Ports {
		if p.Protocol != corev1.ProtocolTCP {
			continue
		}
		ln, err := (&net.ListenConfig{}).Listen(k.t.Context(), "tcp", netip.AddrPortFrom(addr, uint16(p.Port)).String()) //nolint:gosec // G115: a port of a Service.
		if err != nil {
			k.t.Fatal(err)
		}
		k.open = append(k.open, ln)
		k.busy.Go(func() { k.forward(ln, s.Name, int(p.Port)) })
	}
}

// forward joins each connection to a port of a Service to one with a pod, until
// ln closes. One without a pod ends at once.
func (k *kubelet) forward(ln net.Listener, service string, port int) {
	for {
		client, err := ln.Accept()
		if err != nil {
			return
		}
		go func() {
			defer func() { _ = client.Close() }()
			ctx, cancel := context.WithTimeout(context.Background(), limit)
			defer cancel()
			pod, err := k.reach(ctx, k.at.namespace, service, port)
			if err != nil {
				return
			}
			defer func() { _ = pod.Close() }()
			go func() {
				_, _ = io.Copy(pod, client)
				_ = pod.(*net.TCPConn).CloseWrite()
			}()
			_, _ = io.Copy(client, pod)
		}()
	}
}

// podRun is one pod.
type podRun struct {
	k      *kubelet
	n      int // counts the pods of the cluster
	name   string
	pod    *corev1.Pod
	addr   netip.Addr
	domain string // the headless Service that names it, "" for none
	labels map[string]string
	spec   corev1.PodSpec
	dir    string
	net    *proc.NetNS
	files  []mounted
	init   []runnable
	main   runnable
	cancel context.CancelFunc
	done   chan struct{}

	mu       sync.Mutex
	states   []kubeapi.Container
	current  *proc.Process
	ready    bool
	stopping bool
	// failing reports that the test expects the pod's server to end by itself.
	failing bool
	code    int
	message string
}

// runnable is a container with its command, variables and mounts resolved.
type runnable struct {
	spec corev1.Container
	// program is the file outside of the container that its command starts.
	program string
	command []string
	env     []string
	mounts  []proc.Mount
}

// imageOf returns the name of a container's image, without its registry,
// tag and digest.
func imageOf(c corev1.Container) string {
	name, _, _ := strings.Cut(path.Base(c.Image), ":")
	return name
}

// contents returns the files of binDir in a container's image, those of its tag
// where the test has an image of it.
func (k *kubelet) contents(c corev1.Container) []string {
	tagged, _, _ := strings.Cut(path.Base(c.Image), "@")
	if files, ok := k.images[tagged]; ok {
		return files
	}
	return k.images[imageOf(c)]
}

// replicas creates the pods of a StatefulSet, all at once as its Parallel
// management does.
func (k *kubelet) replicas(set *appsv1.StatefulSet) []*podRun {
	k.t.Helper()
	var out []*podRun
	for i := range *set.Spec.Replicas {
		out = append(out, k.replica(set, int(i)))
	}
	return out
}

// replica creates one pod of a StatefulSet, with the volume the ordinal has
// or a new one.
func (k *kubelet) replica(set *appsv1.StatefulSet, ordinal int) *podRun {
	k.t.Helper()
	name := set.Name + "-" + strconv.Itoa(ordinal)
	claims := map[string]string{}
	for _, c := range set.Spec.VolumeClaimTemplates {
		dir := k.claim(c.Name, name)
		if _, err := os.Stat(dir); err != nil { //nolint:gosec // G703: a directory of the cluster's own.
			k.mkdir(dir, os.ModeSetgid|0o775)
		}
		claims[c.Name] = dir
	}
	return k.start(name, set.Spec.ServiceName, set.Spec.Template, claims)
}

// claim returns the directory of a pod's volume.
func (k *kubelet) claim(claim, pod string) string {
	return filepath.Join(k.dir, "volumes", claim+"-"+pod)
}

// lose deletes the volume of a pod that is gone.
func (k *kubelet) lose(pod string) {
	k.t.Helper()
	if err := os.RemoveAll(k.claim("data", pod)); err != nil {
		k.t.Fatal(err)
	}
}

// start creates a pod and runs it until it ends or the test stops it.
func (k *kubelet) start(name, domain string, template corev1.PodTemplateSpec, claims map[string]string) *podRun {
	k.t.Helper()
	pod := k.createPod(name, template, keys(claims))
	k.mu.Lock()
	k.created++
	n, addr := k.created, k.next
	k.next = addr.Next()
	k.mu.Unlock()
	p := &podRun{
		k: k, n: n, name: name, pod: pod, domain: domain, labels: pod.Labels, spec: pod.Spec,
		addr: addr, dir: k.mkdir(filepath.Join(k.dir, "pods", strconv.Itoa(n)), 0o755), done: make(chan struct{}),
	}
	if len(p.spec.Containers) != 1 {
		k.t.Fatalf("pod %s has %d containers, want one", name, len(p.spec.Containers))
	}
	var err error
	if p.net, err = proc.NewNetNS(k.at.bridge(), k.at.device+strconv.Itoa(n), netip.PrefixFrom(p.addr, k.at.pods.Bits())); err != nil {
		k.t.Fatal(err)
	}
	dirs := p.volumes(claims)
	for _, c := range p.spec.InitContainers {
		p.init = append(p.init, p.resolve(c, dirs))
		p.states = append(p.states, kubeapi.Container{Name: c.Name})
	}
	p.main = p.resolve(p.spec.Containers[0], dirs)
	k.mu.Lock()
	k.pods[name] = p
	k.mu.Unlock()
	p.publish()
	var ctx context.Context
	ctx, p.cancel = context.WithCancel(context.Background())
	go p.run(ctx)
	return p
}

// mounted is a volume whose files the kubelet writes.
type mounted struct {
	dir     string
	mode    os.FileMode
	sources []source
}

// source is a part of the files of a volume: the keys of a Secret or a
// ConfigMap, or files that stay as they were at the pod's start.
type source struct {
	resource, name string
	optional       bool
	// items are the keys that the volume shows, each as a file of its path; nil
	// shows every key.
	items []corev1.KeyToPath
	files map[string]string
}

// volumes creates the pod's volumes and returns their directories by name.
func (p *podRun) volumes(claims map[string]string) map[string]string {
	p.k.t.Helper()
	dirs := map[string]string{}
	keyed := func(resource, name string, optional *bool, items []corev1.KeyToPath) source {
		return source{resource: resource, name: name, optional: optional != nil && *optional, items: items}
	}
	for _, v := range p.spec.Volumes {
		var mode *int32
		var sources []source
		switch {
		case v.PersistentVolumeClaim != nil:
			dirs[v.Name] = claims[v.Name]
			continue
		case v.EmptyDir != nil:
			dirs[v.Name] = p.k.mkdir(filepath.Join(p.dir, "volume-"+v.Name), os.ModeSetgid|0o777)
			continue
		case v.Secret != nil:
			mode, sources = v.Secret.DefaultMode, []source{keyed(kubeapi.Secrets, v.Secret.SecretName, v.Secret.Optional, v.Secret.Items)}
		case v.ConfigMap != nil:
			mode, sources = v.ConfigMap.DefaultMode, []source{keyed(kubeapi.ConfigMaps, v.ConfigMap.Name, v.ConfigMap.Optional, v.ConfigMap.Items)}
		case v.Projected != nil:
			mode = v.Projected.DefaultMode
			for _, s := range v.Projected.Sources {
				switch {
				case s.ServiceAccountToken != nil:
					sources = append(sources, source{files: map[string]string{s.ServiceAccountToken.Path: p.k.token(p.pod, *s.ServiceAccountToken)}})
				case s.Secret != nil:
					sources = append(sources, keyed(kubeapi.Secrets, s.Secret.Name, s.Secret.Optional, s.Secret.Items))
				case s.ConfigMap != nil:
					sources = append(sources, keyed(kubeapi.ConfigMaps, s.ConfigMap.Name, s.ConfigMap.Optional, s.ConfigMap.Items))
				case s.DownwardAPI != nil:
					fields := map[string]string{}
					for _, f := range s.DownwardAPI.Items {
						fields[f.Path] = p.field(f.FieldRef.FieldPath)
					}
					sources = append(sources, source{files: fields})
				default:
					p.k.t.Fatalf("pod %s: the test's kubelet does not know the source %+v of volume %s", p.name, s, v.Name)
				}
			}
		default:
			p.k.t.Fatalf("pod %s: the test's kubelet does not know volume %+v", p.name, v)
		}
		m := mounted{dir: p.k.mkdir(filepath.Join(p.dir, "volume-"+v.Name), os.ModeSetgid|0o775), mode: 0o644, sources: sources}
		if mode != nil {
			m.mode = os.FileMode(*mode) //nolint:gosec // G115: a file mode.
		}
		p.files = append(p.files, m)
		dirs[v.Name] = m.dir
	}
	return dirs
}

// resolve returns the container c with what the kubelet and the runtime
// give it.
func (p *podRun) resolve(c corev1.Container, dirs map[string]string) runnable {
	p.k.t.Helper()
	vars := p.k.Env()
	vars["PATH"], vars["HOSTNAME"] = binDir, p.name
	secret := func(name, key string) (string, bool) {
		data, _ := p.k.Data(kubeapi.Secrets, name)
		v, ok := data[key]
		return v, ok
	}
	for _, from := range c.EnvFrom {
		if from.SecretRef == nil || from.Prefix != "" {
			p.k.t.Fatalf("container %s: the test's kubelet does not know envFrom %+v", c.Name, from)
		}
		data, ok := p.k.Data(kubeapi.Secrets, from.SecretRef.Name)
		if !ok && (from.SecretRef.Optional == nil || !*from.SecretRef.Optional) {
			p.k.t.Fatalf("container %s: no Secret %s for its variables", c.Name, from.SecretRef.Name)
		}
		maps.Copy(vars, data)
	}
	for _, e := range c.Env {
		switch from := e.ValueFrom; {
		case from == nil:
			vars[e.Name] = expand(e.Value, vars)
		case from.FieldRef != nil:
			vars[e.Name] = p.field(from.FieldRef.FieldPath)
		case from.SecretKeyRef != nil:
			if v, ok := secret(from.SecretKeyRef.Name, from.SecretKeyRef.Key); ok {
				vars[e.Name] = v
			} else if from.SecretKeyRef.Optional == nil || !*from.SecretKeyRef.Optional {
				p.k.t.Fatalf("container %s: no key %s in Secret %s", c.Name, from.SecretKeyRef.Key, from.SecretKeyRef.Name)
			}
		default:
			p.k.t.Fatalf("container %s: the test's kubelet does not know variable %+v", c.Name, e)
		}
	}
	r := runnable{spec: c, command: c.Command}
	image := imageOf(c)
	if len(r.command) == 0 {
		// An image's entry point is the binary it is named after.
		r.command = []string{path.Join(binDir, image)}
	}
	for _, file := range p.k.contents(c) {
		target := path.Join(binDir, filepath.Base(file))
		r.mounts = append(r.mounts, proc.Mount{Source: file, Target: target, ReadOnly: true})
		if target == r.command[0] {
			r.program = file
		}
	}
	if p.k.authorities != "" {
		r.mounts = append(r.mounts, proc.Mount{Source: p.k.authorities, Target: authoritiesFile, ReadOnly: true})
	}
	r.command = slices.Concat(r.command, c.Args)
	for i, a := range r.command {
		r.command[i] = expand(a, vars)
	}
	for _, name := range keys(vars) {
		r.env = append(r.env, name+"="+vars[name])
	}
	for _, m := range c.VolumeMounts {
		dir, ok := dirs[m.Name]
		if !ok || m.SubPath != "" {
			p.k.t.Fatalf("container %s: the test's kubelet cannot mount %+v", c.Name, m)
		}
		r.mounts = append(r.mounts, proc.Mount{Source: dir, Target: m.MountPath, ReadOnly: m.ReadOnly})
	}
	return r
}

// field returns a field of the pod that a variable refers to.
func (p *podRun) field(name string) string {
	p.k.t.Helper()
	switch name {
	case "metadata.name":
		return p.name
	case "metadata.namespace":
		return p.k.at.namespace
	case "metadata.uid":
		return string(p.pod.UID)
	case "status.podIPs":
		return p.addr.String()
	}
	label, ok := strings.CutPrefix(name, "metadata.labels['")
	if !ok {
		p.k.t.Fatalf("pod %s: the test's kubelet does not know field %s", p.name, name)
	}
	return p.labels[strings.TrimSuffix(label, "']")]
}

// expand replaces $(NAME) in s by the variable as Kubernetes does: a name
// that is not set stays, and $$ is one $.
func expand(s string, vars map[string]string) string {
	return regexp.MustCompile(`\$\$|\$\([^()]*\)`).ReplaceAllStringFunc(s, func(m string) string {
		if m == "$$" {
			return "$"
		}
		if v, ok := vars[m[2:len(m)-1]]; ok {
			return v
		}
		return m
	})
}

// publish writes the pod's state to the API.
func (p *podRun) publish() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.k.SetPod(kubeapi.Pod{
		Name: p.name, UID: string(p.pod.UID), IP: p.addr.String(), Labels: p.labels, Ready: p.ready, Deleting: p.stopping, Init: slices.Clone(p.states),
	})
}

// run runs the pod to its end.
func (p *podRun) run(ctx context.Context) {
	defer close(p.done)
	if !p.mount(ctx) {
		return
	}
	for i, c := range p.init {
		for {
			p.set(func() { p.states[i].Running, p.states[i].Ended = true, nil })
			code, message := p.exec(ctx, c, p.states[i].Restarts)
			if ctx.Err() != nil {
				return
			}
			end := &kubeapi.Ended{Code: code, Message: message, At: time.Now()}
			p.set(func() { p.states[i].Running, p.states[i].Ended = false, end })
			if code == 0 {
				break
			}
			if !p.again(ctx) {
				return
			}
			p.set(func() { p.states[i].Last, p.states[i].Restarts = end, p.states[i].Restarts+1 })
		}
	}
	for restarts := 0; ; restarts++ {
		code, message := p.exec(ctx, p.main, restarts)
		p.set(func() { p.ready, p.code, p.message = false, code, message })
		p.mu.Lock()
		stopping := p.stopping
		p.mu.Unlock()
		if stopping || ctx.Err() != nil {
			return
		}
		switch p.spec.RestartPolicy {
		case corev1.RestartPolicyNever:
			return
		case corev1.RestartPolicyOnFailure:
			if code == 0 {
				return
			}
		default:
			// Nothing in the test ends a server but its pod's deletion, unless the
			// test says so.
			if !p.fails() {
				p.k.t.Errorf("pod %s: %s ended with %d: %s", p.name, p.main.spec.Name, code, message)
				return
			}
		}
		if !p.again(ctx) {
			return
		}
	}
}

// mayFail has the pod's server start again when it ends by itself from now on, as
// the pod's restart policy has it.
func (p *podRun) mayFail() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.failing = true
}

// fails reports whether the pod's server may end by itself.
func (p *podRun) fails() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.failing
}

// said reports whether a container of the pod wrote text to its log.
func (p *podRun) said(text string) bool {
	p.k.t.Helper()
	return strings.Contains(p.log("*"), text)
}

// log returns what the pod's containers of a name wrote to their logs, each run of
// them, to standard output and standard error.
func (p *podRun) log(container string) string {
	p.k.t.Helper()
	logs, err := filepath.Glob(filepath.Join(p.k.dir, "logs", fmt.Sprintf("%s.%d.%s.*", p.name, p.n, container)))
	if err != nil {
		p.k.t.Fatal(err)
	}
	var out strings.Builder
	for _, name := range logs {
		b, err := os.ReadFile(name) //nolint:gosec // G304: a log of the test's processes.
		if err != nil {
			p.k.t.Error(err)
		}
		out.Write(b)
	}
	return out.String()
}

// set changes the pod's state and publishes it.
func (p *podRun) set(f func()) {
	p.mu.Lock()
	f()
	p.mu.Unlock()
	p.publish()
}

// again waits the back-off before a container starts again, and reports
// whether the pod still runs.
func (p *podRun) again(ctx context.Context) bool {
	timer := time.NewTimer(200 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// exec runs one container to its end and returns its exit code and its
// termination message.
func (p *podRun) exec(ctx context.Context, c runnable, attempt int) (int, string) {
	name := fmt.Sprintf("%s.%d.%s.%d", p.name, p.n, c.spec.Name, attempt)
	k := p.k
	message := filepath.Join(p.dir, name+".message")
	resolv := filepath.Join(p.dir, "resolv.conf")
	for file, body := range map[string]string{
		message: "",
		resolv:  k.resolver(),
	} {
		if err := os.WriteFile(file, []byte(body), 0o600); err != nil {
			k.t.Error(err)
		}
	}
	k.own(message, 0o666)
	k.own(resolv, 0o644)
	box := &proc.Container{Root: k.mkdir(filepath.Join(p.dir, name), 0o755), NetNS: p.net, Mounts: slices.Concat([]proc.Mount{
		{Source: "/proc", Target: "/proc", ReadOnly: true},
		{Source: resolv, Target: "/etc/resolv.conf", ReadOnly: true},
		{Source: message, Target: "/dev/termination-log"},
	}, c.mounts)}
	if k.user {
		box.UID, box.GID = podUser, podUser
	}
	logs := k.mkdir(filepath.Join(k.dir, "logs"), 0o750)
	spec := proc.Spec{Name: name, Path: c.command[0], Args: c.command[1:], Env: c.env, LogDir: logs, Container: box}
	if k.commanded[c.program] {
		commands, err := k.keepTime(ctx)
		if err != nil {
			k.t.Error(err)
			return -1, ""
		}
		defer func() { _ = commands.Close() }()
		spec.ExtraFiles = []*os.File{commands}
	}
	pr, err := proc.Start(ctx, spec)
	if err != nil {
		if ctx.Err() == nil {
			k.t.Error(err)
		}
		return -1, ""
	}
	p.mu.Lock()
	p.current = pr
	p.mu.Unlock()
	if c.spec.ReadinessProbe != nil {
		p.probe(ctx, pr, c.spec)
	}
	// The process ends when ctx does.
	code, err := pr.Wait(context.WithoutCancel(ctx))
	if err != nil {
		k.t.Error(err)
	}
	b, err := os.ReadFile(message) //nolint:gosec // G304: the container's own file.
	if err != nil {
		k.t.Error(err)
	}
	if len(b) == 0 && code != 0 && c.spec.TerminationMessagePolicy == corev1.TerminationMessageFallbackToLogsOnError {
		out, errs := pr.Output()
		b = slices.Concat(out, errs)
		b = b[max(0, len(b)-2<<10):]
	}
	return code, string(b)
}

// keepTime returns the file on which a server takes the commands for its clock
// (internal/clock.CommandFD), and has that clock go with the one of this machine until
// the server or ctx ends.
func (k *kubelet) keepTime(ctx context.Context) (*os.File, error) {
	ends, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	ours, theirs := os.NewFile(uintptr(ends[0]), "clock"), os.NewFile(uintptr(ends[1]), "clock commands")
	conn, err := net.FileConn(ours)
	_ = ours.Close()
	if err != nil {
		_ = theirs.Close()
		return nil, err
	}
	k.busy.Go(func() {
		defer context.AfterFunc(ctx, func() { _ = conn.Close() })()
		defer func() { _ = conn.Close() }()
		tick := time.NewTicker(10 * time.Millisecond)
		defer tick.Stop()
		answers, last := bufio.NewReader(conn), time.Now()
		for command := clock.CommandStart + " " + last.UTC().Format(time.RFC3339Nano); ; {
			if _, err := fmt.Fprintln(conn, command); err != nil {
				return
			}
			answer, err := answers.ReadString('\n')
			if err != nil {
				return
			}
			if strings.HasPrefix(answer, clock.AnswerError) {
				k.t.Errorf("%s: %s", command, answer)
				return
			}
			<-tick.C
			now := time.Now()
			command, last = clock.CommandAdvance+" "+now.Sub(last).String(), now
		}
	})
	return theirs, nil
}

// resolver is the resolv.conf of a container.
func (k *kubelet) resolver() string {
	return "search " + k.at.namespace + ".svc.cluster.local svc.cluster.local cluster.local\nnameserver " + k.at.pods.Addr().String() + "\noptions ndots:5\n"
}

// probe runs the container's readiness probe until the process ends, faster
// than its period so the test does not wait for it.
func (p *podRun) probe(ctx context.Context, pr *proc.Process, c corev1.Container) {
	get := c.ReadinessProbe.HTTPGet
	port := slices.IndexFunc(c.Ports, func(port corev1.ContainerPort) bool { return port.Name == get.Port.StrVal })
	url := fmt.Sprintf("%s://%s:%d%s", strings.ToLower(string(get.Scheme)), p.addr, c.Ports[port].ContainerPort, get.Path)
	client := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{
		DisableKeepAlives: true,
		TLSClientConfig:   &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // G402: the kubelet verifies no certificate of a probe.
	}}
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-pr.Done():
			return
		case <-tick.C:
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			p.k.t.Error(err)
			return
		}
		resp, err := client.Do(req)
		if err == nil {
			_ = resp.Body.Close()
		}
		ready := err == nil && resp.StatusCode == http.StatusOK
		p.mu.Lock()
		same := p.ready == ready
		p.mu.Unlock()
		if !same {
			p.set(func() { p.ready = ready })
		}
	}
}

// kill ends the pod at once, as the loss of its Kubernetes node does, and
// deletes it.
func (p *podRun) kill() {
	p.set(func() { p.stopping = true })
	p.remove()
}

// stop deletes the pod: it ends its container with SIGTERM and gives it the
// grace period the spec allows.
func (p *podRun) stop() {
	p.k.t.Helper()
	p.set(func() { p.stopping = true })
	p.mu.Lock()
	current := p.current
	p.mu.Unlock()
	if current == nil {
		p.k.t.Fatalf("pod %s runs no container to stop", p.name)
	}
	if err := current.Signal(syscall.SIGTERM); err != nil {
		p.k.t.Error(err)
	}
	ctx, cancel := context.WithTimeout(p.k.t.Context(), time.Duration(*p.spec.TerminationGracePeriodSeconds)*time.Second)
	defer cancel()
	if code, err := current.Wait(ctx); err != nil || code != 0 {
		p.k.t.Errorf("pod %s: %s ended with %d, %v after SIGTERM, want 0 within its grace period", p.name, p.main.spec.Name, code, err)
	}
	p.remove()
}

// remove ends what still runs of the pod and deletes it from the API.
func (p *podRun) remove() {
	p.cancel()
	<-p.done
	_ = p.net.Close()
	p.k.mu.Lock()
	if p.k.pods[p.name] == p {
		delete(p.k.pods, p.name)
		p.k.Delete(kubeapi.Pods, p.name)
	}
	p.k.mu.Unlock()
}

// wait waits for the end of a Job's pod, deletes it and returns its exit
// code and termination message.
func (p *podRun) wait() (int, string) {
	p.k.t.Helper()
	timer := time.NewTimer(limit)
	defer timer.Stop()
	select {
	case <-p.done:
	case <-timer.C:
		p.k.t.Fatalf("pod %s still runs after %s", p.name, limit)
	}
	p.remove()
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.code, p.message
}

// serves reports whether Services lead to the pod: it is ready, and stays.
func (p *podRun) serves() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.ready && !p.stopping
}

// started reports whether a container of the pod runs or has run.
func (p *podRun) started() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.current != nil
}

// state returns the states of the pod's init containers and whether it is
// ready.
func (p *podRun) state() ([]kubeapi.Container, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.states), p.ready
}

// mount writes the pod's Secrets and ConfigMaps, waiting for those it cannot
// start without.
func (p *podRun) mount(ctx context.Context) bool {
	for {
		changed := p.k.Changed()
		missing := false
		for _, v := range p.files {
			missing = !p.k.project(v) || missing
		}
		if !missing {
			return true
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return false
		}
	}
}

// refresh writes the Secrets and ConfigMaps of every pod again as they
// change, until ctx ends.
func (k *kubelet) refresh(ctx context.Context) {
	for {
		changed := k.Changed()
		k.mu.Lock()
		pods := slices.Collect(maps.Values(k.pods))
		k.mu.Unlock()
		for _, p := range pods {
			for _, v := range p.files {
				k.project(v)
			}
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return
		}
	}
}

// content returns the files of a volume by their names, and false while it lacks
// an object or a key that the pod does not start without.
func (k *kubelet) content(v mounted) (map[string]string, bool) {
	out := map[string]string{}
	for _, s := range v.sources {
		data, found := s.files, true
		if s.resource != "" {
			data, found = k.Data(s.resource, s.name)
		}
		if !found && !s.optional {
			return nil, false
		}
		if s.items == nil {
			maps.Copy(out, data)
		}
		for _, i := range s.items {
			value, ok := data[i.Key]
			if ok {
				out[i.Path] = value
			} else if !s.optional {
				return nil, false
			}
		}
	}
	return out, true
}

// project writes the files of a volume as the kubelet does, and reports whether
// it has all of them: those of one version lie in a directory of their own, which
// the link ..data names and a link per file goes through, so a reader never sees
// half of a change.
func (k *kubelet) project(v mounted) bool {
	data, ok := k.content(v)
	if !ok {
		return false
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	link := filepath.Join(v.dir, "..data")
	old, _ := os.Readlink(link)
	held := map[string]string{}
	entries, _ := os.ReadDir(link)
	for _, e := range entries {
		b, _ := os.ReadFile(filepath.Join(link, e.Name())) //nolint:gosec // G304: a file of the volume.
		held[e.Name()] = string(b)
	}
	if old != "" && maps.Equal(held, data) {
		return true
	}
	next, err := os.MkdirTemp(v.dir, "..version-")
	if err != nil {
		k.t.Error(err)
		return true
	}
	k.own(next, 0o755)
	for key, body := range data {
		name := filepath.Join(next, key)
		if err := os.WriteFile(name, []byte(body), 0o600); err != nil {
			k.t.Error(err)
		}
		k.own(name, v.mode|0o440)
		if err := os.Symlink(filepath.Join("..data", key), filepath.Join(v.dir, key)); err != nil && !errors.Is(err, os.ErrExist) {
			k.t.Error(err)
		}
	}
	if err := os.Symlink(filepath.Base(next), link+"_tmp"); err != nil {
		k.t.Error(err)
	}
	if err := os.Rename(link+"_tmp", link); err != nil {
		k.t.Error(err)
	}
	for key := range held {
		if _, ok := data[key]; !ok {
			_ = os.Remove(filepath.Join(v.dir, key))
		}
	}
	if old != "" {
		_ = os.RemoveAll(filepath.Join(v.dir, old))
	}
	return true
}

// addresses returns the addresses the cluster's DNS holds for a name, and
// whether the name exists: a headless Service that publishes addresses that
// are not ready has one per pod, and so has each pod's name in it. For the one
// address of any other Service, which leads to the pods it selects that are
// ready, it returns theirs: the chart's Services have the ports of their pods.
// It knows the names of hosts outside of the cluster too.
func (k *kubelet) addresses(name string) ([]netip.Addr, bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if addr, ok := k.outside[name]; ok {
		return []netip.Addr{addr}, true
	}
	var out []netip.Addr
	for _, p := range k.pods {
		service := p.domain + "." + k.at.namespace + ".svc.cluster.local"
		if p.domain != "" && (name == service || name == p.name+"."+service) {
			out = append(out, p.addr)
		}
	}
	for _, s := range k.services {
		if s.Spec.ClusterIP == corev1.ClusterIPNone || name != s.Name+"."+s.Namespace+".svc.cluster.local" {
			continue
		}
		for _, p := range k.pods {
			if p.serves() && matches(s.Spec.Selector, p.labels) {
				out = append(out, p.addr)
			}
		}
		slices.SortFunc(out, netip.Addr.Compare)
		return out, true
	}
	return out, len(out) > 0
}

// reach connects the API server to a port of a Service, each time to the next
// of the pods behind it.
func (k *kubelet) reach(ctx context.Context, namespace, name string, port int) (net.Conn, error) {
	addrs, _ := k.addresses(name + "." + namespace + ".svc.cluster.local")
	if len(addrs) == 0 {
		return nil, fmt.Errorf("no endpoints available for service %q", name)
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	k.reached++
	return (&net.Dialer{}).DialContext(ctx, "tcp", netip.AddrPortFrom(addrs[k.reached%len(addrs)], uint16(port)).String()) //nolint:gosec // G115: a port of a Service.
}

// The parts of a DNS message (RFC 1035) that answer handles.
const (
	dnsHeader   = 12
	dnsTypeA    = 1
	dnsNotFound = 3
	// dnsReply is an authoritative answer to a query that wants recursion.
	dnsReply = 0x8580
)

// question returns the name a query asks for and the end of its one
// question, 0 for a message that holds none.
func question(query []byte) (name string, end int) {
	var labels []string
	for at := dnsHeader; at < len(query); at += 1 + int(query[at]) {
		size := int(query[at])
		if size == 0 {
			// A type and a class follow.
			if at+5 > len(query) {
				return "", 0
			}
			return strings.ToLower(strings.Join(labels, ".")), at + 5
		}
		if at+1+size > len(query) {
			return "", 0
		}
		labels = append(labels, string(query[at+1:at+1+size]))
	}
	return "", 0
}

// answer answers the queries that reach the cluster's DNS until its socket
// closes.
func (k *kubelet) answer(conn net.PacketConn) {
	buf := make([]byte, 1500)
	for {
		n, from, err := conn.ReadFrom(buf)
		if err != nil {
			return
		}
		name, end := question(buf[:n])
		if end == 0 {
			continue
		}
		addrs, ok := k.addresses(name)
		flags := uint16(dnsReply)
		if !ok {
			flags |= dnsNotFound
		}
		if binary.BigEndian.Uint16(buf[end-4:]) != dnsTypeA {
			addrs = nil
		}
		msg := append([]byte{}, buf[:2]...)
		for _, v := range []uint16{flags, 1, uint16(len(addrs)), 0, 0} { //nolint:gosec // G115: a few pods.
			msg = binary.BigEndian.AppendUint16(msg, v)
		}
		msg = append(msg, buf[dnsHeader:end]...)
		for _, a := range addrs {
			// The question's name, type A, class IN, 5 s to live, 4 bytes.
			msg = append(msg, 0xc0, dnsHeader, 0, dnsTypeA, 0, 1, 0, 0, 0, 5, 0, 4)
			msg = append(msg, a.AsSlice()...)
		}
		_, _ = conn.WriteTo(msg, from)
	}
}
