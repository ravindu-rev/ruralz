// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package chart

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"

	"github.com/ravindu-rev/ruralz/internal/control/deployment"
	"github.com/ravindu-rev/ruralz/internal/testkit/kubeapi"
)

// notes returns what helm install prints of the chart with the values file
// name, without a cluster.
func notes(t *testing.T, name string, args ...string) string {
	t.Helper()
	return notesOf(t, chartOf(t, name), name, args...)
}

// notesOf is notes for the chart in dir.
func notesOf(t *testing.T, dir, name string, args ...string) string {
	t.Helper()
	out, errs, err := helm(t, "", arguments("install", dir, name, append([]string{"--dry-run=client"}, args...)...)...)
	if err != nil {
		t.Fatalf("helm install: %v\n%s", err, errs)
	}
	_, text, ok := strings.Cut(out, "\nNOTES:\n")
	if !ok {
		t.Fatal("helm install prints no notes")
	}
	return text
}

// section returns the part of the notes under a heading, "" without it.
func section(text, heading string) string {
	_, rest, ok := strings.Cut("\n"+text, "\n"+heading+"\n")
	if !ok {
		return ""
	}
	if end := regexp.MustCompile(`(?m)^[A-Z][A-Z ]+$`).FindStringIndex(rest); end != nil {
		rest = rest[:end[0]]
	}
	return rest
}

// operatorSecrets returns the Secrets the pods of m read that neither the
// chart renders nor the Jobs write: the operator's.
func operatorSecrets(m manifest) []string {
	names := map[string]bool{}
	for _, p := range pods(m) {
		for _, v := range p.template.Spec.Volumes {
			names[secretOf(v)] = true
		}
		for _, c := range containers(p.template.Spec) {
			for _, from := range c.EnvFrom {
				names[from.SecretRef.Name] = true
			}
			for _, e := range c.Env {
				if e.ValueFrom != nil && e.ValueFrom.SecretKeyRef != nil {
					names[e.ValueFrom.SecretKeyRef.Name] = true
				}
			}
		}
	}
	delete(names, "")
	delete(names, release+"-control-join")
	for _, s := range all[*corev1.Secret](m) {
		delete(names, s.Name)
	}
	return keys(names)
}

