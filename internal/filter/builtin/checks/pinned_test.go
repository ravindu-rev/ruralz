// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package checks

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/graphql"
)

// TestPinnedGraphQL covers the hook of trusted documents. Its value is the
// *graphql.Trusted whose documents stage K checks, which takes a value of
// another type for content that is not at hand. Content with findings has no
// value, and each finding has the code of its field and says its place in the
// content.
func TestPinnedGraphQL(t *testing.T) {
	const hint = "write a JSON object from the lower-case hexadecimal SHA-256 of each document to the document"
	for _, tt := range []struct {
		name  string
		field hub.PinnedField
		data  string
		want  []hub.PinnedFinding
	}{
		{
			name: "trusted documents", field: hub.PinnedTrustedDocuments,
			data: `{"96b7aa2709236287ebc62615f62cc1c8bc6f7a5c76efe325d2c935a604f35f2a":"{ shop }"}`,
		},
		{
			name: "two documents under names that are no hash", field: hub.PinnedTrustedDocuments, data: "{\"a\":\"{ shop }\",\n\"b\":\"{ shop }\"}",
			want: []hub.PinnedFinding{
				{Code: "RZ-CFG-005", Message: "a member of the map is not named by a lower-case hexadecimal SHA-256 at 1:2", Hint: hint},
				{Code: "RZ-CFG-005", Message: "a member of the map is not named by a lower-case hexadecimal SHA-256 at 2:1", Hint: hint},
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			hook := Pinned()[tt.field]
			if hook == nil {
				t.Fatalf("%s has no hook", tt.field)
			}
			value, fs, err := hook(t.Context(), []byte(tt.data))
			if err != nil || !slices.Equal(fs, tt.want) {
				t.Fatalf("the hook of %s gives the findings %+v, %v, want %+v", tt.field, fs, err, tt.want)
			}
			switch v := value.(type) {
			case nil:
				if tt.want == nil {
					t.Error("content without a finding has no value")
				}
			case *graphql.Trusted:
				if tt.want != nil || tt.field != hub.PinnedTrustedDocuments || v.Len() != 1 {
					t.Errorf("the value is a map of %d documents", v.Len())
				}
			default:
				t.Errorf("the value is a %T, which no stage takes", v)
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if _, _, err := hook(ctx, []byte(tt.data)); !errors.Is(err, context.Canceled) {
				t.Errorf("the hook of a run that ended returns %v", err)
			}
		})
	}
}
