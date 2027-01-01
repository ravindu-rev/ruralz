// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package chart

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/strategicpatch"
)

// TestObjects holds every object of every render to what they share: a name
// used once, the release's namespace unless it is a Role of another one or
// has none, the labels, and no Helm hook, which helm install --wait would
// deadlock on. Those of the clean-up Job are hooks of an uninstall alone.
func TestObjects(t *testing.T) {
	eachValues(t, func(t *testing.T, _ string, m manifest) {
		seen := map[string]bool{}
		for _, o := range m.objects {
			id := kind(o) + " " + o.GetNamespace() + "/" + o.GetName()
			if seen[id] {
				t.Errorf("%s is rendered twice", id)
			}
			seen[id] = true
			switch kind(o) {
			case "ClusterRole", "ClusterRoleBinding":
				if o.GetNamespace() != "" || !strings.HasPrefix(o.GetName(), namespace+"-"+release+"-") {
					t.Errorf("%s: a cluster-scoped name holds the release's namespace and name, and no namespace", id)
				}
			case "Role", "RoleBinding":
			default:
				equal(t, id+": namespace", o.GetNamespace(), namespace)
			}
			l := o.GetLabels()
			for k, v := range map[string]string{
				"app.kubernetes.io/name": "ruralz", "app.kubernetes.io/instance": release,
				"app.kubernetes.io/managed-by": "Helm", "app.kubernetes.io/version": "0.0.0-dev", "helm.sh/chart": "ruralz-0.0.0-dev",
			} {
				equal(t, id+": label "+k, l[k], v)
			}
			c := component(o)
			if !slices.Contains([]string{componentControl, componentBootstrap, componentReplacement, componentCleanup, componentNodes, componentMonitoring}, c) {
				t.Errorf("%s: component %q", id, c)
			}
			for k, v := range o.GetAnnotations() {
				if strings.HasPrefix(k, "helm.sh/hook") && (c != componentCleanup || k == "helm.sh/hook" && v != "post-delete") {
					t.Errorf("%s is a Helm hook: %s: %s", id, k, v)
				}
			}
		}
	})
}

// TestControlDisabled renders no object of Ruralz Control without it.
func TestControlDisabled(t *testing.T) {
	for _, name := range []string{"nodes-only", "file-oci", "file-path"} {
		for _, o := range render(t, name).objects {
			if strings.HasPrefix(o.GetLabels()["app.kubernetes.io/component"], componentControl) || strings.HasPrefix(o.GetName(), release+"-control") {
				t.Errorf("%s: %s %s is rendered without control.enabled", name, kind(o), o.GetName())
			}
		}
	}
}

// TestPodSecurity holds every pod to the restricted Pod Security Standard,
// and to the images' own user and a read-only root filesystem.
func TestPodSecurity(t *testing.T) {
	eachValues(t, func(t *testing.T, _ string, m manifest) {
		for _, p := range pods(m) {
			s := p.template.Spec
			if s.HostNetwork || s.HostPID || s.HostIPC || s.HostUsers != nil {
				t.Errorf("%s shares a namespace of its Kubernetes node", p.owner)
			}
			id := int64(podUser)
			yes := true
			policy := corev1.FSGroupChangeOnRootMismatch
			equal(t, p.owner+": securityContext", s.SecurityContext, &corev1.PodSecurityContext{
				RunAsNonRoot: &yes, RunAsUser: &id, RunAsGroup: &id, FSGroup: &id, FSGroupChangePolicy: &policy,
				SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
			})
			for _, c := range containers(s) {
				no := false
				equal(t, p.owner+"/"+c.Name+": securityContext", c.SecurityContext, &corev1.SecurityContext{
					AllowPrivilegeEscalation: &no, ReadOnlyRootFilesystem: &yes,
					Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
				})
				for _, port := range c.Ports {
					equal(t, p.owner+"/"+c.Name+": hostPort", port.HostPort, int32(0))
				}
				equal(t, p.owner+"/"+c.Name+": terminationMessagePolicy", c.TerminationMessagePolicy, corev1.TerminationMessageFallbackToLogsOnError)
			}
			for _, v := range s.Volumes {
				if v.Secret == nil && v.ConfigMap == nil && v.Projected == nil && v.EmptyDir == nil {
					t.Errorf("%s: volume %s is of a kind the chart does not use", p.owner, v.Name)
				}
			}
		}
	})
}

// TestNodeSysctls passes nodes.sysctls to the Nodes' pods as they are, beside
// the chart's own security settings, and to no other pod. The default sets
// none, and neither do the values of an earlier chart, which lack the key.
func TestNodeSysctls(t *testing.T) {
	own := get[*appsv1.StatefulSet](t, render(t, "crd"), release+"-control").Spec.Template.Spec.SecurityContext
	for _, tc := range []struct {
		name string
		args []string
		want []corev1.Sysctl
	}{
		{"the default", nil, nil},
		{"the values of an earlier chart, which lack the value", []string{"--set", "nodes.sysctls=null"}, nil},
		{
			"values that YAML reads as numbers, and an empty one",
			[]string{"--set-json", `nodes.sysctls=[{"name":"net.ipv4.tcp_fin_timeout","value":"30"},{"name":"net/ipv4/tcp_retries2","value":"0x8"},{"name":"net.ipv4.ip_local_reserved_ports","value":""}]`},
			[]corev1.Sysctl{{Name: "net.ipv4.tcp_fin_timeout", Value: "30"}, {Name: "net/ipv4/tcp_retries2", Value: "0x8"}, {Name: "net.ipv4.ip_local_reserved_ports"}},
		},
		{
			"what docs/operations/03-capacity-planning.md shows",
			[]string{"--values", documentedValues(t, "03-capacity-planning.md", "### Kernel memory")},
			[]corev1.Sysctl{{Name: "net.ipv4.tcp_wmem", Value: "4096 16384 1048576"}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, p := range pods(render(t, "crd", tc.args...)) {
				want := own.DeepCopy()
				if p.owner == "StatefulSet "+release+"-nodes" {
					want.Sysctls = tc.want
				}
				equal(t, p.owner+": securityContext", p.template.Spec.SecurityContext, want)
			}
		})
	}
}

