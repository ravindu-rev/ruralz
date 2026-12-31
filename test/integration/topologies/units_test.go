// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration && linux

package topologies_test

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/testkit/binaries"
	"github.com/ravindu-rev/ruralz/internal/testkit/proc"
	"github.com/ravindu-rev/ruralz/internal/testkit/topology"
)

// unit is what a unit file asks a service manager to do for its service.
type unit struct {
	name string
	// exec and reload are the commands of ExecStart= and ExecReload=.
	exec, reload []string
	// env are the settings of Environment=, and envFile is EnvironmentFile=,
	// whose settings come after them.
	env     []string
	envFile string
	// user is User=, whose group is Group=, and data the directory of
	// StateDirectory=, which is the service's.
	user, data string
	// anyone is NotifyAccess=all: each process of the unit may notify, not
	// the main one alone.
	anyone bool
	// restarts is Restart=on-failure.
	restarts bool
	// startWithin and stopWithin are TimeoutStartSec=, which a reload has
	// too, and TimeoutStopSec=.
	startWithin, stopWithin, watchdog time.Duration
}

// parseUnit reads a unit file. A setting that neither it nor the container
// of the service answers for fails the test, so none goes unseen.
func parseUnit(t *testing.T, name string, file []byte) unit {
	t.Helper()
	u := unit{name: name}
	section := ""
	for line := range strings.Lines(string(file)) {
		line = strings.TrimSpace(line)
		if line == "" || strings.ContainsRune("#;", rune(line[0])) {
			continue
		}
		if line[0] == '[' {
			section = line
			continue
		}
		key, value, _ := strings.Cut(line, "=")
		if section != "[Service]" {
			continue
		}
		wants := func(want string) {
			if value != want {
				t.Fatalf("%s.service has %s, and the stand-in for systemd does %s=%s alone", name, line, key, want)
			}
		}
		lasts := func() time.Duration {
			if _, err := strconv.Atoi(value); err == nil {
				value += "s"
			}
			d, err := time.ParseDuration(value)
			if err != nil {
				t.Fatalf("%s.service: %s: %v", name, line, err)
			}
			return d
		}
		switch key {
		case "Type":
			wants("notify")
		case "KillMode":
			wants("control-group")
		case "KillSignal":
			wants("SIGTERM")
		case "StateDirectoryMode":
			wants("0700")
		case "NotifyAccess":
			wants("all")
			u.anyone = true
		case "Restart":
			wants("on-failure")
			u.restarts = true
		case "User":
			u.user = value
		case "Group":
			wants(u.user)
		case "StateDirectory":
			u.data = "/var/lib/" + value
		case "Environment":
			u.env = append(u.env, value)
		case "EnvironmentFile":
			u.envFile = value
		case "ExecStart":
			u.exec = strings.Fields(value)
		case "ExecReload":
			u.reload = strings.Fields(value)
		case "TimeoutStartSec":
			u.startWithin = lasts()
		case "TimeoutStopSec":
			u.stopWithin = lasts()
		case "WatchdogSec":
			u.watchdog = lasts()
		case "ProtectSystem", "PrivateTmp", "PrivateDevices":
			// The container: nothing but its data directory and a /tmp of
			// its own to write to, and no device but the harmless ones.
		case "NoNewPrivileges", "CapabilityBoundingSet", "AmbientCapabilities", "ProtectHome", "ProtectKernelTunables",
			"ProtectKernelModules", "ProtectKernelLogs", "ProtectControlGroups", "ProtectClock", "ProtectHostname",
			"RestrictAddressFamilies", "RestrictNamespaces", "RestrictRealtime", "RestrictSUIDSGID", "LockPersonality",
			"SystemCallArchitectures", "UMask", "LimitNOFILE":
			// What only systemd confines a service with (TestT5Systemd).
		default:
			t.Fatalf("the stand-in for systemd does not know %s of %s.service", line, name)
		}
	}
	if len(u.exec) == 0 || u.user == "" || u.data == "" || u.envFile == "" || u.startWithin == 0 || u.stopWithin == 0 || u.watchdog == 0 {
		t.Fatalf("%s.service leaves out what the stand-in for systemd needs: %+v", name, u)
	}
	return u
}

