// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package check is the offline side of the authz.cedar Policy type
// (docs/architecture/08-security-and-identity.md "OPA and Cedar schemas",
// docs/adr/0019-expressions-authorization-comprehension-stop.md): the
// Cedar parse every binary runs, under the Policy's caps, at stage J for
// inline policies and at the online stage and the Node's activation for a
// policy artifact; the body analysis that places the Policy in its Phase;
// and the stage H config rules. cedar-go has no schema validator, so
// validation stops at parsing.
//
// # Compile
//
// Policies that fail to parse, entities that are not Cedar entity JSON or
// repeat a uid, and a parent hierarchy with a cycle are RZ-CFG-053. A
// Policy holds at most MaxPolicies policies and MaxEntities entities, no
// entity more than MaxAncestorDepth ancestors deep, else RZ-CFG-046. Each
// entity's parents are replaced by all its ancestors, the transitive
// closure precomputed once, so an `in` test reads one level at request
// time. An engine is keyed by the digest of its canonical content, its
// policy files by name and its entities, so identical engines compile once
// and count once toward the Revision-wide ceiling (hub.UsageTotal), each
// estimated at its canonical bytes times hub.EngineMemoryFactor.
//
// # Policy artifacts
//
// A policy artifact's Cedar layers form one policy set, each policy named
// <title>:<index>; its data layers each hold a JSON array of entities,
// merged into one set, a uid two layers declare being RZ-CFG-053. A Rego
// layer, a layer of another media type, or a missing, malformed or
// repeated title is RZ-CFG-054.
//
// # Body
//
// A policy reads the request body when a condition reads
// context.request.body, tests context.request has body, or uses context or
// context.request whole; Cedar has no computed attribute names, so the
// analysis is exact. Inline policies are analyzed; a bundle declares it
// with readsBody, and fetched policies that read the body without that
// declaration are RZ-CFG-053, since they would read an absent attribute.
//
// The same analysis says which members of the context the policies name, so that a Node
// converts no others: a body costs what the policies read of it (Part).
//
// The error of a text that is no address or no decimal quotes that text, whatever its
// length. So that a Node can reserve memory for it, the analysis lists where in the
// body the argument of an ip or a decimal call comes from: a member, or one with all
// below it where the policy picks the text in another way than by its name.
//
// How long it takes to look for a value in a set depends on the elements of the set. So
// that a Node can bound that for the sets of a request, the analysis lists the operators
// that do so with a set that comes from context.
package check

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/cedar-policy/cedar-go"
	"github.com/cedar-policy/cedar-go/types"
	xast "github.com/cedar-policy/cedar-go/x/exp/ast"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Type is the Policy type this package checks.
const Type = v1alpha1.PolicyTypeAuthzCedar

// CodeConfig is RZ-CFG-005: a config that breaks its presence rules.
const CodeConfig = "RZ-CFG-005"

// The caps of one authz.cedar Policy (targets).
const (
	// MaxPolicies is the most policies.
	MaxPolicies = 1000
	// MaxEntities is the most entities.
	MaxEntities = 10_000
	// MaxAncestorDepth is the longest chain of ancestors of an entity.
	MaxAncestorDepth = 8
)

// inlineFile names inline policies in Cedar's positions and policy IDs.
const inlineFile = "policies"

// keyPrefix starts the canonical content an engine key hashes.
const keyPrefix = "ruralz.authz.cedar.v1\n"

// Program is one compiled authz.cedar engine: hub.CompiledEngine.Value.
type Program struct {
	// Policies is the policy set; read only.
	Policies *cedar.PolicySet
	// Runs are the same policies in the sets that a Filter evaluates one after the
	// other, up to the first error: alone each policy whose error may quote a text of
	// the request body (Parsed), so that there is one such text at a time, and before
	// them all others together. Read only.
	Runs []*cedar.PolicySet
	// Entities holds the declared entities, each with all its ancestors
	// as parents; read only.
	Entities types.EntityMap
	// Context is the part of the context that the policies read; read only.
	Context *Part
	// ReadsBody reports whether a policy reads context.request.body.
	ReadsBody bool
	// Parsed lists the members of the request body, each as its path below
	// context.request.body, whose text a policy has Cedar parse as an address or a
	// decimal (package documentation, "Body").
	Parsed [][]string
	// Asked are the operators of the policies that look for values in a set of the
	// request. Read only.
	Asked []Question
	// Key is the engine key, as hub.EngineUsage.Key.
	Key string
}

