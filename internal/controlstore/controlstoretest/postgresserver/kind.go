// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

// Package postgresserver starts the PostgreSQL servers of the Control Store's
// integration tests (docs/engineering/03-testing-and-quality-strategy.md
// "Integration tests"): one of the programs that this machine has, which a
// test can stop, crash, start again and fail over to a standby, and containers
// of the oldest and of the newest major version that the postgres driver
// supports.
package postgresserver

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/ravindu-rev/ruralz/internal/statestore/statestoretest/redisserver"
)

// EnvBin names the directory with the programs of the process kind, which are
// initdb, pg_ctl and postgres. Without it they are looked up in PATH. The
// container kinds run with the container flavor of redisserver.EnvStateStore,
// as every container of the integration tests does.
const EnvBin = "RURALZ_TEST_POSTGRES_BIN"

// The images of the container kinds
// (docs/engineering/01-tech-stack-and-libraries.md "CI tooling"), each pinned
// by the digest of its multi-arch index, its version tag kept beside it. Never
// a module default. A bump changes the tag and the digest together.
const (
	// ImageOldest is the oldest major version that the driver supports.
	ImageOldest = "postgres:15.20@sha256:5d4ebd8c2a83b1322d09de54bbc5cf9aa452dad0437209204f6410603599b538"
	// ImageNewest is the newest one.
	ImageNewest = "postgres:19.0@sha256:a3b48114862b375a73475637947e96ac529f8833eb805f85e9b3c7257e5f03e8"
)

// Kind is a PostgreSQL that the suites run against.
type Kind string

// Kinds of server.
const (
	// Process is a server of this machine's programs, whatever their version.
	Process Kind = "process"
	// Oldest is ImageOldest, and Newest is ImageNewest, through
	// testcontainers-go modules/postgres.
	Oldest Kind = "postgres-15"
	Newest Kind = "postgres-19"
)

// Kinds returns every kind, the process first.
func Kinds() []Kind { return []Kind{Process, Oldest, Newest} }

// Image returns the image that k runs; "" for the process kind.
func (k Kind) Image() string {
	switch k {
	case Oldest:
		return ImageOldest
	case Newest:
		return ImageNewest
	default:
		return ""
	}
}

// host is what the gates read from the machine.
type host struct {
	getenv   func(string) string
	lookPath func(string) (string, error)
	// root says that the tests run as root, as whom PostgreSQL never runs.
	root bool
}

// realHost returns this machine.
func realHost() host {
	return host{getenv: os.Getenv, lookPath: exec.LookPath, root: os.Geteuid() == 0}
}

// programs are the paths of the programs of the process kind.
type programs struct{ initdb, pgctl, postgres string }

// programs returns the programs of the process kind, or missing, why it cannot
// run here. An EnvBin that leads to none is an error.
func (h host) programs() (p programs, missing string, err error) {
	dir := h.getenv(EnvBin)
	for _, want := range []struct {
		name string
		path *string
	}{{"initdb", &p.initdb}, {"pg_ctl", &p.pgctl}, {"postgres", &p.postgres}} {
		name := want.name
		if dir != "" {
			name = filepath.Join(dir, name)
		}
		found, err := h.lookPath(name)
		switch {
		case err == nil:
			*want.path = found
		case dir != "":
			return programs{}, "", fmt.Errorf("%s=%q: %w", EnvBin, dir, err)
		default:
			return programs{}, fmt.Sprintf("no %s in PATH, and %s is unset", name, EnvBin), nil
		}
	}
	switch {
	case !h.root:
		return p, "", nil
	case dir != "":
		return programs{}, "", fmt.Errorf("%s is set, and PostgreSQL does not run as root", EnvBin)
	default:
		return programs{}, "PostgreSQL does not run as root", nil
	}
}

// gate returns why kind k does not run here: an error when the environment asks
// for it, else the reason to skip it. The process kind runs wherever its
// programs are, and a container kind only when it is asked for.
func (h host) gate(k Kind) (p programs, skip string, err error) {
	switch k {
	case Process:
		return h.programs()
	case Oldest, Newest:
		f, err := redisserver.ParseFlavor(h.getenv(redisserver.EnvStateStore))
		if err != nil || f&redisserver.FlavorContainer != 0 {
			return programs{}, "", err
		}
		return programs{}, fmt.Sprintf("the containers run only with %s=container or %s=process,container",
			redisserver.EnvStateStore, redisserver.EnvStateStore), nil
	default:
		return programs{}, "", fmt.Errorf("unknown kind %q", string(k))
	}
}
