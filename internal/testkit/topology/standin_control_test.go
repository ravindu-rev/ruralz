// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package topology

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/ravindu-rev/ruralz/internal/adminapi"
	"github.com/ravindu-rev/ruralz/internal/adminauth"
	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/tlsconf"
)

// The stand-ins of ruralz and ruralz-control: this test binary, re-executed
// with arguments as a fake ruralz, whose control serve launches a fake
// ruralz-control as the real one does, in a process group of its own, with the
// signals forwarded and the exit code passed on.

// standinControl is the standinEnv value of the fake ruralz-control.
const standinControl = "control"

// standinCredential is the bootstrap credential the fake ruralz-control
// writes.
const standinCredential = "rzboot1.standin-credential" //nolint:gosec // G101: a made-up credential.

// runCLIStandIn is the fake ruralz.
func runCLIStandIn(args []string) int {
	switch args[0] {
	case "control":
		return standinServe()
	case "env":
		for _, name := range args[1:] {
			_, _ = fmt.Fprintf(os.Stdout, "%s=%s\n", name, os.Getenv(name))
		}
		dir, _ := os.Getwd()
		_, _ = fmt.Fprintf(os.Stdout, "dir=%s\n", dir)
		return 0
	case "dial":
		c, err := (&net.Dialer{}).DialContext(context.Background(), "tcp", args[1])
		if err != nil {
			_, _ = fmt.Fprintln(os.Stderr, err)
			return 1
		}
		_, _ = fmt.Fprintf(os.Stdout, "from %s\n", c.LocalAddr())
		_ = c.Close()
		return 0
	case "ask":
		in := bufio.NewScanner(os.Stdin)
		for _, prompt := range args[1:] {
			_, _ = fmt.Fprint(os.Stderr, prompt)
			if !in.Scan() {
				_, _ = fmt.Fprintln(os.Stderr, "no terminal")
				return 2
			}
			_, _ = fmt.Fprintf(os.Stdout, "typed %s\n", in.Text())
		}
		return 0
	case "hang":
		// A pending timer keeps the runtime from ending a program in
		// which nothing else can happen, as it does without cgo.
		time.Sleep(math.MaxInt64)
	}
	return 3
}

// standinServe is the fake ruralz control serve.
func standinServe() int {
	exe, err := os.Executable()
	if err != nil {
		return 2
	}
	cmd := exec.CommandContext(context.Background(), exe) //nolint:gosec // G204: this test binary.
	cmd.Env = append(os.Environ(), standinEnv+"="+standinControl)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	cmd.SysProcAttr = standinGroup()
	sigs := make(chan os.Signal, 4)
	signal.Notify(sigs, syscall.SIGTERM, syscall.SIGHUP)
	if err := cmd.Start(); err != nil {
		return 2
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	for {
		select {
		case s := <-sigs:
			_ = cmd.Process.Signal(s)
		case err := <-done:
			var ee *exec.ExitError
			switch {
			case err == nil:
				return 0
			case errors.As(err, &ee) && ee.ExitCode() >= 0:
				return ee.ExitCode()
			}
			return 1
		}
	}
}

// runControlStandIn is the fake ruralz-control: it follows the clock, serves
// its admin port on every interface, writes a bootstrap credential on a
// first serve, and takes two seconds of its clock to stop.
func runControlStandIn() int {
	var mu sync.Mutex
	logf := func(format string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		_, _ = fmt.Fprintf(os.Stdout, "control: "+format+"\n", args...)
	}
	clk := clock.Real()
	if os.Getenv(standinClockEnv) == "1" {
		c, err := clock.OpenCommanded(clock.CommandFD)
		if err != nil {
			logf("%v", err)
			return 2
		}
		clk = c
	}
	config, err := os.ReadFile(os.Getenv(envConfig)) //nolint:gosec // G703: the file the harness names.
	if err != nil {
		logf("%v", err)
		return 2
	}
	logf("config %q advertise %q GOMAXPROCS %q loopback %q", config, os.Getenv(envAdvertise), os.Getenv("GOMAXPROCS"), os.Getenv(envBindLoopback))
	if os.Getenv(envAdvertise) != "" {
		if err := os.WriteFile(filepath.Join(os.Getenv(envDataDir), bootstrapFile), []byte(standinCredential+"\n"), 0o600); err != nil { //nolint:gosec // G703: the data directory the harness names.
			logf("%v", err)
			return 2
		}
	}
	settings, err := adminauth.LoadSettings(os.Getenv)
	if err != nil {
		logf("%v", err)
		return 2
	}
	auth, err := adminauth.New(settings, adminauth.Options{})
	if err != nil {
		logf("%v", err)
		return 2
	}
	tlsConfig, err := tlsconf.Admin(settings.TLSDir)
	if err != nil {
		logf("%v", err)
		return 2
	}
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", ":"+strconv.Itoa(PortControlAdmin))
	if err != nil {
		logf("%v", err)
		return 2
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Standin-Now", clk.Now().UTC().Format(clock.CommandTimeLayout))
		writeJSON(w, http.StatusOK, adminapi.Readyz{Status: "ready"})
	})
	srv := &http.Server{Handler: auth.Middleware(mux), ReadHeaderTimeout: 10 * time.Second, TLSConfig: tlsConfig}
	go func() { _ = srv.ServeTLS(ln, "", "") }()
	sigs := make(chan os.Signal, 4)
	signal.Notify(sigs, syscall.SIGTERM, syscall.SIGHUP)
	stopped := make(chan struct{})
	for {
		select {
		case s := <-sigs:
			if s == syscall.SIGHUP {
				logf("reload")
				continue
			}
			logf("stopping at %s", clk.Now().UTC().Format(clock.CommandTimeLayout))
			clk.AfterFunc(2*time.Second, func() { close(stopped) })
		case <-stopped:
			logf("exit")
			return 0
		}
	}
}
