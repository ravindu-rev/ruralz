// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package topology

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/testkit/proc"
)

// Command is a ruralz command that an operator runs.
type Command struct {
	// Args are its arguments, such as {"node", "list"}.
	Args []string
	// Host is the host of a Network it runs on; nil is the harness's own,
	// which reaches every network.
	Host *Host
	// Env is added to its environment, which holds HOME, an empty
	// directory, PATH and SSL_CERT_FILE, the CAs the Nodes trust.
	Env []string
	// Dir is its working directory; default Topology.Dir.
	Dir string
	// Answers are what the operator types at the command's prompts, in
	// order. With one, the operator sits at a terminal, the command's
	// standard input and standard error; else its standard input is the
	// null device.
	Answers []Answer
}

// Answer is what an operator types at a prompt.
type Answer struct {
	// Prompt is the end of what the command asks, on standard error.
	Prompt string
	// Type returns the line to type.
	Type func() (string, error)
}

// CommandResult is how a Command ended.
type CommandResult struct {
	// Args are the command's.
	Args []string
	// Code is its exit code.
	Code int
	// Stdout and Stderr are what it printed.
	Stdout, Stderr string
	// Asked is how many of Command.Answers it asked for.
	Asked int
}

// String describes the result for a failure message.
func (r CommandResult) String() string {
	return fmt.Sprintf("ruralz %s: exit %d\nstdout:\n%s\nstderr:\n%s", strings.Join(r.Args, " "), r.Code, r.Stdout, r.Stderr)
}

// Ruralz runs a ruralz command to its end, or until ctx ends, and captures
// its output for the teardown leak scan. A command that prints a secret by
// design writes it to a file instead (--output-file), which the test reads
// and registers with Secret. The error is a command that could not run; how
// one that did ended is the result's.
func (t *Topology) Ruralz(ctx context.Context, c Command) (CommandResult, error) {
	res := CommandResult{Args: c.Args}
	if t.cfg.CLI == "" {
		return res, errNoCLI
	}
	t.mu.Lock()
	t.commands++
	name := fmt.Sprintf("ruralz-%d", t.commands)
	t.mu.Unlock()
	home := filepath.Join(t.root, "home")
	if err := os.MkdirAll(home, 0o700); err != nil {
		return res, fmt.Errorf("topology: %w", err)
	}
	spec := proc.Spec{Name: name, Path: t.cfg.CLI, Args: c.Args, Dir: c.Dir, NetNS: c.Host.netNS()}
	if spec.Dir == "" {
		spec.Dir = t.root
	}
	spec.Env = append([]string{"HOME=" + home, "PATH=" + os.Getenv("PATH"), "SSL_CERT_FILE=" + t.bundle}, t.cfg.Env...)
	spec.Env = append(spec.Env, c.Env...)
	var term *proc.Terminal
	if len(c.Answers) > 0 {
		var err error
		if term, err = proc.NewTerminal(); err != nil {
			return res, fmt.Errorf("topology: %w", err)
		}
		spec.Terminal = term
	}
	p, err := proc.Start(ctx, spec)
	if err != nil {
		return res, fmt.Errorf("topology: %w", err)
	}
	var answerErr error
	if term != nil {
		res.Asked, answerErr = typeAnswers(ctx, p, term, c.Answers)
		if answerErr != nil {
			_ = p.Kill()
		}
	}
	<-p.Done() // it exits, or ctx ends it
	res.Code = p.State().ExitCode()
	stdout, stderr := p.Output()
	res.Stdout, res.Stderr = string(stdout), string(stderr)
	for stream, b := range map[string][]byte{"stdout": stdout, "stderr": stderr} {
		if err := t.captures.add("cli-"+name+"-"+stream, b); err != nil {
			return res, err
		}
	}
	switch {
	case answerErr != nil:
		return res, fmt.Errorf("topology: %v: %w", res, answerErr)
	case ctx.Err() != nil && res.Code < 0:
		return res, fmt.Errorf("topology: %v: %w", res, context.Cause(ctx))
	}
	return res, nil
}

// typeAnswers types each of answers at its prompt and returns how many p asked
// for before it exited.
func typeAnswers(ctx context.Context, p *proc.Process, term *proc.Terminal, answers []Answer) (int, error) {
	seen := 0
	for n, a := range answers {
		for {
			_, stderr := p.Output()
			if i := bytes.Index(stderr[seen:], []byte(a.Prompt)); i >= 0 {
				seen += i + len(a.Prompt)
				break
			}
			select {
			case <-p.Done():
				return n, nil
			case <-ctx.Done():
				return n, context.Cause(ctx)
			case <-time.After(PollInterval):
			}
		}
		line, err := a.Type()
		if err != nil {
			return n, err
		}
		if err := term.Type(line); err != nil {
			return n, fmt.Errorf("topology: %w", err)
		}
	}
	return len(answers), nil
}
