// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package chart

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/util/yaml"

	"github.com/ravindu-rev/ruralz/internal/config/convert"
	"github.com/ravindu-rev/ruralz/internal/control/conversion"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/testkit/kubeapi"
)

// webhookName is the Service of the conversion webhook.
const webhookName = release + "-control-webhook"

// bindings are the values of a release that reads the objects of a namespace,
// without the cluster-scoped kinds.
const bindings = `control.config.crd={"bindings":[{"namespace":"shop-prod","environment":"prod"}]}`

// severalVersions reports whether the release serves more than one version of
// ruralz.io, and with it the conversion webhook.
func severalVersions() bool { return len(convert.DefaultFor(milestone.Released()).Served()) > 1 }

// webhookChart copies the chart as that of a release with the conversion
// webhook, or of one without it.
func webhookChart(t *testing.T, on bool) string {
	t.Helper()
	dir := copyChart(t)
	file := filepath.Join(dir, "templates", "_helpers.tpl")
	b, err := os.ReadFile(file) //nolint:gosec // G304: the copy under t.TempDir.
	if err != nil {
		t.Fatal(err)
	}
	body := ""
	if on {
		body = "true"
	}
	define := regexp.MustCompile(`(?s)(\{\{- define "ruralz\.conversionWebhook" -\}\}\n).*?(\{\{- end \}\})`)
	if n := len(define.FindAll(b, -1)); n != 1 {
		t.Fatalf("the chart defines ruralz.conversionWebhook %d times", n)
	}
	b = define.ReplaceAll(b, []byte("${1}"+body+"\n${2}"))
	if err := os.WriteFile(file, b, 0o600); err != nil { //nolint:gosec // G703: a file under t.TempDir.
		t.Fatal(err)
	}
	return dir
}

// definitions returns the CustomResourceDefinitions of ruralz-crds.yaml as the
// file of a release that serves these versions has them, the first one stored.
func definitions(t *testing.T, versions ...string) []string {
	t.Helper()
	f, err := os.Open("../../../deploy/crds/ruralz-crds.yaml")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	docs := yaml.NewYAMLReader(bufio.NewReader(f))
	var out []string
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
		text, err := yaml.ToJSON(doc)
		if err != nil {
			t.Fatal(err)
		}
		definition, err := kubeapi.InVersions(string(text), versions...)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, definition)
	}
}

// definitionNames returns the names of the definitions of ruralz-crds.yaml,
// sorted.
func definitionNames(t *testing.T) []string {
	t.Helper()
	var names []string
	for _, text := range definitions(t, "v1alpha1") {
		var o struct{ Metadata struct{ Name string } }
		if err := json.Unmarshal([]byte(text), &o); err != nil {
			t.Fatal(err)
		}
		names = append(names, o.Metadata.Name)
	}
	slices.Sort(names)
	return names
}

// TestConversionWebhookOfTheRelease holds the chart to the release it is of:
// it has the conversion webhook from the release on that serves a second
// version of ruralz.io, whose ruralz-control answers on 8093, and not before.
func TestConversionWebhookOfTheRelease(t *testing.T) {
	_, has := find[*corev1.Service](render(t, "defaults"), webhookName)
	if serves := severalVersions(); has != serves {
		t.Errorf("the chart has the conversion webhook: %t, and its release serves several versions of ruralz.io: %t: ruralz.conversionWebhook of templates/_helpers.tpl says which", has, serves)
	}
}