// TestVolumes holds every pod to volumes it can mount: each mount names a
// volume and each volume is mounted, and a Secret or ConfigMap the chart
// does not render is optional, but for the fingerprints a Node pod waits
// for. Every one but the volumes a process writes is mounted read-only,
// each at one path, none below another's, and Secrets are the user's and
// its group's alone.
func TestVolumes(t *testing.T) {
	eachValues(t, func(t *testing.T, _ string, m manifest) {
		for _, p := range pods(m) {
			s := p.template.Spec
			volumes := map[string]*corev1.Volume{}
			for _, v := range s.Volumes {
				volumes[v.Name] = &v
			}
			mounted := map[string]bool{}
			for _, c := range containers(s) {
				for i, mount := range c.VolumeMounts {
					v, ok := volumes[mount.Name]
					if !ok && (mount.Name != "data" || !strings.HasPrefix(p.owner, "StatefulSet")) {
						t.Errorf("%s/%s mounts %s, which is no volume", p.owner, c.Name, mount.Name)
					}
					mounted[mount.Name] = true
					equal(t, fmt.Sprintf("%s/%s: %s read-only", p.owner, c.Name, mount.Name), mount.ReadOnly, ok && v.EmptyDir == nil)
					equal(t, fmt.Sprintf("%s/%s: %s subPath, which the kubelet never updates", p.owner, c.Name, mount.Name), mount.SubPath, "")
					for _, other := range c.VolumeMounts[:i] {
						if strings.HasPrefix(mount.MountPath+"/", other.MountPath+"/") || strings.HasPrefix(other.MountPath+"/", mount.MountPath+"/") {
							t.Errorf("%s/%s mounts %s at %s and %s at %s", p.owner, c.Name, mount.Name, mount.MountPath, other.Name, other.MountPath)
						}
					}
				}
			}
			for _, v := range s.Volumes {
				if !mounted[v.Name] {
					t.Errorf("%s: no container mounts the volume %s", p.owner, v.Name)
				}
				switch {
				case v.Secret != nil:
					equal(t, p.owner+": mode of "+v.Name, *v.Secret.DefaultMode, int32(0o440))
					_, rendered := find[*corev1.Secret](m, v.Secret.SecretName)
					if optional := v.Secret.Optional != nil && *v.Secret.Optional; optional == rendered {
						t.Errorf("%s: Secret %s: optional %v, rendered by the chart %v", p.owner, v.Secret.SecretName, optional, rendered)
					}
				case v.ConfigMap != nil:
					_, rendered := find[*corev1.ConfigMap](m, v.ConfigMap.Name)
					if optional := v.ConfigMap.Optional != nil && *v.ConfigMap.Optional; optional == rendered {
						t.Errorf("%s: ConfigMap %s: optional %v, rendered by the chart %v", p.owner, v.ConfigMap.Name, optional, rendered)
					}
				}
			}
			for _, c := range containers(s) {
				for _, from := range c.EnvFrom {
					if from.SecretRef == nil || from.SecretRef.Optional == nil || !*from.SecretRef.Optional {
						t.Errorf("%s/%s: envFrom %v is no optional Secret", p.owner, c.Name, from)
					}
				}
				for _, e := range c.Env {
					if f := e.ValueFrom; f != nil && f.SecretKeyRef != nil && (f.SecretKeyRef.Optional == nil || !*f.SecretKeyRef.Optional) {
						t.Errorf("%s/%s: %s needs a Secret that may not exist", p.owner, c.Name, e.Name)
					}
				}
			}
		}
	})
}

// TestSelectors holds every selector to the pods of its own component: a
// Service or a budget of ruralz-control never selects a pod of its Jobs.
func TestSelectors(t *testing.T) {
	eachValues(t, func(t *testing.T, _ string, m manifest) {
		selects := map[string]map[string]string{}
		for _, o := range all[*appsv1.StatefulSet](m) {
			selects["StatefulSet "+o.Name] = o.Spec.Selector.MatchLabels
			for i, c := range o.Spec.Template.Spec.TopologySpreadConstraints {
				selects[fmt.Sprintf("StatefulSet %s: spread %d", o.Name, i)] = c.LabelSelector.MatchLabels
			}
		}
		for _, o := range all[*corev1.Service](m) {
			selects["Service "+o.Name] = o.Spec.Selector
		}
		for _, o := range all[*policyv1.PodDisruptionBudget](m) {
			selects["PodDisruptionBudget "+o.Name] = o.Spec.Selector.MatchLabels
		}
		for name, sel := range selects {
			component := componentNodes
			if strings.Contains(name, release+"-control") {
				component = componentControl
			}
			equal(t, name+": selector", sel, selector(component))
		}
		for _, p := range pods(m) {
			equal(t, p.owner+": labels", p.template.Labels, selector(p.template.Labels["app.kubernetes.io/component"]))
		}
	})
}

// TestControlStatefulSet holds the T4 row "ruralz-control StatefulSet".
func TestControlStatefulSet(t *testing.T) {
	m := render(t, "defaults")
	set := get[*appsv1.StatefulSet](t, m, release+"-control")
	spec := set.Spec.Template.Spec
	t.Run("three pods with volumes", func(t *testing.T) {
		equal(t, "replicas", *set.Spec.Replicas, int32(3))
		if len(set.Spec.VolumeClaimTemplates) != 1 {
			t.Fatalf("%d volume claims, want one", len(set.Spec.VolumeClaimTemplates))
		}
		equal(t, "volume size", set.Spec.VolumeClaimTemplates[0].Spec.Resources.Requests.Storage().String(), "20Gi")
		equal(t, "access modes", set.Spec.VolumeClaimTemplates[0].Spec.AccessModes, []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce})
	})
	t.Run("pods start in parallel", func(t *testing.T) {
		// With OrderedReady a restart of every pod deadlocks: ordinal 0 is
		// not ready without a quorum, so ordinal 1 is never created.
		equal(t, "podManagementPolicy", set.Spec.PodManagementPolicy, appsv1.ParallelPodManagement)
	})
	t.Run("updates pause at the partition", func(t *testing.T) {
		equal(t, "updateStrategy", set.Spec.UpdateStrategy.Type, appsv1.RollingUpdateStatefulSetStrategyType)
		equal(t, "partition", *set.Spec.UpdateStrategy.RollingUpdate.Partition, int32(0))
		large := get[*appsv1.StatefulSet](t, render(t, "large"), release+"-control")
		equal(t, "partition of control.partition", *large.Spec.UpdateStrategy.RollingUpdate.Partition, int32(4))
		equal(t, "replicas of control.replicas", *large.Spec.Replicas, int32(5))
	})
	t.Run("each replica advertises its own address of the headless Service", func(t *testing.T) {
		headless := get[*corev1.Service](t, m, set.Spec.ServiceName)
		equal(t, "clusterIP", headless.Spec.ClusterIP, corev1.ClusterIPNone)
		for _, c := range []string{"join", "ruralz-control"} {
			equal(t, c+": RURALZ_ADVERTISE", env(container(t, spec, c))["RURALZ_ADVERTISE"], "$(POD_NAME)."+headless.Name+".$(POD_NAMESPACE).svc:8092")
		}
	})
	t.Run("the helper decides and joins before the replica starts", func(t *testing.T) {
		equal(t, "init containers", []string{spec.InitContainers[0].Name, spec.InitContainers[1].Name}, []string{"volume", "join"})
		equal(t, "number of init containers", len(spec.InitContainers), 2)
		image := container(t, spec, "ruralz-control").Image
		equal(t, "image", image, "ghcr.io/ravindu-rev/ruralz-control:0.0.0-dev")
		for _, c := range spec.InitContainers {
			equal(t, c.Name+": command", c.Command, []string{"/usr/local/bin/ruralz-control-kube"})
			equal(t, c.Name+": subcommand", c.Args[0], c.Name)
			equal(t, c.Name+": image", c.Image, image)
		}
		volumeC, join, serve := container(t, spec, "volume"), container(t, spec, "join"), container(t, spec, "ruralz-control")
		equal(t, "marker", configMapOf(volume(t, spec, volumeC, "/etc/ruralz/installed")), release+"-control-installed")
		equal(t, "join tokens", secretOf(volume(t, spec, join, "/etc/ruralz/join")), release+"-control-join")
		equal(t, "shared state", volume(t, spec, volumeC, "/run/ruralz"), volume(t, spec, join, "/run/ruralz"))
		for _, c := range []corev1.Container{volumeC, serve} {
			equal(t, c.Name+": RURALZ_CONFIG", env(c)["RURALZ_CONFIG"], "/etc/ruralz/config/ruralz-control.json")
			equal(t, c.Name+": configuration", configMapOf(volume(t, spec, c, "/etc/ruralz/config")), release+"-control")
			equal(t, c.Name+": files", secretOf(volume(t, spec, c, "/etc/ruralz/files")), release+"-control-files")
			equal(t, c.Name+": bootstrap credential", secretOf(volume(t, spec, c, "/etc/ruralz/bootstrap")), release+"-control-bootstrap")
		}
		equal(t, "admin files", secretOf(volume(t, spec, serve, "/etc/ruralz/admin")), release+"-control-admin")
		equal(t, "environment", serve.EnvFrom[0].SecretRef.Name, release+"-control-env")
		// The join tokens admit a replica, so the process that serves has
		// no use for them; its own certificate is in the data directory.
		for _, mount := range serve.VolumeMounts {
			if mount.Name == "join" {
				t.Error("ruralz-control mounts the join tokens")
			}
		}
	})
	t.Run("the data directory is on the volume", func(t *testing.T) {
		for _, c := range containers(spec) {
			dataOnVolume(t, c)
		}
	})
}

