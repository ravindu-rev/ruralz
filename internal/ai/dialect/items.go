// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// Item is an item in the input of a Responses request to the façade that has in itself
// all that it stands for, and that has an ID all the same: a message, the call of a
// function, its result, or reasoning. A client that holds its conversation itself sends
// each as the answer had it, and that may have been of another provider than the next one
// is. So its ID says nothing about who can answer, and goes to nobody but the provider
// that has given it to this caller
// (docs/architecture/06-ai-llm-gateway.md "Shared provider accounts").
type Item struct {
	// ID is the ID as the client sent it.
	ID string
	// value is its place, id the member that has it, and whole all of the item.
	value     Span
	id, whole slot
	// reasoning is set for reasoning, which is encrypted for the account that it is
	// from, and bare where it has nothing but the ID for it.
	reasoning, bare bool
}

// Origin says where an Item is from.
type Origin struct {
	// Account is the name of the AIProvider whose account has given it to this caller,
	// NoAccount for one with the tag of another account or of another caller, and "" where
	// nothing says who has.
	Account string
	// ID is what the account calls it, without the tag, and "" where Account names none.
	ID string
}

// NoAccount is the Account of an Origin that is none of those that the request can go to.
const NoAccount = "*"

// itemID reads the ID of the input item p of the list, which is of type typ. One that is
// inline is no stored state for the façade, and one that a Node has made up is nothing
// that OpenAI knows: it goes out of the body, and with it reasoning of another provider,
// which the Node has sealed in it.
func (d *decoder) itemID(list, p jsonval.Pos, typ string) {
	id := d.get(p, "id")
	if !d.r.Facade {
		d.storedID(id, true)
		return
	}
	switch typ {
	case "message", "function_call", "function_call_output", "custom_tool_call", "custom_tool_call_output":
	case "reasoning":
		sealed := d.get(p, "encrypted_content")
		if d.starts(sealed, sealMark) || d.starts(id, "rs_"+madeID) {
			d.setting(id)
			d.strange(d.element(list, p))
			return
		}
		if d.string(id) {
			d.item(Item{ID: d.copied(id), whole: d.element(list, p), reasoning: true, bare: !d.present(sealed)}, p, id)
		}
		return
	default:
		d.unkept(id)
		d.storedID(id, true)
		return
	}
	switch {
	case !d.string(id):
	case madeHere(d.inside(id)):
		d.setting(id)
		d.strange(d.member(p, id-1, id))
	default:
		d.item(Item{ID: d.copied(id)}, p, id)
	}
}

// item records the item i, the object at p with the ID at id.
func (d *decoder) item(i Item, p, id jsonval.Pos) {
	d.setting(id)
	i.value, i.id = d.span(id), d.member(p, id-1, id)
	d.r.Items = push(&d.walker, d.r.Items, i, itemSize)
}

// strange records s as a part of the body that OpenAI does not get.
func (d *decoder) strange(s slot) {
	d.r.foreign = push(&d.walker, d.r.foreign, s, slotSize)
}

// unkept refuses the string at p as the ID of something in store where a Node has made
// it. The Node keeps no answer that it translates, and no provider knows of it.
func (d *decoder) unkept(p jsonval.Pos) {
	if d.r.Facade && d.x.Kind(p) == jsonval.KindString && madeHere(d.inside(p)) {
		d.refuse(p, "is an ID that this gateway has made, under which nobody has anything in store")
	}
}

// editItems makes the edits that the IDs of the items of the conversation need for the
// account of a. Reasoning of another account is encrypted for that, so it goes as a whole:
// the provider would refuse the request for it.
func (r *Request) editItems(e *editor, a Attempt) error {
	if a.Origins == nil {
		return nil
	}
	if len(a.Origins) != len(r.Items) {
		return errStoredIDs
	}
	for i := range r.Items {
		switch t, from := &r.Items[i], &a.Origins[i]; {
		case from.Account != "" && from.Account == a.Account:
			if err := e.replaceString(t.value, from.ID); err != nil {
				return err
			}
		case t.reasoning && (t.bare || from.Account != ""):
			e.remove(t.whole)
		default:
			e.remove(t.id)
		}
	}
	return nil
}
