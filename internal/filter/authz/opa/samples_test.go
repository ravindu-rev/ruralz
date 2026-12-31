// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package opa

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"strconv"
	"strings"
	"testing"

	"github.com/open-policy-agent/opa/v1/ast"
	"github.com/open-policy-agent/opa/v1/topdown"
	"github.com/open-policy-agent/opa/v1/types"
)

// sampler makes the operands of calls, the same ones in each run. Its texts and numbers
// are few, so that many of them are equal, and it writes equal numbers in different ways.
type sampler struct{ *rand.Rand }

// newSampler returns the sampler of a built-in.
func newSampler(name string) sampler {
	var seed [32]byte
	copy(seed[:], name)
	return sampler{rand.New(rand.NewChaCha8(seed))} //nolint:gosec // G404: samples of a test.
}

// of returns one of all.
func of[T any](s sampler, all ...T) T { return all[s.IntN(len(all))] }

// str, num and arr return terms, lines returns a text of lines, and strs terms of texts.
func str(text string) *ast.Term      { return ast.StringTerm(text) }
func num(text string) *ast.Term      { return ast.NumberTerm(json.Number(text)) }
func arr(all ...*ast.Term) *ast.Term { return ast.ArrayTerm(all...) }
func lines(all ...string) string     { return strings.Join(all, "\n") }
func strs(all ...string) (o []*ast.Term) {
	for _, text := range all {
		o = append(o, str(text))
	}
	return o
}

// text returns a short text.
func (s sampler) text() string {
	return of(s, "", "a", "a", "b", "ab", "aa", "aab", "ba", "é", "日本", "A", "a.b", "a/b", " a ", "0", "1", "10", "-1", "x y", "%", "\xff", "a\xffb", "\t", "abcabcabc", "a%41+", "~1")
}

// number returns a number, which may be written as an equal one is not.
func (s sampler) number() *ast.Term {
	return num(of(s, "0", "1", "1", "2", "3", "-1", "-2", "7", "10", "1.0", "1e0", "2.5", "-0.5", "0.1", "0.2", "1e2", "100", "3e-2", "4294967296",
		"9007199254740993", "9007199254740992.0", "12345678901234567890", "-123456789012345678901234567890.125", "1e30"))
}

// value returns a value of any type that is depth levels deep at most.
func (s sampler) value(depth int) *ast.Term {
	kind := s.IntN(9)
	if depth <= 0 {
		kind = s.IntN(5)
	}
	switch kind {
	case 0:
		return ast.NullTerm()
	case 1:
		return ast.BooleanTerm(s.IntN(2) == 0)
	case 2:
		return s.number()
	case 3, 4:
		return str(s.text())
	case 5, 6:
		return ast.NewTerm(s.object(depth, s.value))
	case 7:
		return ast.NewTerm(ast.NewSet(s.values(depth, s.value)...))
	default:
		return arr(s.values(depth, s.value)...)
	}
}

// values returns up to five values that one returns, a level less deep.
func (s sampler) values(depth int, one func(depth int) *ast.Term) []*ast.Term {
	out := []*ast.Term{}
	for range s.IntN(6) {
		out = append(out, one(depth-1))
	}
	return out
}

// object returns an object of up to five members whose values one returns. A few names are
// no texts.
func (s sampler) object(depth int, one func(depth int) *ast.Term) ast.Object {
	out := ast.NewObject()
	for _, v := range s.values(depth, one) {
		name := str(of(s, "a", "b", "c", "0", "1", "a/b", "é", ""))
		if s.IntN(20) == 0 {
			name = s.value(depth - 1)
		}
		out.Insert(name, v)
	}
	return out
}

// document returns a value as a JSON text has it.
func (s sampler) document(depth int) *ast.Term {
	kind := s.IntN(8)
	if depth <= 0 {
		kind = s.IntN(4)
	}
	switch kind {
	case 0:
		return of(s, ast.NullTerm(), ast.BooleanTerm(true), ast.BooleanTerm(false))
	case 1:
		return s.number()
	case 2, 3:
		return str(strings.ToValidUTF8(s.text(), "?"))
	case 4, 5:
		return arr(s.values(depth, s.document)...)
	default:
		out := ast.NewObject()
		for _, v := range s.values(depth, s.document) {
			out.Insert(str(of(s, "a", "b", "c", "0", "1", "a/b", "é", "")), v)
		}
		return ast.NewTerm(out)
	}
}

