// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration && linux

package chart

import (
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/yaml"

	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/join"
	"github.com/ravindu-rev/ruralz/internal/testkit/binaries"
	"github.com/ravindu-rev/ruralz/internal/testkit/kubeapi"
)

// step runs a part of a story, which goes on only once it passed.
func step(t *testing.T, name string, f func(t *testing.T)) {
	t.Helper()
	if !t.Run(name, f) {
		t.FailNow()
	}
}

// TestSecondRegion adds a Region to a deployment that runs, with two releases of the
// chart in two Kubernetes clusters, by the steps of
// docs/operations/01-deployment-topologies.md "A second Region with the chart" and
// with the values that it gives, and takes it through its life: its relays lose a pod
// and a volume, take on another Cluster and give it back, and go in the end.
func TestSecondRegion(t *testing.T) {
	inNetworks(t, variants(t)[1:], regionsBuild(), secondRegion)
}

// regionsBuild builds the programs of both images.
func regionsBuild() binaries.BuildOptions {
	return binaries.BuildOptions{
		Commands: []string{binaries.Ruralzd, binaries.RuralzControl, binaries.RuralzControlKube, binaries.Ruralz}, Preview: true,
	}
}

func secondRegion(t *testing.T, v variant, bins binaries.Set) {
	r := newRegions(t, v, bins)
	step(t, "the home Region", func(*testing.T) {
		r.installHome(r.ownCertificate())
		r.commit("1", homeCluster)
	})
	step(t, "from nothing to a Node that is ready", func(t *testing.T) {
		r.addRegion(t, nil)
		r.serves("1", r.nodes...)
	})
	step(t, "what the home Region knows of it", r.known)
	step(t, "what joins the Regions", r.apart)
	step(t, "a relay pod that comes back on its volume", r.podBack)
	step(t, "a relay that loses its volume", r.volumeLost)
	step(t, "another Cluster for the relays and back", r.anotherCluster)
	step(t, "the home Region is restored", r.restored)
	step(t, "an uninstall of the relays", r.uninstalled)
}

// TestSecondRegionOnPostgres adds the same Region by the same steps to a deployment that
// keeps its Control Store in PostgreSQL, with the values that the document gives for that.
// An Ingress of the home Region ends the TLS of 8090.
func TestSecondRegionOnPostgres(t *testing.T) {
	inNetworksBeside(t, variants(t)[1:], regionsBuild(), besidePostgres, secondRegionOnPostgres)
}

func secondRegionOnPostgres(t *testing.T, v variant, bins binaries.Set) {
	r := newRegions(t, v, bins)
	step(t, "the home Region", func(*testing.T) {
		maps.Copy(r.files, r.home.database())
		r.installHome(documentedValues(r.t, topologiesDoc, "#### Control Store in PostgreSQL"))
		r.commit("1", homeCluster)
	})
	step(t, "from nothing to a Node that is ready", func(t *testing.T) {
		leaf, err := r.own.Server(homeHost)
		if err != nil {
			t.Fatal(err)
		}
		r.addRegion(t, leaf)
		r.serves("1", r.nodes...)
	})
	step(t, "what the home Region knows of it", r.known)
	step(t, "8092 is there for the relays alone", r.relaysAlone)
}

// relaysAlone holds that nobody but a relay comes to 8092 of replicas that have their
// Control Store in PostgreSQL: none of them dials another one, and there is no join
// token for one more.
func (r *regions) relaysAlone(t *testing.T) {
	equal(t, "the replicas of the home release", len(r.replicas), 2)
	_, err := r.op.do(http.MethodPost, "/api/v1/replicas", r.admin.stepUp(), map[string]any{}, http.StatusCreated, nil)
	if err == nil || !strings.Contains(err.Error(), join.CodeRefused) {
		t.Errorf("a join token for a replica: %v, want %s", err, join.CodeRefused)
	}
	relays := 0
	for _, p := range r.replicas {
		for _, from := range clientsOf(t, p, 8092) {
			if slices.ContainsFunc(r.replicas, func(other *podRun) bool { return other.addr == from }) {
				t.Errorf("8092 of %s has a connection from the replica at %s", p.name, from)
			} else {
				relays++
			}
		}
	}
	if relays < len(r.relays) {
		t.Errorf("8092 of the replicas has %d connections of relays, want one at least for each of %d", relays, len(r.relays))
	}
}

