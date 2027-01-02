// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

// Package messaging is the integration suite of whole Nodes and messages
// (docs/engineering/03-testing-and-quality-strategy.md "Message brokers"): the
// controllable-clock ruralzd build turns requests into messages of Kafka, NATS
// and Mosquitto in containers, turns the messages of these brokers and those of
// devices into requests, and signs in to the brokers with a password over TLS. A
// proxy of the test stands before each broker and cuts its connections, holds
// back what it answers or passes nothing on. The suites kafka, nats and mqtt run
// the clients of each broker alone and cover what a broker can say.
package messaging

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/cel"
	"github.com/ravindu-rev/ruralz/internal/config/loader"
	"github.com/ravindu-rev/ruralz/internal/config/pipeline"
	"github.com/ravindu-rev/ruralz/internal/config/subst"
	"github.com/ravindu-rev/ruralz/internal/filter/builtin/checks"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/testkit/binaries"
)

// buildTimeout bounds the build of the ruralzd under test.
const buildTimeout = 10 * time.Minute

// program is the ruralzd under test and what names the Revision of a Bundle for
// it.
type program struct {
	binaries.Set
	digest func(rendered []byte) (string, error)
}

var (
	// binDir is where the ruralzd under test is built.
	binDir string
	// built builds it once, for the first test that runs.
	built = sync.OnceValues(build)
)

// TestMain owns binDir.
func TestMain(m *testing.M) { os.Exit(run(m)) }

func run(m *testing.M) int {
	dir, err := os.MkdirTemp("", "ruralz-messaging-bin-")
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "messaging: %v\n", err)
		return 2
	}
	defer func() { _ = os.RemoveAll(dir) }()
	binDir = dir
	return m.Run()
}

// build builds the controllable-clock ruralzd of this commit, which serves the
// whole milestone in progress, or takes the one that binaries.EnvBinDir names.
func build() (program, error) {
	root, err := binaries.RepoRoot(".")
	if err != nil {
		return program{}, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), buildTimeout)
	defer cancel()
	set, err := binaries.Build(ctx, root, binDir, binaries.BuildOptions{TestClock: true, Preview: true, Commands: []string{binaries.Ruralzd}})
	if err != nil {
		return program{}, err
	}
	digest, err := revisionDigest(set)
	return program{set, digest}, err
}

// ruralzd returns the ruralzd under test and skips t against one on real time,
// since no test waits for the timeouts of a Node.
func ruralzd(t *testing.T) program {
	t.Helper()
	p, err := built()
	if err != nil {
		t.Fatalf("build ruralzd: %v", err)
	}
	if !p.TestClock {
		t.Skipf("%s names a ruralzd without the controllable clock", binaries.EnvBinDir)
	}
	return p
}

// epoch is the clock of the digest, which no time enters.
func epoch() time.Time { return time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC) }

// revisionDigest returns what computes the Revision digest of a Bundle as a Node
// of set does.
func revisionDigest(set binaries.Set) (func([]byte) (string, error), error) {
	celc, err := cel.New()
	if err != nil {
		return nil, err
	}
	serving := milestone.Released()
	if set.Preview {
		serving = milestone.Preview()
	}
	p, err := pipeline.New(pipeline.Options{
		Checks: checks.Table(), ConfigSchemas: checks.ConfigSchemas(), Engines: checks.Engines(), Pinned: checks.Pinned(),
		GRPCMethods: checks.GRPCMethods(), CEL: celc, Serving: &serving, Now: epoch,
	})
	if err != nil {
		return nil, err
	}
	return func(rendered []byte) (string, error) {
		res, err := p.Run(context.Background(), pipeline.Request{
			Source:    loader.Source{FS: fstest.MapFS{"ruralz.yaml": &fstest.MapFile{Data: rendered}}, Path: "ruralz.yaml"},
			Variables: subst.Map{},
		})
		if err != nil {
			return "", err
		}
		if res.Validated == nil {
			var b strings.Builder
			for _, d := range res.Diagnostics {
				_, _ = fmt.Fprintf(&b, "\n%s %s: %s", d.Code, d.Path, d.Message)
			}
			return "", fmt.Errorf("the Bundle renders no Revision:%s", b.String())
		}
		return res.Validated.Revision.Digest.String(), nil
	}, nil
}
