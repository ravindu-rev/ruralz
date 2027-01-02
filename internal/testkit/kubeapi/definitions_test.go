// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package kubeapi

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
)

const routes = "routes.ruralz.io"

// routesText is the definition of Routes as a file holds it, with its
// versions, of which the first one is stored, and more members of its spec.
func routesText(more string, versions ...string) string {
	var list []string
	for i, v := range versions {
		storage := "false"
		if i == 0 {
			storage = "true"
		}
		list = append(list, `{"name":"`+v+`","served":true,"storage":`+storage+`,"schema":{"openAPIV3Schema":{"type":"object"}}}`)
	}
	return `{"apiVersion":"apiextensions.k8s.io/v1","kind":"CustomResourceDefinition","metadata":{"name":"routes.ruralz.io","labels":{"app":"ruralz"}},` +
		`"spec":{"group":"ruralz.io","names":{"kind":"Route","plural":"routes"},"scope":"Namespaced","versions":[` + strings.Join(list, ",") + `]` + more + `}}`
}

// The files of a release with one version, of one with two, and of the next
// one, which stores the objects in the other version.
func oneVersion() string  { return routesText(`,"conversion":{"strategy":"None"}`, "v1alpha1") }
func twoVersions() string { return routesText("", "v1alpha1", "v1beta1") }
func nextVersions() string {
	return strings.NewReplacer(`"storage":true`, `"storage":false`, `"storage":false`, `"storage":true`).Replace(twoVersions())
}

// stanza is a spec.conversion that names a webhook.
func stanza(t *testing.T, service string, ca []byte) map[string]any {
	t.Helper()
	o, err := decode([]byte(`{"strategy":"Webhook","webhook":{"clientConfig":{"service":{"namespace":"gateways","name":"` + service +
		`","path":"/convert","port":8093},"caBundle":"` + base64.StdEncoding.EncodeToString(ca) + `"},"conversionReviewVersions":["v1"]}}`))
	if err != nil {
		t.Fatal(err)
	}
	return o
}

func newCA(t *testing.T) *pki.CA {
	t.Helper()
	ca, err := pki.NewCA(pki.CAOptions{CommonName: "Server CA"})
	if err != nil {
		t.Fatal(err)
	}
	return ca
}

func define(t *testing.T, s *Server, how How, text string) {
	t.Helper()
	if err := s.Define("kubectl", how, text); err != nil {
		t.Fatal(err)
	}
}

// conversionOf returns the spec.conversion of the Routes' definition as text,
// and its resourceVersion.
func conversionOf(t *testing.T, s *Server) (conversion, version string) {
	t.Helper()
	o, ok := s.Definition(routes)
	if !ok {
		t.Fatal("no definition of Routes")
	}
	return at(o, "spec", "conversion"), at(o, "metadata", "resourceVersion")
}

// convertBy applies a spec.conversion to the Routes' definition as a client of
// the API does.
func (c *client) convertBy(t *testing.T, manager, query, version string, conversion any) (int, map[string]any) {
	t.Helper()
	meta := map[string]any{"name": routes}
	if version != "" {
		meta["resourceVersion"] = version
	}
	return c.send(http.MethodPatch, "/apis/apiextensions.k8s.io/v1/customresourcedefinitions/"+routes+"?fieldManager="+manager+query, "application/apply-patch+yaml",
		map[string]any{"apiVersion": "apiextensions.k8s.io/v1", "kind": "CustomResourceDefinition", "metadata": meta, "spec": map[string]any{"conversion": conversion}})
}

