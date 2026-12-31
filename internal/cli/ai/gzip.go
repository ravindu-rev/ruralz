// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package ai

import (
	"compress/flate"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
)

// Bounds of what a compressed log unpacks to
// (docs/reference/01-cli-and-api-surface.md "AI verbs in detail"): freeText
// bytes, or maxRatio times its own size when that is more. An access log
// stays far below the ratio, since every record has a time and IDs of its
// own.
const (
	freeText = 64 << 20
	maxRatio = 250
)

// Reasons for which a compressed log cannot be read.
var (
	errCutOff  = errors.New("its gzip data breaks off in the middle")
	errDamaged = errors.New("its gzip data is damaged")
	errEndless = fmt.Errorf("it unpacks to more than %d times its size, as no access log does", maxRatio)
)

// isGzip reports whether a file that starts with head is compressed with
// gzip.
func isGzip(head []byte) bool { return len(head) >= 2 && head[0] == 0x1f && head[1] == 0x8b }

// gunzip returns the text of packed, a log that is compressed with gzip, as
// a stream. Compressed files that were joined into one are one log.
func gunzip(packed io.Reader) (io.Reader, error) {
	var in, out int64
	z, err := gzip.NewReader(readerFunc(func(p []byte) (int, error) {
		n, err := packed.Read(p)
		in += int64(n)
		return n, err
	}))
	if err != nil {
		return nil, gzipError(err)
	}
	return readerFunc(func(p []byte) (int, error) {
		n, err := z.Read(p)
		if out += int64(n); out > max(freeText, maxRatio*in) {
			return 0, errEndless
		}
		return n, gzipError(err)
	}), nil
}

// gzipError returns what is wrong with the gzip data when err says so. Any
// other err is the end of the log or a failed read of it.
func gzipError(err error) error {
	_, corrupt := errors.AsType[flate.CorruptInputError](err)
	switch {
	case errors.Is(err, io.ErrUnexpectedEOF):
		return errCutOff
	case corrupt, errors.Is(err, gzip.ErrHeader), errors.Is(err, gzip.ErrChecksum):
		return errDamaged
	default:
		return err
	}
}
