// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package kubeapi is an in-memory Kubernetes API server for tests of the
// Helm chart's helper (docs/operations/01-deployment-topologies.md "T4") and
// of CRD sources (docs/architecture/04-control-plane-and-gitops.md "CRD
// sources"): the pods, Secrets and ConfigMaps of one namespace and the
// custom objects of every namespace over TLS, as a client in a pod reaches
// them. It keeps the API's own rules that such a client depends on: a
// service account token names the caller, whose granted rules admit or
// forbid each request; a list selects by label and pages by limit and
// continue; a create refuses a name that exists, an update a stale
// resourceVersion or a changed Secret type; and every failure is a Status
// object with its reason. It answers the version and discovery requests
// kubectl and Helm make before any other, so Helm's lookup reads it, and
// tells there of each custom kind which version its objects are stored in.
//
// Custom objects are listed, watched from a list's resourceVersion on, and
// their conditions written by server-side apply; Apply and Remove change
// them as kubectl does, with the generation, the managed fields and the
// times the server sets. It checks none against its
// CustomResourceDefinition.
//
// Define changes the CustomResourceDefinitions themselves as kubectl does,
// and a client reads one and patches it. The server then serves the versions
// they name and stores each object that is written in the one marked for
// storage; one that was written before stays as it is stored. In any other
// version it serves an object as spec.conversion says: with another
// apiVersion, or as the webhook of a Service answers, which it calls and
// holds to the contract as an API server does, one object at a time
// (Conversions). A change of a definition ends the watches of its objects, and
// the next ones start from a list made since; a watch in a version opens once
// every object of the kind was read in that version. The server keeps the
// rules of the API that whoever changes spec.conversion depends on: which
// conversion is valid, who owns a field, and what each of kubectl's ways to
// apply a file leaves of another's fields.
//
// It is plain JSON over net/http and links no Kubernetes module, which
// stay in internal/kube.
package kubeapi

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
)

// Resources the server holds.
const (
	Pods       = "pods"
	Secrets    = "secrets"
	ConfigMaps = "configmaps"
)

// Discovery is the resource of a request that asks what the server serves,
// which every account may send. Its verb is get and its name the path.
const Discovery = "discovery"

// maxBody bounds a request body, as the API server's own limit does.
const maxBody = 3 << 20

// Content types of a patch: a server-side apply and a JSON merge patch.
const (
	applyPatch = "application/apply-patch+yaml"
	mergePatch = "application/merge-patch+json"
)

// errCut ends a request whose client went before its body was whole.
var errCut = errors.New("kubeapi: the request body was cut off")

// Options configure a Server.
type Options struct {
	// Namespace is the one namespace the server holds; "ruralz" when empty.
	Namespace string
	// Listener serves the API; nil listens on 127.0.0.1.
	Listener net.Listener
	// Kinds are the custom objects the server serves.
	Kinds []Kind
	// Now is the server's clock, by which it dates custom objects and
	// verifies the certificate of a webhook; nil is time.Now.
	Now func() time.Time
	// Services connects to a port of a Service, for the webhooks that
	// definitions name; nil reaches none.
	Services func(ctx context.Context, namespace, name string, port int) (net.Conn, error)
	// StorageVersionHash returns what discovery says of the version that the
	// objects of a kind are stored in, "" for nothing, which the API allows. It
	// does not say what the text is made of: nil makes it as the API servers of
	// today do.
	StorageVersionHash func(group, version, kind string) string
}

// Rule grants verbs on a resource, on every object or on the named ones;
// "*" matches every resource or verb, and "*/status" the status of every
// resource.
type Rule struct {
	Resource string
	Verbs    []string
	Names    []string
}

// All is the rule that grants everything.
func All() Rule { return Rule{Resource: "*", Verbs: []string{"*"}} }

// Request is one request the server answered.
type Request struct {
	// Account is the service account that sent it, "" for an unknown token.
	Account string
	// Verb is the API verb: get, list, create, update, watch or patch.
	Verb string
	// Resource and Name are what it names; Name is empty for a list and a
	// watch. The status of a custom object is a resource of its own, such
	// as routes/status.
	Resource string
	Name     string
	// Version is that of a custom object, "" for any other resource.
	Version string
	// Namespace is that of a custom object, "" for a cluster-scoped one and
	// for a resource of the server's own namespace.
	Namespace string
	// Status is the HTTP status answered, 0 for a request that its client
	// ended before the body was whole, which nothing answers.
	Status int
	// UserAgent is the client's User-Agent.
	UserAgent string
}