// notice is a message of a process to its service manager, sd_notify(3).
type notice struct {
	pid int
	// set are its assignments.
	set []string
}

// value returns what the message sets name to.
func (n notice) value(name string) (string, bool) {
	for _, s := range n.set {
		if v, ok := strings.CutPrefix(s, name+"="); ok {
			return v, true
		}
	}
	return "", false
}

// standin is the service manager of a machine on the topology's clock. It
// does for each unit what its file asks of systemd: the processes in a
// container of their own, the environment, the user and the data directory,
// READY=1 awaited, and SIGTERM and SIGKILL by the times of the unit, whose
// messages it reads.
type standin struct {
	m       *machine
	running map[string]*service
	// enabled are the units to start at each boot.
	enabled []string
	// cleanup is that of the test whose steps the units outlive.
	cleanup func(func())
}

// service is a unit as the standin runs it.
type service struct {
	unit
	journal *os.File
	// main is its main process, and group every process that was.
	main  *proc.Process
	group []*proc.Process
	// passed are the processes that a successor took the place of, each with
	// how many messages there were by then.
	passed map[*proc.Process]int
	// runs numbers its processes, and restarts counts those that took the
	// place of one that failed.
	runs     int
	restarts int

	mu      sync.Mutex
	notices []notice
}

// newStandin makes a standin the service manager of m.
func newStandin(t *testing.T, m *machine) {
	t.Helper()
	m.services = &standin{m: m, running: map[string]*service{}, cleanup: t.Cleanup}
}

// service returns the service of a unit.
func (s *standin) service(t *testing.T, name string) *service {
	t.Helper()
	if svc := s.running[name]; svc != nil {
		return svc
	}
	u, ok := s.m.units[name]
	if !ok {
		t.Fatalf("%s.service is not installed", name)
	}
	svc := &service{unit: u, passed: map[*proc.Process]int{}}
	var err error
	if svc.journal, err = os.OpenFile(filepath.Join(s.m.logs, name+".log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err != nil { //nolint:gosec // G304: a log file of the suite.
		t.Fatal(err)
	}
	s.cleanup(func() { _ = svc.journal.Close() })
	s.listens(t, svc)
	s.running[name] = svc
	return svc
}

// notifySocket is where a unit's processes find the socket of its messages.
func (s *service) notifySocket() string { return "/run/systemd/notify-" + s.name }

// listens reads the messages of a service, with who sent each.
func (s *standin) listens(t *testing.T, svc *service) {
	t.Helper()
	path := s.m.at(svc.notifySocket())
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil { //nolint:gosec // G301: the services pass through it, each as a user of its own.
		t.Fatal(err)
	}
	conn, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: path, Net: "unixgram"})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := conn.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var failed error
	err = raw.Control(func(fd uintptr) {
		failed = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_PASSCRED, 1)
	})
	if err := errors.Join(err, failed, os.Chmod(path, 0o777)); err != nil { //nolint:gosec // G302: as systemd's own, which every service writes to.
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		data, control := make([]byte, 4<<10), make([]byte, syscall.CmsgSpace(syscall.SizeofUcred))
		for {
			n, c, _, _, err := conn.ReadMsgUnix(data, control)
			if err != nil {
				return
			}
			svc.mu.Lock()
			svc.notices = append(svc.notices, notice{pid: sender(control[:c]), set: strings.Split(string(data[:n]), "\n")})
			svc.mu.Unlock()
		}
	}()
	s.cleanup(func() {
		_ = conn.Close()
		<-done
	})
}

// sender returns the process ID in the credentials that came with a message,
// and 0, which is nobody's, when it came without.
func sender(control []byte) int {
	messages, err := syscall.ParseSocketControlMessage(control)
	if err != nil {
		return 0
	}
	for i := range messages {
		if c, err := syscall.ParseUnixCredentials(&messages[i]); err == nil {
			return int(c.Pid)
		}
	}
	return 0
}

// said returns the messages of the process pid.
func (s *service) said(pid int) []notice {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.DeleteFunc(slices.Clone(s.notices), func(n notice) bool { return n.pid != pid })
}

