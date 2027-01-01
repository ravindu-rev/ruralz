// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package bundle

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/config/pipeline"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/testkit/ociregistry"
	"github.com/ravindu-rev/ruralz/internal/testkit/unserved"
	"github.com/ravindu-rev/ruralz/internal/testkit/versions"
	"github.com/ravindu-rev/ruralz/pkg/config/v1beta1"
)

// Tests of the RZ-CFG-040 warnings of what the release of the CLI does not serve
// (docs/architecture/02-configuration-model.md "Diagnostics and source map").

// warningPipeline is the pipeline of a release of milestone M3, which does not
// serve what M4 delivers, whatever this release serves. It serves every
// apiVersion of this source and deprecates none, so that its warnings are those
// of RZ-CFG-040 alone.
var warningPipeline = sync.OnceValues(func() (*pipeline.Pipeline, error) {
	m3 := milestone.Serving{Release: 3}
	o, err := pipelineOptions(Options{Clock: clocktest.New(epoch()), Serving: &m3})
	if err != nil {
		return nil, err
	}
	o.Registry, o.Converters = unserved.Registry(m3), versions.All()
	return pipeline.New(o)
})

// eventsDoc is an Upstream that no Route reaches and that speaks Kafka, which
// milestone M4 delivers, on line 6.
const eventsDoc = `apiVersion: ruralz/v1beta1
kind: Upstream
metadata:
  name: events
spec:
  protocol: kafka
  endpoints:
    - address: kafka.internal:9092
`

// eventsLine is the warning of eventsDoc in events.yaml.
const eventsLine = `events.yaml:6:13 warning RZ-CFG-040 Upstream/events spec.protocol: protocol "kafka" is not served by this release (Planned (M4: Event publishing))`

// eventsBundle is simpleBundle with eventsDoc.
func eventsBundle() map[string]string {
	files := simpleBundle()
	files["events.yaml"] = eventsDoc
	return files
}

// without returns s less the lines given, failing the test unless s has each of
// them in their order.
func without(t *testing.T, s string, remove ...string) string {
	t.Helper()
	var rest []string
	for line := range strings.Lines(s) {
		if len(remove) > 0 && line == remove[0]+"\n" {
			remove = remove[1:]
			continue
		}
		rest = append(rest, line)
	}
	if len(remove) > 0 {
		t.Errorf("%q is not in\n%s", remove, s)
	}
	return strings.Join(rest, "")
}

// TestUnservedInEveryCommand: every command that renders a source Bundle gives
// the warning where it gives the others: validate and audit among their data,
// the others on standard error. The warning changes neither the exit code nor
// anything else that the command prints in a release that serves the feature.
func TestUnservedInEveryCommand(t *testing.T) {
	dir := writeBundle(t, eventsBundle())
	served := writeBundle(t, simpleBundle())
	rev := build(t, dir, "", "")
	dump := writeFile(t, "dump.json", string(dumpOf(t, rev, rev.Digest)))
	revision := writeFile(t, "revision.json", string(rev.Content))
	for _, tt := range []struct {
		name string
		args []string
		// data reports that the diagnostics are the command's data.
		data bool
		want []string
	}{
		{"validate", []string{"validate", dir}, true, []string{eventsLine}},
		{"audit", []string{"audit", dir}, true, []string{eventsLine}},
		{"build", []string{"build", dir}, false, []string{eventsLine}},
		{"render", []string{"render", dir}, false, []string{eventsLine}},
		{"render --effective", []string{"render", "--effective", "--route", "orders", dir}, false, []string{eventsLine}},
		{"export", []string{"export", "openapi", dir}, false, []string{eventsLine}},
		{"diff of two source Bundles", []string{"diff", dir, dir}, false, []string{"from: " + eventsLine, "to: " + eventsLine}},
		{"diff that adds the use", []string{"diff", served, dir}, false, []string{"to: " + eventsLine}},
		{"diff of a dump", []string{"diff", dump, dir}, false, []string{"to: " + eventsLine}},
		{"diff of a Revision", []string{"diff", dir, revision}, false, []string{"from: " + eventsLine}},
		{"diff of a dump and a Revision", []string{"diff", dump, revision}, false, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			args := append([]string{"bundle"}, tt.args...)
			got, silent := execute(t, optionsWith(warningPipeline), nil, args...), run(t, args...)
			if strings.Contains(silent.stdout+silent.stderr, "RZ-CFG-040") {
				t.Fatalf("a release that serves the feature warns:\n%s%s", silent.stdout, silent.stderr)
			}
			stdout, stderr := got.stdout, got.stderr
			if tt.data {
				stdout = without(t, stdout, tt.want...)
			} else {
				stderr = without(t, stderr, tt.want...)
			}
			result{code: got.code, stdout: stdout, stderr: stderr}.want(t, "beside the warnings, "+tt.name, silent.code, silent.stdout, silent.stderr)
		})
	}
}

