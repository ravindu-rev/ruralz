// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package proc

import (
	"errors"
	"fmt"
	"path/filepath"
)

// Container gives a Process the view of the system a container runtime
// gives a container's: a root directory of its own, holding what the image
// holds and the mounts it names, the network namespace of its pod, and a
// user. The process ID and user namespaces stay the caller's. It needs Linux,
// and root (or CAP_SYS_ADMIN, CAP_SYS_CHROOT) or a RunInNetNS child with
// NetNSOptions.User.
type Container struct {
	// Root is the absolute path of the directory the process sees as "/",
	// which it cannot write. Start creates the mount points that are
	// missing in it.
	Root string
	// Mounts are bound into Root in order, so a mount can lie inside an
	// earlier one, whose source then gets the mount point it lacks. They
	// end with the process, and no other process sees them.
	Mounts []Mount
	// NetNS is the network namespace the process runs in; nil is the
	// caller's.
	NetNS *NetNS
	// UID and GID are the user and group the process runs as, with no
	// other group. Both zero keep the caller's, which is all the user
	// namespace of NetNSOptions.User admits, as it maps one user.
	UID, GID uint32
}

// Mount binds the directory or file Source, with what is mounted below it,
// at the absolute path Target inside a container.
type Mount struct {
	Source, Target string
	// ReadOnly refuses writes through the mount, whatever the modes of the
	// files allow.
	ReadOnly bool
}

// NetNS is a network namespace with an address of its own, as a pod or a
// host has one; NewNetNS creates it on Linux.
type NetNS struct {
	// fd is a descriptor of the namespace, which keeps it.
	fd int
}

// Do runs f in the namespace, on an OS thread of its own that ends with it,
// and returns f's error. A socket that f opens belongs to the namespace for
// as long as it lives, so a test dials or listens there as a process on
// that host would, and /proc/sys/net holds the namespace's settings. f does
// its work on the goroutine it is called on: another one runs elsewhere.
func (n *NetNS) Do(f func() error) error {
	done := make(chan error, 1)
	onSpareThread(func() {
		err := n.enter()
		if err == nil {
			err = f()
		}
		done <- err
	})
	if err := <-done; err != nil {
		return fmt.Errorf("proc: in the network namespace: %w", err)
	}
	return nil
}

// check refuses a container Start cannot set up as it is described.
func (c *Container) check() error {
	if !filepath.IsAbs(c.Root) || filepath.Clean(c.Root) == "/" {
		return fmt.Errorf("container root %q: want an absolute path other than /", c.Root)
	}
	if (c.UID == 0) != (c.GID == 0) {
		return errors.New("container user: want both UID and GID, or neither")
	}
	for _, m := range c.Mounts {
		if !filepath.IsAbs(m.Target) || filepath.Clean(m.Target) != m.Target || m.Target == "/" {
			return fmt.Errorf("container mount %q: want an absolute, clean path other than /", m.Target)
		}
	}
	return nil
}
