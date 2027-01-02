// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package control

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/keys"
	"github.com/ravindu-rev/ruralz/internal/control/pki"
	"github.com/ravindu-rev/ruralz/internal/control/rest"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/controlstoretest/postgresserver"
	"github.com/ravindu-rev/ruralz/internal/controlstore/postgres"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
)

// TestOnPostgres runs the tests of whole replicas, which keep their Control
// Store over Raft everywhere else, with one in a PostgreSQL database, a server
// for each harness: whatever a deployment does, it does under either driver.
// Left out are the tests that run no replica, those of Raft itself (a join of
// replicas, the peer certificate that comes with it, a majority), for which the
// tests below have their counterparts, and those of an upgrade from a release
// that has no postgres driver.
func TestOnPostgres(t *testing.T) {
	onDatabase = func(t *testing.T) (string, databaseServer) {
		s := postgresserver.Start(t, postgresserver.Process, postgresserver.Options{TLS: true})
		return s.URL(postgresserver.Owner()), s
	}
	t.Cleanup(func() { onDatabase = nil })
	for _, tt := range []struct {
		name string
		run  func(*testing.T)
	}{
		{"TestAlertedSeriesStartAtZero", TestAlertedSeriesStartAtZero},
		{"TestRESTBootstrapAndAccess", TestRESTBootstrapAndAccess},
		{"TestRESTSignInThrottle", TestRESTSignInThrottle},
		{"TestRESTAudit", TestRESTAudit},
		{"TestRESTReplicasAndControlStore", TestRESTReplicasAndControlStore},
		{"TestRESTForwarding", TestRESTForwarding},
		{"TestAuditExport", TestAuditExport},
		{"TestRESTTokenLimits", TestRESTTokenLimits},
		{"TestBackupResource", TestBackupResource},
		{"TestConsoleServed", TestConsoleServed},
		{"TestRESTSession", TestRESTSession},
		{"TestRESTReplicaHealth", TestRESTReplicaHealth},
		{"TestRestart", TestRestart},
		{"TestReload", TestReload},
		{"TestAbortOfALeader", TestAbortOfALeader},
		{"TestStopTransfersLeadership", TestStopTransfersLeadership},
		{"TestStopEndsForwardedRequests", TestStopEndsForwardedRequests},
		{"TestConfigAuditFromAReplicaIsRebuilt", TestConfigAuditFromAReplicaIsRebuilt},
		{"TestCRDNamespaceBuilds", TestCRDNamespaceBuilds},
		{"TestCRDFailedValidation", TestCRDFailedValidation},
		{"TestCRDArtifactComesBack", TestCRDArtifactComesBack},
		{"TestCRDDefinitions", TestCRDDefinitions},
		{"TestCRDNameOfTheGitSource", TestCRDNameOfTheGitSource},
		{"TestCRDLeaderChange", TestCRDLeaderChange},
		{"TestAPICertificateNames", TestAPICertificateNames},
		{"TestAPICertificateWithoutItsNames", TestAPICertificateWithoutItsNames},
		{"TestAPICertificateOfABoundCA", TestAPICertificateOfABoundCA},
		{"TestAPICertificateOfTheOperator", TestAPICertificateOfTheOperator},
		{"TestOptionsPasswordIterations", TestOptionsPasswordIterations},
		{"TestOptionsStream", TestOptionsStream},
		{"TestGitOps", TestGitOps},
		{"TestPortCeilings", TestPortCeilings},
		{"TestStreamCeilingWithoutACertificate", TestStreamCeilingWithoutACertificate},
		{"TestStreamCeilingOfANode", TestStreamCeilingOfANode},
		{"TestFileDescriptorWarning", TestFileDescriptorWarning},
		{"TestLateBodiesOfThePorts", TestLateBodiesOfThePorts},
		{"TestCallsOf8091", TestCallsOf8091},
		{"TestAnswersThatNobodyTakes", TestAnswersThatNobodyTakes},
		{"TestStreamsThatNobodyTakes", TestStreamsThatNobodyTakes},
		{"TestPortBounds", TestPortBounds},
		{"TestAdminPortOnlyReads", TestAdminPortOnlyReads},
		{"TestRestoreHoldOfAFirstServe", TestRestoreHoldOfAFirstServe},
		{"TestNoRestoreHoldByDefault", TestNoRestoreHoldByDefault},
		{"TestServiceAccountsOfTheOwnCluster", TestServiceAccountsOfTheOwnCluster},
		{"TestServiceAccountEnrollment", TestServiceAccountEnrollment},
		{"TestReadyWithItsCertificates", TestReadyWithItsCertificates},
		{"TestNotifyCertificates", TestNotifyCertificates},
		{"TestNotifyServiceManager", TestNotifyServiceManager},
		{"TestNotifyRetired", TestNotifyRetired},
		{"TestNotifyFailure", TestNotifyFailure},
		{"TestNotifyFailureKeepsStatus", TestNotifyFailureKeepsStatus},
		{"TestWatchdogHungStore", TestWatchdogHungStore},
		{"TestPinnedContentFromGitToANode", TestPinnedContentFromGitToANode},
		{"TestPluginPullRelay", TestPluginPullRelay},
		{"TestNodeAsksWhetherAReplicaServes", TestNodeAsksWhetherAReplicaServes},
		{"TestNodesBehindARelay", TestNodesBehindARelay},
		{"TestNodeOfAnotherCluster", TestNodeOfAnotherCluster},
		{"TestMetricsOfRelays", TestMetricsOfRelays},
		{"TestRelayAtAFollower", TestRelayAtAFollower},
		{"TestRelayWaitsForItsState", TestRelayWaitsForItsState},
		{"TestRelayWithoutItsHomeRegion", TestRelayWithoutItsHomeRegion},
		{"TestClustersOfARelay", TestClustersOfARelay},
		{"TestRecordOfARelayChanges", TestRecordOfARelayChanges},
		{"TestRecordAndFileOfARelay", TestRecordAndFileOfARelay},
		{"TestRelayRenewsItsCertificates", TestRelayRenewsItsCertificates},
		{"TestRetirementOfARelay", TestRetirementOfARelay},
		{"TestStopOfARelay", TestStopOfARelay},
		{"TestRemovedRelay", TestRemovedRelay},
		{"TestWhatARelaySendsTheLeader", TestWhatARelaySendsTheLeader},
		{"TestCertificatesOfARelay", TestCertificatesOfARelay},
		{"TestCertificatesWhileARelayLeaves", TestCertificatesWhileARelayLeaves},
		{"TestRetirement", TestRetirement},
		{"TestRetiredReplicaTakesNothing", TestRetiredReplicaTakesNothing},
		{"TestRetirementRecordOfAnotherDeployment", TestRetirementRecordOfAnotherDeployment},
		{"TestLeadUntilRetired", TestLeadUntilRetired},
		{"TestRevokedCredentialsAreRefused", TestRevokedCredentialsAreRefused},
		{"TestRESTRevocations", TestRESTRevocations},
		{"TestRESTRevocationScopes", TestRESTRevocationScopes},
		{"TestRESTRevocationsWithoutAKey", TestRESTRevocationsWithoutAKey},
		{"TestRevocationsOnAFollower", TestRevocationsOnAFollower},
		{"TestRolloutsReachNodes", TestRolloutsReachNodes},
		{"TestRolloutCompilerFetchesArtifacts", TestRolloutCompilerFetchesArtifacts},
		{"TestRolloutsKeepTheKeysOfTheRevocationFeeds", TestRolloutsKeepTheKeysOfTheRevocationFeeds},
		{"TestRolloutsRunOnTheLeader", TestRolloutsRunOnTheLeader},
		{"TestRolloutBatchesAreTraced", TestRolloutBatchesAreTraced},
		{"TestRolloutsSeeNodesAndReplicas", TestRolloutsSeeNodesAndReplicas},
		{"TestServices", TestServices},
		{"TestNodeLifecycle", TestNodeLifecycle},
		{"TestStreamSpans", TestStreamSpans},
		{"TestNodesOnAFollower", TestNodesOnAFollower},
		{"TestLeaderSeriesOfAStart", TestLeaderSeriesOfAStart},
		{"TestRESTSpans", TestRESTSpans},
		{"TestTrustResource", TestTrustResource},
		{"TestTrustUploadsAreRefused", TestTrustUploadsAreRefused},
		{"TestTrustAuthorization", TestTrustAuthorization},
		{"TestBootstrapCredentialReadsTheFingerprints", TestBootstrapCredentialReadsTheFingerprints},
		{"TestTrustWithoutARoot", TestTrustWithoutARoot},
		{"TestNextAnchorSetCarriesTheLeadersPolicy", TestNextAnchorSetCarriesTheLeadersPolicy},
		{"TestEmergencyRemoval", TestEmergencyRemoval},
		{"TestRotateIsBounded", TestRotateIsBounded},
		{"TestConversionWebhook", TestConversionWebhook},
		{"TestConversionWebhookOfEveryReplica", TestConversionWebhookOfEveryReplica},
		{"TestConversionWebhookCertificate", TestConversionWebhookCertificate},
		{"TestConversionWebhookPort", TestConversionWebhookPort},
		{"TestConversionWebhookThatEnds", TestConversionWebhookThatEnds},
		{"TestRetiredDeploymentLeavesTheDefinitions", TestRetiredDeploymentLeavesTheDefinitions},
		{"TestStoredVersionChanges", TestStoredVersionChanges},
		{"TestStartWithObjectsInTwoVersions", TestStartWithObjectsInTwoVersions},
		{"TestObjectsInTwoVersionsWithoutTheWebhook", TestObjectsInTwoVersionsWithoutTheWebhook},
		{"TestStoredVersionIsNotTold", TestStoredVersionIsNotTold},
	} {
		t.Run(tt.name, tt.run)
	}
}

