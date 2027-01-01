// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rest

import (
	"bytes"
	"context"
	"encoding"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/schemaidx"
	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/backup"
	"github.com/ravindu-rev/ruralz/internal/control/conversion"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/control/gitops"
	"github.com/ravindu-rev/ruralz/internal/control/gitsig"
	"github.com/ravindu-rev/ruralz/internal/control/keys"
	revocations "github.com/ravindu-rev/ruralz/internal/control/revocation"
	"github.com/ravindu-rev/ruralz/internal/control/rollout"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/revocation"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// componentSchemas is where the document's named schemas are, as a $ref
// writes it.
const componentSchemas = "#/components/schemas/"

// schemaType holds a schema to the server: to the Go type whose JSON form
// it describes or, for a type that encodes itself, to JSON forms that show
// all it may hold and the least it always does. A request is marked,
// because its schema requires what the server refuses to do without
// rather than what it always sends; read decodes one that no Go type
// describes, as the server reads it member by member.
type schemaType struct {
	value   any
	request bool
	forms   []any
	read    func(body []byte) error
}

// uploading returns an upload to an operation, with the server that reads it.
func uploading(body []byte, most int64) (*Server, *request) {
	r := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/", bytes.NewReader(body))
	return &Server{held: newBudget("requests with source files", maxHeld, heldShare)}, &request{r: r, op: Operation{MaxBody: most}}
}

// readPush decodes a push as revisions.push does.
func readPush(body []byte) error {
	s, req := uploading(body, maxPushBody)
	_, done, err := s.receivePush(req)
	if err == nil {
		done()
	}
	return err
}

// readChange returns the decoder of an edit for the operation that knows
// one more member.
func readChange(known string) func(body []byte) error {
	return func(body []byte) error {
		s, req := uploading(body, maxEditBody)
		_, done, err := s.receiveChange(req, known)
		if err == nil {
			done()
		}
		return err
	}
}

// readItem decodes what a revocation entry revokes, as revocations.create
// does.
func readItem(body []byte) error {
	_, err := revocation.ParseItem(body)
	return err
}

// schemaTypes returns what holds each schema: a component's under its
// name, and one that an operation's JSON body holds itself under the
// operation's name with "request" or the answer's status.
func schemaTypes() map[string]schemaType {
	least := diag.Diagnostic{Code: "RZ-CFG-006", Severity: diag.SeverityError, Message: "unknown field"}
	full := least
	full.Location = diag.Location{File: "route.yaml", Line: 3, Column: 5}
	full.Resource = &diag.ResourceID{Kind: "Route", Name: "shop"}
	full.Path = diag.Path{diag.Field("spec"), diag.Index(0), diag.Keyed("name", "stock")}
	full.Hint, full.Environment = "did you mean match?", "prod"
	full.Related = []diag.Related{{Location: full.Location, Message: "declared in"}, {}}
	type object = map[string]any
	digest, commit := controlstore.Sum(nil).String(), strings.Repeat("0", 40)
	files := []any{object{"path": "a.yaml", "text": "a: 1"}, object{"path": "b.wasm", "base64": "AGFzbQ=="}}
	edits := append(slices.Clone(files), object{"path": "c.yaml", "delete": true})
	const issuer, instant, hash = "https://idp.example", "2026-12-01T12:00:00Z", "sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	return map[string]schemaType{
		"Access":         {value: access.View{}},
		"AnchorSet":      {value: signed.AnchorSet{}},
		"AuditEntry":     {value: entryView{}},
		"AuditRecord":    {value: audit.Entry{}},
		"Backup":         {value: backup.Record{}},
		"BackupPage":     {value: backupPage{}},
		"Binding":        {value: access.Binding{}},
		"BindingRequest": {value: bindingRequest{}, request: true},
		"BundleFiles":    {value: bundleFiles{}},
		"ChangeRequest": {request: true, read: readChange("message"), forms: []any{
			object{"environment": "prod", "base": commit, "files": edits, "message": "raise the limit"},
		}},
		"CheckedChange":          {value: checkedChange{}},
		"ClusterDetail":          {value: clusterDetail{}},
		"ClusterPage":            {value: clusterPage{}},
		"ControlStore":           {value: controlStoreView{}},
		"Diagnostic":             {forms: []any{least, full}},
		"Diagnostics":            {forms: []any{[]diag.Diagnostic{}, []diag.Diagnostic{least, full}}},
		"DriftPage":              {value: driftPage{}},
		"DriftRequest":           {value: driftRequest{}, request: true},
		"Enrolled":               {value: enrollAnswer{}},
		"EnrollRequest":          {value: enrollRequest{}, request: true},
		"EnrollmentToken":        {value: enrollmentTokenAnswer{}},
		"EnrollmentTokenRequest": {value: enrollmentTokenRequest{}, request: true},
		"EnvironmentDetail":      {value: environmentDetail{}},
		"EnvironmentPage":        {value: environmentPage{}},
		"Grant":                  {value: access.Grant{}},
		"HeldOnlineKey":          {value: onlineKeyView{}},
		"JoinToken":              {value: joinTokenAnswer{}},
		"JoinTokenRequest":       {value: joinTokenRequest{}, request: true},
		"Node":                   {value: nodeView{}},
		"NodeAssignment":         {value: assignmentView{}},
		"NodePage":               {value: nodePage{}},
		"NodeRevocationList":     {value: signed.RevocationList{}},
		"NodeStatus":             {value: nodeStatusView{}},
		"OnlineKey":              {value: signed.OnlineKey{}},
		"Principal":              {value: principalView{}},
		"Problem":                {value: problemDoc{}},
		"PromotionApproval":      {value: approvalRequest{}, request: true},
		"PromotionDetail":        {value: promotionDetail{}},
		"PromotionPage":          {value: promotionPage{}},
		"PromotionRejection":     {value: rejectRequest{}, request: true},
		"PushRequest":            {request: true, read: readPush, forms: []any{object{"environment": "prod", "digest": digest, "files": files}}},
		"PushedRevision":         {value: pushedRevision{}},
		"RelayClusters":          {value: relayClustersAnswer{}},
		"RelayClustersRequest":   {value: relayClustersRequest{}, request: true},
		"ReplicaHealth":          {value: healthView{}},
		"ResourcePage":           {value: resourcePage{}},
		"RestoreHold":            {value: backup.Hold{}},
		"RestoreHoldState":       {value: holdView{}},
		"RevisionDetail":         {value: revisionDetail{}},
		"RevisionPage":           {value: revisionPage{}},
		"RevocationItem": {request: true, read: readItem, forms: []any{
			object{"type": "jwt", "issuer": issuer, "jti": "a", "exp": instant, "subject": "bob"},
			object{"type": "jwt", "issuer": issuer, "jti": "a", "exp": instant},
			object{"type": "subject", "issuer": issuer, "subject": "bob", "cutOff": instant},
			object{"type": "key", "issuer": issuer, "kid": "k1"},
			object{"type": "api-key", "hash": hash},
			object{"type": "basic", "username": "bob"},
			object{"type": "certificate", "issuer": "CN=Ruralz", "serial": "0a", "notAfter": instant},
		}},
		"RevocationRequest": {value: revocationRequest{}, request: true},
		"Revocations":       {value: revocationList{}},
		"RolloutApproval":   {value: approvalRequest{}, request: true},
		"RolloutDetail":     {value: rolloutDetail{}},
		"RolloutPage":       {value: rolloutPage{}},
		"RolloutRejection":  {value: rejectRequest{}, request: true},
		"RolloutRequest":    {value: startRequest{}, request: true},
		"RootLink":          {value: signed.RootLink{}},
		"Scope":             {value: access.Scope{}},
		"Session":           {value: sessionAnswer{}},
		"SessionRequest":    {value: sessionRequest{}, request: true},
		"Signed":            {value: signed.Envelope{}, request: true},
		"SigningKeyRequest": {value: signingKeyRequest{}, request: true},
		"Sources":           {value: sourceList{}},
		"Token":             {value: access.Token{}},
		"TokenIssued":       {value: tokenAnswer{}},
		"TokenRequest":      {value: tokenRequest{}, request: true},
		"Trust":             {value: trustView{}},
		"TrustRoot":         {value: signed.Root{}},
		"UnsignedAnchorSet": {value: signed.UnsignedAnchorSet{}},
		"UserCreated":       {value: userAnswer{}},
		"UserRequest":       {value: userRequest{}, request: true},
		"ValidateRequest": {request: true, read: readChange("online"), forms: []any{
			object{"environment": "prod", "base": commit, "files": edits, "online": true}, object{"environment": "prod"},
		}},
		"Verification": {value: verification{}},
		"WriteBack":    {value: fleet.WriteBack{}},
		"AuditPage": {value: struct {
			Entries []entryView `json:"entries"`
			Next    string      `json:"next,omitempty"`
		}{}},
		"Replicas": {value: struct {
			Replicas []replicaView `json:"replicas"`
		}{}},
		"changes.file 200":           {value: fileContent{}},
		"control-store.confirm 200":  {value: confirmAnswer{}},
		"control-store.finalize 200": {value: finalizeAnswer{}},
		"revisions.content 200":      {value: json.RawMessage{}},
		"revisions.diff 200":         {value: json.RawMessage{}},
	}
}

