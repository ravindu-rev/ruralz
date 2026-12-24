// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/api/openapi"
)

// committed is the generated file of the repository.
const committed = "../../../console/src/api/schema.gen.ts"

// TestGeneratedUpToDate fails when the OpenAPI document changed without
// regenerating the Console's types, or when the file was edited by hand.
func TestGeneratedUpToDate(t *testing.T) {
	want, err := generate(t.Context(), openapi.Document())
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(committed)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("%s is stale; run go generate ./internal/tool/consolegen", committed)
	}
}

// document returns an OpenAPI document of schemas and paths, each indented
// under its section.
func document(schemas, paths string) string {
	in := func(s string, n int) string {
		var b strings.Builder
		for _, line := range strings.Split(strings.Trim(s, "\n"), "\n") {
			b.WriteString(strings.Repeat(" ", n) + line + "\n")
		}
		return b.String()
	}
	return "openapi: 3.1.0\npaths:\n" + in(paths, 2) + "components:\n  parameters:\n    ID:\n      name: id\n      in: path\n      required: true\n      schema:\n        type: string\n" +
		"    TOTP:\n      name: X-Ruralz-TOTP\n      in: header\n      schema:\n        type: string\n" +
		"  responses:\n    Done:\n      description: Done.\n  schemas:\n    Role:\n      type: string\n      enum: [viewer, site-admin]\n" +
		"      x-ruralz-includes:\n        site-admin: [viewer]\n" + in(schemas, 4)
}

// ping is a path that every document of these tests may hold.
const ping = `
/api/v1/ping:
  get:
    operationId: ping.get
    x-ruralz-role: viewer
    x-ruralz-step-up: false
    responses:
      "204":
        description: Pong.
`

// TestSchemas maps each kind of schema to its type.
func TestSchemas(t *testing.T) {
	for _, tc := range []struct{ name, schema, want string }{
		{"object", "T:\n  type: object\n  required: [a]\n  properties:\n    a:\n      type: string\n    b:\n      type: integer\n", "export interface T {\n  a: string;\n  b?: number;\n}\n"},
		{"time", "T:\n  type: string\n  format: date-time\n", "export type T = DateTime;\n"},
		{"number and boolean", "T:\n  type: object\n  properties:\n    a:\n      type: number\n    b:\n      type: boolean\n", "export interface T {\n  a?: number;\n  b?: boolean;\n}\n"},
		{"list", "T:\n  type: array\n  items:\n    type: string\n", "export type T = readonly string[];\n"},
		{"list of a list", "T:\n  type: array\n  items:\n    type: array\n    items:\n      type: string\n", "export type T = readonly (readonly string[])[];\n"},
		{"list of an enumeration", "T:\n  type: array\n  items:\n    enum: [a, b]\n", "export type T = readonly (\"a\" | \"b\")[];\n"},
		{"list of objects", "T:\n  type: array\n  items:\n    type: object\n    properties:\n      a:\n        enum: [x, y]\n", "export type T = readonly {\n  a?: \"x\" | \"y\";\n}[];\n"},
		{"list of anything", "T:\n  type: array\n", "export type T = readonly unknown[];\n"},
		{"map", "T:\n  type: object\n  additionalProperties:\n    type: string\n", "export type T = Readonly<Record<string, string>>;\n"},
		{"open object", "T:\n  type: object\n", "export type T = Readonly<Record<string, unknown>>;\n"},
		{"anything", "T:\n  description: Any value.\n", "/** Any value. */\nexport type T = unknown;\n"},
		{"reference", "T:\n  type: object\n  properties:\n    role:\n      $ref: \"#/components/schemas/Role\"\n", "export interface T {\n  role?: Role;\n}\n"},
		{"all of", "T:\n  allOf:\n    - $ref: \"#/components/schemas/Role\"\n    - oneOf:\n        - type: string\n        - type: integer\n", "export type T = Role & (string | number);\n"},
		{"any of", "T:\n  anyOf:\n    - type: string\n    - type: \"null\"\n", "export type T = string | null;\n"},
		{"several types", "T:\n  type: [string, \"null\"]\n", "export type T = string | null;\n"},
		{"constant", "T:\n  const: true\n", "export type T = true;\n"},
		{"enumeration", "T:\n  type: string\n  enum: [\"a b\", \"c\"]\n", "export type T = \"a b\" | \"c\";\n\n/** The values of T. */\nexport const tValues: readonly T[] = [\n  \"a b\",\n  \"c\",\n];\n"},
		{"a member that is no identifier", "T:\n  type: object\n  properties:\n    x-y:\n      type: string\n", "export interface T {\n  \"x-y\"?: string;\n}\n"},
		{"nested object", "T:\n  type: object\n  properties:\n    in:\n      type: object\n      description: Inner.\n      required: [a]\n      properties:\n        a:\n          type: string\n", "export interface T {\n  /** Inner. */\n  in?: {\n    a: string;\n  };\n}\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := generate(t.Context(), []byte(document(tc.schema, ping)))
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(got), "\n"+tc.want+"\n/** The bounds of what a request sends, by schema and member. */") {
				t.Errorf("generated\n%s\nwithout\n%s", got, tc.want)
			}
		})
	}
}