// Account is a service account and its token.
type Account struct {
	Name  string
	Token string

	s *Server
}

// Server is the fake API server. It is safe for concurrent use.
type Server struct {
	ns    string
	ln    net.Listener
	http  *http.Server
	caPEM []byte
	done  chan struct{}
	now   func() time.Time
	// static are the kinds of Options, by group, version and plural.
	static   map[string]Kind
	services func(ctx context.Context, namespace, name string, port int) (net.Conn, error)
	hash     func(group, version, kind string) string

	mu sync.Mutex
	// kinds are the custom kinds by group, version and plural, replaced as a
	// whole when a definition changes. epochs count the changes of each
	// definition, by its name, and began is the version at the last one.
	// cached holds the name and the version of a kind whose objects were all
	// read in that version since.
	kinds   map[string]Kind
	epochs  map[string]int
	began   map[string]uint64
	cached  map[string]bool
	calls   []Conversion
	version uint64
	changed chan struct{}
	// objects are by resource and name, custom ones by Kind.in.
	objects map[string]map[string]map[string]any
	// changes are the latest of custom objects, and watches those open.
	changes  []change
	watches  int
	accounts map[string]string
	rules    map[string][]Rule
	faults   []*fault
	before   func(Request)
	log      []Request
}

// fault is an injected failure.
type fault struct {
	verb, resource, name string
	status, left         int
}

// New starts a server; Close stops it.
func New(o Options) (*Server, error) {
	if o.Namespace == "" {
		o.Namespace = "ruralz"
	}
	ln := o.Listener
	if ln == nil {
		var err error
		if ln, err = (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0"); err != nil {
			return nil, fmt.Errorf("kubeapi: %w", err)
		}
	}
	host, _, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		return nil, fmt.Errorf("kubeapi: %w", err)
	}
	ca, err := pki.NewCA(pki.CAOptions{CommonName: "Ruralz Test Kubernetes CA"})
	if err != nil {
		return nil, fmt.Errorf("kubeapi: %w", err)
	}
	leaf, err := ca.Server(host, "kubernetes.default.svc")
	if err != nil {
		return nil, fmt.Errorf("kubeapi: %w", err)
	}
	cert, err := tls.X509KeyPair(leaf.ChainPEM, leaf.KeyPEM)
	if err != nil {
		return nil, fmt.Errorf("kubeapi: %w", err)
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.StorageVersionHash == nil {
		o.StorageVersionHash = storageVersionHash
	}
	kinds := map[string]Kind{}
	for _, k := range o.Kinds {
		kinds[k.apiVersion()+"/"+k.Plural] = k
	}
	s := &Server{
		ns: o.Namespace, ln: ln, caPEM: ca.CertPEM, done: make(chan struct{}), now: o.Now, static: kinds, kinds: kinds,
		services: o.Services, hash: o.StorageVersionHash, epochs: map[string]int{}, began: map[string]uint64{}, cached: map[string]bool{},
		objects:  map[string]map[string]map[string]any{Pods: {}, Secrets: {}, ConfigMaps: {}},
		accounts: map[string]string{}, rules: map[string][]Rule{}, changed: make(chan struct{}),
	}
	s.http = &http.Server{
		Handler: http.HandlerFunc(s.serve), ReadHeaderTimeout: 10 * time.Second,
		TLSConfig: &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12},
	}
	go func() {
		defer close(s.done)
		_ = s.http.ServeTLS(ln, "", "")
	}()
	return s, nil
}

// Close stops the server and waits for it.
func (s *Server) Close() {
	_ = s.http.Close()
	<-s.done
}

// Changed returns a channel that is closed at the next change of an object.
// A caller that mounts objects as the kubelet does takes it before it reads
// them, so it misses none.
func (s *Server) Changed() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.changed
}