// says reports how many messages of the process pid hold the assignment.
func (s *service) says(pid int, assignment string) int {
	return len(slices.DeleteFunc(s.said(pid), func(n notice) bool { return !slices.Contains(n.set, assignment) }))
}

// messages returns the messages so far, but for the first after ones.
func (s *service) messages(after int) []notice {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.notices[after:])
}

// live returns the processes of the service that run, the main one first.
func (s *service) live() []*proc.Process {
	list := slices.DeleteFunc(slices.Clone(s.group), func(p *proc.Process) bool { return p.State() != nil })
	slices.SortStableFunc(list, func(a, b *proc.Process) int {
		return strings.Compare(strconv.FormatBool(a != s.main), strconv.FormatBool(b != s.main))
	})
	return list
}

// becomes makes p the main process of the service.
func (s *service) becomes(p *proc.Process) {
	s.main = p
	s.group = append(s.group, p)
}

// environment returns the environment of the service's processes, which the
// service manager reads the file of anew for each.
func (s *standin) environment(t *testing.T, svc *service) []string {
	t.Helper()
	env := append([]string{
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin", "LANG=C.UTF-8", "USER=" + svc.user, "LOGNAME=" + svc.user,
		"HOME=" + svc.data, "STATE_DIRECTORY=" + svc.data, "NOTIFY_SOCKET=" + svc.notifySocket(),
	}, svc.env...)
	for line := range strings.Lines(s.m.read(t, svc.envFile)) {
		if line = strings.TrimSpace(line); line != "" && line[0] != '#' {
			env = append(env, line)
		}
	}
	return env
}

// container returns what a process of the service sees: the machine's files,
// of which it writes its data directory and a /tmp of its own alone.
func (s *standin) container(t *testing.T, svc *service) *proc.Container {
	t.Helper()
	tmp := filepath.Join(filepath.Dir(s.m.root), "tmp-"+svc.name)
	uid, gid := s.m.user(t, svc.user)
	if err := os.Mkdir(tmp, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		t.Fatal(err)
	}
	for _, dir := range []string{tmp, s.m.at(svc.data)} {
		if err := errors.Join(os.Chown(dir, uid, gid), os.Chmod(dir, 0o700)); err != nil { //nolint:gosec // G302: a directory of the service alone.
			t.Fatal(err)
		}
	}
	mounts := []proc.Mount{{Source: "/usr", Target: "/usr", ReadOnly: true}}
	for _, dir := range []string{"/bin", "/sbin", "/lib", "/lib64"} {
		// A link into /usr, except on a host that never merged them.
		switch to, err := os.Readlink(dir); {
		case err == nil:
			if err := os.Symlink(to, s.m.at(dir)); err != nil && !errors.Is(err, os.ErrExist) {
				t.Fatal(err)
			}
		case !errors.Is(err, os.ErrNotExist):
			mounts = append(mounts, proc.Mount{Source: dir, Target: dir, ReadOnly: true})
		}
	}
	mounts = append(mounts,
		proc.Mount{Source: s.m.at("/usr/local/bin"), Target: "/usr/local/bin", ReadOnly: true},
		proc.Mount{Source: s.m.at(svc.data), Target: svc.data},
		proc.Mount{Source: tmp, Target: "/tmp"},
		proc.Mount{Source: "/proc", Target: "/proc"})
	for _, device := range []string{"null", "zero", "full", "random", "urandom", "tty"} {
		mounts = append(mounts, proc.Mount{Source: "/dev/" + device, Target: "/dev/" + device})
	}
	return &proc.Container{Root: s.m.root, Mounts: mounts, UID: uint32(uid), GID: uint32(gid)} //nolint:gosec // G115: a user ID and a group ID.
}

// sysusers creates the users of the sysusers.d entries, with system IDs.
// Without root's rights over more than one user everything is one user's.
func (s *standin) sysusers(t *testing.T) {
	t.Helper()
	entries, err := filepath.Glob(s.m.at("/etc/sysusers.d/*.conf"))
	if err != nil {
		t.Fatal(err)
	}
	passwd := s.m.read(t, "/etc/passwd")
	for _, file := range entries {
		for line := range strings.Lines(s.m.read(t, "/etc/sysusers.d/"+filepath.Base(file))) {
			f := strings.Fields(line)
			if len(f) < 4 || f[0] != "u" || f[2] != "-" || strings.Contains(passwd, "\n"+f[1]+":") {
				continue
			}
			id := 0
			if severalUsers(t) {
				id = 1000 - strings.Count(passwd, "\n") // the system's, from above
			}
			passwd += fmt.Sprintf("%s:x:%d:%d::%s:/usr/sbin/nologin\n", f[1], id, id, f[len(f)-1])
		}
	}
	s.m.write(t, "/etc/passwd", []byte(passwd), 0o644, 0)
}

