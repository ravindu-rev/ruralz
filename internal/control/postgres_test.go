// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/replicadir"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/postgres"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/testkit/proc"
)

// dbPassword is the password in the connection strings of databases that are
// not there, which nothing may show.
const dbPassword = "canary-7c1f0a" //nolint:gosec // G101: a password of no database.

// onPostgres has the replica keep its Control Store in the database of the
// connection string text, which a file of its own holds.
func (n *node) onPostgres(text string) {
	n.h.t.Helper()
	n.urlFile = filepath.Join(n.h.t.TempDir(), "control-store-url")
	n.connect(text)
}

// connect has every new connection of the replica to its database use text.
func (n *node) connect(text string) {
	n.h.t.Helper()
	if err := os.WriteFile(n.urlFile, []byte(text+"\n"), 0o600); err != nil {
		n.h.t.Fatal(err)
	}
}

// postgresOptions are the options of a replica under the postgres driver: of a
// build that serves it.
func (n *node) postgresOptions(o *Options) {
	binary, serving := n.h.binary, milestone.Preview()
	o.Serving = &serving
	o.Postgres = func(c *postgres.Config) {
		if binary != "" {
			c.BinaryVersion = binary
		}
	}
}

// noDatabase returns the connection string of a server that is not there.
func noDatabase(t *testing.T) string {
	t.Helper()
	return "postgresql://ruralz:" + dbPassword + "@127.0.0.1:" + strconv.Itoa(proc.FreePort(t)) + "/ruralz"
}

// exits waits for the exit code of a replica that stops.
func (n *node) exits() int {
	n.h.t.Helper()
	select {
	case code := <-n.exit:
		n.r = nil
		return code
	case <-time.After(waitBound):
		n.h.t.Fatal("the replica did not stop")
		return 0
	}
}

// ends runs a replica that cannot serve to its end, and returns its exit code.
// Whether its Control Store says why before the start is over or after it is a
// matter of time, so a start that is refused is an end too, with the message
// that the process leaves on stderr in the output.
func (n *node) ends() int {
	n.h.t.Helper()
	if err := n.run(); err != nil {
		_, _ = fmt.Fprintf(n.out, "ruralz-control: %v\n", err)
		return exitOf(err)
	}
	return n.exits()
}

// TestReplicaWaitsForItsDatabase: a replica whose database is not there starts
// all the same. Until it loaded its Control Store it is alive and not ready and
// says what it waits for, 8090 serves Ruralz Console and answers RZ-CP-004 to
// whatever the console asks, 8091 takes no Node and 8092 no relay, and it
// reloads its configuration and stops as any other.
func TestReplicaWaitsForItsDatabase(t *testing.T) {
	h := newHarness(t)
	h.database = noDatabase(t)
	settings, _, roots := operatorCertificate(t)
	n := h.newNode(settings)
	n.env[EnvAdvertise], n.env[EnvLogLevel] = n.advertise(), "debug"
	n.launch()
	var body string
	waitFor(t, "/readyz to say what the replica waits for", func() bool {
		var code int
		if code, body = n.admin(t, "/readyz", false); code != http.StatusServiceUnavailable {
			t.Fatalf("/readyz without the database = %d %s, want 503", code, body)
		}
		return strings.Contains(body, `"reason":"`+reasonLoading+`"`) && strings.Contains(body, "there is no connection to the database")
	})
	if strings.Contains(body, "listeners_unbound") || strings.Contains(body, dbPassword) {
		t.Errorf("/readyz = %s, want what the replica waits for and nothing else", body)
	}
	if code, body := n.admin(t, "/healthz", false); code != http.StatusOK {
		t.Errorf("/healthz without the database = %d %s, want 200", code, body)
	}
	client := &http.Client{Transport: &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: roots, ServerName: operatorHost, MinVersion: tls.VersionTLS13, Time: h.clk.Now},
	}}
	get := func(path string) (int, string) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://"+n.r.lns[PortAPI].Addr().String()+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	if code, body := get("/console/"); code != http.StatusOK || !strings.Contains(body, "Ruralz Console") {
		t.Errorf("Ruralz Console without the database = %d %s", code, body)
	}
	if code, body := get("/api/v1/replicas/health"); code != http.StatusServiceUnavailable || !strings.Contains(body, controlstore.CodeNoLeader) {
		t.Errorf("the REST API without the database = %d %s, want 503 %s", code, body, controlstore.CodeNoLeader)
	}
	for _, port := range []int{PortStream, PortPeer} {
		d := &tls.Dialer{Config: &tls.Config{RootCAs: roots, NextProtos: []string{string(controlstore.ClassJoin), "h2"}, MinVersion: tls.VersionTLS13}}
		if _, err := d.DialContext(t.Context(), "tcp", n.at(port)); err == nil || !strings.Contains(err.Error(), "remote error") {
			t.Errorf("a handshake with %d without the database = %v, want one that the replica ends", port, err)
		}
	}
	first := n.r.cfg.Load().Digest
	n.writeConfig(settings + "audit:\n  retentionDays: 30\n")
	n.sigs <- syscall.SIGHUP
	waitFor(t, "the reload", func() bool { return n.r.cfg.Load().Digest != first })
	h.clk.Advance(DefaultReloadInterval)
	if _, metrics := n.admin(t, "/metrics", true); !strings.Contains(metrics, "ruralz_control_leader_info 0") || !strings.Contains(metrics, n.r.cfg.Load().Digest) {
		t.Errorf("the metrics without the database lack that the replica does not lead, or its configuration")
	}
	n.sigs <- syscall.SIGTERM
	if code := n.exits(); code != ExitOK {
		t.Errorf("the exit code of a replica that was stopped while it waited = %d, want %d", code, ExitOK)
	}
	out := n.out.String()
	for _, want := range []string{"replica waits for its Control Store", "the database does not serve the Control Store"} {
		if !strings.Contains(out, want) {
			t.Errorf("the log lacks %q", want)
		}
	}
	if strings.Contains(out, dbPassword) || strings.Contains(out, "replica started") {
		t.Error("the log holds the password of the database, or says that the replica started")
	}
}