// Part is what policies read of a JSON value: the members that they name, each with the
// part of it that they read, or all of it. The zero value is nothing but its type.
type Part struct {
	whole   bool
	members map[string]*Part
}

// add adds the member at path, with all that is in it where whole is set.
func (p *Part) add(path []string, whole bool) {
	for _, name := range path {
		m := p.members[name]
		if m == nil {
			m = &Part{}
			if p.members == nil {
				p.members = map[string]*Part{}
			}
			p.members[name] = m
		}
		p = m
	}
	p.whole = p.whole || whole
}

// readsBody reports whether the part of the context holds the request body, or something
// in it.
func (p *Part) readsBody() bool {
	for _, name := range []string{"request", "body"} {
		if p.whole {
			return true
		}
		if p = p.members[name]; p == nil {
			return false
		}
	}
	return true
}

// Of returns the part of the value v, which the policies cannot tell from v: a value
// whose members they name is an object of these, and an array, which has none, is empty.
func (p *Part) Of(v any) any {
	if p.whole {
		return v
	}
	switch x := v.(type) {
	case map[string]any:
		m := make(map[string]any, len(p.members))
		for name, part := range p.members {
			if e, ok := x[name]; ok {
				m[name] = part.Of(e)
			}
		}
		return m
	case []any:
		return []any{}
	default:
		return v
	}
}

// Question is an operator of a policy that looks for values in a set: contains,
// containsAll or containsAny.
type Question struct {
	// Set is the operand that is the set, and Of what the operator looks for in it.
	Set, Of xast.IsNode
	// Each reports whether Of is a set, for whose elements the operator looks one after
	// the other, and All whether the first that Set does not hold ends that.
	Each, All bool
}

// Engine is the authz.cedar hub.Engine. It is stateless and safe for
// concurrent use.
type Engine struct{}

var _ hub.Engine = Engine{}

// New returns the authz.cedar Engine.
func New() Engine { return Engine{} }

// file is one Cedar policy file: its name in positions and IDs, and its
// text.
type file struct {
	name string
	text []byte
}

// config returns cfg as an authz.cedar config, nil for any other value.
func config(cfg any) *v1alpha1.AuthzCedarConfig {
	switch c := cfg.(type) {
	case *v1alpha1.AuthzCedarConfig:
		return c
	case v1alpha1.AuthzCedarConfig:
		return &c
	default:
		return nil
	}
}

// ReadsRequestBody reports whether cfg's inline policies read the request
// body; text that does not parse reads none, as stage J reports it. A
// config naming a bundle, or of another type, reads none here: readsBody
// declares a bundle's.
func (Engine) ReadsRequestBody(cfg any) (bool, error) {
	c := config(cfg)
	if c == nil || c.Bundle != "" || c.Policies == "" {
		return false, nil
	}
	list, err := cedar.NewPolicyListFromBytes(inlineFile, []byte(c.Policies))
	if err != nil {
		return false, nil //nolint:nilerr // text that does not parse reads no body; stage J reports it
	}
	reads := &Part{}
	reads.read(list)
	return reads.readsBody(), nil
}

// Inline compiles cfg's inline policies and entities (package
// documentation, "Compile"): nil without findings for a config naming a
// bundle.
func (Engine) Inline(ctx context.Context, cfg any) (*hub.CompiledEngine, []hub.EngineFinding, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	c := config(cfg)
	if c == nil || c.Bundle != "" || c.Policies == "" {
		return nil, nil, nil
	}
	entities, err := inlineEntities(c.Entities)
	if err != nil {
		return nil, []hub.EngineFinding{{Code: hub.CodeEngineCompile, Path: field("entities"), Message: "entities: " + err.Error()}}, nil //nolint:nilerr // the error is the finding
	}
	return compile(ctx, []file{{name: inlineFile, text: []byte(c.Policies)}}, entities, field("policies"), field("entities"), "")
}

