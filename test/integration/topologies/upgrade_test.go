// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration && linux

package topologies_test

import (
	"crypto/ecdh"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/testkit/binaries"
	"github.com/ravindu-rev/ruralz/internal/testkit/topology"
	"github.com/ravindu-rev/ruralz/internal/testkit/versions"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// programs are the ruralzd, ruralz-control and ruralz of one release.
type programs struct {
	dir     string
	version string // X.Y.Z
	// level is the schema level of ruralz/v1alpha1 that they serve.
	level int
	// apiVersion is the newest one that they serve.
	apiVersion string
}

// programsIn asks the ruralz of a directory which release it is.
func programsIn(t *testing.T, dir string) programs {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), filepath.Join(dir, binaries.Ruralz), "version", "--output", "json").Output() //nolint:gosec // G204: a program that the suite or make released built.
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		Version      string         `json:"version"`
		SchemaLevels map[string]int `json:"schemaLevels"`
	}
	if err := json.Unmarshal(out, &v); err != nil {
		t.Fatal(err)
	}
	return programs{
		dir: dir, version: v.Version,
		level: v.SchemaLevels[v1alpha1.APIVersion], apiVersion: versions.All().At(v.SchemaLevels).Newest(),
	}
}

// line is the release line X.Y of the programs, which is also the Control
// Store version that a deployment of them has.
func (p programs) line() string { return p.version[:strings.LastIndex(p.version, ".")] }

// next is the version of the minor release after the programs'.
func (p programs) next(t *testing.T) string {
	t.Helper()
	var major, minor, patch int
	if _, err := fmt.Sscanf(p.version, "%d.%d.%d", &major, &minor, &patch); err != nil {
		t.Fatalf("the programs of %s are of version %q: %v", p.dir, p.version, err)
	}
	return fmt.Sprintf("%d.%d.0", major, minor+1)
}

// linked is a directory with the binaries that a topology starts, which are
// links to the programs of one release or of another.
type linked string

// use has the processes that start from now on run the programs p.
func (l linked) use(t *testing.T, p programs) {
	t.Helper()
	for _, name := range all() {
		link := filepath.Join(string(l), name)
		if err := os.Symlink(filepath.Join(p.dir, name), link+".next"); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(link+".next", link); err != nil {
			t.Fatal(err)
		}
	}
}

// fromRelease is scenario for one that takes a deployment from the programs
// of the previous release, which RURALZ_TEST_RELEASED_DIR names, to those of
// this commit, built as the minor release after it and as preview builds, which
// serve a field of the next schema level before its track exits. The binaries
// it returns are links, to the older ones at first.
func fromRelease(t *testing.T, bound time.Duration) (set binaries.Set, links linked, older, newer programs, here bool) {
	t.Helper()
	released := os.Getenv(binaries.EnvReleasedDir)
	if released == "" {
		t.Skipf("%s names no programs of the previous release, which make released builds", binaries.EnvReleasedDir)
	}
	older = programsIn(t, released)
	dir := os.Getenv(envNewer)
	links = linked(os.Getenv(binaries.EnvBinDir))
	if dir == "" {
		dir = filepath.Dir(afterRelease.make(t, "after-release", binaries.BuildOptions{TestClock: true, Preview: true, Commands: all(), Version: older.next(t)}).Ruralzd)
		links = linked(filepath.Join(buildDir, "links"))
		if err := os.MkdirAll(string(links), 0o750); err != nil {
			t.Fatal(err)
		}
		links.use(t, older)
	}
	newer = programsIn(t, dir)
	set, err := binaries.FromDir(string(links), all()...)
	if err != nil {
		t.Fatal(err)
	}
	if !set.TestClock {
		t.Fatalf("%s names programs without the controllable clock, which make released builds with it", binaries.EnvReleasedDir)
	}
	return set, links, older, newer, isolated(t, set, bound, envNewer+"="+dir)
}

// withField returns the shop's Bundle with a field of a schema level set,
// which no level below knows. A change that raises the level adds its line.
func withField(t *testing.T, level int, bundle string) string {
	t.Helper()
	field, ok := map[int]string{
		2: "  limits: {maxLongLivedPercent: 40}\n",
		3: "  stateStore: {driver: redis, url: {secretRef: {provider: env, name: RURALZ_STATE_STORE_URL}}, nodes: 3}\n",
		4: "  eventSources: []\n",
	}[level]
	if !ok {
		t.Fatalf("no field of schema level %d is known here: add one of those that raised it", level)
	}
	const listener = "    - {name: http, protocol: http, port: 8080}\n"
	if strings.Count(bundle, listener) != 1 {
		t.Fatalf("the Bundle has no one place for a field of the Gateway:\n%s", bundle)
	}
	return strings.Replace(bundle, listener, listener+field, 1)
}

