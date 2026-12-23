// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package fleet

import "time"

// ObjectSet is the set of Kubernetes objects a CRD source took last: the
// Ref its Environments build, who changed it and when, committed before
// anything is built from it. A new leader that finds the same set takes no
// new one, so a change is audited once and its authors stand whatever is
// tried again.
type ObjectSet struct {
	Source Source `json:"source"`
	// At is when Ruralz Control took the set; Source.Time is the API
	// server's time of its newest change.
	At time.Time `json:"at"`
}

// ObjectSetKey returns the key of a namespace's ObjectSet, or with an
// empty name that of the cluster-scoped objects, which no namespace has:
// a namespace is a lower-case name.
func ObjectSetKey(namespace string) string {
	if namespace == "" {
		return "Cluster"
	}
	return namespace
}