// A definition gets the versions of another release: each has the schema and
// the rest of what the first one says, but that it is deprecated, which each
// says of itself and none that is alone, and only one that is alone says that
// its objects do not convert.
func TestInVersions(t *testing.T) {
	old := func(text string) string {
		return strings.Replace(text, `"name":"v1alpha1",`, `"name":"v1alpha1","deprecated":true,"deprecationWarning":"use v1beta1",`, 1)
	}
	both := []string{"v1alpha1", "v1beta1"}
	for _, tc := range []struct {
		name, definition, stored string
		versions                 []string
		want                     string
	}{
		{"one more version", oneVersion(), "v1alpha1", both, twoVersions()},
		{"one version", twoVersions(), "v1alpha1", []string{"v1alpha1"}, oneVersion()},
		{"one version of a later release", nextVersions(), "v1alpha1", []string{"v1alpha1"}, oneVersion()},
		{"another storage version", twoVersions(), "v1beta1", both, nextVersions()},
		{"another order", nextVersions(), "v1beta1", []string{"v1beta1", "v1alpha1"}, routesText("", "v1beta1", "v1alpha1")},
		{"a deprecated version", old(twoVersions()), "v1alpha1", both, old(twoVersions())},
		{"a deprecated version that is no longer stored", old(twoVersions()), "v1beta1", both, old(nextVersions())},
		{"a deprecated version alone", old(twoVersions()), "v1alpha1", []string{"v1alpha1"}, oneVersion()},
		{"no version left", oneVersion(), "v1alpha1", nil, ""},
		{"a storage version that is none of them", twoVersions(), "v1beta1", []string{"v1alpha1"}, ""},
		{"none to begin with", `{"spec":{}}`, "v1alpha1", []string{"v1alpha1"}, ""},
		{"no definition", `[]`, "v1alpha1", []string{"v1alpha1"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := InVersions(tc.definition, tc.stored, tc.versions...)
			if tc.want == "" {
				if err == nil {
					t.Errorf("InVersions = %s, want an error", got)
				}
				return
			}
			want, errWant := decode([]byte(tc.want))
			o, errGot := decode([]byte(got))
			if err != nil || errWant != nil || errGot != nil || !equal(o, want) {
				t.Errorf("InVersions = %s, %v, want %s", got, err, tc.want)
			}
		})
	}
}

// The definitions decide which versions are served and which one is stored,
// and the API server fills in what a file leaves out.
func TestDefine(t *testing.T) {
	s := newServer(t)
	c := newClient(t, s, s.Account("control", All()).Token)
	if code, _ := c.do(http.MethodGet, routesOfShop, nil); code != http.StatusNotFound {
		t.Errorf("Routes without a definition = %d, want 404", code)
	}
	define(t, s, ClientSide, twoVersions())
	conversion, version := conversionOf(t, s)
	if conversion != `{"strategy":"None"}` {
		t.Errorf("spec.conversion = %s, want the default", conversion)
	}
	o, _ := s.Definition(routes)
	if got := at(o, "status", "storedVersions"); got != `["v1alpha1"]` || at(o, "metadata", "generation") != "1" {
		t.Errorf("storedVersions = %s at generation %s", got, at(o, "metadata", "generation"))
	}
	for _, v := range []string{"v1alpha1", "v1beta1"} {
		if code, out := c.do(http.MethodGet, "/apis/ruralz.io/"+v+"/namespaces/shop/routes", nil); code != http.StatusOK || out["apiVersion"] != "ruralz.io/"+v {
			t.Errorf("Routes in %s = %d %v", v, code, out)
		}
	}
	// The newest version is the one a client without a preference gets.
	if _, out := c.do(http.MethodGet, "/apis", nil); !strings.Contains(at(out, "groups"), `"name":"ruralz.io","preferredVersion":{"groupVersion":"ruralz.io/v1beta1","version":"v1beta1"}`) {
		t.Errorf("groups = %s", at(out, "groups"))
	}
	// The same file again changes nothing.
	define(t, s, ClientSide, twoVersions())
	if _, again := conversionOf(t, s); again != version {
		t.Errorf("a file that is applied again changes the definition: %s, then %s", version, again)
	}
	apply(t, s, "kubectl", "shop", routeText("a", "", `{}`))
	s.Undefine(routes)
	if _, ok := s.Definition(routes); ok {
		t.Error("a deleted definition is there")
	}
	define(t, s, ServerSide, twoVersions())
	if o, _ := s.Definition(routes); at(o, "metadata", "name") != routes || at(o, "metadata", "annotations") != "null" {
		t.Errorf("the metadata of a definition that is applied on the server = %s", at(o, "metadata"))
	}
	s.Undefine(routes)
	define(t, s, ClientSide, oneVersion())
	if _, ok := s.Custom("routes", "shop", "a"); ok {
		t.Error("an object outlives its definition")
	}
	if code, _ := c.do(http.MethodGet, "/apis/ruralz.io/v1beta1/namespaces/shop/routes", nil); code != http.StatusNotFound {
		t.Errorf("a version that is not served = %d, want 404", code)
	}
}

