// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"bytes"
	"io/fs"
	"maps"
	"net"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/gateway/setting"
	"github.com/ravindu-rev/ruralz/internal/nodedir"
)

// Tests of the files linux archives and the container images ship:
// deploy/systemd/ (docs/operations/01-deployment-topologies.md, "T5 and
// T6") and deploy/container/ (docs/engineering/04-release-versioning-and-compatibility.md,
// "Release artifacts").

// repoRoot is the repository root seen from this package.
func repoRoot() string { return filepath.Join("..", "..", "..") }

func readRepo(t *testing.T, rel string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repoRoot(), filepath.FromSlash(rel)))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// unitFile parses a systemd unit into section -> key -> values, in order.
func unitFile(t *testing.T, text string) map[string]map[string][]string {
	t.Helper()
	out := map[string]map[string][]string{}
	section := ""
	sc := bufio.NewScanner(strings.NewReader(text))
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		switch {
		case line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";"):
		case strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]"):
			section = strings.Trim(line, "[]")
			out[section] = map[string][]string{}
		default:
			k, v, ok := strings.Cut(line, "=")
			if !ok || section == "" {
				t.Fatalf("unit line %d: %q is not Key=Value in a section", n, line)
			}
			out[section][k] = append(out[section][k], v)
		}
	}
	return out
}

// envValue returns the value an Environment= line of the unit gives name.
func envValue(service map[string][]string, name string) (string, bool) {
	for _, e := range service["Environment"] {
		if k, v, ok := strings.Cut(e, "="); ok && k == name {
			return v, true
		}
	}
	return "", false
}

// helperConstant reads "readonly <name>=<value>" from the handover helper.
func helperConstant(t *testing.T, script, name string) string {
	t.Helper()
	m := regexp.MustCompile(`(?m)^readonly ` + name + `=([0-9.]+)`).FindStringSubmatch(script)
	if m == nil {
		t.Fatalf("ruralzd-handover has no readonly %s", name)
	}
	return m[1]
}

