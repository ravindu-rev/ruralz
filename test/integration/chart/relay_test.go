// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package chart

import (
	"encoding/json"
	"fmt"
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
	"k8s.io/apimachinery/pkg/util/yaml"

	"github.com/ravindu-rev/ruralz/internal/control/config"
	"github.com/ravindu-rev/ruralz/internal/control/pki"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/netaddr"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/testkit/apiserver"
)

// A release of relays, which serves the Nodes of another Region than that of the
// replicas (docs/operations/01-deployment-topologies.md "T9: multi-region with
// Cells").

// multiRegion is the track whose exit has a release serve what a deployment of
// several Regions takes.
func multiRegion() milestone.Item {
	return milestone.Item{Milestone: 4, Track: milestone.MultiRegion}
}

// refuses fails t unless the chart in dir refuses a values file with more
// arguments, and says want.
func refuses(t *testing.T, want, dir, values string, args ...string) {
	t.Helper()
	out, errs, err := helm(t, "", arguments("template", dir, values, args...)...)
	switch {
	case err == nil:
		t.Errorf("the chart renders %d bytes, want the refusal %q", len(out), want)
	case !strings.Contains(errs, want):
		t.Errorf("helm says\n%s\nwant %q", errs, want)
	}
}

// relaysAddress is the address of the Service of a release's relays.
const relaysAddress = release + "-control-stream." + namespace + ".svc:8091"

// homeValues are the values of a release of relays that speak of the home
// Region, each with what it is.
func homeValues() map[string][]string {
	return map[string][]string{
		"control.relay.advertise":   {"--set", "control.relay.advertise=relays.shop.example:8091"},
		"control.relay.home.api":    {"--set", "control.relay.home.api=https://control.shop.example:8090"},
		"control.relay.home.stream": {"--set", "control.relay.home.stream=control.shop.example:8091"},
		"control.config.relay":      {"--set-json", `control.config.relay={"peers":["control-relays.shop.example:8092"]}`},
	}
}

// TestMultiRegionOfTheRelease holds the chart to the release it is of: it takes
// what a deployment of several Regions does from the release on that serves it,
// and refuses each value of it before, naming the value, the milestone and the
// track, while the pods that run go on. A release without Ruralz Control has
// none of it but the second address of its Nodes.
func TestMultiRegionOfTheRelease(t *testing.T) {
	type value struct {
		name, values string
		args         []string
	}
	tests := []value{
		{"control.role relay", relayValues, nil},
		{"control.config.controlStore.driver postgres", "defaults", onPostgres()},
		{"a second address in nodes.config", "nodes-only", []string{"--set-json", `nodes.config="ruralz-control://relays.shop.example:8091,control.shop.example:8091"`}},
	}
	for name, args := range homeValues() {
		tests = append(tests, value{name, "defaults", args})
	}
	off := multiRegionChart(t, false)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			refuses(t, tt.name+" is "+multiRegion().Tag()+", "+notServed, off, tt.values, tt.args...)
			_, errs, _ := helm(t, "", arguments("template", chartDir, tt.values, tt.args...)...)
			if refused, serves := strings.Contains(errs, notServed), milestone.Released().Serves(multiRegion()); refused == serves {
				t.Errorf("the chart refuses it as not served: %t, and its release serves it: %t: %s of templates/_helpers.tpl says which", refused, serves, servesMultiRegion)
			}
			if tt.values == "nodes-only" {
				return
			}
			without := append(slices.Clone(tt.args), "--set", "control.enabled=false,nodes.config=ruralz-control://control.shop.example:8091")
			if _, errs, err := helm(t, "", arguments("template", off, tt.values, without...)...); err != nil {
				t.Errorf("without Ruralz Control: %v\n%s", err, errs)
			}
		})
	}
}

// TestRoleAndDriver holds each combination of control.role and the driver of the
// Control Store to what the chart makes of it, in a release that serves several
// Regions and in one that does not: a replica has its Control Store on its
// volume or in PostgreSQL, and a relay has none, and so no driver.
func TestRoleAndDriver(t *testing.T) {
	charts := map[bool]string{false: multiRegionChart(t, false), true: multiRegionChart(t, true)}
	later := " is " + multiRegion().Tag() + ", " + notServed
	const none = "control.config.controlStore is a setting of replicas, and control.role is relay"
	drivers := map[string][]string{"unset": nil, "raft": {"--set", "control.config.controlStore.driver=raft"}, "postgres": onPostgres()}
	for _, tt := range []struct {
		role, driver string
		// before and with are what the chart says of a release that does not
		// serve several Regions and of one that does, empty where it takes the
		// values.
		before, with string
	}{
		{role: "replica", driver: "unset"},
		{role: "replica", driver: "raft"},
		{role: "replica", driver: "postgres", before: "control.config.controlStore.driver postgres" + later},
		{role: "relay", driver: "unset", before: "control.role relay" + later},
		{role: "relay", driver: "raft", before: "control.role relay" + later, with: none},
		{role: "relay", driver: "postgres", before: "control.role relay" + later, with: none},
	} {
		for serves, want := range map[bool]string{false: tt.before, true: tt.with} {
			t.Run(fmt.Sprintf("%s, driver %s, several Regions served %t", tt.role, tt.driver, serves), func(t *testing.T) {
				values := map[string]string{"replica": "defaults", "relay": relayValues}[tt.role]
				args := append([]string{"--set", "control.role=" + tt.role}, drivers[tt.driver]...)
				if want != "" {
					refuses(t, want, charts[serves], values, args...)
					return
				}
				m := renderChart(t, charts[serves], "", values, args...)
				spec := get[*appsv1.StatefulSet](t, m, release+"-control").Spec.Template.Spec
				var joins []string
				for _, c := range spec.InitContainers {
					if slices.Contains(c.Args, "--role=relay") != (tt.role == "relay") {
						t.Errorf("%s of a %s has the arguments %q", c.Name, tt.role, c.Args)
					}
					if c.Name == "join" {
						joins = append(joins, c.Name)
					}
				}
				equal(t, "the pods join", len(joins) == 1, tt.driver != "postgres")
				_, leads := find[*corev1.Service](m, release+"-control-relays")
				equal(t, "a Service leads relays to the pods", leads, serves && tt.role == "replica")
			})
		}
	}
}