// dig follows members from a JSON value to an object, nil for none.
func dig(v any, path ...string) map[string]any {
	for _, name := range path {
		m, _ := v.(map[string]any)
		v = m[name]
	}
	m, _ := v.(map[string]any)
	return m
}

// bodies returns the schemas of the JSON bodies that a document's
// operations take and answer, under the operation's name with "request"
// or the answer's status.
func bodies(doc map[string]any) map[string]map[string]any {
	out := map[string]map[string]any{}
	for path := range dig(doc, "paths") {
		for method := range dig(doc, "paths", path) {
			op := dig(doc, "paths", path, method)
			parts := maps.Clone(dig(op, "responses"))
			if parts == nil {
				parts = map[string]any{}
			}
			parts["request"] = op["requestBody"]
			for part, body := range parts {
				if schema := dig(body, "content", "application/json", "schema"); schema != nil {
					out[fmt.Sprintf("%s %s", op["operationId"], part)] = schema
				}
			}
		}
	}
	return out
}

// schemaWalk compares schemas with what the server writes and reads.
type schemaWalk struct {
	components map[string]any
	request    bool
	// held are the components that a comparison went through.
	held  map[string]bool
	diffs []string
}

// typeDiffs returns how a document's schemas differ from what holds them,
// a schema that nothing holds included.
func typeDiffs(doc map[string]any, types map[string]schemaType) []string {
	w := &schemaWalk{components: dig(doc, "components", "schemas"), held: map[string]bool{}}
	schemas := map[string]map[string]any{}
	for name, schema := range bodies(doc) {
		if _, named := schema["$ref"]; !named {
			schemas[name] = schema
		}
	}
	for name := range w.components {
		// A single value, such as a role, is held where a member has it, and
		// its enumeration by TestOpenAPIEnums.
		schema := dig(w.components, name)
		if kind := schema["type"]; kind == nil || kind == "object" || kind == "array" {
			schemas[name] = schema
		}
	}
	for name, st := range types {
		schema, ok := schemas[name]
		if !ok {
			w.differ(name, "the document lacks the schema")
			continue
		}
		w.held[name], w.request = true, st.request
		if st.forms != nil {
			forms := w.encoded(name, st.forms)
			w.observe(name, schema, forms)
			w.accepts(name, st, forms)
		} else {
			w.compare(name, schema, reflect.TypeOf(st.value))
		}
	}
	for name := range schemas {
		if !w.held[name] {
			w.differ(name, "nothing holds the schema to the server: schemaTypes lacks it")
		}
	}
	slices.Sort(w.diffs)
	return w.diffs
}

