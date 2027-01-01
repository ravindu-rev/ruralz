// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package regional

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// sources parses the Go files that are not tests under directories, by
// directory.
func sources(t *testing.T, roots ...string) map[string][]*ast.File {
	t.Helper()
	out := map[string][]*ast.File{}
	for _, root := range roots {
		if err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			switch {
			case err != nil:
				return err
			case d.IsDir() && d.Name() == "controlstoretest":
				return filepath.SkipDir
			case d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go"):
				return nil
			}
			f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
			if err != nil {
				return err
			}
			dir := filepath.ToSlash(filepath.Dir(path))
			out[dir] = append(out[dir], f)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	if len(out) < 20 {
		t.Fatalf("only %d packages of Ruralz Control found", len(out))
	}
	return out
}

// text returns the value of a string literal.
func text(e ast.Expr) (string, bool) {
	lit, ok := e.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return "", false
	}
	s, err := strconv.Unquote(lit.Value)
	return s, err == nil
}

// bucketsOf returns the buckets that files name: the constants whose name says
// so, the field Bucket of an op, and what a View is asked for.
func bucketsOf(files []*ast.File) []string {
	var out []string
	add := func(e ast.Expr) {
		if s, ok := text(e); ok {
			out = append(out, s)
		}
	}
	for _, f := range files {
		ast.Inspect(f, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.ValueSpec:
				for i, name := range n.Names {
					if strings.Contains(strings.ToLower(name.Name), "bucket") && i < len(n.Values) {
						add(n.Values[i])
					}
				}
			case *ast.KeyValueExpr:
				if key, ok := n.Key.(*ast.Ident); ok && key.Name == "Bucket" {
					add(n.Value)
				}
			case *ast.CallExpr:
				if f, ok := n.Fun.(*ast.SelectorExpr); ok && (f.Sel.Name == "Record" || f.Sel.Name == "Records" || f.Sel.Name == "Keys") && len(n.Args) > 0 {
					add(n.Args[0])
				}
			}
			return true
		})
	}
	return out
}

// TestEveryBucketIsDecided finds every bucket that Ruralz Control writes, and
// that the list says of each whether a relay gets its records.
func TestEveryBucketIsDecided(t *testing.T) {
	written := map[string]string{}
	for dir, files := range sources(t, "..", "../../controlstore") {
		for _, bucket := range bucketsOf(files) {
			if dir != "." {
				written[bucket] = dir
			}
		}
	}
	decided := map[string]bool{}
	for _, r := range rules() {
		decided[r.bucket] = true
	}
	for bucket, dir := range written {
		if !decided[bucket] {
			t.Errorf("no rule says whether a relay gets the records of the bucket %q of %s", bucket, dir)
		}
	}
	for bucket := range decided {
		if written[bucket] == "" {
			t.Errorf("a rule is for the bucket %q, which nothing in Ruralz Control names", bucket)
		}
	}
}

// fieldsOf returns the names in JSON of the fields of a struct type.
func fieldsOf(t *testing.T, files []*ast.File, name string) []string {
	t.Helper()
	var out []string
	for _, f := range files {
		ast.Inspect(f, func(n ast.Node) bool {
			spec, ok := n.(*ast.TypeSpec)
			if !ok || spec.Name.Name != name {
				return true
			}
			st, ok := spec.Type.(*ast.StructType)
			if !ok {
				t.Fatalf("%s is no struct", name)
			}
			for _, field := range st.Fields.List {
				if field.Tag == nil || len(field.Names) != 1 {
					t.Fatalf("a field of %s has no name of its own", name)
				}
				tag, _ := text(field.Tag)
				key, _, _ := strings.Cut(reflect.StructTag(tag).Get("json"), ",")
				if key == "" {
					t.Fatalf("the field %s of %s has no name in JSON", field.Names[0].Name, name)
				}
				if key != "-" {
					out = append(out, key)
				}
			}
			return false
		})
	}
	if len(out) == 0 {
		t.Fatalf("no struct type %s found", name)
	}
	slices.Sort(out)
	return out
}

