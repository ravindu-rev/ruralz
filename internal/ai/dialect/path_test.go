// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// placeOf returns the name of the place that a JSONPath says in an entry of
// partialArgs, and "" for none.
func placeOf(tb testing.TB, path string) string {
	tb.Helper()
	body := `{"contents":[{"role":"model","parts":[` + calling(entry(path, "x", false)) + `]}]}`
	r, err := Decode(v1alpha1.AIDialectGemini, Input{Method: "POST", Path: geminiPath, Body: []byte(body)}, Options{})
	if err != nil {
		tb.Fatal(err)
	}
	run, _, ok := r.Place(0)
	if !ok {
		tb.Fatalf("the entry of the path %q has no place", path)
	}
	return run.Place
}

// TestPlacesOfPaths: every way that RFC 9535 has to write the path of one place gives
// that place one name, its Normalized Path, and another place never gets it. A path
// that may say more than one place, or another one tomorrow, has none, and neither has
// a text that is no JSONPath.
func TestPlacesOfPaths(t *testing.T) {
	long := strings.Repeat("a", 2*maxPlace)
	for _, c := range []struct {
		// want is the place of each of the paths.
		want  string
		paths []string
	}{
		// The name of a place is a path of it itself.
		{"$", []string{"$"}},
		{"$['a']", []string{"$.a", "$['a']", `$["a"]`, "$ .a", "$\t.a", "$\r\n.a", "$ ['a']", "$[ 'a' ]", "$[\n\"a\"\t]", `$['\u0061']`, `$["\u0061"]`}},
		{"$['a']['b']", []string{"$.a.b", "$['a']['b']", `$["a"].b`, "$.a['b']", `$ .a [ "b" ]`, "$.a .b", `$['\u0061'].b`}},
		{"$['a.b']", []string{"$['a.b']", `$["a.b"]`, `$['a\u002eb']`, `$['a\u002Eb']`}},
		{"$['a'][0]['b']", []string{"$.a[0].b", "$['a'][0]['b']", "$.a[ 0 ].b", "$.a [\t0\n] .b"}},
		{"$['a']['0']['b']", []string{"$.a['0'].b", `$.a["0"]["b"]`, `$.a['\u0030'].b`}},
		{"$['a'][10]", []string{"$.a[10]"}},
		{"$[9007199254740991]", []string{"$[9007199254740991]", "$[ 9007199254740991 ]"}},
		{"$['']", []string{"$['']", `$[""]`}},
		{"$['_']['a1_B']", []string{"$._.a1_B", "$['_']['a1_B']"}},
		{"$['é']['日本']['🐦']", []string{"$.é.日本.🐦", "$['é']['日本']['🐦']", `$['\u00e9']['\u65E5\u672c']["\uD83D\udc26"]`}},
		// The quotes, the backslash and the slash have escape sequences of their own.
		{`$['\'']`, []string{`$['\'']`, `$["'"]`, `$['\u0027']`, `$["\u0027"]`}},
		{`$['"']`, []string{`$['"']`, `$["\""]`, `$['\u0022']`, `$["\u0022"]`}},
		{`$['\\']`, []string{`$['\\']`, `$["\\"]`, `$['\u005c']`, `$["\u005C"]`}},
		{"$['/']", []string{"$['/']", `$['\/']`, `$["\/"]`, `$['\u002f']`}},
		{`$['\\\'']`, []string{`$['\\\'']`, `$["\\'"]`}},
		{`$['\b\t\n\f\r']`, []string{`$['\b\t\n\f\r']`, `$["\b\t\n\f\r"]`, `$['\u0008\u0009\u000a\u000C\u000d']`}},
		{`$['\u000b\u0000\u001f']`, []string{`$['\u000b\u0000\u001f']`, `$["\u000B\u0000\u001F"]`}},
		{"$['\u007f']", []string{"$['\u007f']", `$['\u007f']`}},
		{"$['$']['@']['*'][']']['a b']", []string{"$['$']['@']['*'][']']['a b']", `$["$"]["@"]["*"]["]"]["a b"]`}},
		// A lone name of the largest length that has its own one, and a longer one.
		{"$['" + long[:maxPlace-5] + "']", []string{"$." + long[:maxPlace-5], `$["` + long[:maxPlace-5] + `"]`}},
		{"", []string{
			" ", "a", "a.b", "/a", ".a", "$.", "$..a", "$...", "$[", "$[]", "$[ ]", "$]", "$a", "$ a", "$$", "$.$", "@.a", "$.a.", "$.a..b", "$.a b",
			"$.*", "$[*]", "$.a[*]", "$[ * ]", "$[:]", "$[0:1]", "$[::2]", "$[?@.a]", "$[?(@.a)]", "$[0,1]", "$['a','b']", "$['a' 'b']",
			"$[-1]", "$[-0]", "$[+1]", "$[00]", "$[01]", "$[1.0]", "$[1e0]", "$[0x1]", "$[9007199254740992]", "$[90071992547409910]", "$[a]", "$[ a ]", "$[true]",
			"$.0", "$.1a", "$.a-b", "$.'a'", "$. a", "$.\ta", "$.a!", "$.[a]", "$.['a']",
			" $.a", "$.a ", "$.a\n", "$['a'] ", "\ufeff$.a",
			"$['a]", "$['a", "$['", `$["a']`, `$['a"]`, "$['a'", "$['a''b']", "$(a)", "$('a')",
			`$['\a']`, `$['\']`, `$['\"']`, `$["\'"]`, `$['\x61']`, `$['\u']`, `$['\u006']`, `$['\u006g']`, `$['\U0061']`, `$['\u{61}']`,
			`$['\ud83d']`, `$['\udc26']`, `$['\ud83da']`, `$['\ud83d\u0061']`, `$['\udc26\ud83d']`, `$.\u0061`, `$.a\u0062`,
			"$['\n']", "$['\t']", "$[\"\x1f\"]", "$['a\x00']",
		}},
	} {
		for _, path := range c.paths {
			if got := placeOf(t, path); got != c.want {
				t.Errorf("the place of %q is %q, want %q", path, got, c.want)
			}
		}
	}
}