// accepts holds the forms of a request to its reader: it takes each, and
// refuses it with a member more.
func (w *schemaWalk) accepts(name string, st schemaType, forms []any) {
	if st.request != (st.read != nil) {
		w.differ(name, "a request held by forms has a reader, and nothing else has one")
	}
	if st.read == nil {
		return
	}
	for i, form := range forms {
		body, _ := form.(map[string]any)
		body = maps.Clone(body)
		data, err := json.Marshal(body)
		if err == nil {
			err = st.read(data)
		}
		if err != nil {
			w.differ(name, "the server refuses form %d: %v", i, err)
		}
		body["unknown"] = 1
		if data, err = json.Marshal(body); err != nil || st.read(data) == nil {
			w.differ(name, "the server reads form %d with an unknown member", i)
		}
	}
}

// differ records a difference at a path.
func (w *schemaWalk) differ(at, format string, args ...any) {
	w.diffs = append(w.diffs, at+": "+fmt.Sprintf(format, args...))
}

// resolve follows a schema's $ref and merges its allOf.
func (w *schemaWalk) resolve(schema map[string]any) map[string]any {
	if ref, ok := schema["$ref"].(string); ok {
		name := strings.TrimPrefix(ref, componentSchemas)
		w.held[name] = true
		return w.resolve(dig(w.components, name))
	}
	parts, ok := schema["allOf"].([]any)
	if !ok {
		return schema
	}
	props, required := map[string]any{}, []any{}
	for _, p := range parts {
		part, _ := p.(map[string]any)
		part = w.resolve(part)
		maps.Copy(props, dig(part, "properties"))
		r, _ := part["required"].([]any)
		required = append(required, r...)
	}
	return map[string]any{"type": "object", "properties": props, "required": required}
}

// jsonFields returns a struct's JSON members, embedded structs' included,
// and whether each is always present.
func jsonFields(typ reflect.Type) map[string]struct {
	typ    reflect.Type
	always bool
} {
	type field = struct {
		typ    reflect.Type
		always bool
	}
	out := map[string]field{}
	for i := range typ.NumField() {
		f := typ.Field(i)
		tag, tagged := f.Tag.Lookup("json")
		if f.Anonymous && !tagged {
			maps.Copy(out, jsonFields(f.Type))
			continue
		}
		name, options, _ := strings.Cut(tag, ",")
		if !f.IsExported() || name == "-" {
			continue
		}
		out[name] = field{f.Type, !strings.Contains(options, "omitempty") && !strings.Contains(options, "omitzero")}
	}
	return out
}

// describes reports whether a schema says itself what its value holds,
// rather than by the name of a component.
func describes(schema map[string]any) bool {
	if items, ok := schema["items"].(map[string]any); ok {
		return describes(items)
	}
	kind := schema["type"]
	return schema["properties"] != nil || schema["allOf"] != nil || kind != nil && kind != "object"
}

// compare holds one schema to one Go type.
func (w *schemaWalk) compare(at string, schema map[string]any, typ reflect.Type) {
	for typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
	instant := typ == reflect.TypeFor[time.Time]() || typ == reflect.TypeFor[signed.Time]()
	if !instant && typ.Implements(reflect.TypeFor[json.Marshaler]()) {
		if describes(schema) {
			w.differ(at, "the Go type %s encodes itself, so the schema has to name a component, which schemaTypes holds to JSON forms", typ)
		}
		return
	}
	schema = w.resolve(schema)
	kind, _ := schema["type"].(string)
	want := ""
	switch {
	case instant:
		if format, _ := schema["format"].(string); kind != "string" || format != "date-time" {
			w.differ(at, "is a time in Go, %s %q in the schema", kind, format)
		}
		return
	case typ == reflect.TypeFor[[]byte]():
		if encoding, _ := schema["contentEncoding"].(string); kind != "string" || encoding != "base64" {
			w.differ(at, "is base64 text in JSON, %s %q in the schema", kind, encoding)
		}
		return
	case typ.Kind() == reflect.String || typ.Implements(reflect.TypeFor[encoding.TextMarshaler]()):
		want = "string"
	case typ.Kind() == reflect.Bool:
		want = "boolean"
	case reflect.Zero(typ).CanInt() || reflect.Zero(typ).CanUint():
		want = "integer"
	case reflect.Zero(typ).CanFloat():
		want = "number"
	case typ.Kind() == reflect.Slice:
		want = "array"
	case typ.Kind() == reflect.Struct || typ.Kind() == reflect.Map:
		want = "object"
	default:
		w.differ(at, "has the Go type %s, which this test does not know", typ)
		return
	}
	if kind != want {
		w.differ(at, "is %s in Go, %q in the schema", want, kind)
		return
	}
	switch {
	case want == "array":
		w.compare(at+"[]", dig(schema, "items"), typ.Elem())
	case typ.Kind() == reflect.Map:
		values, ok := schema["additionalProperties"].(map[string]any)
		if !ok || schema["properties"] != nil {
			w.differ(at, "holds members of any name, whose schema additionalProperties is")
			return
		}
		w.compare(at+"{}", values, typ.Elem())
	case want == "object":
		fields, always := jsonFields(typ), map[string]bool{}
		for name, f := range fields {
			always[name] = f.always
		}
		for name, prop := range w.members(at, schema, always) {
			w.compare(at+"."+name, prop, fields[name].typ)
		}
		w.closed(at, schema)
	}
}

// encoded returns the JSON values of what the server writes.
func (w *schemaWalk) encoded(at string, forms []any) []any {
	out := make([]any, len(forms))
	for i, form := range forms {
		data, err := json.Marshal(form)
		if err == nil {
			err = json.Unmarshal(data, &out[i])
		}
		if err != nil {
			w.differ(at, "form %d: %v", i, err)
		}
	}
	return out
}