// change wakes the callers of Changed; the caller holds mu.
func (s *Server) change() {
	close(s.changed)
	s.changed = make(chan struct{})
}

// Namespace returns the server's namespace.
func (s *Server) Namespace() string { return s.ns }

// Env returns the environment variables the kubelet sets in every
// container to name the API server.
func (s *Server) Env() map[string]string {
	host, port, _ := net.SplitHostPort(s.ln.Addr().String())
	return map[string]string{"KUBERNETES_SERVICE_HOST": host, "KUBERNETES_SERVICE_PORT": port}
}

// CA returns the CA bundle of the API server, PEM.
func (s *Server) CA() []byte { return slices.Clone(s.caPEM) }

// Account returns the service account name with a new token, granted
// rules; an account may hold several tokens, and its rules are the newest
// call's.
func (s *Server) Account(name string, rules ...Rule) Account {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	a := Account{Name: name, Token: "sa." + name + "." + hex.EncodeToString(b), s: s}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.accounts[a.Token], s.rules[name] = name, slices.Clone(rules)
	return a
}

// WriteFiles writes the files the kubelet projects for the account into
// dir: token, ca.crt and namespace.
func (a Account) WriteFiles(dir string) error {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("kubeapi: %w", err)
	}
	for name, body := range map[string][]byte{"token": []byte(a.Token), "ca.crt": a.s.caPEM, "namespace": []byte(a.s.ns)} {
		if err := os.WriteFile(filepath.Join(dir, name), body, 0o600); err != nil {
			return fmt.Errorf("kubeapi: %w", err)
		}
	}
	return nil
}

// Kubeconfig writes a kubeconfig file that reaches the server as the
// account, as an operator's Helm does.
func (a Account) Kubeconfig(path string) error {
	b, err := json.Marshal(map[string]any{
		"apiVersion": "v1", "kind": "Config", "current-context": "test",
		"clusters": []any{map[string]any{"name": "test", "cluster": map[string]any{
			"server": "https://" + a.s.ln.Addr().String(), "certificate-authority-data": base64.StdEncoding.EncodeToString(a.s.caPEM),
		}}},
		"users":    []any{map[string]any{"name": a.Name, "user": map[string]any{"token": a.Token}}},
		"contexts": []any{map[string]any{"name": "test", "context": map[string]any{"cluster": "test", "user": a.Name, "namespace": a.s.ns}}},
	})
	if err != nil {
		return fmt.Errorf("kubeapi: %w", err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		return fmt.Errorf("kubeapi: %w", err)
	}
	return nil
}

// Fail answers the next times requests of verb on resource, and on name
// unless it is empty, with status.
func (s *Server) Fail(times int, verb, resource, name string, status int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.faults = append(s.faults, &fault{verb: verb, resource: resource, name: name, status: status, left: times})
}

// Before runs fn before each admitted request takes effect, outside the
// server's lock, so fn can change an object between a client's read and
// its write. fn runs on the request's goroutine; nil removes it.
func (s *Server) Before(fn func(Request)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.before = fn
}

// Requests returns the requests answered so far.
func (s *Server) Requests() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.log)
}

// Pod is a pod as tests set it: the metadata and status the chart's Jobs
// read.
type Pod struct {
	Name   string
	UID    string
	IP     string
	Labels map[string]string
	// Ready sets the Ready condition, Deleting a deletion timestamp.
	Ready, Deleting bool
	// Init are its init containers' states.
	Init []Container
}

// Container is the state of one init container: ended when Ended is set,
// running when Running, else waiting. Last is the run before.
type Container struct {
	Name     string
	Restarts int
	Running  bool
	Ended    *Ended
	Last     *Ended
}

// Ended is an ended run of a container; At is when it ended, 1 December
// 2026 when zero.
type Ended struct {
	Code    int
	Message string
	At      time.Time
}