// TestNotifyWaitingForTheDatabase: the start of a replica ends for the service
// manager although its database is not there, STATUS= says what it waits for,
// and the watchdog goes on, so nothing restarts a replica for that.
func TestNotifyWaitingForTheDatabase(t *testing.T) {
	h, m := newHarness(t), newManager(t)
	h.database = noDatabase(t)
	n := h.managed(m)
	n.launch()
	ready, status, _ := strings.Cut(m.next(), "\n")
	if ready != "READY=1" || !strings.HasPrefix(status, "STATUS=not ready: "+reasonLoading) {
		t.Fatalf("the first notification = %q and %q, want READY=1 and that the replica is not ready", ready, status)
	}
	// The first connection fails before or after the first notification.
	said := append([]string{status}, m.until("WATCHDOG=1")...)
	waitFor(t, "STATUS= to say what the replica waits for", func() bool {
		for _, s := range said {
			if strings.HasPrefix(s, "STATUS=not ready: "+reasonLoading) && strings.Contains(s, "there is no connection to the database") {
				return true
			}
		}
		h.clk.Advance(controlstore.ReportInterval)
		said = m.queued()
		return false
	})
	waitFor(t, "WATCHDOG=1 of a replica that waits", func() bool {
		h.tick()
		s, err := m.read(250 * time.Millisecond)
		return err == nil && s == "WATCHDOG=1"
	})
	n.stop()
	if got := m.queued(); len(got) == 0 || got[len(got)-1] != "STOPPING=1\nSTATUS=draining" {
		t.Errorf("the notifications of a stop = %q, want STOPPING=1 with STATUS=draining as the last", got)
	}
}

// TestExitCodeOfAHalt: a replica whose Control Store halts before it served
// from it refused its start, and one that served before failed.
func TestExitCodeOfAHalt(t *testing.T) {
	halt := &controlstore.HaltError{Reason: controlstore.HaltKey, Err: errors.New("another key")}
	for _, tc := range []struct {
		name  string
		start func(h *harness) *node
		want  int
	}{
		{name: "while it waits for its database", want: ExitRefused, start: func(h *harness) *node {
			h.database = noDatabase(h.t)
			n := h.newNode("")
			n.env[EnvAdvertise] = n.advertise()
			n.launch()
			return n
		}},
		{name: "while it serves", want: ExitFailure, start: func(h *harness) *node { return h.firstServe("") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := tc.start(newHarness(t))
			n.r.halted(halt)
			if code := n.exits(); code != tc.want {
				t.Errorf("exit code = %d, want %d", code, tc.want)
			}
			if out := n.out.String(); !strings.Contains(out, "replica failed") || !strings.Contains(out, "another key") {
				t.Errorf("the log does not say why the replica failed:\n%s", out)
			}
		})
	}
}