// TestRoleIncludes writes the roles each role includes, none for one the
// document does not list, and refuses a name that is no role.
func TestRoleIncludes(t *testing.T) {
	doc := document("T:\n  type: string\n", ping)
	got, err := generate(t.Context(), []byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	if want := "roleIncludes: Readonly<Record<Role, readonly Role[]>> = {\n  viewer: [],\n  \"site-admin\": [\"viewer\"],\n};\n"; !strings.Contains(string(got), want) {
		t.Errorf("generated\n%s\nwithout\n%s", got, want)
	}
	for name, tc := range map[string]struct{ old, with, want string }{
		"no list":             {"      x-ruralz-includes:\n        site-admin: [viewer]\n", "", "has no x-ruralz-includes"},
		"an unknown role":     {"site-admin: [viewer]", "root: [viewer]", "names root, which is no role"},
		"an unknown included": {"site-admin: [viewer]", "site-admin: [reader]", "names reader, which is no role"},
	} {
		if _, err := generate(t.Context(), []byte(strings.Replace(doc, tc.old, tc.with, 1))); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: generate = %v, want %q", name, err, tc.want)
		}
	}
}

// TestLimits writes the bounds of the members that requests send, those of
// a schema that another one refers to included, and none that only an
// answer has.
func TestLimits(t *testing.T) {
	schemas := "Sent:\n  type: object\n  properties:\n    name:\n      type: string\n      pattern: \"^a\\\\.b$\"\n      maxLength: 8\n    free:\n      type: string\n" +
		"    part:\n      $ref: \"#/components/schemas/Part\"\n    forever:\n      type: boolean\n      x-ruralz-operations: [ping.get]\n" +
		"Part:\n  type: object\n  properties:\n    days:\n      type: integer\n      minimum: 1\n      maximum: 9\n      default: 3\n" +
		"Answer:\n  type: object\n  properties:\n    code:\n      type: string\n      maxLength: 4\n"
	paths := ping + `
/api/v1/sent:
  post:
    operationId: sent.create
    x-ruralz-role: viewer
    x-ruralz-step-up: false
    requestBody:
      content:
        application/json:
          schema:
            $ref: "#/components/schemas/Sent"
    responses:
      "200":
        description: Done.
        content:
          application/json:
            schema:
              $ref: "#/components/schemas/Answer"
`
	got, err := generate(t.Context(), []byte(document(schemas, paths)))
	if err != nil {
		t.Fatal(err)
	}
	want := `export const limits = {
  Sent: {
    name: { maxLength: 8, pattern: "^a\\.b$" },
    forever: { operations: ["ping.get"] },
  },
  Part: {
    days: { minimum: 1, maximum: 9, default: 3 },
  },
} as const;
`
	if !strings.Contains(string(got), want) {
		t.Errorf("generated\n%s\nwithout\n%s", got, want)
	}
}

// TestLongEnumeration puts one value a line, in the type and in its values.
func TestLongEnumeration(t *testing.T) {
	names := []string{"alpha-alpha-alpha", "beta-beta-beta-beta", "gamma-gamma-gamma", "delta-delta-delta-delta", "epsilon-epsilon"}
	got, err := generate(t.Context(), []byte(document("Long:\n  type: string\n  enum: ["+strings.Join(names, ", ")+"]\n", ping)))
	if err != nil {
		t.Fatal(err)
	}
	if want := "export type Long =\n  | \"" + strings.Join(names, "\"\n  | \"") + "\";\n"; !strings.Contains(string(got), want) {
		t.Errorf("generated\n%s\nwithout\n%s", got, want)
	}
}