// TestRefusedRelayValues holds the chart to refuse what neither role can have of
// the other, and what relays cannot do without, naming the value and what to do.
func TestRefusedRelayValues(t *testing.T) {
	chart := multiRegionChart(t, true)
	const alone = " is a setting of replicas, and control.role is relay: take it out, since a relay takes relay, registries, enrollment.serviceAccounts and telemetry alone"
	settings := schema(t).at("properties", "control", "properties", "config")
	ofReplica := func(name string, s schemaNode) {
		t.Run("control.config."+name+" of a relay", func(t *testing.T) {
			var value any
			if name == "pluginTrustPolicy" {
				// The rest of it is keys, of which there is no sample.
				value = map[string]any{"mode": sample(t, s.at("properties", "mode"))}
			} else {
				value = sample(t, s)
			}
			refuses(t, "control.config."+name+alone, chart, relayValues, "--set-json", "control.config."+name+"="+canonical(t, value))
		})
	}
	for _, name := range settings.properties() {
		switch s := settings.at("properties", name); name {
		case "relay", "registries", "telemetry":
		case "enrollment":
			for _, sub := range s.properties() {
				if sub != "serviceAccounts" {
					ofReplica(name+"."+sub, s.at("properties", sub))
				}
			}
		default:
			ofReplica(name, s)
		}
	}
	for name, args := range homeValues() {
		t.Run(name+" of a replica", func(t *testing.T) {
			refuses(t, name+" is for a release of relays, and control.role is replica: take it out, or set control.role to relay", chart, "defaults", args...)
		})
	}

	const (
		peers    = "control.config.relay.peers is required with control.role relay: name the replicas of the home Region as HOST:8092, or a load balancer in front of them, by a name that resolves here"
		clusters = "control.config.relay.clusters is required with control.relay.home.api: the replacement Job asks the home Region for join tokens that admit a relay to these Clusters"
		cleanup  = "control.cleanupJob is for a release of replicas, and control.role is relay: take it out, since relays have no conversion webhook to clean up"
		address  = "control.relay.home.stream is the second address of Nodes that dial this release's relays, and nodes.config names other addresses: leave nodes.config empty, or write the second address there, after a comma"
		twice    = "control.relay.home.stream is the address that this release's relays advertise, and a Node takes no address twice: name the Control Stream of the home Region there, or leave it empty"
		audience = `control.config.enrollment.serviceAccounts[0] admits the Nodes of this release for the audience "kubernetes", but their tokens are for the audience ruralz-control`
	)
	for _, tt := range []struct {
		name string
		args []string
		want string
	}{
		{"no process configuration", []string{"--set-json", "control.config={}"}, peers},
		{"no settings of a relay", []string{"--set-json", "control.config.relay={}"}, peers},
		{"no peer", []string{"--set-json", `control.config.relay={"clusters":["prod-us-east"]}`}, peers},
		{"no Cluster for the replacement Job", []string{"--set-json", `control.config.relay={"peers":["control-relays.shop.example:8092"]}`}, clusters},
		{"the clean-up Job", []string{"--set", "control.cleanupJob=true"}, cleanup},
		{"a clean-up by hand", []string{"--set", "control.cleanupJob=false"}, cleanup},
		{"a second address beside an address of the Nodes", []string{"--set", "nodes.config=ruralz-control://elsewhere.shop.example:8091"}, address},
		{"the Service of the relays as the second address", []string{"--set", "control.relay.home.stream=" + relaysAddress}, twice},
		{"the advertised address as the second one", []string{"--set", "control.relay.advertise=Control.shop.example:8091"}, twice},
		{"the Nodes admitted for another audience", []string{"--set", "control.config.enrollment.serviceAccounts[0].audience=kubernetes"}, audience},

		{"an unknown role", []string{"--set", "control.role=leader"}, "at '/control/role': value must be one of 'replica', 'relay'"},
		{"no pod", []string{"--set", "control.replicas=0"}, "at '/control/replicas': minimum: got 0, want 1"},
		{"a peer without a port", []string{"--set-json", `control.config.relay.peers=["control.shop.example"]`}, "at '/control/config/relay/peers/0': 'control.shop.example' does not match pattern"},
		{"a peer as a URL", []string{"--set-json", `control.config.relay.peers=["https://control.shop.example:8092"]`}, "at '/control/config/relay/peers/0': 'https://control.shop.example:8092' does not match pattern"},
		{"an empty peer", []string{"--set-json", `control.config.relay.peers=[""]`}, "at '/control/config/relay/peers/0': minLength: got 0, want 1"},
		{"an empty list of peers", []string{"--set-json", "control.config.relay.peers=[]"}, "at '/control/config/relay/peers': minItems: got 0, want 1"},
		{"a peer twice", []string{"--set-json", `control.config.relay.peers=["a.example:8092","b.example:8092","a.example:8092"]`}, "at '/control/config/relay/peers': items at 0 and 2 are equal"},
		{"a peer as text", []string{"--set", "control.config.relay.peers=a.example:8092"}, "at '/control/config/relay/peers': got string, want array"},
		{"a Cluster in capitals", []string{"--set-json", `control.config.relay.clusters=["Prod"]`}, "at '/control/config/relay/clusters/0': 'Prod' does not match pattern"},
		{"an empty list of Clusters", []string{"--set-json", "control.config.relay.clusters=[]"}, "at '/control/config/relay/clusters': minItems: got 0, want 1"},
		{"a Cluster twice", []string{"--set-json", `control.config.relay.clusters=["prod","prod"]`}, "at '/control/config/relay/clusters': items at 0 and 1 are equal"},
		{"101 Clusters", []string{"--set-json", "control.config.relay.clusters=" + canonical(t, clusterNames(101))}, "at '/control/config/relay/clusters': maxItems: got 101, want 100"},
		{"an unknown setting of a relay", []string{"--set", "control.config.relay.peer=a.example:8092"}, "at '/control/config/relay': additional properties 'peer' not allowed"},
		{"a cleartext REST API", []string{"--set", "control.relay.home.api=http://control.shop.example:8090"}, "at '/control/relay/home/api': 'http://control.shop.example:8090' does not match pattern"},
		{"a REST API with a path", []string{"--set", "control.relay.home.api=https://control.shop.example/ruralz"}, "at '/control/relay/home/api': 'https://control.shop.example/ruralz' does not match pattern"},
		{"a REST API with a user", []string{"--set", "control.relay.home.api=https://ops@control.shop.example"}, "at '/control/relay/home/api': 'https://ops@control.shop.example' does not match pattern"},
		{"a REST API at a port that is none", []string{"--set", "control.relay.home.api=https://control.shop.example:80900"}, "at '/control/relay/home/api': 'https://control.shop.example:80900' does not match pattern"},
		{"a Control Stream without a port", []string{"--set", "control.relay.home.stream=control.shop.example"}, "at '/control/relay/home/stream': 'control.shop.example' does not match pattern"},
		{"an advertised URL", []string{"--set", "control.relay.advertise=ruralz-control://relays.shop.example:8091"}, "at '/control/relay/advertise': 'ruralz-control://relays.shop.example:8091' does not match pattern"},
		{"peers beside the process configuration", []string{"--set-json", `control.relay.peers=["a.example:8092"]`}, "at '/control/relay': additional properties 'peers' not allowed"},
		{"an unknown address of the home Region", []string{"--set", "control.relay.home.peers=a.example:8092"}, "at '/control/relay/home': additional properties 'peers' not allowed"},
	} {
		t.Run(tt.name, func(t *testing.T) { refuses(t, tt.want, chart, relayValues, tt.args...) })
	}
}

