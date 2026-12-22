// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration && linux

package topologies_test

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/testkit/proc"
	"github.com/ravindu-rev/ruralz/internal/testkit/topology"
)

// guest is systemd itself as the service manager of a machine. It boots as
// the init process of a container that has the machine's files and network,
// with the host's programs and none of the host's units, and runs the shipped
// units as they are.
type guest struct {
	m *machine
	// script is the file of bootScript, and cgroup the one that systemd
	// divides among the units.
	script, cgroup string
	boots          int
	// vm is the process whose child systemd is, and init the ID of that.
	vm   *proc.Process
	init int
	// installed are the units whose journals the guest leaves behind.
	installed []string
}

// The systemd of the host, and the directory of its units.
const (
	systemdPath  = "/usr/lib/systemd/systemd"
	systemdUnits = "/usr/lib/systemd/system"
)

// oldestSystemd is the version the shipped units need.
const oldestSystemd = 247

// hostUnits are the host's units that a guest boots with: the targets that
// others hang on, and the journal. The host's settings of a kernel are not
// for a guest that shares it.
func hostUnits() []string {
	list := []string{"systemd-journald.service", "systemd-journald.socket", "systemd-journald-dev-log.socket"}
	for _, target := range []string{
		"basic", "sysinit", "sockets", "timers", "paths", "slices", "local-fs", "local-fs-pre", "swap", "shutdown", "umount", "final",
		"network", "network-online", "multi-user",
	} {
		list = append(list, target+".target")
	}
	return list
}

// needsSystemd skips the test where no systemd boots in a container.
func needsSystemd(t *testing.T) {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("systemd boots in a container for root alone")
	}
	for _, tool := range []string{"unshare", "nsenter", "setpriv", "systemctl", "journalctl", "systemd-sysusers"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("the units need systemd and util-linux: %v", err)
		}
	}
	if link, err := os.Readlink("/bin"); err != nil || link != "usr/bin" {
		t.Skipf("/bin is no link into /usr, which is all of this host that a guest has: %q, %v", link, err)
	}
	out, err := exec.CommandContext(t.Context(), systemdPath, "--version").Output()
	if err != nil {
		t.Skipf("the units need systemd: %v", err)
	}
	f := strings.Fields(string(out)) // systemd 255 (255.4-1ubuntu8)
	if version, err := strconv.Atoi(f[min(1, len(f)-1)]); err != nil || version < oldestSystemd {
		t.Skipf("the units need systemd %d or newer: this is %q", oldestSystemd, out)
	}
	parent, err := ownCgroup()
	if err != nil {
		t.Skipf("systemd needs a cgroup v2 of its own: %v", err)
	}
	probe, err := os.MkdirTemp(parent, "ruralz-test-probe-")
	if err != nil {
		t.Skipf("systemd needs a cgroup v2 of its own: %v", err)
	}
	if err := os.Remove(probe); err != nil {
		t.Fatal(err)
	}
}

// ownCgroup returns the directory of the cgroup v2 that this process is in.
func ownCgroup() (string, error) {
	mounts, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return "", err
	}
	own, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return "", err
	}
	for line := range strings.Lines(string(mounts)) {
		// ID, parent, device, root and mount point, then what it is.
		what, kind, _ := strings.Cut(line, " - ")
		f := strings.Fields(what)
		if !strings.HasPrefix(kind, "cgroup2 ") || len(f) < 5 {
			continue
		}
		for line := range strings.Lines(string(own)) {
			if path, ok := strings.CutPrefix(strings.TrimSpace(line), "0::"); ok {
				return filepath.Join(f[4], strings.TrimPrefix(path, strings.TrimSuffix(f[3], "/"))), nil
			}
		}
	}
	return "", errors.New("no cgroup2 file system is mounted")
}

// joinScript is what unshare runs as the first process of a guest: alone in
// the cgroup $1, which becomes the root of what it sees of them, it goes on
// with the script $2.
const joinScript = `echo 0 >"$1/cgroup.procs" && shift && exec unshare --cgroup /bin/sh "$@"`