// What kubectl makes of a definition whose conversion another client wrote:
// the file that leaves it out leaves it alone, one that says None is refused,
// as the API server takes no webhook beside None, and only a replace, or a
// client that owns the webhook, takes it out.
func TestDefineOverAStanza(t *testing.T) {
	ca := newCA(t)
	for name, tc := range map[string]struct {
		file string
		how  How
		want string
	}{
		"the same file":                {twoVersions(), ClientSide, ""},
		"the same file, server side":   {twoVersions(), ServerSide, ""},
		"an older file":                {oneVersion(), ClientSide, `CustomResourceDefinition.apiextensions.k8s.io "routes.ruralz.io" is invalid: [spec.conversion.webhookClientConfig: Forbidden: should not be set when strategy is not set to Webhook, spec.conversion.conversionReviewVersions: Forbidden: should not be set when strategy is not set to Webhook]`},
		"an older file, server side":   {oneVersion(), ServerSide, `Apply failed with 1 conflict: conflict with "leader" using apiextensions.k8s.io/v1: .spec.conversion.strategy`},
		"an older file with its force": {oneVersion(), Forced, "spec.conversion.webhookClientConfig: Forbidden: should not be set when strategy is not set to Webhook"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newServer(t)
			c := newClient(t, s, s.Account("control", All()).Token)
			// The definition was made by the older release, and moved.
			first := ClientSide
			if tc.how != ClientSide {
				first = ServerSide
			}
			define(t, s, first, oneVersion())
			define(t, s, first, twoVersions())
			if code, out := c.convertBy(t, "leader", "&force=true", "", stanza(t, "webhook", ca.CertPEM)); code != http.StatusOK {
				t.Fatalf("the leader's apply = %d %v", code, out)
			}
			before, _ := s.Definition(routes)
			err := s.Define("kubectl", tc.how, tc.file)
			after, _ := s.Definition(routes)
			if tc.want == "" {
				if err != nil || at(before, "spec") != at(after, "spec") {
					t.Errorf("error %v, spec\n%s\nwas\n%s", err, at(after, "spec"), at(before, "spec"))
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) || !equal(before, after) {
				t.Errorf("error = %v\nwant    %s", err, tc.want)
			}
			define(t, s, Replace, oneVersion())
			if got, _ := conversionOf(t, s); got != `{"strategy":"None"}` {
				t.Errorf("spec.conversion after a replace = %s", got)
			}
			if o, _ := s.Definition(routes); at(o, "status", "storedVersions") != `["v1alpha1"]` || at(o, "metadata", "uid") != at(before, "metadata", "uid") {
				t.Error("a replace makes another definition")
			}
		})
	}
	// The file of the release with two versions takes the None of the older
	// one's away with the webhook that somebody put beside it.
	s := newServer(t)
	define(t, s, ClientSide, oneVersion())
	define(t, s, ClientSide, twoVersions())
	if got, _ := conversionOf(t, s); got != `{"strategy":"None"}` {
		t.Errorf("spec.conversion after the newer file = %s", got)
	}
}

