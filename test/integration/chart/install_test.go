// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package chart

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/ravindu-rev/ruralz/internal/testkit/apiserver"
	"github.com/ravindu-rev/ruralz/internal/testkit/binaries"
)

// What Kubernetes says to the operations of a release, which only its own API
// server can answer (docs/operations/01-deployment-topologies.md "Operating a
// release").

// identities returns the identity of each object of m that is there while the
// release is, so of none that a hook brings.
func identities(m manifest) []string {
	var out []string
	for _, o := range m.objects {
		if o.GetAnnotations()["helm.sh/hook"] != "" {
			continue
		}
		ns := o.GetNamespace()
		if ns == "" && !strings.HasPrefix(kind(o), "Cluster") {
			ns = namespace
		}
		out = append(out, identity(kind(o), ns, o.GetName()))
	}
	slices.Sort(out)
	return out
}

// added returns the objects of after that before does not hold, sorted, but the
// namespaces, which the operator creates, and the records that Helm keeps of a
// release.
func added(before, after map[string]string) []string {
	var out []string
	for _, id := range keys(after) {
		if _, ok := before[id]; !ok && !strings.HasPrefix(id, "Namespace ") && !strings.HasPrefix(id, identity("Secret", namespace, "sh.helm.release.v1.")) {
			out = append(out, id)
		}
	}
	return out
}

// holds fails t unless the cluster holds exactly the objects of want beside
// what it held before.
func holds(t *testing.T, when string, o *official, before map[string]string, want []string) {
	t.Helper()
	got := added(before, o.objects())
	for _, id := range got {
		if !slices.Contains(want, id) {
			t.Errorf("%s the cluster also holds %s", when, id)
		}
	}
	for _, id := range want {
		if !slices.Contains(got, id) {
			t.Errorf("%s the cluster does not hold %s", when, id)
		}
	}
}

// done is a Job of a hook that has nothing to do.
func done(*batchv1.Job) (code int, message string) { return 0, "" }