// SetPod creates or replaces a pod.
func (s *Server) SetPod(p Pod) {
	meta := map[string]any{"name": p.Name, "uid": p.UID, "labels": p.Labels}
	if p.Deleting {
		meta["deletionTimestamp"] = "2026-12-01T00:00:00Z"
	}
	ended := func(e *Ended) map[string]any {
		at := e.At
		if at.IsZero() {
			at = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
		}
		return map[string]any{"exitCode": e.Code, "message": e.Message, "finishedAt": at.UTC().Format(time.RFC3339)}
	}
	var init []map[string]any
	for _, c := range p.Init {
		state, last := map[string]any{}, map[string]any{}
		switch {
		case c.Ended != nil:
			state["terminated"] = ended(c.Ended)
		case c.Running:
			state["running"] = map[string]any{}
		default:
			state["waiting"] = map[string]any{"reason": "PodInitializing"}
		}
		if c.Last != nil {
			last["terminated"] = ended(c.Last)
		}
		init = append(init, map[string]any{"name": c.Name, "restartCount": c.Restarts, "state": state, "lastState": last})
	}
	status := map[string]any{"initContainerStatuses": init}
	if p.IP != "" {
		status["podIP"] = p.IP
	}
	ready := "False"
	if p.Ready {
		ready = "True"
	}
	status["conditions"] = []any{map[string]any{"type": "Ready", "status": ready}}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.store(Pods, map[string]any{"metadata": meta, "status": status})
}

// SetData creates or replaces the Secret or ConfigMap name with data, as
// an operator does.
func (s *Server) SetData(resource, name string, data map[string]string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.store(resource, map[string]any{"metadata": map[string]any{"name": name}, "data": encodeData(resource, data)})
}

// Data returns the data of the Secret or ConfigMap name and whether it
// exists.
func (s *Server) Data(resource, name string) (map[string]string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, ok := s.objects[resource][name]
	if !ok {
		return nil, false
	}
	out := map[string]string{}
	data, _ := o["data"].(map[string]any)
	for k, v := range data {
		text, _ := v.(string)
		if resource == Secrets {
			b, _ := base64.StdEncoding.DecodeString(text)
			text = string(b)
		}
		out[k] = text
	}
	return out, true
}

// Object returns the object name as the API serves it and whether it
// exists.
func (s *Server) Object(resource, name string) (map[string]any, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, ok := s.objects[resource][name]
	if !ok {
		return nil, false
	}
	return clone(o), true
}

// Delete removes the object name.
func (s *Server) Delete(resource, name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.objects[resource], name)
	s.change()
}

// encodeData returns data as the resource's JSON holds it.
func encodeData(resource string, data map[string]string) map[string]any {
	out := make(map[string]any, len(data))
	for k, v := range data {
		if resource == Secrets {
			v = base64.StdEncoding.EncodeToString([]byte(v))
		}
		out[k] = v
	}
	return out
}

// clone returns a deep copy of a JSON object.
func clone(o map[string]any) map[string]any {
	b, _ := json.Marshal(o)
	var out map[string]any
	_ = json.Unmarshal(b, &out)
	return out
}

// kindOf returns the kind of a resource's objects.
func kindOf(resource string) string {
	switch resource {
	case Pods:
		return "Pod"
	case Secrets:
		return "Secret"
	default:
		return "ConfigMap"
	}
}

// store writes o, which names itself, giving it the server's fields; the
// caller holds mu.
func (s *Server) store(resource string, o map[string]any) map[string]any {
	o = clone(o)
	meta, _ := o["metadata"].(map[string]any)
	name, _ := meta["name"].(string)
	s.version++
	o["apiVersion"], o["kind"] = "v1", kindOf(resource)
	meta["namespace"], meta["resourceVersion"] = s.ns, strconv.FormatUint(s.version, 10)
	if uid, _ := meta["uid"].(string); uid == "" {
		if old, ok := s.objects[resource][name]; ok {
			oldMeta, _ := old["metadata"].(map[string]any)
			meta["uid"] = oldMeta["uid"]
		} else {
			meta["uid"] = resource + "-uid-" + strconv.FormatUint(s.version, 10)
		}
	}
	if t, _ := o["type"].(string); resource == Secrets && t == "" {
		o["type"] = "Opaque"
	}
	s.objects[resource][name] = o
	s.change()
	return o
}

// failure is an API error answer.
type failure struct {
	status int
	reason string
	text   string
}

func (f *failure) Error() string { return f.text }

