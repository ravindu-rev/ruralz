// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package proc

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// Tests for Spec.Container, AddBridge and NewNetNS, inside a RunInNetNS
// child, with this test binary as the process in the container
// (TestContainerHelper).

const containerEnv = "RURALZ_PROC_CONTAINER"

// view is what a process in a container finds.
type view struct {
	Root       []string // the entries of "/"
	Dir        string
	UID, GID   int
	Groups     []int
	Devices    map[string]string // the up devices and their IPv4 address
	Files      map[string]string // the files it was told to read
	Writes     map[string]string // the error of a write in each directory, "" for none
	Reply      string            // what the address it was told to dial answered
	ReplyError string
}

// TestContainerHelper is the process in a container.
func TestContainerHelper(t *testing.T) {
	switch os.Getenv(containerEnv) {
	case "":
		t.Skip("child process of the container tests")
	case "view":
		_ = json.NewEncoder(os.Stdout).Encode(look(t.Context()))
	case "serve":
		ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", ":7000")
		if err != nil {
			_, _ = os.Stderr.WriteString(err.Error())
			os.Exit(2)
		}
		_, _ = os.Stdout.WriteString("ready\n")
		for {
			c, err := ln.Accept()
			if err != nil {
				os.Exit(2)
			}
			host, _, _ := net.SplitHostPort(c.RemoteAddr().String())
			_, _ = c.Write([]byte("hello " + host))
			_ = c.Close()
		}
	}
	os.Exit(0)
}

// look returns what the calling process finds.
func look(ctx context.Context) view {
	v := view{UID: os.Getuid(), GID: os.Getgid(), Devices: map[string]string{}, Files: map[string]string{}, Writes: map[string]string{}}
	v.Dir, _ = os.Getwd()
	v.Groups, _ = os.Getgroups()
	entries, _ := os.ReadDir("/")
	for _, e := range entries {
		v.Root = append(v.Root, e.Name())
	}
	devices, _ := net.Interfaces()
	for _, d := range devices {
		if d.Flags&net.FlagUp == 0 {
			continue
		}
		v.Devices[d.Name] = ""
		addrs, _ := d.Addrs()
		for _, a := range addrs {
			if p, err := netip.ParsePrefix(a.String()); err == nil && p.Addr().Is4() {
				v.Devices[d.Name] = p.String()
			}
		}
	}
	for name := range strings.FieldsSeq(os.Getenv("READ")) {
		b, err := os.ReadFile(name) //nolint:gosec // G304: a file the test mounted.
		if err != nil {
			b = []byte(err.Error())
		}
		v.Files[name] = string(b)
	}
	for dir := range strings.FieldsSeq(os.Getenv("WRITE")) {
		v.Writes[dir] = ""
		if err := os.WriteFile(filepath.Join(dir, "written"), []byte("here"), 0o600); err != nil {
			v.Writes[dir] = "other"
			for text, errno := range map[string]syscall.Errno{"EROFS": syscall.EROFS, "EACCES": syscall.EACCES} {
				if errors.Is(err, errno) {
					v.Writes[dir] = text
				}
			}
		}
	}
	if addr := os.Getenv("DIAL"); addr != "" {
		reply, err := dialHello(ctx, addr)
		v.Reply = reply
		if err != nil {
			v.ReplyError = err.Error()
		}
	}
	return v
}

// dialHello returns what the server at addr says.
func dialHello(ctx context.Context, addr string) (string, error) {
	c, err := (&net.Dialer{Timeout: 10 * time.Second}).DialContext(ctx, "tcp", addr)
	if err != nil {
		return "", err
	}
	defer func() { _ = c.Close() }()
	b, err := io.ReadAll(c)
	return string(b), err
}

// contained returns the Spec of this test binary in a container whose root
// is empty but for the mounts and what the binary needs to run: the
// system's libraries when it is linked against them.
func contained(t *testing.T, mode string, c Container, vars ...string) Spec {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	c.Mounts = append([]Mount{{Source: exe, Target: "/bin/helper", ReadOnly: true}}, c.Mounts...)
	for _, dir := range []string{"/lib", "/lib64", "/usr"} {
		if _, err := os.Stat(dir); err == nil {
			c.Mounts = append(c.Mounts, Mount{Source: dir, Target: dir, ReadOnly: true})
		}
	}
	return Spec{
		Name: mode, Path: "/bin/helper", Args: []string{"-test.run=^TestContainerHelper$", "-test.count=1"},
		Env: append([]string{containerEnv + "=" + mode}, vars...), Container: &c,
	}
}

// viewed runs the helper in the container and returns what it found.
func viewed(t *testing.T, c Container, vars ...string) view {
	t.Helper()
	p, err := Start(ctx(t), contained(t, "view", c, vars...))
	if err != nil {
		t.Fatal(err)
	}
	code, err := p.Wait(ctx(t))
	out, errs := p.Output()
	if err != nil || code != 0 {
		t.Fatalf("the helper = %d, %v\n%s", code, err, errs)
	}
	var v view
	if err := json.Unmarshal(out, &v); err != nil {
		t.Fatalf("%v in %s", err, out)
	}
	return v
}

