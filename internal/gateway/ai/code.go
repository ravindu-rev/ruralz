// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package ai

import (
	"errors"
	"io"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/ai/credential"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/composition"
	"github.com/ravindu-rev/ruralz/internal/gateway/executor"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// The codes of docs/architecture/06-ai-llm-gateway.md "RZ-AI error codes" that
// this package raises itself, and those of the Node that a call can end with.
const (
	codeNoModel   = "RZ-AI-001"
	codeInput     = "RZ-AI-003"
	codeNone      = "RZ-AI-004"
	codeExhausted = "RZ-AI-005"
	codeOutput    = "RZ-AI-008"
	codeBroken    = "RZ-AI-009"
	codeInvalid   = "RZ-AI-011"
	codePolicy    = "RZ-AI-012"
	codeOversized = "RZ-AI-013"
	codeUndecided = "RZ-AI-014"
	codeRegion    = "RZ-AI-015"

	codeStep       = composition.CodeStepFailed
	codeFault      = "RZ-RT-025"
	codeHeld       = executor.CodeStreamTimeout
	codeCredential = credential.CodeNotObtained
	codeTimeout    = resilience.CodeTimeout
	codeNoAttempt  = resilience.CodeRouteTimeout
	codeFrame      = stream.CodeTooLarge
	codeMemory     = body.CodeBudget
	codeRequest    = body.CodeRequestTooLarge
)

// tooLarge reports an error of the dialect library that says that a frame of a
// stream is over limits.maxChunkBytes, or that the stream has more texts and calls
// open at once than a Node follows.
func tooLarge(err error) bool {
	return errors.Is(err, dialect.ErrFrameTooLarge) || errors.Is(err, jsonval.ErrTooLarge)
}

// ending returns what the request handler learns of err, which ends an answer that
// the client has begun to get: the code of the stream, which is that of a failed
// provider for the timeout of the Route too
// (docs/architecture/06-ai-llm-gateway.md "Provider Fallback"), the code of a Node
// without the memory to read on, or err as it is behind a whole answer, and where left
// says that nobody waits for more, since the handler knows why.
func ending(err error, left bool) error {
	if _, coded := errcode.CodeOf(err); coded {
		return err
	}
	switch {
	case errors.Is(err, io.EOF), left:
		return err
	case errors.Is(err, filter.ErrBudget):
		return errcode.Wrap(codeMemory, err)
	case tooLarge(err):
		return errcode.Wrap(codeFrame, err)
	default:
		return errcode.Wrap(codeBroken, err)
	}
}