// Artifact compiles the layers of cfg's bundle (package documentation,
// "Policy artifacts").
func (Engine) Artifact(ctx context.Context, cfg any, layers []hub.PolicyLayer) (*hub.CompiledEngine, []hub.EngineFinding, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	c := config(cfg)
	if c == nil || c.Bundle == "" {
		return nil, nil, nil
	}
	bundle := field("bundle")
	prefix := "policy artifact " + c.Bundle + ": "
	layoutFinding := func(msg string) []hub.EngineFinding {
		return []hub.EngineFinding{{
			Code: hub.CodeEngineArtifact, Path: bundle, Message: prefix + msg,
			Hint: "an authz.cedar artifact holds Cedar policy layers and data layers of entity JSON arrays",
		}}
	}
	if len(layers) == 0 {
		return nil, layoutFinding("it holds no layer"), nil
	}
	var files []file
	entities := types.EntityMap{}
	seen := map[string]bool{}
	for _, l := range layers {
		if why := titleProblem(l.Title); why != "" {
			return nil, layoutFinding(fmt.Sprintf("a %s layer %s", l.MediaType, why)), nil
		}
		if seen[l.Title] {
			return nil, layoutFinding("two layers are titled " + strconv.Quote(l.Title)), nil
		}
		seen[l.Title] = true
		switch l.MediaType {
		case hub.MediaTypeCedar:
			files = append(files, file{name: l.Title, text: l.Data})
		case hub.MediaTypePolicyData:
			var m types.EntityMap
			if err := m.UnmarshalJSON(l.Data); err != nil {
				return nil, []hub.EngineFinding{{Code: hub.CodeEngineCompile, Path: bundle, Message: prefix + "entities layer " + l.Title + ": " + err.Error()}}, nil //nolint:nilerr // the error is the finding
			}
			for uid, e := range m {
				if _, dup := entities[uid]; dup {
					return nil, []hub.EngineFinding{{Code: hub.CodeEngineCompile, Path: bundle, Message: prefix + "entities layer " + l.Title + " declares " + uid.String() + ", which another layer declares"}}, nil
				}
				entities[uid] = e
			}
		case hub.MediaTypeRego:
			return nil, layoutFinding("layer " + strconv.Quote(l.Title) + " is a Rego module, which authz.cedar cannot read"), nil
		default:
			return nil, layoutFinding("layer " + strconv.Quote(l.Title) + " has media type " + strconv.Quote(l.MediaType) + ", which is no policy layer"), nil
		}
	}
	ce, fs, err := compile(ctx, files, entities, bundle, bundle, prefix)
	if err != nil || ce == nil {
		return ce, fs, err
	}
	if ce.Value.(*Program).ReadsBody && (c.ReadsBody == nil || !*c.ReadsBody) {
		return nil, []hub.EngineFinding{{
			Code: hub.CodeEngineCompile, Path: bundle,
			Message: prefix + "its policies read context.request.body, which readsBody does not declare",
			Hint:    "set readsBody: true, so the Policy decides in onRequestBody, where the body exists",
		}}, nil
	}
	return ce, nil, nil
}