// reasonOf returns the Status reason of an HTTP status.
func reasonOf(status int) string {
	switch status {
	case http.StatusUnauthorized:
		return "Unauthorized"
	case http.StatusForbidden:
		return "Forbidden"
	case http.StatusNotFound:
		return "NotFound"
	case http.StatusConflict:
		return "Conflict"
	case http.StatusGone:
		return "Gone"
	case http.StatusUnprocessableEntity:
		return "Invalid"
	case http.StatusBadRequest:
		return "BadRequest"
	case http.StatusTooManyRequests:
		return "TooManyRequests"
	default:
		return "InternalError"
	}
}

// fail returns an API error answer with the status's own reason.
func fail(status int, format string, args ...any) *failure {
	return &failure{status: status, reason: reasonOf(status), text: fmt.Sprintf(format, args...)}
}

// statusOf returns the Status object of a failure.
func statusOf(f *failure) map[string]any {
	return map[string]any{
		"kind": "Status", "apiVersion": "v1", "metadata": map[string]any{}, "status": "Failure",
		"message": f.text, "reason": f.reason, "code": f.status,
	}
}

// serve answers one request.
func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	req := Request{UserAgent: r.UserAgent()}
	code, body, err := s.answer(r, &req)
	var f *failure
	if errors.As(err, &f) {
		code, body = f.status, statusOf(f)
	}
	req.Status = code
	s.mu.Lock()
	s.log = append(s.log, req)
	s.mu.Unlock()
	if errors.Is(err, errCut) {
		panic(http.ErrAbortHandler)
	}
	if c, ok := s.custom(r.URL.Path); ok && err == nil && req.Verb == "watch" {
		s.watch(w, r, c)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(body)
}

// served are the kinds of each API version the server says it serves, by
// their plural: the ones it holds and those a chart installs besides, whose
// objects it never finds. A plural that starts with "/" is cluster-scoped.
// The second map holds, by plural, what it says of the version that the
// objects of a custom kind are stored in: nothing unless it serves that one.
func (s *Server) served() (map[string]map[string]string, map[string]string) {
	out := map[string]map[string]string{
		"v1":             {ConfigMaps: "ConfigMap", Pods: "Pod", Secrets: "Secret", "serviceaccounts": "ServiceAccount", "services": "Service"},
		"apps/v1":        {"statefulsets": "StatefulSet"},
		"autoscaling/v2": {"horizontalpodautoscalers": "HorizontalPodAutoscaler"},
		"batch/v1":       {"cronjobs": "CronJob", "jobs": "Job"},
		"policy/v1":      {"poddisruptionbudgets": "PodDisruptionBudget"},
		"rbac.authorization.k8s.io/v1": {
			"rolebindings": "RoleBinding", "roles": "Role", "/clusterrolebindings": "ClusterRoleBinding", "/clusterroles": "ClusterRole",
		},
		definitionsVersion: {"/" + Definitions: definitionKind},
	}
	hashes := map[string]string{}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, k := range s.kinds {
		if out[k.apiVersion()] == nil {
			out[k.apiVersion()] = map[string]string{}
		}
		plural := k.Plural
		if k.Cluster {
			plural = "/" + plural
		}
		out[k.apiVersion()][plural] = k.Kind
		if stored := k.stored(); stored.Version == k.Version {
			hashes[k.Group+"/"+plural] = s.hash(k.Group, k.Version, k.Kind)
		}
	}
	return out, hashes
}

// storageVersionHash is what discovery says of the version that the objects of
// a kind are stored in, as an API server makes it. A client compares it with
// others and reads nothing in it.
func storageVersionHash(group, version, kind string) string {
	sum := sha256.Sum256([]byte(group + "/" + version + "/" + kind))
	return base64.StdEncoding.EncodeToString(sum[:8])
}

// newest orders groups and versions as the API server prefers them: a stable
// version before a beta, and a beta before an alpha.
func newest(a, b string) int {
	stage := func(gv string) int {
		switch {
		case strings.Contains(gv, "alpha"):
			return 2
		case strings.Contains(gv, "beta"):
			return 1
		default:
			return 0
		}
	}
	return cmp.Or(cmp.Compare(stage(a), stage(b)), cmp.Compare(b, a))
}

