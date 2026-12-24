// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package proc

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"syscall"

	"golang.org/x/sys/unix"
)

// attr sets the root directory and the user of the container in a, which
// os/exec applies between the fork and the exec.
func (c *Container) attr(a *syscall.SysProcAttr) {
	a.Chroot = c.Root
	if c.UID != 0 {
		a.Credential = &syscall.Credential{Uid: c.UID, Gid: c.GID}
	}
}

// onSpareThread runs f on a goroutine of its own, locked to an OS thread that
// ends with it, so f may move the thread into namespaces in which no other
// goroutine must ever run. It is never the main thread, which the runtime
// cannot end and whose namespaces /proc/self shows as the process's.
func onSpareThread(f func()) {
	go func() {
		runtime.LockOSThread()
		if unix.Gettid() != os.Getpid() {
			f()
			return
		}
		// Hold the main thread until another goroutine has locked its own,
		// which is therefore another one, then give it back.
		locked := make(chan struct{})
		go func() {
			runtime.LockOSThread()
			close(locked)
			f()
		}()
		<-locked
		runtime.UnlockOSThread()
	}()
}

// enter moves the calling thread, which onSpareThread provides, into a mount
// namespace that holds the container's mounts and into its network
// namespace, so the process it forks next starts there.
func (c *Container) enter() error {
	if err := unix.Unshare(unix.CLONE_NEWNS); err != nil {
		return fmt.Errorf("container: a mount namespace: %w", err)
	}
	// Without this a mount below a shared one, as / is under systemd, would
	// show up in the caller's namespace too.
	if err := unix.Mount("none", "/", "", unix.MS_REC|unix.MS_PRIVATE, ""); err != nil {
		return fmt.Errorf("container: a private mount namespace: %w", err)
	}
	// The root becomes a mount of its own, which can then be read-only.
	if err := bind(c.Root, c.Root); err != nil {
		return err
	}
	readOnly := []string{c.Root}
	for _, m := range c.Mounts {
		target := filepath.Join(c.Root, m.Target)
		if err := mountPoint(m.Source, target); err != nil {
			return err
		}
		if err := bind(m.Source, target); err != nil {
			return err
		}
		if m.ReadOnly {
			readOnly = append(readOnly, target)
		}
	}
	// Last, as the mount points above are created through these mounts.
	// Adding the flag keeps those the host's mounts carry, which a user
	// namespace may not clear.
	for _, target := range readOnly {
		if err := unix.MountSetattr(unix.AT_FDCWD, target, 0, &unix.MountAttr{Attr_set: unix.MOUNT_ATTR_RDONLY}); err != nil {
			return fmt.Errorf("container: %s read-only: %w", target, err)
		}
	}
	if c.NetNS == nil {
		return nil
	}
	return c.NetNS.enter()
}

// bind mounts source, with what is mounted below it, at target.
func bind(source, target string) error {
	if err := unix.Mount(source, target, "", unix.MS_BIND|unix.MS_REC, ""); err != nil {
		return fmt.Errorf("container: bind %s at %s: %w", source, target, err)
	}
	return nil
}

// mountPoint creates target unless it exists: a directory or an empty file,
// as source is. It opens no file: a process another goroutine forks meanwhile
// would hold it open for writing too, until it runs its own program, and the
// mount it lies on could not become read-only.
func mountPoint(source, target string) error {
	fi, err := os.Stat(source)
	if err != nil {
		return fmt.Errorf("container: %w", err)
	}
	if _, err := os.Stat(target); err == nil {
		return nil
	}
	dir := target
	if !fi.IsDir() {
		dir = filepath.Dir(target)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // G301: the container's own user passes through it.
		return fmt.Errorf("container: %w", err)
	}
	if fi.IsDir() {
		return nil
	}
	if err := unix.Mknod(target, unix.S_IFREG|0o600, 0); err != nil {
		return fmt.Errorf("container: create %s: %w", target, err)
	}
	return nil
}

// enter moves the calling thread into the namespace.
func (n *NetNS) enter() error {
	if err := unix.Setns(n.fd, unix.CLONE_NEWNET); err != nil {
		return fmt.Errorf("network namespace: %w", err)
	}
	return nil
}

// Close lets go of the namespace, which ends once no process runs in it.
func (n *NetNS) Close() error {
	if err := unix.Close(n.fd); err != nil {
		return fmt.Errorf("proc: network namespace: %w", err)
	}
	return nil
}
