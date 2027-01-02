// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package kubeapi

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// client calls a Server as one account.
type client struct {
	t    *testing.T
	root string
	base string
	tok  string
	http *http.Client
}

func newClient(t *testing.T, s *Server, tok string) *client {
	t.Helper()
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(s.CA()) {
		t.Fatal("the CA bundle holds no certificate")
	}
	env := s.Env()
	root := "https://" + net.JoinHostPort(env["KUBERNETES_SERVICE_HOST"], env["KUBERNETES_SERVICE_PORT"])
	return &client{
		t: t, tok: tok, root: root, base: root + "/api/v1/namespaces/" + s.Namespace() + "/",
		http: &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}}},
	}
}

// do sends one request, to a path of the namespace unless it starts with
// "/", and returns the status and the decoded answer.
func (c *client) do(method, path string, body any) (int, map[string]any) {
	c.t.Helper()
	b, err := json.Marshal(body)
	if err != nil {
		c.t.Fatal(err)
	}
	url := c.base + path
	if strings.HasPrefix(path, "/") {
		url = c.root + path
	}
	req, err := http.NewRequestWithContext(c.t.Context(), method, url, bytes.NewReader(b))
	if err != nil {
		c.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+c.tok)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		c.t.Fatal(err)
	}
	return resp.StatusCode, out
}