// onServer returns a PostgreSQL server of the test's own, and the harness of
// replicas that keep their Control Store in its database.
func onServer(t *testing.T) (*harness, *postgresserver.Server) {
	t.Helper()
	s := postgresserver.Start(t, postgresserver.Process, postgresserver.Options{TLS: true})
	h := newGroup(t)
	h.database = s.URL(postgresserver.Owner())
	return h, s
}

// TestMoveOntoPostgres takes a deployment from Raft into a database with the
// commands that an operator runs.
func TestMoveOntoPostgres(t *testing.T) {
	s := postgresserver.Start(t, postgresserver.Process, postgresserver.Options{TLS: true})
	backupAndRestore(t, newGroup(t), s.URL(postgresserver.Owner()))
}

// TestMoveOntoRaft takes one from a database onto Raft.
func TestMoveOntoRaft(t *testing.T) {
	h, _ := onServer(t)
	backupAndRestore(t, h, "")
}

// TestReplicasOfAnEmptyDatabase: of three replicas that start at once on an
// empty database, one sets the deployment up: there is one bootstrap credential
// file, the one that counts, and all have the same CAs. The others need no join,
// and the audit log names each of them once, also after a restart. Each has a
// certificate of its own for 8092, and a write needs the leader alone.
func TestReplicasOfAnEmptyDatabase(t *testing.T) {
	h, _ := onServer(t)
	nodes := []*node{h.newNode(""), h.newNode(""), h.newNode("")}
	for _, n := range nodes {
		n.env[EnvAdvertise] = n.advertise()
		n.launch()
	}
	complete := func() bool {
		h.walk(controlstore.ReportInterval)
		for _, n := range nodes {
			if !n.r.up.Load() || !n.issued() || !n.credentialed() || slices.ContainsFunc(nodes, func(o *node) bool { return !n.votes(o) }) {
				return false
			}
		}
		return true
	}
	waitFor(t, "three voters with their certificates", complete)

	var begun *node
	waitFor(t, "one bootstrap credential file", func() bool {
		files := 0
		for _, n := range nodes {
			if _, err := os.Stat(filepath.Join(n.dir, bootstrapCredentialFile)); err == nil {
				files++
				begun = n
			}
		}
		return files == 1
	})
	b := h.bootstrap(t, begun)
	for _, n := range nodes {
		for _, kind := range pki.Kinds() {
			own, err := n.r.ca.CA(kind)
			if err != nil {
				t.Fatal(err)
			}
			if first, err := nodes[0].r.ca.CA(kind); err != nil || !own.Equal(first) {
				t.Errorf("two replicas have different %s CAs, %v", kind, err)
			}
		}
		if err := checkPeerLeaf(n.r.creds.peer.leaf(), n.r.id, n.host()); err != nil {
			t.Errorf("the certificate of replica %s for 8092: %v", n.r.id, err)
		}
	}

	joins := func(n *node) (names []string) {
		for _, e := range n.audits() {
			if e.Action != audit.ActionReplicaJoined {
				continue
			}
			names = append(names, e.Actor.Name)
			if e.Actor.Kind != audit.ActorReplica || e.Result != audit.ResultSuccess || e.Target != "replica "+e.Actor.Name+" at "+e.Source {
				t.Errorf("a replica that the deployment took in is audited as %+v", e)
			}
		}
		slices.Sort(names)
		return names
	}
	var want []string
	for _, n := range nodes {
		if n != begun {
			want = append(want, n.r.id)
		}
	}
	slices.Sort(want)
	if got := joins(nodes[0]); !slices.Equal(got, want) {
		t.Errorf("the audit log has %v join the deployment that %s began, want %v", got, begun.r.id, want)
	}
	waitFor(t, "the configuration of each replica in the audit log", func() bool {
		h.walk(controlstore.ReportInterval)
		return countAudit(nodes[0], audit.ActionConfigApplied) >= len(nodes)
	})

	var health struct{ Voters, Majority int }
	b.c.call(http.MethodGet, "/api/v1/replicas/health", nil, bearer(b.adminToken)).json(t, &health)
	if health.Voters != 3 || health.Majority != 1 {
		t.Errorf("the deployment has %d voters, of which a write needs %d, want 3 and 1", health.Voters, health.Majority)
	}
	for _, n := range nodes {
		n.stop()
	}
	for _, n := range nodes {
		n.start()
	}
	waitFor(t, "the three to serve again", complete)
	if got := joins(nodes[1]); !slices.Equal(got, want) {
		t.Errorf("after a restart the audit log has %v join, want %v once", got, want)
	}
}

