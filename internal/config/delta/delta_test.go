// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package delta

import (
	"bytes"
	"errors"
	"slices"
	"strings"
	"testing"
)

// form returns a resource's canonical form.
func form(kind, name, spec string) string {
	return `{"kind":"` + kind + `","metadata":{"name":"` + name + `"},"spec":` + spec + `}`
}

// document frames forms as a ruralz.canonical.v1 document.
func document(forms ...string) []byte {
	return []byte(header + strings.Join(forms, ",") + trailer)
}

// describe spells an operation for comparison.
func describe(ops []Op) []string {
	out := []string{}
	for _, o := range ops {
		s := "delete " + o.Kind + " " + o.Name
		if o.Replace != nil {
			s = "replace " + o.Kind + " " + o.Name + " " + string(o.Replace)
		}
		out = append(out, s)
	}
	return out
}

func TestDiffAndApply(t *testing.T) {
	gateway := form("Gateway", "edge", `{"listeners":[]}`)
	orders := form("Upstream", "orders", `{"endpoints":[{"address":"a:1"}]}`)
	orders2 := form("Upstream", "orders", `{"endpoints":[{"address":"b:1"}]}`)
	quote := form("Upstream", `a\"b`, `{}`)
	shop := form("Route", "shop", `{"text":"kind, metadata and ] } stay text"}`)
	cases := []struct {
		name         string
		base, target []byte
		want         []string
	}{
		{"equal", document(gateway, orders), document(gateway, orders), []string{}},
		{"both empty", document(), document(), []string{}},
		{"from empty", document(), document(gateway), []string{"replace Gateway edge " + gateway}},
		{"to empty", document(gateway, orders), document(), []string{"delete Gateway edge", "delete Upstream orders"}},
		{"changed", document(gateway, orders, shop), document(gateway, orders2, shop), []string{"replace Upstream orders " + orders2}},
		{"added between", document(gateway, shop), document(gateway, orders, shop), []string{"replace Upstream orders " + orders}},
		{"deleted between", document(gateway, orders, shop), document(gateway, shop), []string{"delete Upstream orders"}},
		{"an escaped name", document(gateway), document(gateway, quote), []string{`replace Upstream a"b ` + quote}},
		{
			"all at once", document(gateway, orders), document(orders2, shop),
			[]string{"delete Gateway edge", "replace Upstream orders " + orders2, "replace Route shop " + shop},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ops, err := Diff(c.base, c.target)
			if err != nil {
				t.Fatal(err)
			}
			if got := describe(ops); !slices.Equal(got, c.want) {
				t.Errorf("Diff = %q, want %q", got, c.want)
			}
			slices.Reverse(ops)
			got, err := Apply(c.base, ops)
			if err != nil || !bytes.Equal(got, c.target) {
				t.Errorf("Apply = %s, %v, want %s", got, err, c.target)
			}
		})
	}
}

func TestSize(t *testing.T) {
	if got := Size([]Op{{Kind: "Route", Name: "a", Replace: []byte("{}")}, {Kind: "Policy", Name: "bc"}}); got != 16 {
		t.Errorf("Size = %d, want 16", got)
	}
}

