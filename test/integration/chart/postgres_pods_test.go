// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration && linux

package chart

import (
	"fmt"
	"net"
	"net/netip"
	"os"
	"path"
	"slices"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"

	"github.com/ravindu-rev/ruralz/internal/controlstore/controlstoretest/postgresserver"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/testkit/binaries"
	"github.com/ravindu-rev/ruralz/internal/testkit/kubeapi"
)

// envSocket tells a subtest the Unix socket of its PostgreSQL server, which runs
// outside of the subtest's network namespace: PostgreSQL does not run as the
// root that the subtest is there.
const envSocket = "RURALZ_TEST_CHART_POSTGRES_SOCKET"

// TestControlPodsOnPostgres installs the chart with the Control Store in
// PostgreSQL and runs its pods with the real ruralz-control and
// ruralz-control-kube, which reach the database over an encrypted connection
// with a checked certificate. Every replica serves without a join: one of the
// three begins the deployment, and the bootstrap Job publishes its
// fingerprints. One that loses its volume, whether it leads or not, comes back as
// a new replica without an operator, and the replacement Job removes the member
// that it was before; and a restart of every pod at once needs nothing.
func TestControlPodsOnPostgres(t *testing.T) {
	inNetworksBeside(t, variants(t),
		binaries.BuildOptions{Commands: []string{binaries.RuralzControl, binaries.RuralzControlKube}, Preview: true},
		besidePostgres, controlPodsOnPostgres)
}

// besidePostgres starts the PostgreSQL server of a subtest.
func besidePostgres(t *testing.T) []string {
	t.Helper()
	return []string{envSocket + "=" + postgresserver.Start(t, postgresserver.Process, postgresserver.Options{}).Socket()}
}

