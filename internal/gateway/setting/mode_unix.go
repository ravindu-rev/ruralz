// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package setting

import (
	"fmt"
	"io/fs"
	"os"
	"syscall"
)

// openKeyFile opens path read-only with O_NONBLOCK, so a FIFO or a device
// whose open waits for a peer cannot block the start, and O_NOCTTY, so a
// terminal never becomes the controlling one. The caller refuses anything
// but a regular file before reading; O_NONBLOCK does not change reads of
// a regular file. Symbolic links are followed: the path is an operator
// setting.
func openKeyFile(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOCTTY, 0) //nolint:gosec // G304: the operator-configured key file.
}

// keyMode reports whether the mode of a key file keeps the key from other
// users: it grants nothing to group or others, or, for a file root owns
// and a process of another user reads, at most read to the group. The
// process then reads the key through that group, as the kubelet mounts a
// Secret for a pod that sets fsGroup: files root owns, mode 0440, in the
// pod's own group.
func keyMode(fi fs.FileInfo, euid int) bool {
	m := fi.Mode().Perm()
	if m&0o077 == 0 {
		return true
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && st.Uid == 0 && euid != 0 && m&0o037 == 0
}

// checkOwner refuses a file owned by anyone but euid or root: its owner
// could rewrite the key or widen its mode. Root may rewrite any file
// anyway, so a root-owned key adds no writer.
func checkOwner(fi fs.FileInfo, euid int) error {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || st.Uid == 0 || int64(st.Uid) == int64(euid) {
		return nil
	}
	return fmt.Errorf("owned by uid %d, not by the effective user (uid %d) or root", st.Uid, euid)
}
