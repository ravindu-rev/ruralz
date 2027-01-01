// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package launch

import (
	"bytes"
	"context"
	"slices"
	"time"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
)

// usageArgument is an argument for a ruralzd, which takes none. Every release
// refuses any, whatever else it is given, with its usage text, where a line
// starts with each process setting that it reads. So no Node starts with it.
const usageArgument = "--help"

// usageLeave bounds how long the answer waits for a process that the ruralzd
// left behind and that holds its output.
const usageLeave = time.Second

// knows asks the ruralzd whether it reads the process setting, a variable that
// one of another release ignores without a word. It has the CLI's environ without
// RURALZ_CONFIG, without which no ruralzd starts a Node either, should a script
// in its place drop the argument. It has UsageBound to answer, and a stop request
// ends it at once.
func (s *Supervisor) knows(ctx context.Context, environ []string, setting string) (bool, error) {
	usage := &usageLines{setting: setting}
	asked, err := start(ctx, program{
		binary: s.bin, args: []string{usageArgument}, logs: usage, leave: usageLeave,
		environ: slices.DeleteFunc(slices.Clone(environ), func(kv string) bool { return name(kv) == envConfig }),
	}, s.clock)
	if err != nil {
		return false, err
	}
	ended := s.wait(ctx, s.clock.NewTimer(UsageBound), asked)
	if ended != EventChild {
		asked.Kill()
		<-asked.Done()
	}
	// A panic of what read the answer goes on here.
	asked.Exited()
	switch ended {
	case EventStop:
		return false, s.Interruption(ctx)
	case EventTimer:
		return false, command.NoResultf("%s %s is still running after %s", s.bin, usageArgument, command.FormatDuration(UsageBound))
	case EventChild:
	}
	return usage.found, nil
}

// usageLines looks through a usage text for a line that starts with setting. It
// keeps nothing else of what the process writes, however much that is.
type usageLines struct {
	setting string
	found   bool
}

// Write takes one line, as a logWriter writes it.
func (u *usageLines) Write(line []byte) (int, error) {
	first, _, _ := bytes.Cut(bytes.TrimSpace(line), []byte(" "))
	u.found = u.found || string(first) == u.setting
	return len(line), nil
}