// TestRemovedReplicaOnPostgres: a replica that an admin removes stops, and does
// not start again. The others go on, and one with an empty data directory takes
// its place, at its address and under a server ID of its own.
func TestRemovedReplicaOnPostgres(t *testing.T) {
	h, _ := onServer(t)
	first := h.firstServe("")
	b := h.bootstrap(t, first)
	stays, gone := h.joined(t, first, ""), h.joined(t, first, "")
	id := gone.r.id
	h.nextStep()
	rep := b.c.call(http.MethodDelete, "/api/v1/replicas/"+id, nil, with(bearer(b.adminToken), rest.HeaderTOTP, h.totpFor(t, b.adminURI)))
	if rep.status != http.StatusNoContent {
		t.Fatalf("removing replica %s = %d %s", id, rep.status, rep.body)
	}
	if code := gone.exits(); code != ExitFailure {
		t.Errorf("the removed replica exits with %d, want %d", code, ExitFailure)
	}
	if code := gone.ends(); code != ExitRefused {
		t.Errorf("the removed replica starts again and exits with %d, want %d", code, ExitRefused)
	}
	want := "server " + id + " was removed from the deployment; a replica that is to take its place starts with an empty data directory"
	if n := strings.Count(gone.out.String(), want); n < 2 {
		t.Errorf("the log of the removed replica says %d times that it was removed, want at each end:\n%s", n, gone.out.String())
	}

	next := h.newNode("")
	_ = next.peerLn.Close()
	next.peerLn, next.peerPort = nil, gone.peerPort
	next.env[EnvAdvertise] = next.advertise()
	next.start()
	waitFor(t, "the replica in its place to vote and serve 8090", func() bool {
		h.walk(controlstore.ReportInterval)
		return stays.votes(next) && next.issued()
	})
	if next.r.id == id || stays.r.store.View(func(v controlstore.View) {
		if !v.Revoked(controlstore.ServerID(id)) || v.IsMember(controlstore.ServerID(id)) || len(v.Members()) != 3 {
			t.Errorf("the members are %+v, want three without %s", v.Members(), id)
		}
	}) != nil {
		t.Errorf("the replica in its place has the server ID %s", next.r.id)
	}
	if rep := next.client(t).call(http.MethodGet, "/api/v1/replicas", nil, bearer(b.adminToken)); rep.status != http.StatusOK {
		t.Errorf("a read that it forwards = %d %s", rep.status, rep.body)
	}
	if countAudit(stays, audit.ActionReplicaRemoved) != 1 || countAudit(stays, audit.ActionReplicaJoined) != 3 {
		t.Errorf("the audit log has %d removals and %d joins, want 1 and 3", countAudit(stays, audit.ActionReplicaRemoved), countAudit(stays, audit.ActionReplicaJoined))
	}
}