// A client of the API owns what it applied and nothing else: it takes a field
// of another only with force, writes nothing when nothing changes, is held to
// the resourceVersion it names, and takes its webhook out by applying None.
func TestDefinitionServerSideApply(t *testing.T) {
	ca := newCA(t)
	s := newServer(t)
	c := newClient(t, s, s.Account("control", Rule{Resource: Definitions, Verbs: []string{"get", "patch"}, Names: []string{routes}}).Token)
	define(t, s, ClientSide, twoVersions())
	want := stanza(t, "webhook", ca.CertPEM)
	if code, out := c.convertBy(t, "leader", "", "", want); code != http.StatusConflict || !strings.Contains(at(out, "message"), `conflict with "kubectl" using apiextensions.k8s.io/v1: .spec.conversion.strategy`) {
		t.Errorf("an apply over the default = %d %v, want 409", code, out)
	}
	_, version := conversionOf(t, s)
	if code, _ := c.convertBy(t, "leader", "&force=true", version+"0", want); code != http.StatusConflict {
		t.Errorf("an apply to another resourceVersion = %d, want 409", code)
	}
	code, out := c.convertBy(t, "leader", "&force=true", version, want)
	if code != http.StatusOK || at(out, "metadata", "generation") != "2" || !equal(field(out, "spec")["conversion"], want) {
		t.Fatalf("apply = %d %v", code, out)
	}
	if at(out, "metadata", "name") != routes || at(out, "metadata", "labels") != `{"app":"ruralz"}` || at(out, "metadata", "uid") != "definition-uid-"+routes {
		t.Errorf("the metadata after an apply = %s", at(out, "metadata"))
	}
	if got := at(out, "metadata", "managedFields"); !strings.Contains(got, `"f:strategy":{}`) || strings.Count(got, `"f:strategy":{}`) != 1 {
		t.Errorf("the strategy has not one owner: %s", got)
	}
	_, version = conversionOf(t, s)
	if code, _ := c.convertBy(t, "leader", "&force=true", version, want); code != http.StatusOK {
		t.Errorf("the same apply = %d", code)
	}
	if _, again := conversionOf(t, s); again != version {
		t.Error("an apply that changes nothing writes the definition")
	}
	if code, out := c.convertBy(t, "leader", "&force=true", version, map[string]any{"strategy": "None"}); code != http.StatusOK || at(out, "spec", "conversion") != `{"strategy":"None"}` {
		t.Errorf("an apply of None = %d %s", code, at(out, "spec", "conversion"))
	}
	// One that another manager applied too stays, and None beside it is
	// invalid.
	for _, manager := range []string{"another", "leader"} {
		if code, out := c.convertBy(t, manager, "&force=true", "", want); code != http.StatusOK {
			t.Fatalf("apply by %s = %d %v", manager, code, out)
		}
	}
	if code, out := c.convertBy(t, "leader", "&force=true", "", map[string]any{"strategy": "None"}); code != http.StatusUnprocessableEntity || !strings.Contains(at(out, "message"), "should not be set when strategy is not set to Webhook") {
		t.Errorf("an apply of None beside a webhook of two managers = %d %v, want 422", code, out)
	}
	for name, tc := range map[string]struct {
		method, path string
		body         any
		code         int
	}{
		"get":           {http.MethodGet, routes, nil, 200},
		"another":       {http.MethodGet, "policies.ruralz.io", nil, 403},
		"replace":       {http.MethodPut, routes, map[string]any{}, 405},
		"no manager":    {http.MethodPatch, routes, map[string]any{}, 422},
		"another name":  {http.MethodPatch, routes + "?fieldManager=x", map[string]any{"metadata": map[string]any{"name": "a"}}, 400},
		"another thing": {http.MethodPatch, routes + "?fieldManager=x", map[string]any{"metadata": map[string]any{"name": routes}}, 400},
	} {
		if code, out := c.send(tc.method, "/apis/apiextensions.k8s.io/v1/customresourcedefinitions/"+tc.path, "application/apply-patch+yaml", tc.body); code != tc.code {
			t.Errorf("%s = %d %v, want %d", name, code, out, tc.code)
		}
	}
}