// TestPlacesOfLongPaths: the name of a place is short, however long its path is, and
// still one name for one place.
func TestPlacesOfLongPaths(t *testing.T) {
	long := strings.Repeat("a", 2*maxPlace)
	names := map[string]string{}
	for _, paths := range [][]string{
		{"$." + long, "$['" + long + "']", `$["` + long + `"]`, `$["` + strings.Repeat(`\u0061`, 2*maxPlace) + `"]`, "$" + strings.Repeat(" ", 1000) + "." + long},
		{"$." + long + "a", "$ ['" + long + "a']"},
		{"$." + long + ".a", "$." + long + "['a']"},
		{"$.a." + long, `$["a"].` + long},
		{"$['" + long[:maxPlace-4] + "']", "$." + long[:maxPlace-4]},
		{"$" + strings.Repeat("[0]", maxPlace), "$" + strings.Repeat("[ 0 ]", maxPlace)},
		{"$" + strings.Repeat("['0']", maxPlace), "$" + strings.Repeat(`["0"]`, maxPlace)},
		{`$["` + strings.Repeat("'", maxPlace) + `"]`, "$['" + strings.Repeat(`\'`, maxPlace) + "']"},
		{`$["` + strings.Repeat(`\u0000`, maxPlace) + `"]`, "$['" + strings.Repeat(`\u0000`, maxPlace) + "']"},
	} {
		name := placeOf(t, paths[0])
		if len(name) > maxPlace || !strings.HasPrefix(name, "#") {
			t.Errorf("the place of %.40q has the name %q", paths[0], name)
		}
		if other, ok := names[name]; ok {
			t.Errorf("%.40q and %.40q have one name", paths[0], other)
		}
		names[name] = paths[0]
		for _, path := range paths[1:] {
			if got := placeOf(t, path); got != name {
				t.Errorf("the place of %.40q has the name %q, and that of %.40q %q", path, got, paths[0], name)
			}
		}
		for _, bad := range []string{paths[0] + " ", paths[0] + "[*]", paths[0][1:]} {
			if got := placeOf(t, bad); got != "" {
				t.Errorf("%.40q says no place, and has the name %q", bad, got)
			}
		}
	}
}

// singularPath is the grammar of RFC 9535 for a path with names and indexes only, none
// of them from the end, and segment is one piece of it.
const (
	singularPath = `^\$(?:` + segment + `)*$`
	segment      = `[ \t\n\r]*(?:\.([A-Za-z_\x{80}-\x{10ffff}][0-9A-Za-z_\x{80}-\x{10ffff}]*)` +
		`|\[[ \t\n\r]*(?:'((?:[^\x00-\x1f'\\]|\\[bfnrt/\\'])*)'|"((?:[^\x00-\x1f"\\]|\\[bfnrt/\\"])*)"|(0|[1-9][0-9]*))[ \t\n\r]*\])`
)

// TestPlacesFollowTheGrammar: of all short texts those that the grammar of RFC 9535 has
// for the path of one place say one, and two of them the same one exactly where their
// segments are the same.
func TestPlacesFollowTheGrammar(t *testing.T) {
	path, each := regexp.MustCompile(singularPath), regexp.MustCompile(segment)
	unescape := strings.NewReplacer(`\\`, `\`, `\'`, `'`, `\"`, `"`)
	names, places := map[string]string{}, 0
	var try func(text []byte, left int)
	try = func(text []byte, left int) {
		name, ok := appendPlace(nil, text)
		if len(name) > 3*len(text)+1 {
			t.Fatalf("the place of %q has %d bytes", text, len(name))
		}
		if want := path.Match(text); ok != want {
			t.Fatalf("%q says a place: %t, want %t", text, ok, want)
		}
		if ok {
			places++
			var segments []string
			for _, m := range each.FindAllSubmatch(text[1:], -1) {
				if m[4] != nil {
					segments = append(segments, "index "+string(m[4]))
				} else {
					segments = append(segments, "name "+unescape.Replace(string(slices.Concat(m[1], m[2], m[3]))))
				}
			}
			said := strings.Join(segments, "\n")
			for k, v := range map[string]string{"place " + string(name): said, "said " + said: string(name)} {
				if had, ok := names[k]; ok && had != v {
					t.Fatalf("%q has the place %s of %q, and others have %q", text, name, said, had)
				}
				names[k] = v
			}
			if again, ok := appendPlace(nil, name); !ok || string(again) != string(name) {
				t.Fatalf("the place of %s is %s, %t", name, again, ok)
			}
		}
		if left == 0 {
			return
		}
		for _, c := range []byte(`.[]'"\a01* `) {
			try(append(slices.Clip(text), c), left-1)
		}
	}
	try([]byte("$"), 6)
	if places < 500 {
		t.Errorf("only %d of the texts say a place", places)
	}
}