// clusterNames returns n names of Clusters.
func clusterNames(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("cluster-%d", i)
	}
	return out
}

// TestSchemaOfAddresses holds the form that the schema demands of an address to
// that of the process which reads it: that of an address to dial, and the
// narrower one of an address whose host a certificate names.
func TestSchemaOfAddresses(t *testing.T) {
	control := schema(t).at("properties", "control", "properties")
	dialed := func(address string) error {
		_, err := netaddr.ParseHostPort(address)
		return err
	}
	advertised := func(address string) error {
		_, err := pki.CheckAdvertise(address)
		return err
	}
	for name, of := range map[string]struct {
		node  schemaNode
		reads func(address string) error
	}{
		"control.config.relay.peers[]": {control.at("config", "properties", "relay", "properties", "peers", "items"), dialed},
		"control.relay.home.stream":    {control.at("relay", "properties", "home", "properties", "stream"), dialed},
		"control.relay.advertise":      {control.at("relay", "properties", "advertise"), advertised},
	} {
		for _, address := range []string{
			"control.shop.example:8092", "control:1", "10.0.0.7:65535", "[2001:db8::7]:8092", "Control-1.Shop.example:8092", "xn--bcher-kva.example:443",
			"control.shop.example:08092", strings.Repeat("a", 63) + ".example:8092", strings.Repeat("a", 64) + ".example:8092",
			"control.shop.example.:8092", "control_1.shop.example:8092", "-control.example:8092", "control-.example:8092", "control..example:8092",
			"control.shop.example", ":8092", "control.shop.example:", "control.shop.example:0", "control.shop.example:65536", "control.shop.example:http",
			"https://control.shop.example:8092", "control.shop.example:8092/", "ops@control.shop.example:8092", "control shop:8092", "2001:db8::7:8092", "a:1,b:1",
		} {
			equal(t, fmt.Sprintf("%s admits %q", name, address), of.node.admits(address), of.reads(address) == nil)
		}
	}
}

// TestRelayObjects holds the objects of a release of relays by kind and name: it
// has none of those by which replicas serve their REST API, their peers and the
// conversion webhook, begin a deployment, read custom resources or clean up, and
// without control.relay.home.api none of the replacement Job either.
func TestRelayObjects(t *testing.T) {
	// Both of its switches on, so what is missing is missing for the role.
	chart := webhookChart(t, true)
	names := func(m manifest) (own, monitoring []string) {
		for _, o := range m.objects {
			id := kind(o) + " " + o.GetName()
			if component(o) == componentMonitoring {
				monitoring = append(monitoring, id)
			} else {
				own = append(own, id)
			}
		}
		slices.Sort(own)
		slices.Sort(monitoring)
		return own, monitoring
	}
	want := []string{
		"ConfigMap shop-control", "CronJob shop-control-replacement", "HorizontalPodAutoscaler shop-nodes",
		"PodDisruptionBudget shop-control", "PodDisruptionBudget shop-nodes",
		"Role shop-control-replacement", "RoleBinding shop-control-replacement",
		"Service shop-control-stream", "Service shop-nodes",
		"ServiceAccount shop-control", "ServiceAccount shop-control-replacement", "ServiceAccount shop-nodes",
		"StatefulSet shop-control", "StatefulSet shop-nodes",
	}
	own, monitoring := names(renderChart(t, chart, "", relayValues))
	equal(t, "objects", own, want)
	own, _ = names(renderChart(t, chart, "", relayValues, "--set", "control.relay.home.api="))
	equal(t, "objects without the address of the home Region's REST API", own, slices.DeleteFunc(want, func(id string) bool {
		return strings.HasSuffix(id, "-control-replacement")
	}))
	_, ofReplicas := names(renderChart(t, chart, "", "defaults"))
	equal(t, "dashboards and rules", monitoring, ofReplicas)
}

// TestRelayStatefulSet holds the StatefulSet of ruralz-control to what a relay
// runs with: two pods, which join each time that they find no relay on their
// volume, and serve the Control Stream and the admin port alone.
func TestRelayStatefulSet(t *testing.T) {
	const name = release + "-control"
	chart := webhookChart(t, true)
	m := renderChart(t, chart, "", relayValues)
	set := get[*appsv1.StatefulSet](t, m, name)
	spec := set.Spec.Template.Spec
	replicas := get[*appsv1.StatefulSet](t, renderChart(t, chart, "", "defaults"), name)
	t.Run("two pods, or those of control.replicas", func(t *testing.T) {
		equal(t, "replicas", *set.Spec.Replicas, int32(2))
		for _, n := range []int32{1, 3} {
			got := get[*appsv1.StatefulSet](t, renderChart(t, chart, "", relayValues, "--set", fmt.Sprintf("control.replicas=%d", n)), name)
			equal(t, "replicas of control.replicas", *got.Spec.Replicas, n)
		}
	})
	t.Run("Kubernetes takes a change of the role", func(t *testing.T) {
		// It never changes the other fields of a StatefulSet that exists.
		fixed := func(s *appsv1.StatefulSet) appsv1.StatefulSetSpec {
			out := *s.Spec.DeepCopy()
			out.Replicas, out.Template, out.UpdateStrategy = nil, corev1.PodTemplateSpec{}, appsv1.StatefulSetUpdateStrategy{}
			return out
		}
		equal(t, "the fields that stay", canonical(t, fixed(set)), canonical(t, fixed(replicas)))
	})
	t.Run("an upgrade stops at control.partition", func(t *testing.T) {
		got := get[*appsv1.StatefulSet](t, renderChart(t, chart, "", relayValues, "--set", "control.partition=2"), name)
		equal(t, "partition", *got.Spec.UpdateStrategy.RollingUpdate.Partition, int32(2))
	})
	t.Run("the helper has every pod join", func(t *testing.T) {
		want := map[string][]string{
			"volume": {"volume", "--role=relay", "--state=/run/ruralz"},
			"join":   {"join", "--role=relay", "--tokens=/etc/ruralz/join", "--state=/run/ruralz"},
		}
		equal(t, "init containers", len(spec.InitContainers), len(want))
		for _, c := range spec.InitContainers {
			equal(t, c.Name+": arguments", c.Args, want[c.Name])
			// Both read relay.peers and relay.clusters.
			equal(t, c.Name+": RURALZ_CONFIG", env(c)["RURALZ_CONFIG"], "/etc/ruralz/config/ruralz-control.json")
			equal(t, c.Name+": configuration", configMapOf(volume(t, spec, c, "/etc/ruralz/config")), name)
		}
		equal(t, "join tokens", secretOf(volume(t, spec, container(t, spec, "join"), "/etc/ruralz/join")), name+"-join")
	})
	t.Run("it serves 8091 and the admin port alone", func(t *testing.T) {
		ports := map[string]int32{}
		for _, p := range container(t, spec, "ruralz-control").Ports {
			ports[p.Name] = p.ContainerPort
		}
		equal(t, "ports", ports, map[string]int32{"stream": 8091, "admin": 9902})
		for _, s := range all[*corev1.Service](m) {
			if matches(s.Spec.Selector, set.Spec.Template.Labels) {
				equal(t, "the Service of the relays", s.Name, name+"-stream")
				equal(t, "its port", s.Spec.Ports[0].Port, int32(8091))
				equal(t, "the address of pods that are not ready", s.Spec.PublishNotReadyAddresses, false)
			}
		}
	})
	t.Run("no pod mounts what replicas alone have", func(t *testing.T) {
		for _, v := range spec.Volumes {
			if secretOf(v) == name+"-bootstrap" || configMapOf(v) == name+"-installed" {
				t.Errorf("the pods mount %s%s", secretOf(v), configMapOf(v))
			}
		}
	})
	t.Run("it has the resources and the memory limit of control.resources", func(t *testing.T) {
		got := container(t, get[*appsv1.StatefulSet](t, renderChart(t, chart, "", relayValues, "--set", "control.resources.limits.memory=1Gi"), name).Spec.Template.Spec, "ruralz-control")
		equal(t, "GOMEMLIMIT", env(got)["GOMEMLIMIT"], "922MiB")
		equal(t, "resources", container(t, spec, "ruralz-control").Resources, container(t, replicas.Spec.Template.Spec, "ruralz-control").Resources)
	})
	t.Run("a token of the Kubernetes API only to check those of Nodes", func(t *testing.T) {
		equal(t, "with the CA of the API server", *spec.AutomountServiceAccountToken, true)
		got := get[*appsv1.StatefulSet](t, renderChart(t, chart, "", relayValues, "--set", "control.config.enrollment.serviceAccounts[0].caFile=/etc/ruralz/files/issuer.pem"), name)
		equal(t, "with a CA of the operator's", *got.Spec.Template.Spec.AutomountServiceAccountToken, false)
	})
}