func atoi(t *testing.T, s string) int {
	t.Helper()
	n, err := strconv.Atoi(s)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// drainExitBound is the 30 s exit bound after SIGTERM (target) of
// docs/operations/02-zero-downtime-upgrades-and-hot-reload.md, "Drain
// timeline defaults", which TimeoutStopSec must exceed.
const drainExitBound = 30

// TestSystemdUnit: Type=notify with NotifyAccess=all; the data directory
// /var/lib/ruralz; ExecReload runs the helper on the replaced binary;
// TimeoutStopSec=40 above the Drain exit bound; WatchdogSec=30s, which
// ruralzd answers with WATCHDOG=1; reloads, which share the start timeout,
// outlast the helper; both processes of a handover get the stop signal; a
// crash, SIGKILL or watchdog kill restarts the Node; LimitNOFILE=65536,
// above the connection ceilings (docs/architecture/03-data-plane.md
// "Bounded resources").
func TestSystemdUnit(t *testing.T) {
	u := unitFile(t, readRepo(t, "deploy/systemd/ruralzd.service"))
	s := u["Service"]
	want := map[string]string{
		"Type": "notify", "NotifyAccess": "all", "User": "ruralz", "Group": "ruralz",
		"StateDirectory": "ruralz", "StateDirectoryMode": "0700",
		"EnvironmentFile": "/etc/ruralzd/ruralzd.env",
		"ExecStart":       "/usr/local/bin/ruralzd",
		"ExecReload":      "/usr/local/bin/ruralzd-handover /usr/local/bin/ruralzd",
		"TimeoutStopSec":  "40", "KillMode": "control-group", "KillSignal": "SIGTERM", "Restart": "on-failure",
		"WatchdogSec": "30s", "LimitNOFILE": "65536",
	}
	for k, v := range want {
		if !slices.Equal(s[k], []string{v}) {
			t.Errorf("Service %s = %q, want %q", k, s[k], v)
		}
	}
	if dataDir, ok := envValue(s, setting.EnvDataDir); !ok || dataDir != setting.DefaultDataDir || dataDir != "/var/lib/"+s["StateDirectory"][0] {
		t.Errorf("RURALZ_DATA_DIR = %q, want the StateDirectory %s", dataDir, setting.DefaultDataDir)
	}
	if stop := atoi(t, s["TimeoutStopSec"][0]); stop <= drainExitBound {
		t.Errorf("TimeoutStopSec %d does not exceed the %d s Drain exit bound", stop, drainExitBound)
	}
	helper := readRepo(t, "deploy/systemd/ruralzd-handover")
	wait := atoi(t, helperConstant(t, helper, "default_timeout")) + atoi(t, helperConstant(t, helper, "stop_grace"))
	if start := atoi(t, s["TimeoutStartSec"][0]); start <= wait {
		t.Errorf("TimeoutStartSec %d does not exceed the helper's %d s wait and stop grace", start, wait)
	}
	if !slices.Equal(u["Install"]["WantedBy"], []string{"multi-user.target"}) {
		t.Errorf("WantedBy = %q", u["Install"]["WantedBy"])
	}
}

// replicaStopBound is how long a stopping leader may take, in seconds
// (target): a leadership transfer (controlstore.TransferWait) and then 5 s
// to close its ports (docs/architecture/04-control-plane-and-gitops.md,
// "Leadership transfer"), which TimeoutStopSec must exceed.
const replicaStopBound = int(controlstore.TransferWait/time.Second) + 5

// TestControlUnit: Type=notify, its messages from the main process alone; a
// user and a data directory of its own, so a Node on the same host reads
// neither the Control Store nor its keys; the process configuration,
// EnvironmentFile and admin token under /etc/ruralz-control; ExecReload
// sends the SIGHUP that reads the process configuration again;
// TimeoutStopSec above a leader's hand-over; WatchdogSec=30s, which
// ruralz-control answers with WATCHDOG=1; a crash, SIGKILL or watchdog kill
// restarts the replica; and no capability, since every port is above 1023.
func TestControlUnit(t *testing.T) {
	u := unitFile(t, readRepo(t, "deploy/systemd/ruralz-control.service"))
	s := u["Service"]
	want := map[string]string{
		"Type": "notify", "User": "ruralz-control", "Group": "ruralz-control",
		"StateDirectory": "ruralz-control", "StateDirectoryMode": "0700",
		"EnvironmentFile": "/etc/ruralz-control/ruralz-control.env",
		"ExecStart":       "/usr/local/bin/ruralz-control",
		"ExecReload":      "/bin/kill -HUP $MAINPID",
		"TimeoutStartSec": "90", "KillMode": "control-group", "KillSignal": "SIGTERM", "Restart": "on-failure",
		"WatchdogSec": "30s", "LimitNOFILE": "65536", "CapabilityBoundingSet": "", "NoNewPrivileges": "yes",
		"ProtectSystem": "strict", "UMask": "0077",
	}
	for k, v := range want {
		if !slices.Equal(s[k], []string{v}) {
			t.Errorf("Service %s = %q, want %q", k, s[k], v)
		}
	}
	for _, k := range []string{"NotifyAccess", "AmbientCapabilities"} {
		if v, ok := s[k]; ok {
			t.Errorf("Service %s = %q, want none", k, v)
		}
	}
	for name, value := range map[string]string{
		control.EnvDataDir:        "/var/lib/" + s["StateDirectory"][0],
		control.EnvConfig:         "/etc/ruralz-control/ruralz-control.yaml",
		setting.EnvAdminTokenFile: "/etc/ruralz-control/admin-token",
	} {
		if got, ok := envValue(s, name); !ok || got != value {
			t.Errorf("%s = %q, want %q", name, got, value)
		}
	}
	if stop := atoi(t, s["TimeoutStopSec"][0]); stop <= replicaStopBound {
		t.Errorf("TimeoutStopSec %d does not exceed the %d s a leader's stop may take", stop, replicaStopBound)
	}
	if !slices.Equal(u["Install"]["WantedBy"], []string{"multi-user.target"}) {
		t.Errorf("WantedBy = %q", u["Install"]["WantedBy"])
	}
	node := unitFile(t, readRepo(t, "deploy/systemd/ruralzd.service"))["Service"]
	for _, k := range []string{"User", "Group", "StateDirectory"} {
		if slices.Equal(node[k], s[k]) {
			t.Errorf("both units have %s = %q", k, s[k])
		}
	}
}

// TestSystemdAdminToken: the admin token is a file outside
// RURALZ_SECRET_ROOT, which a Node refuses to start with, and never a
// systemd credential: systemd hides credentials from ExecReload=
// processes, mounting an inaccessible directory over /run/credentials, so
// a handover successor could not read the token, would refuse to start
// and every reload would fail.
func TestSystemdAdminToken(t *testing.T) {
	s := unitFile(t, readRepo(t, "deploy/systemd/ruralzd.service"))["Service"]
	for k, v := range s {
		if strings.Contains(k, "Credential") {
			t.Errorf("Service %s = %q: an ExecReload= process cannot read credentials", k, v)
		}
	}
	tokenFile, ok := envValue(s, setting.EnvAdminTokenFile)
	if !ok || tokenFile != "/etc/ruralzd/admin-token" { //nolint:gosec // G101: a file path, not a credential.
		t.Errorf("RURALZ_ADMIN_TOKEN_FILE = %q, want /etc/ruralzd/admin-token", tokenFile)
	}
	if !path.IsAbs(tokenFile) || tokenFile == setting.DefaultSecretRoot || strings.HasPrefix(tokenFile, setting.DefaultSecretRoot+"/") ||
		strings.HasPrefix(tokenFile, "/run/credentials/") {
		t.Errorf("%s is not an absolute path outside RURALZ_SECRET_ROOT %s and the credentials directory", tokenFile, setting.DefaultSecretRoot)
	}
}

// envFile parses an example EnvironmentFile: the settings it names, set or
// commented out, and the values it sets. Every other line is a comment.
func envFile(t *testing.T, name string) (named []string, set map[string]string) {
	t.Helper()
	line := regexp.MustCompile(`^(#?)(RURALZ_[A-Z0-9_]+)=(.*)$`)
	set = map[string]string{}
	for _, l := range strings.Split(readRepo(t, "deploy/systemd/"+name), "\n") {
		m := line.FindStringSubmatch(l)
		if m == nil {
			if l != "" && !strings.HasPrefix(l, "#") {
				t.Errorf("%s: line %q is neither NAME=value nor a comment", name, l)
			}
			continue
		}
		named = append(named, m[2])
		if m[1] == "" {
			set[m[2]] = m[3]
		}
	}
	slices.Sort(named)
	return slices.Compact(named), set
}

// processSettings returns the names of the "Process settings" table of
// docs/_meta/foundation-pack.md, section 2, sorted.
func processSettings(t *testing.T) []string {
	t.Helper()
	_, table, ok := strings.Cut(readRepo(t, "docs/_meta/foundation-pack.md"), "\n| Setting | Meaning |\n|---|---|\n")
	if !ok {
		t.Fatal("foundation pack section 2 has no process settings table")
	}
	table, _, _ = strings.Cut(table, "\n\n")
	name := regexp.MustCompile("`(RURALZ_[A-Z0-9_]+)`")
	var out []string
	for row := range strings.SplitSeq(table, "\n") {
		cell, _, _ := strings.Cut(strings.TrimPrefix(row, "|"), "|")
		for _, m := range name.FindAllStringSubmatch(cell, -1) {
			out = append(out, m[1])
		}
	}
	slices.Sort(out)
	return out
}

// TestSystemdEnvFile: the example EnvironmentFile sets RURALZ_CONFIG to a
// Bundle directory and names every process setting a Node on a VM may need,
// so a setting added to foundation pack section 2 is added here too; never
// one the unit sets itself.
func TestSystemdEnvFile(t *testing.T) {
	named, set := envFile(t, "ruralzd.env")
	without := []string{
		setting.EnvDataDir, setting.EnvAdminTokenFile, // the unit sets them
		"RURALZ_ADMIN_URL",      // read by the CLI only
		control.EnvAdvertise,    // read by ruralz-control only
		setting.EnvBindLoopback, // for development: ruralz dev run sets it
		setting.EnvTestMessages, // for the Node of ruralz test run, which sets it
	}
	want := slices.DeleteFunc(processSettings(t), func(s string) bool { return slices.Contains(without, s) })
	if !slices.Equal(named, want) {
		t.Errorf("ruralzd.env names\n%q, want\n%q", named, want)
	}
	if set[setting.EnvConfig] == "" || !path.IsAbs(set[setting.EnvConfig]) {
		t.Errorf("RURALZ_CONFIG = %q, want an absolute directory", set[setting.EnvConfig])
	}
}

// TestControlEnvFile: the example EnvironmentFile of a replica sets its
// peer address and names the settings of ruralz-control the unit does not
// set itself.
func TestControlEnvFile(t *testing.T) {
	named, set := envFile(t, "ruralz-control.env")
	want := []string{setting.EnvAdminMetricsTokenFile, setting.EnvAdminTLSDir, control.EnvAdvertise, control.EnvLogLevel}
	if !slices.Equal(named, want) {
		t.Errorf("ruralz-control.env names %q, want %q", named, want)
	}
	if _, port, err := net.SplitHostPort(set[control.EnvAdvertise]); err != nil || port != "8092" {
		t.Errorf("RURALZ_ADVERTISE = %q, want HOST:8092", set[control.EnvAdvertise])
	}
}

// TestSystemdFiles: deploy/systemd/ holds exactly the files the T5 tables
// list and the linux archives of each binary ship, the sysusers.d entries
// included.
func TestSystemdFiles(t *testing.T) {
	entries, err := os.ReadDir(filepath.Join(repoRoot(), "deploy", "systemd"))
	if err != nil {
		t.Fatal(err)
	}
	var names, want []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	doc := readRepo(t, "docs/operations/01-deployment-topologies.md")
	for _, binary := range serviceBinaries() {
		for _, name := range systemdFiles(binary) {
			want = append(want, name)
			if !regexp.MustCompile("(?m)^\\| (`[^`]+`, )*`" + regexp.QuoteMeta(name) + "`(, `[^`]+`)* \\|").MatchString(doc) {
				t.Errorf("no T5 table lists %s", name)
			}
		}
	}
	slices.Sort(want)
	if !slices.Equal(names, want) {
		t.Errorf("deploy/systemd holds %q, want %q", names, want)
	}
}

// sysusersFields splits a sysusers.d line into fields, a double-quoted
// field keeping its spaces.
func sysusersFields(line string) []string {
	var out []string
	for line = strings.TrimSpace(line); line != ""; line = strings.TrimSpace(line) {
		if strings.HasPrefix(line, `"`) {
			end := strings.Index(line[1:], `"`)
			if end < 0 {
				return append(out, line)
			}
			out = append(out, line[1:end+1])
			line = line[end+2:]
			continue
		}
		f, rest, _ := strings.Cut(line, " ")
		out = append(out, f)
		line = rest
	}
	return out
}

// TestSystemdSysusers: each sysusers.d entry creates the system user (and
// its group) its unit runs as, with an automatic system ID, the data
// directory as home and the default no-login shell.
func TestSystemdSysusers(t *testing.T) {
	for _, binary := range serviceBinaries() {
		t.Run(binary, func(t *testing.T) {
			var entries [][]string
			for _, l := range strings.Split(readRepo(t, "deploy/systemd/"+binary+".sysusers"), "\n") {
				if l = strings.TrimSpace(l); l != "" && !strings.HasPrefix(l, "#") {
					entries = append(entries, sysusersFields(l))
				}
			}
			if len(entries) != 1 {
				t.Fatalf("entries = %q, want one user", entries)
			}
			unit := unitFile(t, readRepo(t, "deploy/systemd/"+binary+".service"))["Service"]
			dataDir, _ := envValue(unit, setting.EnvDataDir)
			f := entries[0]
			if len(f) != 5 || f[0] != "u" || f[2] != "-" || f[3] == "" || f[4] != dataDir {
				t.Fatalf("entry %q, want u <name> - \"<description>\" %s", f, dataDir)
			}
			if !slices.Equal(unit["User"], []string{f[1]}) || !slices.Equal(unit["Group"], []string{f[1]}) {
				t.Errorf("entry creates %q, but the unit runs as %q:%q", f[1], unit["User"], unit["Group"])
			}
		})
	}
}

// TestSysctlConf: 99-ruralzd.conf sets net.ipv4.tcp_migrate_req = 1, the
// largest socket buffers to the 7 MiB of an HTTP/3 listener's UDP sockets, and
// nothing else.
func TestSysctlConf(t *testing.T) {
	var settings []string
	for _, l := range strings.Split(readRepo(t, "deploy/systemd/99-ruralzd.conf"), "\n") {
		if l = strings.TrimSpace(l); l != "" && !strings.HasPrefix(l, "#") {
			settings = append(settings, l)
		}
	}
	buffer := strconv.Itoa(7 << 20)
	want := []string{"net.ipv4.tcp_migrate_req = 1", "net.core.rmem_max = " + buffer, "net.core.wmem_max = " + buffer}
	if !slices.Equal(settings, want) {
		t.Errorf("sysctl settings = %q, want %q", settings, want)
	}
}

// TestHandoverHelperDefaults: the helper waits 75 s (target) by default,
// in polls whose count matches their interval, and checks one argument
// or two.
func TestHandoverHelperDefaults(t *testing.T) {
	h := readRepo(t, "deploy/systemd/ruralzd-handover")
	if !strings.HasPrefix(h, "#!/usr/bin/env bash\n") || !strings.Contains(h, "set -euo pipefail\n") {
		t.Error("the helper is not a strict bash script")
	}
	if got := helperConstant(t, h, "default_timeout"); got != "75" {
		t.Errorf("default_timeout = %s, want 75", got)
	}
	interval, err := strconv.ParseFloat(helperConstant(t, h, "poll_interval"), 64)
	if err != nil || interval <= 0 {
		t.Fatalf("poll_interval: %v", err)
	}
	if per := atoi(t, helperConstant(t, h, "polls_per_second")); float64(per)*interval != 1 {
		t.Errorf("polls_per_second %d times poll_interval %v is not one second", per, interval)
	}
	if !strings.Contains(h, `holder=${RURALZ_DATA_DIR:-`+setting.DefaultDataDir+`}/holder.json`) {
		t.Error("the helper does not read holder.json in RURALZ_DATA_DIR or its default")
	}
}

// dockerInstruction is one Dockerfile instruction with continuations
// joined.
type dockerInstruction struct {
	Cmd, Args string
}

// dockerfile parses the instructions of a Dockerfile.
func dockerfile(t *testing.T, text string) []dockerInstruction {
	t.Helper()
	var out []dockerInstruction
	var cur strings.Builder
	for _, l := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(l)
		if cur.Len() == 0 && (trimmed == "" || strings.HasPrefix(trimmed, "#")) {
			continue
		}
		if strings.HasSuffix(trimmed, `\`) {
			cur.WriteString(strings.TrimSuffix(trimmed, `\`) + " ")
			continue
		}
		cur.WriteString(trimmed)
		cmd, args, _ := strings.Cut(cur.String(), " ")
		out = append(out, dockerInstruction{Cmd: cmd, Args: strings.TrimSpace(args)})
		cur.Reset()
	}
	return out
}

// dockerCopy is one COPY instruction.
type dockerCopy struct {
	From, Chmod, Chown, Src, Dst string
}

func parseCopy(t *testing.T, args string) dockerCopy {
	t.Helper()
	var c dockerCopy
	f := strings.Fields(args)
	for len(f) > 0 && strings.HasPrefix(f[0], "--") {
		k, v, _ := strings.Cut(strings.TrimPrefix(f[0], "--"), "=")
		switch k {
		case "from":
			c.From = v
		case "chmod":
			c.Chmod = v
		case "chown":
			c.Chown = v
		default:
			t.Fatalf("COPY flag --%s", k)
		}
		f = f[1:]
	}
	if len(f) != 2 {
		t.Fatalf("COPY %q has not one source and one destination", args)
	}
	c.Src, c.Dst = f[0], f[1]
	return c
}

// dockerStages returns the instructions of each final stage, FROM scratch
// AS <image>, by image.
func dockerStages(t *testing.T, text string) map[string][]dockerInstruction {
	t.Helper()
	out := map[string][]dockerInstruction{}
	stage := ""
	for _, in := range dockerfile(t, text) {
		if in.Cmd == "FROM" {
			stage, _ = strings.CutPrefix(in.Args, "scratch AS ")
			if stage == in.Args {
				stage = ""
			}
			continue
		}
		if stage != "" {
			out[stage] = append(out[stage], in)
		}
	}
	return out
}

// TestDockerfile: one empty final base per image of the release, named as
// its build target, running released binaries as user 65532; from the
// digest-pinned golang:1.27.5-bookworm stage of the tech stack's CI
// tooling row, named on a literal FROM line that Dependabot's docker
// updates move, only the CA bundle, the entrypoint's composed
// THIRD_PARTY_LICENSES, the LICENSE that stage writes anew and the empty
// data directory enter an image; each binary's legal files sit under
// /usr/share/doc/<binary>/. From the build context a final stage copies
// only files of dist/, which the release writes after the commit.
func TestDockerfile(t *testing.T) {
	text := readRepo(t, "deploy/container/Dockerfile")
	row := regexp.MustCompile("\\| `(golang:[^`]+)` image \\| Digest pinned in `deploy/container/Dockerfile`").
		FindStringSubmatch(readRepo(t, "docs/engineering/01-tech-stack-and-libraries.md"))
	if row == nil {
		t.Fatal("the tech stack CI tooling table has no golang image row")
	}
	certs := regexp.MustCompile(`^--platform=\$BUILDPLATFORM ` + regexp.QuoteMeta(row[1]) + `@sha256:[0-9a-f]{64} AS certs$`)
	var froms, want []string
	for _, in := range dockerfile(t, text) {
		if in.Cmd == "FROM" {
			froms = append(froms, in.Args)
		}
	}
	for _, img := range images("0.1.0") {
		want = append(want, "scratch AS "+img.Target)
	}
	if len(froms) == 0 || !certs.MatchString(froms[0]) || !slices.Equal(froms[1:], want) {
		t.Fatalf("FROM lines %q, want --platform=$BUILDPLATFORM %s@sha256:<digest> AS certs, then %q", froms, row[1], want)
	}
	stages := dockerStages(t, text)
	for _, spec := range imageSpecs() {
		t.Run(spec.Name, func(t *testing.T) { checkFinalStage(t, spec, stages[spec.Name]) })
	}
}

// checkFinalStage holds the instructions of one image's final stage to its
// imageSpec.
func checkFinalStage(t *testing.T, spec imageSpec, stage []dockerInstruction) {
	t.Helper()
	copies := map[string]dockerCopy{}
	var user, entrypoint string
	var exposed []string
	for _, in := range stage {
		switch in.Cmd {
		case "RUN", "ADD", "CMD", "HEALTHCHECK":
			t.Errorf("the final stage has %s: nothing runs in the image build", in.Cmd)
		case "COPY":
			c := parseCopy(t, in.Args)
			if _, twice := copies[c.Dst]; twice {
				t.Errorf("two COPY instructions write %s", c.Dst)
			}
			copies[c.Dst] = c
		case "USER":
			user = in.Args
		case "ENTRYPOINT":
			entrypoint = in.Args
		case "EXPOSE":
			exposed = strings.Fields(in.Args)
		}
	}
	wantCopies := map[string]dockerCopy{
		"/":           {From: "certs", Src: "/work/dirs/" + spec.Name + "/"},
		imageCABundle: {From: "certs", Chmod: "0644", Src: "/work/ca-certificates.crt"},
		"/var/lib/":   {From: "certs", Chown: "65532:65532", Src: "/work/varlib/"},
	}
	for i, binary := range spec.Binaries {
		notices := "dist/notices/" + binary + "_linux_${TARGETARCH}/"
		wantCopies[imageBinary(binary)] = dockerCopy{Chmod: "0755", Src: "dist/linux_${TARGETARCH}/" + binary}
		wantCopies[imageDoc(binary, licenseMember)] = dockerCopy{From: "certs", Chmod: "0644", Src: "/work/LICENSE"}
		wantCopies[imageDoc(binary, noticeMember)] = dockerCopy{Chmod: "0644", Src: notices + "NOTICE"}
		third := dockerCopy{Chmod: "0644", Src: notices + "THIRD_PARTY_LICENSES"}
		if i == 0 {
			third = dockerCopy{From: "certs", Chmod: "0644", Src: "/work/licenses/" + binary}
		}
		wantCopies[imageDoc(binary, thirdPartyMember)] = third
	}
	for dst, w := range wantCopies {
		w.Dst = dst
		if copies[dst] != w {
			t.Errorf("COPY to %s = %+v, want %+v", dst, copies[dst], w)
		}
	}
	if len(copies) != len(wantCopies) {
		t.Errorf("the final stage copies %d paths, want %d", len(copies), len(wantCopies))
	}
	if want := `["` + imageBinary(spec.Binaries[0]) + `"]`; user != imageUser || entrypoint != want {
		t.Errorf("USER %q ENTRYPOINT %q, want %s and %s", user, entrypoint, imageUser, want)
	}
	if !slices.Equal(exposed, spec.Ports) {
		t.Errorf("EXPOSE %q, want %q", exposed, spec.Ports)
	}
}

// TestImagePortsAndDataDirectory: the images expose the ports the binaries
// bind (docs/_meta/foundation-pack.md section 2), and their data directory
// is the default RURALZ_DATA_DIR of both.
func TestImagePortsAndDataDirectory(t *testing.T) {
	tcp := func(ports ...int) []string {
		var out []string
		for _, p := range ports {
			out = append(out, strconv.Itoa(p)+"/tcp")
		}
		slices.Sort(out)
		return out
	}
	if got, want := imageSpecNamed(t, "ruralz-control").Ports, tcp(control.PortAPI, control.PortStream, control.PortPeer, control.PortWebhook, control.PortAdmin); !slices.Equal(got, want) {
		t.Errorf("the ruralz-control image exposes %q, want %q", got, want)
	}
	pack := readRepo(t, "docs/_meta/foundation-pack.md")
	row := regexp.MustCompile("(?m)^\\| Default ports \\| `ruralzd`: ([^\n]*?)`ruralz-control`: ([^\n]*)$").FindStringSubmatch(pack)
	if row == nil {
		t.Fatal("foundation pack section 2 has no Default ports row naming ruralzd and ruralz-control")
	}
	for i, name := range []string{"ruralzd", "ruralz-control"} {
		var want []string
		for _, m := range regexp.MustCompile(`\*\*(\d+)\*\*`).FindAllStringSubmatch(row[i+1], -1) {
			want = append(want, m[1]+"/tcp")
		}
		for _, m := range regexp.MustCompile(`\bUDP (\d+)\b`).FindAllStringSubmatch(row[i+1], -1) {
			want = append(want, m[1]+"/udp")
		}
		slices.Sort(want)
		if got := imageSpecNamed(t, name).Ports; !slices.Equal(got, want) {
			t.Errorf("the %s image exposes %q, but foundation pack section 2 names %q", name, got, want)
		}
	}
	for binary, dir := range map[string]string{"ruralzd": setting.DefaultDataDir, "ruralz-control": nodedir.DefaultRoot} {
		if dir != imageDataDir {
			t.Errorf("the images' data directory is %s, but the default RURALZ_DATA_DIR of %s is %s", imageDataDir, binary, dir)
		}
	}
}

// TestDockerfileMakesTheDirectoriesFirst: each final stage's first COPY
// brings the image's directories from the certs stage's /work/dirs/<image>,
// made 0755 there, and every later COPY goes into one of them, which are
// all the directories the audit admits. BuildKit gives a directory a COPY
// creates that COPY's --chmod mode and --chown owner, so copying a 0644
// file into a missing directory would leave the directory untraversable for
// user 65532.
func TestDockerfileMakesTheDirectoriesFirst(t *testing.T) {
	text := readRepo(t, "deploy/container/Dockerfile")
	m := regexp.MustCompile(`mkdir -p((?: +\\?\n? *\S*/work/dirs/\S+)+);`).FindStringSubmatch(strings.ReplaceAll(text, "\\\n", ""))
	if m == nil || !strings.Contains(text, "chmod -R 0755 /work/dirs;") {
		t.Fatal("the certs stage does not make /work/dirs with mkdir -p and chmod -R 0755")
	}
	stages := dockerStages(t, text)
	made := strings.Fields(m[1])
	for _, spec := range imageSpecs() {
		dirs := map[string]bool{}
		for _, d := range made {
			if p, ok := strings.CutPrefix(d, "/work/dirs/"+spec.Name+"/"); ok {
				for p = "/" + p; p != "/"; p = path.Dir(p) {
					dirs[p] = true
				}
			}
		}
		var copies []dockerCopy
		for _, in := range stages[spec.Name] {
			if in.Cmd == "COPY" {
				copies = append(copies, parseCopy(t, in.Args))
			}
		}
		if want := (dockerCopy{From: "certs", Src: "/work/dirs/" + spec.Name + "/", Dst: "/"}); len(copies) == 0 || copies[0] != want {
			t.Fatalf("%s: the final stage's COPY instructions %+v, want %+v first", spec.Name, copies, want)
		}
		for _, c := range copies[1:] {
			if d := path.Dir(c.Dst); !dirs[strings.TrimSuffix(d, "/")] {
				t.Errorf("%s: COPY to %s creates %s, which /work/dirs/%s does not hold", spec.Name, c.Dst, d, spec.Name)
			}
		}
		files := slices.Collect(maps.Keys(wantedImageFiles(spec, nil, nil)))
		if want := ancestors(append(files, imageDataDir)); !maps.Equal(dirs, want) {
			t.Errorf("%s: /work/dirs/%s holds %v, want %v", spec.Name, spec.Name, slices.Sorted(maps.Keys(dirs)), slices.Sorted(maps.Keys(want)))
		}
	}
}

// TestDockerfileNotices: the certs stage appends the CA bundle's notice,
// with its MPL-2.0 source address in Debian's snapshot archive, which has
// every version of the package, to the THIRD_PARTY_LICENSES of every
// image's entrypoint under the same section rule, copies the CA bundle and
// the checkout's LICENSE anew, so their time is the build's and
// SOURCE_DATE_EPOCH clamps it, and makes the data directory owner-only.
func TestDockerfileNotices(t *testing.T) {
	text := readRepo(t, "deploy/container/Dockerfile")
	wants := []string{
		"'" + sectionRule + "'",
		"License: MPL-2.0 (certificate data)",
		"https://snapshot.debian.org/package/ca-certificates/%s/",
		"cat /usr/share/doc/ca-certificates/copyright",
		"cp /etc/ssl/certs/ca-certificates.crt /work/ca-certificates.crt;",
		"COPY LICENSE /work/checkout/LICENSE\n",
		"cp /work/checkout/LICENSE /work/LICENSE;",
		"install -d -m 0700 /work/varlib/ruralz",
	}
	var entrypoints []string
	for _, spec := range imageSpecs() {
		entrypoints = append(entrypoints, spec.Binaries[0])
		wants = append(wants, "COPY dist/notices/"+spec.Binaries[0]+"_linux_${TARGETARCH}/THIRD_PARTY_LICENSES /work/notices/"+spec.Name+"\n")
	}
	wants = append(wants, "for image in "+strings.Join(entrypoints, " ")+"; do", `cat "/work/notices/$image"`, `} > "/work/licenses/$image"`)
	for _, want := range wants {
		if !strings.Contains(text, want) {
			t.Errorf("Dockerfile lacks %q", want)
		}
	}
}

// TestComposedNotices runs the certs stage's shell with stand-ins for the
// base image's package database and files, so the text it appends is the
// notice the audit reads, for the entrypoint of every image, and neither
// the CA bundle nor LICENSE keeps the time of the file it is copied from.
func TestComposedNotices(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh not installed")
	}
	var script string
	for _, in := range dockerfile(t, readRepo(t, "deploy/container/Dockerfile")) {
		if in.Cmd == "RUN" {
			script = in.Args
		}
	}
	work := t.TempDir()
	writeFile(t, filepath.Join(work, "base", "copyright"), "This package was debianized.\n")
	writeFile(t, filepath.Join(work, "base", "ca-certificates.crt"), string(fixtureCABundle()))
	query := filepath.Join(work, "bin", "dpkg-query")
	writeFile(t, query, "#!/bin/sh\n[ \"$*\" = '--showformat=${Version} --show ca-certificates' ] || exit 3\nprintf '%s' '"+fixtureCAVersion+"'\n")
	if err := os.Chmod(query, 0o700); err != nil { //nolint:gosec // G302: a stand-in command of the test must be executable.
		t.Fatal(err)
	}
	for _, spec := range imageSpecs() {
		writeFile(t, filepath.Join(work, "root", "notices", spec.Name), "notices of "+spec.Binaries[0]+"\n")
	}
	writeFile(t, filepath.Join(work, "root", "checkout", licenseMember), "Apache License\n")
	old := time.Date(2001, 2, 3, 4, 5, 6, 0, time.UTC)
	for _, p := range []string{filepath.Join(work, "base", "ca-certificates.crt"), filepath.Join(work, "root", "checkout", licenseMember)} {
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}
	// The stage's own paths, moved below the test's directory.
	script = strings.NewReplacer(
		"cat /usr/share/doc/ca-certificates/copyright", "cat "+filepath.Join(work, "base", "copyright"),
		"cp /etc/ssl/certs/ca-certificates.crt", "cp "+filepath.Join(work, "base", "ca-certificates.crt"),
		"/work/", filepath.Join(work, "root")+"/", "/work;", filepath.Join(work, "root")+";",
	).Replace(script)
	cmd := exec.CommandContext(t.Context(), sh, "-c", script) //nolint:gosec // The Dockerfile's own RUN instruction.
	cmd.Env = []string{"PATH=" + filepath.Dir(query) + ":" + os.Getenv("PATH")}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("the certs stage: %v\n%s", err, out)
	}
	for _, spec := range imageSpecs() {
		data := readBack(t, filepath.Join(work, "root", "licenses", spec.Name))
		rest, found := bytes.CutPrefix(data, []byte("notices of "+spec.Binaries[0]+"\n"))
		m := caNotice().FindSubmatch(rest)
		if !found || m == nil || string(m[1]) != fixtureCAVersion || string(m[2]) != fixtureCAVersion || !strings.HasSuffix(string(rest), "This package was debianized.\n") {
			t.Errorf("%s: the composed THIRD_PARTY_LICENSES is not the binary's and the CA bundle's notice:\n%s", spec.Name, data)
		}
		for _, dir := range slices.Sorted(maps.Keys(ancestors(slices.Collect(maps.Keys(wantedImageFiles(spec, nil, nil)))))) {
			if info, err := os.Stat(filepath.Join(work, "root", "dirs", spec.Name, filepath.FromSlash(dir))); err != nil || info.Mode() != fs.ModeDir|0o755 {
				t.Errorf("%s: directory %s: %v %v, want mode 0755", spec.Name, dir, info, err)
			}
		}
	}
	for name, want := range map[string]string{licenseMember: "Apache License\n", "ca-certificates.crt": string(fixtureCABundle())} {
		p := filepath.Join(work, "root", name)
		if got := string(readBack(t, p)); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
		if info, err := os.Stat(p); err != nil || info.ModTime().Equal(old) {
			t.Errorf("%s keeps the time of its source, %v (%v)", name, old, err)
		}
	}
	if info, err := os.Stat(filepath.Join(work, "root", "varlib", "ruralz")); err != nil || info.Mode() != fs.ModeDir|0o700 {
		t.Errorf("the data directory: %v %v, want mode 0700", info, err)
	}
}

// ignored applies dockerignore patterns to a context path: the last
// pattern matching the path or one of its parent directories decides.
func ignored(patterns []string, p string) bool {
	excluded := false
	for _, pat := range patterns {
		include := strings.HasPrefix(pat, "!")
		pat = strings.TrimPrefix(pat, "!")
		matched := false
		for prefix := p; prefix != "."; prefix = path.Dir(prefix) {
			if ok, _ := path.Match(pat, prefix); ok {
				matched = true
				break
			}
		}
		if matched {
			excluded = !include
		}
	}
	return excluded
}

// TestDockerignore: the build context holds the COPY sources of both
// architectures and nothing else.
func TestDockerignore(t *testing.T) {
	var patterns []string
	for _, l := range strings.Split(readRepo(t, "deploy/container/Dockerfile.dockerignore"), "\n") {
		if l = strings.TrimSpace(l); l != "" && !strings.HasPrefix(l, "#") {
			patterns = append(patterns, l)
		}
	}
	var sources []string
	for _, in := range dockerfile(t, readRepo(t, "deploy/container/Dockerfile")) {
		if in.Cmd == "COPY" {
			if c := parseCopy(t, in.Args); c.From == "" {
				sources = append(sources, c.Src)
			}
		}
	}
	for _, arch := range []string{"amd64", "arm64"} {
		for _, src := range sources {
			if p := strings.ReplaceAll(src, "${TARGETARCH}", arch); ignored(patterns, p) {
				t.Errorf("COPY source %s is excluded from the build context", p)
			}
		}
	}
	for _, p := range []string{
		"go.mod", "bin/golangci-lint", "dist/darwin_arm64/ruralz-control", "dist/windows_amd64/ruralz.exe", "dist/linux_amd64/ruralzd-debug",
		"dist/notices/ruralz_darwin_arm64/NOTICE", ".git/config", "dist/release/SHA256SUMS",
		"dist/darwin_arm64/ruralz-control-kube", "dist/chart/index.json", "deploy/helm/Chart.yaml",
	} {
		if !ignored(patterns, p) {
			t.Errorf("%s enters the build context", p)
		}
	}
}
