// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package redisserver

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/statestore"
)

// The environment of the State Store flavors
// (docs/engineering/03-testing-and-quality-strategy.md "Integration
// tests").
const (
	// EnvStateStore selects the flavors the State Store suites run
	// against: "process", "container", or both as "process,container".
	EnvStateStore = "RURALZ_TEST_STATESTORE"
	// EnvRedisServer names the redis-server binary of the process flavor;
	// without it, redis-server is looked up in PATH.
	EnvRedisServer = "RURALZ_TEST_REDIS_SERVER"
)

// Flavor is a set of the ways State Store servers run: FlavorProcess,
// FlavorContainer, both (FlavorProcess|FlavorContainer) or none. A kind
// runs in exactly one.
type Flavor uint8

// Flavors, each a bit of a set.
const (
	// FlavorNone is the empty set, an unset EnvStateStore: the suites
	// skip.
	FlavorNone Flavor = 0
	// FlavorProcess runs local redis-server processes.
	FlavorProcess Flavor = 1
	// FlavorContainer runs the images of images.go through
	// testcontainers-go, on the linux/amd64 container leg.
	FlavorContainer Flavor = 2
)

// flavors returns the single flavors in the order a set lists them.
func flavors() []Flavor { return []Flavor{FlavorProcess, FlavorContainer} }

// name returns the EnvStateStore name of the single flavor f.
func (f Flavor) name() string {
	switch f {
	case FlavorProcess:
		return "process"
	case FlavorContainer:
		return "container"
	default:
		return ""
	}
}

// String returns the EnvStateStore value of f: the names of its flavors,
// process first, joined by commas ("" for FlavorNone).
func (f Flavor) String() string {
	var names []string
	for _, one := range flavors() {
		if f&one != 0 {
			names = append(names, one.name())
		}
	}
	return strings.Join(names, ",")
}

// ParseFlavor parses an EnvStateStore value: "process", "container", or
// both joined by a comma in either order, each once; "" is FlavorNone.
func ParseFlavor(s string) (Flavor, error) {
	if s == "" {
		return FlavorNone, nil
	}
	var f Flavor
	for name := range strings.SplitSeq(s, ",") {
		i := slices.IndexFunc(flavors(), func(one Flavor) bool { return one.name() == name })
		if i < 0 || f&flavors()[i] != 0 {
			return FlavorNone, fmt.Errorf("redisserver: %s=%q, want process, container or process,container", EnvStateStore, s)
		}
		f |= flavors()[i]
	}
	return f, nil
}

// Kinds returns the kinds of f's flavors: the process kinds, then the
// container kinds, standalone first within each.
func (f Flavor) Kinds() []Kind {
	var out []Kind
	if f&FlavorProcess != 0 {
		out = append(out, Process, ProcessCluster, ProcessSentinel)
	}
	if f&FlavorContainer != 0 {
		out = append(out, Redis8, Valkey9, Valkey9Search, Dragonfly, Redis8Cluster, Valkey9Cluster, Valkey9SearchCluster,
			Redis8Sentinel, Valkey9Sentinel, Valkey9SearchSentinel)
	}
	return out
}

// Kind is a State Store deployment the suites run against.
type Kind string

// Kinds of deployment: the rows of the Integration tests dependency
// table.
const (
	// Process is a standalone local redis-server.
	Process Kind = "redis-server"
	// ProcessCluster is a three-primary cluster of local redis-server
	// processes.
	ProcessCluster Kind = "redis-server-cluster"
	// ProcessSentinel is a local redis-server primary, its replica and a
	// redis-server --sentinel monitoring them as master set MasterSet.
	ProcessSentinel Kind = "redis-server-sentinel"
	// Redis8 is ImageRedis8 through testcontainers-go modules/redis.
	Redis8 Kind = "redis-8"
	// Valkey9 is ImageValkey9 through modules/valkey.
	Valkey9 Kind = "valkey-9"
	// Valkey9Search is ImageValkeySearch, Valkey with the valkey-search
	// module, as a generic container.
	Valkey9Search Kind = "valkey-9-search"
	// Dragonfly is ImageDragonfly as a generic container.
	Dragonfly Kind = "dragonfly"
	// Redis8Cluster is a three-primary cluster of ImageRedis8 generic
	// containers.
	Redis8Cluster Kind = "redis-8-cluster"
	// Valkey9Cluster is a three-primary cluster of ImageValkey9 generic
	// containers.
	Valkey9Cluster Kind = "valkey-9-cluster"
	// Valkey9SearchCluster is a three-primary cluster of ImageValkeySearch
	// generic containers, whose modules do not know of one another.
	Valkey9SearchCluster Kind = "valkey-9-search-cluster"
	// Redis8Sentinel is a primary, its replica and a sentinel monitoring
	// them as master set MasterSet, ImageRedis8 generic containers.
	Redis8Sentinel Kind = "redis-8-sentinel"
	// Valkey9Sentinel is a primary, its replica and a sentinel monitoring
	// them as master set MasterSet, ImageValkey9 generic containers.
	Valkey9Sentinel Kind = "valkey-9-sentinel"
	// Valkey9SearchSentinel is a primary, its replica and a sentinel
	// monitoring them as master set MasterSet, ImageValkeySearch generic
	// containers.
	Valkey9SearchSentinel Kind = "valkey-9-search-sentinel"
)

// MasterSet is the master set the sentinel kinds monitor: their URLs'
// master_set.
const MasterSet = "ruralz"