// compile parses files over entities into an engine; policiesAt and
// entitiesAt locate the findings about each, which start with prefix.
func compile(ctx context.Context, files []file, entities types.EntityMap, policiesAt, entitiesAt diag.Path, prefix string) (*hub.CompiledEngine, []hub.EngineFinding, error) {
	set, together := cedar.NewPolicySet(), cedar.NewPolicySet()
	runs := []*cedar.PolicySet{together}
	n := 0
	reads := &Part{}
	var parsed [][]string
	var asked []Question
	var fs []hub.EngineFinding
	for _, f := range files {
		if !utf8.Valid(f.text) {
			fs = append(fs, hub.EngineFinding{Code: hub.CodeEngineCompile, Path: policiesAt, Message: prefix + "Cedar policies " + f.name + " are not UTF-8"})
			continue
		}
		list, err := cedar.NewPolicyListFromBytes(f.name, f.text)
		if err != nil {
			fs = append(fs, hub.EngineFinding{Code: hub.CodeEngineCompile, Path: policiesAt, Message: prefix + "Cedar policies " + f.name + ": " + err.Error()})
			continue
		}
		for i, p := range list {
			id := cedar.PolicyID(f.name + ":" + strconv.Itoa(i))
			set.Add(id, p)
			run := together
			if members := parsedMembers(p); len(members) > 0 {
				parsed = append(parsed, members...)
				run = cedar.NewPolicySet()
				runs = append(runs, run)
			}
			run.Add(id, p)
			asked = append(asked, questions(p)...)
		}
		n += len(list)
		reads.read(list)
	}
	if len(fs) > 0 {
		return nil, fs, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	switch {
	case n > MaxPolicies:
		return nil, []hub.EngineFinding{{
			Code: hub.CodeEngineLimit, Path: policiesAt,
			Message: fmt.Sprintf("%s%d Cedar policies, more than the %d an authz.cedar Policy holds", prefix, n, MaxPolicies),
		}}, nil
	case len(entities) > MaxEntities:
		return nil, []hub.EngineFinding{{
			Code: hub.CodeEngineLimit, Path: entitiesAt,
			Message: fmt.Sprintf("%s%d Cedar entities, more than the %d an authz.cedar Policy holds", prefix, len(entities), MaxEntities),
		}}, nil
	}
	closed, f, ok := closure(entities)
	if !ok {
		f.Path, f.Message = entitiesAt, prefix+f.Message
		return nil, []hub.EngineFinding{f}, nil
	}
	doc, err := entities.MarshalJSON()
	if err != nil {
		return nil, []hub.EngineFinding{{Code: hub.CodeEngineCompile, Path: entitiesAt, Message: prefix + "entities: " + err.Error()}}, nil //nolint:nilerr // the error is the finding
	}
	key, size := engineKey(files, doc)
	return &hub.CompiledEngine{
		Usage: hub.EngineUsage{Key: key, MemoryBytes: size * hub.EngineMemoryFactor, Entities: len(entities)},
		Value: &Program{
			Policies: set, Runs: runs, Entities: closed, Context: reads, ReadsBody: reads.readsBody(),
			Parsed: distinct(parsed), Asked: asked, Key: key,
		},
	}, nil, nil
}

// inlineEntities converts the config's entities into Cedar's entity JSON
// and parses them, so attribute values follow Cedar's JSON form.
func inlineEntities(es []v1alpha1.CedarEntity) (types.EntityMap, error) {
	type uid struct {
		Type string `json:"type"`
		ID   string `json:"id"`
	}
	type entity struct {
		UID     uid            `json:"uid"`
		Attrs   map[string]any `json:"attrs"`
		Parents []uid          `json:"parents"`
	}
	out := make([]entity, 0, len(es))
	for _, e := range es {
		attrs := e.Attrs
		if attrs == nil {
			attrs = map[string]any{}
		}
		parents := make([]uid, 0, len(e.Parents))
		for _, p := range e.Parents {
			parents = append(parents, uid{Type: p.Type, ID: p.ID})
		}
		out = append(out, entity{UID: uid{Type: e.UID.Type, ID: e.UID.ID}, Attrs: attrs, Parents: parents})
	}
	data, err := json.Marshal(out)
	if err != nil {
		return nil, err
	}
	m := types.EntityMap{}
	if err := m.UnmarshalJSON(data); err != nil {
		return nil, err
	}
	return m, nil
}

// closure returns a copy of entities whose parents are all their
// ancestors, or the finding of a cycle (RZ-CFG-053) or of an entity deeper
// than MaxAncestorDepth (RZ-CFG-046), with false.
func closure(entities types.EntityMap) (types.EntityMap, hub.EngineFinding, bool) {
	const (
		white = iota
		gray
		black
	)
	state := make(map[types.EntityUID]int, len(entities))
	ancestors := make(map[types.EntityUID][]types.EntityUID, len(entities))
	depth := make(map[types.EntityUID]int, len(entities))
	var fail *hub.EngineFinding
	var visit func(uid types.EntityUID) bool
	visit = func(uid types.EntityUID) bool {
		e, declared := entities[uid]
		if !declared {
			return true
		}
		switch state[uid] {
		case gray:
			fail = &hub.EngineFinding{Code: hub.CodeEngineCompile, Message: "the entity hierarchy has a cycle through " + uid.String()}
			return false
		case black:
			return true
		}
		state[uid] = gray
		set := map[types.EntityUID]bool{}
		d := 0
		parents := slices.Collect(e.Parents.All())
		slices.SortFunc(parents, compareUID)
		for _, p := range parents {
			if !visit(p) {
				return false
			}
			set[p] = true
			for _, a := range ancestors[p] {
				set[a] = true
			}
			d = max(d, depth[p]+1)
		}
		if d > MaxAncestorDepth {
			fail = &hub.EngineFinding{Code: hub.CodeEngineLimit, Message: fmt.Sprintf(
				"entity %s has ancestors %d levels deep, more than the %d an authz.cedar Policy allows", uid, d, MaxAncestorDepth)}
			return false
		}
		all := make([]types.EntityUID, 0, len(set))
		for a := range set {
			all = append(all, a)
		}
		slices.SortFunc(all, compareUID)
		ancestors[uid], depth[uid], state[uid] = all, d, black
		return true
	}
	uids := make([]types.EntityUID, 0, len(entities))
	for uid := range entities {
		uids = append(uids, uid)
	}
	slices.SortFunc(uids, compareUID)
	for _, uid := range uids {
		if !visit(uid) {
			return nil, *fail, false
		}
	}
	out := make(types.EntityMap, len(entities))
	for uid, e := range entities {
		e.Parents = types.NewEntityUIDSet(ancestors[uid]...)
		out[uid] = e
	}
	return out, hub.EngineFinding{}, true
}

// compareUID orders entity UIDs by type, then id.
func compareUID(a, b types.EntityUID) int {
	if c := strings.Compare(string(a.Type), string(b.Type)); c != 0 {
		return c
	}
	return strings.Compare(string(a.ID), string(b.ID))
}

// read adds to the part of the context what the policies of list read of it. One that
// asks whether a member is there reads nothing of its value.
func (p *Part) read(list cedar.PolicyList) {
	add := func(n xast.IsNode, has ...string) bool {
		root, path, ok := chain(n)
		if ok && root == "context" {
			p.add(append(path, has...), len(has) == 0)
		}
		return ok
	}
	for _, policy := range list {
		for _, c := range (*xast.Policy)(policy.AST()).Conditions {
			xast.Inspect(xast.NewNode(c.Body), func(x xast.IsNode) bool {
				if v, ok := x.(xast.NodeTypeHas); ok {
					return !add(v.Arg, string(v.Value))
				}
				return !add(x)
			})
		}
	}
}

// parsedMembers returns the members of the request body whose text policy p has Cedar
// parse as an address or a decimal (Program.Parsed).
func parsedMembers(p *cedar.Policy) [][]string {
	var out [][]string
	for _, c := range (*xast.Policy)(p.AST()).Conditions {
		xast.Inspect(xast.NewNode(c.Body), func(x xast.IsNode) bool {
			if call, ok := x.(xast.NodeTypeExtensionCall); ok && (call.Name == "ip" || call.Name == "decimal") {
				for _, arg := range call.Args {
					out = append(out, bodyMembers(arg)...)
				}
			}
			return true
		})
	}
	return out
}

// bodyMembers returns the members of the request body that the value of expression n
// may come from, each as its path below the body, the empty one for all of it.
func bodyMembers(n xast.IsNode) [][]string {
	var out [][]string
	add := func(p []string) {
		switch {
		case len(p) == 0 || len(p) == 1 && p[0] == "request":
			out = append(out, nil)
		case len(p) >= 2 && p[0] == "request" && p[1] == "body":
			out = append(out, p[2:])
		}
	}
	xast.Inspect(xast.NewNode(n), func(x xast.IsNode) bool {
		switch v := x.(type) {
		case xast.NodeTypeAccess:
			if root, p, ok := chain(v); ok {
				if root == "context" {
					add(p)
				}
				return false
			}
		case xast.NodeTypeHas:
			return false // Its value is a boolean.
		case xast.NodeTypeVariable:
			if v.Name == "context" {
				add(nil)
			}
		}
		return true
	})
	return out
}

// questions returns the operators of policy p that look for values in a set of the
// request (Program.Asked), each after those in its operands.
func questions(p *cedar.Policy) []Question {
	var out []Question
	add := func(n xast.BinaryNode, each, all bool) {
		if usesContext(n.Left) {
			out = append(out, Question{Set: n.Left, Of: n.Right, Each: each, All: all})
		}
	}
	for _, c := range (*xast.Policy)(p.AST()).Conditions {
		xast.Inspect(xast.NewNode(c.Body), func(x xast.IsNode) bool {
			switch v := x.(type) {
			case xast.NodeTypeContains:
				add(v.BinaryNode, false, false)
			case xast.NodeTypeContainsAll:
				add(v.BinaryNode, true, true)
			case xast.NodeTypeContainsAny:
				add(v.BinaryNode, true, false)
			}
			return true
		})
	}
	slices.Reverse(out)
	return out
}

// usesContext reports whether the value of expression n may come from the context.
func usesContext(n xast.IsNode) bool {
	found := false
	xast.Inspect(xast.NewNode(n), func(x xast.IsNode) bool {
		if v, ok := x.(xast.NodeTypeVariable); ok && v.Name == "context" {
			found = true
		}
		return !found
	})
	return found
}

// distinct returns paths sorted, each once.
func distinct(paths [][]string) [][]string {
	slices.SortFunc(paths, slices.Compare)
	return slices.CompactFunc(paths, slices.Equal)
}

// chain returns the variable and attribute names of n when n is a chain of
// attribute accesses on a variable, such as context.request.body.
func chain(n xast.IsNode) (string, []string, bool) {
	switch v := n.(type) {
	case xast.NodeTypeVariable:
		return string(v.Name), nil, true
	case xast.NodeTypeAccess:
		root, p, ok := chain(v.Arg)
		if !ok {
			return "", nil, false
		}
		return root, append(p, string(v.Value)), true
	default:
		return "", nil, false
	}
}

// engineKey returns the engine key of files over the canonical entities
// doc, and the canonical bytes the estimate counts.
func engineKey(files []file, doc []byte) (string, int64) {
	sorted := slices.Clone(files)
	slices.SortFunc(sorted, func(a, b file) int { return strings.Compare(a.name, b.name) })
	h := sha256.New()
	_, _ = h.Write([]byte(keyPrefix))
	size := int64(len(doc))
	for _, f := range sorted {
		_, _ = fmt.Fprintf(h, "policies %d %s\n%d\n", len(f.name), f.name, len(f.text))
		_, _ = h.Write(f.text)
		size += int64(len(f.text))
	}
	_, _ = fmt.Fprintf(h, "entities %d\n", len(doc))
	_, _ = h.Write(doc)
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), size
}