// dataOnVolume holds a container to a data directory below its volume's
// root: the process owns the directory it creates there, which it requires,
// and not the root, which the kubelet gives to its group.
func dataOnVolume(t *testing.T, c corev1.Container) {
	t.Helper()
	dir := env(c)["RURALZ_DATA_DIR"]
	for _, m := range c.VolumeMounts {
		if m.Name == "data" {
			if rest, ok := strings.CutPrefix(dir, m.MountPath+"/"); !ok || rest == "" {
				t.Errorf("%s: RURALZ_DATA_DIR %q is not below the volume's root %q", c.Name, dir, m.MountPath)
			}
			return
		}
	}
	t.Errorf("%s mounts no volume for its data directory", c.Name)
}

// TestBootstrap holds the T4 row "Bootstrap Secret and Job".
func TestBootstrap(t *testing.T) {
	m := render(t, "defaults")
	credential := string(get[*corev1.Secret](t, m, release+"-control-bootstrap").Data["credential"])
	t.Run("the credential has the form the first serve takes", func(t *testing.T) {
		if !regexp.MustCompile(`^rzboot1\.[A-Za-z0-9_-]{43}$`).MatchString(credential) {
			t.Errorf("the generated credential has another form, of %d characters", len(credential))
		}
	})
	j := job(t, m)
	spec := j.Spec.Template.Spec
	c := container(t, spec, "bootstrap")
	t.Run("the Job mounts the credential", func(t *testing.T) {
		v := volume(t, spec, c, "/etc/ruralz/bootstrap")
		equal(t, "Secret", secretOf(v), release+"-control-bootstrap")
		if !slices.Contains(c.Args, "--credential=/etc/ruralz/bootstrap/credential") {
			t.Errorf("args %q name another credential file", c.Args)
		}
	})
	t.Run("the Job runs again until it succeeds", func(t *testing.T) {
		equal(t, "restartPolicy", spec.RestartPolicy, corev1.RestartPolicyOnFailure)
		if j.Spec.ActiveDeadlineSeconds != nil || j.Spec.TTLSecondsAfterFinished != nil {
			// The credential's own expiry ends the Job; a Job Kubernetes
			// deletes would be created again by the next upgrade.
			t.Error("the Job has a deadline or a time to live")
		}
	})
	t.Run("the Job's name follows its spec alone", func(t *testing.T) {
		again := render(t, "defaults")
		if string(get[*corev1.Secret](t, again, release+"-control-bootstrap").Data["credential"]) == credential {
			t.Error("two installs share a credential")
		}
		equal(t, "name of the same spec", job(t, again).Name, j.Name)
		equal(t, "name with other Nodes", job(t, render(t, "defaults", "--set", "nodes.autoscaling.maxReplicas=9")).Name, j.Name)
		if other := job(t, render(t, "defaults", "--set", "control.replicas=5")); other.Name == j.Name {
			t.Error("a changed spec keeps the Job's name, which no upgrade could apply")
		}
	})
	t.Run("the Job covers every ordinal", func(t *testing.T) {
		if !slices.Contains(c.Args, "--replicas=3") || !slices.Contains(container(t, job(t, render(t, "large")).Spec.Template.Spec, "bootstrap").Args, "--replicas=5") {
			t.Errorf("args %q: --replicas is not control.replicas", c.Args)
		}
	})
}

// TestReplacementJob holds the T4 row "Replacement Job".
func TestReplacementJob(t *testing.T) {
	m := render(t, "defaults")
	cron := get[*batchv1.CronJob](t, m, release+"-control-replacement")
	spec := cron.Spec.JobTemplate.Spec.Template.Spec
	t.Run("every minute, one at a time", func(t *testing.T) {
		equal(t, "schedule", cron.Spec.Schedule, "* * * * *")
		equal(t, "concurrencyPolicy", cron.Spec.ConcurrencyPolicy, batchv1.ForbidConcurrent)
		equal(t, "startingDeadlineSeconds", *cron.Spec.StartingDeadlineSeconds, int64(60))
		equal(t, "backoffLimit", *cron.Spec.JobTemplate.Spec.BackoffLimit, int32(0))
		equal(t, "restartPolicy", spec.RestartPolicy, corev1.RestartPolicyNever)
		equal(t, "activeDeadlineSeconds", *cron.Spec.JobTemplate.Spec.ActiveDeadlineSeconds, int64(300))
	})
	t.Run("only it mounts the standing credential", func(t *testing.T) {
		c := container(t, spec, "replace")
		equal(t, "Secret", secretOf(volume(t, spec, c, "/etc/ruralz/replacement")), release+"-control-replacement")
		if !slices.Contains(c.Args, "--credential=/etc/ruralz/replacement/token") {
			t.Errorf("args %q name another credential file", c.Args)
		}
		for _, p := range pods(m) {
			for _, v := range p.template.Spec.Volumes {
				if secretOf(v) == release+"-control-replacement" && p.owner != "CronJob "+cron.Name {
					t.Errorf("%s mounts the standing credential", p.owner)
				}
			}
		}
	})
}

// TestHelperArguments holds the names the helper gets to the objects the
// pods mount: the bootstrap and the replacement Job write the Secret and the
// ConfigMaps the init containers and the Nodes read, and look at the pods of
// the StatefulSet. Relays have no bootstrap Job, no install marker and no peers
// of their own release.
func TestHelperArguments(t *testing.T) {
	for _, name := range []string{"defaults", relayValues} {
		t.Run(name, func(t *testing.T) { helperArguments(t, render(t, name), name == relayValues) })
	}
}