// clientsOf returns the addresses that have a connection to a port of a pod.
func clientsOf(t *testing.T, p *podRun, port uint16) []netip.Addr {
	t.Helper()
	var out []netip.Addr
	err := p.net.Do(func() error {
		for _, table := range []string{"tcp", "tcp6"} {
			b, err := os.ReadFile("/proc/thread-self/net/" + table) //nolint:gosec // G304: a table of the kernel.
			if err != nil {
				return err
			}
			for line := range strings.Lines(string(b)) {
				// The second and the third field are the local and the remote address, and the
				// fourth is the state, 01 for a connection that is open.
				f := strings.Fields(line)
				if len(f) < 4 || f[3] != "01" || !strings.HasSuffix(f[1], fmt.Sprintf(":%04X", port)) {
					continue
				}
				from, _, _ := strings.Cut(f[2], ":")
				raw, err := hex.DecodeString(from)
				if err != nil {
					return err
				}
				// The kernel writes each four bytes as a number of its own byte order.
				for four := range slices.Chunk(raw, 4) {
					binary.BigEndian.PutUint32(four, binary.NativeEndian.Uint32(four))
				}
				addr, _ := netip.AddrFromSlice(raw)
				out = append(out, addr.Unmap())
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// known holds what the home Region tells of the other one once its Nodes are ready:
// the list of the replicas has the relays, and the audit log their tokens, their joins
// and the enrollment of the Nodes through them.
func (r *regions) known(t *testing.T) {
	// The relays joined after the first run, so the next one writes them down.
	r.replaceRelays(t)
	ids := r.written()
	equal(t, "the pods whose relays the Job wrote down", keys(ids), []string{r.relays[0].name, r.relays[1].name})
	eventually(t, "each relay has reported", func() bool {
		return !slices.ContainsFunc(slices.Collect(maps.Values(r.onRecord())), func(m member) bool { return m.LastReport == nil })
	})
	relays := r.onRecord()
	equal(t, "the relays on record", keys(relays), slices.Sorted(maps.Values(ids)))
	var joined []string
	for id, m := range relays {
		equal(t, "the address of relay "+id, m.Address, relayAddress)
		equal(t, "the Clusters of relay "+id, m.Clusters, []string{otherCluster})
		joined = append(joined, fmt.Sprintf("relay %s at %s for Cluster %s", id, relayAddress, otherCluster))
	}
	equal(t, "the joins of relays in the audit log", r.targets(audit.ActionReplicaJoined, "relay "), slices.Sorted(slices.Values(joined)))
	for _, target := range r.tokens() {
		if !strings.HasSuffix(target, " of a relay for Cluster "+otherCluster) {
			t.Errorf("the audit log has a %s, want it for Cluster %s", target, otherCluster)
		}
	}
	equal(t, "the join tokens of relays", len(r.tokens()), 2)

	node := regexp.MustCompile(`^node (\S+) of Cluster ` + otherCluster + `, admitted by service account ` + edgeSpace + "/" + edgeNodes + `$`)
	source := regexp.MustCompile(`^\S+ \(service account ` + edgeSpace + "/" + edgeNodes + `, pod (\S+) of ` + regexp.QuoteMeta(r.other.at.issuer) + `\) through regional relay (\S+)$`)
	var nodes, pods []string
	for _, e := range r.audited(audit.ActionNodeEnrolled) {
		who, from := node.FindStringSubmatch(e.Target), source.FindStringSubmatch(e.Source)
		if who == nil || from == nil || !slices.Contains(slices.Collect(maps.Values(ids)), from[2]) {
			t.Errorf("the audit log has the enrollment of %s from %s, want a Node of %s through one of the relays %v", e.Target, e.Source, otherCluster, ids)
			continue
		}
		nodes, pods = append(nodes, who[1]), append(pods, from[1])
	}
	slices.Sort(nodes)
	slices.Sort(pods)
	equal(t, "the pods whose Nodes enrolled", pods, []string{r.nodes[0].name, r.nodes[1].name})
	equal(t, "the Nodes with a Control Stream", keys(r.streams(otherCluster)), nodes)
}

// apart holds what crosses between the Regions, which is what "Network and ports" of
// the document allows: the relays at 8092, the Job at 8090 and, once no relay serves
// them, the Nodes at 8091, each through a load balancer of the home Region.
func (r *regions) apart(t *testing.T) {
	for service, want := range map[string][]string{
		edgeControl + "-relays": {r.relays[0].name, r.relays[1].name},
		edgeControl + "-stream": nil,
		edgeControl + "-api":    {edgeJob + "-1", edgeJob + "-2"},
	} {
		if got := r.balancers[service].connected(); !slices.Equal(got, want) {
			t.Errorf("who came to the load balancer of %s: %q, want %q", service, got, want)
		}
	}
	replica, relay := r.replicas[0].addr.String(), r.relays[0].addr.String()
	for _, p := range []*podRun{r.relays[0], r.nodes[0]} {
		for addr, want := range map[string]error{
			relaysHost + ":8092": nil, streamHost + ":8091": nil, homeHost + ":8090": nil,
			relaysHost + ":8091": syscall.ECONNREFUSED, relaysHost + ":8090": syscall.ECONNREFUSED, streamHost + ":8092": syscall.ECONNREFUSED,
			streamHost + ":8090": syscall.ECONNREFUSED, homeHost + ":8091": syscall.ECONNREFUSED, homeHost + ":8092": syscall.ECONNREFUSED,
			replica + ":8090": syscall.ENETUNREACH, replica + ":8091": syscall.ENETUNREACH, replica + ":8092": syscall.ENETUNREACH,
			netip.AddrPortFrom(r.home.address(edgeControl+"-relays"), 8092).String(): syscall.ENETUNREACH,
			netip.AddrPortFrom(r.home.at.pods.Addr(), 6443).String():                 syscall.ENETUNREACH,
		} {
			reaches(t, p, addr, want)
		}
	}
	// The home Region never dials the other one.
	for _, addr := range []string{relay + ":8091", r.nodes[0].addr.String() + ":8080", netip.AddrPortFrom(r.other.at.pods.Addr(), 6443).String()} {
		reaches(t, r.replicas[0], addr, syscall.ENETUNREACH)
	}
	for _, b := range r.balancers {
		b.connected()
	}
}

// gathers waits until the relay p has the Control Streams of all Nodes of the other Region.
func (r *regions) gathers(t *testing.T, p *podRun) {
	t.Helper()
	eventually(t, p.name+" has every Control Stream", func() bool {
		id, streams := r.written()[p.name], r.streams(otherCluster)
		for _, where := range streams {
			if !strings.HasPrefix(where, id+" ") {
				return false
			}
		}
		return len(streams) == len(r.nodes)
	})
}

// podBack deletes the pod of a relay and has it come back on its volume: it serves
// under its identity without a token, and the Nodes lost nothing meanwhile.
func (r *regions) podBack(t *testing.T) {
	ids, tokens := r.written(), r.tokens()
	visitor := visit(t, r.nodes...)
	r.relays[0].stop()
	r.gathers(t, r.relays[1])
	r.relays[0] = r.other.replica(get[*appsv1.StatefulSet](t, r.region, edgeControl), 0)
	ready(t, "the relay is ready again", r.relays[:1])
	equal(t, r.relays[0].name+" decided to", outcome(t, r.relays[0]), "serve")
	r.replaceRelays(t)
	visitor.leaves(t)
	equal(t, "the relays that the Job wrote down", r.written(), ids)
	equal(t, "the relays on record", keys(r.onRecord()), slices.Sorted(maps.Values(ids)))
	equal(t, "the join tokens of relays", r.tokens(), tokens)
}

// volumeLost deletes the pod of a relay with its claim: the Job removes that relay
// and no other member, and gives the new one a token, which joins at the same
// address. The Nodes go on at the relay that is left.
func (r *regions) volumeLost(t *testing.T) {
	stays, lost := r.relays[0], r.relays[1]
	ids, tokens, voters := r.written(), r.tokens(), r.voters()
	visitor := visit(t, r.nodes...)
	r.gathers(t, lost)
	lost.kill()
	r.other.lose(lost.name)
	r.relays[1] = r.other.replica(get[*appsv1.StatefulSet](t, r.region, edgeControl), 1)
	waiting(t, r.relays[1])
	r.gathers(t, stays)
	r.replaceRelays(t)
	ready(t, "a new relay is ready in its place", r.relays[1:])
	visitor.leaves(t)
	r.replaceRelays(t)

	now := r.written()
	equal(t, "the relay of the other pod", now[stays.name], ids[stays.name])
	if now[lost.name] == ids[lost.name] || now[lost.name] == "" {
		t.Errorf("pod %s has the relay %q, want another one than %q", lost.name, now[lost.name], ids[lost.name])
	}
	equal(t, "the relays on record", keys(r.onRecord()), slices.Sorted(maps.Values(now)))
	equal(t, "the address of the new relay", r.onRecord()[now[lost.name]].Address, relayAddress)
	equal(t, "the relays that the Job removed", r.targets(audit.ActionReplicaRemoved, ""), []string{"relay " + ids[lost.name]})
	equal(t, "the join tokens of relays", len(r.tokens()), len(tokens)+1)
	equal(t, "the voters", r.voters(), voters)
}

// anotherCluster gives the relays another Cluster, whose Nodes are a release of their
// own, by the steps of "Another Cluster for the relays of a Region", and takes it away
// again in the order that those give for it. No pod starts again for either, and the
// Nodes that were there keep their Control Streams.
func (r *regions) anotherCluster(t *testing.T) {
	steps, blocks := documented(t, topologiesDoc, clusterSteps), documentedYAML(t, topologiesDoc, clusterSteps)
	if len(blocks) != 2 {
		t.Fatalf("the steps show %d parts of values, want the entry of the Nodes and their release", len(blocks))
	}
	var entry []any
	if err := yaml.Unmarshal([]byte(blocks[0]), &entry); err != nil {
		t.Fatal(err)
	}
	own := valuesFile(t, blocks[1])
	was, before, home := r.otherValues, r.streams(otherCluster), r.homeValues[len(r.homeValues)-1]
	visitor := visit(t, r.nodes...)
	// allow gives each relay that the Job wrote down these Clusters.
	commands := commandsOf(steps, "ruralz ")
	if len(commands) != 2 {
		t.Fatalf("the steps have the commands %q, want one that gives the Cluster and one that takes it", commands)
	}
	allow := func(command, want string) {
		t.Helper()
		for _, id := range r.written() {
			args := strings.Fields(strings.ReplaceAll(command, "SERVER_ID", id))[1:]
			equal(t, command+" prints", r.ruralz(args...), fmt.Sprintf(want, id))
		}
	}
	serve := func(clusters ...string) {
		t.Helper()
		for _, p := range r.relays {
			eventually(t, fmt.Sprintf("the certificate of %s names %q", p.name, clusters), func() bool { return slices.Equal(clustersOf(t, p), clusters) })
		}
	}
	serve(otherCluster)

	r.commit("1", homeCluster, otherCluster, addedCluster)
	both := func(file string) string { return controlValues(r.t, admitting(append(admitted(t, file), entry...)...)) }
	r.upgradeHome(both(home))
	allow(commands[0], "relay %s may serve Clusters "+otherCluster+", "+addedCluster+"; before: Cluster "+otherCluster+"\n")
	more := controlValues(r.t, map[string]any{"relay": map[string]any{"clusters": []string{otherCluster, addedCluster}}})
	settings := []string{"ConfigMap " + edgeSpace + "/" + edgeControl, "CronJob " + edgeSpace + "/" + edgeJob}
	equal(t, "what the upgrade with another Cluster changes", r.upgradeRegion(t, append(slices.Clone(was), both(was[0]), more)...), settings)
	serve(otherCluster, addedCluster)

	official := r.other.api.(*official)
	added := site{release: addedRelease, namespace: edgeSpace}
	set := get[*appsv1.StatefulSet](t, official.beside(added, "install", r.chart, "", withFiles(own)...), addedRelease+"-nodes")
	r.pin(t, added)
	node := r.other.replica(set, 0)
	ready(t, "a Node of the other Cluster is ready", []*podRun{node})
	r.serves("1", node)
	eventually(t, "the home Region knows the Node of the other Cluster", func() bool { return len(r.streams(addedCluster)) == 1 })
	equal(t, "the Control Streams of the Nodes that were there", r.streams(otherCluster), before)

	node.kill()
	if _, err := official.helm("uninstall", addedRelease, "--namespace", edgeSpace); err != nil {
		t.Fatal(err)
	}
	equal(t, "what the upgrade without the Cluster changes", r.upgradeRegion(t, was...), settings)
	serve(otherCluster)
	allow(commands[1], "relay %s may serve Cluster "+otherCluster+"; before: Clusters "+otherCluster+", "+addedCluster+"\n")
	r.upgradeHome(home)
	r.commit("2", homeCluster, otherCluster)
	r.serves("2", r.nodes...)
	visitor.leaves(t)
	equal(t, "the Control Streams of the Nodes that stay", r.streams(otherCluster), before)
	for _, m := range r.onRecord() {
		equal(t, "the Clusters of relay "+m.ServerID, m.Clusters, []string{otherCluster})
	}
	out := r.ruralz("node", "list", "--cluster", otherCluster)
	for id := range before {
		if !strings.Contains(out, id) {
			t.Errorf("ruralz node list does not name the Node %s:\n%s", id, out)
		}
	}
}

// restoreDir is where a pod that restores a backup finds it, with what the restore takes
// beside it.
const restoreDir = "/restore"

// restores runs ruralz control restore with args as "Restore a backup" has it: in a pod
// of the image, the user, the configuration and the files of the replicas' pods, on the
// volume of ordinal 0. Beside that it mounts the volume that holds files. It returns what
// the pod prints.
func (r *regions) restores(t *testing.T, files map[string][]byte, args ...string) string {
	t.Helper()
	dir := r.home.mkdir(r.home.claim("restore", edgeControl), os.ModeSetgid|0o775)
	for name, body := range files {
		file := filepath.Join(dir, name)
		if err := os.WriteFile(file, body, 0o600); err != nil {
			t.Fatal(err)
		}
		r.home.own(file, 0o640)
	}
	template := get[*appsv1.StatefulSet](t, r.installed, edgeControl).Spec.Template.DeepCopy()
	template.Labels, template.Spec.InitContainers, template.Spec.RestartPolicy = nil, nil, corev1.RestartPolicyNever
	c := &template.Spec.Containers[0]
	c.Command, c.Args = []string{binDir + "/" + binaries.Ruralz}, slices.Concat([]string{
		"control", "restore", restoreDir + "/control.bak", "--backup-key-file", restoreDir + "/backup-key", "--data-dir", "/var/lib/ruralz/data",
	}, args)
	c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{Name: "restore", MountPath: restoreDir})
	data := r.home.mkdir(r.home.claim("data", edgeControl+"-0"), os.ModeSetgid|0o775)
	p := r.home.start("restore", "", *template, map[string]string{"data": data, "restore": dir})
	code, message := p.wait()
	if code != 0 {
		t.Fatalf("ruralz control restore %q = %d: %s", args, code, message)
	}
	return p.log(c.Name)
}

// restored loses the home Region with its volumes and restores it from a backup, by
// "Region loss" of docs/operations/04-high-availability-and-disaster-recovery.md and
// "Restore a backup" of the operations of a release. The relays belonged to the
// deployment that is gone: once the Secret of their Job holds an API token of the
// restored one, and one relay after the other loses its volume and its pod, the Job
// brings them back. The Nodes serve all the while and go on under their identity.
func (r *regions) restored(t *testing.T) {
	// Whoever works after the restore has not used a one-time code before it.
	onCall := r.op.invite(r.ops.stepUp(), "on-call", access.RoleAdmin)
	r.ruralz("control", "backup", "--output-file", deskDir+"/control.bak", "--revocation-list-file", deskDir+"/control.revoked")
	files := map[string][]byte{"backup-key": []byte(r.recovery.private)}
	for _, name := range []string{"control.bak", "control.revoked"} {
		b, err := os.ReadFile(filepath.Join(r.desk, name)) //nolint:gosec // G304: what the command just wrote.
		if err != nil {
			t.Fatal(err)
		}
		files[name] = b
	}
	nodes, enrolled, ids := keys(r.streams(otherCluster)), r.targets(audit.ActionNodeEnrolled, ""), r.written()
	visitor := visit(t, r.nodes...)

	// The home Region is lost. A relay that learns of the restored deployment ends
	// each time that it starts.
	for _, p := range r.relays {
		p.mayFail()
	}
	for _, p := range r.replicas {
		p.kill()
		r.home.lose(p.name)
	}

	// The backup goes onto the volume of ordinal 0, in two runs around the signatures
	// of the trust root, which never leaves its host.
	out := r.restores(t, files, "--prepare")
	var prepared struct {
		AnchorSet        json.RawMessage `json:"anchorSet"`
		RetirementRecord json.RawMessage `json:"retirementRecord"`
	}
	if err := json.Unmarshal([]byte(out[strings.Index(out, "{"):strings.LastIndex(out, "}")+1]), &prepared); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	signed := map[string][]byte{"anchor-set.signed": r.root.sign(t, r.cli, prepared.AnchorSet), "retirement-record.signed": r.root.sign(t, r.cli, prepared.RetirementRecord)}
	set := get[*appsv1.StatefulSet](t, r.installed, edgeControl)
	r.restores(t, signed, "--advertise", edgeControl+"-0."+set.Spec.ServiceName+"."+edgeSpace+".svc:8092", "--revocation-list", restoreDir+"/control.revoked",
		"--anchor-set", restoreDir+"/anchor-set.signed", "--retirement-record", restoreDir+"/retirement-record.signed")

	// Ordinal 0 serves it, and the others join once the Job has a new API token.
	r.upgradeHome()
	r.replicas = r.home.replicas(get[*appsv1.StatefulSet](t, r.installed, edgeControl))
	ready(t, "the restored replica is ready", r.replicas[:1])
	waiting(t, r.replicas[1:]...)
	r.admin = onCall
	r.admin.signIn()
	token := r.op.standingToken(r.admin) + "\n"
	r.home.SetData(kubeapi.Secrets, edgeJob, map[string]string{"token": token})
	if code, message := r.replaces(r.home, r.installed); code != 0 {
		t.Fatalf("the replacement Job of the home Region = %d: %s", code, message)
	}
	ready(t, "every replica of the home Region is ready", r.replicas)
	equal(t, "the relays on record after the restore", len(r.onRecord()), 0)

	// Nobody of the other Region can join before its Job has one too.
	if code, message := r.replaces(r.other, r.region); code != 1 || !strings.Contains(message, edgeJob) {
		t.Errorf("the replacement Job of the relays with the token of the deployment that is gone = %d: %s; want 1, naming %s", code, message, edgeJob)
	}
	standing, _ := r.other.Data(kubeapi.Secrets, edgeJob)
	standing["token"] = token
	r.other.SetData(kubeapi.Secrets, edgeJob, standing)
	relays := get[*appsv1.StatefulSet](t, r.region, edgeControl)
	for i, p := range r.relays {
		p.kill()
		r.other.lose(p.name)
		r.relays[i] = r.other.replica(relays, i)
		waiting(t, r.relays[i])
		r.replaceRelays(t)
		ready(t, "the relay has joined the restored deployment", r.relays[i:i+1])
	}
	r.replaceRelays(t)
	now := r.written()
	equal(t, "the pods whose relays the Job wrote down", keys(now), keys(ids))
	equal(t, "the relays on record", keys(r.onRecord()), slices.Sorted(maps.Values(now)))
	eventually(t, "the Nodes have their Control Streams", func() bool { return len(r.streams(otherCluster)) == len(nodes) })
	equal(t, "the Nodes with a Control Stream", keys(r.streams(otherCluster)), nodes)
	equal(t, "the enrollments in the audit log", r.targets(audit.ActionNodeEnrolled, ""), enrolled)

	// A new Revision reaches the Nodes once somebody has confirmed the restore.
	r.op.post("/api/v1/control-store/confirm", r.admin.stepUp(), nil, http.StatusOK, nil)
	r.commit("3", homeCluster, otherCluster)
	r.serves("3", r.nodes...)
	visitor.leaves(t)
}

// uninstalled uninstalls the release of relays: their volumes stay, and what the Job
// wrote. The notes tell how to read the server IDs of the relays, which the home Region
// then removes from its record, and how to delete the rest.
func (r *regions) uninstalled(t *testing.T) {
	o := r.other.api.(*official)
	text, err := o.helm("get", "notes", edge, "--namespace", edgeSpace)
	if err != nil {
		t.Fatal(err)
	}
	ids := r.written()
	for _, p := range slices.Concat(r.nodes, r.relays) {
		p.kill()
	}
	r.other.uninstall(r.region, func(j *batchv1.Job) (int, string) {
		t.Errorf("an uninstall of relays runs the Job %s", j.Name)
		return 0, ""
	})
	for _, p := range r.relays {
		if _, err := os.Stat(r.other.claim("data", p.name)); err != nil {
			t.Errorf("the volume of %s: %v", p.name, err)
		}
	}
	left := map[string]string{edgeControl + "-join": kubeapi.Secrets, edge + "-enrollment-pins": kubeapi.ConfigMaps, edgeControl + "-relay-ids": kubeapi.ConfigMaps}
	for name, resource := range left {
		if _, ok := r.other.Data(resource, name); !ok {
			t.Errorf("the uninstall deleted %s/%s", resource, name)
		}
	}

	commands := commandsOf(section(text, "STARTING OVER"), "kubectl ")
	if len(commands) != 3 {
		t.Fatalf("the notes have the commands %q, want three", commands)
	}
	out, err := o.typed(commands[0])
	if err != nil {
		t.Fatal(err)
	}
	standing, _ := r.other.Data(kubeapi.Secrets, edgeJob)
	for name, id := range ids {
		if !strings.Contains(out, id) {
			t.Errorf("%s prints %s, want the relay %s of %s", commands[0], out, id, name)
		}
		if _, err := r.op.do(http.MethodDelete, "/api/v1/replicas/"+id, bearer(strings.TrimSpace(standing["token"])), nil, http.StatusNoContent, nil); err != nil {
			t.Error(err)
		}
	}
	equal(t, "the relays on record after all are removed", len(r.onRecord()), 0)
	if _, err := o.typed(commands[2]); err != nil {
		t.Fatal(err)
	}
	for name, resource := range left {
		if _, ok := r.other.Data(resource, name); ok {
			t.Errorf("%s/%s stays after %s", resource, name, commands[2])
		}
	}
}