// of returns a value of the type t.
func (s sampler) of(t types.Type, depth int) *ast.Term {
	switch t := t.(type) {
	case *types.NamedType:
		return s.of(t.Type, depth)
	case types.Any:
		if len(t) > 0 {
			return s.of(of(s, t...), depth)
		}
	case types.Null:
		return ast.NullTerm()
	case types.Boolean:
		return ast.BooleanTerm(s.IntN(2) == 0)
	case types.Number:
		return s.number()
	case types.String:
		return str(s.text())
	case *types.Array:
		out := []*ast.Term{}
		for i := range t.Len() {
			out = append(out, s.of(t.Select(i), depth-1))
		}
		if d := t.Dynamic(); d != nil {
			out = append(out, s.values(depth, func(depth int) *ast.Term { return s.of(d, depth) })...)
		}
		return arr(out...)
	case *types.Set:
		return ast.NewTerm(ast.NewSet(s.values(depth, func(depth int) *ast.Term { return s.of(t.Of(), depth) })...))
	case *types.Object:
		if d := t.DynamicProperties(); d != nil {
			out := ast.NewObject()
			for _, v := range s.values(depth, func(depth int) *ast.Term { return s.of(d.Value, depth) }) {
				out.Insert(s.of(d.Key, depth-1), v)
			}
			return ast.NewTerm(out)
		}
	}
	return s.value(depth)
}

// operands returns operands for a call of a built-in: of the types that it takes, or what
// special makes where it has one, and now and then one of another type.
func (s sampler) operands(decl *types.Function, special samples) []*ast.Term {
	var out []*ast.Term
	if special != nil && s.IntN(8) > 0 {
		out = special(s)
	} else {
		for _, t := range decl.FuncArgs().Args {
			out = append(out, s.of(t, 3))
		}
	}
	if s.IntN(25) == 0 {
		out[s.IntN(len(out))] = s.value(2)
	}
	return out
}

// mutated returns text as it is most of the time, and else with one byte that is another
// one, twice there or not there.
func (s sampler) mutated(text string) string {
	if text == "" || s.IntN(4) > 0 {
		return text
	}
	i := s.IntN(len(text))
	switch s.IntN(3) {
	case 0:
		return text[:i] + text[i+1:]
	case 1:
		return text[:i+1] + text[i:]
	default:
		return text[:i] + text[s.IntN(len(text)):][:1] + text[i+1:]
	}
}

// letters returns a text of up to n of the letters.
func (s sampler) letters(letters string, n int) string {
	all := []rune(letters)
	out := make([]rune, s.IntN(n+1))
	for i := range out {
		out[i] = of(s, all...)
	}
	return string(out)
}

// written returns the text of a value in JSON.
func (s sampler) written(depth int) string {
	v, err := ast.JSON(s.document(depth).Value)
	if err != nil {
		return ""
	}
	text, _ := json.Marshal(v)
	return string(text)
}

// path returns a path as json.filter, json.remove and json.patch take it.
func (s sampler) path() *ast.Term {
	names := []*ast.Term{}
	for range s.IntN(4) {
		names = append(names, of(s, str("a"), str("b"), str("c"), str("0"), str("1"), str("a/b"), str("é"), str(""), str("-"), str("2")))
	}
	if s.IntN(4) == 0 {
		return arr(names...)
	}
	text := ""
	for _, name := range names {
		text += "/" + strings.ReplaceAll(strings.ReplaceAll(string(name.Value.(ast.String)), "~", "~0"), "/", "~1")
	}
	if s.IntN(8) == 0 {
		text = strings.TrimPrefix(text, "/")
	}
	return str(text)
}

// samples makes the operands of a call.
type samples func(s sampler) []*ast.Term

// one returns samples of one text.
func one(text func(s sampler) string) samples {
	return func(s sampler) []*ast.Term { return strs(s.mutated(text(s))) }
}

