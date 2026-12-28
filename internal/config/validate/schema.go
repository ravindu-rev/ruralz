// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package validate

import (
	"encoding/json"
	"fmt"

	"github.com/ravindu-rev/ruralz/internal/config/schemaidx"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// GatewayDefault returns the default of the integer or byte size field at path
// below spec of the Gateway in the hub schema idx, its only source, for a
// Bundle whose Gateway leaves the object that holds the field out: stage G
// fills defaults in only within objects that are present.
func GatewayDefault(idx *schemaidx.Index, path ...string) (int64, error) {
	spec, ok := idx.Spec(string(v1alpha1.KindGateway))
	if !ok {
		return 0, fmt.Errorf("the hub schema has no %s", v1alpha1.KindGateway)
	}
	return defaultInt(spec, path...)
}

// gatewayDefaults reads, from the hub schema, the defaults of the Gateway
// fields stage H compares against: admin.port and, of limits,
// maxCompositionSteps, maxResponseBodyBytes, maxBufferedBytes and
// maxChunkBytes. The schema is their only source, so a changed default needs
// no code change here.
func gatewayDefaults(idx *schemaidx.Index) (schemaDefaults, error) {
	var d schemaDefaults
	for _, f := range []struct {
		to   *int64
		path []string
	}{
		{&d.adminPort, []string{"admin", "port"}},
		{&d.maxSteps, []string{"limits", "maxCompositionSteps"}},
		{&d.maxResponse, []string{"limits", "maxResponseBodyBytes"}},
		{&d.maxBuffered, []string{"limits", "maxBufferedBytes"}},
		{&d.maxChunk, []string{"limits", "maxChunkBytes"}},
	} {
		v, err := GatewayDefault(idx, f.path...)
		if err != nil {
			return schemaDefaults{}, err
		}
		*f.to = v
	}
	return d, nil
}

// defaultInt returns the integer default of the member path below n: a
// number, or a byte size quantity string.
func defaultInt(n *schemaidx.Node, path ...string) (int64, error) {
	cur := n
	for _, name := range path {
		next, ok := cur.Property(name)
		if !ok {
			return 0, fmt.Errorf("the hub schema has no Gateway spec member %v", path)
		}
		cur = next
	}
	v, ok := cur.Default()
	if !ok {
		return 0, fmt.Errorf("the hub schema gives Gateway spec member %v no default", path)
	}
	switch t := v.(type) {
	case json.Number:
		i, err := t.Int64()
		if err != nil {
			return 0, fmt.Errorf("the default of Gateway spec member %v is not an integer: %w", path, err)
		}
		return i, nil
	case string:
		b, err := v1alpha1.ParseByteSize(t)
		if err != nil {
			return 0, fmt.Errorf("the default of Gateway spec member %v: %w", path, err)
		}
		return int64(b), nil
	default:
		return 0, fmt.Errorf("the default of Gateway spec member %v is %T, not a number", path, v)
	}
}