func controlPodsOnPostgres(t *testing.T, v variant, bins binaries.Set) {
	bins.NeedServed(t, milestone.Item{Milestone: 4, Track: milestone.MultiRegion})
	k := newKubelet(t, v, map[string][]string{binaries.RuralzControl: {bins.RuralzControl, bins.RuralzControlKube}})
	const (
		set   = release + "-control"
		peers = set + "-peers." + namespace + ".svc:8092"
	)
	root := newTrustRoot(t)
	files := k.database()
	files["key-encryption-key"], files["trust-root.pem"] = randomKey(t), root.public
	k.SetData(kubeapi.Secrets, set+"-files", files)
	m := k.install(multiRegionChart(t, true), "defaults", onPostgres()...)
	control, bootstrap := get[*appsv1.StatefulSet](t, m, set), job(t, m)
	replace := get[*batchv1.CronJob](t, m, set+"-replacement").Spec.JobTemplate.Spec.Template

	// The install: the Job and the pods start together.
	pods := k.replicas(control)
	if code, message := k.start(bootstrap.Name+"-1", "", bootstrap.Spec.Template, nil).wait(); code != 0 {
		t.Fatalf("the bootstrap Job ended with %d: %s", code, message)
	}
	allServe := func(when string) {
		t.Helper()
		ready(t, "every replica is ready "+when, pods)
		for _, p := range pods {
			equal(t, p.name+" decided "+when+" to", outcome(t, p), "serve")
		}
	}
	allServe("after the install")
	pins, _ := k.Data(kubeapi.ConfigMaps, release+"-enrollment-pins")
	equal(t, "trustRootSha256", pins["trustRootSha256"], root.fingerprint)
	marker, _ := k.Data(kubeapi.ConfigMaps, set+"-installed")
	equal(t, "keys of the install marker", keys(marker), []string{"installedAt", "joined"})

	op := newOperator(t, pins["serverCaSha256"], func() netip.Addr { return pods[1].addr })
	secret, _ := k.Data(kubeapi.Secrets, set+"-bootstrap")
	admin, _ := op.administrators(secret["credential"])
	admin.signIn()
	token := op.standingToken(admin)
	members := op.members(token)
	equal(t, "addresses of the members", keys(members), []string{set + "-0." + peers, set + "-1." + peers, set + "-2." + peers})

	// lose has the Kubernetes node go of a replica that leads, or of one that does
	// not, and its volume with it: the pod created again starts as a new replica
	// beside the member that it was. It returns that member as the leader knows it
	// then.
	lose := func(leads bool) member {
		t.Helper()
		list, err := op.list(token)
		i := slices.IndexFunc(list, func(m member) bool { return m.Leader == leads })
		if err != nil || i < 0 {
			t.Fatalf("no replica whose leader is %v among %+v: %v", leads, list, err)
		}
		gone := list[i]
		i = slices.IndexFunc(pods, func(p *podRun) bool { return gone.Address == p.name+"."+peers })
		pods[i].kill()
		k.lose(pods[i].name)
		pods[i] = k.replica(control, i)
		allServe("after the loss of a volume")
		eventually(t, "the new replica is a member beside the one before it", func() bool {
			list, err := op.list(token)
			if i := slices.IndexFunc(list, func(m member) bool { return m.ServerID == gone.ServerID }); i >= 0 {
				gone = list[i]
			}
			return err == nil && len(list) == controlReplicas+1
		})
		return gone
	}
	runs := 0
	run := func() {
		t.Helper()
		runs++
		if code, message := k.start(fmt.Sprintf("%s-replacement-%d", set, runs), "", replace, nil).wait(); code != 0 {
			t.Errorf("run %d of the replacement Job = %d: %s", runs, code, message)
		}
	}
	// removes runs the Job, which removes the member gone and no other one.
	removes := func(gone member) {
		t.Helper()
		run()
		after := op.members(token)
		equal(t, "addresses of the members", keys(after), keys(members))
		for addr, id := range members {
			if (after[addr] != id) != (addr == gone.Address) {
				t.Errorf("the member at %s was %s and is %s", addr, id, after[addr])
			}
		}
		members = after
	}

	// A replica that does not lead goes. No pod waits for the Job, so it is not missed
	// while it lacks its token. With the token it removes the member once that has
	// been silent for long enough that it runs no more.
	gone := lose(false)
	run()
	k.SetData(kubeapi.Secrets, set+"-replacement", map[string]string{"token": token})
	if gone.LastReport == nil {
		t.Fatalf("the leader has no report of the replica that is gone: %+v", gone)
	}
	eventually(t, "the member of the lost volume is silent", func() bool { return time.Since(*gone.LastReport) > 30*time.Second })
	removes(gone)

	// The leader goes, and the reports that it had with it. Its successor never heard
	// of it, so the Job need not wait.
	gone = lose(true)
	if gone.LastReport != nil {
		t.Errorf("the new leader has a report of the one before it: %+v", gone)
	}
	removes(gone)

	// Every pod restarts on its volume at once, as after an outage of the
	// cluster, and the bootstrap Job of an upgrade finds nothing to do.
	for _, p := range pods {
		p.stop()
	}
	pods = k.replicas(control)
	allServe("after a restart")
	equal(t, "members after a restart", op.members(token), members)
	if code, message := k.start(bootstrap.Name+"-2", "", bootstrap.Spec.Template, nil).wait(); code != 0 {
		t.Errorf("the bootstrap Job of an installed release = %d: %s", code, message)
	}
}

// postgresPort is the port of the database in the cluster's network.
const postgresPort = "5432"

// database has the pods reach the PostgreSQL server of the subtest by the address of
// the bridge, as one outside of the cluster: over encrypted connections alone,
// with a certificate for that address. It returns the files that the operator
// keeps in the chart's Secret for it: the connection string and the authority.
func (k *kubelet) database() map[string]string {
	k.t.Helper()
	socket := os.Getenv(envSocket)
	addr := net.JoinHostPort(k.at.pods.Addr().String(), postgresPort)
	front, err := postgresserver.NewFront(addr)
	if err != nil {
		k.t.Fatal(err)
	}
	ln, err := (&net.ListenConfig{}).Listen(k.t.Context(), "tcp", addr)
	if err != nil {
		k.t.Fatal(err)
	}
	k.open = append(k.open, ln)
	ctx := k.t.Context()
	k.busy.Go(func() { front.Serve(ctx, ln, socket) })
	const authority = "control-store-ca.pem"
	return map[string]string{
		path.Base(databaseURL): front.URL(path.Dir(databaseURL)+"/"+authority) + "\n",
		authority:              string(front.CA),
	}
}
