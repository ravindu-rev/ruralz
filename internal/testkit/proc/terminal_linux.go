// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package proc

import (
	"fmt"
	"io"
	"os"
	"strconv"

	"golang.org/x/sys/unix"
)

// Terminal is a pseudo-terminal: a process that has it as its Spec.Stdin
// reads what the test types, as from a person, which is the only standard
// input ruralz asks for a TOTP code on. It does not echo.
type Terminal struct {
	keyboard, process *os.File
}

// NewTerminal opens a pseudo-terminal, which the caller closes.
func NewTerminal() (*Terminal, error) {
	keyboard, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		return nil, fmt.Errorf("proc: terminal: %w", err)
	}
	process, err := peer(keyboard)
	if err != nil {
		_ = keyboard.Close()
		return nil, fmt.Errorf("proc: terminal: %w", err)
	}
	return &Terminal{keyboard: keyboard, process: process}, nil
}

// peer unlocks and opens the end of the pseudo-terminal that a process gets,
// without echo, so nothing it types back fills the other end.
func peer(keyboard *os.File) (*os.File, error) {
	fd := int(keyboard.Fd()) //nolint:gosec // G115: a file descriptor.
	if err := unix.IoctlSetPointerInt(fd, unix.TIOCSPTLCK, 0); err != nil {
		return nil, fmt.Errorf("unlock: %w", err)
	}
	n, err := unix.IoctlGetInt(fd, unix.TIOCGPTN)
	if err != nil {
		return nil, fmt.Errorf("number: %w", err)
	}
	f, err := os.OpenFile("/dev/pts/"+strconv.Itoa(n), os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		return nil, err
	}
	pfd := int(f.Fd()) //nolint:gosec // G115: a file descriptor.
	mode, err := unix.IoctlGetTermios(pfd, unix.TCGETS)
	if err == nil {
		mode.Lflag &^= unix.ECHO
		err = unix.IoctlSetTermios(pfd, unix.TCSETS, mode)
	}
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("echo off: %w", err)
	}
	return f, nil
}

// File is the process's end, its Spec.Stdin.
func (t *Terminal) File() *os.File { return t.process }

// Type types line and the enter key.
func (t *Terminal) Type(line string) error {
	if _, err := io.WriteString(t.keyboard, line+"\n"); err != nil {
		return fmt.Errorf("proc: terminal: %w", err)
	}
	return nil
}

// Close closes both ends; a process that still reads sees the end of its
// input.
func (t *Terminal) Close() error {
	perr, kerr := t.process.Close(), t.keyboard.Close()
	if perr != nil {
		return fmt.Errorf("proc: terminal: %w", perr)
	}
	if kerr != nil {
		return fmt.Errorf("proc: terminal: %w", kerr)
	}
	return nil
}