// specials returns the samples for the built-ins whose texts have a form.
func specials() map[string]samples {
	out := map[string]samples{
		"json.is_valid": one(func(s sampler) string { return s.written(4) }),
		"json.unmarshal": one(func(s sampler) string {
			return of(s, s.written(4), s.written(4), " "+s.written(1)+"\n", `{"a":1,"a":{"b":2},"a":[3]}`, `[1e5,1E+2,-0,0.10]`, `"\u00e9\ud83d\ude00\n"`, `1 2`, ``)
		}),
		"json.marshal_with_options": func(s sampler) []*ast.Term {
			options := ast.NewObject()
			for _, m := range [][2]*ast.Term{{str("pretty"), ast.BooleanTerm(s.IntN(2) == 0)}, {str("indent"), str(of(s, "", " ", "\t", "ab"))}, {str("prefix"), str(of(s, "", ">", "  "))}} {
				if s.IntN(2) == 0 {
					options.Insert(m[0], m[1])
				}
			}
			return []*ast.Term{s.value(3), ast.NewTerm(options)}
		},
		"yaml.is_valid":  one(sampler.yaml),
		"yaml.unmarshal": one(sampler.yaml),
		"json.filter": func(s sampler) []*ast.Term {
			return []*ast.Term{ast.NewTerm(s.object(4, s.value)), of(s, arr(s.path(), s.path(), s.path()), ast.SetTerm(s.path(), s.path()))}
		},
		"net.cidr_is_valid": one(sampler.cidr),
		"net.cidr_expand": one(func(s sampler) string {
			return of(s, "10.0.0.8/29", "10.0.0.8/32", "fd00::1/125", "::ffff:10.0.0.0/126", "0.0.0.0/0", "fd00::/64")
		}),
		"net.cidr_merge": func(s sampler) []*ast.Term {
			all := s.cidrs(9, s.cidr)
			return []*ast.Term{of(s, arr(all...), ast.SetTerm(all...))}
		},
		"net.cidr_contains_matches": func(s sampler) []*ast.Term {
			some := func() *ast.Term {
				all := s.cidrs(4, s.cidr)
				named := ast.NewObject()
				for i, t := range all {
					if s.IntN(3) == 0 {
						all[i] = arr(t, s.number())
					}
					named.Insert(str(s.text()), all[i])
				}
				return of(s, str(s.cidr()), arr(all...), ast.SetTerm(all...), ast.NewTerm(named))
			}
			return []*ast.Term{some(), some()}
		},

		"json.patch":            sampler.patch,
		"rego.parse_module":     func(s sampler) []*ast.Term { return strs(of(s, "", "a.rego"), s.mutated(s.module())) },
		"graph.reachable":       sampler.graph,
		"graph.reachable_paths": sampler.graph,
		"walk": func(s sampler) []*ast.Term {
			v := s.value(4)
			if s.IntN(4) == 0 {
				return []*ast.Term{v}
			}
			path := of(s, ast.VarTerm("p"), ast.VarTerm(ast.WildcardPrefix+"1"), s.path(), arr(str("a")), arr(ast.VarTerm("x"), num("0")), arr(num("1"), ast.VarTerm("x")), arr())
			return []*ast.Term{v, of(s, arr(path, ast.VarTerm("v")), arr(path, num("1")), ast.VarTerm("x"))}
		},

		"urlquery.decode_object": one(func(s sampler) string { return s.letters("ab=&&==+%41é;", 12) }),
		"urlquery.decode":        one(func(s sampler) string { return s.letters("ab%41%2+é", 8) }),
		"uri.parse":              one(sampler.uri),
		"uri.is_valid":           one(sampler.uri),
		"hex.decode":             one(func(s sampler) string { return hex.EncodeToString([]byte(s.text())) }),
		"uuid.parse": one(func(s sampler) string {
			return of(s, "00000000-0000-1000-8000-000000000000", "4d2c4b1c-9a4a-4c4e-8a2c-1b9f7a6d5e4f", "{4d2c4b1c-9a4a-7c4e-8a2c-1b9f7a6d5e4f}")
		}),
		"to_number":         func(s sampler) []*ast.Term { return []*ast.Term{of(s, str(s.mutated(s.digits())), s.value(0))} },
		"units.parse":       one(func(s sampler) string { return s.digits() + of(s, "", "k", "K", "Ki", "m", "M", "Gi", "x", " G") }),
		"units.parse_bytes": one(func(s sampler) string { return s.digits() + of(s, "", "b", "kb", "KiB", "MB", "gib", "x", " TB") }),
		"numbers.range":     func(s sampler) []*ast.Term { return []*ast.Term{s.small(), s.small()} },
		"numbers.range_step": func(s sampler) []*ast.Term {
			return []*ast.Term{s.small(), s.small(), of(s, num("1"), num("2"), num("7"), num("0"), num("-1"), num("1.5"))}
		},
		"format_int": func(s sampler) []*ast.Term {
			return []*ast.Term{s.number(), of(s, num("2"), num("8"), num("10"), num("16"), num("3"))}
		},
		"bits.lsh": func(s sampler) []*ast.Term { return []*ast.Term{s.number(), s.small()} },
		"bits.rsh": func(s sampler) []*ast.Term { return []*ast.Term{s.number(), s.small()} },

		"sprintf": func(s sampler) []*ast.Term {
			format := ""
			for range s.IntN(5) {
				format += of(s, "%v", "%s", "%d", "%q", "%5d", "%-8s|", "%.3f", "%x", "%[1]v", "%[2]*[1]d", "%*d", "%T", "%%", "%", " a ", "%+v", "%#v", "%e", "%c", "%t")
			}
			return []*ast.Term{str(format), arr(s.values(3, s.value)...)}
		},
		"strings.render_template": func(s sampler) []*ast.Term {
			values := ast.NewObject()
			for _, v := range s.values(4, s.document) {
				values.Insert(str(of(s, "a", "b", "c")), v)
			}
			return []*ast.Term{str(s.mutated(s.template(2))), ast.NewTerm(values)}
		},
		"strings.replace_n": func(s sampler) []*ast.Term {
			pairs := ast.NewObject()
			for range s.IntN(4) {
				pairs.Insert(str(s.letters("ab", 2)), str(s.letters("abc", 3)))
			}
			return []*ast.Term{ast.NewTerm(pairs), str(s.letters("aabbcé", 12))}
		},
		"internal.template_string": func(s sampler) []*ast.Term {
			var parts []*ast.Term
			for range s.IntN(5) {
				parts = append(parts, of(s, str(s.text()), ast.SetTerm(s.value(2)), ast.SetTerm(), ast.SetTerm(s.value(0), s.value(0))))
			}
			return []*ast.Term{arr(parts...)}
		},

		"glob.match": func(s sampler) []*ast.Term {
			separators := of(s, ast.NullTerm(), arr(), arr(str(".")), arr(str("/")), arr(str("."), str("é")))
			return []*ast.Term{str(s.mutated(s.glob(2))), separators, str(s.letters("aaab./é", 6))}
		},
		"regex.globs_match": func(s sampler) []*ast.Term { return strs(s.tokens(), s.tokens()) },
		"regex.is_valid":    one(func(s sampler) string { return s.regex(2) }),
		"regex.find_n": func(s sampler) []*ast.Term {
			return []*ast.Term{str(s.regex(2)), str(s.letters("aab1 é\n", 9)), of(s, num("-1"), num("0"), num("1"), num("2"), num("100"))}
		},
		"regex.find_all_string_submatch_n": func(s sampler) []*ast.Term {
			return []*ast.Term{str(s.regex(2)), str(s.letters("aab1 é\n", 9)), of(s, num("-1"), num("0"), num("1"), num("2"), num("100"))}
		},
		"regex.replace": func(s sampler) []*ast.Term {
			return strs(s.letters("aab1 é\n", 9), s.regex(2), of(s, "", "-", "$", "$$", "$1", "<$0>", "${1}x", "$1x", "éé"))
		},
		"regex.template_match": func(s sampler) []*ast.Term {
			template := ""
			for range s.IntN(4) {
				template += of(s, s.letters("ab.", 3), "{"+s.regex(1)+"}")
			}
			return strs(s.mutated(template), s.letters("aab1.", 5), "{", "}")
		},

		"time.add_date": func(s sampler) []*ast.Term {
			days := func() *ast.Term { return num(of(s, "0", "1", "2", "-3", "40", "2.0", "1.5")) }
			return []*ast.Term{s.time(), days(), days(), days()}
		},
		"time.diff":      func(s sampler) []*ast.Term { return []*ast.Term{s.time(), s.time()} },
		"semver.compare": func(s sampler) []*ast.Term { return strs(s.mutated(s.version()), s.mutated(s.version())) },
		"semver.is_valid": func(s sampler) []*ast.Term {
			return []*ast.Term{of(s, str(s.mutated(s.version())), s.value(1))}
		},
		"time.parse_ns": func(s sampler) []*ast.Term {
			at := of(s, [2]string{"RFC3339", "2026-12-29T10:00:00Z"}, [2]string{"2006-01-02", "2026-12-29"}, [2]string{"Mon Jan _2 15:04 2006", "Tue Dec 29 10:00 2026"}, [2]string{"15h", "2026-12-29"})
			return strs(at[0], s.mutated(at[1]))
		},
		"time.parse_rfc3339_ns": one(func(s sampler) string {
			return of(s, "2026-12-29T10:00:00Z", "2026-12-29T10:00:00.123456789+02:00", "2026-02-30T10:00:00Z", "9999-12-29T10:00:00Z")
		}),
		"time.parse_duration_ns": one(func(s sampler) string { return of(s, "1h2m3s", "1.5h", "-3ms", "2d", "1w2d3h", "1y", "5", "0", "1d1d") }),
	}
	for _, name := range []string{"regex.match", "re_match", "regex.split"} {
		out[name] = func(s sampler) []*ast.Term { return strs(s.regex(2), s.letters("aab1 é\n", 9)) }
	}
	for _, name := range []string{"graphql.is_valid", "graphql.parse", "graphql.parse_and_verify"} {
		out[name] = func(s sampler) []*ast.Term {
			return []*ast.Term{s.tree("graphql.parse_query", s.query(3)), s.tree("graphql.parse_schema", of(s, graphQLSchema, graphQLSchema, graphQLSchema, s.schema()))}
		}
	}
	out["graphql.parse_query"] = one(func(s sampler) string { return s.query(3) })
	out["graphql.parse_schema"] = one(sampler.schema)
	out["graphql.schema_is_valid"] = func(s sampler) []*ast.Term { return []*ast.Term{s.tree("graphql.parse_schema", s.schema())} }
	for _, name := range []string{"net.cidr_contains", "net.cidr_intersects", "net.cidr_overlap"} {
		out[name] = func(s sampler) []*ast.Term { return strs(s.mutated(s.cidr()), s.mutated(s.cidr())) }
	}
	for _, name := range []string{"time.clock", "time.date", "time.weekday", "time.format"} {
		out[name] = func(s sampler) []*ast.Term { return []*ast.Term{s.time()} }
	}
	for name, encoding := range map[string]*base64.Encoding{
		"base64.decode": base64.StdEncoding, "base64.is_valid": base64.StdEncoding, "base64url.decode": base64.URLEncoding,
	} {
		out[name] = one(func(s sampler) string { return encoding.EncodeToString([]byte(s.text())) })
	}
	return out
}