// heldConn is a connection whose writes wait until released is closed.
type heldConn struct {
	net.Conn
	released <-chan struct{}
}

func (c heldConn) Write(p []byte) (int, error) {
	<-c.released
	return c.Conn.Write(p)
}

// TestRemovalThroughTheRemovedReplica: a replica that halts because an admin
// removed it still answers that request when it is the one that forwarded it.
// The leader answers here only once that replica stops.
func TestRemovalThroughTheRemovedReplica(t *testing.T) {
	h, _ := onServer(t)
	var hold atomic.Bool
	stopping := make(chan struct{})
	h.tweak = func(o *Options) {
		set := o.Postgres
		o.Postgres = func(c *postgres.Config) {
			set(c)
			serve := c.ForwardHandler
			c.ForwardHandler = func(ctx context.Context, pc *controlstore.PeerConn) {
				if hold.Load() {
					held := *pc
					held.Conn = heldConn{Conn: pc.Conn, released: stopping}
					pc = &held
				}
				serve(ctx, pc)
			}
		}
	}
	first := h.firstServe("")
	b := h.bootstrap(t, first)
	gone := h.joined(t, first, "")
	gone.r.api.RegisterOnShutdown(sync.OnceFunc(func() { close(stopping) }))
	hold.Store(true)
	h.nextStep()
	rep := gone.client(t).call(http.MethodDelete, "/api/v1/replicas/"+gone.r.id, nil, with(bearer(b.adminToken), rest.HeaderTOTP, h.totpFor(t, b.adminURI)))
	if rep.status != http.StatusNoContent {
		t.Errorf("the removal of the replica that forwards it = %d %s, want 204", rep.status, rep.body)
	}
	if code := gone.exits(); code != ExitFailure {
		t.Errorf("the removed replica exits with %d, want %d", code, ExitFailure)
	}
	if countAudit(first, audit.ActionReplicaRemoved) != 1 {
		t.Errorf("the audit log has %d removals, want 1", countAudit(first, audit.ActionReplicaRemoved))
	}
}