// handsOver has a Node hand over to a successor, and waits until the process
// before has ended and the successor is attached to Ruralz Control.
func (r *rig) handsOver(t *testing.T, n *topology.Node) {
	t.Helper()
	old := n.Process()
	next, err := n.Handover(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	restore := r.pace.at(brisk)
	err = n.WaitHolder(t.Context(), next)
	restore()
	if err != nil {
		t.Fatal(err)
	}
	r.until(t, brisk, n.Name()+"'s process before ends", func() error {
		if old.State() == nil {
			return errors.New("it runs")
		}
		return nil
	})
	if code := old.State().ExitCode(); code != 0 {
		t.Errorf("%s's process before ends with %d", n.Name(), code)
	}
	r.attached(t, brisk, n)
}

// TestUpgradeFromRelease takes a deployment of the previous release, with
// what it stored, to the programs of this commit in the documented order
// (docs/engineering/04-release-versioning-and-compatibility.md "Upgrade
// order"): the replicas one at a time and back, a finalize after the soak,
// then the Nodes by handover, while clients send requests.
func TestUpgradeFromRelease(t *testing.T) {
	set, links, older, newer, ok := fromRelease(t, 15*time.Minute)
	if !ok {
		return
	}
	t.Logf("from %s with %s and schema level %d to %s with %s and level %d",
		older.version, older.apiVersion, older.level, newer.version, newer.apiVersion, newer.level)
	r := newRig(t, set, 60*time.Hour)
	cell := r.network(t, "cell")
	up := r.upstream(t, cell, "shop")
	f := newForge(t, r, cell.Addr())
	d := newDeployment(t, r, "control", cell, f.settings(t, "shop.git"))
	repo := f.repository(d, "shop.git", "main")
	key := r.Canary()
	version := 0
	// writes is the apiVersion of what the repository holds: one that both
	// releases read, until the upgrade is finalized.
	writes := older.apiVersion
	bundle := func() (text, v string) {
		version++
		v = fmt.Sprint(version)
		return versions.In(writes, release{upstream: up.Addr(), key: key, version: v}.bundle()), v
	}
	// definitions are the files of the Environment and of its Cluster.
	definitions := func() map[string]string {
		return map[string]string{
			"control/environments.yaml": versions.In(writes, environment(prod, "{}")),
			"control/clusters.yaml":     versions.In(writes, cluster(euWest, prod, atOnce)),
		}
	}
	var nodes []*topology.Node

	// rollsWith commits the next release of the shop and other files with it,
	// and waits until every Node serves it.
	rollsWith := func(t *testing.T, others map[string]string) (digest string) {
		t.Helper()
		text, v := bundle()
		files := map[string]string{"bundle/ruralz.yaml": text}
		maps.Copy(files, others)
		digest = d.revision(t, prod, repo.push(t, "Release "+v, files))
		d.reaches(t, brisk, euWest, digest, complete)
		r.serves(t, brisk, digest, nodes...)
		r.answers(t, key, v, nodes...)
		return digest
	}
	rolls := func(t *testing.T) (digest string) { t.Helper(); return rollsWith(t, nil) }
	// agree waits until each replica answers the same Rollouts and builds.
	agree := func(t *testing.T) {
		t.Helper()
		r.until(t, brisk, "every replica shows the same Rollouts and builds", func() error {
			var first string
			for i, c := range d.replicas {
				var shows []string
				for _, path := range []string{"/api/v1/rollouts?cluster=" + euWest, "/api/v1/environments/" + prod} {
					var raw json.RawMessage
					if _, err := d.ask(t.Context(), call{method: http.MethodGet, path: path, as: d.admin, from: c}, &raw); err != nil {
						return fmt.Errorf("%s: %w", c.Name(), err)
					}
					shows = append(shows, string(raw))
				}
				all := strings.Join(shows, "\n")
				if i == 0 {
					first = all
				}
				if all != first {
					return fmt.Errorf("%s shows\n%s\nand %s\n%s", d.replicas[0].Name(), first, c.Name(), all)
				}
			}
			return nil
		})
	}
	// on is the release that each replica runs, and moves restarts one on
	// another, or on its own.
	on := map[*topology.Replica]programs{}
	moves := func(t *testing.T, c *topology.Replica, to programs) {
		t.Helper()
		ends(t, func() (int, error) { return c.Stop(t.Context()) })
		links.use(t, to)
		on[c] = to
		d.serve(t, c)
		d.voters(t, len(d.replicas))
	}
	// reported waits until the Control Store names the binaries that run.
	reported := func(t *testing.T) {
		t.Helper()
		var want []string
		for _, p := range on {
			want = append(want, p.version)
		}
		slices.Sort(want)
		r.until(t, brisk, fmt.Sprintf("the replicas report %q", want), func() error {
			v, err := d.store(t.Context())
			if err != nil {
				return err
			}
			var got []string
			for _, c := range v.Replicas {
				got = append(got, c.BinaryVersion)
			}
			slices.Sort(got)
			if !slices.Equal(got, want) {
				return fmt.Errorf("the Control Store is %+v", v)
			}
			return nil
		})
	}
	// led has a replica of p lead: a leader that restarts hands its
	// leadership over.
	led := func(t *testing.T, p programs) {
		t.Helper()
		for range 12 {
			l := d.voters(t, len(d.replicas))
			if on[l] == p {
				return
			}
			moves(t, l, on[l])
		}
		t.Fatalf("no replica of %s came to lead", p.version)
	}
	// raises skips a step about a field that the newer release added, when it
	// added none.
	raises := func(t *testing.T) {
		t.Helper()
		if newer.level == older.level {
			t.Skipf("%s knows every field of this commit", older.version)
		}
	}
	// speaks skips a step about an apiVersion that the newer release is the
	// first to serve, when there is none.
	speaks := func(t *testing.T) {
		t.Helper()
		if newer.apiVersion == older.apiVersion {
			t.Skipf("%s serves every apiVersion of this commit", older.version)
		}
	}

	step(t, "a deployment of the previous release", func(t *testing.T) {
		r.StartStateStore("cell", topology.StateStoreOptions{})
		d.bootstrap(t, 3)
		for _, c := range d.replicas {
			on[c] = older
		}
		text, v := bundle()
		files := definitions()
		files["bundle/ruralz.yaml"] = text
		digest := d.revision(t, prod, repo.push(t, "The shop", files))
		for range 3 {
			nodes = append(nodes, d.node(t, place{cluster: euWest, net: cell, store: "cell"}))
		}
		r.serves(t, brisk, digest, nodes...)
		r.answers(t, key, v, nodes...)
		r.lastKnownGood(t, brisk, digest, nodes...)
		reported(t)
		if v, err := d.store(t.Context()); err != nil || v.Version != older.line() {
			t.Errorf("the Control Store is %+v, %v; want version %s", v, err, older.line())
		}
	})
	l := r.startLoad(t, key, nodes...)

	step(t, "one replica of the new release", func(t *testing.T) {
		leader := d.voters(t, 3)
		i := slices.IndexFunc(d.replicas, func(c *topology.Replica) bool { return c != leader })
		moves(t, d.replicas[i], newer)
		reported(t)
		led(t, older)
		rolls(t)
		agree(t)
	})

	step(t, "the new release leads two replicas of the previous one", func(t *testing.T) {
		led(t, newer)
		rolls(t)
		agree(t)
		reported(t)
	})

	step(t, "a field of the new release before the finalize", func(t *testing.T) {
		raises(t)
		// The previous release does not know the field, and the new one says
		// that the Control Store version is too old for it.
		for _, by := range []struct {
			leader programs
			code   string
		}{{newer, "RZ-CFG-024"}, {older, "RZ-CFG-006"}} {
			led(t, by.leader)
			text, _ := bundle()
			b := d.build(t, prod, repo.push(t, "A field too new", map[string]string{"bundle/ruralz.yaml": withField(t, newer.level, text)}))
			if b.Code != by.code {
				t.Errorf("led by %s, a field of %s builds with %+v, want %s", by.leader.version, newer.version, b, by.code)
			}
		}
		rolls(t)
	})

	step(t, "an apiVersion of the new release before the finalize", func(t *testing.T) {
		speaks(t)
		// The previous release cannot read it, and the new one says the same of it.
		for _, leader := range []programs{newer, older} {
			led(t, leader)
			text, _ := bundle()
			b := d.build(t, prod, repo.push(t, "An apiVersion too new", map[string]string{"bundle/ruralz.yaml": versions.In(newer.apiVersion, text)}))
			if b.Code != "RZ-CFG-007" {
				t.Errorf("led by %s, a Bundle in %s builds with %+v, want RZ-CFG-007", leader.version, newer.apiVersion, b)
			}
		}
		rolls(t)
	})

	step(t, "back to the previous release", func(t *testing.T) {
		for _, c := range d.replicas {
			if on[c] == newer {
				moves(t, c, older)
			}
		}
		reported(t)
		rolls(t)
		agree(t)
	})

	step(t, "every replica on the new release", func(t *testing.T) {
		for _, c := range d.replicas {
			moves(t, c, newer)
			rolls(t)
		}
		reported(t)
		agree(t)
	})

	finalize := func(t *testing.T, want int) topology.CommandResult {
		t.Helper()
		return d.admin.ruralz(t, command{args: []string{"control", "finalize"}, typed: []topology.Answer{d.admin.typesCode()}, want: want})
	}
	step(t, "the finalize after its soak", func(t *testing.T) {
		contains(t, "ruralz control finalize during the soak", finalize(t, 2).Stderr, "RZ-CP-021")
		l.stop(t)
		r.skips(t, 24*time.Hour+time.Minute)
		for _, p := range []*person{d.admin, d.security} { // their sessions ended
			d.signIn(t, p)
			d.token(t, d.admin, p)
		}
		r.until(t, brisk, "the Control Store is ready for the finalize", func() error {
			v, err := d.store(t.Context())
			if err == nil && !v.Ready {
				err = fmt.Errorf("it is %+v", v)
			}
			return err
		})
		contains(t, "ruralz control finalize", finalize(t, 0).Stdout, newer.line())
		r.until(t, brisk, "the Control Store has the new version", func() error {
			v, err := d.store(t.Context())
			if err == nil && v.Version != newer.line() {
				err = fmt.Errorf("it is %+v", v)
			}
			return err
		})
		agree(t)
		l = r.startLoad(t, key, nodes...)
		r.attached(t, brisk, nodes...)
		rolls(t)
	})

	step(t, "an apiVersion of the new release while the Nodes run the previous one", func(t *testing.T) {
		speaks(t)
		// A Revision does not depend on the apiVersion of its source.
		writes = newer.apiVersion
		rollsWith(t, definitions())
		agree(t)
	})

	step(t, "a replica of the previous release after the finalize", func(t *testing.T) {
		c := d.replicas[2]
		ends(t, func() (int, error) { return c.Stop(t.Context()) })
		links.use(t, older)
		if err := c.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		r.until(t, brisk, c.Name()+" stops before it serves", func() error {
			if c.Process().State() == nil {
				return errors.New("it runs")
			}
			return nil
		})
		if c.Process().State().ExitCode() == 0 {
			stdout, stderr := c.Process().Output()
			t.Errorf("a replica of %s ends with 0 on a Control Store of version %s:\n%s\n%s", older.version, newer.line(), stdout, stderr)
		}
		links.use(t, newer)
		d.serve(t, c)
		d.voters(t, 3)
		rolls(t)
		agree(t)
	})

	step(t, "a backup of the new Control Store version", func(t *testing.T) {
		private, err := ecdh.X25519().GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		reads := newKeyPair(t, r, "backup", private)
		d.reconfigure(t, d.config+"backup:\n  recipientFiles: ["+reads.publicFile+"]\n")
		job := d.invite(t, call{as: d.admin, stepUp: true}, "backup-job", everywhere(access.RoleAdmin))
		d.token(t, d.admin, job, "backup.create", "backup.revocation-list")
		left := d.backup(t, job)
		empty := &deployment{r: r, name: "empty", net: cell, root: d.root}
		empty.configured(t, "previousKeyEncryptionKeyFile: "+d.kek+"\n"+f.settings(t, "shop.git"))
		c := empty.replica(t, false)
		restore := func(p programs, args ...string) topology.CommandResult {
			t.Helper()
			links.use(t, p)
			res, err := r.Ruralz(t.Context(), topology.Command{Host: c.Host(), Env: c.Env(), Args: slices.Concat([]string{
				"control", "restore", left.file, "--data-dir", c.DataDir(), "--backup-key-file", reads.privateFile,
			}, args)})
			if err != nil {
				t.Fatal(err)
			}
			return res
		}
		// signed are the arguments of a restore whose trust root signed what
		// --prepare printed.
		signed := func(prepared topology.CommandResult) []string {
			t.Helper()
			var v struct {
				AnchorSet        json.RawMessage `json:"anchorSet"`
				RetirementRecord json.RawMessage `json:"retirementRecord"`
			}
			if err := json.Unmarshal([]byte(prepared.Stdout), &v); err != nil {
				t.Fatalf("%v: %v", err, prepared)
			}
			return []string{
				"--advertise", c.PeerAddr(), "--revocation-list", left.revocations,
				"--anchor-set", empty.root.sign(t, r, "empty/anchor-set", v.AnchorSet),
				"--retirement-record", empty.root.sign(t, r, "empty/retirement-record", v.RetirementRecord),
			}
		}
		// The previous release opens the backup and refuses its Control Store
		// version, when it prepares the restore or once the trust root signed.
		prepared := restore(older, "--prepare")
		refused := prepared
		if prepared.Code == 0 {
			refused = restore(older, signed(prepared)...)
		} else {
			prepared = restore(newer, "--prepare")
		}
		if refused.Code != 2 || !strings.Contains(refused.Stderr, "RZ-CP-015") {
			t.Errorf("%s restores a backup of version %s: %v; want RZ-CP-015", older.version, newer.line(), refused)
		}
		if res := restore(newer, signed(prepared)...); res.Code != 0 || !strings.Contains(res.Stdout, "restored backup "+left.id) {
			t.Errorf("its own release does not restore the backup: %v", res)
		}
	})

	// tooNew commits a Revision that no Node of the previous release reads,
	// and waits until its promotion says so.
	tooNew := func(t *testing.T) (digest string) {
		t.Helper()
		text, v := bundle()
		digest = d.revision(t, prod, repo.push(t, "Release "+v, map[string]string{"bundle/ruralz.yaml": withField(t, newer.level, text)}))
		r.until(t, brisk, "the promotion waits for the Nodes", func() error {
			list, err := d.promotions(t.Context(), prod, digest)
			if err == nil && (len(list) == 0 || !strings.HasPrefix(list[0].Reason, "RZ-CFG-024")) {
				err = fmt.Errorf("the promotions are %+v", list)
			}
			return err
		})
		return digest
	}
	// neverRolled returns an error once the Revision has a Rollout.
	neverRolled := func(t *testing.T, digest string) error {
		t.Helper()
		list, err := d.rollouts(t.Context(), euWest)
		for _, o := range list {
			if o.Digest == digest {
				return fmt.Errorf("it has the Rollout %+v", o)
			}
		}
		return err
	}
	// passed checks that a newer change took the place of the Revision, which
	// never had a Rollout.
	passed := func(t *testing.T, digest string) {
		t.Helper()
		list, err := d.promotions(t.Context(), prod, digest)
		if err != nil || len(list) == 0 || list[0].State != stopped {
			t.Errorf("its promotions are %+v, %v; want it stopped", list, err)
		}
		if err := neverRolled(t, digest); err != nil {
			t.Error(err)
		}
	}

	step(t, "a field of the new release while the Nodes run the previous one", func(t *testing.T) {
		raises(t)
		digest := tooNew(t)
		rolls(t)
		passed(t, digest)
	})

	step(t, "the leader changes while a Revision waits for the Nodes", func(t *testing.T) {
		raises(t)
		digest := tooNew(t)
		moves(t, d.voters(t, 3), newer)
		r.attached(t, brisk, nodes...)
		r.stays(t, time.Minute, "no Rollout of it starts", func() error { return neverRolled(t, digest) })
		rolls(t)
		passed(t, digest)
	})

	step(t, "a Node boots what the other release kept while Ruralz Control is away", func(t *testing.T) {
		digest := rolls(t)
		n := nodes[2]
		r.lastKnownGood(t, brisk, digest, nodes...)
		for _, c := range d.replicas {
			ends(t, func() (int, error) { return c.Stop(t.Context()) })
		}
		l.over(t, nodes[:2]...)
		for _, p := range []programs{newer, older} {
			ends(t, func() (int, error) { return n.Stop(t.Context()) })
			links.use(t, p)
			if err := n.Start(t.Context()); err != nil {
				t.Fatal(err)
			}
			r.serves(t, brisk, digest, n)
			r.answers(t, key, fmt.Sprint(version), n)
			r.degradedFor(t, brisk, []string{detached}, n)
		}
		l.over(t, nodes...)
		links.use(t, newer)
		d.serve(t, d.replicas...)
		d.voters(t, 3)
		r.attached(t, brisk, nodes...)
		rolls(t)
		agree(t)
	})

	step(t, "the Nodes hand over", func(t *testing.T) {
		links.use(t, newer)
		// Nodes of both releases count against one limit.
		admitted := r.admits(t, nodes[1], limitedPath, key, sharedLimit/3)
		for i, n := range nodes {
			r.handsOver(t, n)
			if i == 0 {
				admitted += r.admits(t, nodes[0], limitedPath, key, 2*sharedLimit)
				admitted += r.admits(t, nodes[1], limitedPath, key, sharedLimit)
				if admitted < sharedLimit || admitted > sharedLimit+2 {
					t.Errorf("Nodes of two releases admit %d requests of a limit of %d", admitted, sharedLimit)
				}
			}
			rolls(t)
		}
		list := d.admin.runs(t, "node", "list", "--cluster", euWest)
		if got := strings.Count(list, newer.version); got != len(nodes) {
			t.Errorf("ruralz node list shows %d Nodes of %s:\n%s", got, newer.version, list)
		}
	})

	step(t, "a Node back on the previous release", func(t *testing.T) {
		n := nodes[2]
		digest := rolls(t)
		r.lastKnownGood(t, brisk, digest, n)
		l.over(t, nodes[:2]...)
		ends(t, func() (int, error) { return n.Stop(t.Context()) })
		links.use(t, older)
		if err := n.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		r.serves(t, brisk, digest, n)
		r.attached(t, brisk, n)
		l.over(t, nodes...)
		rolls(t)
		links.use(t, newer)
		r.handsOver(t, n)
	})

	step(t, "no way back for a Node that serves a field of the new release", func(t *testing.T) {
		raises(t)
		text, v := bundle()
		digest := d.revision(t, prod, repo.push(t, "Release "+v, map[string]string{"bundle/ruralz.yaml": withField(t, newer.level, text)}))
		d.reaches(t, brisk, euWest, digest, complete)
		r.serves(t, brisk, digest, nodes...)
		r.answers(t, key, v, nodes...)
		r.lastKnownGood(t, brisk, digest, nodes...)

		n := nodes[2]
		l.over(t, nodes[:2]...)
		ends(t, func() (int, error) { return n.Stop(t.Context()) })
		links.use(t, older)
		if err := n.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		r.until(t, brisk, n.Name()+" rejects the Revision", func() error {
			doc, status, err := n.Readyz(t.Context())
			if err != nil {
				return err
			}
			if status == http.StatusOK {
				t.Fatalf("a Node of %s serves a Revision with a field of %s: %+v", older.version, newer.version, doc)
			}
			if r.rejected(t, n, "RZ-CFG-024") == 0 {
				return fmt.Errorf("%d %+v", status, doc)
			}
			return nil
		})
		ends(t, func() (int, error) { return n.Stop(t.Context()) })
		links.use(t, newer)
		if err := n.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		r.serves(t, brisk, digest, n)
		r.attached(t, brisk, nodes...)
		l.over(t, nodes...)
		rolls(t)
		agree(t)
	})

	step(t, "one audit log of both releases", func(t *testing.T) {
		auditor := d.invite(t, call{as: d.admin, stepUp: true}, "auditor", everywhere(access.RoleAuditor))
		d.token(t, d.admin, auditor)
		var v struct {
			OK       bool     `json:"ok"`
			Entries  int      `json:"entries"`
			FirstSeq uint64   `json:"firstSeq"`
			Problems []string `json:"problems"`
		}
		if _, err := d.ask(t.Context(), call{method: http.MethodGet, path: "/api/v1/audit/verify", as: auditor}, &v); err != nil {
			t.Fatal(err)
		}
		if !v.OK || v.FirstSeq != 1 || v.Entries < version || len(v.Problems) != 0 {
			t.Errorf("the audit log is %+v, want one from its first entry with the %d releases of the shop", v, version)
		}
	})
	l.stop(t)
}
