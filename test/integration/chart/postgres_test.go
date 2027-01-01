// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package chart

import (
	"regexp"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"

	"github.com/ravindu-rev/ruralz/internal/control/deployment"
	"github.com/ravindu-rev/ruralz/internal/milestone"
)

// A release whose Control Store is in PostgreSQL
// (docs/operations/01-deployment-topologies.md "Control Store in PostgreSQL").

// databaseURL is the file with the connection string of the database.
const databaseURL = "/etc/ruralz/files/database-url"

// postgresChart copies the chart as that of a release that serves the postgres
// driver, or of one that does not.
func postgresChart(t *testing.T, on bool) string {
	t.Helper()
	return switchedChart(t, "ruralz.postgresDriver", on)
}

// onPostgres returns the Helm arguments of a release whose Control Store is in
// PostgreSQL, with more of them.
func onPostgres(args ...string) []string {
	return append([]string{"--set", "control.config.controlStore.driver=postgres,control.config.controlStore.postgres.urlFile=" + databaseURL}, args...)
}

// renderPostgres renders the chart with the values file name for a Control Store
// in PostgreSQL.
func renderPostgres(t *testing.T, name string, args ...string) manifest {
	t.Helper()
	return renderChart(t, postgresChart(t, true), "", name, onPostgres(args...)...)
}

// TestPostgresDriverOfTheRelease holds the chart to the release it is of: it
// takes the postgres driver from the release on that serves it, and refuses it
// before, naming the milestone and the track, while the replicas that run go on.
func TestPostgresDriverOfTheRelease(t *testing.T) {
	item := milestone.Item{Milestone: 4, Track: milestone.MultiRegion}
	_, _, err := helm(t, "", arguments("template", chartDir, "defaults", onPostgres()...)...)
	if takes, serves := err == nil, milestone.Released().Serves(item); takes != serves {
		t.Errorf("the chart takes the postgres driver: %t, and its release serves it: %t: ruralz.postgresDriver of templates/_helpers.tpl says which", takes, serves)
	}
	_, errs, err := helm(t, "", arguments("template", postgresChart(t, false), "defaults", onPostgres()...)...)
	if want := "control.config.controlStore.driver postgres is " + item.Tag(); err == nil || !strings.Contains(errs, want) {
		t.Errorf("without the driver helm says %v\n%s\nwant %q", err, errs, want)
	}
	// A release without Ruralz Control has no Control Store to refuse.
	if _, errs, err := helm(t, "", arguments("template", postgresChart(t, false), "file-path", onPostgres()...)...); err != nil {
		t.Errorf("without Ruralz Control: %v\n%s", err, errs)
	}
}

// TestPostgresObjects holds what the postgres driver changes in the chart, and
// that nothing else changes with it: the replicas have no init container that
// joins, no join tokens and no port 8092, their headless Service has no port,
// and the Jobs neither mint tokens nor have a right to a Secret.
func TestPostgresObjects(t *testing.T) {
	const set = release + "-control"
	raft, m := render(t, "defaults"), renderPostgres(t, "defaults")
	control := get[*appsv1.StatefulSet](t, m, set)
	spec := control.Spec.Template.Spec
	t.Run("the process configuration", func(t *testing.T) {
		c := controlConfig(t, m)
		equal(t, "controlStore.driver", c.ControlStore.Driver, "postgres")
		equal(t, "controlStore.postgres.urlFile", c.ControlStore.Postgres.URLFile, databaseURL)
	})
	t.Run("no replica joins", func(t *testing.T) {
		equal(t, "init containers", len(spec.InitContainers), 1)
		equal(t, "the init container", spec.InitContainers[0].Name, "volume")
		for _, v := range spec.Volumes {
			if secretOf(v) == set+"-join" {
				t.Error("the pods mount the join tokens")
			}
		}
	})
	t.Run("no replica listens on 8092", func(t *testing.T) {
		for _, p := range container(t, spec, "ruralz-control").Ports {
			if p.Name == "peer" || p.ContainerPort == 8092 {
				t.Errorf("the pods have the port %+v", p)
			}
		}
		peers := get[*corev1.Service](t, m, control.Spec.ServiceName)
		equal(t, "ports of the headless Service", len(peers.Spec.Ports), 0)
		equal(t, "clusterIP", peers.Spec.ClusterIP, corev1.ClusterIPNone)
	})
	t.Run("a replica still derives the Services of the release from its address", func(t *testing.T) {
		address := strings.NewReplacer("$(POD_NAME)", set+"-0", "$(POD_NAMESPACE)", namespace).Replace(env(container(t, spec, "ruralz-control"))["RURALZ_ADVERTISE"])
		d, ok := deployment.Of(address)
		equal(t, "a replica at "+address+" is of a deployment of the chart", ok, true)
		equal(t, "the Service of its API", d.API(), deployment.Service{Namespace: namespace, Name: set + "-api"})
	})
	t.Run("rights", func(t *testing.T) {
		equal(t, "rights", grants(t, m), map[string][]string{
			"Role edge/shop-control-bootstrap": {
				"list pods", "create configmaps", "get,update configmaps [shop-enrollment-pins shop-control-installed]",
			},
			"Role edge/shop-control-replacement": {
				"list pods", "create configmaps", "get,update configmaps [shop-enrollment-pins]", "get configmaps [shop-control-installed]",
			},
		})
	})
	t.Run("nothing else differs", func(t *testing.T) {
		jobArgs := func(spec corev1.PodSpec) {
			for i := range spec.Containers {
				spec.Containers[i].Args = slices.DeleteFunc(spec.Containers[i].Args, func(a string) bool { return strings.HasPrefix(a, "--join-secret=") })
			}
		}
		rest := func(m manifest) map[string]string {
			out := map[string]string{}
			for _, o := range m.objects {
				name := o.GetName()
				switch o := o.(type) {
				case *corev1.Secret:
					delete(o.Data, "credential")
				case *corev1.ConfigMap:
					if o.Name == set {
						continue
					}
				case *corev1.Service:
					if o.Name == control.Spec.ServiceName {
						o.Spec.Ports = nil
					}
				case *rbacv1.Role:
					if o.Name == set+"-bootstrap" || o.Name == set+"-replacement" {
						o.Rules = nil
					}
				case *batchv1.Job:
					// The name holds a hash of the spec.
					name, o.Name = "bootstrap", ""
					jobArgs(o.Spec.Template.Spec)
				case *batchv1.CronJob:
					jobArgs(o.Spec.JobTemplate.Spec.Template.Spec)
				case *appsv1.StatefulSet:
					if o.Name != set {
						break
					}
					delete(o.Spec.Template.Annotations, "checksum/restart-settings")
					s := &o.Spec.Template.Spec
					s.InitContainers = slices.DeleteFunc(s.InitContainers, func(c corev1.Container) bool { return c.Name == "join" })
					s.Volumes = slices.DeleteFunc(s.Volumes, func(v corev1.Volume) bool { return v.Name == "join" })
					for i := range s.Containers {
						s.Containers[i].Ports = slices.DeleteFunc(s.Containers[i].Ports, func(p corev1.ContainerPort) bool { return p.Name == "peer" })
					}
				}
				out[kind(o)+" "+o.GetNamespace()+"/"+name] = canonical(t, o)
			}
			return out
		}
		a, b := rest(raft), rest(m)
		equal(t, "objects", keys(b), keys(a))
		for id := range a {
			if a[id] != b[id] {
				t.Errorf("%s is\n%s\nand over Raft\n%s", id, b[id], a[id])
			}
		}
	})
}

