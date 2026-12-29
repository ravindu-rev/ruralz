// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package redisserver launches the State Store servers of the State Store
// suites and the process harness
// (docs/engineering/03-testing-and-quality-strategy.md "Integration
// tests"), in two flavors that EnvStateStore (RURALZ_TEST_STATESTORE)
// selects, one ("process" or "container") or both ("process,container"):
//
//   - process: local redis-server processes, the binary EnvRedisServer
//     (RURALZ_TEST_REDIS_SERVER) names or the one in PATH. Kind Process is
//     a standalone server, with an optional replica for a scripted
//     failover (Options.Replica, Deployment.Promote), TLS (Options.TLS,
//     certificates from testkit/pki) and ACL users (Options.Users); kind
//     ProcessCluster is a three-primary cluster; kind ProcessSentinel is a
//     primary, its replica and a redis-server --sentinel monitoring them
//     as MasterSet, failed over with SENTINEL FAILOVER
//     (Deployment.Failover). Servers bind loopback ports, keep no data on
//     disk and can be killed (Server.Kill).
//   - container: the images of images.go, each pinned by digest, through
//     testcontainers-go, on the linux/amd64 container leg: Redis 8 and
//     Valkey 9.0.1 or newer (version checked at start) through
//     modules/redis and modules/valkey, Dragonfly, of one size on every
//     host, and Valkey with the valkey-search module (Valkey9Search) as
//     generic containers, three-primary Redis and Valkey clusters of
//     generic containers, formed over container IPs, and a Redis or
//     Valkey primary, replica and sentinel (Redis8Sentinel,
//     Valkey9Sentinel), which names container IPs; only a Linux host
//     reaches either. The Valkey cluster and sentinel come with
//     valkey-search too (Valkey9SearchCluster, Valkey9SearchSentinel).
//     Their URLs carry the credentials of an ACL user every container of
//     the deployment adds beside the default user, since the driver
//     refuses a non-loopback URL without credentials (RZ-CFG-042).
//
// Kinds returns the kinds of the flavors the variable selects, the
// process kinds first, and skips without it. When a kind's flavor cannot
// run on this machine (no redis-server; no Docker daemon, or a cluster or
// sentinel container off Linux), Start fails the test if the variable
// selects that flavor and skips it with the reason if not. A process kind
// runs wherever a redis-server is found, so the process harness needs no
// variable; a container kind runs only when selected. A broken
// configuration always fails.
//
// A Deployment gives the stateStore.url
// (docs/architecture/02-configuration-model.md: redis:// or rediss://,
// a cluster's seeds as addr parameters, a sentinel deployment's sentinel
// and master_set) and its topology; Options.Announce puts a proxy, such as
// respproxy's, in front of each primary, and a cluster then announces the
// proxies, so every command crosses them.
//
// Each Server takes admin commands (Server.Do, Server.Info) over a small
// RESP2 client of its own, for setup and for the faults that come from
// redis commands, such as SCRIPT FLUSH or CONFIG SET maxmemory; the
// rueidis client stays in internal/statestore/redis. Everything a
// Deployment starts ends with the test that started it. The package is
// test support (depguard testsupport), and the only non-test importer of
// testcontainers-go.
package redisserver
