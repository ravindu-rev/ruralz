// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"errors"
	"strings"
	"testing"
)

// TestEnrollmentLimits: a number is every Cluster's, a mapping gives each
// Cluster its own, and an unset limit is the default.
func TestEnrollmentLimits(t *testing.T) {
	type want struct{ capA, capB, quotaA, quotaB int }
	for name, tc := range map[string]struct {
		in   string
		want want
	}{
		"unset":            {in: "", want: want{DefaultNodeCap, DefaultNodeCap, DefaultMintingQuota, DefaultMintingQuota}},
		"left empty":       {in: "enrollment:\n  nodeCap:\n", want: want{DefaultNodeCap, DefaultNodeCap, DefaultMintingQuota, DefaultMintingQuota}},
		"numbers":          {in: "enrollment:\n  nodeCap: 40\n  mintingQuota: 90\n", want: want{40, 40, 90, 90}},
		"a Cluster's own":  {in: "enrollment:\n  nodeCap:\n    clusters: {a: 5000}\n", want: want{5000, DefaultNodeCap, DefaultMintingQuota, DefaultMintingQuota}},
		"with a default":   {in: "enrollment:\n  mintingQuota:\n    default: 10\n    clusters:\n      b: 200\n", want: want{DefaultNodeCap, DefaultNodeCap, 10, 200}},
		"an empty mapping": {in: "enrollment:\n  mintingQuota: {}\n", want: want{DefaultNodeCap, DefaultNodeCap, DefaultMintingQuota, DefaultMintingQuota}},
	} {
		c, err := Parse(t.Context(), []byte("keyEncryptionKeyFile: /k\n"+tc.in), "c.yaml")
		if err != nil {
			t.Errorf("%s: Parse = %v", name, err)
			continue
		}
		if got := (want{c.NodeCap("a"), c.NodeCap("b"), c.MintingQuota("a"), c.MintingQuota("b")}); got != tc.want {
			t.Errorf("%s: limits = %+v, want %+v", name, got, tc.want)
		}
	}
}

// TestEnrollmentLimitsRefuse every value that is no limit.
func TestEnrollmentLimitsRefuse(t *testing.T) {
	for name, tc := range map[string]struct{ in, want string }{
		"zero":                   {in: "nodeCap: 0", want: "0 is not a whole number of at least 1"},
		"a negative number":      {in: "mintingQuota: -3", want: "-3 is not a whole number of at least 1"},
		"a fraction":             {in: "nodeCap: 1.5", want: "1.5 is not a whole number"},
		"a word":                 {in: "nodeCap: many", want: `"many" is not a whole number`},
		"an unknown key":         {in: "nodeCap: {default: 3, prod-eu: 4}", want: `unknown field "prod-eu"`},
		"a zero default":         {in: "nodeCap: {default: 0}", want: "default 0 is not a whole number"},
		"a Cluster without one":  {in: "nodeCap: {clusters: {prod-eu: null}}", want: "prod-eu null is not a whole number"},
		"no Cluster name":        {in: "nodeCap: {clusters: {Prod_EU: 4}}", want: `"Prod_EU" is not a Cluster name`},
		"a name with a dot":      {in: "nodeCap: {clusters: {prod.eu: 4}}", want: `"prod.eu" is not a Cluster name`},
		"a name over 63 letters": {in: "mintingQuota: {clusters: {" + strings.Repeat("a", 64) + ": 4}}", want: "is not a Cluster name"},
		"a list":                 {in: "mintingQuota: [1]", want: "is not a whole number"},
		"clusters not a mapping": {in: "mintingQuota: {clusters: 4}", want: "clusters"},
	} {
		_, err := Parse(t.Context(), []byte("keyEncryptionKeyFile: /k\nenrollment: {"+tc.in+"}\n"), "c.yaml")
		if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: Parse = %v, want ErrInvalid naming %q", name, err, tc.want)
		}
	}
}