// bootScript makes the directory $1 the root of the system, with the
// directories of the further arguments, each a source and a target, bound
// into it, and becomes systemd. Like a container runtime it shows the kernel's
// settings read-only, but for those of the guest's own network, and leaves out
// the capabilities that reach beyond the guest.
const bootScript = `set -e
root=$1
console=$(tty)
shift
mount --make-rprivate /
mount --bind "$root" "$root"
mount --rbind /usr "$root/usr"
mount -o remount,ro,bind "$root/usr"
while [ $# -gt 0 ]; do
  mount --bind "$1" "$root$2"
  shift 2
done
mount -t proc proc "$root/proc"
mount --bind "$root/proc/sys" "$root/proc/sys"
mount --bind "$root/proc/sys/net" "$root/proc/sys/net"
mount -o remount,ro,bind "$root/proc/sys"
mount -t sysfs -o ro sysfs "$root/sys"
mount -t cgroup2 cgroup2 "$root/sys/fs/cgroup"
mount -t tmpfs tmpfs "$root/run"
mount -t tmpfs tmpfs "$root/tmp"
mount -t tmpfs -o mode=755 tmpfs "$root/dev"
for device in null zero full random urandom tty; do
  : >"$root/dev/$device"
  mount --bind "/dev/$device" "$root/dev/$device"
done
: >"$root/dev/console"
mount --bind "$console" "$root/dev/console"
mkdir "$root/dev/pts" "$root/dev/shm"
mount -t devpts -o newinstance,ptmxmode=0666,mode=620 devpts "$root/dev/pts"
ln -s pts/ptmx "$root/dev/ptmx"
cd "$root"
pivot_root . mnt
umount -l /mnt
exec env -i container=ruralz-test PATH=/usr/sbin:/usr/bin setpriv \
  --bounding-set=-sys_module,-sys_rawio,-sys_time,-sys_boot,-syslog,-mac_admin,-mac_override,-mknod --inh-caps=-all \
  ` + systemdPath + ` --system --unit=multi-user.target --log-target=console --show-status=yes
`

// newGuest makes systemd the service manager of m, and boots it.
func newGuest(t *testing.T, m *machine) {
	t.Helper()
	parent, err := ownCgroup()
	if err != nil {
		t.Fatal(err)
	}
	g := &guest{m: m, cgroup: filepath.Join(parent, "ruralz-test-"+filepath.Base(m.r.Dir()))}
	m.services = g
	for _, dir := range []string{"dev", "mnt", "proc", "root", "run", "sys", "tmp", "usr", "var/lib/ruralz", "var/lib/ruralz-control"} {
		if err := os.MkdirAll(filepath.Join(m.root, dir), 0o755); err != nil { //nolint:gosec // G301: the services pass through it, each as a user of its own.
			t.Fatal(err)
		}
	}
	for _, dir := range []string{"bin", "sbin", "lib", "lib64"} {
		if to, err := os.Readlink("/" + dir); err == nil {
			if err := os.Symlink(to, filepath.Join(m.root, dir)); err != nil {
				t.Fatal(err)
			}
		}
	}
	m.write(t, "/etc/machine-id", nil, 0o444, 0)
	m.own[systemdUnits] = filepath.Join(filepath.Dir(m.root), "units")
	for _, name := range hostUnits() {
		m.write(t, systemdUnits+"/"+name, readFile(t, filepath.Join(systemdUnits, name)), 0o644, 0)
		for _, by := range []string{"sysinit.target", "sockets.target"} {
			if _, err := os.Lstat(filepath.Join(systemdUnits, by+".wants", name)); err != nil {
				continue
			}
			wants := m.at(systemdUnits + "/" + by + ".wants")
			if err := errors.Join(os.MkdirAll(wants, 0o755), os.Symlink("../"+name, filepath.Join(wants, name))); err != nil { //nolint:gosec // G301: as the host has it.
				t.Fatal(err)
			}
		}
	}
	g.script = m.r.file(t, "vm/boot.sh", []byte(bootScript))
	t.Cleanup(func() { // before the teardown scans what it leaves
		if g.vm == nil {
			return
		}
		for _, unit := range g.installed {
			if err := os.WriteFile(filepath.Join(m.logs, unit+".log"), []byte(g.journal(t, unit)), 0o600); err != nil {
				t.Error(err)
			}
		}
		g.off(t)
	})
	g.boot(t)
}

