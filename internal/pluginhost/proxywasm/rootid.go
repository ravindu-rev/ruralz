// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package proxywasm

import (
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// MaxRootID is the most bytes that a root ID has.
const MaxRootID = 256

// CheckRootID returns an error that says what keeps id from being the root ID of a
// filter, and nil for one: 1 to MaxRootID bytes of UTF-8 without control characters.
func CheckRootID(id string) error {
	switch {
	case id == "":
		return errors.New("a root ID is not empty")
	case len(id) > MaxRootID:
		return fmt.Errorf("a root ID has at most %d bytes, and this one has %d", MaxRootID, len(id))
	case !utf8.ValidString(id):
		return errors.New("a root ID is UTF-8")
	case strings.ContainsFunc(id, unicode.IsControl):
		return errors.New("a root ID has no control characters")
	}
	return nil
}
