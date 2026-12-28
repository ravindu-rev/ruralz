// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package dotpath parses the dot paths of the transform Policies and edits
// JSON bodies by them (docs/architecture/03-data-plane.md "Transform
// Policies"); auth.jwt-sign reads the same paths to sign the objects they
// match and to write a token (docs/architecture/08-security-and-identity.md
// "JWT signing").
//
// # Paths
//
// Parse reads a path with jsonval.ParseDotPath, the parser a composition
// step's target uses too, so both read one syntax: "." separates segments,
// and \., \* and \\ write a literal dot, star or backslash. An empty
// segment, an unescaped "*" inside a longer segment, or another backslash
// escape, is a syntax error, which the Policies report as RZ-CFG-005, and
// so is text that is not UTF-8. A segment that is exactly "*" matches
// every element of an array, in order; a numeric segment, ASCII digits
// that fit an int, indexes an array and names a member of an object, so
// "007" selects element 7 of an array and member "007" of an object.
//
// # Editing
//
// An Editor edits documents in the transform form that Normalize writes
// (jsonval.Compactor): compact, members in their order, strings minimally
// escaped, numbers verbatim. Normalize also checks that a body is strict
// JSON as CEL decodes it: one value of valid UTF-8, no duplicate member
// names, at most 64 levels deep. Each operation reads one document and
// appends the edited one, so every object keeps its member order and every
// number its text, and a new member goes to the end of its object:
//
//   - Remove drops the members and elements a path matches, later array
//     elements moving up.
//   - Extract drops them as Remove does and captures them, and Collect
//     captures them without changing the document: a move takes its values
//     out with Extract, an append with Collect.
//   - Set writes a value at every match, creating missing objects on the
//     way.
//   - Append adds values to the end of an array, creating it when missing.
//   - Replace rewrites the strings a path matches.
//   - RewriteObjects replaces each object a path matches with the value a
//     Rewriter writes for it, as auth.jwt-sign replaces claims objects
//     with their tokens.
//
// Over a missing path, and over a missing or empty array for "*", an
// operation acts on nothing. A path through a scalar, "*" on an object,
// and, for a write, a member name on an array or an index past an array's
// end are *PathError values, as are a Replace match that is not a string,
// a RewriteObjects match that is not an object and an Append target that
// is not an array. An operation whose output gets longer than its
// jsonval.Buffer allows stops with jsonval.ErrOutputTooLarge.
//
// # Memory and cost
//
// The Editor scans with a reused jsonval.Scanner and writes into the
// caller's buffers, copying every untouched value as a byte range, so
// after warm-up Normalize and every operation allocate nothing beyond the
// growth of those buffers; a Replacer may allocate, as a regexp
// replacement does.
//
// Those buffers reserve their memory before they take it (jsonval.Buffer), and
// whatever else an operation takes comes from the budget of the one it writes:
// the names that Normalize and Valid compare, and the text of a string with
// escapes that a Replacer reads. Each operation asks first for as much as its
// output takes at most: the document, for Set and Append with the value, once.
// Only what grows by more than that, as with a value at every match of "*", is
// moved to a larger array on the way. An error of the budget ends the operation
// and is returned as it is.
package dotpath
