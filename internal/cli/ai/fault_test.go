// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package ai

import (
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockai"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestCalibrateFault: a panic of what asks one provider, or of what obtains access
// tokens beside that, ends the command as an internal error, without a ratio of the
// other providers.
func TestCalibrateFault(t *testing.T) {
	for name, place := range map[string]string{
		"a call of one provider":   "(*endpoint).count(",
		"the sign-in at providers": "(*Registry).Run(",
	} {
		t.Run(name, func(t *testing.T) {
			l := newLab(t)
			for _, provider := range []string{"one", "two", "three"} {
				s := l.mock(mockai.Config{Dialect: v1alpha1.AIDialectOpenAI})
				l.provider(provider, v1alpha1.AIDialectOpenAI, s.URL(), ownKey, "a", "b")
			}
			o := l.options()
			o.Clock = goroutinetest.OnUse(l.clk, goroutinetest.PanicIn(place))
			r := runWith(t, o, l.environ, "ai", "calibrate", l.bundle(), "--prompts", writeFile(t, "prompts.txt", testPrompt))
			if r.code != command.ExitNoResult || r.stdout != "" {
				t.Errorf("exit code %d with %q on stdout, want %d and nothing", r.code, r.stdout, command.ExitNoResult)
			}
			if !strings.HasPrefix(r.stderr, "ruralz ai calibrate: internal error: "+goroutinetest.Value+"\n") || strings.Count(r.stderr, goroutinetest.Place) != 1 {
				t.Errorf("stderr is\n%s\nwant the internal error with the stack of the panic, once", r.stderr)
			}
		})
	}
}