// TestRelayAddress holds the release to one address of its relays: each of them
// advertises it, the replacement Job looks for it among the relays that the home
// Region has on record, and the Nodes dial it, and after it the home Region's
// own.
func TestRelayAddress(t *testing.T) {
	const own = relaysAddress
	chart := multiRegionChart(t, true)
	for _, tt := range []struct {
		name, advertise, nodes string
		args                   []string
	}{
		{"the Service", own, "ruralz-control://" + own + ",control.shop.example:8091", nil},
		{
			"control.relay.advertise", "relays.shop.example:9091", "ruralz-control://relays.shop.example:9091,control.shop.example:8091",
			[]string{"--set", "control.relay.advertise=relays.shop.example:9091"},
		},
		{"no address of the home Region", own, "ruralz-control://" + own, []string{"--set", "control.relay.home.stream="}},
		{
			"nodes.config", own, "ruralz-control://a.shop.example:8091,b.shop.example:8091",
			[]string{"--set", "control.relay.home.stream=", "--set-json", `nodes.config="ruralz-control://a.shop.example:8091,b.shop.example:8091"`},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m := renderChart(t, chart, "", relayValues, tt.args...)
			spec := get[*appsv1.StatefulSet](t, m, release+"-control").Spec.Template.Spec
			for _, c := range []string{"join", "ruralz-control"} {
				equal(t, c+": RURALZ_ADVERTISE", env(container(t, spec, c))["RURALZ_ADVERTISE"], tt.advertise)
			}
			cron := get[*batchv1.CronJob](t, m, release+"-control-replacement").Spec.JobTemplate.Spec.Template.Spec
			if args := container(t, cron, "replace").Args; !slices.Contains(args, "--advertise="+tt.advertise) {
				t.Errorf("the replacement Job has the arguments %q, want the address %s", args, tt.advertise)
			}
			nodes := get[*appsv1.StatefulSet](t, m, release+"-nodes").Spec.Template.Spec
			equal(t, "RURALZ_CONFIG of a Node", env(container(t, nodes, "ruralzd"))["RURALZ_CONFIG"], tt.nodes)
		})
	}
	s := get[*corev1.Service](t, renderChart(t, chart, "", relayValues), release+"-control-stream")
	equal(t, "the name and the port of the Service", fmt.Sprintf("%s.%s.svc:%d", s.Name, s.Namespace, s.Spec.Ports[0].Port), own)
}

// TestRelayConfiguration holds the process configuration file of a relay to
// control.config as the operator wrote it: a relay refuses each of the settings
// that the chart adds for replicas.
func TestRelayConfiguration(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(valuesDir, relayValues+".yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var values struct {
		Control struct {
			Config map[string]any `json:"config"`
		} `json:"control"`
	}
	if err := yaml.Unmarshal(b, &values); err != nil {
		t.Fatal(err)
	}
	data := get[*corev1.ConfigMap](t, render(t, relayValues), release+"-control").Data
	equal(t, "files", keys(data), []string{"ruralz-control.json"})
	var got map[string]any
	if err := json.Unmarshal([]byte(data["ruralz-control.json"]), &got); err != nil {
		t.Fatal(err)
	}
	equal(t, "settings", canonical(t, got), canonical(t, values.Control.Config))
}

