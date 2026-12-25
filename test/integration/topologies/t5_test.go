// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration && linux

package topologies_test

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/testkit/binaries"
	"github.com/ravindu-rev/ruralz/internal/testkit/promtext"
)

// TestT5 is a VM whose services are a Ruralz Control replica and a Node
// (docs/operations/01-deployment-topologies.md "T5 and T6: VMs with systemd
// and edge sites"), each installed from the files of deploy/systemd/ as the
// comment of its unit says. On the controllable clock a stand-in for systemd
// runs what the unit files ask for, and reads every message they send it.
func TestT5(t *testing.T) {
	set, next, ok := upgrade(t, true, 10*time.Minute)
	if ok {
		operatesVM(t, set, next, newStandin)
	}
}

// TestT5Systemd is TestT5 with systemd itself, which runs the units as they
// are, with release builds and so in real time.
func TestT5Systemd(t *testing.T) {
	needsSystemd(t)
	set, next, ok := upgrade(t, false, 15*time.Minute)
	if ok {
		operatesVM(t, set, next, newGuest)
	}
}

// operatesVM installs, operates and upgrades the services of a VM, whose
// service manager manage gives it. next is the ruralzd of the next version.
func operatesVM(t *testing.T, set binaries.Set, next string, manage func(*testing.T, *machine)) {
	const env, vm = "shop", "shop-vm"
	r := newRig(t, set, 30*time.Minute)
	site := r.network(t, "site")
	f := newForge(t, r, site.Addr())
	d := newDeployment(t, r, "control", site, f.settings(t, "shop.git"))
	repo := f.repository(d, "shop.git", "main")
	shop := release{upstream: r.upstream(t, site, "shop").Addr(), key: r.Canary()}
	m := newMachine(t, r, d.replica(t, true))
	manage(t, m)

	served := "" // the Revision the Node serves
	// releases commits the next version, with what else the commit has.
	releases := func(t *testing.T, version string, further ...string) {
		t.Helper()
		shop.version = version
		files := map[string]string{"bundle/ruralz.yaml": shop.bundle()}
		for file := range slices.Chunk(further, 2) {
			files[file[0]] = file[1]
		}
		served = d.revision(t, env, repo.push(t, "Release "+version, files))
	}
	// serves waits until the Node serves what was released last.
	serves := func(t *testing.T, factor time.Duration) {
		t.Helper()
		m.serves(t, factor, served)
		r.answersAt(t, m.host, shop.key, shop.version)
	}
	// upgraded waits until ruralz node list shows the Node, and it alone,
	// with the next version.
	upgraded := func(t *testing.T) {
		t.Helper()
		r.until(t, brisk, "ruralz node list shows one Node of version "+nextVersion, func() error {
			list := d.admin.runs(t, "node", "list", "--cluster", vm)
			if strings.Count(list, "\n") != 2 || !strings.Contains(list, m.nodeID(t)+"  ") || !strings.Contains(list, "  "+nextVersion+"  ") {
				return fmt.Errorf("it shows\n%s", list)
			}
			return nil
		})
	}
	must := func(t *testing.T, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	step(t, "systemctl enable --now ruralz-control", func(t *testing.T) {
		m.installs(t, controlUnit, set.RuralzControl)
		m.fills(t, controlUnit, "RURALZ_ADVERTISE", d.replicas[0].PeerAddr())
		m.configures(t, d.config)
		must(t, m.enable(t, controlUnit))
		m.is(t, realTime, controlUnit, "is ready", func(s state) bool { return s.active == active && s.status == "ready" })
		m.owns(t, controlUnit)
		d.administrators(t)
		d.anchor(t)
		releases(t, "1", "control/environments.yaml", environment(env, "{}"), "control/clusters.yaml", cluster(vm, env, atOnce))
	})

	step(t, "systemctl enable --now ruralzd", func(t *testing.T) {
		m.installs(t, nodeUnit, set.Ruralzd)
		m.fills(t, nodeUnit, "RURALZ_CONFIG", "ruralz-control://"+d.replicas[0].StreamAddr())
		m.fills(t, nodeUnit, "RURALZ_ENROLLMENT_TOKEN_FILE", m.gives(t, nodeUnit, "enrollment-token", []byte(d.nodeToken(t, vm)+"\n")))
		must(t, m.enable(t, nodeUnit))
		serves(t, realTime)
		m.owns(t, nodeUnit)
		m.attached(t)
		const migrate = "/proc/sys/net/ipv4/tcp_migrate_req"
		must(t, m.host.Do(func() error {
			b, err := os.ReadFile(migrate)
			if err == nil && strings.TrimSpace(string(b)) != "1" {
				err = fmt.Errorf("%s holds %q, want the 1 of 99-ruralzd.conf", migrate, b)
			}
			return err
		}))
	})

	step(t, "WatchdogSec", func(t *testing.T) { m.watched(t, controlUnit, nodeUnit) })

	step(t, "systemctl reload ruralz-control", func(t *testing.T) {
		was := m.state(t, controlUnit)
		old := repo.hook()
		config := strings.Replace(d.config, "shop.git-webhook-secret", filepath.Base(f.webhookSecret(t, "shop.git", "next-webhook-secret")), 1)
		// The replica also asks each second whether the file has changed,
		// which only a clock that stands keeps it from.
		restore := r.pace.at(held)
		config = m.configures(t, config)
		must(t, m.reload(t, controlUnit))
		// Its metrics do not show it yet: what it collected for one scrape
		// serves those of the next second.
		r.until(t, held, "ruralz-control logs that it applied the file", func() error {
			for line := range strings.Lines(m.journal(t, controlUnit)) {
				if strings.Contains(line, "process configuration applied") && strings.Contains(line, digestOf(config)) {
					return nil
				}
			}
			return errors.New("it does not")
		})
		restore()
		r.applies(t, m.admin(t, controlUnit), config)
		d.refused(t, old, "RZ-CP-018")
		releases(t, "2")
		serves(t, brisk)
		if s := m.state(t, controlUnit); s != was {
			t.Errorf("a reload turned ruralz-control.service from %+v into %+v", was, s)
		}
	})

	step(t, "systemctl reload ruralzd", func(t *testing.T) {
		was, id := m.state(t, nodeUnit), m.nodeID(t)
		// The metrics token is a setting that the upgrade adds.
		scraper := m.admin(t, nodeUnit)
		scraper.token = r.Canary()
		scrapes := func(want int) {
			t.Helper()
			if a, err := scraper.Admin(t.Context(), "/metrics"); err != nil || a.Status != want {
				t.Errorf("/metrics answers the metrics token %d, %v; want %d", a.Status, err, want)
			}
		}
		m.fills(t, nodeUnit, "RURALZ_ADMIN_METRICS_TOKEN_FILE", m.gives(t, nodeUnit, "admin-metrics-token", []byte(scraper.token+"\n")))
		scrapes(http.StatusUnauthorized)

		l := r.startLoadAt(t, shop.key, m.host)
		m.replaces(t, nodeUnit, next)
		must(t, m.reload(t, nodeUnit))
		s := m.state(t, nodeUnit)
		if s.pid == was.pid || s.active != was.active || s.status != was.status || s.restarts != was.restarts {
			t.Errorf("a reload turned ruralzd.service from %+v into %+v, want another main process alone", was, s)
		}
		scrapes(http.StatusOK)
		upgraded(t)
		m.is(t, brisk, nodeUnit, "runs the successor alone", func(now state) bool { return now.processes == 1 && now.pid == s.pid })
		releases(t, "3")
		serves(t, brisk)
		l.stop(t)

		// To Ruralz Control it is the Node it was.
		if now := m.nodeID(t); now != id {
			t.Errorf("the successor of the Node %s is the Node %s", id, now)
		}
		exported, err := metrics(t.Context(), m.admin(t, controlUnit))
		if err != nil {
			t.Fatal(err)
		}
		if n := exported.Sum("ruralz_control_enrollments_total", promtext.L("result", "issued")); n != 1 {
			t.Errorf("Ruralz Control enrolled %v Nodes, want 1", n)
		}
		m.watched(t, nodeUnit)
	})

	step(t, "systemctl reload ruralzd with a file that does not run", func(t *testing.T) {
		whole := readFile(t, next)
		m.replaces(t, nodeUnit, r.file(t, "vm/half-a-download", whole[:len(whole)/2]))
		was := m.state(t, nodeUnit)
		if err := m.reload(t, nodeUnit); err == nil {
			t.Error("the reload succeeds")
		}
		if s := m.state(t, nodeUnit); s != was {
			t.Errorf("the reload turned ruralzd.service from %+v into %+v", was, s)
		}
		contains(t, "the journal", m.journal(t, nodeUnit), "before taking the lock")
		r.answersAt(t, m.host, shop.key, shop.version)
		m.replaces(t, nodeUnit, next)
	})

	step(t, "Restart=on-failure", func(t *testing.T) {
		id := m.nodeID(t)
		for _, unit := range []string{nodeUnit, controlUnit} {
			was := m.state(t, unit)
			m.crash(t, unit)
			m.is(t, realTime, unit, "runs again", func(s state) bool {
				return s.active == active && s.pid != was.pid && s.restarts == was.restarts+1
			})
		}
		d.voters(t, 1)
		serves(t, realTime)
		m.attached(t)
		upgraded(t)
		if now := m.nodeID(t); now != id {
			t.Errorf("the Node %s restarted as the Node %s", id, now)
		}
	})

	step(t, "systemctl stop", func(t *testing.T) {
		for _, unit := range []string{controlUnit, nodeUnit} {
			must(t, m.stop(t, unit))
			if s := m.state(t, unit); s.active != inactive || s.result != success || s.processes != 0 {
				t.Errorf("%s.service stopped as %+v", unit, s)
			}
			if unit == controlUnit {
				r.answersAt(t, m.host, shop.key, shop.version)
			}
		}
		// The Node boots without Ruralz Control, and attaches when it is
		// there.
		must(t, m.start(t, nodeUnit))
		serves(t, realTime)
		if got, err := r.degraded(t, m.admin(t, nodeUnit)); err != nil || !slices.Contains(got, lkgBoot) {
			t.Errorf("the Node that started without Ruralz Control is degraded for %q, %v; want %s", got, err, lkgBoot)
		}
		must(t, m.start(t, controlUnit))
		m.attached(t)
	})

	step(t, "the VM loses its power", func(t *testing.T) {
		id := m.nodeID(t)
		m.losesPower(t)
		serves(t, realTime)
		m.attached(t)
		d.voters(t, 1)
		releases(t, "4")
		serves(t, brisk)
		upgraded(t)
		if now := m.nodeID(t); now != id {
			t.Errorf("the Node %s booted as the Node %s", id, now)
		}
		m.obeyed(t)
		must(t, m.stop(t, nodeUnit))
		must(t, m.stop(t, controlUnit))
	})
}