// Flavor returns the flavor k runs in.
func (k Kind) Flavor() Flavor {
	switch k {
	case Process, ProcessCluster, ProcessSentinel:
		return FlavorProcess
	case Redis8, Valkey9, Valkey9Search, Dragonfly, Redis8Cluster, Valkey9Cluster, Valkey9SearchCluster,
		Redis8Sentinel, Valkey9Sentinel, Valkey9SearchSentinel:
		return FlavorContainer
	default:
		return FlavorNone
	}
}

// Topology returns the shape of k, as stateStore.topology names it.
func (k Kind) Topology() statestore.Topology {
	switch k {
	case ProcessCluster, Redis8Cluster, Valkey9Cluster, Valkey9SearchCluster:
		return statestore.TopologyCluster
	case ProcessSentinel, Redis8Sentinel, Valkey9Sentinel, Valkey9SearchSentinel:
		return statestore.TopologySentinel
	default:
		return statestore.TopologyStandalone
	}
}

// server returns the server binary of a generic container of k:
// valkey-server for the Valkey images, else redis-server.
func (k Kind) server() string {
	switch k.Image() {
	case ImageValkey9, ImageValkeySearch:
		return "valkey-server"
	default:
		return "redis-server"
	}
}

// Image returns the image k runs; "" for the process flavor.
func (k Kind) Image() string {
	switch k {
	case Redis8, Redis8Cluster, Redis8Sentinel:
		return ImageRedis8
	case Valkey9, Valkey9Cluster, Valkey9Sentinel:
		return ImageValkey9
	case Valkey9Search, Valkey9SearchCluster, Valkey9SearchSentinel:
		return ImageValkeySearch
	case Dragonfly:
		return ImageDragonfly
	default:
		return ""
	}
}

// Kinds returns the kinds of the flavors EnvStateStore selects. It skips
// tb when the variable is unset and fails it when the value is invalid.
func Kinds(tb testing.TB) []Kind {
	tb.Helper()
	f, err := ParseFlavor(os.Getenv(EnvStateStore))
	if err != nil {
		tb.Fatal(err)
	}
	if f == FlavorNone {
		tb.Skipf("redisserver: %s is unset; set it to process (a local redis-server), container (Docker) or process,container to run the State Store suites", EnvStateStore)
	}
	return f.Kinds()
}

// NeedContainers is for a suite whose servers are images of its own. It skips
// tb when EnvStateStore leaves the container flavor out, and fails it when the
// value is invalid.
func NeedContainers(tb testing.TB) {
	tb.Helper()
	f, err := ParseFlavor(os.Getenv(EnvStateStore))
	if err != nil {
		tb.Fatal(err)
	}
	if f&FlavorContainer == 0 {
		tb.Skipf("%s does not select the container flavor; set it to container (Docker) to run this suite", EnvStateStore)
	}
}

// host is what the gates read from the machine.
type host struct {
	getenv   func(string) string
	lookPath func(string) (string, error)
	goos     string
	// docker returns nil when a Docker daemon answers.
	docker func(context.Context) error
}

func realHost() host {
	return host{getenv: os.Getenv, lookPath: exec.LookPath, goos: runtime.GOOS, docker: dockerHealth}
}

// redisServer returns the redis-server of the process flavor, or missing,
// why there is none. An EnvRedisServer naming no executable is an error.
func (h host) redisServer() (path, missing string, err error) {
	if p := h.getenv(EnvRedisServer); p != "" {
		found, err := h.lookPath(p)
		if err != nil {
			return "", "", fmt.Errorf("redisserver: %s=%q: %w", EnvRedisServer, p, err)
		}
		return found, "", nil
	}
	if found, err := h.lookPath("redis-server"); err == nil {
		return found, "", nil
	}
	return "", fmt.Sprintf("no redis-server in PATH and %s is unset", EnvRedisServer), nil
}

// containerMissing returns why container kind k cannot run on this host,
// or "": a cluster or a sentinel kind needs a Linux host, and every kind a
// Docker daemon.
func (h host) containerMissing(ctx context.Context, k Kind) string {
	switch {
	case k.Topology() == statestore.TopologyCluster && h.goos != "linux":
		return "cluster members announce container IPs, which only a Linux host reaches"
	case k.Topology() == statestore.TopologySentinel && h.goos != "linux":
		return "a sentinel names its servers by container IP, which only a Linux host reaches"
	}
	if err := h.docker(ctx); err != nil {
		return fmt.Sprintf("Docker is unavailable: %v", err)
	}
	return ""
}

// gate returns the redis-server of process kind k (path), or why k
// cannot run here: an error when EnvStateStore selects k's flavor or is
// invalid, else a skip with the reason. A process kind runs wherever a
// redis-server is found, selected or not; a container kind runs only
// when selected.
func (h host) gate(ctx context.Context, k Kind) (path, skip string, err error) {
	selected, err := ParseFlavor(h.getenv(EnvStateStore))
	if err != nil {
		return "", "", err
	}
	var why string
	switch k.Flavor() {
	case FlavorProcess:
		if path, why, err = h.redisServer(); err != nil || why == "" {
			return path, "", err
		}
	case FlavorContainer:
		if selected&FlavorContainer == 0 {
			return "", fmt.Sprintf("the container flavor runs only with %s=container or %s=process,container", EnvStateStore, EnvStateStore), nil
		}
		if why = h.containerMissing(ctx, k); why == "" {
			return "", "", nil
		}
	default:
		return "", "", fmt.Errorf("redisserver: unknown kind %q", string(k))
	}
	if selected&k.Flavor() != 0 {
		return "", "", fmt.Errorf("redisserver: %s=%s selects %s, which cannot run here: %s", EnvStateStore, selected, k, why)
	}
	return "", why, nil
}