// TestPostgresDriverReplacesThePods: a change of the driver, or of the file with
// the connection string, applies at a restart, so it replaces the pods.
func TestPostgresDriverReplacesThePods(t *testing.T) {
	chart := postgresChart(t, true)
	checksum := func(args ...string) string {
		return get[*appsv1.StatefulSet](t, renderChart(t, chart, "", "defaults", args...), release+"-control").Spec.Template.Annotations["checksum/restart-settings"]
	}
	seen := map[string]string{}
	for name, args := range map[string][]string{
		"raft":                       {"--set", "control.config.controlStore.driver=raft,control.config.controlStore.postgres.urlFile=" + databaseURL},
		"postgres":                   onPostgres(),
		"postgres with another file": onPostgres("--set", "control.config.controlStore.postgres.urlFile=/etc/ruralz/files/other"),
	} {
		sum := checksum(args...)
		if other, ok := seen[sum]; ok || sum == "" {
			t.Errorf("%s has the restart settings of %s: %q", name, other, sum)
		}
		seen[sum] = name
	}
}

// TestPostgresNotes holds what an install prints with the postgres driver: the
// operations of the standing credential, which mints nothing, what to do without
// it, and how to begin with an empty Control Store.
func TestPostgresNotes(t *testing.T) {
	text := notesOf(t, postgresChart(t, true), "defaults", onPostgres()...)
	oneLine := func(heading string) string { return strings.Join(strings.Fields(section(text, heading)), " ") }
	lost := oneLine("LOST VOLUMES")
	for _, want := range []string{
		"The CronJob " + release + "-control-replacement removes", "trust.get, replicas.list and replicas.delete:",
		"kubectl -n " + namespace + " create secret generic " + release + "-control-replacement \\ --from-file=token=TOKEN_FILE",
		"DELETE /api/v1/replicas/SERVER_ID",
	} {
		if !strings.Contains(lost, want) {
			t.Errorf("the notes on lost volumes lack %q:\n%s", want, lost)
		}
	}
	if strings.Contains(lost, "replicas.create") {
		t.Errorf("the notes ask for a right that no Job uses:\n%s", lost)
	}
	over := oneLine("STARTING OVER")
	for _, want := range []string{"DROP SCHEMA ruralz CASCADE", "delete pvc", "delete configmap,secret"} {
		if !strings.Contains(over, want) {
			t.Errorf("the notes on starting over lack %q:\n%s", want, over)
		}
	}
	for line := range strings.Lines(text) {
		if n := len(strings.TrimRight(line, "\n")); n > 90 {
			t.Errorf("a line has %d characters: %s", n, line)
		}
	}
	if regexp.MustCompile(`\n\n\n`).MatchString(text) {
		t.Errorf("the notes have two empty lines in a row:\n%s", text)
	}
}
