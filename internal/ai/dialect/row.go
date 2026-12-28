// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import "github.com/ravindu-rev/ruralz/internal/jsonval"

// row is the text in the list of parts at hand that the next part may go on with. Texts
// of one kind that stand side by side in a list of a request are one text, so that nobody
// can split a phrase over two parts (docs/architecture/06-ai-llm-gateway.md "Pattern and
// deny-list detectors"). So they are with an empty text of another kind between them. What
// is one text in an answer is for answer.link.
type row struct {
	// text is one more than the position in Texts of its last string, and 0 where there
	// is no text.
	text int
	// parts is how many parts there are as long as none has come behind it.
	parts int
}

// inRow runs list, which reads a list of parts. Its texts do not go on in those around
// the list.
func (d *decoder) inRow(list func()) {
	outer := d.row
	d.row = row{}
	list()
	d.row = outer
}

// piece is text for a part of a list: the string goes on where the text beside it ends.
func (d *decoder) piece(k Kind, typ string, v jsonval.Pos) {
	at, parts := len(d.c.Texts), len(d.c.Parts)
	if d.text(k, typ, v); d.lenient || len(d.c.Texts) == at {
		return
	}
	if last := d.row.text - 1; last >= 0 && d.row.parts == parts {
		if d.c.Parts[d.c.Texts[last].Part].Kind == k {
			d.goesOn(last, at)
		} else if d.c.TextLen(d.c.Texts[at]) == 0 {
			// The model reads nothing there, so the text in front of it may go on.
			d.row.parts = len(d.c.Parts)
			return
		}
	}
	d.row = row{text: at + 1, parts: len(d.c.Parts)}
}

// between runs read, whose parts do not end the text in front of them: what it cites, or
// its log probabilities.
func (d *decoder) between(read func()) {
	open := d.row.parts == len(d.c.Parts)
	if read(); open {
		d.row.parts = len(d.c.Parts)
	}
}

// goesOn notes that the text at the position last goes on in the one at next, the last
// one so far.
func (d *decoder) goesOn(last, next int) {
	c := d.c
	if n := len(c.links); n > 0 && c.links[n-1].text == last {
		c.links[n-1].next = next
	} else {
		c.links = push(&d.walker, c.links, textLink{text: last, next: next}, textLinkSize)
	}
	c.links = push(&d.walker, c.links, textLink{text: next, next: -1, later: true}, textLinkSize)
}