// TestDocumentedRegion installs what "A second Region with the chart" of
// docs/operations/01-deployment-topologies.md shows, the release edge in the
// namespace ruralz of another Region than that of the release which "Chart
// values" shows. Its relays, its Nodes and its Job reach the home Region at the
// ports of the three Services that the steps name, an entry admits the release's
// own Nodes into a Cluster of its relays, and the steps create every Secret that
// its process configuration reads.
func TestDocumentedRegion(t *testing.T) {
	const doc, heading = "01-deployment-topologies.md", "#### A second Region with the chart"
	chart, steps := multiRegionChart(t, true), documented(t, doc, heading)
	installed := func(file string) manifest {
		t.Helper()
		out, errs, err := helm(t, "", "template", "edge", chart, "--namespace", "ruralz", "--values", file)
		if err != nil {
			t.Fatalf("helm template: %v\n%s", err, errs)
		}
		return manifest{objects: decode(t, out), text: out}
	}
	home, m := installed(documentedValues(t, doc, "#### Chart values")), installed(documentedValues(t, doc, heading))

	var c struct {
		Relay struct {
			Peers, Clusters []string
		}
		Registries []config.Registry
		Enrollment struct {
			ServiceAccounts []config.ServiceAccount
		}
	}
	if err := json.Unmarshal([]byte(get[*corev1.ConfigMap](t, m, "edge-control").Data["ruralz-control.json"]), &c); err != nil {
		t.Fatal(err)
	}
	nodes := get[*corev1.ServiceAccount](t, m, "edge-nodes")
	if e := c.Enrollment.ServiceAccounts; len(e) != 1 || !slices.Contains(c.Relay.Clusters, e[0].Cluster) || !slices.Contains(e[0].Subjects, nodes.Namespace+"/"+nodes.Name) {
		t.Errorf("enrollment.serviceAccounts = %+v, want one that admits %s/%s into a Cluster of %q", e, nodes.Namespace, nodes.Name, c.Relay.Clusters)
	}
	for _, r := range c.Registries {
		name, ok := strings.CutPrefix(r.CredentialsFile, "/etc/ruralz/files/")
		if want := "create secret generic edge-control-files --from-file=" + name + "\n"; !ok || !strings.Contains(steps, want) {
			t.Errorf("the steps lack %q for the credentials of %s, %s", want, r.Host, r.CredentialsFile)
		}
	}
	for _, key := range []string{"create secret generic edge-control-replacement", "--from-file=token=", "--from-file=ca.crt="} {
		if !strings.Contains(steps, key) {
			t.Errorf("the steps lack %q for the replacement Job", key)
		}
	}

	address := env(container(t, get[*appsv1.StatefulSet](t, m, "edge-nodes").Spec.Template.Spec, "ruralzd"))["RURALZ_CONFIG"]
	equal(t, "RURALZ_CONFIG of the Nodes", address, "ruralz-control://edge-control-stream.ruralz.svc:8091,control-stream.shop.example:8091")
	reached := map[string]string{
		"edge-control-relays": strings.Join(c.Relay.Peers, ","), "edge-control-stream": address,
		"edge-control-api": container(t, get[*batchv1.CronJob](t, m, "edge-control-replacement").Spec.JobTemplate.Spec.Template.Spec, "replace").Args[1],
	}
	named := map[string]bool{}
	for _, row := range regexp.MustCompile("`(edge-control-[a-z]+)`, ([0-9]+) ").FindAllStringSubmatch(steps, -1) {
		service, port := row[1], row[2]
		named[service] = true
		equal(t, "the port of the Service "+service, fmt.Sprint(get[*corev1.Service](t, home, service).Spec.Ports[0].Port), port)
		if !strings.HasSuffix(reached[service], ":"+port) {
			t.Errorf("the new Region reaches %q, want the port %s of the Service %s", reached[service], port, service)
		}
	}
	equal(t, "the Services that the steps name", keys(named), keys(reached))
}

// TestRelayReplacementJob holds the replacement Job of a release of relays to
// the home Region that it calls, the Clusters that it asks tokens for, and the
// Secret with its two keys, which no other pod mounts.
func TestRelayReplacementJob(t *testing.T) {
	const name = release + "-control-replacement"
	m := render(t, relayValues)
	cron := get[*batchv1.CronJob](t, m, name)
	spec := cron.Spec.JobTemplate.Spec.Template.Spec
	c := container(t, spec, "replace")
	equal(t, "command", c.Command, []string{"/usr/local/bin/ruralz-control-kube"})
	equal(t, "arguments", c.Args, []string{
		"replace-relays",
		"--home=https://control.shop.example:8090",
		"--ca-file=/etc/ruralz/replacement/ca.crt",
		"--clusters=prod-us-east",
		"--advertise=" + relaysAddress,
		"--record=" + release + "-control-relay-ids",
		"--credential=/etc/ruralz/replacement/token",
		"--statefulset=" + release + "-control",
		"--selector=app.kubernetes.io/name=ruralz,app.kubernetes.io/instance=" + release + ",app.kubernetes.io/component=control",
		"--labels=app.kubernetes.io/name=ruralz,app.kubernetes.io/instance=" + release + ",app.kubernetes.io/managed-by=ruralz-control-kube",
		"--join-secret=" + release + "-control-join",
		"--pins=" + release + "-enrollment-pins",
		"--replacement-secret=" + name,
	})
	secret := volume(t, spec, c, "/etc/ruralz/replacement")
	equal(t, "Secret", secretOf(secret), name)
	equal(t, "keys that it shows, all without a list", len(secret.Secret.Items), 0)
	for _, p := range pods(m) {
		for _, v := range p.template.Spec.Volumes {
			if secretOf(v) == name && p.owner != "CronJob "+cron.Name {
				t.Errorf("%s mounts the credential for the home Region", p.owner)
			}
		}
	}
	replicas := get[*batchv1.CronJob](t, render(t, "defaults"), name)
	equal(t, "when it runs", canonical(t, scheduling(cron)), canonical(t, scheduling(replicas)))

	m = render(t, relayValues, "--set", "control.config.relay.clusters={prod-us-east,prod-us-west}")
	c = container(t, get[*batchv1.CronJob](t, m, name).Spec.JobTemplate.Spec.Template.Spec, "replace")
	if !slices.Contains(c.Args, "--clusters=prod-us-east,prod-us-west") {
		t.Errorf("the arguments %q do not follow control.config.relay.clusters", c.Args)
	}
}

// scheduling returns the spec of a CronJob without the pod that it runs.
func scheduling(c *batchv1.CronJob) batchv1.CronJobSpec {
	out := *c.Spec.DeepCopy()
	out.JobTemplate.Spec.Template.Spec = corev1.PodSpec{}
	return out
}

// TestRelayRestartSettings changes each setting of a relay by itself: the pods
// are replaced for those of telemetry, the only ones that a relay applies at a
// restart, and every other one reaches the running relays.
func TestRelayRestartSettings(t *testing.T) {
	chart := multiRegionChart(t, true)
	checksum := func(args ...string) string {
		t.Helper()
		m := renderChart(t, chart, "", relayValues, args...)
		return get[*appsv1.StatefulSet](t, m, release+"-control").Spec.Template.Annotations["checksum/restart-settings"]
	}
	base := checksum()
	settings := schema(t).at("properties", "control", "properties", "config")
	for name, restarts := range map[string]bool{
		"relay.peers": false, "relay.clusters": false, "registries": false, "enrollment.serviceAccounts": false, "telemetry": true,
	} {
		s := settings
		for part := range strings.SplitSeq(name, ".") {
			s = s.at("properties", part)
		}
		after := checksum("--set-json", "control.config."+name+"="+canonical(t, sample(t, s)))
		equal(t, "a change of "+name+" replaces the pods", after != base, restarts)
	}
}

// relayFamilies are the metric families of Ruralz Control of which a relay has
// series: its Control Streams, its Plugin pull relay, its ports and its process
// configuration (docs/architecture/10-observability.md "Control plane
// observability"). The leader alone counts others, and the rest is of the REST
// API, of Raft and of the conversion webhook.
func relayFamilies() []string {
	return []string{
		catalog.ControlConfigInfo, catalog.ControlConfigReloadsTotal, catalog.ControlConnectedNodes, catalog.ControlConnections,
		catalog.ControlConnectionsRefusedTotal, catalog.ControlHeartbeatAggregatesDroppedTotal, catalog.ControlLeaderContactAgeSeconds,
		catalog.ControlRelayCacheBytes, catalog.ControlRelayFetchesTotal, catalog.ControlRelayRequestsTotal, catalog.ControlRetiredInfo,
		catalog.ControlStreamReconnectsTotal,
	}
}

