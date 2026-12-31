// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package gateway

import (
	"bytes"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/config/schemaidx"
	"github.com/ravindu-rev/ruralz/internal/gateway/setting"
	controlv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/testkit/versions"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
	"github.com/ravindu-rev/ruralz/pkg/config/v1beta1"
)

// Nodes of two releases on the configuration apiVersions: one of milestone M2,
// which serves ruralz/v1alpha1 alone, and one of M3, which serves
// ruralz/v1beta1 with it (docs/architecture/02-configuration-model.md
// "Configuration versioning").

// hubLevel returns the schema level of ruralz/v1alpha1 this source holds, and
// levelOf that of any apiVersion.
func hubLevel(t *testing.T) uint32 { return levelOf(t, v1alpha1.APIVersion) }

func levelOf(t *testing.T, apiVersion string) uint32 {
	t.Helper()
	set, err := schemaidx.Embedded()
	if err != nil {
		t.Fatal(err)
	}
	idx, ok := set.Index(apiVersion)
	if !ok {
		t.Fatalf("no schema of %s", apiVersion)
	}
	return uint32(idx.Level()) //nolint:gosec // G115: a small count
}

// versionReleases returns what each release serves and the schema levels its
// Nodes advertise.
func versionReleases(t *testing.T) map[string]struct {
	serving milestone.Serving
	levels  map[string]uint32
} {
	t.Helper()
	level := hubLevel(t)
	return map[string]struct {
		serving milestone.Serving
		levels  map[string]uint32
	}{
		"a release of M2": {milestone.Serving{Release: 2}, map[string]uint32{v1alpha1.APIVersion: level}},
		"a release of M3": {milestone.Serving{Release: 3}, map[string]uint32{v1alpha1.APIVersion: level, v1beta1.APIVersion: levelOf(t, v1beta1.APIVersion)}},
	}
}

// in rewrites the Bundle of f in apiVersion.
func (f fixture) in(t *testing.T, apiVersion string) {
	t.Helper()
	b, err := os.ReadFile(f.bundle)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, f.bundle, versions.In(apiVersion, string(b)))
}

// TestRunReadsVersions runs a file-mode Node of each release on a Bundle in
// ruralz/v1beta1: the release that serves the apiVersion serves the Bundle, the
// other refuses it with RZ-CFG-007 and never gets ready.
func TestRunReadsVersions(t *testing.T) {
	up := upstreamServer(t)
	for name, b := range versionReleases(t) {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, up.Listener.Addr().String())
			f.in(t, v1beta1.APIVersion)
			n := startNode(t, f.env(map[string]string{setting.EnvDataDir: filepath.Join(t.TempDir(), "data")}), func(p *process) { p.serving = &b.serving })
			r := controlRig{t: t, f: f}
			if _, serves := b.levels[v1beta1.APIVersion]; serves {
				n.eventually("/readyz ready on the Bundle", r.ready)
				if !r.serves("/c") {
					t.Error("the Node does not serve the Bundle")
				}
				return
			}
			const finding = `"message":"apiVersion \"ruralz/v1beta1\" is not served by this release","hint":"served apiVersions: ruralz/v1alpha1"`
			n.eventually("every document to be refused", func() bool {
				return strings.Contains(n.logs.String(), `"code":"RZ-CFG-007","diagnostics":3`) && strings.Count(n.logs.String(), finding) == 3
			})
			if r.ready() {
				t.Error("a Node is ready on a Bundle it does not serve")
			}
		})
	}
}

// TestRunControlModeVersions runs a Control-mode Node of each release: it enrolls
// and says Hello with the schema level of each apiVersion the release serves, and
// runs a Revision whose Bundle was written in ruralz/v1beta1, which names no
// apiVersion. A Revision with a field above its level it refuses with
// RZ-CFG-024, a NACK that no retry changes, and serves on.
func TestRunControlModeVersions(t *testing.T) {
	for name, b := range versionReleases(t) {
		t.Run(name, func(t *testing.T) {
			r := newControlRig(t)
			r.f.in(t, v1alpha1.APIVersion)
			older := canonicalOf(t, r.f.bundle)
			r.f.in(t, v1beta1.APIVersion)
			content := validatedAs(t, r.f.bundle, &milestone.Serving{Release: 3}).Revision.Content
			if !bytes.Equal(content, older) {
				t.Fatalf("the Bundle in ruralz/v1beta1 renders\n%s\nwant\n%s", content, older)
			}
			env := r.f.env(map[string]string{setting.EnvConfig: "ruralz-control://" + r.Address, setting.EnvEnrollmentTokenFile: r.token})
			n := startNode(t, env, func(p *process) { p.serving = &b.serving })
			st := r.accept(n)
			if got := st.Hello.GetSchemaLevels(); !maps.Equal(got, b.levels) {
				t.Errorf("Hello advertises %v, want %v", got, b.levels)
			}
			if es := r.Enrollments(); len(es) != 1 || !maps.Equal(es[0].GetSchemaLevels(), b.levels) {
				t.Errorf("the EnrollRequests are %v, want one that advertises %v", es, b.levels)
			}
			r.deliver(st, content, "", false)
			n.eventually("/readyz ready on the Revision", r.ready)
			if !r.serves("/c") {
				t.Error("the Node does not serve the Revision")
			}

			newer := bytes.Replace(content, []byte(`"spec":{"admin":`), []byte(`"spec":{"aFieldOfLater":true,"admin":`), 1)
			if bytes.Equal(newer, content) {
				t.Fatalf("the Gateway's spec does not start with admin:\n%s", content)
			}
			st.Snapshot(t, newer, r.Deliver(t, revision.Sum(newer), "", nil))
			if nack := st.Nack(t); nack.GetCode() != "RZ-CFG-024" || nack.GetClass() != controlv1.NackClass_NACK_CLASS_DETERMINISTIC ||
				!strings.Contains(nack.GetDetail(), "spec.aFieldOfLater") {
				t.Errorf("the Nack is %v, want RZ-CFG-024 at the field", nack)
			}
			if code, _ := r.get("/c"); code != http.StatusOK {
				t.Errorf("GET /c = %d after the Nack, want the Revision before it", code)
			}
		})
	}
}