// boot starts the guest and waits until it has started its units.
func (g *guest) boot(t *testing.T) {
	t.Helper()
	if err := os.Mkdir(g.cgroup, 0o755); err != nil { //nolint:gosec // G301: as every cgroup is.
		t.Fatal(err)
	}
	console, err := proc.NewTerminal()
	if err != nil {
		t.Fatal(err)
	}
	args := []string{"--fork", "--kill-child", "--pid", "--mount", "--uts", "--ipc", "/bin/sh", "-c", joinScript, "sh", g.cgroup, g.script, g.m.root}
	for target, source := range g.m.own {
		args = append(args, source, target)
	}
	g.boots++
	g.vm, err = g.m.r.Start(t.Context(), topology.Program{
		Name: fmt.Sprintf("boot-%d", g.boots), Path: "/usr/bin/unshare", Args: args, Env: []string{"PATH=/usr/sbin:/usr/bin"},
		Host: g.m.host, LogDir: g.m.logs, Terminal: console,
	})
	if err != nil {
		t.Fatal(err)
	}
	g.m.r.until(t, realTime, "the machine has booted", func() error {
		if g.vm.State() != nil {
			_, console := g.vm.Output()
			t.Fatalf("the machine ended with %v:\n%s", g.vm.State(), console)
		}
		children, err := g.vm.Children()
		if err != nil || len(children) != 1 {
			return fmt.Errorf("it has the processes %v, %w", children, err)
		}
		g.init = children[0]
		if out, err := g.run("systemctl", "is-system-running"); err != nil {
			return fmt.Errorf("it is %s", out)
		}
		return nil
	})
}

// off takes the power from the guest, which ends all it runs.
func (g *guest) off(t *testing.T) {
	t.Helper()
	if err := g.vm.Kill(); err != nil {
		t.Fatal(err)
	}
	<-g.vm.Done()
	g.m.r.until(t, realTime, "the cgroups of the machine are gone", func() error {
		var dirs []string
		if err := filepath.WalkDir(g.cgroup, func(path string, d fs.DirEntry, err error) error {
			if err == nil && d.IsDir() {
				dirs = append(dirs, path)
			}
			return err
		}); err != nil {
			return err
		}
		for _, dir := range slices.Backward(dirs) { // those below first
			if err := os.Remove(dir); err != nil {
				return err // a process there is about to end
			}
		}
		return nil
	})
}

// run runs a command on the guest as root and returns what it printed.
func (g *guest) run(args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), waitLimit) // the guest's cleanup runs some
	defer cancel()
	cmd := exec.CommandContext(ctx, "nsenter", append([]string{"--target", strconv.Itoa(g.init), "--all"}, args...)...) //nolint:gosec // G204: commands of this file on the guest.
	cmd.Env = []string{"PATH=/usr/sbin:/usr/bin", "LANG=C.UTF-8"}
	out, err := cmd.CombinedOutput()
	if err != nil {
		err = fmt.Errorf("%s: %w: %s", strings.Join(args, " "), err, out)
	}
	return string(out), err
}