// TestEveryFieldIsDecided compares the fields that the list gives to relays or
// withholds with those that the records have.
func TestEveryFieldIsDecided(t *testing.T) {
	// The types of the records, by bucket and, where a bucket has several, by
	// the key of the rule.
	types := map[string][2]string{
		fleet.BucketClusters:      {"../fleet", "Cluster"},
		fleet.BucketDeliveries:    {"../fleet", "Delivery"},
		fleet.BucketQuarantine:    {"../fleet", "Quarantine"},
		fleet.BucketRedeliveries:  {"../fleet", "Redelivery"},
		fleet.BucketNodeCounts:    {"../fleet", "NodeCount"},
		fleet.BucketNodes:         {"../fleet", "Node"},
		"revocation-feeds":        {"../revocation", "headRecord"},
		"revocations":             {"../revocation", "entryRecord"},
		"recovery hold":           {"../backup", "Hold"},
		"recovery restore":        {"../backup", "RestoreRecord"},
		"trust root-chain":        {"../keys", "chainRecord"},
		"pki ca/node":             {"../pki", "caRecord"},
		"pki ca/server":           {"../pki", "caRecord"},
		"pki ca/peer":             {"../pki", "caRecord"},
		controlstore.BucketRelays: {"../../controlstore", "Relay"},
	}
	// These are signed as they are, so a relay gets them whole.
	signed := []string{fleet.BucketRevisionSignatures, "recovery retired/"}
	files := sources(t, "..", "../../controlstore")
	for _, r := range rules() {
		name := strings.TrimSpace(r.bucket + " " + r.key)
		if r.reach == nobody {
			if r.key != "" || r.fields != nil || r.withheld != nil || r.content {
				t.Errorf("the rule for %s says more than that no relay gets its records", name)
			}
			continue
		}
		if slices.Contains(signed, name) {
			if r.fields != nil || r.withheld != nil {
				t.Errorf("the rule for %s names fields of a signed record", name)
			}
			continue
		}
		where, ok := types[name]
		if !ok {
			t.Errorf("this test does not know the type of the records of %s", name)
			continue
		}
		decided := slices.Sorted(slices.Values(slices.Concat(r.fields, r.withheld)))
		if want := fieldsOf(t, files[where[0]], where[1]); !slices.Equal(decided, want) {
			t.Errorf("the rule for %s decides on the fields %v, and its records have %v", name, decided, want)
		}
		delete(types, name)
	}
	if len(types) > 0 {
		t.Errorf("no rule is for the records of %v", slices.Sorted(maps.Keys(types)))
	}
	// Of the metadata of a Revision a relay gets the artifacts alone.
	withheld := []string{"source", "levels", "impacts", "grantsCapability", "bytes", "signatures", "pinnedBytes"}
	if got, want := slices.Sorted(slices.Values(append(withheld, metaFields()...))), fieldsOf(t, files["../fleet"], "RevisionMeta"); !slices.Equal(got, want) {
		t.Errorf("the metadata of a Revision has the fields %v, and %v are decided on", want, got)
	}
}

