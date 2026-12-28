// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration && linux

package chart

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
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
	rbacv1 "k8s.io/api/rbac/v1"

	"github.com/ravindu-rev/ruralz/internal/testkit/kubeapi"
	"github.com/ravindu-rev/ruralz/internal/testkit/proc"
)

// The network of the test's cluster: the API server and the cluster's DNS
// listen at the bridge's address, and each pod gets the next one from
// firstPod on.
const (
	bridge     = "rzk0"
	bridgeAddr = "10.96.0.1"
	bridgeBits = 16
	firstPod   = "10.96.1.1"
)

// binDir is where both images hold their binaries.
const binDir = "/usr/local/bin"

// accountDir is where a pod finds its service account's token.
const accountDir = "/var/run/secrets/kubernetes.io/serviceaccount"

// kubelet stands in for what runs the chart's pods: the controllers that
// create them, the scheduler, the kubelet and the container runtime of a
// Kubernetes node, the cluster's Services and its DNS. It runs the rendered
// pod templates
// as they are: each pod in a network namespace of its own, each container as
// the image's binary in an empty, read-only root directory with the volumes,
// arguments and variables its spec gives it, init containers first and one
// by one, again when they fail. Secrets and ConfigMaps come from the API and
// are mounted when they appear, with the modes and owners the kubelet gives
// them; the pods' states go back to it. A field of a template it does not
// know fails the test.
type kubelet struct {
	cluster

	t   *testing.T
	dir string
	// images are the files of binDir in each image, by the image's name.
	images map[string][]string
	// user runs the containers as the pods' user; it is false in a user
	// namespace, which maps only the test's own.
	user     bool
	accounts map[string]kubeapi.Account

	mu       sync.Mutex
	pods     map[string]*podRun
	services []*corev1.Service
	created  int
	next     netip.Addr
	// reached counts the connections of the API server to Services.
	reached int
}