// TestConversionWebhook holds what the conversion webhook brings to the chart,
// and that nothing else changes with it: a Service that leads to the port 8093
// of the replicas that are ready, and the right to read and change the ten
// definitions of ruralz-crds.yaml by their names, for a release that reads
// objects.
func TestConversionWebhook(t *testing.T) {
	off, on := webhookChart(t, false), webhookChart(t, true)
	cases := map[string][]string{"objects without the cluster-scoped kinds": {"--set-json", bindings}}
	for _, name := range valuesFiles(t) {
		cases[name] = nil
	}
	definition := rbacv1.PolicyRule{Verbs: []string{"get", "patch"}, APIGroups: []string{"apiextensions.k8s.io"}, Resources: []string{"customresourcedefinitions"}, ResourceNames: definitionNames(t)}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			values := name
			if args != nil {
				values = ""
			}
			before, after := renderChart(t, off, "", values, args...), renderChart(t, on, "", values, args...)
			set, enabled := find[*appsv1.StatefulSet](after, release+"-control")
			reads := name == "crd" || args != nil
			equal(t, "Ruralz Control is enabled", enabled, !slices.Contains([]string{"nodes-only", "file-oci", "file-path"}, name))
			if enabled {
				s := get[*corev1.Service](t, after, webhookName)
				api := get[*corev1.Service](t, after, release+"-control-api")
				equal(t, "labels", s.Labels, api.Labels)
				equal(t, "type", s.Spec.Type, corev1.ServiceTypeClusterIP)
				equal(t, "selector", s.Spec.Selector, selector(componentControl))
				// The API server reaches ready replicas alone, so none that is
				// stopping.
				equal(t, "publishNotReadyAddresses", s.Spec.PublishNotReadyAddresses, false)
				equal(t, "headless", s.Spec.ClusterIP, "")
				if len(s.Spec.Ports) != 1 || s.Spec.Ports[0].Port != conversion.Port {
					t.Errorf("ports %+v, want %d alone", s.Spec.Ports, conversion.Port)
				}
				c := container(t, set.Spec.Template.Spec, "ruralz-control")
				equal(t, "pod port", targetPort(t, c, s.Spec.Ports[0].TargetPort), int32(conversion.Port))

				// The name that a replica derives from its address, which its
				// certificate and the definitions hold, is the Service's.
				address := strings.NewReplacer("$(POD_NAME)", set.Name+"-0", "$(POD_NAMESPACE)", namespace).Replace(env(c)["RURALZ_ADVERTISE"])
				got, ok := conversion.ServiceOf(address)
				equal(t, "Service of a replica at "+address, got, conversion.Service{Namespace: s.Namespace, Name: s.Name})
				equal(t, "a replica of the chart has a Service", ok, true)
			}
			role, named := find[*rbacv1.ClusterRole](after, namespace+"-"+release+"-control-crds")
			equal(t, "a release that reads objects may name the webhook", named, reads)
			if named {
				binding := get[*rbacv1.ClusterRoleBinding](t, after, role.Name)
				equal(t, "role", binding.RoleRef, rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: role.Name})
				equal(t, "subjects", binding.Subjects, []rbacv1.Subject{{Kind: "ServiceAccount", Name: set.Spec.Template.Spec.ServiceAccountName, Namespace: namespace}})
				equal(t, "a pod has a token for it", *set.Spec.Template.Spec.AutomountServiceAccountToken, true)
				last := role.Rules[len(role.Rules)-1]
				slices.Sort(last.ResourceNames)
				equal(t, "the last rule", last, definition)
			}

			// Without them the two charts are one.
			rest := func(m manifest) map[string]string {
				out := map[string]string{}
				for _, o := range m.objects {
					switch o := o.(type) {
					case *corev1.Service:
						if o.Name == webhookName {
							continue
						}
					case *corev1.Secret:
						delete(o.Data, "credential")
					case *appsv1.StatefulSet:
						for i, c := range o.Spec.Template.Spec.Containers {
							o.Spec.Template.Spec.Containers[i].Ports = slices.DeleteFunc(c.Ports, func(p corev1.ContainerPort) bool { return p.Name == "webhook" })
						}
					case *rbacv1.ClusterRole:
						o.Rules = slices.DeleteFunc(o.Rules, func(r rbacv1.PolicyRule) bool { return slices.Contains(r.Resources, definition.Resources[0]) })
						if len(o.Rules) == 0 {
							continue
						}
					case *rbacv1.ClusterRoleBinding:
						if args != nil {
							continue
						}
					}
					out[kind(o)+" "+o.GetNamespace()+"/"+o.GetName()] = canonical(t, o)
				}
				return out
			}
			a, b := rest(before), rest(after)
			equal(t, "objects", keys(b), keys(a))
			for id := range a {
				if a[id] != b[id] {
					t.Errorf("%s is\n%s\nand without the webhook\n%s", id, b[id], a[id])
				}
			}
		})
	}
}

// TestConversionWebhookNotes holds what an install prints of the definitions
// to a release that reads objects and has the webhook: which file to apply and
// when, the Service that the definitions name, and what an uninstall leaves.
func TestConversionWebhookNotes(t *testing.T) {
	const heading = "CUSTOM RESOURCE DEFINITIONS"
	off, on := webhookChart(t, false), webhookChart(t, true)
	equal(t, "without the webhook", section(notesOf(t, off, "crd"), heading), "")
	equal(t, "without objects to read", section(notesOf(t, on, "defaults"), heading), "")
	all := notesOf(t, on, "crd")
	text := section(all, heading)
	for _, want := range []string{
		"kubectl apply -f ruralz-crds.yaml\n", "ruralz control finalize", webhookName, "GET /api/v1/sources", "kubectl replace -f ruralz-crds.yaml\n",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("the notes lack %q:\n%s", want, text)
		}
	}
	for line := range strings.Lines(all) {
		if n := len(strings.TrimRight(line, "\n")); n > 90 {
			t.Errorf("a line has %d characters: %s", n, line)
		}
	}
}