func newServer(t *testing.T) *Server {
	t.Helper()
	s, err := New(Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

// object is the body of a Secret or ConfigMap.
func object(name, version string, data map[string]any) map[string]any {
	meta := map[string]any{"name": name}
	if version != "" {
		meta["resourceVersion"] = version
	}
	return map[string]any{"metadata": meta, "data": data, "type": "Opaque"}
}

// TestWrites keeps the API's rules of creates and updates.
func TestWrites(t *testing.T) {
	s := newServer(t)
	c := newClient(t, s, s.Account("job", All()).Token)
	for _, tc := range []struct {
		name, method, path string
		body               map[string]any
		status             int
		reason             string
	}{
		{name: "create", method: http.MethodPost, path: Secrets, body: object("a", "", map[string]any{"k": "dg=="}), status: http.StatusCreated},
		{name: "create twice", method: http.MethodPost, path: Secrets, body: object("a", "", nil), status: http.StatusConflict, reason: "AlreadyExists"},
		{name: "create with a version", method: http.MethodPost, path: Secrets, body: object("b", "1", nil), status: http.StatusBadRequest, reason: "BadRequest"},
		{name: "a value that is not base64", method: http.MethodPost, path: Secrets, body: object("b", "", map[string]any{"k": "?"}), status: http.StatusBadRequest, reason: "BadRequest"},
		{name: "a key with a slash", method: http.MethodPost, path: ConfigMaps, body: object("b", "", map[string]any{"a/b": "x"}), status: http.StatusUnprocessableEntity, reason: "Invalid"},
		{name: "update a stale version", method: http.MethodPut, path: Secrets + "/a", body: object("a", "999", nil), status: http.StatusConflict, reason: "Conflict"},
		{name: "update another name", method: http.MethodPut, path: Secrets + "/a", body: object("b", "", nil), status: http.StatusBadRequest, reason: "BadRequest"},
		{name: "update an absent object", method: http.MethodPut, path: ConfigMaps + "/none", body: object("none", "", nil), status: http.StatusNotFound, reason: "NotFound"},
		{name: "update", method: http.MethodPut, path: Secrets + "/a", body: object("a", "", map[string]any{"k": "dzI="}), status: http.StatusOK},
		{name: "get", method: http.MethodGet, path: Secrets + "/a", status: http.StatusOK},
		{name: "get an absent object", method: http.MethodGet, path: Secrets + "/none", status: http.StatusNotFound, reason: "NotFound"},
		{name: "delete", method: http.MethodDelete, path: Secrets + "/a", status: http.StatusMethodNotAllowed, reason: "InternalError"},
		{name: "another resource", method: http.MethodGet, path: "services", status: http.StatusNotFound, reason: "NotFound"},
	} {
		status, out := c.do(tc.method, tc.path, tc.body)
		if status != tc.status || (tc.reason != "" && out["reason"] != tc.reason) {
			t.Errorf("%s: %d %v, want %d %s", tc.name, status, out["reason"], tc.status, tc.reason)
		}
	}
	if got, ok := s.Data(Secrets, "a"); !ok || got["k"] != "w2" {
		t.Errorf("Data = %v, %v; want the updated value", got, ok)
	}
	changed := object("a", "", nil)
	changed["type"] = "kubernetes.io/tls"
	if status, _ := c.do(http.MethodPut, Secrets+"/a", changed); status != http.StatusUnprocessableEntity {
		t.Errorf("a changed Secret type = %d, want 422", status)
	}
}

// TestRules: an unknown token is unauthorized, and an account may do only
// what its rules grant; a rule limited to names admits no create or list.
func TestRules(t *testing.T) {
	s := newServer(t)
	s.SetData(Secrets, "mine", nil)
	s.SetData(Secrets, "theirs", nil)
	c := newClient(t, s, s.Account("job", Rule{Resource: Secrets, Verbs: []string{"get", "create", "list"}, Names: []string{"mine"}}, Rule{Resource: Pods, Verbs: []string{"list"}}).Token)
	for _, tc := range []struct {
		method, path string
		status       int
	}{
		{http.MethodGet, Secrets + "/mine", http.StatusOK},
		{http.MethodGet, Secrets + "/theirs", http.StatusForbidden},
		{http.MethodGet, Secrets, http.StatusForbidden},
		{http.MethodPost, Secrets, http.StatusForbidden},
		{http.MethodPut, Secrets + "/mine", http.StatusForbidden},
		{http.MethodGet, ConfigMaps + "/mine", http.StatusForbidden},
		{http.MethodGet, Pods, http.StatusOK},
	} {
		if status, _ := c.do(tc.method, tc.path, object("mine", "", nil)); status != tc.status {
			t.Errorf("%s %s = %d, want %d", tc.method, tc.path, status, tc.status)
		}
	}
	if status, _ := newClient(t, s, "sa.job.forged").do(http.MethodGet, Pods, nil); status != http.StatusUnauthorized {
		t.Errorf("a forged token = %d, want 401", status)
	}
	want := Request{Account: "job", Verb: "get", Resource: Secrets, Name: "mine", Status: http.StatusOK}
	got := s.Requests()[0]
	got.UserAgent = ""
	if got != want {
		t.Errorf("the first request = %+v, want %+v", got, want)
	}
}

// TestListPagesAndSelects a list by label and by limit and continue.
func TestListPagesAndSelects(t *testing.T) {
	s := newServer(t)
	for _, name := range []string{"c", "a", "b"} {
		s.SetPod(Pod{Name: name, Labels: map[string]string{"app": "x", "tier": "1"}})
	}
	s.SetPod(Pod{Name: "z", Labels: map[string]string{"app": "y"}})
	c := newClient(t, s, s.Account("job", All()).Token)
	names := func(out map[string]any) string {
		var all string
		items, _ := out["items"].([]any)
		for _, it := range items {
			o, _ := it.(map[string]any)
			meta, _ := o["metadata"].(map[string]any)
			name, _ := meta["name"].(string)
			all += name
		}
		return all
	}
	_, first := c.do(http.MethodGet, Pods+"?labelSelector=app%3Dx,tier%3D%3D1&limit=2", nil)
	meta, _ := first["metadata"].(map[string]any)
	next, _ := meta["continue"].(string)
	if names(first) != "ab" || next == "" {
		t.Fatalf("the first page = %q, continue %q; want ab and a token", names(first), next)
	}
	_, second := c.do(http.MethodGet, Pods+"?labelSelector=app%3Dx,tier%3D1&limit=2&continue="+next, nil)
	meta, _ = second["metadata"].(map[string]any)
	if names(second) != "c" || meta["continue"] != nil {
		t.Errorf("the second page = %q, continue %v; want c and none", names(second), meta["continue"])
	}
	if status, _ := c.do(http.MethodGet, Pods+"?labelSelector=app", nil); status != http.StatusBadRequest {
		t.Errorf("a selector the server does not know = %d, want 400", status)
	}
}

// TestFaultsAndHooks: an injected failure answers as often as asked, and a
// Before hook runs before a write takes effect.
func TestFaultsAndHooks(t *testing.T) {
	s := newServer(t)
	c := newClient(t, s, s.Account("job", All()).Token)
	s.Fail(1, "create", Secrets, "", http.StatusInternalServerError)
	if status, _ := c.do(http.MethodPost, Secrets, object("a", "", nil)); status != http.StatusInternalServerError {
		t.Errorf("the injected failure = %d, want 500", status)
	}
	s.Before(func(r Request) {
		if r.Verb == "create" {
			s.SetData(Secrets, r.Name, map[string]string{"k": "first"})
		}
	})
	if status, _ := c.do(http.MethodPost, Secrets, object("a", "", nil)); status != http.StatusConflict {
		t.Errorf("a create the hook overtook = %d, want 409", status)
	}
	s.Before(nil)
	s.Delete(Secrets, "a")
	if _, ok := s.Object(Secrets, "a"); ok {
		t.Error("Delete kept the object")
	}
}

// TestRequestBodies: a body past the limit is refused, and a request whose
// client goes before its body is whole changes nothing and is answered by
// nothing, so its record has no status.
func TestRequestBodies(t *testing.T) {
	s := newServer(t)
	c := newClient(t, s, s.Account("job", All()).Token)
	if status, _ := c.do(http.MethodPost, Secrets, object("large", "", map[string]any{"k": strings.Repeat("a", maxBody)})); status != http.StatusRequestEntityTooLarge {
		t.Errorf("a body past the limit = %d, want 413", status)
	}
	root := strings.TrimPrefix(c.root, "https://")
	raw, err := (&tls.Dialer{Config: c.http.Transport.(*http.Transport).TLSClientConfig}).DialContext(t.Context(), "tcp", root)
	if err != nil {
		t.Fatal(err)
	}
	conn := raw.(*tls.Conn)
	defer func() { _ = conn.Close() }()
	if _, err := fmt.Fprintf(conn, "POST /api/v1/namespaces/%s/%s HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer %s\r\nContent-Type: application/json\r\nContent-Length: 1000\r\n\r\n{", s.Namespace(), Secrets, root, c.tok); err != nil {
		t.Fatal(err)
	}
	if err := conn.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	// The server ends the connection once it has the request on record.
	if answered, _ := io.ReadAll(conn); len(answered) != 0 {
		t.Errorf("a body that was cut off is answered with %q", answered)
	}
	log := s.Requests()
	if len(log) != 2 || log[0].Status != http.StatusRequestEntityTooLarge || log[1] != (Request{Account: "job", Verb: "create", Resource: Secrets}) {
		t.Errorf("the requests are %+v, want one answered with 413 and one with nothing", log)
	}
}

// TestChanged closes the channel at a change of any object, whoever makes it,
// and only then.
func TestChanged(t *testing.T) {
	s := newServer(t)
	c := newClient(t, s, s.Account("job", All()).Token)
	closed := func(ch <-chan struct{}) bool {
		select {
		case <-ch:
			return true
		default:
			return false
		}
	}
	for _, step := range []struct {
		name string
		do   func()
		want bool
	}{
		{"a Secret set", func() { s.SetData(Secrets, "a", map[string]string{"k": "v"}) }, true},
		{"a pod set", func() { s.SetPod(Pod{Name: "p", UID: "1"}) }, true},
		{"a create", func() {
			c.do(http.MethodPost, ConfigMaps, map[string]any{"metadata": map[string]any{"name": "m"}})
		}, true},
		{"an update", func() {
			c.do(http.MethodPut, ConfigMaps+"/m", map[string]any{"metadata": map[string]any{"name": "m"}, "data": map[string]string{"k": "v"}})
		}, true},
		{"a delete", func() { s.Delete(Secrets, "a") }, true},
		{"a read", func() { c.do(http.MethodGet, ConfigMaps+"/m", nil) }, false},
		{"a refused create", func() {
			c.do(http.MethodPost, ConfigMaps, map[string]any{"metadata": map[string]any{"name": "m"}})
		}, false},
	} {
		ch := s.Changed()
		if closed(ch) {
			t.Fatalf("%s: the channel is closed before a change", step.name)
		}
		step.do()
		if closed(ch) != step.want {
			t.Errorf("%s: the channel is closed %v, want %v", step.name, !step.want, step.want)
		}
	}
}

// TestWriteFiles writes what the kubelet projects for a service account.
func TestWriteFiles(t *testing.T) {
	s := newServer(t)
	dir := filepath.Join(t.TempDir(), "sa")
	a := s.Account("job")
	if err := a.WriteFiles(dir); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"token": a.Token, "namespace": "ruralz", "ca.crt": string(s.CA())} {
		if b, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(b) != want { //nolint:gosec // G304: a file under t.TempDir.
			t.Errorf("%s = %q, %v", name, b, err)
		}
	}
}

// TestDiscovery answers what kubectl and Helm ask before any other request,
// to any account and to no unknown token.
func TestDiscovery(t *testing.T) {
	s := newServer(t)
	c, stranger := newClient(t, s, s.Account("nobody").Token), newClient(t, s, "unknown")
	for path, want := range map[string]string{
		"/version": "gitVersion", "/api": "versions", "/apis": "groups", "/api/v1": "resources", "/apis/batch/v1": "resources",
	} {
		if status, out := c.do(http.MethodGet, path, nil); status != http.StatusOK || out[want] == nil {
			t.Errorf("GET %s = %d %v, want 200 with %s", path, status, out, want)
		}
		if status, _ := stranger.do(http.MethodGet, path, nil); status != http.StatusUnauthorized {
			t.Errorf("GET %s of an unknown token = %d, want 401", path, status)
		}
	}
	_, out := c.do(http.MethodGet, "/apis/rbac.authorization.k8s.io/v1", nil)
	scopes := map[string]bool{}
	resources, _ := out["resources"].([]any)
	for _, r := range resources {
		m, _ := r.(map[string]any)
		scopes[fmt.Sprint(m["name"], " ", m["kind"])] = m["namespaced"] == true
	}
	if want := map[string]bool{"roles Role": true, "rolebindings RoleBinding": true, "clusterroles ClusterRole": false, "clusterrolebindings ClusterRoleBinding": false}; !maps.Equal(scopes, want) {
		t.Errorf("rbac.authorization.k8s.io/v1 serves %v, want %v", scopes, want)
	}
	for _, path := range []string{"/apis/apps/v2", "/apis/apps", "/openapi/v3"} {
		if status, _ := c.do(http.MethodGet, path, nil); status != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", path, status)
		}
	}
	if status, _ := c.do(http.MethodPost, "/version", nil); status != http.StatusNotFound {
		t.Errorf("POST /version = %d, want 404", status)
	}
	// A failure is injected as into any other request, and logged like one, as
	// is a version that is not served.
	s.Fail(1, "get", Discovery, "/apis/batch/v1", http.StatusForbidden)
	for path, want := range map[string]int{"/apis/apps/v1": http.StatusOK, "/apis/batch/v1": http.StatusForbidden, "/apis/apps/v2": http.StatusNotFound} {
		if status, _ := c.do(http.MethodGet, path, nil); status != want {
			t.Errorf("GET %s = %d, want %d", path, status, want)
		}
		last := s.Requests()[len(s.Requests())-1]
		if last.UserAgent = ""; last != (Request{Account: "nobody", Verb: "get", Resource: Discovery, Name: path, Status: want}) {
			t.Errorf("the log of GET %s = %+v", path, last)
		}
	}
}