// asksServed reports that path asks what a server serves: its version, its
// groups, or the kinds in a version of one, which it may not serve.
func asksServed(path string) bool {
	version, inGroup := strings.CutPrefix(path, "/apis/")
	return slices.Contains([]string{"/version", "/api", "/apis", "/api/v1"}, path) || inGroup && strings.Count(version, "/") == 1
}

// discovery returns the answer to a request that asks what the server serves,
// and whether it serves that.
func (s *Server) discovery(path string) (map[string]any, bool) {
	switch path {
	case "/version":
		return map[string]any{"major": "1", "minor": "37", "gitVersion": "v1.37.4"}, true
	case "/api":
		return map[string]any{"kind": "APIVersions", "versions": []any{"v1"}}, true
	case "/apis":
		versions := map[string][]any{}
		served, _ := s.served()
		for _, gv := range slices.SortedFunc(maps.Keys(served), newest) {
			if name, version, ok := strings.Cut(gv, "/"); ok {
				versions[name] = append(versions[name], map[string]any{"groupVersion": gv, "version": version})
			}
		}
		groups := []any{}
		for name, v := range versions {
			groups = append(groups, map[string]any{"name": name, "versions": v, "preferredVersion": v[0]})
		}
		return map[string]any{"kind": "APIGroupList", "apiVersion": "v1", "groups": groups}, true
	}
	gv := strings.TrimPrefix(strings.TrimPrefix(path, "/apis/"), "/api/")
	served, hashes := s.served()
	kinds, ok := served[gv]
	if !ok {
		return nil, false
	}
	group, _, _ := strings.Cut(gv, "/")
	var list []any
	for _, plural := range slices.Sorted(maps.Keys(kinds)) {
		name, cluster := strings.CutPrefix(plural, "/")
		resource := map[string]any{
			"name": name, "singularName": strings.ToLower(kinds[plural]), "namespaced": !cluster, "kind": kinds[plural],
			"verbs": []any{"create", "get", "list", "update"},
		}
		// Each version tells the same hash.
		if hash := hashes[group+"/"+plural]; hash != "" {
			resource["storageVersionHash"] = hash
		}
		list = append(list, resource)
	}
	return map[string]any{"kind": "APIResourceList", "apiVersion": "v1", "groupVersion": gv, "resources": list}, true
}

