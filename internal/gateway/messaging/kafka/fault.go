// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"fmt"
	"path"
	"runtime"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
)

// maxCalls is how many calls the error of a panic names.
const maxCalls = 8

// fell ends every message and forgets all that the client knows, for a panic with
// v may have left any of it half done. To the messages it is the end of their
// connection, and to the state of the client too, so that the client begins anew
// at the pace of a broker that is away. s is the sender that panicked; nil stands
// for the session.
func (p *publisher) fell(s *sender, v any) *messaging.Error {
	why := &messaging.Error{Kind: resilience.KindReset, Err: fault(v)}
	p.mu.Lock()
	defer p.unlock()
	if s != nil {
		for _, b := range s.batches {
			b.on = false
		}
	}
	for r := range p.all {
		p.leave(r, why)
		if r.batch == nil || !r.batch.on {
			// The others are in a request, and its sender gives them back.
			p.free(r)
		}
	}
	for _, old := range p.senders {
		old.stir()
	}
	p.view = newView()
	p.enlist()
	p.abort(why)
	return why
}

// fault returns a panic with v as an error that names the calls which led to it,
// for the function that recovered it. Of v itself it has the text of a panic of Go
// alone, since the one of a library may have a part of a message.
func fault(v any) error {
	what := fmt.Sprintf("%T", v)
	if e, ok := v.(runtime.Error); ok {
		what = e.Error()
	}
	pcs := make([]uintptr, 64)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(0, pcs)])
	var (
		calls  []string
		thrown bool
	)
	for more := true; more && len(calls) < maxCalls; {
		var f runtime.Frame
		f, more = frames.Next()
		switch {
		case f.Function == "runtime.gopanic":
			thrown = true
		case thrown && !strings.HasPrefix(f.Function, "runtime."):
			calls = append(calls, fmt.Sprintf("%s:%d", path.Base(f.Function), f.Line))
		}
	}
	return fmt.Errorf("panic: %s in %s", what, strings.Join(calls, " < "))
}