// newKEKFile returns a file with a new key-encryption key.
func newKEKFile(t *testing.T) string {
	t.Helper()
	k := make([]byte, keys.KEKSize)
	if _, err := rand.Read(k); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "kek")
	if err := os.WriteFile(file, k, 0o600); err != nil {
		t.Fatal(err)
	}
	return file
}

// TestReplicaWithAnotherKEK: a replica whose key-encryption key does not open
// the keys of the deployment refuses to start, names the setting and becomes no
// member. With the right key it starts from the same data directory.
func TestReplicaWithAnotherKEK(t *testing.T) {
	h, _ := onServer(t)
	first := h.firstServe("")
	right := h.kek
	h.kek = newKEKFile(t)
	n := h.newNode("")
	n.env[EnvAdvertise] = n.advertise()
	if code := n.ends(); code != ExitRefused {
		t.Errorf("a replica with another key-encryption key exits with %d, want %d", code, ExitRefused)
	}
	for _, want := range []string{"neither keyEncryptionKeyFile nor previousKeyEncryptionKeyFile holds", "give this replica the key-encryption key of the others"} {
		if !strings.Contains(n.out.String(), want) {
			t.Errorf("the log lacks %q:\n%s", want, n.out.String())
		}
	}
	if err := first.r.store.View(func(v controlstore.View) {
		if len(v.Members()) != 1 {
			t.Errorf("the members are %+v, want the first replica alone", v.Members())
		}
	}); err != nil {
		t.Fatal(err)
	}
	h.kek = right
	n.writeConfig("")
	n.start()
	waitFor(t, "the replica to vote", func() bool {
		h.walk(controlstore.ReportInterval)
		return first.votes(n) && n.issued()
	})
}