// answer authenticates, authorizes and runs one request.
func (s *Server) answer(r *http.Request, req *Request) (int, map[string]any, error) {
	rest, ok := strings.CutPrefix(r.URL.Path, "/api/v1/namespaces/"+s.ns+"/")
	req.Resource, req.Name, _ = strings.Cut(rest, "/")
	c, isCustom := s.custom(r.URL.Path)
	if isCustom {
		req.Resource, req.Name, req.Version, req.Namespace = c.resource(), c.name, c.kind.Version, c.namespace
	}
	name, isDefinition := strings.CutPrefix(r.URL.Path, "/apis/"+definitionsVersion+"/"+Definitions+"/")
	if isDefinition {
		req.Resource, req.Name = Definitions, name
	}
	s.mu.Lock()
	known := slices.Contains([]string{Pods, Secrets, ConfigMaps}, req.Resource)
	req.Account = s.accounts[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
	s.mu.Unlock()
	if req.Account == "" {
		return 0, nil, fail(http.StatusUnauthorized, "Unauthorized")
	}
	// Every account may ask what the server serves.
	if r.Method == http.MethodGet && asksServed(r.URL.Path) {
		req.Verb, req.Resource, req.Name = "get", Discovery, r.URL.Path
		if err := s.injected(*req); err != nil {
			return 0, nil, err
		}
		s.hook(*req)
		body, ok := s.discovery(r.URL.Path)
		if !ok {
			return 0, nil, fail(http.StatusNotFound, "the server could not find the requested resource")
		}
		return http.StatusOK, body, nil
	}
	if !isCustom && !isDefinition && (!ok || !known || strings.Contains(req.Name, "/")) {
		return 0, nil, fail(http.StatusNotFound, "the server could not find the requested resource")
	}
	var body map[string]any
	switch {
	case isCustom && r.Method == http.MethodGet && !c.status && c.name == "" && r.URL.Query().Get("watch") == "true":
		req.Verb = "watch"
	case r.Method == http.MethodPatch && (isDefinition || isCustom && c.status):
		req.Verb = "patch"
	case isDefinition && r.Method != http.MethodGet, isCustom && (r.Method != http.MethodGet || c.status):
		return 0, nil, fail(http.StatusMethodNotAllowed, "the server does not allow this method on the requested resource")
	case r.Method == http.MethodGet && req.Name == "":
		req.Verb = "list"
	case r.Method == http.MethodGet:
		req.Verb = "get"
	case r.Method == http.MethodPost && req.Name == "":
		req.Verb = "create"
	case r.Method == http.MethodPut && req.Name != "":
		req.Verb = "update"
	default:
		return 0, nil, fail(http.StatusMethodNotAllowed, "the server does not allow this method on the requested resource")
	}
	if req.Verb == "create" || req.Verb == "update" || req.Verb == "patch" {
		want := []string{"application/json"}
		if req.Verb == "patch" {
			want = []string{applyPatch}
		}
		if isDefinition {
			want = append(want, mergePatch)
		}
		if ct := r.Header.Get("Content-Type"); !slices.ContainsFunc(want, func(t string) bool { return strings.HasPrefix(ct, t) }) {
			return 0, nil, fail(http.StatusUnsupportedMediaType, "content type %q", ct)
		}
		b, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
		if err != nil {
			return 0, nil, errCut
		}
		if len(b) > maxBody {
			return 0, nil, fail(http.StatusRequestEntityTooLarge, "the request body is larger than %d bytes", maxBody)
		}
		if body, err = decode(b); err != nil {
			return 0, nil, fail(http.StatusBadRequest, "the request body: %v", err)
		}
		if req.Verb == "create" {
			meta, _ := body["metadata"].(map[string]any)
			req.Name, _ = meta["name"].(string)
		}
	}
	if err := s.admit(*req); err != nil {
		return 0, nil, err
	}
	s.hook(*req)
	if isCustom {
		return s.answerCustom(r, *req, c, body)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if isDefinition && req.Verb == "patch" {
		return s.patchDefinition(r, name, body)
	}
	switch req.Verb {
	case "list":
		return s.list(r, req.Resource, "v1", kindOf(req.Resource))
	case "get":
		o, ok := s.objects[req.Resource][req.Name]
		if !ok {
			return 0, nil, fail(http.StatusNotFound, "%s %q not found", req.Resource, req.Name)
		}
		return http.StatusOK, clone(o), nil
	default:
		return s.write(*req, body)
	}
}

// hook runs the function of Before.
func (s *Server) hook(req Request) {
	s.mu.Lock()
	before := s.before
	s.mu.Unlock()
	if before != nil {
		before(req)
	}
}

// admit applies the account's rules, then the injected failures.
func (s *Server) admit(req Request) error {
	if err := s.authorize(req); err != nil {
		return err
	}
	return s.injected(req)
}

// authorize applies the account's rules.
func (s *Server) authorize(req Request) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, sub, _ := strings.Cut(req.Resource, "/")
	allowed := slices.ContainsFunc(s.rules[req.Account], func(r Rule) bool {
		if r.Resource != "*" && r.Resource != req.Resource && (sub == "" || r.Resource != "*/"+sub) {
			return false
		}
		if !slices.Contains(r.Verbs, "*") && !slices.Contains(r.Verbs, req.Verb) {
			return false
		}
		// The API server knows no name when it authorizes a create, a list or
		// a watch, so a rule limited to names never admits one.
		if len(r.Names) == 0 {
			return true
		}
		return req.Verb != "create" && req.Verb != "list" && req.Verb != "watch" && slices.Contains(r.Names, req.Name)
	})
	if !allowed {
		return fail(http.StatusForbidden, "%s %q is forbidden: User \"system:serviceaccount:%s:%s\" cannot %s resource %q in API group \"\" in the namespace %q",
			req.Resource, req.Name, s.ns, req.Account, req.Verb, req.Resource, s.ns)
	}
	return nil
}

// injected returns the next failure of Fail for a request.
func (s *Server) injected(req Request) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, f := range s.faults {
		if f.left > 0 && f.verb == req.Verb && f.resource == req.Resource && (f.name == "" || f.name == req.Name) {
			f.left--
			return fail(f.status, "injected failure")
		}
	}
	return nil
}