// rootDir returns a container root that every user can enter, as an
// image's is.
func rootDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o755); err != nil { //nolint:gosec // G302: the container's user enters it.
		t.Fatal(err)
	}
	return dir
}

// TestContainerChild runs inside the namespace TestContainer creates.
func TestContainerChild(t *testing.T) {
	if !NetNSChild(t) {
		t.Skip("run by TestContainer")
	}
	t.Run("root and mounts", func(t *testing.T) {
		root, writable, readOnly := rootDir(t), t.TempDir(), t.TempDir()
		file := filepath.Join(t.TempDir(), "hosts")
		for name, body := range map[string]string{filepath.Join(readOnly, "key"): "secret", file: "10.0.0.1 a"} {
			if err := os.WriteFile(name, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		v := viewed(t, Container{Root: root, Mounts: []Mount{
			{Source: writable, Target: "/var/lib/data"},
			{Source: readOnly, Target: "/etc/keys", ReadOnly: true},
			{Source: file, Target: "/etc/hosts", ReadOnly: true},
		}}, "READ=/etc/keys/key /etc/hosts", "WRITE=/ /var/lib/data /etc/keys /bin")
		for _, name := range v.Root {
			if !slices.Contains([]string{"bin", "etc", "lib", "lib64", "usr", "var"}, name) {
				t.Errorf("the container sees /%s of the host", name)
			}
		}
		if v.Dir != "/" {
			t.Errorf("it starts in %q, want /", v.Dir)
		}
		want := map[string]string{"/etc/keys/key": "secret", "/etc/hosts": "10.0.0.1 a"}
		for name, body := range want {
			if v.Files[name] != body {
				t.Errorf("%s = %q, want %q", name, v.Files[name], body)
			}
		}
		for dir, want := range map[string]string{"/": "EROFS", "/bin": "EROFS", "/etc/keys": "EROFS", "/var/lib/data": ""} {
			if got := v.Writes[dir]; got != want {
				t.Errorf("a write in %s = %q, want %q", dir, got, want)
			}
		}
		if b, err := os.ReadFile(filepath.Join(writable, "written")); err != nil || string(b) != "here" { //nolint:gosec // G304: the test's directory.
			t.Errorf("the mounted directory holds %q, %v; want what the container wrote", b, err)
		}
		// The caller's namespace has none of the mounts.
		b, err := os.ReadFile("/proc/self/mountinfo")
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(b), root) {
			t.Error("the container's mounts outlive it")
		}
		if err := os.WriteFile(filepath.Join(root, "after"), nil, 0o600); err != nil {
			t.Errorf("the root stays read-only to the caller: %v", err)
		}
	})
	t.Run("user", func(t *testing.T) {
		if os.Getenv(EnvNetNSUser) == "1" {
			t.Skip("a user namespace that maps one user")
		}
		const id = 65532
		data, keys := t.TempDir(), t.TempDir()
		key := filepath.Join(keys, "key")
		if err := os.WriteFile(key, []byte("secret"), 0o600); err != nil {
			t.Fatal(err)
		}
		for name, mode := range map[string]os.FileMode{data: 0o700, keys: 0o750, key: 0o440} {
			if err := os.Chown(name, 0, id); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(name, mode); err != nil {
				t.Fatal(err)
			}
		}
		v := viewed(t, Container{Root: rootDir(t), UID: id, GID: id, Mounts: []Mount{
			{Source: data, Target: "/data"}, {Source: keys, Target: "/keys", ReadOnly: true},
		}}, "READ=/keys/key", "WRITE=/data")
		if v.UID != id || v.GID != id || len(v.Groups) > 1 {
			t.Errorf("it runs as %d:%d with groups %v, want %d:%d alone", v.UID, v.GID, v.Groups, id, id)
		}
		if v.Files["/keys/key"] != "secret" {
			t.Errorf("a file its group may read = %q", v.Files["/keys/key"])
		}
		if v.Writes["/data"] != "EACCES" {
			t.Errorf("a write in root's directory = %q, want EACCES", v.Writes["/data"])
		}
	})
	t.Run("network", func(t *testing.T) {
		if err := AddBridge("rzb0", netip.MustParsePrefix("10.198.0.1/16")); err != nil {
			t.Fatal(err)
		}
		spaces := map[string]*NetNS{}
		for name, prefix := range map[string]string{"rzp1": "10.198.1.1/16", "rzp2": "10.198.1.2/16"} {
			ns, err := NewNetNS("rzb0", name, netip.MustParsePrefix(prefix))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = ns.Close() }()
			spaces[name] = ns
		}
		server, err := Start(ctx(t), contained(t, "serve", Container{Root: rootDir(t), NetNS: spaces["rzp1"]}))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = server.Kill() }()
		if _, err := server.WaitOutput(ctx(t), regexp.MustCompile("ready\n")); err != nil {
			t.Fatal(err)
		}
		v := viewed(t, Container{Root: rootDir(t), NetNS: spaces["rzp2"]}, "DIAL=10.198.1.1:7000")
		if want := map[string]string{"lo": "127.0.0.1/8", PodDevice: "10.198.1.2/16"}; len(v.Devices) != 2 || v.Devices["lo"] != want["lo"] || v.Devices[PodDevice] != want[PodDevice] {
			t.Errorf("devices = %v, want %v", v.Devices, want)
		}
		if v.Reply != "hello 10.198.1.2" {
			t.Errorf("one namespace reaching the other = %q %s", v.Reply, v.ReplyError)
		}
		if got, err := dialHello(t.Context(), "10.198.1.1:7000"); err != nil || got != "hello 10.198.0.1" {
			t.Errorf("the caller reaching a namespace = %q, %v", got, err)
		}
		// The caller stays in its own namespace.
		if _, err := net.InterfaceByName(PodDevice); err == nil {
			t.Errorf("the caller has the device %s of a pod", PodDevice)
		}
		if _, err := NewNetNS("rz-none", "rzp3", netip.MustParsePrefix("10.198.1.3/16")); err == nil {
			t.Error("NewNetNS on a bridge that does not exist: want error")
		}
		if err := AddBridge("rzb0", netip.MustParsePrefix("10.197.0.1/16")); !errors.Is(err, syscall.EEXIST) {
			t.Errorf("AddBridge of an existing device = %v, want EEXIST", err)
		}
	})
	t.Run("a mount that does not exist", func(t *testing.T) {
		s := contained(t, "view", Container{Root: rootDir(t), Mounts: []Mount{{Source: filepath.Join(t.TempDir(), "none"), Target: "/data"}}})
		if _, err := Start(ctx(t), s); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("Start = %v, want the missing source", err)
		}
	})
}