// titleProblem returns why title cannot name a layer, or "".
func titleProblem(title string) string {
	switch {
	case title == "":
		return "has no org.opencontainers.image.title"
	case !utf8.ValidString(title), strings.ContainsAny(title, "\\\x00"), strings.HasPrefix(title, "/"),
		path.Clean(title) != title, title == ".", title == "..", strings.HasPrefix(title, "../"):
		return "is titled " + strconv.Quote(title) + ", which is no clean relative path"
	default:
		return ""
	}
}

// field returns the path of a field of spec.config, relative to it.
func field(name string) diag.Path { return diag.Path{diag.Field(name)} }

var _ hub.PolicyCheck = Check

// ConfigProblem returns the field and why cfg breaks the presence rules
// of an authz.cedar config, or "" and "": exactly one of policies and
// bundle, entities beside policies only and readsBody beside bundle only.
// The schema states them at stage F; Check and the Filter's Build repeat
// them for a config that reaches them another way.
func ConfigProblem(cfg *v1alpha1.AuthzCedarConfig) (string, string) {
	switch {
	case cfg.Policies == "" && cfg.Bundle == "":
		return "policies", "neither policies nor bundle is set"
	case cfg.Policies != "" && cfg.Bundle != "":
		return "bundle", "policies and bundle are both set"
	case cfg.Entities != nil && cfg.Bundle != "":
		return "entities", "entities are set beside bundle, whose artifact holds the entities"
	case cfg.ReadsBody != nil && cfg.Policies != "":
		return "readsBody", "readsBody is set beside policies, which are analyzed instead"
	default:
		return "", ""
	}
}

// Check is the stage H check of an authz.cedar Policy, run in every
// binary: the config must keep its presence rules (ConfigProblem), else
// RZ-CFG-005. The schema's pattern requires bundle's sha256 digest at
// stage F; the reference itself is parsed where it is fetched, a
// malformed one being RZ-CFG-054. Stage J parses the policies and
// entities.
func Check(r *hub.Resource, loc func(diag.Path) diag.Location, add func(diag.Diagnostic)) {
	if r == nil || add == nil {
		return
	}
	c := config(r.Config)
	if c == nil {
		return
	}
	report := func(name, msg, hint string) {
		p := diag.Path{diag.Field("spec"), diag.Field("config"), diag.Field(name)}
		var l diag.Location
		if loc != nil {
			l = loc(p)
		}
		add(diag.Diagnostic{Code: CodeConfig, Severity: diag.SeverityError, Location: l, Resource: r.ResourceID(), Path: p, Message: msg, Hint: hint})
	}
	if f, why := ConfigProblem(c); why != "" {
		report(f, why, "set exactly one of policies and bundle, entities only beside policies and readsBody only beside bundle")
	}
}
