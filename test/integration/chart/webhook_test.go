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
	"strconv"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/util/yaml"

	"github.com/ravindu-rev/ruralz/internal/config/convert"
	"github.com/ravindu-rev/ruralz/internal/control/conversion"
	"github.com/ravindu-rev/ruralz/internal/control/deployment"
	"github.com/ravindu-rev/ruralz/internal/milestone"
)

// webhookName is the Service of the conversion webhook.
const webhookName = release + "-control-webhook"

// The templates of the chart that say whether its release serves something.
const (
	servesConversion  = "ruralz.conversionWebhook"
	servesMultiRegion = "ruralz.multiRegion"
)

// bindings are the values of a release that reads the objects of a namespace,
// without the cluster-scoped kinds.
const bindings = `control.config.crd={"bindings":[{"namespace":"shop-prod","environment":"prod"}]}`

// servedVersions returns the versions of ruralz.io that the release serves.
func servedVersions() []string {
	var out []string
	for _, v := range convert.DefaultFor(milestone.Released()).Served() {
		out = append(out, strings.TrimPrefix(v, "ruralz/"))
	}
	return out
}

// newestVersion returns the version of ruralz.io in which an author writes: the
// last one that is not deprecated.
func newestVersion() string {
	return strings.TrimPrefix(convert.DefaultFor(milestone.Released()).Newest(), "ruralz/")
}

// severalVersions reports whether the release serves more than one version of
// ruralz.io, and with it the conversion webhook.
func severalVersions() bool { return len(servedVersions()) > 1 }

// webhookChart copies the chart as that of a release with the conversion
// webhook, or of one without it. Both serve several Regions, which the values of
// a release of relays take.
func webhookChart(t testing.TB, on bool) string {
	t.Helper()
	return switchedChart(t, map[string]bool{servesConversion: on, servesMultiRegion: true})
}

// notServed is how the chart ends its refusal of a value that its release does
// not serve.
const notServed = "and this release does not serve it"

// multiRegionChart copies the chart as that of a release that serves what a
// deployment of several Regions takes, relays and a Control Store in PostgreSQL,
// or of one that does not.
func multiRegionChart(t testing.TB, on bool) string {
	t.Helper()
	return switchedChart(t, map[string]bool{servesMultiRegion: on})
}

// switchedChart copies the chart with each template of switches, which says
// whether its release serves something, turned on or off.
func switchedChart(t testing.TB, switches map[string]bool) string {
	t.Helper()
	dir := copyChart(t)
	file := filepath.Join(dir, "templates", "_helpers.tpl")
	b, err := os.ReadFile(file) //nolint:gosec // G304: the copy under t.TempDir.
	if err != nil {
		t.Fatal(err)
	}
	for template, on := range switches {
		body := ""
		if on {
			body = "true"
		}
		define := regexp.MustCompile(`(?s)(\{\{- define "` + regexp.QuoteMeta(template) + `" -\}\}\n).*?(\{\{- end \}\})`)
		if n := len(define.FindAll(b, -1)); n != 1 {
			t.Fatalf("the chart defines %s %d times", template, n)
		}
		b = define.ReplaceAll(b, []byte("${1}"+body+"\n${2}"))
	}
	if err := os.WriteFile(file, b, 0o600); err != nil { //nolint:gosec // G703: a file under t.TempDir.
		t.Fatal(err)
	}
	return dir
}

// documents returns the objects of a YAML file, such as ruralz-crds.yaml, each
// as JSON.
func documents(t *testing.T, name string) []string {
	t.Helper()
	f, err := os.Open(name) //nolint:gosec // G304: a file of the repository, or of make released.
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
		out = append(out, string(text))
	}
}

