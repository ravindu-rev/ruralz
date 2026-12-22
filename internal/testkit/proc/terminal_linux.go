// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package proc

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"

	"golang.org/x/sys/unix"
)

// Terminal is a pseudo-terminal, as the one of a person who runs a command:
// a process that has it as its Spec.Terminal reads there what the test
// types, and prints there what the person sees. ruralz asks for a TOTP code
// and for a confirmation nowhere else. It shows what a process writes as it
// is, and nothing of what is typed.
type Terminal struct {
	person, process *os.File
}

// NewTerminal opens a pseudo-terminal, which the Process that takes it
// closes when it ends.
func NewTerminal() (*Terminal, error) {
	person, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		return nil, fmt.Errorf("proc: terminal: %w", err)
	}
	process, err := peer(person)
	if err != nil {
		_ = person.Close()
		return nil, fmt.Errorf("proc: terminal: %w", err)
	}
	return &Terminal{person: person, process: process}, nil
}

// peer unlocks and opens the end of the pseudo-terminal that a process gets.
func peer(person *os.File) (*os.File, error) {
	number := 0
	if err := control(person, func(fd int) error {
		err := unix.IoctlSetPointerInt(fd, unix.TIOCSPTLCK, 0)
		if err == nil {
			number, err = unix.IoctlGetInt(fd, unix.TIOCGPTN)
		}
		return err
	}); err != nil {
		return nil, fmt.Errorf("unlock: %w", err)
	}
	f, err := os.OpenFile("/dev/pts/"+strconv.Itoa(number), os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		return nil, err
	}
	if err := control(f, func(fd int) error {
		mode, err := unix.IoctlGetTermios(fd, unix.TCGETS)
		if err != nil {
			return err
		}
		mode.Lflag &^= unix.ECHO
		mode.Oflag &^= unix.OPOST
		return unix.IoctlSetTermios(fd, unix.TCSETS, mode)
	}); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("modes: %w", err)
	}
	return f, nil
}

// control calls f with the descriptor of file, which stays one that a Close
// interrupts reads of.
func control(file *os.File, f func(fd int) error) error {
	conn, err := file.SyscallConn()
	if err != nil {
		return err
	}
	var failed error
	if err := conn.Control(func(fd uintptr) { failed = f(int(fd)) }); err != nil { //nolint:gosec // G115: a file descriptor.
		return err
	}
	return failed
}

// Name returns the path of the process's end, for a console that a process
// opens itself.
func (t *Terminal) Name() string { return t.process.Name() }

// Read reads what is printed at the terminal, and io.EOF once no process
// has it.
func (t *Terminal) Read(b []byte) (int, error) {
	n, err := t.person.Read(b)
	if errors.Is(err, unix.EIO) {
		err = io.EOF
	}
	return n, err
}

// Type types line and the enter key.
func (t *Terminal) Type(line string) error {
	if _, err := io.WriteString(t.person, line+"\n"); err != nil {
		return fmt.Errorf("proc: terminal: %w", err)
	}
	return nil
}

// Close closes the terminal, for a process that still reads there the end
// of its input.
func (t *Terminal) Close() error {
	_ = t.process.Close() // closed already once a Process has it
	if err := t.person.Close(); err != nil {
		return fmt.Errorf("proc: terminal: %w", err)
	}
	return nil
}