// readsServed reports whether the expressions read metrics of Ruralz Control, and
// of these none but those that a relay serves.
func readsServed(expressions ...string) bool {
	reads := regexp.MustCompile(`ruralz_control_[a-z0-9_]+`).FindAllString(strings.Join(expressions, " "), -1)
	return len(reads) > 0 && !slices.ContainsFunc(reads, func(name string) bool { return !slices.Contains(relayFamilies(), name) })
}

// TestRelayMonitoring holds the dashboards and the rules of a release of relays
// to those whose series its pods have: every one of them as the release ships it
// for replicas, and none that would show nothing or alert of what is the home
// Region's. Those of its Nodes are the files themselves.
func TestRelayMonitoring(t *testing.T) {
	m := render(t, relayValues)
	replicas := render(t, "defaults")
	ours := func(m manifest) map[string]string {
		out := map[string]string{}
		for _, o := range all[*corev1.ConfigMap](m) {
			if component(o) == componentMonitoring {
				for name, body := range o.Data {
					out[name] = body
				}
			}
		}
		return out
	}
	got, full := ours(m), ours(replicas)
	equal(t, "files", keys(got), keys(full))
	for name := range full {
		if !strings.HasPrefix(name, "ruralz-control") && got[name] != full[name] {
			t.Errorf("%s differs from the one that a release of replicas ships", name)
		}
	}

	t.Run("rules", func(t *testing.T) {
		type group struct {
			Name     string           `json:"name"`
			Interval string           `json:"interval"`
			Rules    []map[string]any `json:"rules"`
		}
		read := func(body string) []group {
			var v struct {
				Groups []group `json:"groups"`
			}
			if err := yaml.Unmarshal([]byte(body), &v); err != nil {
				t.Fatal(err)
			}
			return v.Groups
		}
		const file = "ruralz-control.rules.yaml"
		var want []group
		alerts := 0
		for _, g := range read(full[file]) {
			g.Rules = slices.DeleteFunc(g.Rules, func(rule map[string]any) bool {
				expr, _ := rule["expr"].(string)
				return !readsServed(expr)
			})
			if len(g.Rules) > 0 {
				want = append(want, g)
				alerts += len(g.Rules)
			}
		}
		equal(t, "rules", canonical(t, read(got[file])), canonical(t, want))
		if alerts == 0 {
			t.Error("no rule reads what a relay serves")
		}
	})

	t.Run("dashboard", func(t *testing.T) {
		type place struct{ H, W, X, Y int }
		read := func(body string) (rest map[string]any, panels []map[string]any, places []place) {
			if err := json.Unmarshal([]byte(body), &rest); err != nil {
				t.Fatal(err)
			}
			list, _ := rest["panels"].([]any)
			for _, p := range list {
				panel, _ := p.(map[string]any)
				var at place
				if err := json.Unmarshal([]byte(canonical(t, panel["gridPos"])), &at); err != nil {
					t.Fatal(err)
				}
				delete(panel, "gridPos")
				panels, places = append(panels, panel), append(places, at)
			}
			delete(rest, "panels")
			delete(rest, "templating")
			return rest, panels, places
		}
		expressions := func(panel map[string]any) []string {
			var out []string
			targets, _ := panel["targets"].([]any)
			for _, target := range targets {
				fields, _ := target.(map[string]any)
				expr, _ := fields["expr"].(string)
				out = append(out, expr)
			}
			return out
		}
		const file = "ruralz-control.json"
		rest, panels, places := read(got[file])
		wantRest, want, wantPlaces := read(full[file])
		equal(t, "the dashboard without its panels and variables", canonical(t, rest), canonical(t, wantRest))
		var selected []map[string]any
		var sizes []place
		for i, panel := range want {
			if readsServed(expressions(panel)...) {
				selected, sizes = append(selected, panel), append(sizes, place{H: wantPlaces[i].H, W: wantPlaces[i].W})
			}
		}
		equal(t, "panels", canonical(t, panels), canonical(t, selected))
		if len(panels) == 0 {
			t.Fatal("no panel reads what a relay serves")
		}
		for i, a := range places {
			equal(t, fmt.Sprintf("size of the panel %v", panels[i]["title"]), place{H: a.H, W: a.W}, sizes[i])
			if a.X < 0 || a.Y < 0 || a.X+a.W > 24 {
				t.Errorf("the panel %v is beside the dashboard: %+v", panels[i]["title"], a)
			}
			for j, b := range places[:i] {
				if a.X < b.X+b.W && b.X < a.X+a.W && a.Y < b.Y+b.H && b.Y < a.Y+a.H {
					t.Errorf("the panels %v and %v overlap: %+v, %+v", panels[j]["title"], panels[i]["title"], b, a)
				}
				if a.Y < b.Y || a.Y == b.Y && a.X < b.X {
					t.Errorf("the panel %v comes before %v, which it follows", panels[i]["title"], panels[j]["title"])
				}
			}
		}

		// Each variable that a panel uses is there, and each that is there can
		// be filled.
		var v struct {
			Templating struct {
				List []struct {
					Name string `json:"name"`
				} `json:"list"`
			} `json:"templating"`
		}
		if err := json.Unmarshal([]byte(got[file]), &v); err != nil {
			t.Fatal(err)
		}
		variables := map[string]bool{}
		for _, one := range v.Templating.List {
			variables[one.Name] = true
		}
		for _, used := range regexp.MustCompile(`\$\{?([a-z]+)\b`).FindAllStringSubmatch(canonical(t, panels), -1) {
			if !variables[used[1]] {
				t.Errorf("a panel uses the variable %s, which the dashboard lacks", used[1])
			}
		}
		for _, name := range regexp.MustCompile(`label_values\((ruralz_control_[a-z0-9_]+)`).FindAllStringSubmatch(got[file], -1) {
			if !slices.Contains(relayFamilies(), name[1]) {
				t.Errorf("a variable takes its values from %s, which a relay does not serve", name[1])
			}
		}
	})
}