func helperArguments(t *testing.T, m manifest, relays bool) {
	control := get[*appsv1.StatefulSet](t, m, release+"-control")
	spec := control.Spec.Template.Spec
	nodes := get[*appsv1.StatefulSet](t, m, release+"-nodes").Spec.Template.Spec
	var pins string
	for _, s := range volume(t, nodes, container(t, nodes, "ruralzd"), "/etc/ruralzd/enrollment").Projected.Sources {
		if s.ConfigMap != nil {
			pins = s.ConfigMap.Name
		}
	}
	cron := get[*batchv1.CronJob](t, m, release+"-control-replacement").Spec.JobTemplate.Spec.Template.Spec
	want := map[string]string{
		"--statefulset": control.Name,
		"--join-secret": secretOf(volume(t, spec, container(t, spec, "join"), "/etc/ruralz/join")),
		"--pins":        pins,
		"--selector":    strings.Join([]string{"app.kubernetes.io/name=ruralz", "app.kubernetes.io/instance=" + release, "app.kubernetes.io/component=control"}, ","),
		"--labels":      strings.Join([]string{"app.kubernetes.io/name=ruralz", "app.kubernetes.io/instance=" + release, "app.kubernetes.io/managed-by=ruralz-control-kube"}, ","),
		// Named in what the Jobs report when it is missing.
		"--replacement-secret": secretOf(volume(t, cron, container(t, cron, "replace"), "/etc/ruralz/replacement")),
	}
	jobs := []corev1.Container{container(t, cron, "replace")}
	if !relays {
		want["--marker"] = configMapOf(volume(t, spec, container(t, spec, "volume"), "/etc/ruralz/installed"))
		jobs = append(jobs, container(t, job(t, m).Spec.Template.Spec, "bootstrap"))
	}
	for _, c := range jobs {
		got := map[string]string{}
		for _, a := range c.Args[1:] {
			if k, v, ok := strings.Cut(a, "="); ok && (want[k] != "" || k == "--marker") {
				got[k] = v
			}
		}
		equal(t, c.Name+": arguments", got, want)
	}
	peers := control.Spec.ServiceName + ".$(POD_NAMESPACE).svc"
	for _, c := range []corev1.Container{container(t, spec, "volume"), container(t, cron, "replace")} {
		if slices.Contains(c.Args, "--peers="+peers) == relays {
			t.Errorf("%s: args %q, and the peers are at %s", c.Name, c.Args, peers)
		}
	}
}

// TestControlServices holds the T4 row "ruralz-control Services", those of the
// conversion webhook and of the relays of other Regions included.
func TestControlServices(t *testing.T) {
	m := renderChart(t, webhookChart(t, true), "", "defaults")
	spec := get[*appsv1.StatefulSet](t, m, release+"-control").Spec.Template.Spec
	for name, port := range map[string]int32{"api": 8090, "stream": 8091, "peers": 8092, "relays": 8092, "webhook": 8093} {
		s := get[*corev1.Service](t, m, release+"-control-"+name)
		equal(t, name+": type", s.Spec.Type, corev1.ServiceTypeClusterIP)
		equal(t, name+": number of ports", len(s.Spec.Ports), 1)
		equal(t, name+": port", s.Spec.Ports[0].Port, port)
		equal(t, name+": pod port", targetPort(t, container(t, spec, "ruralz-control"), s.Spec.Ports[0].TargetPort), port)
		// A replica dials its peers before any of them is ready; clients and
		// relays reach ready replicas alone.
		equal(t, name+": publishNotReadyAddresses", s.Spec.PublishNotReadyAddresses, name == "peers")
		equal(t, name+": headless", s.Spec.ClusterIP == corev1.ClusterIPNone, name == "peers")
	}
	if n := len(all[*corev1.Service](m)); n != 6 {
		t.Errorf("%d Services, want the five of ruralz-control and the Nodes'", n)
	}
	// Without relays to dial it a release has no Service for them.
	if s, has := find[*corev1.Service](renderChart(t, multiRegionChart(t, false), "", "defaults"), release+"-control-relays"); has {
		t.Errorf("the chart of a release that serves no relays renders the Service %s", s.Name)
	}
}

// targetPort returns the port number a named target port reaches.
func targetPort(t *testing.T, c corev1.Container, p intstr.IntOrString) int32 {
	t.Helper()
	for _, cp := range c.Ports {
		if cp.Name == p.StrVal {
			return cp.ContainerPort
		}
	}
	t.Errorf("%s has no port %s", c.Name, p.String())
	return 0
}

// TestNodeStatefulSet holds the T4 row "Node StatefulSet".
func TestNodeStatefulSet(t *testing.T) {
	eachValues(t, func(t *testing.T, name string, m manifest) {
		set := get[*appsv1.StatefulSet](t, m, release+"-nodes")
		spec := set.Spec.Template.Spec
		c := container(t, spec, "ruralzd")
		equal(t, "podManagementPolicy", set.Spec.PodManagementPolicy, appsv1.ParallelPodManagement)
		equal(t, "updateStrategy", set.Spec.UpdateStrategy.Type, appsv1.RollingUpdateStatefulSetStrategyType)
		equal(t, "maxUnavailable", set.Spec.UpdateStrategy.RollingUpdate.MaxUnavailable, get[*policyv1.PodDisruptionBudget](t, m, set.Name).Spec.MaxUnavailable)
		if set.Spec.Replicas != nil {
			t.Errorf("replicas is %d: an upgrade would undo what the HorizontalPodAutoscaler set", *set.Spec.Replicas)
		}
		get[*corev1.Service](t, m, set.Spec.ServiceName)
		dataOnVolume(t, c)
		equal(t, "secret root", secretOf(volume(t, spec, c, env(c)["RURALZ_SECRET_ROOT"])), release+"-nodes-secrets")
		equal(t, "files", secretOf(volume(t, spec, c, "/etc/ruralzd/files")), release+"-nodes-files")
		equal(t, "admin files", secretOf(volume(t, spec, c, "/etc/ruralzd/admin")), release+"-nodes-admin")
		equal(t, "environment", c.EnvFrom[0].SecretRef.Name, release+"-nodes-env")
		for _, e := range c.Env {
			if e.Name == "RURALZ_ZONE" {
				equal(t, "RURALZ_ZONE", e.ValueFrom.FieldRef.FieldPath, "metadata.labels['topology.kubernetes.io/zone']")
			}
		}
		equal(t, "RURALZ_REGION", env(c)["RURALZ_REGION"], map[string]string{"large": "eu-west-1", relayValues: "us-east-1"}[name])

		// The scheme of RURALZ_CONFIG selects the mode.
		config := map[string]string{
			"defaults": "ruralz-control://" + release + "-control-stream." + namespace + ".svc:8091", "crd": "ruralz-control://" + release + "-control-stream." + namespace + ".svc:8091",
			"large": "ruralz-control://" + release + "-control-stream." + namespace + ".svc:8091", "nodes-only": "ruralz-control://control.shop.example:8091",
			"file-oci": "oci://registry.shop.example/shop/bundle:prod", "file-path": "/etc/ruralzd/files/bundle.yaml",
			relayValues: "ruralz-control://" + release + "-control-stream." + namespace + ".svc:8091,control.shop.example:8091",
		}[name]
		equal(t, "RURALZ_CONFIG", env(c)["RURALZ_CONFIG"], config)
		token := env(c)["RURALZ_ENROLLMENT_TOKEN_FILE"]
		if !strings.HasPrefix(config, "ruralz-control://") {
			equal(t, "RURALZ_ENROLLMENT_TOKEN_FILE", token, "")
			for _, v := range spec.Volumes {
				if v.Projected != nil {
					t.Errorf("a file-mode Node mounts %s", v.Name)
				}
			}
			return
		}
		projected := volume(t, spec, c, filepath.Dir(token)).Projected
		equal(t, "sources of the projected volume", len(projected.Sources), 2)
		sa, pins := projected.Sources[0].ServiceAccountToken, projected.Sources[1].ConfigMap
		equal(t, "audience", sa.Audience, "ruralz-control")
		equal(t, "token file", sa.Path, filepath.Base(token))
		equal(t, "token lifetime", *sa.ExpirationSeconds, int64(3600))
		equal(t, "fingerprints", pins.Name, release+"-enrollment-pins")
		equal(t, "fingerprint files", pins.Items, []corev1.KeyToPath{{Key: "serverCaSha256", Path: "serverCaSha256"}, {Key: "trustRootSha256", Path: "trustRootSha256"}})
		if pins.Optional != nil {
			t.Error("a pod starts without the fingerprints, and would dial a Ruralz Control it cannot verify")
		}
	})
}