// observe holds one schema to the JSON values that the server writes for
// it: a member is always there when every object among them has it.
func (w *schemaWalk) observe(at string, schema map[string]any, values []any) {
	if len(schema) == 0 {
		return
	}
	schema = w.resolve(schema)
	if len(values) == 0 {
		w.differ(at, "no JSON form in schemaTypes shows it")
	}
	if variants, ok := schema["oneOf"].([]any); ok {
		w.choose(at, variants, values)
		return
	}
	if want, ok := schema["const"]; ok {
		if i := slices.IndexFunc(values, func(v any) bool { return !reflect.DeepEqual(v, want) }); i >= 0 {
			w.differ(at, "is %v in JSON, always %v in the schema", values[i], want)
		}
		return
	}
	var items []any
	seen := map[string][]any{}
	for _, v := range values {
		got := ""
		switch v := v.(type) {
		case string:
			got = "string"
		case bool:
			got = "boolean"
		case float64:
			if got = "integer"; v != math.Trunc(v) || schema["type"] == "number" {
				got = "number"
			}
		case []any:
			got, items = "array", append(items, v...)
		case map[string]any:
			got = "object"
			for name, member := range v {
				seen[name] = append(seen[name], member)
			}
		default:
			got = fmt.Sprint(v)
		}
		if got != schema["type"] {
			w.differ(at, "is %s in JSON, %q in the schema", got, schema["type"])
			return
		}
	}
	switch schema["type"] {
	case "array":
		w.observe(at+"[]", dig(schema, "items"), items)
	case "object":
		always := map[string]bool{}
		for name, members := range seen {
			always[name] = len(members) == len(values)
		}
		for name, prop := range w.members(at, schema, always) {
			w.observe(at+"."+name, prop, seen[name])
		}
		w.closed(at, schema)
	}
}

// closed holds an object of a request to additionalProperties: false.
func (w *schemaWalk) closed(at string, schema map[string]any) {
	if w.request && schema["additionalProperties"] != any(false) {
		w.differ(at, "the server refuses unknown members, which additionalProperties: false says")
	}
}

// choose holds the variants of a oneOf to the JSON objects that match each,
// exactly one of them: all its required members, no other than its own, and
// every constant.
func (w *schemaWalk) choose(at string, variants, values []any) {
	matched := make([][]any, len(variants))
	for _, v := range values {
		object, _ := v.(map[string]any)
		count := 0
		for i, variant := range variants {
			schema := w.resolve(variant.(map[string]any))
			props, matches := dig(schema, "properties"), object != nil
			required, _ := schema["required"].([]any)
			for _, name := range required {
				_, there := object[fmt.Sprint(name)]
				matches = matches && there
			}
			for name, member := range object {
				prop, known := props[name].(map[string]any)
				want, constant := prop["const"]
				matches = matches && known && (!constant || reflect.DeepEqual(member, want))
			}
			if matches {
				matched[i] = append(matched[i], v)
				count++
			}
		}
		if count != 1 {
			w.differ(at, "%v matches %d of the schemas under oneOf, not one", v, count)
		}
	}
	for i, variant := range variants {
		w.observe(fmt.Sprintf("%s|%d", at, i), variant.(map[string]any), matched[i])
	}
}

// members compares the names of an object's members with the schema's and,
// for an answer, which are always there; it returns the schemas of those
// that both have.
func (w *schemaWalk) members(at string, schema map[string]any, always map[string]bool) map[string]map[string]any {
	out, props := map[string]map[string]any{}, dig(schema, "properties")
	required, _ := schema["required"].([]any)
	for name, sent := range always {
		prop, ok := props[name].(map[string]any)
		if !ok {
			w.differ(at, "the schema lacks %s", name)
			continue
		}
		if !w.request && slices.Contains(required, any(name)) != sent {
			w.differ(at, "%s is always sent: %v, required in the schema: %v", name, sent, !sent)
		}
		out[name] = prop
	}
	for name := range props {
		if _, ok := always[name]; !ok {
			w.differ(at, "the schema documents %s, which the server never sends or reads", name)
		}
	}
	return out
}

// found returns the values of some keywords in a part of the document, by
// the path to each.
func found(node any, keywords ...string) map[string]any {
	out := map[string]any{}
	var walk func(at string, node any)
	walk = func(at string, node any) {
		switch v := node.(type) {
		case map[string]any:
			for key, child := range v {
				// A keyword's value is no object; a member of that name is one.
				if _, object := child.(map[string]any); !object && slices.Contains(keywords, key) {
					out[at+key] = child
				}
				walk(at+key+"/", child)
			}
		case []any:
			for i, child := range v {
				walk(at+strconv.Itoa(i)+"/", child)
			}
		}
	}
	walk("", node)
	return out
}

// requested returns the component schemas that the bodies of a document's
// requests hold.
func requested(doc map[string]any) map[string]any {
	out := map[string]any{}
	var follow func(node any)
	follow = func(node any) {
		for _, v := range found(node, "$ref") {
			name := strings.TrimPrefix(fmt.Sprint(v), componentSchemas)
			if _, seen := out[name]; !seen {
				schema := dig(doc, "components", "schemas", name)
				out[name] = schema
				follow(schema)
			}
		}
	}
	for name, schema := range bodies(doc) {
		if strings.HasSuffix(name, " request") {
			follow(schema)
		}
	}
	return out
}

// valueText returns a value for comparison, a list in sorted order.
func valueText(v any) string {
	if f, ok := v.(float64); ok {
		return strconv.FormatFloat(f, 'f', -1, 64)
	}
	list := reflect.ValueOf(v)
	if list.Kind() != reflect.Slice {
		return fmt.Sprint(v)
	}
	items := make([]string, list.Len())
	for i := range items {
		items[i] = fmt.Sprint(list.Index(i))
	}
	slices.Sort(items)
	return strings.Join(items, ", ")
}

// valueDiffs returns how the document's values differ from the server's,
// one that nothing holds included.
func valueDiffs(document, server map[string]any) []string {
	var out []string
	for at, v := range document {
		if want, ok := server[at]; !ok {
			out = append(out, fmt.Sprintf("%s: nothing holds it to the server: this test lacks it", at))
		} else if got, want := valueText(v), valueText(want); got != want {
			out = append(out, fmt.Sprintf("%s is %s in the document, %s in the server", at, got, want))
		}
	}
	for at := range server {
		if _, ok := document[at]; !ok {
			out = append(out, fmt.Sprintf("the document lacks %s", at))
		}
	}
	slices.Sort(out)
	return out
}

