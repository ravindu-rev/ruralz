// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package syntax

import (
	"fmt"

	"github.com/wundergraph/graphql-go-tools/v2/pkg/ast"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/astparser"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// engineReading returns the canonical text of the document as the parser of
// graphql-go-tools reads it, or why that parser refuses it.
func engineReading(src string) (string, error) {
	doc, report := astparser.ParseGraphqlDocumentString(src)
	if report.HasErrors() {
		return "", &report
	}
	e := engineTree{doc: &doc}
	d := &Document{}
	for _, n := range doc.RootNodes {
		switch n.Kind {
		case ast.NodeKindOperationDefinition:
			d.Operations = append(d.Operations, e.operation(n.Ref))
		case ast.NodeKindFragmentDefinition:
			f := doc.FragmentDefinitions[n.Ref]
			d.Fragments = append(d.Fragments, Fragment{
				Name: doc.FragmentDefinitionNameString(n.Ref), On: doc.FragmentDefinitionTypeNameString(n.Ref),
				Directives: e.directives(f.Directives), Selections: e.selections(f.SelectionSet),
			})
		default:
			return "", fmt.Errorf("the engine reads a %s", n.Kind)
		}
	}
	return printDocument(d), nil
}

// textOf is stringText without a budget.
func textOf(src string, t token) string {
	var m jsonval.Meter
	m.Begin(nil)
	text, _ := stringText(&m, src, t)
	return text
}

// engineTree turns the engine's tree into the one of this package.
type engineTree struct{ doc *ast.Document }

func (e engineTree) operation(ref int) Operation {
	o := e.doc.OperationDefinitions[ref]
	op := Operation{Type: OperationType(o.OperationType.Name()), Name: e.doc.OperationDefinitionNameString(ref), Directives: e.directives(o.Directives), Selections: e.selections(o.SelectionSet)}
	for _, r := range o.VariableDefinitions.Refs {
		v := e.doc.VariableDefinitions[r]
		d := VariableDefinition{Name: e.doc.VariableDefinitionNameString(r), Type: e.typeRef(v.Type), Directives: e.directives(v.Directives)}
		if v.DefaultValue.IsDefined {
			value := e.value(v.DefaultValue.Value)
			d.Default = &value
		}
		op.Variables = append(op.Variables, d)
	}
	return op
}

func (e engineTree) typeRef(ref int) *Type {
	t := e.doc.Types[ref]
	switch t.TypeKind {
	case ast.TypeKindNonNull:
		of := e.typeRef(t.OfType)
		of.NonNull = true
		return of
	case ast.TypeKindList:
		return &Type{Elem: e.typeRef(t.OfType)}
	default:
		return &Type{Name: e.doc.TypeNameString(ref)}
	}
}

func (e engineTree) directives(l ast.DirectiveList) []Directive {
	ds := make([]Directive, len(l.Refs))
	for i, r := range l.Refs {
		ds[i] = Directive{Name: e.doc.DirectiveNameString(r), Arguments: e.arguments(e.doc.Directives[r].Arguments)}
	}
	return ds
}

func (e engineTree) arguments(l ast.ArgumentList) []Argument {
	as := make([]Argument, len(l.Refs))
	for i, r := range l.Refs {
		as[i] = Argument{Name: e.doc.ArgumentNameString(r), Value: e.value(e.doc.ArgumentValue(r))}
	}
	return as
}

func (e engineTree) selections(ref int) []Selection {
	refs := e.doc.SelectionSets[ref].SelectionRefs
	ss := make([]Selection, len(refs))
	for i, r := range refs {
		of := e.doc.Selections[r].Ref
		switch e.doc.Selections[r].Kind {
		case ast.SelectionKindField:
			f := e.doc.Fields[of]
			ss[i] = Selection{Name: e.doc.FieldNameString(of), Alias: e.doc.FieldAliasString(of), Arguments: e.arguments(f.Arguments), Directives: e.directives(f.Directives)}
			if f.HasSelections {
				ss[i].Selections = e.selections(f.SelectionSet)
			}
		case ast.SelectionKindFragmentSpread:
			ss[i] = Selection{Kind: Spread, Name: e.doc.FragmentSpreadNameString(of), Directives: e.directives(e.doc.FragmentSpreads[of].Directives)}
		default:
			f := e.doc.InlineFragments[of]
			ss[i] = Selection{Kind: Inline, Directives: e.directives(f.Directives), Selections: e.selections(f.SelectionSet)}
			if f.TypeCondition.Type >= 0 {
				ss[i].Name = e.doc.InlineFragmentTypeConditionNameString(of)
			}
		}
	}
	return ss
}

func (e engineTree) value(v ast.Value) Value {
	number := func(kind ValueKind, negative bool, raw ast.ByteSliceReference) Value {
		sign := ""
		if negative {
			sign = "-"
		}
		return Value{Kind: kind, Text: sign + e.doc.Input.ByteSliceString(raw)}
	}
	switch v.Kind {
	case ast.ValueKindString:
		// The engine keeps the text between the quotes.
		raw := e.doc.StringValueContentString(v.Ref)
		quoted, kind := `"`+raw+`"`, kString
		if e.doc.StringValueIsBlockString(v.Ref) {
			quoted, kind = `"""`+raw+`"""`, kBlock
		}
		return Value{Kind: StringValue, Text: textOf(quoted, token{kind: kind, end: len(quoted)})}
	case ast.ValueKindBoolean:
		return Value{Kind: BooleanValue, Text: map[bool]string{true: "true", false: "false"}[bool(e.doc.BooleanValue(v.Ref))]}
	case ast.ValueKindInteger:
		return number(IntValue, e.doc.IntValues[v.Ref].Negative, e.doc.IntValues[v.Ref].Raw)
	case ast.ValueKindFloat:
		return number(FloatValue, e.doc.FloatValues[v.Ref].Negative, e.doc.FloatValues[v.Ref].Raw)
	case ast.ValueKindVariable:
		return Value{Kind: VariableValue, Text: e.doc.VariableValueNameString(v.Ref)}
	case ast.ValueKindList:
		l := Value{Kind: ListValue}
		for _, r := range e.doc.ListValues[v.Ref].Refs {
			l.List = append(l.List, e.value(e.doc.Values[r]))
		}
		return l
	case ast.ValueKindObject:
		o := Value{Kind: ObjectValue}
		for _, r := range e.doc.ObjectValues[v.Ref].Refs {
			o.Fields = append(o.Fields, Argument{Name: e.doc.ObjectFieldNameString(r), Value: e.value(e.doc.ObjectFieldValue(r))})
		}
		return o
	case ast.ValueKindEnum:
		return Value{Kind: EnumValue, Text: e.doc.EnumValueNameString(v.Ref)}
	default:
		return Value{Kind: NullValue}
	}
}