// severalUsers reports whether this process may run others as other users:
// a user namespace that a test of somebody else than root runs in maps that
// one alone.
func severalUsers(t *testing.T) bool {
	t.Helper()
	b, err := os.ReadFile("/proc/self/uid_map")
	if err != nil {
		t.Fatal(err)
	}
	f := strings.Fields(string(b))
	return len(f) != 3 || f[2] != "1"
}

// sysctl applies the settings of /etc/sysctl.d in the machine's network
// namespace. As systemd-sysctl does, it passes over those of the whole host,
// such as net.core.rmem_max, which another network namespace lacks or only
// reads.
func (s *standin) sysctl(t *testing.T) {
	t.Helper()
	entries, err := filepath.Glob(s.m.at("/etc/sysctl.d/*.conf"))
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range entries {
		for line := range strings.Lines(s.m.read(t, "/etc/sysctl.d/"+filepath.Base(file))) {
			name, value, ok := strings.Cut(line, "=")
			if !ok || line[0] == '#' {
				continue
			}
			path := "/proc/sys/" + strings.ReplaceAll(strings.TrimSpace(name), ".", "/")
			err := s.m.host.Do(func() error { return os.WriteFile(path, []byte(strings.TrimSpace(value)), 0o600) })
			switch {
			case errors.Is(err, fs.ErrNotExist), errors.Is(err, fs.ErrPermission):
				t.Logf("%s belongs to the host: %v", path, err)
			case err != nil:
				t.Fatal(err)
			}
		}
	}
}

func (s *standin) enable(t *testing.T, name string) error {
	t.Helper()
	s.enabled = append(s.enabled, name)
	return s.start(t, name)
}

func (s *standin) start(t *testing.T, name string) error {
	t.Helper()
	svc := s.service(t, name)
	if len(svc.live()) > 0 {
		return nil // it runs already
	}
	svc.restarts = 0
	return s.executes(t, svc)
}

// executes runs ExecStart= and waits for the READY=1 of the main process.
func (s *standin) executes(t *testing.T, svc *service) error {
	t.Helper()
	return s.awaits(t, svc, s.launches(t, svc))
}

// launches runs ExecStart=.
func (s *standin) launches(t *testing.T, svc *service) *proc.Process {
	t.Helper()
	svc.runs++
	// systemd names the process that the watchdog is for, which is known
	// once it runs.
	p, err := s.m.r.Start(t.Context(), topology.Program{
		Name: fmt.Sprintf("%s-%d", svc.name, svc.runs), Path: "/bin/sh", Args: append([]string{"-c", `WATCHDOG_PID=$$ exec "$@"`, "sh"}, svc.exec...),
		Env:  append(s.environment(t, svc), "WATCHDOG_USEC="+strconv.FormatInt(svc.watchdog.Microseconds(), 10)),
		Host: s.m.host, Container: s.container(t, svc), Clock: true, Output: svc.journal,
	})
	if err != nil {
		t.Fatalf("%v\n%s", err, s.journal(t, svc.name))
	}
	svc.becomes(p)
	return p
}

// awaits waits for the READY=1 of the main process p, and returns an error
// when that ends or takes longer than the unit gives it.
func (s *standin) awaits(t *testing.T, svc *service, p *proc.Process) error {
	t.Helper()
	var failed error
	since := s.m.r.Now()
	s.m.r.until(t, realTime, svc.name+" sends READY=1", func() error {
		took := s.m.r.Now().Sub(since)
		switch {
		case svc.says(p.PID(), "READY=1") > 0:
		case p.State() != nil:
			failed = fmt.Errorf("%s ended with %v before it was ready:\n%s", svc.name, p.State(), s.journal(t, svc.name))
		case took > svc.startWithin:
			failed = fmt.Errorf("%s sent no READY=1 within %s", svc.name, svc.startWithin)
		default:
			return errors.New("it does not")
		}
		return nil
	})
	return failed
}