// A merge patch sets what it says and takes out what it says is null, whoever
// owns it, and is held to the resourceVersion it names. Its manager is the
// client's own name unless it says another.
func TestDefinitionMergePatch(t *testing.T) {
	s := newServer(t)
	c := newClient(t, s, s.Account("control", All()).Token)
	define(t, s, ClientSide, twoVersions())
	for _, manager := range []string{"leader", "another"} {
		if code, out := c.convertBy(t, manager, "&force=true", "", stanza(t, "webhook", newCA(t).CertPEM)); code != http.StatusOK {
			t.Fatalf("apply by %s = %d %v", manager, code, out)
		}
	}
	before, _ := s.Definition(routes)
	patch := func(path, contentType, version string, conversion any) (int, map[string]any) {
		body := map[string]any{"spec": map[string]any{"conversion": conversion}}
		if version != "" {
			body["metadata"] = map[string]any{"resourceVersion": version}
		}
		return c.send(http.MethodPatch, "/apis/apiextensions.k8s.io/v1/customresourcedefinitions/"+path, contentType, body)
	}
	const merge = "application/merge-patch+json"
	version := at(before, "metadata", "resourceVersion")
	for name, tc := range map[string]struct {
		path, contentType, version string
		conversion                 any
		code                       int
	}{
		"None with the webhook": {routes, merge, "", map[string]any{"strategy": "None"}, 422},
		"another version":       {routes, merge, "1", map[string]any{"strategy": "None", "webhook": nil}, 409},
		"another definition":    {"roads.ruralz.io", merge, "", map[string]any{"strategy": "None"}, 404},
		"another patch":         {routes, "application/json-patch+json", "", map[string]any{"strategy": "None"}, 415},
	} {
		if code, out := patch(tc.path, tc.contentType, tc.version, tc.conversion); code != tc.code {
			t.Errorf("%s = %d %v, want %d", name, code, out, tc.code)
		}
	}
	if after, _ := s.Definition(routes); !equal(before, after) {
		t.Errorf("a refused patch leaves\n%v\nof\n%v", after, before)
	}
	code, out := patch(routes, merge, version, map[string]any{"strategy": "None", "webhook": nil})
	if code != http.StatusOK || at(out, "spec", "conversion") != `{"strategy":"None"}` || at(out, "spec", "versions") != at(before, "spec", "versions") || at(out, "metadata", "generation") != "4" {
		t.Errorf("a patch that takes the webhook out = %d %v", code, out)
	}
	// The one that wrote None is its only owner, and nobody owns the webhook.
	if got := at(out, "metadata", "managedFields"); strings.Contains(got, "f:webhook") || strings.Count(got, `"f:conversion":{"f:strategy":{}}`) != 1 || !strings.Contains(got, `"manager":"Go-http-client","operation":"Update"`) {
		t.Errorf("managedFields = %s", got)
	}
	if err := s.Define("kubectl", Merge, `{"apiVersion":"apiextensions.k8s.io/v1","kind":"CustomResourceDefinition","metadata":{"name":"routes.ruralz.io","labels":{"app":null,"of":"kubectl"}}}`); err != nil {
		t.Fatal(err)
	}
	if o, _ := s.Definition(routes); at(o, "metadata", "labels") != `{"of":"kubectl"}` || at(o, "spec") != at(out, "spec") {
		t.Errorf("after a patch of kubectl the labels are %s", at(o, "metadata", "labels"))
	}
}