// TestKEKReplacement: the key-encryption key changes while the deployment
// serves. A replica with the old key and the new one that leads wraps every key
// under the new one. One with the old key alone goes on and still reaches the
// leader, and does not start again; with the new key alone it does.
func TestKEKReplacement(t *testing.T) {
	h, _ := onServer(t)
	first := h.firstServe("")
	b := h.bootstrap(t, first)
	second := h.joined(t, first, "")
	forwards := func(n *node, when string) {
		t.Helper()
		if n.leads() {
			t.Fatalf("%s the replica leads", when)
		}
		if rep := n.client(t).call(http.MethodGet, "/api/v1/replicas", nil, bearer(b.adminToken)); rep.status != http.StatusOK {
			t.Errorf("%s a read that the replica forwards = %d %s", when, rep.status, rep.body)
		}
	}
	old := h.kek
	h.kek = newKEKFile(t)
	second.stop()
	second.writeConfig("previousKeyEncryptionKeyFile: " + old + "\n")
	second.start()
	waitFor(t, "the replica with both keys to lead", func() bool {
		h.walk(controlstore.ReportInterval)
		return second.leads() || first.r.store.TransferLeadership(t.Context(), controlstore.ServerID(first.r.id)) == nil && second.leads()
	})
	waitFor(t, "the keys to be wrapped under the new one", func() bool {
		h.walk(controlstore.ReportInterval)
		return strings.Contains(second.out.String(), "keys rewrapped")
	})
	forwards(first, "with the old key alone")

	first.stop()
	if code := first.ends(); code != ExitRefused || !strings.Contains(first.out.String(), "give this replica the key-encryption key of the others") {
		t.Errorf("a start with the old key alone exits with %d, want %d and why:\n%s", code, ExitRefused, first.out.String())
	}
	first.writeConfig("")
	first.start()
	waitFor(t, "the replica with the new key to be heard", func() bool {
		h.walk(controlstore.ReportInterval)
		return slices.ContainsFunc(second.r.store.LiveReports(), func(r controlstore.LiveReport) bool { return string(r.ServerID) == first.r.id })
	})
	forwards(first, "with the new key alone")
	second.stop()
	waitFor(t, "the replica with the new key to lead", first.leads)
	second.writeConfig("")
	second.start()
	forwards(second, "without the old key")
}

// TestDatabaseComesAndGoes: a replica that starts before its database serves
// from it once it is there. While the database is away again, the replica stays
// ready, answers from what it has and refuses writes, and it leads again
// without a restart once the database is back.
func TestDatabaseComesAndGoes(t *testing.T) {
	h, s := onServer(t)
	s.Stop()
	n := h.newNode("")
	n.env[EnvAdvertise] = n.advertise()
	n.launch()
	waitFor(t, "/readyz to say what the replica waits for", func() bool {
		code, body := n.admin(t, "/readyz", false)
		return code == http.StatusServiceUnavailable && strings.Contains(body, "there is no connection to the database")
	})
	s.Restart()
	waitFor(t, "the replica to lead with its certificates", func() bool { return n.r.up.Load() && n.leads() && n.issued() && n.credentialed() })
	b := h.bootstrap(t, n)
	write := func(name string) reply {
		t.Helper()
		h.nextStep()
		return b.c.call(http.MethodPost, "/api/v1/access/users", map[string]any{
			"name": name, "grants": []map[string]any{{"role": access.RoleViewer, "scope": map[string]string{"kind": "global"}}},
		}, with(bearer(b.adminToken), rest.HeaderTOTP, h.totpFor(t, b.adminURI)))
	}

	s.Stop()
	waitFor(t, "the replica to lead no longer", func() bool { return !n.leads() })
	if code, body := n.admin(t, "/readyz", false); code != http.StatusOK {
		t.Errorf("/readyz without the database = %d %s, want 200", code, body)
	}
	if rep := b.c.call(http.MethodGet, "/api/v1/audit?limit=1", nil, bearer(b.adminToken)); rep.status != http.StatusOK {
		t.Errorf("a read of local state without the database = %d %s", rep.status, rep.body)
	}
	if rep := write("lost"); rep.status != http.StatusServiceUnavailable || rep.code() != controlstore.CodeNoLeader {
		t.Errorf("a write without the database = %d %s, want 503 %s", rep.status, rep.body, controlstore.CodeNoLeader)
	}
	s.Restart()
	waitFor(t, "the replica to lead again", n.leads)
	if rep := write("kept"); rep.status != http.StatusCreated {
		t.Errorf("a write with the database back = %d %s", rep.status, rep.body)
	}
}