// reload runs ExecReload=. When that starts a process that sends MAINPID=,
// a successor of the main process, the service goes on with it.
func (s *standin) reload(t *testing.T, name string) error {
	t.Helper()
	svc := s.service(t, name)
	if svc.main == nil || svc.main.State() != nil {
		return fmt.Errorf("%s is not active", name)
	}
	pid := strconv.Itoa(svc.main.PID())
	args := make([]string, 0, len(svc.reload))
	// succeeds says that the command starts the service's binary again, one
	// that follows the clock.
	succeeds := false
	for _, arg := range svc.reload {
		args = append(args, strings.ReplaceAll(arg, "$MAINPID", pid))
		if arg == svc.exec[0] {
			succeeds, _ = binaries.HasTestClock(s.m.at(arg)) // an error is a file that does not run
		}
	}
	svc.runs++
	before := len(svc.messages(0))
	p, err := s.m.r.Start(t.Context(), topology.Program{
		Name: fmt.Sprintf("%s-%d-reload", name, svc.runs), Path: args[0], Args: args[1:], Env: append(s.environment(t, svc), "MAINPID="+pid),
		Host: s.m.host, Container: s.container(t, svc), Clock: succeeds, Successor: succeeds, Output: svc.journal,
	})
	if err != nil {
		t.Fatalf("%v\n%s", err, s.journal(t, name))
	}
	ctx, cancel := context.WithTimeout(t.Context(), svc.startWithin)
	defer cancel()
	switch code, err := p.Wait(ctx); {
	case err != nil:
		return fmt.Errorf("ExecReload= of %s runs longer than %s: %w", name, svc.startWithin, err)
	case code != 0:
		return fmt.Errorf("ExecReload= of %s exits with %d:\n%s", name, code, s.journal(t, name))
	case !succeeds:
		return nil
	}
	return s.follows(t, svc, p, before)
}

// follows takes the successor that the reload p left behind over as the main
// process of the service, once it has said that it is.
func (s *standin) follows(t *testing.T, svc *service, p *proc.Process, before int) error {
	t.Helper()
	next := 0
	s.m.r.until(t, realTime, "the successor of "+svc.name+" sends MAINPID=", func() error {
		for i, n := range svc.messages(before) {
			if v, ok := n.value("MAINPID"); ok {
				if v != strconv.Itoa(n.pid) || !slices.Contains(n.set, "READY=1") {
					t.Fatalf("process %d sent %q, want its own process ID and READY=1", n.pid, n.set)
				}
				next = n.pid
				svc.passed[svc.main] = before + i
				return nil
			}
		}
		return fmt.Errorf("the messages since are %+v", svc.messages(before))
	})
	successor, err := s.m.r.TakeOver(t.Context(), p, fmt.Sprintf("%s-%d", svc.name, svc.runs), next)
	if err != nil {
		return err
	}
	svc.becomes(successor)
	return nil
}

func (s *standin) stop(t *testing.T, name string) error {
	t.Helper()
	svc := s.service(t, name)
	main := svc.main
	if main == nil || main.State() != nil {
		return nil
	}
	s.ends(t, svc)
	if code := main.State().ExitCode(); code != 0 {
		return fmt.Errorf("%s ended with %v within %s:\n%s", name, main.State(), svc.stopWithin, s.journal(t, name))
	}
	s.m.r.until(t, realTime, name+" has said that it stops", func() error {
		if svc.says(main.PID(), "STOPPING=1") != 1 || svc.says(main.PID(), "STATUS=draining") == 0 {
			return fmt.Errorf("want one STOPPING=1, and STATUS=draining: it said %+v", svc.said(main.PID()))
		}
		return nil
	})
	return nil
}

// ends stops every process of the service together, as KillMode= and the
// time of the unit say.
func (s *standin) ends(t *testing.T, svc *service) {
	t.Helper()
	var stops sync.WaitGroup
	for _, p := range svc.live() {
		stops.Go(func() { s.m.r.Terminate(t.Context(), p, svc.stopWithin) })
	}
	stops.Wait()
}