func TestSplitRefusesOtherContent(t *testing.T) {
	gateway, shop := form("Gateway", "edge", "{}"), form("Route", "shop", "{}")
	cases := []struct {
		name string
		data string
	}{
		{"empty", ""},
		{"another format", `{"format":"ruralz.canonical.v2","resources":[]}`},
		{"cut", string(document(gateway))[:len(document(gateway))-1]},
		{"a trailing newline", string(document(gateway)) + "\n"},
		{"no object", header + `"Gateway"` + trailer},
		{"no kind", header + `{"metadata":{"name":"edge"}}` + trailer},
		{"no name", header + `{"kind":"Gateway","metadata":{}}` + trailer},
		{"a numeric name", header + `{"kind":"Gateway","metadata":{"name":1}}` + trailer},
		{"a name outside metadata", header + `{"kind":"Gateway","spec":{"name":"edge"}}` + trailer},
		{"out of order", string(document(shop, gateway))},
		{"twice", string(document(shop, shop))},
		{"a second document", header + gateway + `]},{"resources":[` + trailer},
		{"too deep", header + `{"kind":"Gateway","metadata":{"name":"edge"},"spec":` + strings.Repeat("[", 200) + strings.Repeat("]", 200) + "}" + trailer},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got, err := Split([]byte(c.data)); !errors.Is(err, ErrContent) {
				t.Errorf("Split = %v, %v, want ErrContent", got, err)
			}
			if _, err := Diff([]byte(c.data), document()); !errors.Is(err, ErrContent) {
				t.Errorf("Diff from it = %v, want ErrContent", err)
			}
			if _, err := Diff(document(), []byte(c.data)); !errors.Is(err, ErrContent) {
				t.Errorf("Diff to it = %v, want ErrContent", err)
			}
		})
	}
}

func TestApplyRefusals(t *testing.T) {
	gateway, shop := form("Gateway", "edge", "{}"), form("Route", "shop", "{}")
	base := document(gateway)
	cases := []struct {
		name string
		ops  []Op
	}{
		{"deletes an absent resource", []Op{{Kind: "Route", Name: "shop"}}},
		{"names a resource twice", []Op{{Kind: "Gateway", Name: "edge"}, {Kind: "Gateway", Name: "edge", Replace: []byte(gateway)}}},
		{"carries another resource", []Op{{Kind: "Gateway", Name: "edge", Replace: []byte(shop)}}},
		{"carries two resources", []Op{{Kind: "Route", Name: "shop", Replace: []byte(shop + "," + shop)}}},
		{"carries trailing space", []Op{{Kind: "Route", Name: "shop", Replace: []byte(shop + " ")}}},
		{"carries no object", []Op{{Kind: "Route", Name: "shop", Replace: []byte(`"shop"`)}}},
		{"carries nothing", []Op{{Kind: "Route", Name: "shop", Replace: []byte{}}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got, err := Apply(base, c.ops); !errors.Is(err, ErrContent) {
				t.Errorf("Apply = %s, %v, want ErrContent", got, err)
			}
		})
	}
	if _, err := Apply([]byte("{}"), nil); !errors.Is(err, ErrContent) {
		t.Errorf("Apply to other content = %v, want ErrContent", err)
	}
}

// FuzzApply patches any base with any operation: the outcome is ErrContent
// or a document that splits again and that Diff reaches from the base.
func FuzzApply(f *testing.F) {
	gateway, shop := form("Gateway", "edge", "{}"), form("Route", "shop", `{"a":[1,"]"]}`)
	f.Add(document(gateway, shop), "Route", "shop", []byte(nil), true)
	f.Add(document(gateway), "Route", "shop", []byte(shop), false)
	f.Add(document(), "Gateway", "edge", []byte(gateway), false)
	f.Add([]byte(`{"format":"ruralz.canonical.v1","resources":[{"kind":"Gateway","metadata":{"name":"\u0000"}}]}`), "Gateway", "\x00", []byte(nil), true)
	f.Fuzz(func(t *testing.T, base []byte, kind, name string, replace []byte, remove bool) {
		op := Op{Kind: kind, Name: name, Replace: replace}
		if remove {
			op.Replace = nil
		} else if replace == nil {
			op.Replace = []byte{}
		}
		out, err := Apply(base, []Op{op})
		if err != nil {
			if !errors.Is(err, ErrContent) {
				t.Fatalf("Apply = %v, want ErrContent", err)
			}
			return
		}
		ops, err := Diff(base, out)
		if err != nil {
			t.Fatalf("Diff of the patched document = %v", err)
		}
		again, err := Apply(base, ops)
		if err != nil || !bytes.Equal(again, out) {
			t.Fatalf("Apply of the Diff = %s, %v, want %s", again, err, out)
		}
	})
}
