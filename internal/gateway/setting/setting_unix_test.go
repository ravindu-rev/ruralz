// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package setting

import (
	"io/fs"
	"strings"
	"syscall"
	"testing"
)

// statInfo is a FileInfo whose Sys and Mode return chosen values.
type statInfo struct {
	fs.FileInfo
	sys  any
	mode fs.FileMode
}

func (s statInfo) Sys() any          { return s.sys }
func (s statInfo) Mode() fs.FileMode { return s.mode }

// TestCheckOwner covers the owner rule of the MAC key file: the
// effective user or root may own it; any other owner could rewrite it.
func TestCheckOwner(t *testing.T) {
	const euid = 1000
	cases := []struct {
		name string
		sys  any
		msg  string // "" when accepted
	}{
		{name: "effective user", sys: &syscall.Stat_t{Uid: euid}},
		{name: "root", sys: &syscall.Stat_t{Uid: 0}},
		{name: "another user", sys: &syscall.Stat_t{Uid: euid + 1}, msg: "owned by uid 1001, not by the effective user (uid 1000) or root"},
		{name: "nobody", sys: &syscall.Stat_t{Uid: 65534}, msg: "uid 65534"},
		{name: "no stat", sys: nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := checkOwner(statInfo{sys: tc.sys}, euid)
			if tc.msg == "" {
				if err != nil {
					t.Fatalf("checkOwner = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.msg) {
				t.Fatalf("checkOwner = %v, want %q", err, tc.msg)
			}
		})
	}
	// The effective user as root: only root-owned files and its own.
	if err := checkOwner(statInfo{sys: &syscall.Stat_t{Uid: 7}}, 0); err == nil {
		t.Error("checkOwner accepted uid 7 for euid 0")
	}
}

// TestKeyMode covers the mode rule of the MAC key file: owner-only, but a
// file root owns may let its group read it when the process runs as
// another user, as the kubelet mounts a Secret under a pod's fsGroup.
func TestKeyMode(t *testing.T) {
	const euid = 65532
	root, own := &syscall.Stat_t{Uid: 0}, &syscall.Stat_t{Uid: euid}
	cases := []struct {
		name string
		mode fs.FileMode
		sys  any
		euid int
		want bool
	}{
		{name: "owner-only", mode: 0o600, sys: own, euid: euid, want: true},
		{name: "owner-only, read-only", mode: 0o400, sys: root, euid: euid, want: true},
		{name: "a Secret mounted under fsGroup", mode: 0o440, sys: root, euid: euid, want: true},
		{name: "root's file its group may read", mode: 0o640, sys: root, euid: euid, want: true},
		{name: "root's file its group may write", mode: 0o660, sys: root, euid: euid},
		{name: "root's file its group may execute", mode: 0o450, sys: root, euid: euid},
		{name: "root's file others may read", mode: 0o444, sys: root, euid: euid},
		{name: "root's file others may execute", mode: 0o441, sys: root, euid: euid},
		{name: "the process's own file its group may read", mode: 0o440, sys: own, euid: euid},
		{name: "root reading its own file its group may read", mode: 0o440, sys: root, euid: 0},
		{name: "no stat", mode: 0o440, sys: nil, euid: euid},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := keyMode(statInfo{sys: tc.sys, mode: tc.mode}, tc.euid); got != tc.want {
				t.Errorf("keyMode(%v, uid %d) = %v, want %v", tc.mode, tc.euid, got, tc.want)
			}
		})
	}
}
