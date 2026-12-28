// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package topology is the process harness of the integration and conformance
// suites (docs/engineering/03-testing-and-quality-strategy.md "Process
// harness"): it runs Nodes, which are ruralzd processes, Ruralz Control
// replicas, the ruralz commands of an operator, and their dependencies, for
// one test. Nodes in file mode share the loopback interface; what needs its
// ports as they are, a replica or a Node whose Bundle comes from Ruralz
// Control or a registry, runs on a host of a network that the test adds.
//
// # Nodes
//
// Each Node serves its own private test render of a rendered Bundle, as
// ruralz test run --bundle does (docs/reference/01-cli-and-api-surface.md
// "Local ruralzd launched by the CLI"): every listener port and admin.port
// is rewritten to a loopback port free for TCP and for UDP, which a listener
// with http3 binds as well, kept across re-renders while an added listener
// gets a new one. On Linux the topology holds it until its teardown with
// sockets bound to it that never listen, and for UDP with one on another
// loopback address, so no other socket takes it before the Node binds it.
// Every secretRef, a SecretValue's or a Consumer API key's, becomes a file
// reference under the Node's own RURALZ_SECRET_ROOT that keeps its key, but
// those NodeOptions.AuthoredSecrets keeps as authored for a case that
// supplies their values itself, such as the env provider and secret root
// cases of the security suite.
// That is how several Nodes share one host. A Node reports its test digest,
// the Revision digest of the rewritten file it loads, beside the Revision
// digest of the unmodified render; Config.Digest computes both, since the
// harness runs no configuration pipeline of its own. Each Node owns a
// private directory of mode 0700 holding the test render RURALZ_CONFIG
// names, with the files that it pins beside it (NodeOptions.Pinned,
// Node.WritePinned), RURALZ_DATA_DIR, RURALZ_SECRET_ROOT, the admin
// operator and metrics token files, the admin TLS directory, the optional
// State Store MAC key file and its process logs. A Node process inherits
// nothing implicitly: its environment is those settings, RURALZ_BIND_LOOPBACK=true,
// RURALZ_FETCH_ALLOW=127.0.0.0/8,::1 for the loopback mocks, SSL_CERT_FILE
// naming a bundle of the harness's CAs, GOMAXPROCS, then Config.Env and
// NodeOptions.Env.
//
// # Networks and hosts
//
// AddNetwork gives the test, which runs in a network namespace of its own
// (proc.RunInNetNS), a network of hosts, each a network namespace with an
// address of its own. The harness has the network's first address: the
// proxies in front of a State Store listen there for the Nodes on its hosts,
// a test puts mocks, a Git server or an OCI registry there, and
// StartBalancer an L4 balancer. Two networks have no route to one another,
// so what a balancer passes on is all that crosses from one to the other.
//
// A Node with NodeOptions.Source, ruralz-control://HOST:PORT or an oci://
// reference, runs on such a host as in production: no test render, the
// Bundle's own ports on every interface, RURALZ_ENROLLMENT_TOKEN_FILE naming
// a file the test writes (SetEnrollmentToken), RURALZ_STATE_STORE_URL
// holding the URL of NodeOptions.StateStore through the Node's proxies, and
// RURALZ_FETCH_ALLOW the network's addresses. The harness never writes into
// its data directory.
//
// # Ruralz Control
//
// AddReplica adds a replica of Ruralz Control with a private directory like
// a Node's: its process configuration (SetConfig replaces it),
// RURALZ_DATA_DIR, the admin credentials of port 9902 and its logs. Start
// runs it with ruralz control serve, Signal and Stop reach it through that
// command as an operator's do, and Kill ends ruralz-control with SIGKILL.
//
// Ruralz runs a ruralz command to its end, on a host or beside the harness,
// with an empty HOME and the CAs the Nodes trust, types the answers to its
// prompts, such as a TOTP code, on a terminal, and captures its output. A
// replica's Env gives the commands that fill its data directory, ruralz
// control join and restore, its settings.
//
// Start runs any other program, such as what a service manager starts from a
// unit file, in a container of its own where the test asks for one.
// TakeOver takes over the process that a handover script leaves behind, and
// Terminate stops either within a unit's time.
//
// # Runtime
//
// With more than one Node or replica, each runs with GOMAXPROCS
// max(1, CPUs / count), the count when it was added.
// The harness waits up to ReadyTimeout (30 s) of real time for /readyz, as
// ruralz dev run --ready-timeout does. Stop sends SIGTERM, advances a
// controllable-clock process through its Drain in DrainStep steps, and sends
// SIGKILL to one still running KillAfter (40 s) of real time later, as
// systemd's TimeoutStopSec does; Config overrides each. Start starts it
// again, each start with logs of its own. Signal, Reload (an atomic
// replacement of the test render) and Handover (a successor process on the
// same directory, ports and clock) serve the Hot Reload, Drain and
// Zero-Downtime Upgrade cases.
//
// # Clock
//
// With Config.TestClock, the controllable-clock build of
// internal/testkit/binaries, the harness passes each Node and replica its own
// clock command socket as file descriptor 3 (internal/clock.CommandFD) and
// keeps one clock for all of them, handover successors included: Advance
// moves every process's clock and returns once each answered that every timer
// due by then has fired, and Now reads it. A process's clock waits for the
// harness's start command and starts at the topology's time, so a process
// started while the clock leads real time, as after a walk, reads no earlier
// time and arms no timer from one. The first process starts at the real time
// less Config.ClockBehind: a ruralz command verifies the certificates that
// Ruralz Control issues on real time, so the clock of a test with both stays
// behind it. A process stopped with Signal(SIGSTOP)
// misses advances and catches up when Signal(SIGCONT) resumes it. External
// processes (the State Store, the mocks) and commands run in real time;
// the harness waits for them, and for Nodes and replicas to act on what a
// timer started, with condition polls under real-time deadlines.
//
// # State Store, transport and mocks
//
// StartStateStore runs any internal/statestore/statestoretest/redisserver
// kind, a standalone redis-server process by default. Each Node reaches it
// through its own fault proxy, or counting RESP proxy, one per endpoint of
// the URL (the server, a cluster's seeds or the sentinels), and the harness
// writes the URL through those proxies into the secret that
// NodeOptions.StateStoreURLs names; Node.StateStoreURL returns it, for a
// test that rotates a Node's URL secret to another State Store. With
// counting RESP proxies, each primary of a process cluster also announces
// a counting proxy of its own, shared by every Node (StateStore.Proxies),
// so the commands a cluster's slot map sends to the servers directly are
// counted too. The harness chooses TLS from internal/testkit/pki and
// credentials on every hop it owns: rediss:// with an ACL user, an https
// OTLP sink, and admin TLS through RURALZ_ADMIN_TLS_DIR with operator and
// metrics tokens. Transport turns off the admin TLS, the State Store's ACL
// user and the OTLP sink's TLS; a State Store behind counting RESP
// proxies runs without TLS, since they read the commands, and cleartext
// elsewhere appears only where the Bundle declares it.
// StartMockUpstream, StartIDP and StartOTLPSink run the in-process mocks.
//
// # Secret leaks
//
// Every secret value the harness supplies carries a canary
// (internal/testkit/canary): the secret files, the admin and metrics
// tokens, the MAC key and the State Store password. A value a test supplies
// must carry one from Canary or WithCanary, and a value that Ruralz Control
// issues, such as an API or an enrollment token, becomes one with Secret; the
// answer that hands it out is captured through Redact. At teardown the
// harness scans every byte it captured for each of them, in every encoding
// canary.Scan knows: the logs of Nodes and replicas, every admin response but
// /debug/pprof profiles, the output of every command, the bytes a test hands
// to Capture (REST and client responses; HTTPClient captures its response
// bodies), the OTLP sinks' records, the mock Upstreams' request logs, the
// files under each RURALZ_DATA_DIR and every State Store's keyspace. A
// finding fails the test. The designated destinations are not scanned: the
// State Store server, the mock IdP's token endpoint, the files that File
// writes, and for the bootstrap credential the file of that name in the data
// directory of the replica that wrote it.
//
// # Failure evidence
//
// When a test fails, the harness copies each process's logs, a listing of
// each RURALZ_DATA_DIR and up to 64 MiB of its files, what it captured, each
// Node's /debug/snapshots and the OTLP records into a directory named after
// the test under RURALZ_TEST_ARTIFACT_DIR.
//
// # Teardown
//
// Everything a Topology starts ends with its test. At cleanup it fetches
// each running Node's /debug/snapshots, stops every Node together through
// one Drain and then every replica, scans for canaries, writes the evidence
// of a failed test, then closes the proxies, balancers, mocks and State
// Stores, ends the networks, removes its directory and lets go of what
// rendered its Bundles, so that a suite's finished tests hold little memory.
package topology
