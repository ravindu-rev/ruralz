// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package check

import (
	"slices"
	"strings"

	"github.com/open-policy-agent/opa/v1/ast"
)

// Allowed returns the built-ins a Rego module may call: every built-in OPA
// v1.23.3 declares deterministic, except those Excluded names
// (docs/architecture/08-security-and-identity.md "Authorization",
// docs/adr/0019-expressions-authorization-comprehension-stop.md). Adding
// one amends ADR-0019, and TestAllowlistPinsOPA fails until every built-in
// of the linked OPA is in exactly one of Allowed and Excluded.
func Allowed() []string {
	return []string{
		"abs", "all", "and", "any", "array.concat", "array.flatten", "array.reverse", "array.slice", "assign",
		"base64.decode", "base64.encode", "base64.is_valid", "base64url.decode", "base64url.encode",
		"base64url.encode_no_pad", "bits.and", "bits.lsh", "bits.negate", "bits.or", "bits.rsh", "bits.xor", "cast_array",
		"cast_boolean", "cast_null", "cast_object", "cast_set", "cast_string", "ceil", "concat", "contains", "count",
		"crypto.hmac.equal", "crypto.hmac.md5", "crypto.hmac.sha1", "crypto.hmac.sha256", "crypto.hmac.sha512", "crypto.md5",
		"crypto.sha1", "crypto.sha256", "crypto.x509.parse_certificate_request", "crypto.x509.parse_certificates", "div",
		"endswith", "eq", "equal", "floor", "format_int", "glob.match", "glob.quote_meta", "graph.reachable",
		"graph.reachable_paths", "graphql.is_valid", "graphql.parse", "graphql.parse_and_verify", "graphql.parse_query",
		"graphql.parse_schema", "graphql.schema_is_valid", "gt", "gte", "hex.decode", "hex.encode", "indexof", "indexof_n",
		"internal.member_2", "internal.member_3", "internal.template_string", "internal.test_case", "intersection",
		"io.jwt.decode", "io.jwt.verify_eddsa", "io.jwt.verify_es256", "io.jwt.verify_es384", "io.jwt.verify_es512",
		"io.jwt.verify_hs256", "io.jwt.verify_hs384", "io.jwt.verify_hs512", "io.jwt.verify_ps256", "io.jwt.verify_ps384",
		"io.jwt.verify_ps512", "io.jwt.verify_rs256", "io.jwt.verify_rs384", "io.jwt.verify_rs512", "is_array", "is_boolean",
		"is_null", "is_number", "is_object", "is_set", "is_string", "json.filter", "json.is_valid", "json.marshal",
		"json.marshal_with_options", "json.patch", "json.pointer_escape", "json.remove", "json.unmarshal", "lower", "lt",
		"lte", "max", "min", "minus", "mul", "neq", "net.cidr_contains", "net.cidr_contains_matches", "net.cidr_expand",
		"net.cidr_intersects", "net.cidr_is_valid", "net.cidr_merge", "net.cidr_overlap", "numbers.range",
		"numbers.range_step", "object.filter", "object.get", "object.keys", "object.remove", "object.subset", "object.union",
		"object.union_n", "or", "plus", "product", "re_match", "regex.find_all_string_submatch_n", "regex.find_n",
		"regex.globs_match", "regex.is_valid", "regex.match", "regex.replace", "regex.split", "regex.template_match",
		"rego.metadata.chain", "rego.metadata.rule", "rego.parse_module", "rem", "replace", "round", "semver.compare",
		"semver.is_valid", "set_diff", "sort", "split", "sprintf", "startswith", "strings.any_prefix_match",
		"strings.any_suffix_match", "strings.count", "strings.render_template", "strings.replace_n", "strings.reverse",
		"strings.split_n", "substring", "sum", "time.add_date", "time.clock", "time.date", "time.diff", "time.format",
		"time.parse_duration_ns", "time.parse_ns", "time.parse_rfc3339_ns", "time.weekday", "to_number", "trim", "trim_left",
		"trim_prefix", "trim_right", "trim_space", "trim_suffix", "type_name", "union", "units.parse", "units.parse_bytes",
		"upper", "uri.is_valid", "uri.parse", "urlquery.decode", "urlquery.decode_object", "urlquery.encode",
		"urlquery.encode_object", "uuid.parse", "walk", "yaml.is_valid", "yaml.marshal", "yaml.unmarshal",
	}
}