// TestRelayNotes holds what an install of relays prints: how they join with the
// replacement Job and without it, the order of an upgrade, what the home Region
// has to do for the Nodes, and what stays after an uninstall.
func TestRelayNotes(t *testing.T) {
	const byHand = "control.relay.home.api="
	oneLine := func(heading string, args ...string) string {
		t.Helper()
		return strings.Join(strings.Fields(section(notes(t, relayValues, args...), heading)), " ")
	}
	holdsAll := func(t *testing.T, text string, want ...string) {
		t.Helper()
		for _, w := range want {
			if !strings.Contains(text, w) {
				t.Errorf("the notes lack %q:\n%s", w, text)
			}
		}
	}
	steps := []string{
		`POST /api/v1/replicas with {"role": "relay", "clusters": ["prod-us-east"]}`,
		"kubectl -n edge create secret generic shop-control-join \\ --from-file=shop-control-0=ANSWER_0 \\ --from-file=shop-control-1=ANSWER_1 \\ --dry-run=client -o yaml | kubectl apply -f -",
		"kubectl -n edge create configmap shop-enrollment-pins \\ --from-literal=serverCaSha256=sha256:HEX \\ --from-literal=trustRootSha256=sha256:HEX",
	}
	t.Run("the Secret of the replacement Job", func(t *testing.T) {
		text := oneLine("RELAYS")
		holdsAll(t, text, "The CronJob shop-control-replacement gets the tokens", "trust.get, replicas.list, replicas.create and replicas.delete",
			"kubectl -n edge create secret generic shop-control-replacement \\ --from-file=token=TOKEN_FILE --from-file=ca.crt=CA_FILE")
		holdsAll(t, text, steps...)
	})
	t.Run("the steps by hand", func(t *testing.T) {
		text := oneLine("RELAYS", "--set", byHand)
		holdsAll(t, text, append(steps, "Without control.relay.home.api an admin of the home Region gives it to them")...)
		if strings.Contains(text, release+"-control-replacement") {
			t.Errorf("the notes name a CronJob that the release lacks:\n%s", text)
		}
		holdsAll(t, oneLine("RELAYS", "--set", byHand, "--set", "control.replicas=3"), "--from-file=shop-control-2=ANSWER_2")
		holdsAll(t, oneLine("RELAYS", "--set-json", `control.config.relay={"peers":["a.example:8092"]}`, "--set", byHand), `"clusters": ["CLUSTER"]`)
	})
	t.Run("the order of an upgrade", func(t *testing.T) {
		holdsAll(t, oneLine("UPGRADES"), "The replicas of the home Region go first, these relays next and the Nodes last",
			"pin nodes.image.tag to the version that the Nodes run until the home Region has finalized the upgrade")
	})
	t.Run("the enrollment of the Nodes", func(t *testing.T) {
		const leader = "The leader in the home Region admits the Nodes of this release only when an entry of its own control.config.enrollment.serviceAccounts does"
		const missing = "No entry of control.config.enrollment.serviceAccounts admits the Nodes of this release"
		text := oneLine("ENROLLMENT")
		holdsAll(t, text, leader)
		if strings.Contains(text, missing) {
			t.Errorf("an entry admits the Nodes, and the notes say that none does:\n%s", text)
		}
		holdsAll(t, oneLine("ENROLLMENT", "--set-json", "control.config.enrollment={}"), leader, missing, "subjects: [edge/shop-nodes]")
	})
	t.Run("what stays after an uninstall", func(t *testing.T) {
		holdsAll(t, oneLine("STARTING OVER"), "kubectl -n edge get configmap shop-control-relay-ids", "DELETE /api/v1/replicas/SERVER_ID",
			"kubectl -n edge delete pvc \\ -l app.kubernetes.io/name=ruralz,app.kubernetes.io/instance=shop",
			"secret/shop-control-join configmap/shop-enrollment-pins \\ configmap/shop-control-relay-ids")
		// Nobody writes the ConfigMap without the Job.
		holdsAll(t, oneLine("STARTING OVER", "--set", byHand), "kubectl -n edge get pods \\ -l app.kubernetes.io/instance=shop,app.kubernetes.io/component=control")
	})
	t.Run("nothing of a release of replicas", func(t *testing.T) {
		text := notes(t, relayValues)
		for _, heading := range []string{"FIRST ADMINISTRATORS", "LOST VOLUMES", "CUSTOM RESOURCE DEFINITIONS", "OTHER REGIONS"} {
			equal(t, heading, section(text, heading), "")
		}
	})
	t.Run("the form", func(t *testing.T) {
		for _, args := range [][]string{nil, {"--set", byHand}, {"--set-json", "control.config.enrollment={}"}} {
			text := notes(t, relayValues, args...)
			for line := range strings.Lines(text) {
				if n := len(strings.TrimRight(line, "\n")); n > 90 {
					t.Errorf("%q: a line has %d characters: %s", args, n, line)
				}
			}
			if strings.Contains(text, "\n\n\n") {
				t.Errorf("%q: the notes have two empty lines in a row:\n%s", args, text)
			}
		}
	})
}

// TestRelayCommands runs the commands that an install of relays prints, as they
// stand, with the release's own kubectl: those by which an admin gives the relays
// their join tokens, twice, as after the loss of a volume, and the Nodes their
// fingerprints, the one that creates the Secret of the replacement Job, and those
// that delete what an uninstall leaves.
func TestRelayCommands(t *testing.T) {
	commands := func(heading string) []string {
		var out []string
		text := regexp.MustCompile(`\\\n\s*`).ReplaceAllString(section(notes(t, relayValues), heading), "")
		for line := range strings.Lines(text) {
			if line = strings.TrimSpace(line); strings.HasPrefix(line, "kubectl ") {
				out = append(out, line)
			}
		}
		return out
	}
	join, after := commands("RELAYS"), commands("STARTING OVER")
	if len(join) != 3 || len(after) != 3 {
		t.Fatalf("the notes have the commands %q and %q, want three and three", join, after)
	}
	files := t.TempDir()
	file := func(name, body string) string {
		t.Helper()
		path := filepath.Join(files, name)
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	hex := strings.Repeat("0123456789abcdef", 4)
	given := strings.NewReplacer(
		"TOKEN_FILE", file("token", "rzapi1.id.secret\n"), "CA_FILE", file("ca", "a certificate\n"),
		"ANSWER_0", file("answer-0", `{"token":"rzjoin1.zero"}`), "ANSWER_1", file("answer-1", `{"token":"rzjoin1.one"}`), "HEX", hex,
	)
	eachOfficial(t, func(t *testing.T, r apiserver.Release) {
		o := shared(t, r)
		run := func(command string) string {
			t.Helper()
			out := ""
			for part := range strings.SplitSeq(given.Replace(command), " | ") {
				words := regexp.MustCompile(`'[^']*'|\S+`).FindAllString(part, -1)
				for i, w := range words {
					words[i] = strings.Trim(w, "'")
				}
				var err error
				if out, err = o.kubectl(out, words[1:]...); err != nil {
					t.Fatalf("%s: %v", command, err)
				}
			}
			return out
		}
		run(join[0])
		standing, _ := o.Data("secrets", release+"-control-replacement")
		equal(t, "the Secret of the replacement Job", standing, map[string]string{"token": "rzapi1.id.secret\n", "ca.crt": "a certificate\n"})
		for range 2 {
			run(join[1])
			tokens, _ := o.Data("secrets", release+"-control-join")
			equal(t, "the Secret of the join tokens", tokens, map[string]string{release + "-control-0": `{"token":"rzjoin1.zero"}`, release + "-control-1": `{"token":"rzjoin1.one"}`})
		}
		run(join[2])
		pins, _ := o.Data("configmaps", release+"-enrollment-pins")
		equal(t, "the ConfigMap of the fingerprints", pins, map[string]string{"serverCaSha256": "sha256:" + hex, "trustRootSha256": "sha256:" + hex})

		o.SetData("configmaps", release+"-control-relay-ids", map[string]string{release + "-control-0": `{"serverId":"01K00000000000000000000000"}`})
		if out := run(after[0]); !strings.Contains(out, "01K00000000000000000000000") {
			t.Errorf("%s prints %q, want the server ID of each relay", after[0], out)
		}
		claim := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "data-" + release + "-control-0", Labels: selector(componentControl)},
			Spec: corev1.PersistentVolumeClaimSpec{
				AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				Resources:   get[*appsv1.StatefulSet](t, render(t, relayValues), release+"-control").Spec.VolumeClaimTemplates[0].Spec.Resources,
			},
		}
		if _, err := o.core.PersistentVolumeClaims(namespace).Create(o.ctx, claim, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		// Without --wait=false it waits for a controller that the suite lacks.
		run(after[1] + " --wait=false")
		claims, err := o.core.PersistentVolumeClaims(namespace).List(o.ctx, metav1.ListOptions{})
		if err != nil || slices.ContainsFunc(claims.Items, func(c corev1.PersistentVolumeClaim) bool { return c.DeletionTimestamp == nil }) {
			t.Errorf("volumes that stay: %v, %v", claims, err)
		}
		// The second time nothing of it is there.
		for range 2 {
			run(after[2])
		}
		for kind, name := range map[string]string{"secrets": release + "-control-join", "configmaps": release + "-enrollment-pins"} {
			if _, ok := o.Data(kind, name); ok {
				t.Errorf("%s/%s stays", kind, name)
			}
		}
		if _, ok := o.Data("configmaps", release+"-control-relay-ids"); ok {
			t.Error("the record of the relays stays")
		}
	})
}

