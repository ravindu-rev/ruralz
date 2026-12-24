// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration && linux

package topologies_test

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/testkit/binaries"
	"github.com/ravindu-rev/ruralz/internal/testkit/topology"
)

// The units of T5, each named as its binary.
const (
	nodeUnit    = binaries.Ruralzd
	controlUnit = binaries.RuralzControl
)

// services is what runs the units of a machine: systemd, or what stands in
// for it.
type services interface {
	// sysusers creates the users of /etc/sysusers.d, as systemd-sysusers
	// does, and sysctl applies /etc/sysctl.d, as a boot does.
	sysusers(t *testing.T)
	sysctl(t *testing.T)
	// enable starts a unit now and at each boot. start, reload and stop are
	// the verbs of systemctl too: an error is a job that failed.
	enable(t *testing.T, unit string) error
	start(t *testing.T, unit string) error
	reload(t *testing.T, unit string) error
	stop(t *testing.T, unit string) error
	// crash ends the main process of a unit with SIGKILL, and losesPower
	// every process of the machine, which then boots.
	crash(t *testing.T, unit string)
	losesPower(t *testing.T)
	// watched checks that each unit feeds its watchdog.
	watched(t *testing.T, units ...string)
	// state is what systemctl show says of a unit, and journal what its
	// processes wrote.
	state(t *testing.T, unit string) state
	journal(t *testing.T, unit string) string
	// obeyed checks that no process sent the service manager a message that
	// was not its to send, and that each ended as it should.
	obeyed(t *testing.T)
}

// state is the state of a unit.
type state struct {
	// active is ActiveState, status StatusText and result Result.
	active, status, result string
	// pid is MainPID, a process ID on the machine, and processes how many
	// processes the unit has.
	pid, processes int
	// restarts is NRestarts.
	restarts int
}

// The states of a unit that a scenario waits for.
const (
	active   = "active"
	inactive = "inactive"
	success  = "success"
)

// machine is a VM of T5, with a file system, a network and users of its own:
// what the release archives of ruralzd and ruralz-control install there, by
// the comments of their unit files, and what an operator fills in
// (docs/operations/01-deployment-topologies.md "T5 and T6: VMs with systemd
// and edge sites").
type machine struct {
	services
	r    *rig
	host *topology.Host
	// root is where the test finds the file system of the machine, and own
	// where it finds the directories of the machine that lie elsewhere: its
	// /usr/local/bin and its data directories.
	root string
	own  map[string]string
	// logs is where what the units wrote is kept.
	logs string
	// shipped is deploy/systemd/ of the repository, which the archives
	// hold.
	shipped string
	units   map[string]unit
}