// TestUnservedJSON: --output json holds the warning with its members, of
// validate and audit as an entry of the array, there with its code as the rule,
// and of build under diagnostics, and the exit code stays 0.
func TestUnservedJSON(t *testing.T) {
	type finding struct {
		Rule, Code, Severity, File, Message string
		Line, Column                        int
	}
	const message = `protocol "kafka" is not served by this release (Planned (M4: Event publishing))`
	dir := writeBundle(t, eventsBundle())
	o := optionsWith(warningPipeline)
	decode := func(verb string, to any) {
		t.Helper()
		r := execute(t, o, nil, "bundle", verb, "--output", "json", dir)
		r.wantCode(t, verb+" --output json", command.ExitOK)
		if err := json.Unmarshal([]byte(r.stdout), to); err != nil {
			t.Fatalf("%s --output json prints %q: %v", verb, r.stdout, err)
		}
	}
	var validated []finding
	decode("validate", &validated)
	var built struct {
		Digest      string
		Diagnostics []finding
	}
	decode("build", &built)
	want := finding{Code: "RZ-CFG-040", Severity: "warning", File: "events.yaml", Line: 6, Column: 13, Message: message}
	if !slices.Equal(validated, []finding{want}) || !slices.Equal(built.Diagnostics, []finding{want}) {
		t.Errorf("validate has %+v and build %+v, want %+v", validated, built.Diagnostics, want)
	}
	if built.Digest != build(t, dir, "", "").Digest.String() {
		t.Errorf("build has the digest %q, not that of a release that serves the feature", built.Digest)
	}
	var audited []finding
	decode("audit", &audited)
	if want.Rule, want.Code = want.Code, ""; !slices.Contains(audited, want) {
		t.Errorf("audit has %+v, want %+v among them", audited, want)
	}
}

// TestUnservedPerEnvironment: a run of every Environment warns in the one whose
// overlay uses the feature, naming it, and a run for one Environment names none.
func TestUnservedPerEnvironment(t *testing.T) {
	files := simpleBundle()
	files["overlays/prod/events.yaml"] = eventsDoc
	dir, envs := writeBundle(t, files), envFile(t)
	o := optionsWith(warningPipeline)
	const line = "overlays/prod/" + eventsLine
	execute(t, o, nil, "bundle", "validate", "--environments", envs, dir).
		want(t, "every Environment", command.ExitOK, line+" [environment=prod]\n", "")
	execute(t, o, nil, "bundle", "validate", "--environments", envs, "--env", "prod", dir).
		want(t, "--env prod", command.ExitOK, line+"\n", "")
	execute(t, o, nil, "bundle", "validate", "--environments", envs, "--env", "staging", dir).
		want(t, "--env staging", command.ExitOK, "", "")
}

// TestUnservedBesideAnError: a Bundle with an error exits 1 and has both
// findings.
func TestUnservedBesideAnError(t *testing.T) {
	files := typoBundle()
	files["events.yaml"] = eventsDoc
	execute(t, optionsWith(warningPipeline), nil, "bundle", "validate", writeBundle(t, files)).
		want(t, "validate", command.ExitNegative, eventsLine+"\n"+typoLine+"\n", "")
}

// TestUnservedConversion: a conversion to another apiVersion warns for the
// source and for what it writes, and finds the Revisions equal.
func TestUnservedConversion(t *testing.T) {
	dir, envs := writeBundle(t, filesIn(alpha, eventsBundle())), writeFile(t, "environments.yaml", alpha(environmentDoc("prod", " {}")))
	rev := buildWith(t, bothPipeline, dir, envs, "prod").Digest.Short()
	out := filepath.Join(t.TempDir(), "converted")
	const line = eventsLine + " [environment=prod]\n"
	execute(t, optionsWith(warningPipeline), nil, "bundle", "render", "--api-version", v1beta1.APIVersion, "--output-dir", out, "--environments", envs, dir).
		want(t, "convert", command.ExitOK, "prod: "+rev+" -> "+rev+" equal\n", "source: "+line+"converted: "+line)
}

// TestUnservedPush: a push to a registry prints the warning and publishes the
// Revision, which the Nodes of another release may serve.
func TestUnservedPush(t *testing.T) {
	f := newOCIFixture(t, ociregistry.Options{})
	f.opts.pipelineFunc = optionsWith(warningPipeline).pipelineFunc
	r := execute(t, f.opts, nil, f.args(writeBundle(t, eventsBundle()), "staging", "1")...)
	if r.code != command.ExitOK || r.stderr != eventsLine+"\n" || !strings.HasPrefix(r.stdout, f.ref("1")+"@sha256:") {
		t.Errorf("push = exit %d, stdout %q, stderr %q, want the warning and the reference", r.code, r.stdout, r.stderr)
	}
}

// TestUnservedByBuild: the build decides what it warns of: a release of
// milestone M2 warns of a Policy type that M3 delivers, and a preview build of
// this source, which serves the milestone in progress, does not.
func TestUnservedByBuild(t *testing.T) {
	files := simpleBundle()
	files["guard.yaml"] = policyDoc("guard", "ai.guardrail", "  config: {detectors: [{name: key, pattern: sk-key}]}\n")
	dir := writeBundle(t, filesIn(alpha, files))
	const line = `guard.yaml:6:9 warning RZ-CFG-040 Policy/guard spec.type: Policy type "ai.guardrail" is not served by this release (Planned (M3: AI gateway))`
	for _, tt := range []struct {
		name    string
		serving milestone.Serving
		want    int
	}{
		{"a release of milestone M2", milestone.Serving{Release: 2}, 1},
		{"a preview build", milestone.Preview(), 0},
	} {
		r := execute(t, Options{Clock: clocktest.New(epoch()), Serving: &tt.serving}, nil, "bundle", "validate", dir)
		if n := strings.Count(r.stdout, line+"\n"); r.code != command.ExitOK || n != tt.want || strings.Count(r.stdout, "RZ-CFG-040") != tt.want {
			t.Errorf("%s: validate = exit %d with\n%s\nwant %d warnings", tt.name, r.code, r.stdout, tt.want)
		}
	}
}