// newKubelet starts a cluster without pods, in the network namespace of a
// test that inNetwork runs.
func newKubelet(t *testing.T, images map[string][]string) *kubelet {
	t.Helper()
	prefix := netip.PrefixFrom(netip.MustParseAddr(bridgeAddr), bridgeBits)
	if err := proc.AddBridge(bridge, prefix); err != nil {
		if errors.Is(err, syscall.EOPNOTSUPP) {
			t.Skipf("the kernel has no bridge driver for the pods' network: %v", err)
		}
		t.Fatal(err)
	}
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", net.JoinHostPort(bridgeAddr, "0"))
	if err != nil {
		t.Fatal(err)
	}
	k := &kubelet{
		t: t, dir: t.TempDir(), images: images,
		user: os.Getenv(proc.EnvNetNSUser) != "1", accounts: map[string]kubeapi.Account{}, pods: map[string]*podRun{},
		next: netip.MustParseAddr(firstPod),
	}
	k.cluster = newClusterOf(t, kubeapi.Options{Listener: ln, Services: k.reach})
	dns, err := (&net.ListenConfig{}).ListenPacket(t.Context(), "udp", net.JoinHostPort(bridgeAddr, "53"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Go(func() { k.answer(dns) })
	wg.Go(func() { k.refresh(ctx) })
	t.Cleanup(func() {
		k.mu.Lock()
		pods := slices.Collect(maps.Values(k.pods))
		k.mu.Unlock()
		for _, p := range pods {
			p.kill()
		}
		cancel()
		_ = dns.Close()
		wg.Wait()
		if t.Failed() {
			k.dump()
		}
	})
	return k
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
	} else if err := os.Chown(name, 0, podUser); err != nil {
		k.t.Error(err)
	}
	if err := os.Chmod(name, mode); err != nil {
		k.t.Error(err)
	}
}

// mkdir creates a directory of the cluster's with the mode.
func (k *kubelet) mkdir(name string, mode os.FileMode) string {
	k.t.Helper()
	if err := os.MkdirAll(name, 0o750); err != nil {
		k.t.Error(err)
	}
	k.own(name, mode)
	return name
}

// install creates in the API what Helm creates there and the pods' programs
// reach: the Secrets, ConfigMaps and Services of m, and its service accounts
// with what the Roles and ClusterRoles bound to them grant.
func (k *kubelet) install(m manifest) {
	k.t.Helper()
	k.mu.Lock()
	k.services = all[*corev1.Service](m)
	k.mu.Unlock()
	for _, o := range all[*corev1.Secret](m) {
		data := map[string]string{}
		for key, v := range o.Data {
			data[key] = string(v)
		}
		k.SetData(kubeapi.Secrets, o.Name, data)
	}
	for _, o := range all[*corev1.ConfigMap](m) {
		k.SetData(kubeapi.ConfigMaps, o.Name, o.Data)
	}
	for _, account := range all[*corev1.ServiceAccount](m) {
		var granted []rbacv1.PolicyRule
		bound := func(subjects []rbacv1.Subject) bool {
			return slices.ContainsFunc(subjects, func(s rbacv1.Subject) bool { return s.Name == account.Name && s.Namespace == namespace })
		}
		for _, b := range all[*rbacv1.RoleBinding](m) {
			if bound(b.Subjects) {
				granted = append(granted, get[*rbacv1.Role](k.t, m, b.RoleRef.Name).Rules...)
			}
		}
		for _, b := range all[*rbacv1.ClusterRoleBinding](m) {
			if bound(b.Subjects) {
				granted = append(granted, get[*rbacv1.ClusterRole](k.t, m, b.RoleRef.Name).Rules...)
			}
		}
		var rules []kubeapi.Rule
		for _, r := range granted {
			for _, resource := range r.Resources {
				rules = append(rules, kubeapi.Rule{Resource: resource, Verbs: r.Verbs, Names: r.ResourceNames})
			}
		}
		k.accounts[account.Name] = k.Account(account.Name, rules...)
	}
}

// podRun is one pod.
type podRun struct {
	k      *kubelet
	name   string
	uid    string
	addr   netip.Addr
	domain string // the headless Service that names it, "" for none
	labels map[string]string
	spec   corev1.PodSpec
	dir    string
	net    *proc.NetNS
	files  []keyedVolume
	init   []runnable
	main   runnable
	cancel context.CancelFunc
	done   chan struct{}

	mu       sync.Mutex
	states   []kubeapi.Container
	current  *proc.Process
	ready    bool
	stopping bool
	code     int
	message  string
}

// runnable is a container with its command, variables and mounts resolved.
type runnable struct {
	spec    corev1.Container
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
		if _, err := os.Stat(dir); err != nil {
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

// start creates a pod and runs it until it ends or the test stops it.
func (k *kubelet) start(name, domain string, template corev1.PodTemplateSpec, claims map[string]string) *podRun {
	k.t.Helper()
	k.mu.Lock()
	k.created++
	n, addr := k.created, k.next
	k.next = addr.Next()
	k.mu.Unlock()
	uid := fmt.Sprintf("00000000-0000-4000-8000-%012d", n)
	p := &podRun{
		k: k, name: name, uid: uid, domain: domain, labels: template.Labels, spec: template.Spec,
		addr: addr, dir: k.mkdir(filepath.Join(k.dir, "pods", uid), 0o755), done: make(chan struct{}),
	}
	if len(p.spec.Containers) != 1 {
		k.t.Fatalf("pod %s has %d containers, want one", name, len(p.spec.Containers))
	}
	var err error
	if p.net, err = proc.NewNetNS(bridge, "rzk"+strconv.Itoa(n), netip.PrefixFrom(p.addr, bridgeBits)); err != nil {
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

// keyedVolume is a volume that holds the keys of a Secret or a ConfigMap.
type keyedVolume struct {
	dir            string
	resource, name string
	optional       bool
	mode           os.FileMode
}

// volumes creates the pod's volumes and returns their directories by name.
func (p *podRun) volumes(claims map[string]string) map[string]string {
	p.k.t.Helper()
	dirs := maps.Clone(claims)
	if dirs == nil {
		dirs = map[string]string{}
	}
	keyed := func(name, resource, object string, optional *bool, mode *int32) {
		v := keyedVolume{dir: p.k.mkdir(filepath.Join(p.dir, "volume-"+name), os.ModeSetgid|0o775), resource: resource, name: object, mode: 0o644}
		v.optional = optional != nil && *optional
		if mode != nil {
			v.mode = os.FileMode(*mode) //nolint:gosec // G115: a file mode.
		}
		p.files = append(p.files, v)
		dirs[name] = v.dir
	}
	for _, v := range p.spec.Volumes {
		switch {
		case v.EmptyDir != nil:
			dirs[v.Name] = p.k.mkdir(filepath.Join(p.dir, "volume-"+v.Name), os.ModeSetgid|0o777)
		case v.Secret != nil && v.Secret.Items == nil:
			keyed(v.Name, kubeapi.Secrets, v.Secret.SecretName, v.Secret.Optional, v.Secret.DefaultMode)
		case v.ConfigMap != nil && v.ConfigMap.Items == nil:
			keyed(v.Name, kubeapi.ConfigMaps, v.ConfigMap.Name, v.ConfigMap.Optional, v.ConfigMap.DefaultMode)
		default:
			p.k.t.Fatalf("pod %s: the test's kubelet does not know volume %+v", p.name, v)
		}
	}
	if auto := p.spec.AutomountServiceAccountToken; auto == nil || *auto {
		dir := filepath.Join(p.dir, "account")
		if err := p.k.accounts[p.spec.ServiceAccountName].WriteFiles(dir); err != nil {
			p.k.t.Fatal(err)
		}
		p.k.own(dir, 0o755)
		for _, name := range []string{"token", "ca.crt", "namespace"} {
			p.k.own(filepath.Join(dir, name), 0o640)
		}
		dirs[accountDir] = dir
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
	for _, file := range p.k.images[image] {
		r.mounts = append(r.mounts, proc.Mount{Source: file, Target: path.Join(binDir, filepath.Base(file)), ReadOnly: true})
	}
	r.command = slices.Concat(r.command, c.Args)
	for i, a := range r.command {
		r.command[i] = expand(a, vars)
	}
	for _, name := range keys(vars) {
		r.env = append(r.env, name+"="+vars[name])
	}
	if dir, ok := dirs[accountDir]; ok {
		r.mounts = append(r.mounts, proc.Mount{Source: dir, Target: accountDir, ReadOnly: true})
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
		return namespace
	case "metadata.uid":
		return p.uid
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
		Name: p.name, UID: p.uid, IP: p.addr.String(), Labels: p.labels, Ready: p.ready, Deleting: p.stopping, Init: slices.Clone(p.states),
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
			// Nothing in the test ends a server but its pod's deletion.
			p.k.t.Errorf("pod %s: %s ended with %d: %s", p.name, p.main.spec.Name, code, message)
			return
		}
		if !p.again(ctx) {
			return
		}
	}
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
	name := fmt.Sprintf("%s.%s.%s.%d", p.name, p.uid[len(p.uid)-2:], c.spec.Name, attempt)
	k := p.k
	message := filepath.Join(p.dir, name+".message")
	resolv := filepath.Join(p.dir, "resolv.conf")
	for file, body := range map[string]string{
		message: "",
		resolv:  "search " + namespace + ".svc.cluster.local svc.cluster.local cluster.local\nnameserver " + bridgeAddr + "\noptions ndots:5\n",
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
	pr, err := proc.Start(ctx, proc.Spec{Name: name, Path: c.command[0], Args: c.command[1:], Env: c.env, LogDir: logs, Container: box})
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
			missing = !p.k.project(v) && !v.optional || missing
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

// project writes the keys of a volume's object as the kubelet does, and
// reports whether the object exists: the files of one version lie in a
// directory of their own, which the link ..data names and a link per key
// goes through, so a reader never sees half of a change.
func (k *kubelet) project(v keyedVolume) bool {
	data, ok := k.Data(v.resource, v.name)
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
func (k *kubelet) addresses(name string) ([]netip.Addr, bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	var out []netip.Addr
	for _, p := range k.pods {
		service := p.domain + "." + namespace + ".svc.cluster.local"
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