// TestOpenAPIMatchesTheTypes holds the hand-authored schemas to what the
// server encodes and decodes: the same members of the same types, required
// exactly when an answer always carries them. Ruralz Console's types are
// generated from the schemas, so this keeps them true, and a schema that
// schemaTypes does not hold fails too.
func TestOpenAPIMatchesTheTypes(t *testing.T) {
	for _, d := range typeDiffs(document(t), schemaTypes()) {
		t.Error(d)
	}
}

// TestSchemaWalkFindsDifferences: the comparison with a Go type reports a
// missing, an unknown, a mistyped and a wrongly required member, and a
// type that encodes itself under a schema that is no component's.
func TestSchemaWalkFindsDifferences(t *testing.T) {
	type value struct {
		Name  string          `json:"name"`
		Count int             `json:"count,omitempty"`
		At    time.Time       `json:"at"`
		Tags  []string        `json:"tags"`
		Level diag.Severity   `json:"level"`
		Raw   json.RawMessage `json:"raw"`
		Key   []byte          `json:"key"`

		Levels map[string]int `json:"levels"`
		Share  float64        `json:"share"`
	}
	str, count := map[string]any{"type": "string"}, map[string]any{"type": "integer"}
	named := map[string]any{"$ref": componentSchemas + "Other"}
	equal := map[string]any{
		"name": str, "count": count, "at": map[string]any{"type": "string", "format": "date-time"},
		"tags": map[string]any{"type": "array", "items": str}, "level": str, "raw": named,
		"key":    map[string]any{"type": "string", "contentEncoding": "base64"},
		"levels": map[string]any{"type": "object", "additionalProperties": count}, "share": map[string]any{"type": "number"},
	}
	all := []any{"name", "at", "tags", "level", "raw", "key", "levels", "share"}
	for _, tc := range []struct {
		name    string
		change  map[string]any
		req     []any
		request bool
		want    string
	}{
		{"equal", nil, all, false, ""},
		{"missing", map[string]any{"count": nil}, all, false, "the schema lacks count"},
		{"unknown", map[string]any{"more": str}, all, false, "documents more"},
		{"mistyped", map[string]any{"name": count}, all, false, "x.name: is string in Go"},
		{"mistyped item", map[string]any{"tags": map[string]any{"type": "array", "items": count}}, all, false, "x.tags[]: is string in Go"},
		{"mistyped text", map[string]any{"level": count}, all, false, "x.level: is string in Go"},
		{"not a time", map[string]any{"at": str}, all, false, "x.at: is a time"},
		{"bytes as plain text", map[string]any{"key": str}, all, false, "x.key: is base64 text"},
		{"bytes as a list", map[string]any{"key": map[string]any{"type": "array", "items": count}}, all, false, "x.key: is base64 text"},
		{"mistyped value of any name", map[string]any{"levels": map[string]any{"type": "object", "additionalProperties": str}}, all, false, "x.levels{}: is integer in Go"},
		{"any name without a schema", map[string]any{"levels": map[string]any{"type": "object"}}, all, false, "x.levels: holds members of any name"},
		{"a number as an integer", map[string]any{"share": count}, all, false, "x.share: is number in Go"},
		{"raw JSON as a list of components", map[string]any{"raw": map[string]any{"type": "array", "items": named}}, all, false, ""},
		{"raw JSON as any object", map[string]any{"raw": map[string]any{"type": "object"}}, all, false, ""},
		{"raw JSON with members", map[string]any{"raw": map[string]any{"type": "object", "properties": map[string]any{"a": str}}}, all, false, "encodes itself, so the schema has to name a component"},
		{"raw JSON as a string", map[string]any{"raw": str}, all, false, "encodes itself, so the schema has to name a component"},
		{"not required", nil, all[1:], false, "name is always sent"},
		{"wrongly required", nil, append(slices.Clone(all), "count"), false, "count is always sent: false"},
		{"an open request", nil, nil, true, "refuses unknown members"},
	} {
		props := maps.Clone(equal)
		maps.Copy(props, tc.change)
		maps.DeleteFunc(props, func(_ string, v any) bool { return v == nil })
		w := &schemaWalk{request: tc.request, held: map[string]bool{}}
		w.compare("x", map[string]any{"type": "object", "properties": props, "required": tc.req}, reflect.TypeFor[value]())
		if got := strings.Join(w.diffs, "\n"); (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
		if w.held["Other"] {
			t.Errorf("%s: the component of a type that encodes itself counts as held", tc.name)
		}
	}
}

// TestSchemaFormsFindDifferences: the comparison with JSON that the server
// writes reports the same differences, and what no form shows.
func TestSchemaFormsFindDifferences(t *testing.T) {
	str, integer := map[string]any{"type": "string"}, map[string]any{"type": "integer"}
	list := map[string]any{"type": "array", "items": str}
	least := map[string]any{"name": "a", "on": true}
	full := map[string]any{"name": "a", "on": true, "line": 3, "tags": []string{"b"}, "path": []any{"c", 1}}
	equal := map[string]any{
		"name": str, "on": map[string]any{"type": "boolean"}, "line": integer, "tags": list,
		"path": map[string]any{"type": "array", "items": map[string]any{}},
	}
	for _, tc := range []struct {
		name   string
		change map[string]any
		req    []any
		forms  []any
		want   string
	}{
		{"equal", nil, []any{"name", "on"}, []any{least, full}, ""},
		{"missing", map[string]any{"line": nil}, []any{"name", "on"}, []any{least, full}, "the schema lacks line"},
		{"unknown", map[string]any{"more": str}, []any{"name", "on"}, []any{least, full}, "documents more"},
		{"mistyped", map[string]any{"line": str}, []any{"name", "on"}, []any{least, full}, "x.line: is integer in JSON"},
		{"mistyped item", map[string]any{"tags": map[string]any{"type": "array", "items": integer}}, []any{"name", "on"}, []any{least, full}, "x.tags[]: is string in JSON"},
		{"not required", nil, []any{"name"}, []any{least, full}, "on is always sent: true"},
		{"wrongly required", nil, []any{"name", "on", "line"}, []any{least, full}, "line is always sent: false"},
		{"null", nil, []any{"name", "on"}, []any{least, full, nil}, "x: is <nil> in JSON"},
		{"an item that no form shows", nil, []any{"name", "on"}, []any{least, map[string]any{"name": "a", "on": true, "line": 3, "tags": []string{}, "path": []any{1}}}, "x.tags[]: no JSON form"},
		{"no JSON", nil, []any{"name", "on"}, []any{least, full, func() {}}, "x: form 2: json: unsupported type"},
		{"a number", map[string]any{"line": map[string]any{"type": "number"}}, []any{"name", "on"}, []any{least, full}, ""},
		{"a fraction as an integer", nil, []any{"name", "on"}, []any{least, full, map[string]any{"name": "a", "on": true, "line": 1.5}}, "x.line: is number in JSON"},
		{"a constant", map[string]any{"on": map[string]any{"const": true}}, []any{"name", "on"}, []any{least, full}, ""},
		{"another constant", map[string]any{"on": map[string]any{"const": false}}, []any{"name", "on"}, []any{least, full}, "x.on: is true in JSON, always false"},
	} {
		props := maps.Clone(equal)
		maps.Copy(props, tc.change)
		maps.DeleteFunc(props, func(_ string, v any) bool { return v == nil })
		w := &schemaWalk{held: map[string]bool{}}
		w.observe("x", map[string]any{"type": "object", "properties": props, "required": tc.req}, w.encoded("x", tc.forms))
		if got := strings.Join(w.diffs, "\n"); (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

// TestSchemaVariantsFindDifferences: the comparison of a request with JSON
// forms takes each of them for exactly one schema of a oneOf, and holds the
// document to what the server's reader refuses.
func TestSchemaVariantsFindDifferences(t *testing.T) {
	type object = map[string]any
	str := object{"type": "string"}
	variant := func(member string, schema object) object {
		return object{"type": "object", "additionalProperties": false, "required": []any{"path", member}, "properties": object{"path": str, member: schema}}
	}
	text, gone := variant("text", str), variant("delete", object{"const": true})
	open := maps.Clone(text)
	delete(open, "additionalProperties")
	both := object{"type": "object", "additionalProperties": false, "required": []any{"path"}, "properties": object{"path": str, "text": str}}
	written, deleted := object{"path": "a", "text": "b"}, object{"path": "a", "delete": true}
	strict := func(body []byte) error {
		var v struct {
			Path   string `json:"path"`
			Text   string `json:"text"`
			Delete bool   `json:"delete"`
		}
		dec := json.NewDecoder(bytes.NewReader(body))
		dec.DisallowUnknownFields()
		return dec.Decode(&v)
	}
	for _, tc := range []struct {
		name     string
		variants []any
		forms    []any
		read     func([]byte) error
		want     string
	}{
		{"equal", []any{text, gone}, []any{written, deleted}, strict, ""},
		{"a form of neither", []any{text, gone}, []any{written, deleted, object{"path": "a", "delete": false}}, strict, "matches 0 of the schemas under oneOf"},
		{"a form of two", []any{text, both, gone}, []any{written, object{"path": "a"}, deleted}, strict, "matches 2 of the schemas under oneOf"},
		{"a variant no form shows", []any{text, gone}, []any{written}, strict, "x|1: no JSON form in schemaTypes shows it"},
		{"an open variant", []any{open, gone}, []any{written, deleted}, strict, "x|0: the server refuses unknown members"},
		{"a refused form", []any{text, gone}, []any{written, deleted}, func([]byte) error { return errors.New("no") }, "the server refuses form 0: no"},
		{"a lax reader", []any{text, gone}, []any{written, deleted}, func([]byte) error { return nil }, "the server reads form 0 with an unknown member"},
		{"no reader", []any{text, gone}, []any{written, deleted}, nil, "a request held by forms has a reader"},
	} {
		w := &schemaWalk{request: true, held: map[string]bool{}}
		forms := w.encoded("x", tc.forms)
		w.observe("x", object{"oneOf": tc.variants}, forms)
		w.accepts("x", schemaType{request: true, forms: tc.forms, read: tc.read}, forms)
		if got := strings.Join(w.diffs, "\n"); (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

// TestUnheldSchemasAreFound: a component and a body's own schema that
// schemaTypes lacks are reported, and so is an entry without a schema; a
// component that a held one names is held with it.
func TestUnheldSchemasAreFound(t *testing.T) {
	var doc map[string]any
	if err := json.Unmarshal([]byte(`{
		"paths": {"/a": {"post": {
			"operationId": "a.make",
			"requestBody": {"content": {"application/json": {"schema": {"$ref": "#/components/schemas/Ask"}}}},
			"responses": {
				"200": {"content": {"application/json": {"schema": {"type": "object", "properties": {"id": {"type": "string"}}}}}},
				"default": {"$ref": "#/components/responses/Problem"}
			}
		}}},
		"components": {"schemas": {
			"Ask": {"type": "object", "additionalProperties": false, "properties": {"part": {"$ref": "#/components/schemas/Part"}}},
			"Part": {"type": "object", "additionalProperties": false, "properties": {"kind": {"$ref": "#/components/schemas/Kind"}}},
			"Kind": {"type": "string", "enum": ["a", "b"]},
			"Loose": {"type": "object", "properties": {"id": {"type": "string"}}}
		}}
	}`), &doc); err != nil {
		t.Fatal(err)
	}
	type part struct {
		Kind string `json:"kind"`
	}
	type ask struct {
		Part part `json:"part"`
	}
	want := []string{
		"Gone: the document lacks the schema",
		"Loose: nothing holds the schema to the server: schemaTypes lacks it",
		"a.make 200: nothing holds the schema to the server: schemaTypes lacks it",
	}
	got := typeDiffs(doc, map[string]schemaType{"Ask": {value: ask{}, request: true}, "Gone": {value: ask{}}})
	if !slices.Equal(got, want) {
		t.Errorf("typeDiffs = %q, want %q", got, want)
	}
	if got, want := slices.Sorted(maps.Keys(requested(doc))), []string{"Ask", "Kind", "Part"}; !slices.Equal(got, want) {
		t.Errorf("requested = %q, want %q", got, want)
	}
}

// TestUnheldValuesAreFound: a value of the document that differs from the
// server's, that the test lacks or that the document lacks is reported,
// and a member named as a keyword is no keyword.
func TestUnheldValuesAreFound(t *testing.T) {
	schemas := map[string]any{
		"Ask": map[string]any{"properties": map[string]any{
			"pattern": map[string]any{"type": "string", "pattern": "^a$"},
			"days":    map[string]any{"type": "integer", "maximum": 1048576.0, "default": 7.0},
		}},
		"Kind": map[string]any{"enum": []any{"b", "a"}},
	}
	got := valueDiffs(found(schemas, "pattern", "maximum", "default", "enum"), map[string]any{
		"Ask/properties/days/maximum": 1048576, "Ask/properties/days/default": 8,
		"Ask/properties/days/minimum": 1, "Kind/enum": []string{"a", "b"},
	})
	want := []string{
		"Ask/properties/days/default is 7 in the document, 8 in the server",
		"Ask/properties/pattern/pattern: nothing holds it to the server: this test lacks it",
		"the document lacks Ask/properties/days/minimum",
	}
	if !slices.Equal(got, want) {
		t.Errorf("valueDiffs = %q, want %q", got, want)
	}
}

// TestOpenAPIRoleIncludes holds the document's x-ruralz-includes, by which
// Ruralz Console offers actions, to what the server grants each role.
func TestOpenAPIRoleIncludes(t *testing.T) {
	includes := dig(document(t), "components", "schemas", "Role", "x-ruralz-includes")
	for _, r := range access.Roles() {
		listed, _ := includes[r].([]any)
		for _, need := range access.Roles() {
			if got, want := r == need || slices.Contains(listed, any(need)), access.Includes(r, need); got != want {
				t.Errorf("%s includes %s: %v in the document, %v in the server", r, need, got, want)
			}
		}
	}
}

// TestOpenAPILimits holds the bounds the document gives for what requests
// send, which Ruralz Console checks before it asks, to the server's. The
// keywords are those that internal/tool/consolegen writes.
func TestOpenAPILimits(t *testing.T) {
	bounds := found(requested(document(t)), "minLength", "maxLength", "pattern", "minimum", "maximum", "minItems", "maxItems", "default", "x-ruralz-operations")
	for _, d := range valueDiffs(bounds, map[string]any{ //nolint:gosec // G101: limits, not credentials.
		"ChangeRequest/properties/files/maxItems":           gitops.MaxFiles,
		"ChangeRequest/properties/files/minItems":           1,
		"ChangeRequest/properties/message/minLength":        1,
		"CommitID/pattern":                                  "^[0-9a-f]{40}$",
		"Digest/pattern":                                    "^sha256:[0-9a-f]{64}$",
		"EnrollRequest/properties/password/maxLength":       access.MaxPassword,
		"EnrollRequest/properties/password/minLength":       access.MinPassword,
		"Fingerprint/pattern":                               "^sha256:[0-9a-f]{64}$",
		"JoinTokenRequest/properties/clusters/maxItems":     controlstore.MaxRelayClusters,
		"JoinTokenRequest/properties/clusters/minItems":     1,
		"JoinTokenRequest/properties/role/default":          controlstore.RoleReplica,
		"PushRequest/properties/files/maxItems":             gitops.MaxFiles,
		"RelayClustersRequest/properties/clusters/maxItems": controlstore.MaxRelayClusters,
		"RelayClustersRequest/properties/clusters/minItems": 1,
		"RevocationRequest/properties/reason/maxLength":     revocations.MaxReason,
		"RevocationRequest/properties/reason/minLength":     1,
		"RevokedAPIKey/properties/hash/pattern":             "^[sS][hH][aA]256:[0-9a-fA-F]{64}$",
		"RevokedCertificate/properties/issuer/maxLength":    revocation.MaxText,
		"RevokedCertificate/properties/issuer/minLength":    1,
		"RevokedCertificate/properties/serial/minLength":    1,
		"RevokedKey/properties/issuer/maxLength":            revocation.MaxText,
		"RevokedKey/properties/issuer/minLength":            1,
		"RevokedKey/properties/kid/maxLength":               revocation.MaxText,
		"RevokedKey/properties/kid/minLength":               1,
		"RevokedSubject/properties/issuer/maxLength":        revocation.MaxText,
		"RevokedSubject/properties/issuer/minLength":        1,
		"RevokedSubject/properties/subject/maxLength":       revocation.MaxText,
		"RevokedSubject/properties/subject/minLength":       1,
		"RevokedToken/properties/issuer/maxLength":          revocation.MaxText,
		"RevokedToken/properties/issuer/minLength":          1,
		"RevokedToken/properties/jti/maxLength":             revocation.MaxText,
		"RevokedToken/properties/jti/minLength":             1,
		"RevokedToken/properties/subject/maxLength":         revocation.MaxText,
		"RevokedToken/properties/subject/minLength":         1,
		"RevokedUser/properties/username/maxLength":         revocation.MaxText,
		"RevokedUser/properties/username/minLength":         1,
		"Scope/properties/name/maxLength":                   access.MaxScopeName,
		"SessionRequest/properties/totp/pattern":            fmt.Sprintf("^[0-9]{%d}$", access.TOTPDigits),
		"SigningKeyRequest/properties/publicKey/maxLength":  gitsig.MaxKeyBytes,
		"TokenRequest/properties/days/default":              access.DefaultTokenDays,
		"TokenRequest/properties/days/maximum":              access.MaxTokenDays,
		"TokenRequest/properties/days/minimum":              access.MinTokenDays,
		"TokenRequest/properties/never/x-ruralz-operations": access.AutomationOperations(),
		"UserRequest/properties/name/pattern":               access.UserNamePattern,
		"ValidateRequest/properties/files/maxItems":         gitops.MaxFiles,
		"ValidateRequest/properties/online/default":         false,
	}) {
		t.Error(d)
	}
}

// TestOpenAPIEnums holds every enumeration of the document to the values
// that the server knows.
func TestOpenAPIEnums(t *testing.T) {
	memberships := []string{membershipVoter, membershipNonVoter, membershipPending, membershipRelay}
	joinRoles := []controlstore.Role{controlstore.RoleReplica, controlstore.RoleRelay}
	quarantines := []fleet.QuarantineReason{
		fleet.QuarantineLagging, fleet.QuarantineNack, fleet.QuarantineUnreverted, fleet.QuarantineLaggard, fleet.QuarantineTampering, fleet.QuarantineOperator,
	}
	const rolloutDetail = "components/schemas/RolloutDetail/allOf/1/properties/"
	for _, d := range valueDiffs(found(document(t), "enum"), map[string]any{
		"components/schemas/AuditAction/enum":                                                   catalog.ControlAuditActions(),
		"components/schemas/AuditRecord/properties/result/enum":                                 []string{audit.ResultSuccess, audit.ResultFailure},
		"components/schemas/Condition/properties/status/enum":                                   []string{fleet.ConditionTrue, fleet.ConditionFalse, fleet.ConditionUnknown},
		"components/schemas/Condition/properties/type/enum":                                     []string{fleet.ConditionAccepted, fleet.ConditionResolvedRefs, fleet.ConditionProgrammed},
		"components/schemas/Diagnostic/properties/severity/enum":                                []diag.Severity{diag.SeverityError, diag.SeverityWarning},
		"components/schemas/Drift/properties/kind/enum":                                         []rollout.DriftKind{rollout.DriftLaggard, rollout.DriftLKG, rollout.DriftTampering, rollout.DriftGit, rollout.DriftBuild, rollout.DriftSchema, rollout.DriftBinary, rollout.DriftConfig},
		"components/schemas/Drift/properties/severity/enum":                                     []rollout.Severity{rollout.SeverityWarning, rollout.SeverityCritical},
		"components/schemas/DriftRequest/properties/action/enum":                                []string{actionRedeliver, actionQuarantine},
		"components/schemas/HeldOnlineKey/allOf/1/properties/state/enum":                        []keys.KeyState{keys.KeyActive, keys.KeyPending, keys.KeyNew, keys.KeyRetiring},
		"components/schemas/ImpactClass/enum":                                                   (^schemaidx.Impact(0)).Strings(),
		"components/schemas/JoinToken/properties/role/enum":                                     joinRoles,
		"components/schemas/JoinTokenRequest/properties/role/enum":                              joinRoles,
		"components/schemas/Node/properties/quarantine/properties/reason/enum":                  quarantines,
		"components/schemas/NodeState/enum":                                                     nodeStates(),
		"components/schemas/NodeStatus/properties/delivery/enum":                                []fleet.DeliveryState{fleet.DeliverySettled, fleet.DeliveryPending, fleet.DeliverySent, fleet.DeliveryLagging},
		"components/schemas/Principal/properties/kind/enum":                                     []string{access.KindSession, access.KindToken},
		"components/schemas/Promotion/properties/changes/items/properties/kind/enum":            []v1alpha1.Kind{v1alpha1.KindEnvironment, v1alpha1.KindCluster},
		"components/schemas/Promotion/properties/kind/enum":                                     []fleet.PromotionKind{fleet.PromotionRevision, fleet.PromotionDefinitions},
		"components/schemas/PromotionState/enum":                                                promotionStates(),
		"components/schemas/ReplicaHealth/properties/replicas/items/properties/membership/enum": memberships,
		"components/schemas/Replicas/properties/replicas/items/properties/membership/enum":      memberships,
		"components/schemas/RestoreHold/properties/reason/enum":                                 []string{backup.HoldReasonRestore, backup.HoldReasonRebuild},
		"components/schemas/RevocationType/enum":                                                []revocation.Type{revocation.TypeJWT, revocation.TypeSubject, revocation.TypeKey, revocation.TypeAPIKey, revocation.TypeBasic, revocation.TypeCertificate},
		"components/schemas/Role/enum":                                                          access.Roles(),
		"components/schemas/Rollout/properties/held/properties/reasons/items/enum":              []fleet.HeldReason{fleet.HeldOlderTarget, fleet.HeldSecurityImpact, fleet.HeldCapabilityGrant, fleet.HeldUnknownImpact},
		rolloutDetail + "baseline/properties/from/enum":                                         []fleet.BaselineSource{fleet.BaselinePrevious, fleet.BaselineRecent},
		rolloutDetail + "gates/items/properties/outcome/enum":                                   []fleet.GateOutcome{fleet.GatePassed, fleet.GateThin, fleet.GateFailed, fleet.GateNoValue, fleet.GateWaived},
		rolloutDetail + "outstanding/items/properties/quarantine/enum":                          quarantines,
		rolloutDetail + "outstanding/items/properties/state/enum": []rollout.MemberState{
			rollout.MemberQueued, rollout.MemberWaiting, rollout.MemberAck, rollout.MemberNack, rollout.MemberLagging, rollout.MemberQuarantined, rollout.MemberAbsent, rollout.MemberReturned,
		},
		"components/schemas/RolloutState/enum":                                         rolloutStates(),
		"components/schemas/RolloutStrategy/enum":                                      []v1alpha1.RolloutStrategy{v1alpha1.RolloutStrategyAllAtOnce, v1alpha1.RolloutStrategyCanary},
		"components/schemas/Scope/properties/kind/enum":                                []string{access.ScopeGlobal, access.ScopeEnvironment, access.ScopeCluster},
		"components/schemas/SigningKey/properties/kind/enum":                           []string{gitsig.KindSSH, gitsig.KindOpenPGP},
		"components/schemas/Source/properties/kind/enum":                               []fleet.SourceKind{fleet.SourceGit, fleet.SourcePush, fleet.SourceCRD},
		"components/schemas/Sources/properties/definitions/items/properties/kind/enum": []fleet.SourceKind{fleet.SourceGit, fleet.SourceCRD},
		"components/schemas/Sources/properties/customResourceDefinitions/items/properties/status/enum": []conversion.Status{
			conversion.Single, conversion.Named, conversion.Other, conversion.Unnamed, conversion.Failing, conversion.Early, conversion.Foreign, conversion.Missing, conversion.Unread,
		},
	}) {
		t.Error(d)
	}
}