// TestNodeAddress holds the Nodes' default address to the Service of port
// 8091 the chart renders.
func TestNodeAddress(t *testing.T) {
	m := render(t, "")
	spec := get[*appsv1.StatefulSet](t, m, release+"-nodes").Spec.Template.Spec
	host, ok := strings.CutPrefix(env(container(t, spec, "ruralzd"))["RURALZ_CONFIG"], "ruralz-control://")
	name, _, _ := strings.Cut(host, ".")
	s := get[*corev1.Service](t, m, name)
	if !ok || host != fmt.Sprintf("%s.%s.svc:%d", s.Name, s.Namespace, s.Spec.Ports[0].Port) {
		t.Errorf("the Nodes dial %s, which is not the Service %s", host, s.Name)
	}
}

// TestZoneSpread holds the T4 row "Zone spread".
func TestZoneSpread(t *testing.T) {
	eachValues(t, func(t *testing.T, _ string, m manifest) {
		for _, set := range all[*appsv1.StatefulSet](m) {
			got := map[string]corev1.UnsatisfiableConstraintAction{}
			for _, c := range set.Spec.Template.Spec.TopologySpreadConstraints {
				equal(t, set.Name+": maxSkew", c.MaxSkew, int32(1))
				got[c.TopologyKey] = c.WhenUnsatisfiable
			}
			equal(t, set.Name+": constraints", got, map[string]corev1.UnsatisfiableConstraintAction{
				corev1.LabelTopologyZone: corev1.DoNotSchedule, corev1.LabelHostname: corev1.ScheduleAnyway,
			})
		}
	})
}

// TestNodeService holds the T4 row "Node Service": the ports for HTTP/3 and for
// devices are there with their switches alone.
func TestNodeService(t *testing.T) {
	eachValues(t, func(t *testing.T, name string, m manifest) {
		s := get[*corev1.Service](t, m, release+"-nodes")
		equal(t, "type", s.Spec.Type, corev1.ServiceTypeLoadBalancer)
		// source.ip and per-client limits read the client's own address.
		equal(t, "externalTrafficPolicy", s.Spec.ExternalTrafficPolicy, corev1.ServiceExternalTrafficPolicyLocal)
		want := []string{"http 8080/TCP", "https 8443/TCP"}
		if name == "large" {
			want = append(want, "http3 8443/UDP", "mqtt 1883/TCP", "mqtts 8883/TCP")
		}
		nodePorts(t, m, want...)
	})
}

// TestNodePortSwitches holds the same row for each switch by itself: it opens
// its own port, and no other. UDP 8443 has one since not every load balancer
// serves it beside TCP, and the ports for devices since few Bundles have a
// listener for them, and the one of an mqtt listener is cleartext.
func TestNodePortSwitches(t *testing.T) {
	for value, port := range map[string]string{
		"nodes.http3": "http3 8443/UDP", "nodes.mqtt": "mqtt 1883/TCP", "nodes.mqtts": "mqtts 8883/TCP",
	} {
		t.Run(value, func(t *testing.T) {
			nodePorts(t, render(t, "", "--set", value+"=true"), "http 8080/TCP", "https 8443/TCP", port)
		})
	}
}

// nodePorts checks that the Service of the Nodes has the ports of want, each a
// name with a number and a protocol, and that each leads to the port of the
// pods that has the same.
func nodePorts(t *testing.T, m manifest, want ...string) {
	t.Helper()
	c := container(t, get[*appsv1.StatefulSet](t, m, release+"-nodes").Spec.Template.Spec, "ruralzd")
	var ports, targets []string
	for _, p := range get[*corev1.Service](t, m, release+"-nodes").Spec.Ports {
		ports = append(ports, fmt.Sprintf("%s %d/%s", p.Name, p.Port, cmp.Or(p.Protocol, corev1.ProtocolTCP)))
		targets = append(targets, fmt.Sprintf("%s %d/%s", p.Name, targetPort(t, c, p.TargetPort), targetProtocol(c, p.TargetPort)))
	}
	equal(t, "ports", ports, want)
	equal(t, "pod ports", targets, want)
}

// targetProtocol returns the protocol of the port a named target port reaches.
func targetProtocol(c corev1.Container, p intstr.IntOrString) corev1.Protocol {
	for _, cp := range c.Ports {
		if cp.Name == p.StrVal {
			return cmp.Or(cp.Protocol, corev1.ProtocolTCP)
		}
	}
	return ""
}