// Excluded returns the built-ins of OPA v1.23.3 a Rego module may not
// call, each with why: those OPA declares nondeterministic, which call out
// or read the clock, randomness or the process; those that verify against
// the current time or take key material; and debugging output. A module
// calling one fails to compile (RZ-CFG-053).
func Excluded() map[string]string {
	const (
		nondeterministic = "nondeterministic: it calls out or reads the clock, randomness or the process"
		clock            = "it verifies against the current time"
		key              = "it takes key material"
		output           = "debugging output"
	)
	return map[string]string{
		"http.send":              nondeterministic,
		"io.jwt.decode_verify":   nondeterministic,
		"io.jwt.encode_sign":     nondeterministic,
		"io.jwt.encode_sign_raw": nondeterministic,
		"json.match_schema":      nondeterministic,
		"json.verify_schema":     nondeterministic,
		"net.lookup_ip_addr":     nondeterministic,
		"opa.runtime":            nondeterministic,
		"rand.intn":              nondeterministic,
		"time.now_ns":            nondeterministic,
		"uuid.rfc4122":           nondeterministic,
		"crypto.x509.parse_and_verify_certificates":              clock,
		"crypto.x509.parse_and_verify_certificates_with_options": clock,
		"crypto.parse_private_keys":                              key,
		"crypto.x509.parse_keypair":                              key,
		"crypto.x509.parse_rsa_private_key":                      key,
		"providers.aws.sign_req":                                 key,
		"print":                                                  output,
		"internal.print":                                         output,
		"trace":                                                  output,
	}
}

// constant returns the Allowed built-ins whose work does not grow with the values of a
// call. A Node runs OPA's own functions for these.
func constant() []string {
	return []string{
		"assign", "cast_boolean", "cast_null", "cast_object", "cast_string", "eq", "internal.test_case", "is_array",
		"is_boolean", "is_null", "is_number", "is_object", "is_set", "is_string", "rego.metadata.chain",
		"rego.metadata.rule", "type_name", "uuid.parse",
	}
}

// Counted returns the Allowed built-ins of which a Node counts the work
// (docs/architecture/08-security-and-identity.md "Authorization"), which are all whose
// work grows with the values of a call. Each is there by the name that Rego has for it,
// with the declaration under which a compiled Program calls it. Its own name is one
// that no Rego can write, so that a Node can tell it from OPA's function.
func Counted() map[string]*ast.Builtin {
	out := map[string]*ast.Builtin{}
	uncounted := constant()
	for _, b := range Capabilities().Builtins {
		if slices.Contains(uncounted, b.Name) {
			continue
		}
		decl := *b
		// A name without a dot is a reference of one part, whose text is the name.
		decl.Name = "ruralz:" + strings.ReplaceAll(b.Name, ".", ":")
		decl.Infix = ""
		decl.CanSkipBctx = false // The context of a call holds what counts its work.
		out[b.Name] = &decl
	}
	return out
}

// Capabilities returns the capabilities every authz.opa module compiles
// under: OPA's own, with only the Allowed built-ins and no network access.
func Capabilities() *ast.Capabilities {
	caps := ast.CapabilitiesForThisVersion()
	allowed := Allowed()
	slices.Sort(allowed)
	kept := caps.Builtins[:0]
	for _, b := range caps.Builtins {
		if _, ok := slices.BinarySearch(allowed, b.Name); ok {
			kept = append(kept, b)
		}
	}
	caps.Builtins = kept
	caps.AllowNet = []string{}
	return caps
}