// definitionNames returns the names of the definitions of ruralz-crds.yaml,
// sorted.
func definitionNames(t *testing.T) []string {
	t.Helper()
	var names []string
	for _, text := range documents(t, crdsFile) {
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
// objects. A release of relays is the same with it and without it: the API
// server calls the webhook of replicas. TestCleanupJob holds the Job of an
// uninstall.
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
			if enabled && name != relayValues {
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

				// The names that a replica derives from its address, which its
				// certificates and the definitions hold, are the Services'.
				address := strings.NewReplacer("$(POD_NAME)", set.Name+"-0", "$(POD_NAMESPACE)", namespace).Replace(env(c)["RURALZ_ADVERTISE"])
				d, ok := deployment.Of(address)
				equal(t, "a replica at "+address+" is of a deployment of the chart", ok, true)
				equal(t, "its webhook's Service", d.Webhook(), deployment.Service{Namespace: s.Namespace, Name: s.Name})
				equal(t, "the Service of its API", d.API(), deployment.Service{Namespace: api.Namespace, Name: api.Name})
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
					if component(o) == componentCleanup {
						continue
					}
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

// TestCleanupJob holds the T4 row "Clean-up Job": helm uninstall runs it once
// the release is gone, with an account and rights of its own, and it takes the
// release's webhook out of the definitions that stay.
func TestCleanupJob(t *testing.T) {
	const name = release + "-control-cleanup"
	chart := webhookChart(t, true)
	m := renderChart(t, chart, "", "large", "--set-json", bindings)
	j := get[*batchv1.Job](t, m, name)
	spec := j.Spec.Template.Spec
	c := container(t, spec, "cleanup")
	t.Run("Helm creates its account first and deletes everything after it", func(t *testing.T) {
		weights := map[string]int{}
		for _, o := range m.objects {
			if component(o) != componentCleanup {
				continue
			}
			a := o.GetAnnotations()
			equal(t, kind(o)+": hook", a["helm.sh/hook"], "post-delete")
			equal(t, kind(o)+": delete policy", a["helm.sh/hook-delete-policy"], "before-hook-creation,hook-succeeded")
			weight, err := strconv.Atoi(a["helm.sh/hook-weight"])
			if err != nil {
				t.Errorf("%s: %v", kind(o), err)
			}
			weights[kind(o)] = weight
		}
		// Helm runs the hooks of one event by their weight.
		equal(t, "weights", weights, map[string]int{"ServiceAccount": -2, "ClusterRole": -2, "ClusterRoleBinding": -1, "Job": 0})
		equal(t, "account", spec.ServiceAccountName, name)
		for _, p := range pods(m) {
			if p.template.Spec.ServiceAccountName == name && p.owner != "Job "+name {
				t.Errorf("%s runs as the clean-up Job's account", p.owner)
			}
		}
	})
	t.Run("it ends while helm uninstall waits, and leaves the log of a failure", func(t *testing.T) {
		if deadline := *j.Spec.ActiveDeadlineSeconds; deadline >= 5*60 {
			t.Errorf("activeDeadlineSeconds is %d, and helm uninstall waits 5 minutes by default", deadline)
		}
		equal(t, "backoffLimit", *j.Spec.BackoffLimit, int32(2))
		equal(t, "restartPolicy", spec.RestartPolicy, corev1.RestartPolicyNever)
		equal(t, "ttlSecondsAfterFinished", *j.Spec.TTLSecondsAfterFinished, int32(24*60*60))
	})
	t.Run("it runs the image of the release", func(t *testing.T) {
		equal(t, "image", c.Image, container(t, get[*appsv1.StatefulSet](t, m, release+"-control").Spec.Template.Spec, "ruralz-control").Image)
	})
	t.Run("it looks for the webhook of the release in every definition", func(t *testing.T) {
		s := get[*corev1.Service](t, m, webhookName)
		equal(t, "command", c.Command, []string{"/usr/local/bin/ruralz-control-kube"})
		equal(t, "number of arguments", len(c.Args), 3)
		equal(t, "subcommand and Service", c.Args[:2], []string{"cleanup", "--service=" + s.Namespace + "/" + s.Name})
		names := strings.Split(strings.TrimPrefix(c.Args[2], "--definitions="), ",")
		slices.Sort(names)
		equal(t, "definitions", names, definitionNames(t))
	})
	t.Run("only a release that may name its webhook has it", func(t *testing.T) {
		with := func(args ...string) []string { return append([]string{"--set-json", bindings}, args...) }
		for _, tt := range []struct {
			name, chart string
			args        []string
			want        bool
		}{
			{"a release that reads objects", chart, with(), true},
			{"the values of an earlier chart, which lack the value", chart, with("--set", "control.cleanupJob=null"), true},
			{"turned off", chart, with("--set", "control.cleanupJob=false"), false},
			{"no objects to read", chart, nil, false},
			{"no conversion webhook", webhookChart(t, false), with(), false},
			{"no Ruralz Control", chart, with("--set", "control.enabled=false,nodes.config=/etc/ruralzd/files/bundle.yaml"), false},
		} {
			n := 0
			for _, o := range renderChart(t, tt.chart, "", "", tt.args...).objects {
				if component(o) == componentCleanup {
					n++
				}
			}
			equal(t, tt.name+": objects", n, map[bool]int{true: 4}[tt.want])
		}
	})
}

// TestConversionWebhookNotes holds what an install prints of the definitions
// to a release that reads objects and has the webhook: which file to apply and
// when, the Service that the definitions name, and who takes it out after an
// uninstall.
func TestConversionWebhookNotes(t *testing.T) {
	const heading = "CUSTOM RESOURCE DEFINITIONS"
	off, on := webhookChart(t, false), webhookChart(t, true)
	equal(t, "without the webhook", section(notesOf(t, off, "crd"), heading), "")
	equal(t, "without objects to read", section(notesOf(t, on, "defaults"), heading), "")
	for name, args := range map[string][]string{"with the clean-up Job": nil, "without the clean-up Job": {"--set", "control.cleanupJob=false"}} {
		all := notesOf(t, on, "crd", args...)
		text := section(all, heading)
		for _, want := range []string{
			"kubectl apply -f ruralz-crds.yaml\n", "ruralz control finalize", webhookName, "GET /api/v1/sources", "kubectl replace -f ruralz-crds.yaml\n",
		} {
			if !strings.Contains(text, want) {
				t.Errorf("%s: the notes lack %q:\n%s", name, want, text)
			}
		}
		equal(t, name+": the notes name the Job", strings.Contains(text, "the Job "+release+"-control-cleanup "), args == nil)
		for line := range strings.Lines(all) {
			if n := len(strings.TrimRight(line, "\n")); n > 90 {
				t.Errorf("%s: a line has %d characters: %s", name, n, line)
			}
		}
	}
}