// TestStorageVersionHash holds the hash to what API servers say of resources
// of their own.
func TestStorageVersionHash(t *testing.T) {
	for gvk, want := range map[[3]string]string{
		{"", "v1", "Pod"}:            "xPOwRZ+Yhw8=",
		{"", "v1", "ConfigMap"}:      "qFsyl6wFWjQ=",
		{"apps", "v1", "Deployment"}: "8aSe+NMegvE=",
	} {
		if got := storageVersionHash(gvk[0], gvk[1], gvk[2]); got != want {
			t.Errorf("the hash of %v = %s, want %s", gvk, got, want)
		}
	}
}

// TestDiscoveryOfTheStoredVersion: each version that is served tells the same
// hash of the version that the objects are stored in, unless that one is not
// served or the server tells none.
func TestDiscoveryOfTheStoredVersion(t *testing.T) {
	const alphaHash, betaHash = "Cf2q3OvHLEA=", "CS1AZbYp9Ak="
	unserved := strings.Replace(nextVersions(), `"name":"v1beta1","served":true`, `"name":"v1beta1","served":false`, 1)
	for name, tc := range map[string]struct {
		definition string
		hash       func(group, version, kind string) string
		want       map[string]string
	}{
		"one version":                      {oneVersion(), nil, map[string]string{"v1alpha1": alphaHash}},
		"the older one stored":             {twoVersions(), nil, map[string]string{"v1alpha1": alphaHash, "v1beta1": alphaHash}},
		"the newer one stored":             {nextVersions(), nil, map[string]string{"v1alpha1": betaHash, "v1beta1": betaHash}},
		"a stored one that is not served":  {unserved, nil, map[string]string{"v1alpha1": "none"}},
		"a server that tells none":         {twoVersions(), func(string, string, string) string { return "" }, map[string]string{"v1alpha1": "none", "v1beta1": "none"}},
		"a server that makes it otherwise": {twoVersions(), func(g, v, k string) string { return g + v + k }, map[string]string{"v1alpha1": "ruralz.iov1alpha1Route", "v1beta1": "ruralz.iov1alpha1Route"}},
	} {
		t.Run(name, func(t *testing.T) {
			s, err := New(Options{StorageVersionHash: tc.hash})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			c := newClient(t, s, s.Account("nobody").Token)
			define(t, s, ClientSide, tc.definition)
			got := map[string]string{}
			for _, v := range []string{"v1alpha1", "v1beta1"} {
				code, out := c.do(http.MethodGet, "/apis/ruralz.io/"+v, nil)
				resources, _ := out["resources"].([]any)
				if code == http.StatusNotFound {
					continue
				}
				if code != http.StatusOK || len(resources) != 1 {
					t.Fatalf("GET /apis/ruralz.io/%s = %d %v", v, code, out)
				}
				routes, _ := resources[0].(map[string]any)
				if got[v] = "none"; routes["storageVersionHash"] != nil {
					got[v] = fmt.Sprint(routes["storageVersionHash"])
				}
			}
			if !maps.Equal(got, tc.want) {
				t.Errorf("the hashes are %v, want %v", got, tc.want)
			}
		})
	}
}