// writeMarker writes the place in a Control Store that a replica under the
// postgres driver keeps in its data directory.
func writeMarker(t *testing.T, dir string) {
	t.Helper()
	sub := filepath.Join(dir, postgres.Dir)
	if err := os.MkdirAll(sub, 0o750); err != nil {
		t.Fatal(err)
	}
	marker := fmt.Sprintf(`{"format":"ruralz.control.applied.v1","storeId":"%s","index":1,"digest":"%s","highestTerm":1,"process":"%s"}`,
		testServerID, controlstore.Sum([]byte("log")), testServerID)
	if err := os.WriteFile(filepath.Join(sub, "applied.json"), []byte(marker+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if has, err := postgres.HasMarker(dir); !has || err != nil {
		t.Fatalf("the marker of this test is none: %v, %v", has, err)
	}
}

// TestDirectoryOfADriver: a data directory belongs to the driver that its
// replica started with. The other one refuses it and says how a deployment
// changes its driver; each refuses what is no whole replica of its own, and
// what a restore left unfinished.
func TestDirectoryOfADriver(t *testing.T) {
	peerChainOf := func(t *testing.T, d replicadir.Dir, id, host string) {
		t.Helper()
		key, err := d.EnsureKey(replicadir.Peer)
		if err != nil {
			t.Fatal(err)
		}
		if err := d.WriteChain(replicadir.Peer, [][]byte{peerLeaf(t, key, id, host)}); err != nil {
			t.Fatal(err)
		}
	}
	peerChain := func(t *testing.T, d replicadir.Dir) {
		t.Helper()
		peerChainOf(t, d, testServerID, "127.0.0.1")
	}
	file := func(t *testing.T, path, text string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name     string
		postgres bool
		// dir fills the directory of a replica that advertises advertise.
		dir func(t *testing.T, d replicadir.Dir, advertise string)
		// advertise replaces RURALZ_ADVERTISE.
		advertise func(own string) string
		want      string
	}{
		{name: "postgres on a log of Raft", postgres: true, want: changeDriver, dir: func(t *testing.T, d replicadir.Dir, _ string) {
			file(t, filepath.Join(d.Root, "raft", "raft.db"), "x")
		}},
		{name: "postgres on a replica that served over Raft", postgres: true, want: changeDriver, dir: func(t *testing.T, d replicadir.Dir, advertise string) {
			if err := d.Init(testServerID, advertise); err != nil {
				t.Fatal(err)
			}
			peerChain(t, d)
			file(t, filepath.Join(d.Root, "raft", "raft.db"), "x")
		}},
		{name: "postgres on a replica that joined over Raft", postgres: true, want: changeDriver, dir: func(t *testing.T, d replicadir.Dir, advertise string) {
			if err := errors.Join(d.SetJoinPeer("127.0.0.1:8092"), d.Init(testServerID, advertise)); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "postgres on a peer certificate without a place in its Control Store", postgres: true, want: changeDriver, dir: func(t *testing.T, d replicadir.Dir, advertise string) {
			if err := d.Init(testServerID, advertise); err != nil {
				t.Fatal(err)
			}
			peerChain(t, d)
		}},
		{name: "postgres on the peer certificate of another replica", postgres: true, want: "the peer certificate in ", dir: func(t *testing.T, d replicadir.Dir, advertise string) {
			if err := d.Init(testServerID, advertise); err != nil {
				t.Fatal(err)
			}
			peerChainOf(t, d, "01JRBPNC0000000000000000ZZ", "127.0.0.1")
			writeMarker(t, d.Root)
		}},
		{name: "postgres on the peer certificate of another address", postgres: true, want: "the peer certificate in ", dir: func(t *testing.T, d replicadir.Dir, advertise string) {
			if err := d.Init(testServerID, advertise); err != nil {
				t.Fatal(err)
			}
			peerChainOf(t, d, testServerID, "10.0.0.7")
			writeMarker(t, d.Root)
		}},
		{name: "raft on a replica of a database", want: changeDriver, dir: func(t *testing.T, d replicadir.Dir, advertise string) {
			if err := d.Init(testServerID, advertise); err != nil {
				t.Fatal(err)
			}
			writeMarker(t, d.Root)
		}},
		{name: "postgres on a place in a Control Store alone", postgres: true, want: "no " + replicadir.ServerIDFile, dir: func(t *testing.T, d replicadir.Dir, _ string) {
			writeMarker(t, d.Root)
		}},
		{name: "postgres on a broken place", postgres: true, want: "applied.json", dir: func(t *testing.T, d replicadir.Dir, advertise string) {
			if err := d.Init(testServerID, advertise); err != nil {
				t.Fatal(err)
			}
			file(t, filepath.Join(d.Root, postgres.Dir, "applied.json"), "{")
		}},
		{name: "postgres on an unfinished restore", postgres: true, want: "unfinished restore", dir: func(t *testing.T, d replicadir.Dir, _ string) {
			file(t, filepath.Join(d.Root, replicadir.PreparedKeyFile), "{}")
		}},
		{
			name: "postgres on an empty directory without an address", postgres: true, want: EnvAdvertise + " is required",
			dir: func(*testing.T, replicadir.Dir, string) {}, advertise: func(string) string { return "" },
		},
		{
			name: "postgres on an empty directory with an address that is none", postgres: true, want: EnvAdvertise,
			dir: func(*testing.T, replicadir.Dir, string) {}, advertise: func(string) string { return "nohost" },
		},
		{
			name: "postgres under another address", postgres: true, want: "a replica at another address takes an empty one",
			dir: func(t *testing.T, d replicadir.Dir, advertise string) {
				if err := d.Init(testServerID, advertise); err != nil {
					t.Fatal(err)
				}
				writeMarker(t, d.Root)
			}, advertise: func(string) string { return "127.0.0.1:1" },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			if tc.postgres {
				h.database = noDatabase(t)
			}
			n := h.newNode("")
			n.env[EnvAdvertise] = n.advertise()
			if tc.advertise != nil {
				n.env[EnvAdvertise] = tc.advertise(n.advertise())
			}
			tc.dir(t, replicadir.Dir{Root: n.dir}, n.advertise())
			r, err := start(t.Context(), n.options(), io.Discard)
			if err == nil {
				r.abort(t.Context())
			}
			if err == nil || exitOf(err) != ExitRefused || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("start = %v, want a refusal naming %q", err, tc.want)
			}
			if n.peerLn != nil {
				_ = n.peerLn.Close()
			}
		})
	}
}

// TestIdentityWithoutAJoin: a replica under the postgres driver gives itself
// its server ID on an empty data directory and keeps it, with its address,
// whether or not it ever reached its database; it counts as the first serve
// until it did.
func TestIdentityWithoutAJoin(t *testing.T) {
	h := newHarness(t)
	h.database = noDatabase(t)
	n := h.newNode("")
	n.env[EnvAdvertise] = n.advertise()
	n.launch()
	id, first := n.r.id, n.r.first
	n.stop()
	if held, ok, err := (replicadir.Dir{Root: n.dir}).ServerID(); err != nil || !ok || held != id || !first {
		t.Errorf("the first start = server %s, first %v, and the directory holds %q, %v", id, first, held, err)
	}
	delete(n.env, EnvAdvertise)
	n.launch()
	if n.r.id != id || n.r.advertise != n.advertise() || !n.r.first {
		t.Errorf("the next start = server %s at %s, first %v, want %s at %s, still the first", n.r.id, n.r.advertise, n.r.first, id, n.advertise())
	}
	n.stop()
	writeMarker(t, n.dir)
	n.launch()
	if n.r.id != id || n.r.first {
		t.Errorf("a start once it loaded the Control Store = server %s, first %v, want %s, not the first", n.r.id, n.r.first, id)
	}
	n.stop()
}

// TestConnectionStringIsChecked: a start and a reload refuse a connection
// string that the Control Store may not use, in words that hold none of it.
func TestConnectionStringIsChecked(t *testing.T) {
	remote := "postgresql://ruralz:" + dbPassword + "@db.example.com/ruralz?sslmode="
	for _, tc := range []struct{ name, text, want string }{
		{"empty", "", "it is empty"},
		{"not encrypted", remote + "disable", "set sslmode=verify-full"},
		{"encrypted without a check", remote + "require", "set sslmode=verify-full"},
		{"no host name check", remote + "verify-ca", "set sslmode=verify-full"},
		{"of something else", "mysql://ruralz:" + dbPassword + "@127.0.0.1/ruralz", "no such connection string"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.database = tc.text
			if tc.text == "" {
				h.database = " "
			}
			n := h.newNode("")
			n.env[EnvAdvertise] = n.advertise()
			r, err := start(t.Context(), n.options(), io.Discard)
			if err == nil {
				r.abort(t.Context())
				t.Fatal("the start passed")
			}
			if exitOf(err) != ExitRefused || !strings.Contains(err.Error(), "controlStore.postgres.urlFile") || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), dbPassword) {
				t.Errorf("start = %v, want a refusal that names controlStore.postgres.urlFile and %q, without the password", err, tc.want)
			}
			if _, serr := os.Stat(filepath.Join(n.dir, replicadir.ServerIDFile)); serr == nil {
				t.Error("the refused start wrote a server ID")
			}
			// The same at a reload, which keeps what the replica runs with.
			n.connect(noDatabase(t))
			n.launch()
			before := n.r.cfg.Load().Digest
			n.connect(tc.text)
			n.writeConfig("audit:\n  retentionDays: 30\n")
			n.sigs <- syscall.SIGHUP
			waitFor(t, "the refusal of the reload", func() bool { return strings.Contains(n.out.String(), "process configuration refused") })
			if n.r.cfg.Load().Digest != before {
				t.Error("the refused reload replaced the configuration")
			}
			n.stop()
			if out := n.out.String(); !strings.Contains(out, tc.want) || strings.Contains(out, dbPassword) {
				t.Errorf("the log lacks %q, or holds the password", tc.want)
			}
		})
	}
	t.Run("no file", func(t *testing.T) {
		h := newHarness(t)
		h.database = noDatabase(t)
		n := h.newNode("")
		n.env[EnvAdvertise] = n.advertise()
		if err := os.Remove(n.urlFile); err != nil {
			t.Fatal(err)
		}
		if _, err := start(t.Context(), n.options(), io.Discard); exitOf(err) != ExitRefused || !strings.Contains(err.Error(), "controlStore.postgres.urlFile") || !errors.Is(err, os.ErrNotExist) {
			t.Errorf("start without the file = %v, want a refusal that names it", err)
		}
	})
}

