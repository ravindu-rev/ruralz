// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package awspartition names the DNS domain under which AWS serves the
// Regions of a partition, so every regional endpoint the Node builds, such
// as that of AWS STS or of Bedrock, reaches the partition its Region is in.
package awspartition

import "strings"

// Domain returns the DNS domain of the regional AWS endpoints of region:
// amazonaws.com for the commercial and GovCloud Regions, amazonaws.com.cn
// for China, amazonaws.eu for the European Sovereign Cloud, and the
// isolated partitions' own.
func Domain(region string) string {
	switch {
	case strings.HasPrefix(region, "cn-"):
		return "amazonaws.com.cn"
	case strings.HasPrefix(region, "eusc-"):
		return "amazonaws.eu"
	case strings.HasPrefix(region, "us-isob-"):
		return "sc2s.sgov.gov"
	case strings.HasPrefix(region, "us-isof-"):
		return "csp.hci.ic.gov"
	case strings.HasPrefix(region, "us-iso-"):
		return "c2s.ic.gov"
	case strings.HasPrefix(region, "eu-isoe-"):
		return "cloud.adc-e.uk"
	default:
		return "amazonaws.com"
	}
}