// regex returns a regular expression that is depth levels deep at most.
func (s sampler) regex(depth int) string {
	out := of(s, "", "", "", "", "^", "(?i)", "(?m)^", `\b`)
	for range s.IntN(4) {
		part := of(s, "a", "b", "ab", "é", ".", `\w`, `\d`, `\pL`, "[ab]", "[^a]", "[a-c1]", `\s`, "a|b", `\b`, "$", "(", "\xff")
		if depth > 0 && s.IntN(2) == 0 {
			part = of(s, "(", "(?:", "(?P<x>") + s.regex(depth-1) + ")"
		}
		out += part + of(s, "", "", "", "*", "+", "?", "*?", "{2}", "{0,2}", "{1,}")
	}
	return out + of(s, "", "", "", "$", "|b")
}

// glob returns a glob as glob.match takes it, which is depth levels deep at most.
func (s sampler) glob(depth int) string {
	out := ""
	for range s.IntN(5) {
		part := of(s, "a", "a", "b", ".", "/", "é", "*", "*", "**", "?", "[ab]", "[!a]", "[a-c]", "[!a-c]", "[\\]a]", "[]", "[a-b-c]", `\*`, `\`, ",", "}", "]")
		if depth > 0 && s.IntN(4) == 0 {
			part = "{" + s.glob(depth-1) + "," + s.glob(depth-1) + "}"
		}
		out += part
	}
	return out
}

// template returns a template of Go that is depth levels deep at most.
func (s sampler) template(depth int) string {
	out := ""
	for range s.IntN(4) {
		value := of(s, ".", ".a", ".a", ".b", ".c", "$", "$.a", "$x", "1", "3", `"é<"`, "nil", ".a.b", "(index .a 0)", "(len .a)", "(print .a 1 .b)", ".b.String", "(slice .a 1)")
		part := of(s, "text ", "{{"+value+"}}", "{{"+value+"}}", "{{$x := "+value+"}}", `{{printf "%v|%5d|%-3s" `+value+" .b .c}}", "{{html "+value+"}}", "{{js "+value+"}}", "{{urlquery "+value+"}}", "{{println "+value+" 2}}",
			"{{eq "+value+" .b}}", "{{and "+value+" .c}}", "{{or .c "+value+"}}", "{{not "+value+"}}", "{{len "+value+"}}", "{{- /* c */ -}}")
		if depth > 0 && s.IntN(2) == 0 {
			inner := s.template(depth - 1)
			part = of(s, "{{if "+value+"}}"+inner+"{{else}}-{{end}}", "{{with "+value+"}}"+inner+"{{end}}", "{{range "+value+"}}"+inner+",{{end}}", "{{range "+value+"}}"+inner+"{{else}}none{{end}}",
				"{{range $i, $x := "+value+"}}{{$i}}"+inner+"{{end}}", "{{range .a}}{{if .}}{{continue}}{{end}}"+inner+"{{break}}{{end}}", `{{define "t"}}`+inner+`{{end}}{{template "t" `+value+"}}")
		}
		out += part
	}
	return out
}

// tokens returns a glob as regex.globs_match takes it.
func (s sampler) tokens() string {
	out := ""
	for range s.IntN(6) {
		out += of(s, "a", "a", "b", "c", ".", ".", "[ab]", "[a-c]", "[b-bc]", "[]", "[a", "[-a]", `[\]a]`, `\.`, `\a`, "é", "]") + of(s, "", "", "*", "+", "*", "+")
	}
	return out + of(s, "", "", "", "", "", "", "*", `\`)
}

// digits returns a number as people write it.
func (s sampler) digits() string {
	return of(s, "1", "10", "1.5", "-2", "+3", "1e3", "0x1F", "007", ".5", "1.", "1_000", "Inf", "NaN", "", "12345678901234567890", "1e400")
}

// small returns a number for which a built-in does not make much.
func (s sampler) small() *ast.Term {
	return num(of(s, "0", "1", "2", "3", "5", "10", "-3", "40", "2.0", "1.5", "1e1"))
}

// time returns a time as the built-ins for these take it.
func (s sampler) time() *ast.Term {
	at := num(of(s, "0", "-1", "1e18", "1700000000000000000", "951782400000000001", "4102444800000000000", "-62135596800000000000", "1.5", "99999999999999999999999"))
	zone := str(of(s, "UTC", "UTC", "", "Nowhere/Else"))
	return of(s, at, arr(at, zone), arr(at, zone, str(of(s, "2006-01-02", "RFC3339Nano", "Mon", ""))))
}

// version returns a semantic version.
func (s sampler) version() string {
	return of(s, "1.2.3", "1.2.4", "1.10.0", "1.2.3-alpha.1", "1.2.3-alpha.beta", "1.2.3-alpha.10", "1.2.3+build.5", "0.0.0", "1.2", "01.2.3", "99999999999999999999.0.0")
}

// uri returns a URI.
func (s sampler) uri() string {
	return of(s, "https://user:pass@example.org:8443/a/b%20c?x=1&y=2#top", "http://[::1]/", "/a/b", "mailto:a@example.org", "", "//x", "http://a:b/", "https://é.example/ü")
}

// yaml returns a YAML text.
func (s sampler) yaml() string {
	return of(s, s.written(3), lines("a: 1", "b: [1, 2, {c: d}]"), lines("- a", "- b: 1", "  c: 2", "-", "  - x"), lines("a: &x {b: 1}", "c: *x", "d: [*x, *x]"),
		lines("a: |", "  one", "  two", "b: >", "  three"), lines("? a", ": 1"), lines("1: a", "true: b", "null: c"), "a: 1e3", "!!binary aGk=", "a: 2026-12-29",
		"\xff\xfea\x00:\x00 \x001\x00", "", "# c", "---\na\n---\nb", "a: 'x''y'", "a:\n\t- b", `"\x41"`)
}

// cidr returns an IP address or a network.
func (s sampler) cidr() string {
	return of(s, "10.0.0.0/8", "10.1.0.0/16", "10.1.2.0/24", "10.1.3.0/24", "10.1.2.3", "10.1.2.3/32", "0.0.0.0/0", "192.168.0.0/17", "192.168.128.0/17",
		"fd00::/8", "fd00::1", "fd00::1/128", "::ffff:10.1.2.0/120", "::/0", "255.255.255.255/32")
}

// cidrs returns up to n texts of networks that one returns.
func (s sampler) cidrs(n int, one func() string) []*ast.Term {
	out := []*ast.Term{}
	for range s.IntN(n + 1) {
		out = append(out, str(one()))
	}
	return out
}

// graph returns the operands of the built-ins for graphs.
func (s sampler) graph() []*ast.Term {
	node := func() *ast.Term {
		return of(s, str("a"), str("b"), str("c"), str("d"), num("1"), num("1.0"), arr(str("a")))
	}
	some := func() *ast.Term {
		var all []*ast.Term
		for range s.IntN(4) {
			all = append(all, node())
		}
		return of(s, arr(all...), ast.SetTerm(all...))
	}
	graph := ast.NewObject()
	for range s.IntN(7) {
		graph.Insert(node(), of(s, some(), some(), some(), some(), some(), ast.NullTerm(), ast.ObjectTerm()))
	}
	return []*ast.Term{ast.NewTerm(graph), some()}
}

// patch returns the operands of json.patch.
func (s sampler) patch() []*ast.Term {
	doc := of(s, s.document(4), ast.NewTerm(s.object(4, s.value)))
	var all []*ast.Term
	for range s.IntN(5) {
		op := ast.NewObject()
		op.Insert(str("op"), str(of(s, "add", "add", "add", "remove", "replace", "copy", "move", "test", "other")))
		op.Insert(str("path"), s.pathIn(doc.Value))
		if s.IntN(10) > 0 {
			op.Insert(str("value"), s.document(2))
			op.Insert(str("from"), s.pathIn(doc.Value))
		}
		all = append(all, ast.NewTerm(op))
	}
	return []*ast.Term{doc, arr(all...)}
}

// pathIn returns a path that leads to a value within v most of the time.
func (s sampler) pathIn(v ast.Value) *ast.Term {
	if s.IntN(8) == 0 {
		return s.path()
	}
	text := ""
	for s.IntN(4) > 0 {
		var names []*ast.Term
		switch v := v.(type) {
		case ast.Object:
			names = append(v.Keys(), str("new"))
		case *ast.Array:
			for i := range v.Len() {
				names = append(names, num(strconv.Itoa(i)))
			}
			names = append(names, str("-"))
		}
		if len(names) == 0 {
			break
		}
		name := of(s, names...)
		word, ok := name.Value.(ast.String)
		if !ok {
			word = ast.String(name.String())
		}
		text += "/" + strings.ReplaceAll(strings.ReplaceAll(string(word), "~", "~0"), "/", "~1")
		if v, _ = v.Find(ast.Ref{name}); v == nil {
			break
		}
	}
	return str(text)
}

// module returns a module of Rego.
func (s sampler) module() string {
	out := "package a.b\n"
	for range s.IntN(4) {
		out += of(s, "# a comment", "import data.x as y", "p := 1", "p contains x if some x in input.a", `q[x] := sprintf("%d", [x]) if x := 1.50`, "default r := {\"a\": [1, 2]}",
			"r := y if {\n\tnot input.a[_] == 2\n\tevery z in [1] { z > 0 }\n}", "f(x) := x + 1 if x < 2 else := `raw`", `s := {x: y | some x, y in input} with input as {"a": null}`,
			`t := $"{input.a} b"`, "p := 12345678901234567890", "p := (") + "\n"
	}
	return out
}

// schema returns a schema of GraphQL.
func (s sampler) schema() string {
	arguments := func() string {
		return of(s, "", "", "", "(x: Int)", "(x: Int! = 1, y: [E!] = [ONE])", `(n: N = {x: 1, list: [{x: 2}], text: "a\nb"}, x: Float = 1.5)`, "(x: Boolean = true, y: String = null)")
	}
	uses := func() string {
		return of(s, "", "", "", " @deprecated", ` @d(x: 1)`, ` @deprecated(reason: """no "more" """) @d`)
	}
	fields := func() string {
		out := of(s, "", "", "a: Int ")
		for range s.IntN(4) {
			out += of(s, "", "", `"a text" `, "# a comment\n") + of(s, "a", "b", "c", "id") + arguments() + ": " + of(s, "Int", "String!", "[Int!]!", "A", "B", "[A]", "I", "U", "E", "[[E]]", "None") + uses() + of(s, " ", ", ", "\n")
		}
		return "{" + out + "}"
	}
	out := "type Query" + of(s, "", " @d") + fields()
	for range s.IntN(9) {
		out += "\n" + of(s, "type A"+uses()+fields(), "type A implements I"+fields(), "type B implements I & J "+uses()+fields(), "interface I"+fields(), "interface J implements I"+fields(), "union U = A | B", "union U"+uses()+" = | A",
			"enum E"+uses()+" {ONE \"two\" TWO"+uses()+"}", "input N {x: Int = 1 list: [N!] text: String"+uses()+"}", "scalar Time"+uses(), "directive @d(x: Int) repeatable on FIELD | FIELD_DEFINITION", "directive @e on | QUERY",
			"extend type Query "+fields(), "extend enum E {THREE}", "extend union U = B", "extend type A @d", "schema {query: Query}", `"""\n  a text\n  """ schema @d {query: Query mutation: A}`, "extend schema @d", "type B", "subscription")
	}
	return out
}

// graphQLSchema is a schema of GraphQL with which valid queries go.
const graphQLSchema = `"""A text""" schema @d {query: Query mutation: M}
directive @d(x: Int, n: N) repeatable on SCHEMA | OBJECT | FIELD_DEFINITION | QUERY | FIELD | FRAGMENT_SPREAD | INLINE_FRAGMENT | FRAGMENT_DEFINITION | VARIABLE_DEFINITION
type Query @d(n: {x: 1}) {a: A i: I u: U e(l: [E!] = [ONE]): E n(n: N = {x: 1}): Int v(x: Int): String @deprecated(reason: "a\"b") l(l: [[Int]]): [[Int!]!]}
type M {a(x: Int! = 1): A}
interface J {id: ID}
interface I implements J {id: ID "the next one" a(x: Int = 1): A}
type A implements I & J {id: ID a(x: Int = 1): A b: [B!]!} # a comment
type B {id: ID u: [U]}
union U = A | B
enum E {ONE TWO @deprecated}
input N {x: Int = 1 list: [N!] text: String}
scalar Time
extend type A {t: Time}`

// query returns a query for graphQLSchema that is depth levels deep at most. Now and then
// something in it does not fit.
func (s sampler) query(depth int) string {
	uses := func() string {
		return of(s, "", "", "", "", " @d", " @d(x: 1) @d(n: {text: \"a\"})", " @skip(if: true)", " @include(if: $w)")
	}
	// The fields of each type, and the type of what is in each one.
	fields := map[string][][2]string{
		"Query": {
			{"a", "A"},
			{"i", "I"},
			{"u", "U"},
			{"e"},
			{"e2: e(l: [ONE, TWO])"},
			{"e3: e(l: ONE)"},
			{`n(n: {x: 2, list: [{text: """a "b" """}, {}]})`},
			{"n2: n(n: null)"},
			{"n3: n(n: $n)"},
			{"v(x: -1)"},
			{"l(l: [[1, 2], []])"},
			{"l2: l(l: $l)"},
			{"__schema", "__Schema"},
			{"__typename"},
		},
		"A":        {{"id"}, {"id"}, {"a", "A"}, {"a2: a(x: 2)", "A"}, {"b", "B"}, {"t"}, {"...F"}, {"... on I", "I"}, {"...", "A"}},
		"I":        {{"id"}, {"id"}, {"a", "A"}, {"... on A", "A"}, {"...G"}, {"__typename"}},
		"U":        {{"__typename"}, {"... on A", "A"}, {"... on B", "B"}, {"...F"}, {"...G"}},
		"B":        {{"id"}, {"u", "U"}},
		"__Schema": {{"queryType{name}"}, {"types{name fields{name type{ofType{name}}}}"}},
	}
	var set func(name string, depth int) string
	set = func(name string, depth int) string {
		out := of(s, "", "__typename ")
		for range 1 + s.IntN(4) {
			field := of(s, fields[name]...)
			if s.IntN(40) == 0 {
				field = of(s, [2]string{"none"}, [2]string{"id", "A"}, [2]string{"... on B", "B"}, [2]string{"...H"}, [2]string{"id: a", "A"}, [2]string{"a"}, [2]string{"a(x: ONE, y: 1)", "A"})
			}
			if depth <= 0 && (field[1] != "" || strings.HasPrefix(field[0], "...")) {
				field = [2]string{"__typename"}
			}
			out += field[0] + uses()
			if field[1] != "" {
				out += set(field[1], depth-1)
			}
			out += of(s, " ", ", ", "\n", "# a comment\n")
		}
		return "{" + out + "}"
	}
	out := set("Query", depth)
	if strings.Contains(out, "...F") {
		out += "\nfragment F on A" + uses() + of(s, set("A", 0), "{b"+set("B", 0)+" ...G}")
	}
	if strings.Contains(out, "...G") {
		out += "\nfragment G on I" + uses() + set("I", 0)
	}
	variables := ""
	for _, v := range []string{"$w: Boolean! @d ", "$n: N = {list: [{x: 1}, {}]} ", "$l: [[Int]] = [[1]] "} {
		if strings.Contains(out, v[:2]) {
			variables += v
		}
	}
	if variables != "" {
		variables = "(" + variables + ")"
	}
	return of(s, "query", "query Q", `"a text" query Q`) + variables + of(s, "", "", " @d") + out
}

// tree returns text, or half of the time what the built-in parse makes of it.
func (s sampler) tree(parse, text string) *ast.Term {
	out := str(s.mutated(text))
	if s.IntN(2) == 0 {
		_ = topdown.GetBuiltin(parse)(topdown.BuiltinContext{}, strs(text), func(t *ast.Term) error {
			out = t
			return nil
		}) // What is no GraphQL stays a text.
	}
	return out
}

// TestSamplesAreTheSame checks that two samplers of a built-in make the same operands.
func TestSamplesAreTheSame(t *testing.T) {
	first, second := newSampler("sort"), newSampler("sort")
	for range 100 {
		if x, y := first.value(4), second.value(4); x.String() != y.String() {
			t.Fatalf("%v and %v, want the same", x, y)
		}
	}
	if x, y := fmt.Sprint(newSampler("sort").value(4)), fmt.Sprint(newSampler("max").value(4)); x == y {
		t.Errorf("two built-ins get %v, want different values", x)
	}
}