// newMachine returns the VM on the host of the replica control, which one of
// its units is to run on the data directory that the suite reads its CA from.
func newMachine(t *testing.T, r *rig, control *topology.Replica) *machine {
	t.Helper()
	repo, err := binaries.RepoRoot(".")
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(r.Dir(), "vm")
	m := &machine{
		r: r, host: control.Host(), root: filepath.Join(dir, "root"), logs: filepath.Join(dir, "logs"),
		own: map[string]string{
			"/usr/local/bin":          filepath.Join(dir, "bin"),
			"/var/lib/ruralz":         filepath.Join(dir, "ruralz"),
			"/var/lib/ruralz-control": control.DataDir(),
		},
		shipped: filepath.Join(repo, "deploy", "systemd"), units: map[string]unit{},
	}
	for _, d := range []string{m.logs, m.at("/etc"), m.at("/usr/local/bin")} {
		if err := os.MkdirAll(d, 0o755); err != nil { //nolint:gosec // G301: the services read there, each as a user of its own.
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(m.at("/var/lib/ruralz"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := r.Keep("vm", m.logs, m.at("/var/lib/ruralz")); err != nil {
		t.Fatal(err)
	}
	m.write(t, "/etc/passwd", []byte("root:x:0:0:root:/root:/bin/sh\n"), 0o644, 0)
	m.write(t, "/etc/group", []byte("root:x:0:\n"), 0o644, 0)
	return m
}

// at returns where the test finds the file name of the machine.
func (m *machine) at(name string) string {
	for dir, source := range m.own {
		if rest, ok := strings.CutPrefix(name, dir); ok && (rest == "" || rest[0] == '/') {
			return filepath.Join(source, rest)
		}
	}
	return filepath.Join(m.root, name)
}

// write puts a file on the machine at once, of root and the group gid.
func (m *machine) write(t *testing.T, name string, data []byte, mode fs.FileMode, gid int) {
	t.Helper()
	file := m.at(name)
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil { //nolint:gosec // G301: the services read there, each as a user of its own.
		t.Fatal(err)
	}
	next := file + ".new"
	if err := errors.Join(os.WriteFile(next, data, 0o600), os.Chown(next, 0, gid), os.Chmod(next, mode), os.Rename(next, file)); err != nil {
		t.Fatal(err)
	}
}

// read returns a file of the machine.
func (m *machine) read(t *testing.T, name string) string {
	t.Helper()
	return string(readFile(t, m.at(name)))
}

// archive returns a file of deploy/systemd/.
func (m *machine) archive(t *testing.T, name string) []byte {
	t.Helper()
	return readFile(t, filepath.Join(m.shipped, name))
}

// readFile reads a file of the host of the test. It reads through os.Open,
// which gosec does not count as a taint source as it does os.ReadFile, since
// what the machine is given is what the test reads.
func readFile(t *testing.T, path string) []byte {
	t.Helper()
	f, err := os.Open(path) //nolint:gosec // G304: a file of the suite, of the repository or of the host's systemd.
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(f)
	if err := cmp.Or(err, f.Close()); err != nil {
		t.Fatal(err)
	}
	return b
}

// installs installs a release archive as the comment of its unit file says:
// binary as the unit's, the handover helper of a Node, the unit with its
// user and settings, and an admin token.
func (m *machine) installs(t *testing.T, name, binary string) {
	t.Helper()
	m.replaces(t, name, binary)
	file := m.archive(t, name+".service")
	m.units[name] = parseUnit(t, name, file)
	m.write(t, "/etc/systemd/system/"+name+".service", file, 0o644, 0)
	m.write(t, "/etc/sysusers.d/"+name+".conf", m.archive(t, name+".sysusers"), 0o644, 0)
	m.write(t, m.settings(name), m.archive(t, name+".env"), 0o600, 0)
	if name == nodeUnit {
		m.write(t, "/usr/local/bin/ruralzd-handover", m.archive(t, "ruralzd-handover"), 0o755, 0)
		m.write(t, "/etc/sysctl.d/99-ruralzd.conf", m.archive(t, "99-ruralzd.conf"), 0o644, 0)
		m.sysctl(t)
	}
	m.sysusers(t)
	m.gives(t, name, "admin-token", []byte(m.r.Canary()+"\n"))
}

// replaces puts binary in the place of the unit's, as an upgrade does
// beside the process that runs.
func (m *machine) replaces(t *testing.T, name, binary string) {
	t.Helper()
	m.write(t, "/usr/local/bin/"+name, readFile(t, binary), 0o755, 0)
}

// settings is the environment file of a unit.
func (m *machine) settings(name string) string { return "/etc/" + name + "/" + name + ".env" }

// fills gives a setting its value in the environment file of a unit: on the
// line of the shipped file that sets it, or that shows it in a comment.
func (m *machine) fills(t *testing.T, name, setting, value string) {
	t.Helper()
	text := m.read(t, m.settings(name))
	at := regexp.MustCompile(`(?m)^` + setting + `=.*$`).FindStringIndex(text)
	if at == nil {
		at = regexp.MustCompile(`(?m)^#` + setting + `=.*$`).FindStringIndex(text)
	}
	if at == nil {
		t.Fatalf("%s.env has no line for %s", name, setting)
	}
	m.write(t, m.settings(name), []byte(text[:at[0]]+setting+"="+value+text[at[1]:]), 0o600, 0)
}

// gives puts a file where the service of a unit reads it, for its group
// alone, and returns its path on the machine.
func (m *machine) gives(t *testing.T, name, file string, content []byte) string {
	t.Helper()
	path := "/etc/" + name + "/" + file
	_, group := m.user(t, m.units[name].user)
	m.write(t, path, content, 0o640, group)
	return path
}

// user returns the IDs of a user of the machine and of their group, as
// /etc/passwd has them.
func (m *machine) user(t *testing.T, name string) (uid, gid int) {
	t.Helper()
	for line := range strings.Lines(m.read(t, "/etc/passwd")) {
		if f := strings.Split(line, ":"); len(f) > 3 && f[0] == name {
			uid, err := strconv.Atoi(f[2])
			gid, errGroup := strconv.Atoi(f[3])
			if err := errors.Join(err, errGroup); err != nil {
				t.Fatal(err)
			}
			return uid, gid
		}
	}
	t.Fatalf("the machine has no user %s", name)
	return 0, 0
}

// configures gives the replica of the machine its process configuration,
// with every file that it names, and returns the text as it is there.
func (m *machine) configures(t *testing.T, config string) string {
	t.Helper()
	names := map[string]string{} // what each file on the machine is a copy of
	config = regexp.MustCompile(`(?m)File: (/.*)$`).ReplaceAllStringFunc(config, func(s string) string {
		source := strings.TrimPrefix(s, "File: ")
		name := filepath.Base(source)
		if other := names[name]; other != "" && other != source {
			t.Fatalf("the process configuration names two files %s", name)
		}
		names[name] = source
		return "File: " + m.gives(t, controlUnit, name, readFile(t, source))
	})
	m.gives(t, controlUnit, "ruralz-control.yaml", []byte(config))
	return config
}

// is waits until a unit is in the state that check asks for.
func (m *machine) is(t *testing.T, factor time.Duration, unit, what string, check func(state) bool) {
	t.Helper()
	m.r.until(t, factor, unit+".service "+what, func() error {
		if s := m.state(t, unit); !check(s) {
			return fmt.Errorf("it is %+v", s)
		}
		return nil
	})
}

// serves waits until the Node of the machine serves the Revision digest,
// and its unit is ready with it.
func (m *machine) serves(t *testing.T, factor time.Duration, digest string) {
	t.Helper()
	want := topology.DisplayRevision(digest)
	m.is(t, factor, nodeUnit, "is ready with "+want, func(s state) bool { return s.active == active && s.status == "ready "+want })
	a, err := m.admin(t, nodeUnit).Admin(t.Context(), "/readyz")
	if err != nil {
		t.Fatal(err)
	}
	if a.Status != http.StatusOK || !strings.Contains(string(a.Body), want) {
		t.Errorf("the Node of the machine answers %d %s, want it ready with %s", a.Status, a.Body, want)
	}
}

// owns checks that the data directory of a unit is its user's alone.
func (m *machine) owns(t *testing.T, name string) {
	t.Helper()
	u := m.units[name]
	info, err := os.Stat(m.at(u.data))
	if err != nil {
		t.Fatal(err)
	}
	owner := info.Sys().(*syscall.Stat_t)
	if uid, gid := m.user(t, u.user); info.Mode().Perm() != 0o700 || int(owner.Uid) != uid || int(owner.Gid) != gid {
		t.Errorf("%s is of user %d and group %d with mode %v, want %d, %d and 0700", u.data, owner.Uid, owner.Gid, info.Mode(), uid, gid)
	}
}

// attached waits until the machine's Node has a Control Stream.
func (m *machine) attached(t *testing.T) {
	t.Helper()
	m.r.until(t, brisk, "the Node of the machine is attached to Ruralz Control", func() error {
		got, err := m.r.degraded(t, m.admin(t, nodeUnit))
		if err == nil && (slices.Contains(got, detached) || slices.Contains(got, revocationGap)) {
			err = fmt.Errorf("it is degraded for %q", got)
		}
		return err
	})
}

// nodeID returns the node.id of the machine's Node.
func (m *machine) nodeID(t *testing.T) string {
	t.Helper()
	return strings.TrimSpace(m.read(t, "/var/lib/ruralz/identity/node-id"))
}

// loopback is an admin port of the machine as an operator asks it there:
// without a TLS directory it takes a token from nowhere else.
type loopback struct {
	m     *machine
	port  int
	token string
}

// admin returns the admin port of a unit, with its operator token.
func (m *machine) admin(t *testing.T, name string) loopback {
	t.Helper()
	port := topology.DefaultAdminPort
	if name == controlUnit {
		port = topology.PortControlAdmin
	}
	return loopback{m: m, port: port, token: strings.TrimSpace(m.read(t, "/etc/"+name+"/admin-token"))}
}

// Admin gets path of the admin port.
func (l loopback) Admin(ctx context.Context, path string) (topology.AdminResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+net.JoinHostPort("127.0.0.1", strconv.Itoa(l.port))+path, http.NoBody)
	if err != nil {
		return topology.AdminResponse{}, err
	}
	req.Header.Set("Authorization", "Bearer "+l.token)
	resp, err := (&http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{
		DialContext:       func(ctx context.Context, _, addr string) (net.Conn, error) { return l.m.host.Dial(ctx, addr) },
		DisableKeepAlives: true,
	}}).Do(req)
	if err != nil {
		return topology.AdminResponse{}, err
	}
	b, err := io.ReadAll(resp.Body)
	if err := cmp.Or(err, resp.Body.Close()); err != nil {
		return topology.AdminResponse{}, err
	}
	l.m.r.Capture("admin-vm", b)
	return topology.AdminResponse{Status: resp.StatusCode, Header: resp.Header, Body: b}, nil
}