// send sends one request with a content type.
func (c *client) send(method, path, contentType string, body any) (int, map[string]any) {
	c.t.Helper()
	b, err := json.Marshal(body)
	if err != nil {
		c.t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(c.t.Context(), method, c.root+path, strings.NewReader(string(b)))
	if err != nil {
		c.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+c.tok)
	req.Header.Set("Content-Type", contentType)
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

// The API server refuses a definition that contradicts itself.
func TestDefinitionValidation(t *testing.T) {
	ca := base64.StdEncoding.EncodeToString(newCA(t).CertPEM)
	hook := func(client, versions string) string {
		return `,"conversion":{"strategy":"Webhook","webhook":{"clientConfig":{` + client + `},"conversionReviewVersions":[` + versions + `]}}`
	}
	service := `"service":{"namespace":"gateways","name":"webhook","path":"/convert","port":8093}`
	for name, tc := range map[string]struct{ text, want string }{
		"a webhook":               {routesText(hook(service+`,"caBundle":"`+ca+`"`, `"v1"`), "v1alpha1", "v1beta1"), ""},
		"a webhook at a URL":      {routesText(hook(`"url":"https://h.test/convert"`, `"v2","v1"`), "v1alpha1"), ""},
		"both":                    {routesText(hook(service+`,"url":"https://h.test/convert"`, `"v1"`), "v1alpha1"), "exactly one of url or service is required"},
		"neither":                 {routesText(hook(``, `"v1"`), "v1alpha1"), "exactly one of url or service is required"},
		"no client":               {routesText(`,"conversion":{"strategy":"Webhook"}`, "v1alpha1"), "required when strategy is set to Webhook"},
		"a path without a slash":  {routesText(hook(strings.Replace(service, "/convert", "convert", 1), `"v1"`), "v1alpha1"), "a path that starts with a '/'"},
		"a bundle that is none":   {routesText(hook(service+`,"caBundle":"aGVsbG8="`, `"v1"`), "v1alpha1"), "unable to load root certificates"},
		"no review version":       {routesText(hook(service, ``), "v1alpha1"), "conversionReviewVersions: Required value"},
		"another review version":  {routesText(hook(service, `"v7"`), "v1alpha1"), "must include at least one of v1, v1beta1"},
		"another strategy":        {routesText(`,"conversion":{"strategy":"Later"}`, "v1alpha1"), `Unsupported value: "Later"`},
		"None with a webhook":     {routesText(strings.Replace(hook(service, `"v1"`), `"Webhook"`, `"None"`, 1), "v1alpha1"), "should not be set when strategy is not set to Webhook"},
		"two versions of a name":  {routesText("", "v1alpha1", "v1alpha1"), "must be unique"},
		"no version":              {routesText(""), "exactly one version marked as storage version"},
		"another name":            {strings.Replace(oneVersion(), "routes.ruralz.io", "route.ruralz.io", 1), "must be spec.names.plural"},
		"another kind of object":  {strings.Replace(oneVersion(), `"kind":"CustomResourceDefinition"`, `"kind":"Route"`, 1), "the object is no CustomResourceDefinition"},
		"a version of which some": {routesText("", "v1beta1", "v1alpha1"), ""},
	} {
		t.Run(name, func(t *testing.T) {
			s := newServer(t)
			err := s.Define("kubectl", ClientSide, tc.text)
			if (tc.want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), tc.want)) {
				t.Errorf("error = %v, want %q", err, tc.want)
			}
		})
	}
	// A version of which objects may be stored stays.
	s := newServer(t)
	define(t, s, ClientSide, twoVersions())
	define(t, s, ClientSide, nextVersions())
	if o, _ := s.Definition(routes); at(o, "status", "storedVersions") != `["v1alpha1","v1beta1"]` {
		t.Errorf("storedVersions = %s", at(o, "status", "storedVersions"))
	}
	if err := s.Define("kubectl", ClientSide, routesText("", "v1beta1")); err == nil || !strings.Contains(err.Error(), `status.storedVersions[0]: Invalid value: "v1alpha1": must appear in spec.versions`) {
		t.Errorf("a stored version is dropped: %v", err)
	}
	if err := s.Define("kubectl", Replace, strings.ReplaceAll(oneVersion(), "routes", "roads")); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Errorf("a replace of no definition = %v", err)
	}
}
