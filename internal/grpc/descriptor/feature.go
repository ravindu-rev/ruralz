// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package descriptor

import (
	"context"

	"google.golang.org/protobuf/encoding/protowire"

	"github.com/ravindu-rev/ruralz/internal/grpc/wire"
)

// features are the edition features of a scope that change the wire format or
// the JSON form (https://protobuf.dev/editions/features/).
type features struct {
	// presence is field_presence other than IMPLICIT, and required is
	// LEGACY_REQUIRED.
	presence, required bool
	// open is enum_type OPEN.
	open bool
	// packed is repeated_field_encoding PACKED.
	packed bool
	// delimited is message_encoding DELIMITED.
	delimited bool
}

// The editions of descriptor.proto that this package reads. proto2 and proto3
// are editions of their own.
const (
	editionProto2 = 998
	editionProto3 = 999
	edition2023   = 1000
	edition2024   = 1001
)

// defaults returns the features an edition starts from.
func defaults(edition int32) features {
	switch edition {
	case editionProto2:
		return features{presence: true}
	case editionProto3:
		return features{open: true, packed: true}
	default:
		return features{presence: true, open: true, packed: true}
	}
}

// Field numbers of google.protobuf.FeatureSet.
const (
	featurePresence  = 1
	featureEnumType  = 2
	featureRepeated  = 3
	featureEncoding  = 5
	presenceExplicit = 1
	presenceRequired = 3
	enumOpen         = 1
	repeatedPacked   = 1
	encodeDelimited  = 2
)

// mergeFeatures merges into f every FeatureSet that the options message b
// holds in its field number.
func (p *parser) mergeFeatures(ctx context.Context, f *features, b []byte, number protowire.Number) error {
	r := wire.NewReader(b)
	var rec wire.Record
	for {
		ok, err := p.next(ctx, &r, &rec)
		if err != nil || !ok {
			return err
		}
		if rec.Number == number && rec.Type == delimited {
			if err := p.mergeFeatureSet(ctx, f, rec.Data); err != nil {
				return err
			}
		}
	}
}

// mergeFeatureSet overwrites f with what the FeatureSet b sets.
func (p *parser) mergeFeatureSet(ctx context.Context, f *features, b []byte) error {
	r := wire.NewReader(b)
	var rec wire.Record
	for {
		ok, err := p.next(ctx, &r, &rec)
		if err != nil || !ok {
			return err
		}
		if rec.Type != varint {
			continue
		}
		switch rec.Number {
		case featurePresence:
			f.required = rec.Value == presenceRequired
			f.presence = f.required || rec.Value == presenceExplicit
		case featureEnumType:
			f.open = rec.Value == enumOpen
		case featureRepeated:
			f.packed = rec.Value == repeatedPacked
		case featureEncoding:
			f.delimited = rec.Value == encodeDelimited
		default:
		}
	}
}
