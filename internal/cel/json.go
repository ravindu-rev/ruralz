// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package cel

import (
	"errors"
	"fmt"

	"github.com/ravindu-rev/ruralz/internal/cel/celtypes"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// DecodeJSON decodes one JSON document for CEL: a body or JWT claims. The
// decode is strict: invalid UTF-8 and repeated member names at any depth
// are errors (docs/architecture/06-ai-llm-gateway.md "Strict JSON"). limit
// bounds the document by jsonval's cost model; past it the error wraps
// expr.ErrTooLarge, and a limit of 0 or less means none. The memory comes from
// b, unless it is nil: held is what v takes, with what an expression takes
// beside it to go through the largest of its objects in order, and stays
// reserved until the caller releases it
// (docs/architecture/02-configuration-model.md "Body buffering and limits").
// An error of b is returned as it is. On any error nothing stays reserved, and
// v reads as a body that did not decode, so an expression that selects it fails
// with KindBody.
func (c *Compiler) DecodeJSON(data []byte, limit int64, b expr.Budget) (v expr.Value, held int64, err error) {
	tree, held, err := c.decode(data, limit, b)
	if err == nil {
		return celtypes.NewDocument(tree), held, nil
	}
	var bad *jsonval.Error
	switch {
	case !errors.As(err, &bad):
	case errors.Is(err, jsonval.ErrTooLarge):
		err = fmt.Errorf("%w: %w", expr.ErrTooLarge, err)
	default:
		err = fmt.Errorf("cel: decode JSON: %w", err)
	}
	return celtypes.ErrorValue(err), 0, err
}

// decode returns the tree of one JSON document, with the errors of jsonval and
// those of b.
func (c *Compiler) decode(data []byte, limit int64, b expr.Budget) (tree any, held int64, err error) {
	d, _ := c.decoders.Get().(*jsonval.Decoder)
	if d == nil {
		d = new(jsonval.Decoder)
	}
	defer c.decoders.Put(d)
	d.Reset(jsonval.Options{MaxCost: limit, MapObjects: true})
	tree, _, held, err = d.DecodeWithin(data, b)
	if err != nil || b == nil {
		return tree, held, err
	}
	names := namesSize(d.Widest())
	if err = b.Reserve(names); err != nil {
		b.Release(held)
		return nil, 0, err
	}
	return tree, held + names, nil
}

// namesSize returns what the names of an object of n members take while an
// expression goes through them in order, or while the object is written: a list
// of them, which celtypes sorts.
func namesSize(n int) int64 {
	const header = 16
	return jsonval.AllocSize(int64(n)*header, true)
}