// TestDriverOfAPlannedTrack: a build that does not serve the track of the
// postgres driver refuses it by the track's name.
func TestDriverOfAPlannedTrack(t *testing.T) {
	h := newHarness(t)
	h.database = noDatabase(t)
	n := h.newNode("")
	n.env[EnvAdvertise] = n.advertise()
	o := n.options()
	o.Serving = &milestone.Serving{Release: 3}
	if _, err := start(t.Context(), o, io.Discard); exitOf(err) != ExitRefused || !strings.Contains(err.Error(), "Planned (M4: Multi-region)") {
		t.Errorf("start = %v, want a refusal that names the track", err)
	}
}

// TestCredentialFileBeforeTheDatabase: whether a deployment is new is only in
// its database, so a replica that waits for that does not look at
// bootstrap.adminCredentialFile yet.
func TestCredentialFileBeforeTheDatabase(t *testing.T) {
	h := newHarness(t)
	h.database = noDatabase(t)
	n := h.newNode("bootstrap:\n  adminCredentialFile: " + filepath.Join(t.TempDir(), "gone") + "\n")
	n.env[EnvAdvertise] = n.advertise()
	n.launch()
	n.stop()
	if _, err := os.Stat(filepath.Join(n.dir, bootstrapCredentialFile)); err == nil {
		t.Error("the replica wrote a bootstrap credential before it knew its database")
	}
	// The raft driver knows at the start, by the data directory.
	h.database = ""
	n = h.newNode("bootstrap:\n  adminCredentialFile: " + filepath.Join(t.TempDir(), "gone") + "\n")
	n.env[EnvAdvertise] = n.advertise()
	if _, err := start(t.Context(), n.options(), io.Discard); exitOf(err) != ExitRefused || !strings.Contains(err.Error(), "bootstrap.adminCredentialFile") {
		t.Errorf("start over Raft = %v, want a refusal that names the setting", err)
	}
	if n.peerLn != nil {
		_ = n.peerLn.Close()
	}
}