// TestBootstrapCredentialOfAnotherReplica: a replica that stopped between
// writing a bootstrap credential and storing it, while another one set the
// deployment up, removes the credential that never counted and says so.
func TestBootstrapCredentialOfAnotherReplica(t *testing.T) {
	h, _ := onServer(t)
	first := h.firstServe("")
	cred, err := access.NewBootstrapCredential(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	n := h.newNode("")
	n.env[EnvAdvertise] = n.advertise()
	file := filepath.Join(n.dir, bootstrapCredentialFile)
	if err := errors.Join(os.MkdirAll(n.dir, 0o750), os.WriteFile(file, []byte(cred+"\n"), 0o600)); err != nil {
		t.Fatal(err)
	}
	n.start()
	waitFor(t, "the credential that never counted to go", func() bool {
		_, err := os.Stat(file)
		return errors.Is(err, os.ErrNotExist)
	})
	if out := n.out.String(); !strings.Contains(out, "another replica set the deployment up") || strings.Contains(out, cred) {
		t.Errorf("the log does not say why, or holds the credential:\n%s", out)
	}
	h.bootstrap(t, first)
}

// TestBootstrapCredentialFileOnPostgres: whether bootstrap.adminCredentialFile
// is needed shows once the Control Store loaded. A new deployment refuses a file
// without a credential, and takes the one of a file that has it; one that is set
// up does not read the file again.
func TestBootstrapCredentialFileOnPostgres(t *testing.T) {
	h, _ := onServer(t)
	given := filepath.Join(t.TempDir(), "admin-credential")
	n := h.newNode("bootstrap:\n  adminCredentialFile: " + given + "\n")
	n.env[EnvAdvertise] = n.advertise()
	if code := n.ends(); code != ExitRefused || !strings.Contains(n.out.String(), "bootstrap.adminCredentialFile") {
		t.Errorf("a new deployment without the file exits with %d, want %d naming the setting:\n%s", code, ExitRefused, n.out.String())
	}
	cred, err := access.NewBootstrapCredential(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(given, []byte(cred+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	n.start()
	waitFor(t, "the deployment to be set up", func() bool { return n.leads() && n.issued() && n.credentialed() })
	if _, same, err := n.r.access.IsStoredBootstrap(cred); !same || err != nil {
		t.Errorf("the deployment does not have the credential of the file: %v", err)
	}
	if _, err := os.Stat(filepath.Join(n.dir, bootstrapCredentialFile)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the replica wrote a credential although it was given one: %v", err)
	}
	if err := os.Remove(given); err != nil {
		t.Fatal(err)
	}
	n.stop()
	n.start()
	waitFor(t, "the replica to lead again", n.leads)
}

// TestRetirementWithoutTheDatabase: a replica that is told of the retirement
// record while its database is away closes too, and keeps the record in its data
// directory. Started again before the database is back, it serves nothing, and
// it closes and has the record committed once it can read its Control Store.
func TestRetirementWithoutTheDatabase(t *testing.T) {
	h, s := onServer(t)
	told, b, root, record := h.retirable(t)
	other := h.joined(t, told, root.config())
	g, roots := h.enrolled(t, told, b.c.mint(bearer(b.adminToken))), told.serverRoots(t)
	s.Stop()
	waitFor(t, "the leader to lead no longer", func() bool { return !told.leads() })
	if err := g.present(told, record); !coded(err, controlstream.CodeNoLeader) {
		t.Errorf("a Hello with the retirement record ended with %v", err)
	}
	told.expectRetired(t, "a replica without its database")
	told.stop()
	told.launch()
	if code, body := told.admin(t, "/readyz", false); code != http.StatusServiceUnavailable || !strings.Contains(body, reasonLoading) {
		t.Errorf("/readyz after a restart without the database = %d %s", code, body)
	}
	_, err := (&tls.Dialer{Config: &tls.Config{RootCAs: roots, ServerName: told.host(), MinVersion: tls.VersionTLS13}}).DialContext(t.Context(), "tcp", told.r.lns[PortStream].Addr().String())
	if err == nil || !strings.Contains(err.Error(), "remote error") {
		t.Errorf("a handshake with 8091 after a restart without the database = %v, want one that the replica ends", err)
	}
	other.expectServing(t, "a replica that nobody told")
	s.Restart()
	told.expectRetired(t, "the replica that was told, after a restart")
	other.expectRetired(t, "the other replica, once a leader committed the record")
	waitFor(t, "the audit entry", func() bool { return len(other.retirementAudits()) > 0 })
	if got := other.retirementAudits(); len(got) != 1 || got[0].Actor != (audit.Actor{Kind: audit.ActorReplica, Name: told.r.id}) {
		t.Errorf("the retirement is audited as %+v", got)
	}
}