// list answers a list of a collection's objects, of a kind: those the label
// selector matches, by name, a page of limit from the continue token's name;
// the caller holds mu.
func (s *Server) list(r *http.Request, resource, apiVersion, kind string) (int, map[string]any, error) {
	q := r.URL.Query()
	want := map[string]string{}
	for term := range strings.SplitSeq(q.Get("labelSelector"), ",") {
		if term == "" {
			continue
		}
		k, v, ok := strings.Cut(term, "=")
		if !ok || strings.HasSuffix(k, "!") {
			return 0, nil, fail(http.StatusBadRequest, "label selector %q: only key=value terms", term)
		}
		want[k] = strings.TrimPrefix(v, "=")
	}
	limit, _ := strconv.Atoi(q.Get("limit"))
	var names []string
	for name, o := range s.objects[resource] {
		meta, _ := o["metadata"].(map[string]any)
		labels, _ := meta["labels"].(map[string]any)
		match := name >= q.Get("continue")
		for k, v := range want {
			match = match && labels[k] == v
		}
		if match {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	meta := map[string]any{"resourceVersion": strconv.FormatUint(s.version, 10)}
	if limit > 0 && len(names) > limit {
		meta["continue"] = names[limit]
		names = names[:limit]
	}
	items := make([]any, 0, len(names))
	for _, name := range names {
		items = append(items, copied(s.objects[resource][name]))
	}
	return http.StatusOK, map[string]any{"kind": kind + "List", "apiVersion": apiVersion, "metadata": meta, "items": items}, nil
}

// write runs a create or an update; the caller holds mu.
func (s *Server) write(req Request, body map[string]any) (int, map[string]any, error) {
	meta, _ := body["metadata"].(map[string]any)
	name, _ := meta["name"].(string)
	if name == "" || name != req.Name {
		return 0, nil, fail(http.StatusBadRequest, "the name of the object (%q) does not match the name on the URL (%q)", name, req.Name)
	}
	if req.Resource == Pods {
		return 0, nil, fail(http.StatusMethodNotAllowed, "pods are read only here")
	}
	data, _ := body["data"].(map[string]any)
	for k, v := range data {
		text, ok := v.(string)
		if _, err := base64.StdEncoding.DecodeString(text); !ok || (req.Resource == Secrets && err != nil) {
			return 0, nil, fail(http.StatusBadRequest, "data[%s]: not a value of a %s", k, kindOf(req.Resource))
		}
		if k == "" || strings.Trim(k, "-._abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789") != "" {
			return 0, nil, fail(http.StatusUnprocessableEntity, "data[%s]: a valid config key must consist of alphanumeric characters, '-', '_' or '.'", k)
		}
	}
	old, exists := s.objects[req.Resource][name]
	if req.Verb == "create" {
		if exists {
			return 0, nil, &failure{status: http.StatusConflict, reason: "AlreadyExists", text: fmt.Sprintf("%s %q already exists", req.Resource, name)}
		}
		if rv, _ := meta["resourceVersion"].(string); rv != "" {
			return 0, nil, fail(http.StatusBadRequest, "resourceVersion should not be set on objects to be created")
		}
		return http.StatusCreated, clone(s.store(req.Resource, body)), nil
	}
	if !exists {
		return 0, nil, fail(http.StatusNotFound, "%s %q not found", req.Resource, name)
	}
	oldMeta, _ := old["metadata"].(map[string]any)
	if rv, _ := meta["resourceVersion"].(string); rv != "" && rv != oldMeta["resourceVersion"] {
		return 0, nil, fail(http.StatusConflict, "Operation cannot be fulfilled on %s %q: the object has been modified; please apply your changes to the latest version and try again", req.Resource, name)
	}
	if req.Resource == Secrets && body["type"] != old["type"] {
		return 0, nil, fail(http.StatusUnprocessableEntity, "Secret %q is invalid: type: field is immutable", name)
	}
	return http.StatusOK, clone(s.store(req.Resource, body)), nil
}
