// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"os"
	"os/signal"
	"syscall"
)

// signals registers the process signals: SIGTERM and SIGINT stop the
// replica, a second one skipping the leadership transfer wait, and SIGHUP
// reloads the process configuration. The real process also ignores
// SIGPIPE, so a write to a closed stdout fails instead of ending it. stop
// unregisters.
func (o Options) signals() (<-chan os.Signal, func()) {
	notify, stopNotify := o.Notify, o.StopNotify
	if notify == nil {
		notify = signal.Notify
		signal.Ignore(syscall.SIGPIPE)
	}
	if stopNotify == nil {
		stopNotify = signal.Stop
	}
	// Three signals matter at once: the stop, the second stop and a
	// reload; os/signal drops what the channel cannot take.
	ch := make(chan os.Signal, 4)
	notify(ch, syscall.SIGTERM, os.Interrupt, syscall.SIGHUP)
	return ch, func() { stopNotify(ch) }
}

// isStop reports whether s stops the replica.
func isStop(s os.Signal) bool { return s == syscall.SIGTERM || s == os.Interrupt }