func (s *standin) crash(t *testing.T, name string) {
	t.Helper()
	svc := s.service(t, name)
	if err := svc.main.Kill(); err != nil {
		t.Fatal(err)
	}
	<-svc.main.Done()
	s.ends(t, svc) // what is left of the unit
	if !svc.unit.restarts {
		return
	}
	svc.restarts++
	if err := s.executes(t, svc); err != nil {
		t.Fatal(err)
	}
}

func (s *standin) losesPower(t *testing.T) {
	t.Helper()
	for _, svc := range s.running {
		for _, p := range svc.live() {
			if err := p.Kill(); err != nil {
				t.Fatal(err)
			}
			<-p.Done()
		}
	}
	// A boot starts the units together: none waits for another.
	started := map[*service]*proc.Process{}
	for _, name := range s.enabled {
		svc := s.service(t, name)
		svc.restarts = 0
		started[svc] = s.launches(t, svc)
	}
	for svc, p := range started {
		if err := s.awaits(t, svc, p); err != nil {
			t.Fatal(err)
		}
	}
}

// watched checks that the main process of each unit sends WATCHDOG=1 once in
// each half of the time after which systemd would kill it for its silence. The
// clock runs meanwhile, as what a process asks its own parts between two
// messages takes real time.
func (s *standin) watched(t *testing.T, units ...string) {
	t.Helper()
	const halves = 4
	since := s.m.r.Now()
	before := map[string]int{}
	for _, name := range units {
		svc := s.service(t, name)
		before[name] = svc.says(svc.main.PID(), "WATCHDOG=1")
	}
	s.m.r.until(t, brisk, fmt.Sprintf("%q feed their watchdogs", units), func() error {
		passed := s.m.r.Now().Sub(since)
		for _, name := range units {
			svc := s.service(t, name)
			sent, due := svc.says(svc.main.PID(), "WATCHDOG=1")-before[name], int(passed/(svc.watchdog/2))
			if sent < due-1 || sent > due+1 {
				t.Fatalf("%s sent WATCHDOG=1 %d times in %s, want it each %s", name, sent, passed, svc.watchdog/2)
			}
			if due < halves {
				return fmt.Errorf("%s have passed", passed)
			}
		}
		return nil
	})
}

func (s *standin) state(t *testing.T, name string) state {
	t.Helper()
	svc := s.service(t, name)
	out := state{active: inactive, result: success, processes: len(svc.live()), restarts: svc.restarts}
	switch {
	case svc.main == nil:
	case svc.main.State() == nil:
		out.active, out.pid = active, svc.main.PID()
		for _, n := range svc.said(out.pid) {
			if v, ok := n.value("STATUS"); ok {
				out.status = v
			}
		}
	case svc.main.State().ExitCode() != 0:
		out.active, out.result = "failed", svc.main.State().String()
	}
	return out
}

func (s *standin) journal(t *testing.T, name string) string {
	t.Helper()
	return string(readFile(t, filepath.Join(s.m.logs, name+".log")))
}

// obeyed checks the messages of every unit against NotifyAccess=, and that a
// process which has handed over sent nothing more, and ended by itself.
func (s *standin) obeyed(t *testing.T) {
	t.Helper()
	for _, svc := range s.running {
		mains := map[int]*proc.Process{}
		for _, p := range svc.group {
			mains[p.PID()] = p
			if _, handed := svc.passed[p]; handed && p.State() != nil && p.State().ExitCode() != 0 {
				t.Errorf("%s ended with %v after its successor took its place, want exit code 0", p.Name(), p.State())
			}
		}
		for i, n := range svc.messages(0) {
			p := mains[n.pid]
			if p == nil {
				t.Errorf("process %d of %s, which never was its main process, sent %q", n.pid, svc.name, n.set)
				continue
			}
			if last, handed := svc.passed[p]; handed && i > last {
				t.Errorf("%s sent %q after its successor took its place", p.Name(), n.set)
			}
			if _, succeeds := n.value("MAINPID"); succeeds && !svc.anyone {
				t.Errorf("%s sent %q, which systemd takes from the main process alone", p.Name(), n.set)
			}
		}
	}
}