// TestKubernetesVersions holds the API servers of the suite to the chart: the
// oldest is of the first release of Kubernetes that the chart installs on.
func TestKubernetesVersions(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(chartDir, "Chart.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	versions, err := apiserver.Pinned()
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^kubeVersion: ">=([0-9.]+)-0"$`).FindSubmatch(b)
	if m == nil || string(m[1]) != versions[0] {
		t.Errorf("Chart.yaml says %q, and scripts/install-tools.sh pins %v, the oldest first", m, versions)
	}
	if len(versions) < 2 {
		t.Errorf("scripts/install-tools.sh pins %v, want the newest release beside the oldest", versions)
	}
}

// TestInstall installs the chart with every values file as Helm does, where the
// release's namespace enforces the restricted Pod Security Standard: the API
// server takes each object, and a pod of each template, without a warning. An
// upgrade with the same values changes no object, and an uninstall leaves none.
func TestInstall(t *testing.T) {
	webhook, regions := webhookChart(t, true), multiRegionChart(t, true)
	eachOfficial(t, func(t *testing.T, r apiserver.Release) {
		install := func(name, dir, values string, args ...string) {
			t.Run(name, func(t *testing.T) {
				o := shared(t, r)
				before := o.objects()
				m := o.install(dir, values, args...)
				holds(t, "after an install", o, before, identities(m))
				tried := metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}}
				for _, p := range pods(m) {
					if !p.hook {
						o.admit("pod", p.template, p.claims, tried)
					}
				}

				installed := o.objects()
				o.run("upgrade", dir, values, args...)
				holds(t, "after an upgrade", o, before, identities(m))
				upgraded := o.objects()
				for _, id := range identities(m) {
					equal(t, "the version of "+id+" after an upgrade with the same values", upgraded[id], installed[id])
				}

				o.uninstall(m, func(j *batchv1.Job) (int, string) {
					o.admit("pod", j.Spec.Template, nil, tried)
					return done(j)
				})
				holds(t, "after an uninstall", o, before, nil)
			})
		}
		for _, name := range valuesFiles(t) {
			install(name, chartOf(t, name), name)
		}
		install("crd, with the conversion webhook", webhook, "crd")
		install("defaults, with the postgres driver", regions, "defaults", onPostgres()...)
	})
}

// TestChangeDriver upgrades a release whose Control Store is on its volumes to
// one that keeps it in PostgreSQL: Kubernetes takes every change, the pods do not
// join any more, and the Service by which the replicas dialed each other has no
// port.
func TestChangeDriver(t *testing.T) {
	const set = release + "-control"
	chart := multiRegionChart(t, true)
	eachOfficial(t, func(t *testing.T, r apiserver.Release) {
		o := shared(t, r)
		before := o.objects()
		o.install(chart, "defaults")
		m := o.run("upgrade", chart, "defaults", onPostgres()...)
		holds(t, "after the upgrade", o, before, identities(m))
		peers, err := o.core.Services(namespace).Get(o.ctx, set+"-peers", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		equal(t, "ports of the headless Service", len(peers.Spec.Ports), 0)
		got, err := o.apps.StatefulSets(namespace).Get(o.ctx, set, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if slices.ContainsFunc(containers(got.Spec.Template.Spec), func(c corev1.Container) bool { return c.Name == "join" }) {
			t.Error("the pods still join")
		}
		o.uninstall(m, done)
		holds(t, "after an uninstall", o, before, nil)
	})
}

// TestUpgradeFromChart upgrades a release of the chart of the release before to
// this one with each of the values files that one was tested with: Kubernetes
// takes every change, so none is of a field that it never changes, and the
// cluster then holds the objects of this chart alone. Nobody installed what the
// release before refuses, since it does not serve it.
func TestUpgradeFromChart(t *testing.T) {
	before := os.Getenv(binaries.EnvReleasedDir)
	if before == "" {
		t.Skipf("%s names no chart of the previous release, which make released leaves there", binaries.EnvReleasedDir)
	}
	files, err := filepath.Glob(filepath.Join(before, "values", "*.yaml"))
	if err != nil || len(files) == 0 {
		t.Fatalf("%s holds no values file: %v", before, err)
	}
	eachOfficial(t, func(t *testing.T, r apiserver.Release) {
		for _, file := range files {
			t.Run(strings.TrimSuffix(filepath.Base(file), ".yaml"), func(t *testing.T) {
				released := filepath.Join(before, "chart")
				if _, errs, err := helm(t, "", arguments("template", released, "", "--values", file)...); err != nil && strings.Contains(errs, notServed) {
					t.Skipf("the release before refuses these values: %s", errs)
				}
				o := shared(t, r)
				had := o.objects()
				o.install(released, "", "--values", file)
				m := o.run("upgrade", chartDir, "", "--values", file)
				holds(t, "after the upgrade", o, had, identities(m))
				o.uninstall(m, done)
				holds(t, "after an uninstall", o, had, nil)
			})
		}
	})
}

// TestServeHTTP3 has a release serve HTTP/3, one that Helm 3 installed too: the
// server-side merge of Helm 4 adds the UDP port to the Nodes' Service, beside
// the TCP port of the same number, where a client-side one leaves it out.
func TestServeHTTP3(t *testing.T) {
	const values, http3 = "file-path", "nodes.http3=true"
	eachOfficial(t, func(t *testing.T, r apiserver.Release) {
		for _, before := range []string{"--server-side=true", "--server-side=false"} {
			t.Run("installed with "+before, func(t *testing.T) {
				o := shared(t, r)
				o.install(chartDir, values, before)
				protocols := func() []string {
					t.Helper()
					s, err := o.core.Services(namespace).Get(o.ctx, release+"-nodes", metav1.GetOptions{})
					if err != nil {
						t.Fatal(err)
					}
					var out []string
					for _, p := range s.Spec.Ports {
						if p.Port == 8443 {
							out = append(out, string(p.Protocol))
						}
					}
					slices.Sort(out)
					return out
				}
				equal(t, "protocols of 8443 before", protocols(), []string{"TCP"})
				if before == "--server-side=false" {
					o.run("upgrade", chartDir, values, "--set", http3)
					equal(t, "protocols of 8443 after a client-side merge", protocols(), []string{"TCP"})
				}
				o.run("upgrade", chartDir, values, "--set", http3, "--server-side=true")
				equal(t, "protocols of 8443", protocols(), []string{"TCP", "UDP"})
			})
		}
	})
}

// TestResizeVolume changes the size of the Nodes' volumes: Kubernetes never
// changes the claims of a StatefulSet, so the upgrade fails until the operator
// has deleted it, without its pods, and then creates it again.
func TestResizeVolume(t *testing.T) {
	const set, size = release + "-nodes", "20Gi"
	eachOfficial(t, func(t *testing.T, r apiserver.Release) {
		o := shared(t, r)
		o.install(chartDir, "defaults")
		resize := arguments("upgrade", chartDir, "defaults", "--set", "nodes.persistence.size="+size)
		if _, err := o.helm(resize...); err == nil || !strings.Contains(err.Error(), `StatefulSet.apps "`+set+`" is invalid`) {
			t.Fatalf("an upgrade changes the claims of a StatefulSet that exists: %v", err)
		}
		if _, err := o.kubectl("", "delete", "statefulset", set, "--namespace", namespace, "--cascade=orphan", "--wait=false"); err != nil {
			t.Fatal(err)
		}
		// The garbage collector of Kubernetes lets the pods go.
		sets := o.apps.StatefulSets(namespace)
		if _, err := sets.Patch(o.ctx, set, types.JSONPatchType, []byte(`[{"op":"remove","path":"/metadata/finalizers"}]`), metav1.PatchOptions{}); err != nil {
			t.Fatal(err)
		}
		m := o.run("upgrade", chartDir, "defaults", "--set", "nodes.persistence.size="+size)
		got, err := sets.Get(o.ctx, set, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		claim := got.Spec.VolumeClaimTemplates[0].Spec.Resources.Requests[corev1.ResourceStorage]
		equal(t, "the size of a volume", claim.String(), size)
		equal(t, "claims of the chart", len(got.Spec.VolumeClaimTemplates), len(get[*appsv1.StatefulSet](t, m, set).Spec.VolumeClaimTemplates))
	})
}

// TestStartOver makes a deployment of Ruralz Control anew beside Nodes that
// stay: an upgrade with the same values restores the scale that the operator
// set to zero, and creates the bootstrap Job and its Secret, which they deleted,
// with another credential.
func TestStartOver(t *testing.T) {
	const set, secret = release + "-control", release + "-control-bootstrap"
	eachOfficial(t, func(t *testing.T, r apiserver.Release) {
		o := shared(t, r)
		m := o.install(chartDir, "defaults")
		credential, _ := o.Data("secrets", secret)
		bootstrap := job(t, m).Name
		for _, args := range [][]string{
			{"scale", "statefulset", set, "--replicas=0"}, {"delete", "job", bootstrap, "--cascade=background"}, {"delete", "secret", secret},
		} {
			if _, err := o.kubectl("", append(args, "--namespace", namespace)...); err != nil {
				t.Fatal(err)
			}
		}
		o.run("upgrade", chartDir, "defaults")
		got, err := o.apps.StatefulSets(namespace).Get(o.ctx, set, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		equal(t, "replicas", *got.Spec.Replicas, *get[*appsv1.StatefulSet](t, m, set).Spec.Replicas)
		if _, err := o.batch.Jobs(namespace).Get(o.ctx, bootstrap, metav1.GetOptions{}); err != nil {
			t.Error(err)
		}
		if again, ok := o.Data("secrets", secret); !ok || again["credential"] == credential["credential"] {
			t.Error("the new deployment has no bootstrap credential of its own")
		}
	})
}