// TestOtherRegionsNotes holds what an install of replicas prints of the releases
// of other Regions: the Service behind each of the three ports that they reach,
// and the value of theirs that names it. A release that serves no relays says
// nothing of them.
func TestOtherRegionsNotes(t *testing.T) {
	const heading = "OTHER REGIONS"
	chart := multiRegionChart(t, true)
	for name, args := range map[string][]string{"over Raft": nil, "in PostgreSQL": onPostgres()} {
		t.Run(name, func(t *testing.T) {
			m := renderChart(t, chart, "", "defaults", args...)
			text := section(notesOf(t, chart, "defaults", args...), heading)
			for service, want := range map[string]struct {
				port  int32
				value string
			}{
				release + "-control-relays": {8092, "control.config.relay.peers"},
				release + "-control-stream": {8091, "control.relay.home.stream"},
				release + "-control-api":    {8090, "control.relay.home.api"},
			} {
				equal(t, service+": port", get[*corev1.Service](t, m, service).Spec.Ports[0].Port, want.port)
				_, rest, _ := strings.Cut(text, "  "+service+"\n")
				if line, _, _ := strings.Cut(rest, "\n"); !strings.Contains(line, fmt.Sprintf("Port %d", want.port)) || !strings.Contains(line, want.value) {
					t.Errorf("the notes say of %s %q, want its port %d and %s", service, line, want.port, want.value)
				}
			}
			if !strings.Contains(text, "Ports 8092 and 8091 take TCP passthrough alone") {
				t.Errorf("the notes do not say what a load balancer has to do:\n%s", text)
			}
			for line := range strings.Lines(text) {
				if n := len(strings.TrimRight(line, "\n")); n > 90 {
					t.Errorf("a line has %d characters: %s", n, line)
				}
			}
		})
	}
	equal(t, "the notes of a release that serves no relays", section(notesOf(t, multiRegionChart(t, false), "defaults"), heading), "")
}

// TestValuesOfAnEarlierChart renders what helm upgrade --reuse-values keeps of a
// release that a chart without relays installed: the defaults of that chart, which
// has no control.role, and the replicas are those of this chart's own defaults.
func TestValuesOfAnEarlierChart(t *testing.T) {
	earlier := copyChart(t)
	file := filepath.Join(earlier, "values.yaml")
	b, err := os.ReadFile(file) //nolint:gosec // G304: the copy under t.TempDir.
	if err != nil {
		t.Fatal(err)
	}
	var values map[string]any
	if err := yaml.Unmarshal(b, &values); err != nil {
		t.Fatal(err)
	}
	control, _ := values["control"].(map[string]any)
	delete(control, "role")
	delete(control, "relay")
	control["replicas"], control["cleanupJob"] = 3, true
	control["config"] = map[string]any{
		"keyEncryptionKeyFile": "/etc/ruralz/files/key-encryption-key", "trust": map[string]any{"rootKeyFile": "/etc/ruralz/files/trust-root.pem"},
	}
	// JSON is YAML too.
	if err := os.WriteFile(file, []byte(canonical(t, values)), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"defaults", "large", "crd", "nodes-only"} {
		t.Run(name, func(t *testing.T) {
			ids := func(m manifest) map[string]string {
				out := map[string]string{}
				for _, o := range m.objects {
					if s, ok := o.(*corev1.Secret); ok {
						// Each render has a credential of its own.
						delete(s.Data, "credential")
					}
					out[kind(o)+" "+o.GetNamespace()+"/"+o.GetName()] = canonical(t, o)
				}
				return out
			}
			before, now := ids(renderChart(t, earlier, "", name)), ids(render(t, name))
			equal(t, "objects", keys(before), keys(now))
			for id := range now {
				if before[id] != now[id] {
					t.Errorf("%s is\n%s\nand with this chart's defaults\n%s", id, before[id], now[id])
				}
			}
		})
	}
}

// TestChangeRole upgrades a release of replicas to one of relays and back:
// Kubernetes takes every change, the objects of the one role go and those of the
// other come, and the volumes' claim stays the one of either.
func TestChangeRole(t *testing.T) {
	chart := webhookChart(t, true)
	eachOfficial(t, func(t *testing.T, r apiserver.Release) {
		o := shared(t, r)
		before := o.objects()
		m := o.install(chart, "defaults")
		claims := get[*appsv1.StatefulSet](t, m, release+"-control").Spec.VolumeClaimTemplates
		for _, name := range []string{relayValues, "defaults"} {
			m = o.run("upgrade", chart, name)
			holds(t, "after the upgrade to "+name, o, before, identities(m))
			equal(t, "claims of "+name, canonical(t, get[*appsv1.StatefulSet](t, m, release+"-control").Spec.VolumeClaimTemplates), canonical(t, claims))
		}
		o.uninstall(m, done)
		holds(t, "after an uninstall", o, before, nil)
	})
}
