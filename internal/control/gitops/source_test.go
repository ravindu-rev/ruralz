// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"fmt"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/control/config"
)

// TestSources shows every tracked branch with the directories Environments
// build from, whether an entry binds them or they are left to the default
// Bundle, and the state of its last fetch.
func TestSources(t *testing.T) {
	r := newRig(t)
	show := func() string {
		t.Helper()
		all, err := r.Sources()
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, s := range all {
			line := strings.TrimPrefix(s.URL, r.server.URL("")) + "#" + s.Branch
			if s.Control {
				line += " control"
			}
			for _, b := range s.Bundles {
				line += fmt.Sprintf(" %s=%s", b.Directory, strings.Join(b.Environments, ","))
			}
			if s.Commit != "" {
				line += " at " + s.Commit
			}
			out = append(out, strings.TrimSpace(line+" "+s.Code))
		}
		return strings.Join(out, "; ")
	}
	if got, want := show(), "shop#main control"; got != want {
		t.Errorf("before the first fetch: %s, want %s", got, want)
	}
	first := r.commit(t, "first", shop(map[string]string{"apps/pay/ruralz.yaml": gatewayDoc, environments: devDoc + "---\n" + prodDoc + "---\n" + paymentsDoc}))
	none := r.repository(t, "none")
	r.cfg.Git.Bundles = []config.GitBundle{
		{Repository: r.cfg.Git.Repository, Directory: "apps/pay", Environments: []string{"payments"}},
		{Repository: none, Directory: ".", Environments: []string{"qa", "lab"}},
	}
	r.cfg.CRD.Bindings = []config.CRDBinding{{Namespace: "shop", Environment: "dev"}}
	r.lead(t)
	r.built(t, "prod", first)
	r.until(t, "the record of the failed fetch", func() bool {
		g, _ := r.source(t, none.URL)
		return g.Code != ""
	})
	if got, want := show(), "shop#main control apps/pay=payments bundle=prod at "+first+"; none#main .=lab,qa RZ-CP-011"; got != want {
		t.Errorf("Sources = %s, want %s", got, want)
	}
	r.halt()
	r.cfg = &config.Config{}
	if got := show(); got != "" {
		t.Errorf("without git.url: %s", got)
	}
}