// TestEveryPartIsDecided has a part of every kind that the state has, and one of
// another Cluster or Environment where there is one, and the fields of each: one
// that is added has to be decided on here and in sight.Pass.
func TestEveryPartIsDecided(t *testing.T) {
	decided := map[controlstore.PartKind][2][]controlstore.Part{
		// What everybody gets, and what the relay of eu alone does, before what it
		// does not.
		controlstore.PartVersion:     {{{}}, nil},
		controlstore.PartAnchorSet:   {{{}}, nil},
		controlstore.PartMembers:     {{{}}, nil},
		controlstore.PartRevoked:     {{{Key: "cp-9"}}, nil},
		controlstore.PartNewestAudit: {{{}}, nil},
		controlstore.PartRecord: {
			{{Scope: fleet.BucketClusters, Key: "eu"}, {Scope: "trust", Key: "root-chain"}},
			{{Scope: fleet.BucketClusters, Key: "us"}, {Scope: "trust", Key: "root-key"}, {Scope: "keys", Key: "eu"}, {Scope: "no-such-bucket", Key: "eu"}},
		},
		controlstore.PartRevision:   {{{Scope: "prod"}}, {{Scope: "qa"}, {Scope: "eu"}}},
		controlstore.PartAssignment: {{{Scope: "eu"}}, {{Scope: "us"}, {Scope: "prod"}}},
		controlstore.PartPromotion:  {{{Scope: "eu"}}, {{Scope: "us"}, {Scope: "prod"}}},
	}
	var kinds []controlstore.PartKind
	for _, files := range sources(t, "../../controlstore", "..") {
		for _, f := range files {
			ast.Inspect(f, func(n ast.Node) bool {
				spec, ok := n.(*ast.ValueSpec)
				if !ok {
					return true
				}
				if typ, ok := spec.Type.(*ast.Ident); ok && typ.Name == "PartKind" {
					for _, v := range spec.Values {
						kind, _ := text(v)
						kinds = append(kinds, controlstore.PartKind(kind))
					}
				}
				return true
			})
		}
	}
	slices.Sort(kinds)
	if want := slices.Sorted(maps.Keys(decided)); !slices.Equal(kinds, want) {
		t.Errorf("the state has parts of the kinds %v, and %v are decided on", kinds, want)
	}
	r := newRegion(t)
	s := r.sight(relayEU)
	for kind, parts := range decided {
		for i, group := range parts {
			for _, p := range group {
				p.Kind = kind
				if got, want := s.Wants(p), i == 0; got != want {
					t.Errorf("the relay of eu gets %+v: %t, want %t", p, got, want)
				}
			}
		}
	}
	for what, fields := range map[reflect.Type]string{
		reflect.TypeFor[controlstore.Item]():           "AnchorSet Assignment Gone Members NewestAudit Pending Promotion Record Revision Revoked Scope Version",
		reflect.TypeFor[controlstore.Member]():         "Address ServerID Voter",
		reflect.TypeFor[controlstore.PendingMember]():  "Address At ServerID",
		reflect.TypeFor[controlstore.AnchorSet]():      "Epoch Index Signed Version",
		reflect.TypeFor[controlstore.Record]():         "Bucket CreateIndex Key ModifyIndex Refs Value",
		reflect.TypeFor[controlstore.RevisionRecord](): "Diff Digest Environment Index Meta Pinned RecordedAt Source",
		reflect.TypeFor[controlstore.Assignment]():     "Cluster Digest Environment Fence Index RolloutID Signed",
		reflect.TypeFor[controlstore.Promotion]():      "Cluster Fence Index PromotedDigest Signed",
	} {
		var has []string
		for i := range what.NumField() {
			has = append(has, what.Field(i).Name)
		}
		slices.Sort(has)
		if got := strings.Join(has, " "); got != fields {
			t.Errorf("%s has the fields %q, and %q are decided on", what, got, fields)
		}
	}
}

// TestReduced keeps the listed fields of an object as they are, whatever else it
// has.
func TestReduced(t *testing.T) {
	for _, tc := range []struct{ value, want string }{
		{`{"b":{"deep":["<x>", 1.50]},"secret":"s","a":null}`, `{"a":null,"b":{"deep":["<x>", 1.50]}}`},
		{`{"secret":"s"}`, `{}`},
		{`{"B":1,"a":"only the exact name"}`, `{"a":"only the exact name"}`},
	} {
		if got, err := reduced([]byte(tc.value), []string{"a", "b"}); err != nil || string(got) != tc.want {
			t.Errorf("reduced(%s) = %s, %v, want %s", tc.value, got, err, tc.want)
		}
	}
	for _, bad := range []string{"", "[1]", `"a"`, "{"} {
		if got, err := reduced([]byte(bad), []string{"a"}); err == nil {
			t.Errorf("reduced(%q) = %s, want an error", bad, got)
		}
	}
}
