// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package awspartition

import "testing"

// TestDomain: every partition's Regions get its own domain, the commercial
// one included for a Region of a partition nothing here names.
func TestDomain(t *testing.T) {
	for region, want := range map[string]string{
		"eu-central-1":   "amazonaws.com",
		"us-gov-west-1":  "amazonaws.com",
		"cn-north-1":     "amazonaws.com.cn",
		"eusc-de-east-1": "amazonaws.eu",
		"us-iso-east-1":  "c2s.ic.gov",
		"us-isob-east-1": "sc2s.sgov.gov",
		"us-isof-east-1": "csp.hci.ic.gov",
		"eu-isoe-west-1": "cloud.adc-e.uk",
		"":               "amazonaws.com",
	} {
		if got := Domain(region); got != want {
			t.Errorf("Domain(%q) = %q, want %q", region, got, want)
		}
	}
}