// TestNotes holds what an install prints to what the chart renders: the
// notes are where an operator learns the names no value holds.
func TestNotes(t *testing.T) {
	t.Run("every Secret of the operator's and no other", func(t *testing.T) {
		eachValues(t, func(t *testing.T, name string, m manifest) {
			var got []string
			for _, match := range regexp.MustCompile(`(?m)^  (`+release+`-\S+)`).FindAllStringSubmatch(section(notes(t, name), "SECRETS"), -1) {
				got = append(got, match[1])
			}
			slices.Sort(got)
			equal(t, "Secrets", got, operatorSecrets(m))
		})
	})
	for _, values := range []string{"defaults", relayValues} {
		t.Run("the Secrets whose keys an upgrade follows, "+values, func(t *testing.T) {
			intro, _, _ := strings.Cut(strings.TrimSpace(section(notes(t, values), "SECRETS")), "\n\n")
			named := map[string]bool{}
			for _, suffix := range regexp.MustCompile(` (-[a-z]+)`).FindAllStringSubmatch(intro, -1) {
				named[suffix[1]] = true
			}
			eachCluster(t, func(t *testing.T, c cluster) {
				// The credential of an installed release, so that only the Secret
				// under test changes what Helm renders.
				c.SetData(kubeapi.Secrets, release+"-control-bootstrap", map[string]string{"credential": "rzboot1.x"})
				before := c.render(t, values)
				followed := map[string]bool{}
				for _, name := range operatorSecrets(before) {
					c.SetData(kubeapi.Secrets, name, map[string]string{
						"token": "x", "metrics-token": "x", "tls.crt": "x", "tls.key": "x", "state-store-mac-key": "x", "RURALZ_ZONE": "x", "RURALZ_VAULT_AUTH": "kubernetes",
					})
					if c.render(t, values).text != before.text {
						followed[name[strings.LastIndex(name, "-"):]] = true
					}
					c.Delete(kubeapi.Secrets, name)
				}
				equal(t, "Secrets that take a helm upgrade", keys(named), keys(followed))
			})
		})
	}
	t.Run("the files of each mode", func(t *testing.T) {
		all := []string{"bundle.yaml", "trust-policy.yaml", "registry-auth.json", "state-store-mac-key"}
		for name, want := range map[string][]string{"defaults": all[3:], "nodes-only": all[3:], relayValues: all[3:], "file-oci": all[1:], "file-path": all} {
			text := section(notes(t, name), "SECRETS")
			for _, file := range all {
				equal(t, name+": "+file+" is named", strings.Contains(text, file), slices.Contains(want, file))
			}
		}
	})
	t.Run("no line is wider than a terminal", func(t *testing.T) {
		for _, name := range valuesFiles(t) {
			for line := range strings.Lines(notes(t, name)) {
				if n := len(strings.TrimRight(line, "\n")); n > 90 {
					t.Errorf("%s: a line has %d characters: %s", name, n, line)
				}
			}
		}
	})
	t.Run("what the first administrators need", func(t *testing.T) {
		m := render(t, "defaults")
		text := section(notes(t, "defaults"), "FIRST ADMINISTRATORS")
		for _, want := range []string{
			"POST /api/v1/access/users", get[*corev1.Service](t, m, release+"-control-api").Name,
			"kubectl -n " + namespace + " get secret " + get[*corev1.Secret](t, m, release+"-control-bootstrap").Name,
		} {
			if !strings.Contains(text, want) {
				t.Errorf("the notes lack %q:\n%s", want, text)
			}
		}
	})
	t.Run("the names and the CA of the certificate of port 8090", func(t *testing.T) {
		m := render(t, "defaults")
		api := get[*corev1.Service](t, m, release+"-control-api")
		spec := get[*appsv1.StatefulSet](t, m, release+"-nodes").Spec.Template.Spec
		pins := volume(t, spec, container(t, spec, "ruralzd"), "/etc/ruralzd/enrollment").Projected.Sources[1].ConfigMap
		service := deployment.Service{Namespace: api.Namespace, Name: api.Name}
		hints := []string{
			"names " + service.Host() + ",\nand localhost",
			fmt.Sprintf("kubectl -n %s port-forward service/%s %d\n", namespace, api.Name, api.Spec.Ports[0].Port),
			"kubectl -n " + namespace + " get configmap " + pins.Name + " \\\n    -o jsonpath='{.data." + pins.Items[0].Key + "}'",
		}
		text := section(notes(t, "defaults"), "FIRST ADMINISTRATORS")
		for _, want := range hints {
			if !strings.Contains(text, want) {
				t.Errorf("the notes lack %q:\n%s", want, text)
			}
		}
		// The operator's own certificate has the names and the CA they chose.
		text = section(notes(t, "defaults", "--set", "control.config.api.tlsCertFile=/etc/ruralz/files/tls.crt,control.config.api.tlsKeyFile=/etc/ruralz/files/tls.key"), "FIRST ADMINISTRATORS")
		for _, other := range hints {
			if strings.Contains(text, other) {
				t.Errorf("the notes say %q of a certificate of the operator's:\n%s", other, text)
			}
		}
	})
	t.Run("the standing credential", func(t *testing.T) {
		m := render(t, "defaults")
		cron := get[*batchv1.CronJob](t, m, release+"-control-replacement")
		spec := cron.Spec.JobTemplate.Spec.Template.Spec
		secret := secretOf(volume(t, spec, container(t, spec, "replace"), "/etc/ruralz/replacement"))
		text := strings.Join(strings.Fields(section(notes(t, "defaults"), "LOST VOLUMES")), " ")
		for _, want := range []string{
			"The CronJob " + cron.Name, "trust.get, replicas.list, replicas.create and replicas.delete",
			"kubectl -n " + namespace + " create secret generic " + secret + " \\ --from-file=token=TOKEN_FILE",
		} {
			if !strings.Contains(text, want) {
				t.Errorf("the notes lack %q:\n%s", want, text)
			}
		}
	})
	t.Run("the enrollment an install still lacks", func(t *testing.T) {
		if text := section(notes(t, "defaults"), "ENROLLMENT"); !strings.Contains(text, "audience: ruralz-control\n") || !strings.Contains(text, "subjects: ["+namespace+"/"+release+"-nodes]\n") {
			t.Errorf("no entry admits the Nodes and the notes do not say how to add one:\n%s", text)
		}
		// These values hold the entry, and these run no Ruralz Control.
		for _, name := range []string{"crd", "file-oci", "file-path"} {
			equal(t, name+": enrollment", section(notes(t, name), "ENROLLMENT"), "")
		}
		// An entry for other Nodes admits none of these.
		other := notes(t, "defaults", "--set-json", `control.config.enrollment.serviceAccounts=[{"cluster":"c","issuer":"https://issuer.example","audience":"ruralz-control","subjects":["edge/other"]}]`)
		if section(other, "ENROLLMENT") == "" {
			t.Error("an entry for another subject hides that these Nodes cannot enroll")
		}
	})
	t.Run("the fingerprints of another release's Ruralz Control", func(t *testing.T) {
		spec := get[*appsv1.StatefulSet](t, render(t, "nodes-only"), release+"-nodes").Spec.Template.Spec
		pins := volume(t, spec, container(t, spec, "ruralzd"), "/etc/ruralzd/enrollment").Projected.Sources[1].ConfigMap
		text := section(notes(t, "nodes-only"), "ENROLLMENT")
		if !strings.Contains(text, "create configmap "+pins.Name+" ") {
			t.Errorf("the notes do not create %s:\n%s", pins.Name, text)
		}
		for _, item := range pins.Items {
			if !strings.Contains(text, "--from-literal="+item.Key+"=sha256:HEX") {
				t.Errorf("the notes lack the key %s:\n%s", item.Key, text)
			}
		}
	})
	t.Run("starting over deletes the volumes and what the Jobs write", func(t *testing.T) {
		m := render(t, "defaults")
		text := section(notes(t, "defaults"), "STARTING OVER")
		selectors := regexp.MustCompile(`delete (\S+) \\\n\s+-l (\S+)`).FindAllStringSubmatch(text, -1)
		if len(selectors) != 2 {
			t.Fatalf("the notes delete %d kinds of object, want two:\n%s", len(selectors), text)
		}
		labels := func(s string) map[string]string {
			out := map[string]string{}
			for pair := range strings.SplitSeq(s, ",") {
				k, v, _ := strings.Cut(pair, "=")
				out[k] = v
			}
			return out
		}
		equal(t, "volumes", selectors[0][1], "pvc")
		equal(t, "written objects", selectors[1][1], "configmap,secret")
		for _, set := range all[*appsv1.StatefulSet](m) {
			if !matches(labels(selectors[0][2]), set.Spec.VolumeClaimTemplates[0].Labels) {
				t.Errorf("%s does not select the volumes of %s, labeled %v", selectors[0][2], set.Name, set.Spec.VolumeClaimTemplates[0].Labels)
			}
		}
		for _, a := range container(t, job(t, m).Spec.Template.Spec, "bootstrap").Args {
			if written, ok := strings.CutPrefix(a, "--labels="); ok && !matches(labels(selectors[1][2]), labels(written)) {
				t.Errorf("%s does not select what the Jobs write, labeled %s", selectors[1][2], written)
			}
		}
		// Nor anything of the release's own, which Helm deletes.
		for _, o := range m.objects {
			if matches(labels(selectors[1][2]), o.GetLabels()) {
				t.Errorf("%s selects %s %s of the release", selectors[1][2], kind(o), o.GetName())
			}
		}
	})
}
