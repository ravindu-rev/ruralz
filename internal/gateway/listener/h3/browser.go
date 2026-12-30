// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package h3

import (
	"net/http"
	"strconv"
	"strings"
)

// answersEarly is the first version of Chromium that shows a response over
// HTTP/3 before its whole request is out
// (docs/architecture/07-multi-protocol.md "HTTP/3").
const answersEarly = 161

// sendsFirst reports whether the client is a browser on an older Chromium, or
// an app on Cronet, Chromium's network library. Such a client looks at the
// response once its whole request is out, and never when it was told to stop
// sending it.
func sendsFirst(h http.Header) bool {
	for _, agent := range h["User-Agent"] {
		for _, name := range [...]string{"Chrome/", "Cronet/"} {
			if _, version, ok := strings.Cut(agent, name); ok {
				digits := len(version) - len(strings.TrimLeft(version, "0123456789"))
				major, err := strconv.Atoi(version[:digits])
				return err == nil && major < answersEarly
			}
		}
	}
	return false
}