// must is run for a command that has to succeed.
func (g *guest) must(t *testing.T, args ...string) string {
	t.Helper()
	out, err := g.run(args...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func (g *guest) sysusers(t *testing.T) {
	t.Helper()
	g.must(t, "systemd-sysusers")
}

func (g *guest) sysctl(t *testing.T) {
	t.Helper()
	g.must(t, "/usr/lib/systemd/systemd-sysctl", "/etc/sysctl.d/99-ruralzd.conf")
}

func (g *guest) enable(t *testing.T, unit string) error {
	t.Helper()
	g.installed = append(g.installed, unit)
	_, err := g.run("systemctl", "enable", "--now", unit)
	return err
}

func (g *guest) start(t *testing.T, unit string) error {
	t.Helper()
	_, err := g.run("systemctl", "start", unit)
	return err
}

func (g *guest) reload(t *testing.T, unit string) error {
	t.Helper()
	_, err := g.run("systemctl", "reload", unit)
	return err
}

func (g *guest) stop(t *testing.T, unit string) error {
	t.Helper()
	if _, err := g.run("systemctl", "stop", unit); err != nil {
		return err
	}
	if s := g.state(t, unit); s.active != inactive || s.result != success {
		return fmt.Errorf("%s.service stopped as %+v:\n%s", unit, s, g.journal(t, unit))
	}
	return nil
}

func (g *guest) crash(t *testing.T, unit string) {
	t.Helper()
	was := g.state(t, unit)
	g.must(t, "kill", "-KILL", strconv.Itoa(was.pid))
	g.m.is(t, realTime, unit, "has restarted", func(s state) bool { return s.active == active && s.restarts == was.restarts+1 })
}

func (g *guest) losesPower(t *testing.T) {
	t.Helper()
	g.off(t)
	g.boot(t)
}

// watched waits for two messages to the watchdog of each unit: the second
// comes half its time after the first, whichever process of the unit sends
// it.
func (g *guest) watched(t *testing.T, units ...string) {
	t.Helper()
	for range 2 {
		before := map[string]string{}
		for _, unit := range units {
			before[unit] = g.show(t, unit, "WatchdogTimestampMonotonic")["WatchdogTimestampMonotonic"]
		}
		g.m.r.until(t, realTime, "systemd hears WATCHDOG=1", func() error {
			for _, unit := range units {
				if at := g.show(t, unit, "WatchdogTimestampMonotonic")["WatchdogTimestampMonotonic"]; at == before[unit] {
					return fmt.Errorf("%s.service sent the last one at %s", unit, at)
				}
			}
			return nil
		})
	}
}

// show returns properties of a unit.
func (g *guest) show(t *testing.T, unit string, properties ...string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for line := range strings.Lines(g.must(t, "systemctl", "show", "--property="+strings.Join(properties, ","), unit)) {
		if name, value, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
			out[name] = value
		}
	}
	return out
}

func (g *guest) state(t *testing.T, unit string) state {
	t.Helper()
	p := g.show(t, unit, "ActiveState", "StatusText", "Result", "MainPID", "NRestarts")
	s := state{active: p["ActiveState"], status: p["StatusText"], result: p["Result"]}
	var err, errRestarts error
	s.pid, err = strconv.Atoi(p["MainPID"])
	s.restarts, errRestarts = strconv.Atoi(p["NRestarts"])
	if err := errors.Join(err, errRestarts); err != nil {
		t.Fatal(err)
	}
	// Gone with the last process of the unit.
	b, err := os.ReadFile(filepath.Join(g.cgroup, "system.slice", unit+".service", "cgroup.procs")) //nolint:gosec // G304: a cgroup of the guest.
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	s.processes = strings.Count(string(b), "\n")
	return s
}

func (g *guest) journal(t *testing.T, unit string) string {
	t.Helper()
	out, err := g.run("journalctl", "--no-pager", "--output=cat", "--unit="+unit)
	if err != nil {
		t.Error(err)
	}
	return out
}

// obeyed checks that systemd took every message it was sent.
func (g *guest) obeyed(t *testing.T) {
	t.Helper()
	_, console := g.vm.Output()
	for line := range strings.Lines(string(console)) {
		if strings.Contains(line, "notification message from PID") || strings.Contains(line, "notify message of PID") {
			t.Errorf("systemd refused a message: %s", line)
		}
	}
}