// TestComments wraps a long description and keeps the comment closed.
func TestComments(t *testing.T) {
	long := strings.TrimSpace(strings.Repeat("a word ", 20))
	got, err := generate(t.Context(), []byte(document("T:\n  type: string\n  description: \""+long+" */ end\"\n", ping)))
	if err != nil {
		t.Fatal(err)
	}
	at := strings.Index(string(got), "/**\n * a word")
	if at < 0 {
		t.Fatalf("no wrapped comment in\n%s", got)
	}
	block, _, _ := strings.Cut(string(got[at:]), "export type T")
	if strings.Count(block, "*/") != 1 || !strings.HasSuffix(block, "end\n */\n") {
		t.Errorf("comment = %q", block)
	}
	for _, line := range strings.Split(block, "\n") {
		if len(line) > lineWidth {
			t.Errorf("a line of %d characters: %q", len(line), line)
		}
	}
}

// TestOperations types what each operation takes and answers and lists its
// row of the registry.
func TestOperations(t *testing.T) {
	const paths = `
/api/v1/things:
  get:
    operationId: things.list
    summary: The things.
    x-ruralz-role: viewer
    x-ruralz-scoped: true
    x-ruralz-step-up: false
    parameters:
      - name: limit
        in: query
        description: At most this many.
        schema:
          type: integer
    responses:
      "200":
        description: The things.
        content:
          application/json:
            schema:
              type: array
              items:
                type: string
      default:
        description: A problem.
  post:
    operationId: things.push
    x-ruralz-role: admin
    x-ruralz-step-up: false
    requestBody:
      content:
        application/x-tar:
          schema:
            type: string
    responses:
      "200":
        description: Known.
        content:
          application/json:
            schema:
              type: string
      "201":
        description: Made.
        content:
          application/json:
            schema:
              type: string
/api/v1/things/{id}:
  parameters:
    - $ref: "#/components/parameters/ID"
  delete:
    operationId: things.delete
    x-ruralz-role: admin
    x-ruralz-step-up: true
    parameters:
      - $ref: "#/components/parameters/TOTP"
    responses:
      "204":
        $ref: "#/components/responses/Done"
  put:
    operationId: things.sign-in
    security: []
    x-ruralz-role: ""
    x-ruralz-step-up: false
    requestBody:
      content:
        application/json:
          schema:
            type: object
            properties:
              a:
                type: string
    responses:
      "200":
        description: A file.
        content:
          application/x-ndjson:
            schema:
              type: string
`
	got, err := generate(t.Context(), []byte(document("Unused:\n  type: string\n", paths)))
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		"a query and an answer": `  /** The things. */
  "things.list": {
    query: {
      /** At most this many. */
      limit?: number;
    };
    answer: readonly string[];
  };
`,
		"a body of another media type and one answer type": `  "things.push": {
    body: Blob;
    answer: string;
  };
`,
		"a shared path parameter and no content": `  "things.delete": {
    path: {
      id: string;
    };
    answer?: never;
  };
`,
		"a JSON body and a download": `  "things.sign-in": {
    path: {
      id: string;
    };
    body: {
      a?: string;
    };
    download: "application/x-ndjson";
  };
`,
		"a scoped row": `  "things.list": {
    method: "GET",
    path: "/api/v1/things",
    role: "viewer",
    scoped: true,
    stepUp: false,
    public: false,
  },
`,
		"a row with its body's media type": `  "things.push": {
    method: "POST",
    path: "/api/v1/things",
    role: "admin",
    scoped: false,
    stepUp: false,
    public: false,
    bodyMedia: "application/x-tar",
  },
`,
		"a step-up row": `  "things.delete": {
    method: "DELETE",
    path: "/api/v1/things/{id}",
    role: "admin",
    scoped: false,
    stepUp: true,
    public: false,
  },
`,
		"a public row": `  "things.sign-in": {
    method: "PUT",
    path: "/api/v1/things/{id}",
    role: "",
    scoped: false,
    stepUp: false,
    public: true,
  },
`,
	} {
		if !strings.Contains(string(got), want) {
			t.Errorf("%s: generated\n%s\nwithout\n%s", name, got, want)
		}
	}
}