// clientMerge returns live, the object rendered as before and completed by the
// API server, once a client-side merge took it to after: the upgrade of
// Helm 3, and of Helm 4 for a release Helm 3 installed.
func clientMerge[T any](t *testing.T, before, after, live T) T {
	t.Helper()
	var docs [3][]byte
	for i, v := range []T{before, after, live} {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		docs[i] = b
	}
	var out T
	meta, err := strategicpatch.NewPatchMetaFromStruct(out)
	if err != nil {
		t.Fatal(err)
	}
	patch, err := strategicpatch.CreateThreeWayMergePatch(docs[0], docs[1], docs[2], meta, true)
	if err != nil {
		t.Fatal(err)
	}
	b, err := strategicpatch.StrategicMergePatchUsingLookupPatchMeta(docs[2], patch, meta)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestHTTP3SwitchKeepsHTTPS turns nodes.http3 on and off by a client-side
// merge, which knows the ports of a Service and of a container by their number
// alone, so the TCP and the UDP port 8443 are one to it: whatever becomes of
// the UDP port, the Service and the pods keep the TCP one.
func TestHTTP3SwitchKeepsHTTPS(t *testing.T) {
	off, on := render(t, ""), render(t, "", "--set", "nodes.http3=true")
	for _, tt := range []struct {
		name          string
		before, after manifest
	}{{"on", off, on}, {"off", on, off}} {
		t.Run(tt.name, func(t *testing.T) {
			// The API server names the protocol of every port.
			before, after := get[*corev1.Service](t, tt.before, release+"-nodes").Spec, get[*corev1.Service](t, tt.after, release+"-nodes").Spec
			live := before.DeepCopy()
			for i := range live.Ports {
				live.Ports[i].Protocol = cmp.Or(live.Ports[i].Protocol, corev1.ProtocolTCP)
			}
			has := func(p corev1.ServicePort) bool {
				return p.Name == "https" && p.Port == 8443 && cmp.Or(p.Protocol, corev1.ProtocolTCP) == corev1.ProtocolTCP && p.TargetPort.StrVal == "https"
			}
			if got := clientMerge(t, before, after, *live).Ports; !slices.ContainsFunc(got, has) {
				t.Errorf("the Service has the ports %+v, without https", got)
			}

			pod := func(m manifest) *corev1.PodSpec {
				return &get[*appsv1.StatefulSet](t, m, release+"-nodes").Spec.Template.Spec
			}
			running := pod(tt.before).DeepCopy()
			for _, c := range running.Containers {
				for i, p := range c.Ports {
					c.Ports[i].Protocol = cmp.Or(p.Protocol, corev1.ProtocolTCP)
				}
			}
			c := container(t, clientMerge(t, *pod(tt.before), *pod(tt.after), *running), "ruralzd")
			https := intstr.FromString("https")
			equal(t, "pod port", targetPort(t, c, https), int32(8443))
			equal(t, "pod protocol", targetProtocol(c, https), corev1.ProtocolTCP)
		})
	}
}

// TestProbes holds the T4 row "Probes": /readyz and /healthz on the admin
// port, and a readiness probe that finds a Drain within the 5 s a Node
// still accepts connections.
func TestProbes(t *testing.T) {
	eachValues(t, func(t *testing.T, _ string, m manifest) {
		for _, set := range all[*appsv1.StatefulSet](m) {
			for _, c := range set.Spec.Template.Spec.Containers {
				port := map[string]int32{"ruralzd": 9901, "ruralz-control": 9902}[c.Name]
				for name, probe := range map[string]*corev1.Probe{"/healthz startup": c.StartupProbe, "/healthz liveness": c.LivenessProbe, "/readyz readiness": c.ReadinessProbe} {
					path, _, _ := strings.Cut(name, " ")
					equal(t, c.Name+": "+name+" path", probe.HTTPGet.Path, path)
					equal(t, c.Name+": "+name+" port", targetPort(t, c, probe.HTTPGet.Port), port)
					equal(t, c.Name+": "+name+" scheme", probe.HTTPGet.Scheme, corev1.URISchemeHTTP)
				}
				if r := c.ReadinessProbe; r.PeriodSeconds*r.FailureThreshold > 5 {
					t.Errorf("%s: readiness takes %d s to find a Drain, more than 5 s", c.Name, r.PeriodSeconds*r.FailureThreshold)
				}
			}
		}
	})
}

// TestAutoscaler holds the T4 row "HorizontalPodAutoscaler".
func TestAutoscaler(t *testing.T) {
	seconds := func(n int32) *int32 { return &n }
	t.Run("defaults", func(t *testing.T) {
		h := get[*autoscalingv2.HorizontalPodAutoscaler](t, render(t, "defaults"), release+"-nodes")
		equal(t, "target", h.Spec.ScaleTargetRef, autoscalingv2.CrossVersionObjectReference{APIVersion: "apps/v1", Kind: "StatefulSet", Name: release + "-nodes"})
		equal(t, "minReplicas", *h.Spec.MinReplicas, int32(3))
		equal(t, "maxReplicas", h.Spec.MaxReplicas, int32(6))
		equal(t, "metrics", h.Spec.Metrics, []autoscalingv2.MetricSpec{{
			Type:     autoscalingv2.ResourceMetricSourceType,
			Resource: &autoscalingv2.ResourceMetricSource{Name: corev1.ResourceCPU, Target: autoscalingv2.MetricTarget{Type: autoscalingv2.UtilizationMetricType, AverageUtilization: seconds(53)}},
		}})
		equal(t, "behavior", h.Spec.Behavior, &autoscalingv2.HorizontalPodAutoscalerBehavior{ScaleDown: &autoscalingv2.HPAScalingRules{
			StabilizationWindowSeconds: seconds(300),
			Policies:                   []autoscalingv2.HPAScalingPolicy{{Type: autoscalingv2.PodsScalingPolicy, Value: 1, PeriodSeconds: 300}},
		}})
	})
	t.Run("the values pass to it", func(t *testing.T) {
		scale := scaling(t, "large")
		h := get[*autoscalingv2.HorizontalPodAutoscaler](t, render(t, "large"), release+"-nodes")
		equal(t, "minReplicas", *h.Spec.MinReplicas, int32(12))
		equal(t, "maxReplicas", h.Spec.MaxReplicas, int32(60))
		if len(scale.Metrics) != 5 || !reflect.DeepEqual(canonical(t, h.Spec.Metrics), canonical(t, scale.Metrics)) {
			t.Errorf("metrics = %+v, want the %d of the values", h.Spec.Metrics, len(scale.Metrics))
		}
		equal(t, "scaleUp", h.Spec.Behavior.ScaleUp, scale.Behavior.ScaleUp)
		equal(t, "scaleDown of a zone of twelve", h.Spec.Behavior.ScaleDown.Policies, []autoscalingv2.HPAScalingPolicy{{Type: autoscalingv2.PodsScalingPolicy, Value: 4, PeriodSeconds: 300}})
	})
	t.Run("a scaleDown of the operator's stands alone", func(t *testing.T) {
		m := render(t, "", "--set-json", `nodes.autoscaling.behavior={"scaleDown":{"selectPolicy":"Disabled"}}`)
		disabled := autoscalingv2.DisabledPolicySelect
		equal(t, "behavior", get[*autoscalingv2.HorizontalPodAutoscaler](t, m, release+"-nodes").Spec.Behavior,
			&autoscalingv2.HorizontalPodAutoscalerBehavior{ScaleDown: &autoscalingv2.HPAScalingRules{SelectPolicy: &disabled}})
	})
}

// TestZoneShare holds what an update, an eviction and a scale-down may take
// of the Nodes to one zone's share at minimum scale, at least one Node.
func TestZoneShare(t *testing.T) {
	for minimum, share := range map[int]int32{1: 1, 2: 1, 3: 1, 5: 1, 6: 2, 12: 4, 30: 10} {
		m := render(t, "", "--set", fmt.Sprintf("nodes.autoscaling.minReplicas=%d,nodes.autoscaling.maxReplicas=60", minimum))
		want := intstr.FromInt32(share)
		equal(t, fmt.Sprintf("%d Nodes: maxUnavailable of the StatefulSet", minimum), get[*appsv1.StatefulSet](t, m, release+"-nodes").Spec.UpdateStrategy.RollingUpdate.MaxUnavailable, &want)
		equal(t, fmt.Sprintf("%d Nodes: maxUnavailable of the PodDisruptionBudget", minimum), get[*policyv1.PodDisruptionBudget](t, m, release+"-nodes").Spec.MaxUnavailable, &want)
		equal(t, fmt.Sprintf("%d Nodes: scale-down", minimum), get[*autoscalingv2.HorizontalPodAutoscaler](t, m, release+"-nodes").Spec.Behavior.ScaleDown.Policies[0].Value, share)
	}
}

// TestDisruptionBudgets holds the T4 row "PodDisruptionBudgets": one
// ruralz-control pod, whatever their number, which keeps the quorum, and of two
// relays one.
func TestDisruptionBudgets(t *testing.T) {
	one := intstr.FromInt32(1)
	for _, name := range []string{"defaults", "large", relayValues} {
		b := get[*policyv1.PodDisruptionBudget](t, render(t, name), release+"-control")
		equal(t, name+": maxUnavailable", b.Spec.MaxUnavailable, &one)
		if b.Spec.MinAvailable != nil {
			t.Errorf("%s: minAvailable is set too", name)
		}
	}
}

// TestTermination holds the T4 row "Termination"
// (docs/operations/02-zero-downtime-upgrades-and-hot-reload.md "Drain
// timeline defaults"): a Node has the 5 s its endpoints take to update and
// the 30 s its Drain takes, a replica its leadership transfer and close.
func TestTermination(t *testing.T) {
	m := render(t, "defaults")
	nodes := get[*appsv1.StatefulSet](t, m, release+"-nodes").Spec.Template.Spec
	equal(t, "grace period of a Node", *nodes.TerminationGracePeriodSeconds, int64(45))
	equal(t, "preStop of a Node", container(t, nodes, "ruralzd").Lifecycle.PreStop, &corev1.LifecycleHandler{Sleep: &corev1.SleepAction{Seconds: 5}})
	for role, m := range map[string]manifest{"replica": m, "relay": render(t, relayValues)} {
		control := get[*appsv1.StatefulSet](t, m, release+"-control").Spec.Template.Spec
		equal(t, "grace period of a "+role, *control.TerminationGracePeriodSeconds, int64(30))
	}
}

// rights renders the rules of a Role as "verbs resources [names]".
func rights(rules []rbacv1.PolicyRule) []string {
	var out []string
	for _, r := range rules {
		s := strings.Join(r.Verbs, ",") + " "
		for i, res := range r.Resources {
			if i > 0 {
				s += ","
			}
			s += res
			if g := strings.Join(r.APIGroups, ","); g != "" {
				s += "." + g
			}
		}
		if len(r.ResourceNames) > 0 {
			s += " [" + strings.Join(r.ResourceNames, " ") + "]"
		}
		if len(r.NonResourceURLs) > 0 {
			s += " " + strings.Join(r.NonResourceURLs, " ")
		}
		out = append(out, s)
	}
	return out
}

// grants returns every rule the chart grants, by the Role that holds it, and
// the service accounts whose pods get a token of the Kubernetes API. It fails t
// for a Role that is not bound to the one service account it is for.
func grants(t *testing.T, m manifest) map[string][]string {
	t.Helper()
	got := map[string][]string{}
	bound := map[string]string{}
	for _, o := range all[*rbacv1.Role](m) {
		got["Role "+o.Namespace+"/"+o.Name] = rights(o.Rules)
	}
	for _, o := range all[*rbacv1.ClusterRole](m) {
		got["ClusterRole /"+o.Name] = rights(o.Rules)
	}
	subject := func(id string, ref rbacv1.RoleRef, name string, subjects []rbacv1.Subject) {
		equal(t, id+": role", ref.Name, name)
		if len(subjects) != 1 || subjects[0].Kind != "ServiceAccount" || subjects[0].Namespace != namespace {
			t.Errorf("%s: subjects %v, want one service account of %s", id, subjects, namespace)
			return
		}
		get[*corev1.ServiceAccount](t, m, subjects[0].Name)
		bound[ref.Kind+" "+id] = subjects[0].Name
	}
	for _, o := range all[*rbacv1.RoleBinding](m) {
		subject(o.Namespace+"/"+o.Name, o.RoleRef, o.Name, o.Subjects)
	}
	for _, o := range all[*rbacv1.ClusterRoleBinding](m) {
		subject("/"+o.Name, o.RoleRef, o.Name, o.Subjects)
	}
	for id := range got {
		account := bound[id]
		if account == "" || !strings.Contains(id, account) {
			t.Errorf("%s is bound to %q", id, account)
		}
	}

	// A pod gets a token of the Kubernetes API only when it calls it:
	// the Jobs always do.
	for _, p := range pods(m) {
		account := get[*corev1.ServiceAccount](t, m, p.template.Spec.ServiceAccountName)
		equal(t, account.Name+": automountServiceAccountToken", *account.AutomountServiceAccountToken, false)
		token := *p.template.Spec.AutomountServiceAccountToken
		if strings.HasPrefix(p.owner, "StatefulSet") {
			if token {
				got["ServiceAccount token of "+account.Name+" "] = nil
			}
			continue
		}
		equal(t, p.owner+": automountServiceAccountToken", token, true)
	}
	return got
}

// TestRBAC holds the T4 row "RBAC": every rule the chart grants, by the
// Role that holds it, in the chart of a release without the conversion webhook
// and in that of one with it.
func TestRBAC(t *testing.T) {
	jobs := map[string][]string{
		"Role edge/shop-control-bootstrap": {
			"list pods", "create secrets,configmaps", "get,update secrets [shop-control-join]",
			"get,update configmaps [shop-enrollment-pins shop-control-installed]",
		},
		"Role edge/shop-control-replacement": {
			"list pods", "create secrets,configmaps", "get,update secrets [shop-control-join]",
			"get,update configmaps [shop-enrollment-pins]", "get configmaps [shop-control-installed]",
		},
	}
	kinds := []string{"gateways", "routes", "upstreams", "policies", "plugins", "consumers", "aiproviders", "aimodels"}
	crds := func(kinds ...string) []string {
		read, status := make([]string, 0, len(kinds)), make([]string, 0, len(kinds))
		for _, k := range kinds {
			read, status = append(read, k+".ruralz.io"), append(status, k+"/status.ruralz.io")
		}
		return []string{"list,watch " + strings.Join(read, ","), "patch " + strings.Join(status, ",")}
	}
	with := func(more map[string][]string) map[string][]string {
		out := maps.Clone(jobs)
		maps.Copy(out, more)
		return out
	}
	control := []string{"environments", "clusters"}
	names := make([]string, 0, len(kinds)+len(control))
	for _, k := range slices.Concat(kinds, control) {
		names = append(names, k+".ruralz.io")
	}
	for _, webhook := range []bool{false, true} {
		cluster := crds(control...)
		want := map[string]map[string][]string{
			"defaults": jobs, "large": jobs, "nodes-only": {}, "file-path": {},
			"crd": with(map[string][]string{
				"Role shop-staging/shop-control-crds":   crds(kinds...),
				"Role shop-prod/shop-control-crds":      crds(kinds...),
				"ClusterRole /edge-shop-control-crds":   cluster,
				"ServiceAccount token of shop-control ": nil,
			}),
			"file-oci": {
				"Role edge/shop-nodes-secrets":        {"get,watch secrets [oidc-client partner.keys]"},
				"Role shop/shop-nodes-discovery":      {"list,watch endpointslices.discovery.k8s.io"},
				"Role payments/shop-nodes-discovery":  {"list,watch endpointslices.discovery.k8s.io"},
				"ServiceAccount token of shop-nodes ": nil,
			},
			// No right to the definitions, and its one token checks the Nodes'
			// service account tokens.
			relayValues: {
				"Role edge/shop-control-replacement": {
					"list pods", "create secrets,configmaps", "get,update secrets [shop-control-join]",
					"get,update configmaps [shop-enrollment-pins shop-control-relay-ids]",
				},
				"ServiceAccount token of shop-control ": nil,
			},
		}
		if webhook {
			definitions := "get,patch customresourcedefinitions.apiextensions.k8s.io [" + strings.Join(names, " ") + "]"
			want["crd"]["ClusterRole /edge-shop-control-crds"] = append(cluster, definitions)
			want["crd"]["ClusterRole /edge-shop-control-cleanup"] = []string{definitions}
		}
		chart := webhookChart(t, webhook)
		for _, name := range valuesFiles(t) {
			t.Run(fmt.Sprintf("%s, conversion webhook %t", name, webhook), func(t *testing.T) {
				equal(t, "rights", grants(t, renderChart(t, chart, "", name)), want[name])
			})
		}
	}
}

// TestSizing holds the defaults to
// docs/operations/01-deployment-topologies.md "Sizing defaults" and
// GOMEMLIMIT to 90% of the memory limit.
func TestSizing(t *testing.T) {
	m := render(t, "")
	resources := func(cpu string) corev1.ResourceRequirements {
		l := corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu), corev1.ResourceMemory: resource.MustParse("4Gi")}
		return corev1.ResourceRequirements{Requests: l, Limits: l}
	}
	control := get[*appsv1.StatefulSet](t, m, release+"-control")
	for _, c := range containers(control.Spec.Template.Spec) {
		equal(t, c.Name+": resources", c.Resources, resources("2"))
	}
	nodes := get[*appsv1.StatefulSet](t, m, release+"-nodes")
	equal(t, "ruralzd: resources", container(t, nodes.Spec.Template.Spec, "ruralzd").Resources, resources("4"))
	equal(t, "ruralzd: volume", nodes.Spec.VolumeClaimTemplates[0].Spec.Resources.Requests.Storage().String(), "1Gi")

	for limit, want := range map[string]string{
		"4Gi": "3686MiB", "13Gi": "11981MiB", "10Gi": "9216MiB", "4096Mi": "3686MiB", "1.5Gi": "1382MiB", "1Ti": "943718MiB",
		"4194304Ki": "3686MiB", "4G": "3433MiB", "512M": "439MiB", "8000000k": "6866MiB", "8000000000": "6866MiB",
	} {
		m := render(t, "", "--set-string", "control.resources.limits.memory="+limit+",nodes.resources.limits.memory="+limit)
		for set, c := range map[string]string{release + "-control": "ruralz-control", release + "-nodes": "ruralzd"} {
			got := env(container(t, get[*appsv1.StatefulSet](t, m, set).Spec.Template.Spec, c))["GOMEMLIMIT"]
			equal(t, c+": GOMEMLIMIT at "+limit, got, want)
		}
	}
	large := render(t, "large")
	equal(t, "volume of control.persistence.size", get[*appsv1.StatefulSet](t, large, release+"-control").Spec.VolumeClaimTemplates[0].Spec.Resources.Requests.Storage().String(), "100Gi")
	node := container(t, get[*appsv1.StatefulSet](t, large, release+"-nodes").Spec.Template.Spec, "ruralzd")
	equal(t, "requests of nodes.resources", node.Resources.Requests.Cpu().String(), "3500m")
	equal(t, "limits of nodes.resources", len(node.Resources.Limits), 1)
}

