// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package descriptor

import (
	"fmt"
	"strconv"
	"unicode/utf8"

	"github.com/ravindu-rev/ruralz/internal/errcode"
)

// CodeUnusable is the code of descriptors that transcoding cannot use
// (docs/architecture/02-configuration-model.md, the RZ-CFG registry).
const CodeUnusable = "RZ-CFG-061"

// Reason says what is wrong with a descriptor set.
type Reason uint8

// The reasons of an [Error].
const (
	// ReasonNotASet is content that is no binary FileDescriptorSet, or one
	// without a file.
	ReasonNotASet Reason = iota + 1
	// ReasonMalformed is a set whose bytes break off or break the wire format
	// inside one of its files.
	ReasonMalformed
	// ReasonLimit is a set over one of the [Limits].
	ReasonLimit
	// ReasonImport is a file whose import the set does not hold, or that
	// imports itself through others.
	ReasonImport
	// ReasonDuplicate is a file or a name declared twice.
	ReasonDuplicate
	// ReasonLink is a set that declares something protobuf forbids, or names
	// a type it does not declare.
	ReasonLink
)

// String returns a word for the reason.
func (r Reason) String() string {
	switch r {
	case ReasonNotASet:
		return "not a set"
	case ReasonMalformed:
		return "malformed"
	case ReasonLimit:
		return "limit"
	case ReasonImport:
		return "import"
	case ReasonDuplicate:
		return "duplicate"
	case ReasonLink:
		return "link"
	default:
		return "reason " + strconv.Itoa(int(r))
	}
}

// Error says in one sentence why a set cannot be used. [Parse] returns it
// under the code [CodeUnusable].
type Error struct {
	// Reason classifies the error.
	Reason Reason
	// Msg is the sentence, in lower case and without a period.
	Msg string
	// Hint says how to repair the set, or is "".
	Hint string
}

// Error returns the sentence.
func (e *Error) Error() string { return e.Msg }

// fail returns an *Error under its code.
func fail(r Reason, format string, args ...any) error {
	return errcode.Wrap(CodeUnusable, &Error{Reason: r, Msg: fmt.Sprintf(format, args...)})
}

// failHint is fail with a hint.
func failHint(r Reason, hint, format string, args ...any) error {
	return errcode.Wrap(CodeUnusable, &Error{Reason: r, Msg: fmt.Sprintf(format, args...), Hint: hint})
}

// maxQuoted is the most code points of an authored name a message quotes.
const maxQuoted = 64

// Quote returns name, which somebody wrote into a descriptor set, as the
// messages about the set quote it: its middle is left out beyond 64 code
// points, since the two ends of a full name tell the most.
func Quote(name string) string {
	head, tail := 0, len(name)
	for range maxQuoted {
		if head == len(name) {
			return strconv.Quote(name)
		}
		_, n := utf8.DecodeRuneInString(name[head:])
		head += n
	}
	if head == len(name) {
		return strconv.Quote(name)
	}
	const half = (maxQuoted - 3) / 2
	head = 0
	for range half {
		_, n := utf8.DecodeRuneInString(name[head:])
		head += n
		_, n = utf8.DecodeLastRuneInString(name[:tail])
		tail -= n
	}
	return strconv.Quote(name[:head] + "..." + name[tail:])
}

// quoteBytes is [Quote] of a name that may have any length. It copies no more
// of the name than the message shows.
func quoteBytes(name []byte) string {
	const enough = maxQuoted * utf8.UTFMax
	if len(name) > 2*enough {
		return Quote(string(name[:enough]) + string(name[len(name)-enough:]))
	}
	return Quote(string(name))
}
