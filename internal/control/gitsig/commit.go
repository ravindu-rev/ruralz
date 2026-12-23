// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package gitsig

import (
	"bytes"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// ErrCommit reports bytes that are not a commit object Git writes.
var ErrCommit = errors.New("not a commit object")

// Identity is who authored or committed a commit, as the commit claims.
type Identity struct {
	Name  string
	Email string
	// Time is when they did, by their own clock.
	Time time.Time
}

// Commit is a parsed commit object.
type Commit struct {
	// Tree is the commit's tree and Parents its parents, each an object ID
	// in hexadecimal.
	Tree    string
	Parents []string
	// Author and Committer are the commit's claims: only a signature that
	// verifies shows who made it.
	Author, Committer Identity
	// Message is the commit message.
	Message string

	signature []byte
	payload   []byte
}

// Signed reports whether the commit carries a signature.
func (c *Commit) Signed() bool { return len(c.signature) > 0 }

// ParseCommit parses the bytes of a commit object strictly: the headers
// tree, parent, author and committer in Git's order, each but parent once,
// then any other header, and the message after an empty line. Strictness is
// what lets a signature speak for the commit, since the payload it covers
// is the same bytes, without the signature headers, that the fields come
// from: an object that repeats a header, which another reader could read
// otherwise, is no commit here.
func ParseCommit(raw []byte) (*Commit, error) {
	c := &Commit{}
	rest := raw
	const (
		wantTree = iota
		wantParent
		wantCommitter
		wantOther
	)
	state := wantTree
	seen := map[string]bool{}
	for {
		if len(rest) == 0 {
			return nil, fmt.Errorf("%w: it ends in its headers", ErrCommit)
		}
		if rest[0] == '\n' {
			break
		}
		header, next, ok := cutHeader(rest)
		if !ok {
			return nil, fmt.Errorf("%w: a header has no end", ErrCommit)
		}
		key, value, ok := strings.Cut(string(header), " ")
		if !ok || key == "" {
			return nil, fmt.Errorf("%w: a header has no value", ErrCommit)
		}
		value = strings.TrimSuffix(value, "\n")
		var err error
		switch {
		case state == wantTree && key == "tree":
			c.Tree, state = value, wantParent
			err = checkObjectID(value)
		case state == wantParent && key == "parent":
			c.Parents = append(c.Parents, value)
			err = checkObjectID(value)
		case state == wantParent && key == "author":
			c.Author, err = parseIdentity(value)
			state = wantCommitter
		case state == wantCommitter && key == "committer":
			c.Committer, err = parseIdentity(value)
			state = wantOther
		case state == wantOther:
			switch key {
			case "tree", "parent", "author", "committer":
				err = errors.New("the header is repeated")
			case "gpgsig", "gpgsig-sha256", "encoding":
				// mergetag alone may repeat, once per merged tag.
				if seen[key] {
					err = errors.New("the header is repeated")
				}
				seen[key] = true
				if key == "gpgsig" {
					c.signature = []byte(strings.ReplaceAll(value, "\n ", "\n"))
				}
			}
		default:
			err = errors.New("the header is out of order")
		}
		if err != nil {
			return nil, fmt.Errorf("%w: %s: %w", ErrCommit, key, err)
		}
		// The payload leaves out the signature headers, as Git does.
		if key != "gpgsig" && key != "gpgsig-sha256" {
			c.payload = append(c.payload, header...)
		}
		rest = next
	}
	if state != wantOther {
		return nil, fmt.Errorf("%w: it lacks a tree, author or committer", ErrCommit)
	}
	c.payload = append(c.payload, rest...)
	c.Message = string(rest[1:])
	return c, nil
}

// cutHeader cuts the first header, its continuation lines, which start with
// a space, and its last newline included, off b.
func cutHeader(b []byte) (header, rest []byte, ok bool) {
	for end := 0; ; {
		i := bytes.IndexByte(b[end:], '\n')
		if i < 0 {
			return nil, nil, false
		}
		end += i + 1
		if end == len(b) || b[end] != ' ' {
			return b[:end], b[end:], true
		}
	}
}

// checkObjectID checks a SHA-1 or SHA-256 object ID in hexadecimal.
func checkObjectID(s string) error {
	if len(s) != 40 && len(s) != 64 {
		return errors.New("not an object ID")
	}
	for i := range len(s) {
		if c := s[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return errors.New("not an object ID")
		}
	}
	return nil
}

// parseIdentity parses NAME <EMAIL> SECONDS ZONE.
func parseIdentity(s string) (Identity, error) {
	open, end := strings.IndexByte(s, '<'), strings.LastIndexByte(s, '>')
	if open < 0 || end < open || strings.ContainsAny(s, "\n\x00") {
		return Identity{}, errors.New("not NAME <EMAIL> SECONDS ZONE")
	}
	id := Identity{Name: strings.TrimSpace(s[:open]), Email: strings.TrimSpace(s[open+1 : end])}
	at, zone, _ := strings.Cut(strings.TrimSpace(s[end+1:]), " ")
	secs, err := strconv.ParseInt(at, 10, 64)
	if err != nil {
		return Identity{}, errors.New("the time is not a number of seconds")
	}
	offset, err := time.Parse("-0700", zone)
	if err != nil {
		return Identity{}, errors.New("the time zone is not +HHMM or -HHMM")
	}
	_, secsEast := offset.Zone()
	id.Time = time.Unix(secs, 0).In(time.FixedZone("", secsEast))
	return id, nil
}