// TestImages holds the image tags to the values, and to appVersion without
// one: each is pinned by itself, so an upgrade moves Ruralz Control first.
func TestImages(t *testing.T) {
	image := func(m manifest, set, c string) string {
		return container(t, get[*appsv1.StatefulSet](t, m, release+set).Spec.Template.Spec, c).Image
	}
	m := render(t, "large")
	const control = "ghcr.io/ravindu-rev/ruralz-control:0.3.0@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	equal(t, "ruralz-control", image(m, "-control", "ruralz-control"), control)
	equal(t, "ruralzd", image(m, "-nodes", "ruralzd"), "ghcr.io/ravindu-rev/ruralzd:0.2.0")
	equal(t, "bootstrap Job", container(t, job(t, m).Spec.Template.Spec, "bootstrap").Image, control)
	equal(t, "ruralzd without a tag", image(render(t, ""), "-nodes", "ruralzd"), "ghcr.io/ravindu-rev/ruralzd:0.0.0-dev")
}

// copyChart copies the chart into a directory of t.
func copyChart(t testing.TB) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "ruralz")
	if err := os.CopyFS(dir, os.DirFS(chartDir)); err != nil {
		t.Fatal(err)
	}
	return dir
}

// TestUpgradeReplacesNoPodByItself renders two versions of the chart with
// the same images: a pod template that changed would replace every pod, and
// a volume claim that changed would refuse the upgrade.
func TestUpgradeReplacesNoPodByItself(t *testing.T) {
	dir := copyChart(t)
	file := filepath.Join(dir, "Chart.yaml")
	b, err := os.ReadFile(file) //nolint:gosec // G304: the copy under t.TempDir.
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(strings.ReplaceAll(string(b), "0.0.0-dev", "9.9.9")), 0o600); err != nil { //nolint:gosec // G703: a file under t.TempDir.
		t.Fatal(err)
	}
	tags := []string{"--set", "control.image.tag=1.0.0,nodes.image.tag=1.0.0"}
	before, after := render(t, "", tags...), renderChart(t, dir, "", "", tags...)
	equal(t, "chart version", get[*corev1.Service](t, after, release+"-nodes").Labels["app.kubernetes.io/version"], "9.9.9")
	for _, set := range all[*appsv1.StatefulSet](before) {
		equal(t, set.Name+": spec", get[*appsv1.StatefulSet](t, after, set.Name).Spec, set.Spec)
	}
	equal(t, "bootstrap Job", job(t, after).Name, job(t, before).Name)
}