// TestRefusals: what the generator does not know fails with its line
// rather than yielding a wrong type.
func TestRefusals(t *testing.T) {
	op := func(rest string) string {
		return "/api/v1/x:\n  get:\n    operationId: x.get\n    x-ruralz-role: viewer\n    x-ruralz-step-up: false\n" + rest
	}
	const done = "    responses:\n      \"204\":\n        description: Done.\n"
	for _, tc := range []struct{ name, schemas, paths, want string }{
		{"an unknown keyword", "T:\n  type: string\n  nullable: true\n", ping, "the schema keyword nullable"},
		{"an unknown keyword of a member", "T:\n  type: object\n  properties:\n    a:\n      not:\n        type: string\n", ping, "the schema keyword not"},
		{"an unknown type", "T:\n  type: file\n", ping, `the type "file"`},
		{"two shapes", "T:\n  type: object\n  properties:\n    a:\n      type: string\n  allOf:\n    - type: string\n", ping, "both properties and allOf"},
		{"members without a type", "T:\n  properties:\n    a:\n      type: string\n", ping, "needs a type"},
		{"a reference to nothing", "T:\n  $ref: \"#/components/schemas/Missing\"\n", ping, "resolves to nothing"},
		{"a reference elsewhere", "T:\n  $ref: \"other.yaml#/T\"\n", ping, "resolves to nothing"},
		{"an empty enumeration", "T:\n  enum: []\n", ping, "needs parts"},
		{"an enumeration of objects", "T:\n  enum:\n    - a: b\n", ping, "a literal is a scalar"},
		{"a required member without a schema", "T:\n  type: object\n  required: [b]\n  properties:\n    a:\n      type: string\n", ping, "the required member b"},
		{"a taken name", "Blob:\n  type: string\n", ping, "schema name Blob"},
		{"a name that is no type name", "a-b:\n  type: string\n", ping, "schema name a-b"},
		{"a schema that is no object", "T: text\n", ping, "a schema is an object"},
		{"an operation without a name", "T:\n  type: string\n", "/api/v1/x:\n  get:\n    x-ruralz-role: viewer\n" + done, "has no operationId"},
		{"an operation without a role", "T:\n  type: string\n", "/api/v1/x:\n  get:\n    operationId: x.get\n    x-ruralz-step-up: false\n" + done, "x.get has no x-ruralz-role"},
		{"an operation without its step-up flag", "T:\n  type: string\n", "/api/v1/x:\n  get:\n    operationId: x.get\n    x-ruralz-role: viewer\n" + done, "x.get has no x-ruralz-step-up"},
		{"one operation twice", "T:\n  type: string\n", ping + strings.Replace(ping, "/api/v1/ping", "/api/v1/pong", 1), "documented twice"},
		{"a path parameter without documentation", "T:\n  type: string\n", strings.Replace(op(done), "/api/v1/x", "/api/v1/x/{id}", 1), "path parameters []"},
		{"a parameter in a cookie", "T:\n  type: string\n", op("    parameters:\n      - name: c\n        in: cookie\n        schema:\n          type: string\n" + done), `in "cookie"`},
		{"a parameter without a schema", "T:\n  type: string\n", op("    parameters:\n      - name: q\n        in: query\n" + done), "has no schema"},
		{"no successful answer", "T:\n  type: string\n", op("    responses:\n      default:\n        description: A problem.\n"), "no successful answer"},
		{"a body of two media types", "T:\n  type: string\n", op("    requestBody:\n      content:\n        application/json:\n          schema:\n            type: string\n        text/plain:\n          schema:\n            type: string\n" + done), "needs one media type"},
		{"an answer of JSON and a file", "T:\n  type: string\n", op("    responses:\n      \"200\":\n        description: Two.\n        content:\n          application/json:\n            schema:\n              type: string\n          text/plain:\n            schema:\n              type: string\n"), "answers both JSON and text/plain"},
		{"an unknown member of a path", "T:\n  type: string\n", "/api/v1/x:\n  trace:\n    operationId: x.trace\n", "the member trace"},
		{"a document with an anchor", "T: &t\n  type: string\n", ping, "RZ-CFG-003"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := generate(t.Context(), []byte(document(tc.schemas, tc.paths)))
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), documentName+":") {
				t.Errorf("generate = %v, want %q with its line", err, tc.want)
			}
		})
	}
	for name, src := range map[string]string{
		"no schemas": "openapi: 3.1.0\npaths: {}\n",
		"no Role":    "openapi: 3.1.0\npaths: {}\ncomponents:\n  schemas:\n    T:\n      type: string\n",
		"no paths":   "openapi: 3.1.0\ncomponents:\n  schemas:\n    Role:\n      type: string\n",
		"nothing":    "",
	} {
		if _, err := generate(t.Context(), []byte(src)); err == nil {
			t.Errorf("%s: generate passed", name)
		}
	}
}

// TestRun writes the committed file's bytes to -out, which it needs.
func TestRun(t *testing.T) {
	if err := run(t.Context(), ""); err == nil {
		t.Error("run without -out passed")
	}
	out := filepath.Join(t.TempDir(), "api", "schema.gen.ts")
	if err := run(t.Context(), out); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(out) //nolint:gosec // G304: a file under the test's own directory.
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile(committed)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) || !strings.HasPrefix(string(got), "// Code generated by consolegen. DO NOT EDIT.\n") {
		t.Error("run did not write the generated file")
	}
}