// TestOnSpareThread: what runs in namespaces of its own never holds the main
// thread, also when the goroutine that asks for it runs there.
func TestOnSpareThread(t *testing.T) {
	for range 50 {
		on := make(chan int, 1)
		onSpareThread(func() { on <- unix.Gettid() })
		if tid := <-on; tid == os.Getpid() {
			t.Fatal("it ran on the main thread")
		}
	}
}

// TestMountPointIsNeverOpen: a file to mount on is created without opening
// it. A process that another goroutine forks holds every open file until it
// runs its own program, and the kernel refuses to make a mount read-only while
// a file on it is open for writing, so a container that starts beside other
// processes would fail now and then.
func TestMountPointIsNeverOpen(t *testing.T) {
	source, root := filepath.Join(t.TempDir(), "hosts"), t.TempDir()
	if err := os.WriteFile(source, []byte("10.0.0.1 a"), 0o600); err != nil {
		t.Fatal(err)
	}
	fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(fd) }()
	if _, err := unix.InotifyAddWatch(fd, root, unix.IN_CREATE|unix.IN_OPEN); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(root, "hosts")
	if err := mountPoint(source, target); err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 4096)
	n, err := unix.Read(fd, b)
	if err != nil {
		t.Fatal(err)
	}
	// An event is its watch, its mask, a cookie and the length of the name
	// after it, 4 bytes each.
	var masks []uint32
	for e := b[:n]; len(e) > 0; e = e[16+binary.NativeEndian.Uint32(e[12:]):] {
		masks = append(masks, binary.NativeEndian.Uint32(e[4:]))
	}
	if !slices.Equal(masks, []uint32{unix.IN_CREATE}) {
		t.Errorf("events in the root = %#x, want the creation alone, %#x", masks, unix.IN_CREATE)
	}
	fi, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if !fi.Mode().IsRegular() || fi.Size() != 0 {
		t.Errorf("the mount point is %v of %d bytes, want an empty file", fi.Mode(), fi.Size())
	}
	if err := mountPoint(source, target); err != nil {
		t.Errorf("a mount point that exists: %v", err)
	}
}

func TestContainer(t *testing.T) { // a container's root, mounts, user and network
	user := netnsUser(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	_, err := RunInNetNS(ctx, NetNSOptions{TestName: "TestContainerChild", User: user})
	if errors.Is(err, ErrChildSkipped) {
		t.Skip(err)
	}
	if err != nil {
		t.Fatalf("RunInNetNS = %v", err)
	}
}

// TestContainerRefused: Start refuses a container it would set up otherwise
// than its description says, before it creates anything.
func TestContainerRefused(t *testing.T) {
	for name, c := range map[string]Container{
		"no root":         {},
		"a relative root": {Root: "root"},
		"the host's root": {Root: "/"},
		"a relative path": {Root: "/r", Mounts: []Mount{{Source: "/s", Target: "data"}}},
		"a path outside":  {Root: "/r", Mounts: []Mount{{Source: "/s", Target: "/../data"}}},
		"a second root":   {Root: "/r", Mounts: []Mount{{Source: "/s", Target: "/"}}},
		"a user alone":    {Root: "/r", UID: 1},
	} {
		s := helper("echo")
		s.Container = &c
		if p, err := Start(ctx(t), s); err == nil {
			_ = p.Kill()
			t.Errorf("%s: Start = nil, want an error", name)
		}
	}
}