// TestNames renders the longest release name with either role: every name built
// on it fits its object, a Job and a Service 63 characters and a CronJob 52.
func TestNames(t *testing.T) {
	long, chart := strings.Repeat("r", 32), webhookChart(t, true)
	for role, args := range map[string][]string{"replicas": {"--set-json", bindings}, "relays": {"--values", filepath.Join(valuesDir, relayValues+".yaml")}} {
		out, errs, err := helm(t, "", append([]string{"template", long, chart, "--namespace", strings.Repeat("n", 63)}, args...)...)
		if err != nil {
			t.Fatalf("%s: helm template: %v\n%s", role, err, errs)
		}
		for _, o := range decode(t, out) {
			limit := 253
			switch kind(o) {
			case "Job", "Service":
				limit = 63
			case "CronJob", "StatefulSet":
				// A StatefulSet's pods carry its name and a hash as a label.
				limit = 52
			}
			if len(o.GetName()) > limit {
				t.Errorf("%s: %s %s has %d characters, more than %d", role, kind(o), o.GetName(), len(o.GetName()), limit)
			}
		}
	}
}

// TestDashboardsAndRules holds the chart to ship every file of
// deploy/grafana byte for byte, each in a ConfigMap the sidecars find, and
// those of Ruralz Control only when the release runs it.
func TestDashboardsAndRules(t *testing.T) {
	// Files named for Ruralz Control, whether the pack holds any yet or not.
	dir := copyChart(t)
	for name, body := range map[string]string{
		"dashboards/ruralz-control.json":   "{\n  \"title\": \"Ruralz Control\"\n}\n",
		"rules/ruralz-control.rules.yaml":  "groups:\n  - name: control\n    rules:\n      - alert: NoLeader\n        annotations:\n          summary: '{{ $labels.instance }}'\n",
		"dashboards/ruralz-new-panel.json": "{}\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, "files", "grafana", filepath.FromSlash(name)), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, tt := range []struct {
		values  string
		control bool
	}{{"defaults", true}, {"nodes-only", false}, {"file-oci", false}} {
		t.Run(tt.values, func(t *testing.T) {
			want := map[string]string{}
			for part, label := range map[string]string{"dashboards": "grafana_dashboard", "rules": "prometheus_rule"} {
				files, err := os.ReadDir(filepath.Join(dir, "files", "grafana", part))
				if err != nil {
					t.Fatal(err)
				}
				for _, f := range files {
					if strings.HasPrefix(f.Name(), "ruralz-control") && !tt.control {
						continue
					}
					b, err := os.ReadFile(filepath.Join(dir, "files", "grafana", part, f.Name())) //nolint:gosec // G304: the copy under t.TempDir.
					if err != nil {
						t.Fatal(err)
					}
					want[label+" "+f.Name()] = string(b)
				}
			}
			got := map[string]string{}
			for _, o := range all[*corev1.ConfigMap](renderChart(t, dir, "", tt.values)) {
				for _, label := range []string{"grafana_dashboard", "prometheus_rule"} {
					if o.Labels[label] != "1" {
						continue
					}
					equal(t, o.Name+": files", len(o.Data), 1)
					for name, body := range o.Data {
						got[label+" "+name] = body
					}
				}
			}
			equal(t, "files", keys(got), keys(want))
			for name, body := range want {
				if got[name] != body {
					t.Errorf("%s differs from the file", name)
				}
			}
		})
	}
}