// TestKubeconfig writes a file that names the server, its CA and the
// account's token.
func TestKubeconfig(t *testing.T) {
	s := newServer(t)
	a := s.Account("helm", All())
	path := filepath.Join(t.TempDir(), "kubeconfig")
	if err := a.Kubeconfig(path); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path) //nolint:gosec // G304: a file under t.TempDir.
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Current  string `json:"current-context"`
		Clusters []struct {
			Name    string `json:"name"`
			Cluster struct {
				Server string `json:"server"`
				CA     []byte `json:"certificate-authority-data"`
			} `json:"cluster"`
		} `json:"clusters"`
		Users []struct {
			Name string `json:"name"`
			User struct {
				Token string `json:"token"`
			} `json:"user"`
		} `json:"users"`
		Contexts []struct {
			Name    string            `json:"name"`
			Context map[string]string `json:"context"`
		} `json:"contexts"`
	}
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Clusters) != 1 || len(got.Users) != 1 || len(got.Contexts) != 1 {
		t.Fatalf("kubeconfig = %+v", got)
	}
	env := s.Env()
	cluster, user, context := got.Clusters[0], got.Users[0], got.Contexts[0]
	if want := "https://" + net.JoinHostPort(env["KUBERNETES_SERVICE_HOST"], env["KUBERNETES_SERVICE_PORT"]); cluster.Cluster.Server != want || !bytes.Equal(cluster.Cluster.CA, s.CA()) {
		t.Errorf("cluster = %s with %d bytes of CA, want %s and its own", cluster.Cluster.Server, len(cluster.Cluster.CA), want)
	}
	if user.User.Token != a.Token {
		t.Error("the user has another token than the account")
	}
	if got.Current != context.Name || context.Context["cluster"] != cluster.Name || context.Context["user"] != user.Name || context.Context["namespace"] != s.Namespace() {
		t.Errorf("context %s = %v, current %s", context.Name, context.Context, got.Current)
	}
}
